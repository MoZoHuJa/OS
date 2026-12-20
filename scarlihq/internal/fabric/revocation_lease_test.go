package fabric

import (
	"context"
	"errors"
	"testing"
	"time"
)

type fakeWork struct {
	items   []LiveWork
	stopped []string
	audit   []string
	failID  string
}

func (f *fakeWork) ListLiveWork(context.Context) ([]LiveWork, error) { return f.items, nil }
func (f *fakeWork) StopWork(_ context.Context, id, _ string) error {
	if id == f.failID {
		return errors.New("stop refused")
	}
	f.stopped = append(f.stopped, id)
	return nil
}
func (f *fakeWork) RecordRevocation(_, allocationID string, _ RevocationPolicy, outcome string) {
	f.audit = append(f.audit, allocationID+":"+outcome)
}

func TestRevocationStopOnlyLiveWorkOnNode(t *testing.T) {
	f := &fakeWork{items: []LiveWork{
		{AllocationID: "a1", NodeID: "node-a", State: "RUNNING"},
		{AllocationID: "a2", NodeID: "node-a", State: "RESERVED"},
		{AllocationID: "a3", NodeID: "node-b", State: "RUNNING"},
		{AllocationID: "a4", NodeID: "node-a", State: "RELEASED"},
	}}
	e := &RevocationEffector{Lister: f, Stopper: f, Audit: f}
	report, err := e.Apply(context.Background(), "node-a", RevocationStop)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Stopped) != 2 || len(f.stopped) != 2 || len(f.audit) != 2 {
		t.Fatalf("report=%+v stopped=%v audit=%v", report, f.stopped, f.audit)
	}
}

func TestRevocationMarkOnlyAndFailureReporting(t *testing.T) {
	f := &fakeWork{failID: "a1", items: []LiveWork{{AllocationID: "a1", NodeID: "n", State: "RUNNING"}}}
	e := &RevocationEffector{Lister: f, Stopper: f, Audit: f}
	report, err := e.Apply(context.Background(), "n", RevocationMarkOnly)
	if err != nil || len(report.Marked) != 1 || len(f.stopped) != 0 {
		t.Fatalf("mark-only report=%+v err=%v", report, err)
	}
	report, err = e.Apply(context.Background(), "n", RevocationStop)
	if err != nil || len(report.Failed) != 1 {
		t.Fatalf("stop failure report=%+v err=%v", report, err)
	}
	if _, err := ParseRevocationPolicy("kill"); err == nil {
		t.Fatal("unknown policy accepted")
	}
	if _, err := (&RevocationEffector{Lister: f}).Apply(context.Background(), "n", RevocationStop); err == nil {
		t.Fatal("stop without stopper accepted")
	}
}

type fakeStatus bool

func (f fakeStatus) NodeActive(string) bool { return bool(f) }

func TestGuardNewWork(t *testing.T) {
	if err := GuardNewWork(fakeStatus(true), "node-a"); err != nil {
		t.Fatal(err)
	}
	if err := GuardNewWork(fakeStatus(false), "node-a"); !errors.Is(err, ErrNodeQuarantined) {
		t.Fatalf("err = %v", err)
	}
	if err := GuardNewWork(nil, "node-a"); err == nil {
		t.Fatal("nil status source accepted")
	}
}

type leaseFakeClock struct{ now time.Time }

func (c *leaseFakeClock) Now() time.Time { return c.now }

type fakeLeases struct {
	items   []LeaseItem
	renewed []string
}

func (f *fakeLeases) ListLeases(context.Context) ([]LeaseItem, error) { return f.items, nil }
func (f *fakeLeases) RenewBundleLease(id string, _ time.Duration) error {
	f.renewed = append(f.renewed, id)
	return nil
}

func TestLeaseRenewerWindowAndExpiry(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	f := &fakeLeases{items: []LeaseItem{
		{AllocationID: "due", State: "RUNNING", LeaseExpiry: now.Add(5 * time.Minute)},
		{AllocationID: "later", State: "RUNNING", LeaseExpiry: now.Add(50 * time.Minute)},
		{AllocationID: "dead", State: "RUNNING", LeaseExpiry: now.Add(-time.Minute)},
		{AllocationID: "done", State: "RELEASED", LeaseExpiry: now.Add(time.Minute)},
	}}
	r, err := NewLeaseRenewer(&leaseFakeClock{now}, f, f, time.Hour, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	report, err := r.Tick(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Renewed) != 1 || report.Renewed[0] != "due" {
		t.Fatalf("renewed = %v", report.Renewed)
	}
	if len(report.Expired) != 1 || report.Expired[0] != "dead" {
		t.Fatalf("expired = %v (must be reported, never renewed)", report.Expired)
	}
	if _, err := NewLeaseRenewer(&leaseFakeClock{now}, f, f, time.Minute, time.Hour); err == nil {
		t.Fatal("window >= ttl accepted")
	}
}
