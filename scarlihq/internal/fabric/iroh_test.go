package fabric

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoZoHuJa/OS/scarlihq/internal/inventory"
	"github.com/MoZoHuJa/OS/scarlihq/internal/nodeagent"
)

const testIrohID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestParseEndpointsIroh(t *testing.T) {
	eps, err := ParseEndpoints("node-a=iroh://" + testIrohID + ";node-b=http://192.168.1.10:8420")
	if err != nil {
		t.Fatal(err)
	}
	if len(eps) != 2 || eps[0].Scheme != "iroh" || eps[0].IrohNodeID != testIrohID || eps[1].Scheme != "http" {
		t.Fatalf("unexpected endpoints: %+v", eps)
	}
	if !HasIrohEndpoints(eps) {
		t.Fatal("HasIrohEndpoints false")
	}
	bad := []string{
		"node-a=iroh://xyz",
		"node-a=iroh://" + strings.ToUpper(testIrohID),
		"node-a=iroh://" + testIrohID + ":443",
		"node-a=iroh://" + testIrohID + "/path",
		"node-a=iroh://user@" + testIrohID,
		"node-a=iroh://" + testIrohID + "?relay=public",
		"node-a=iroh://" + testIrohID[:63],
	}
	for _, decl := range bad {
		if _, err := ParseEndpoints(decl); err == nil {
			t.Errorf("ParseEndpoints(%q) accepted, want refusal", decl)
		}
	}
}

func TestParseRelayPolicy(t *testing.T) {
	for decl, want := range map[string]string{
		"": "disabled", "disabled": "disabled", "public": "public",
		"self-hosted:https://relay.example:8443": "self-hosted:https://relay.example:8443",
	} {
		p, err := ParseRelayPolicy(decl)
		if err != nil || p.String() != want {
			t.Errorf("ParseRelayPolicy(%q) = %v, %v; want %s", decl, p, err, want)
		}
	}
	for _, decl := range []string{"auto", "self-hosted:http://relay.example", "self-hosted:", "public-relay"} {
		if _, err := ParseRelayPolicy(decl); err == nil {
			t.Errorf("ParseRelayPolicy(%q) accepted, want refusal", decl)
		}
	}
}

// stubSidecar serves the framed protocol on a Unix socket.
func stubSidecar(t *testing.T, handle func(req sidecarRequest) sidecarResponse) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "scarlix-iroh-test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "sidecar.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				var hdr [4]byte
				if _, err := io.ReadFull(conn, hdr[:]); err != nil {
					return
				}
				buf := make([]byte, binary.BigEndian.Uint32(hdr[:]))
				if _, err := io.ReadFull(conn, buf); err != nil {
					return
				}
				var req sidecarRequest
				if err := json.Unmarshal(buf, &req); err != nil {
					return
				}
				out, _ := json.Marshal(handle(req))
				binary.BigEndian.PutUint32(hdr[:], uint32(len(out)))
				conn.Write(append(hdr[:], out...))
			}(conn)
		}
	}()
	return path
}

func irohTransportFor(t *testing.T, socket string) Transport {
	t.Helper()
	factory, err := IrohTransportFactory(socket, "cp-secret-test", RelayPolicy{Mode: "disabled"}, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := factory(Endpoint{NodeID: "node-a", Scheme: "iroh", IrohNodeID: testIrohID})
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func TestIrohTransportRoundTrip(t *testing.T) {
	var seen []sidecarRequest
	socket := stubSidecar(t, func(req sidecarRequest) sidecarResponse {
		seen = append(seen, req)
		resp := sidecarResponse{Version: SidecarProtocolVersion, ID: req.ID, OK: true}
		switch req.Op {
		case "health":
			resp.Health = &nodeagent.HealthReport{NodeID: "node-a", Status: "ok"}
		case "inventory":
			resp.Inventory = &inventory.InventorySnapshotV2{}
		}
		return resp
	})
	tr := irohTransportFor(t, socket)
	health, err := tr.Health(context.Background())
	if err != nil || health.Status != "ok" {
		t.Fatalf("health = %+v, %v", health, err)
	}
	if _, err := tr.Inventory(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 {
		t.Fatalf("sidecar saw %d requests", len(seen))
	}
	for _, req := range seen {
		if req.CPSecret != "cp-secret-test" || req.ALPN != IrohALPN ||
			req.IrohNode != testIrohID || req.Relay != "disabled" || req.NodeID != "node-a" {
			t.Fatalf("request frame missing binding/credential/policy: %+v", req)
		}
	}
}

func TestIrohTransportRefusals(t *testing.T) {
	// Error response surfaces as typed AgentError.
	socket := stubSidecar(t, func(req sidecarRequest) sidecarResponse {
		return sidecarResponse{Version: SidecarProtocolVersion, ID: req.ID, OK: false,
			Error: &nodeagent.AgentError{Code: "unauthorized", Message: "bad credential"}}
	})
	if _, err := irohTransportFor(t, socket).Health(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "unauthorized") {
		t.Fatalf("error response = %v", err)
	}
	// ID mismatch refused.
	socket = stubSidecar(t, func(req sidecarRequest) sidecarResponse {
		return sidecarResponse{Version: SidecarProtocolVersion, ID: "deadbeef", OK: true,
			Health: &nodeagent.HealthReport{Status: "ok"}}
	})
	if _, err := irohTransportFor(t, socket).Health(context.Background()); err == nil {
		t.Fatal("id mismatch accepted")
	}
	// Missing sidecar socket = error, never a fallback.
	tr := irohTransportFor(t, filepath.Join(os.TempDir(), "scarlix-no-such-sidecar.sock"))
	if _, err := tr.Health(context.Background()); err == nil {
		t.Fatal("missing socket accepted")
	}
	// Factory fail-closed.
	if _, err := IrohTransportFactory("relative.sock", "s", RelayPolicy{}, time.Second); err == nil {
		t.Fatal("relative socket path accepted")
	}
	if _, err := IrohTransportFactory("/tmp/x.sock", "", RelayPolicy{}, time.Second); err == nil {
		t.Fatal("empty CP secret accepted")
	}
}

func TestMixedTransportFactory(t *testing.T) {
	mixed := MixedTransportFactory(HTTPTransportFactory("s", time.Second), nil)
	if _, err := mixed(Endpoint{NodeID: "node-a", Scheme: "iroh", IrohNodeID: testIrohID}); err == nil {
		t.Fatal("iroh endpoint without sidecar accepted (silent fallback risk)")
	}
	if _, err := mixed(Endpoint{NodeID: "node-b", Scheme: "http", BaseURL: "http://127.0.0.1:8420"}); err != nil {
		t.Fatal(err)
	}
}
