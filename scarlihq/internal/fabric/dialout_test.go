package fabric

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoZoHuJa/OS/scarlihq/internal/inventory"
	"github.com/MoZoHuJa/OS/scarlihq/internal/nodeagent"
)

type fakeTransport struct {
	snap      *inventory.InventorySnapshotV2
	healthErr error
	invErr    error
}

func (f fakeTransport) Health(context.Context) (nodeagent.HealthReport, error) {
	return nodeagent.HealthReport{Status: "ok"}, f.healthErr
}

func (f fakeTransport) Inventory(context.Context) (*inventory.InventorySnapshotV2, error) {
	return f.snap, f.invErr
}

func TestParseEndpoints(t *testing.T) {
	eps, err := ParseEndpoints("node-b=https://node-b:8420; node-a=http://192.168.1.10:8420/")
	if err != nil {
		t.Fatalf("ParseEndpoints: %v", err)
	}
	if len(eps) != 2 || eps[0].NodeID != "node-a" || eps[1].NodeID != "node-b" {
		t.Fatalf("endpoints = %+v (want sorted node-a,node-b)", eps)
	}
	if eps[0].BaseURL != "http://192.168.1.10:8420" {
		t.Fatalf("base URL = %q", eps[0].BaseURL)
	}
	for _, bad := range []string{
		"",
		"node-a",
		"node-a=ftp://node-a:8420",
		"node-a=http://user:pass@node-a:8420",
		"node-a=http://node-a:8420?token=x",
		"node-a=http://node-a:8420;node-a=http://other:8420",
		"Bad Node=http://node-a:8420",
	} {
		if _, err := ParseEndpoints(bad); err == nil {
			t.Fatalf("ParseEndpoints(%q) must fail closed", bad)
		}
	}
}

func TestPollOnceObservesAndMarksUnreachable(t *testing.T) {
	reg, clock, _ := newTestRegistry(t)
	transports := map[string]Transport{
		"node-a": fakeTransport{snap: testSnapshot("snap-a", clock.Now())},
		"node-b": fakeTransport{healthErr: errors.New("connection refused")},
	}
	poller, err := NewPoller(reg, []Endpoint{
		{NodeID: "node-a", BaseURL: "http://a:8420", LatencyClass: "A"},
		{NodeID: "node-b", BaseURL: "http://b:8420"},
	}, func(ep Endpoint) (Transport, error) { return transports[ep.NodeID], nil }, 0)
	if err != nil {
		t.Fatalf("NewPoller: %v", err)
	}
	// Pre-seed node-b so unreachable retains its last snapshot.
	if err := reg.ObserveInventory("node-b", testSnapshot("snap-b-old", clock.Now()), "B"); err != nil {
		t.Fatal(err)
	}
	results := poller.PollOnce(context.Background())
	if len(results) != 2 || !results[0].Observed || results[0].Err != nil {
		t.Fatalf("results = %+v", results)
	}
	if results[1].Observed || results[1].Err == nil {
		t.Fatalf("node-b result = %+v (want failure)", results[1])
	}
	obsB, ok := reg.Observation("node-b")
	if !ok || obsB.Reachable || obsB.Snapshot == nil || obsB.Snapshot.SnapshotID != "snap-b-old" {
		t.Fatalf("node-b observation = %+v (want unreachable, snapshot retained)", obsB)
	}
	obsA, _ := reg.Observation("node-a")
	if !obsA.Reachable || obsA.LatencyClass != LatencyClassA {
		t.Fatalf("node-a observation = %+v", obsA)
	}
}

func TestPollOnceRefusesQuarantinedNode(t *testing.T) {
	reg, clock, status := newTestRegistry(t)
	status.active["node-a"] = false // quarantined/revoked after enrollment
	poller, err := NewPoller(reg, []Endpoint{{NodeID: "node-a", BaseURL: "http://a:8420"}},
		func(Endpoint) (Transport, error) {
			return fakeTransport{snap: testSnapshot("snap-a", clock.Now())}, nil
		}, 0)
	if err != nil {
		t.Fatal(err)
	}
	results := poller.PollOnce(context.Background())
	if results[0].Observed || !errors.Is(results[0].Err, ErrNodeNotActive) {
		t.Fatalf("result = %+v (want ErrNodeNotActive refusal)", results[0])
	}
	if _, ok := reg.Observation("node-a"); ok {
		t.Fatal("quarantined node must not gain an observation via dial-out")
	}
}

func TestNewPollerFailClosed(t *testing.T) {
	reg, _, _ := newTestRegistry(t)
	eps := []Endpoint{{NodeID: "node-a", BaseURL: "http://a:8420"}}
	factory := func(Endpoint) (Transport, error) { return fakeTransport{}, nil }
	if _, err := NewPoller(nil, eps, factory, 0); err == nil {
		t.Fatal("nil registry must be refused")
	}
	if _, err := NewPoller(reg, nil, factory, 0); err == nil {
		t.Fatal("no endpoints must be refused")
	}
	if _, err := NewPoller(reg, eps, nil, 0); err == nil {
		t.Fatal("nil factory must be refused")
	}
}

// E2E over real HTTP: the slice-A factory drives the typed nodeagent
// client against a stub agent; the CP credential must ride along and
// a wrong credential must surface as unreachable, never as capacity.
func TestDialoutHTTPFactoryE2E(t *testing.T) {
	reg, clock, _ := newTestRegistry(t)
	var sawAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/agent/v1/health":
			_, _ = w.Write([]byte(`{"node_id":"node-a","status":"ok"}`))
		default:
			_, _ = w.Write([]byte(`{"schema_version":"scarlix.inventory/v2","snapshot_id":"snap-http","observed_at":"` +
				clock.Now().Format(time.RFC3339) + `"}`))
		}
	}))
	defer srv.Close()

	poller, err := NewPoller(reg, []Endpoint{{NodeID: "node-a", BaseURL: srv.URL}},
		HTTPTransportFactory("cp-secret-for-test", 2*time.Second), 0)
	if err != nil {
		t.Fatal(err)
	}
	results := poller.PollOnce(context.Background())
	if !results[0].Observed {
		t.Fatalf("result = %+v (want observed over HTTP)", results[0])
	}
	if !strings.Contains(sawAuth, "cp-secret-for-test") {
		t.Fatalf("CP credential did not ride the dial-out call (Authorization=%q)", sawAuth)
	}
	obs, _ := reg.Observation("node-a")
	if obs.Snapshot == nil || obs.Snapshot.SnapshotID != "snap-http" {
		t.Fatalf("observation = %+v", obs)
	}
}

func TestPollerRunStopsOnContext(t *testing.T) {
	reg, clock, _ := newTestRegistry(t)
	poller, err := NewPoller(reg, []Endpoint{{NodeID: "node-a", BaseURL: "http://a:8420"}},
		func(Endpoint) (Transport, error) {
			return fakeTransport{snap: testSnapshot("snap-a", clock.Now())}, nil
		}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { poller.Run(ctx, nil); close(done) }()
	deadline := time.After(2 * time.Second)
	for {
		if obs, ok := reg.Observation("node-a"); ok && obs.Reachable {
			break
		}
		select {
		case <-deadline:
			t.Fatal("initial poll did not observe node-a")
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop on context cancel")
	}
}
