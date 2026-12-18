package lifecycle

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoZoHuJa/OS/scarlihq/internal/admission"
	"github.com/MoZoHuJa/OS/scarlihq/internal/allocation"
	"github.com/MoZoHuJa/OS/scarlihq/internal/inventory"
	"github.com/MoZoHuJa/OS/scarlihq/internal/reservation"
	"github.com/MoZoHuJa/OS/scarlihq/internal/workload"
)

const (
	testPrincipal  = "agent.coder"
	testUserToken  = "user-token-0123456789abcdef0123456789"
	testReconToken = "reconciler-token-0123456789abcdef01"
	testGPUUUID    = "GPU-12345678-abcd-1234-abcd-123456789abc"
)

// fakeAdmission is a scriptable capacity hold.
type fakeAdmission struct {
	decision  admission.AdmissionDecision
	released  []string
	confirmed []string
	reconcile int
}

func (f *fakeAdmission) Admit(req admission.AdmissionRequest) admission.AdmissionDecision {
	return f.decision
}
func (f *fakeAdmission) Release(id string) (admission.Record, error) {
	for _, r := range f.released {
		if r == id {
			return admission.Record{}, errors.New("already released")
		}
	}
	f.released = append(f.released, id)
	return admission.Record{AdmissionID: id, Status: "RELEASED"}, nil
}
func (f *fakeAdmission) ConfirmStarted(id, principal string) (admission.Record, error) {
	f.confirmed = append(f.confirmed, id)
	return admission.Record{AdmissionID: id, Status: "ACTIVE"}, nil
}
func (f *fakeAdmission) Reconcile() int { return f.reconcile }

func allowedDecision() admission.AdmissionDecision {
	return admission.AdmissionDecision{
		Allowed: true, ReasonCode: admission.ReasonOK, AdmissionID: "adm-1",
		Assignment: &admission.ResourceAssignment{
			GPUs:  []admission.GPUAssignment{{GPUUUID: testGPUUUID, DeviceID: "gpu.nvidia.0", VRAMBytes: 1 << 30, Exclusive: true}},
			Ports: []int{30000},
		},
	}
}

// fakeDriver is the fake host-bridge.
type fakeDriver struct {
	startErr error
	stopErr  error
	started  int
	stopped  int
}

func (d *fakeDriver) Start(ctx context.Context, req workload.StartRequest) (workload.StartResult, error) {
	d.started++
	if d.startErr != nil {
		return workload.StartResult{}, d.startErr
	}
	return workload.StartResult{Ref: "container-1", Ready: true, Owned: true}, nil
}
func (d *fakeDriver) Stop(ctx context.Context, req workload.StopRequest) (workload.StopResult, error) {
	d.stopped++
	if d.stopErr != nil {
		return workload.StopResult{}, d.stopErr
	}
	return workload.StopResult{Verified: true}, nil
}

type stubInventory struct{}

func (stubInventory) GetSnapshot() reservation.InventorySnapshot {
	snap, err := reservation.NewInventorySnapshotFromInventory("test", time.Now().UTC(),
		[]inventory.GPU{{ID: "gpu.nvidia.0", UUID: testGPUUUID, Vendor: "nvidia", Healthy: true}},
		[]inventory.Runtime{{ID: "sglang", Enabled: true, Healthy: true, Port: 30000}},
		[]inventory.Model{{ID: "qwen3-14b-awq", Present: true}},
		[]int{30000})
	if err != nil {
		panic(err)
	}
	return snap
}

type stubCleanup struct{ verified bool }

func (s stubCleanup) VerifyCleanup(resourceID string, reconciler reservation.Identity) (reservation.CleanupEvidence, error) {
	return reservation.NewCleanupEvidence(resourceID, "op-1", time.Now().UTC(), s.verified, reconciler.Principal()), nil
}

type fixture struct {
	orch     *Orchestrator
	adm      *fakeAdmission
	driver   *fakeDriver
	store    *allocation.Store
	resMgr   *reservation.Manager
	allocDir string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	allocPath := filepath.Join(dir, "allocations.jsonl")
	store := allocation.NewStore(allocPath)
	identities, err := reservation.NewTokenIdentityProvider(
		map[string]string{testUserToken: testPrincipal},
		map[string]string{testReconToken: "system.reservation-governor"})
	if err != nil {
		t.Fatal(err)
	}
	resMgr, err := reservation.NewFileBackedManager(
		filepath.Join(dir, "reservations.jsonl"), allocPath,
		reservation.DefaultPolicy(), reservation.RealClock{},
		stubInventory{}, stubCleanup{verified: true}, identities)
	if err != nil {
		t.Fatal(err)
	}
	driver := &fakeDriver{}
	wl, err := workload.NewManager(store, driver)
	if err != nil {
		t.Fatal(err)
	}
	adm := &fakeAdmission{decision: allowedDecision()}
	orch, err := New(adm, resMgr, wl, store, Config{
		Principal: testPrincipal, ReservationUserToken: testUserToken,
		ReleaseTimeout: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{orch: orch, adm: adm, driver: driver, store: store, resMgr: resMgr, allocDir: dir}
}

func intakeReq(key string) IntakeRequest {
	return IntakeRequest{Admission: admission.AdmissionRequest{
		RequestID: "req-1", ModelID: "qwen3-14b-awq", BackendID: "sglang",
		IdempotencyKey: key,
	}}
}

// E2E: intake -> RESERVED -> start RUNNING -> stop RELEASING ->
// governor confirm -> RELEASED -> admission hold freed.
func TestJoinedLifecycleE2E(t *testing.T) {
	f := newFixture(t)
	res, err := f.orch.Intake(intakeReq("idem-1"))
	if err != nil {
		t.Fatalf("intake: %v", err)
	}
	if res.State != allocation.StateReserved || res.AllocationID == "" {
		t.Fatalf("intake state = %s id=%q", res.State, res.AllocationID)
	}
	record, err := f.store.Get(res.AllocationID)
	if err != nil {
		t.Fatal(err)
	}
	if record.AdmissionID != "adm-1" || record.AssignedGPU != "gpu.nvidia."+testGPUUUID || record.AssignedPort != 30000 {
		t.Fatalf("allocation not joined: %+v", record)
	}
	bundle, err := f.resMgr.ListByAllocation(res.AllocationID)
	if err != nil || len(bundle) != 4 {
		t.Fatalf("bundle = %d err=%v", len(bundle), err)
	}

	start, err := f.orch.Start(context.Background(), res.AllocationID)
	if err != nil || start.State != allocation.StateRunning {
		t.Fatalf("start: %+v err=%v", start, err)
	}
	if len(f.adm.confirmed) != 1 {
		t.Fatalf("admission confirm-started not called: %v", f.adm.confirmed)
	}

	stop, err := f.orch.Stop(context.Background(), res.AllocationID)
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if stop.State != allocation.StateReleasing {
		t.Fatalf("stop state = %s, want RELEASING (governor confirms)", stop.State)
	}
	bundle, _ = f.resMgr.ListByAllocation(res.AllocationID)
	for _, m := range bundle {
		if m.Status != reservation.StatusReleasing {
			t.Fatalf("bundle member %s = %s, want RELEASING", m.ResourceID, m.Status)
		}
		// Governor step: reconciler confirms with cleanup evidence.
		if _, err := f.resMgr.ConfirmRelease(m.ReservationID, testReconToken); err != nil {
			t.Fatalf("confirm %s: %v", m.ResourceID, err)
		}
	}
	record, _ = f.store.Get(res.AllocationID)
	if record.State != allocation.StateReleased || !record.CleanupVerified {
		t.Fatalf("after governor confirm: state=%s cleanup=%v", record.State, record.CleanupVerified)
	}
	if _, err := f.orch.ReconcileOnce(); err != nil {
		t.Fatal(err)
	}
	if len(f.adm.released) != 1 || f.adm.released[0] != "adm-1" {
		t.Fatalf("admission hold not freed: %v", f.adm.released)
	}
}

func TestIntakeIdempotentReplay(t *testing.T) {
	f := newFixture(t)
	first, err := f.orch.Intake(intakeReq("idem-dup"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.orch.Intake(intakeReq("idem-dup"))
	if err != nil {
		t.Fatal(err)
	}
	if !second.Replayed || second.AllocationID != first.AllocationID {
		t.Fatalf("replay = %+v, want same allocation", second)
	}
	records, _, err := f.store.Load()
	if err != nil || len(records) != 1 {
		t.Fatalf("allocations = %d err=%v, want 1", len(records), err)
	}
}

func TestIntakeDeniedCreatesNothing(t *testing.T) {
	f := newFixture(t)
	f.adm.decision = admission.AdmissionDecision{Allowed: false, ReasonCode: "capacity"}
	res, err := f.orch.Intake(intakeReq(""))
	if err != nil || res.Decision.Allowed || res.AllocationID != "" {
		t.Fatalf("denied intake = %+v err=%v", res, err)
	}
	records, _, _ := f.store.Load()
	if len(records) != 0 {
		t.Fatalf("denied intake created %d allocations", len(records))
	}
}

func TestIntakeReserveFailureRollsBackAdmission(t *testing.T) {
	f := newFixture(t)
	// Occupy the GPU first via a full intake, then a second intake
	// (new admission hold) must fail at bundle reserve and roll back.
	if _, err := f.orch.Intake(intakeReq("idem-a")); err != nil {
		t.Fatal(err)
	}
	f.adm.decision.AdmissionID = "adm-2"
	_, err := f.orch.Intake(intakeReq("idem-b"))
	if err == nil {
		t.Fatal("second intake on exclusive GPU must fail")
	}
	found := false
	for _, id := range f.adm.released {
		if id == "adm-2" {
			found = true
		}
	}
	if !found {
		t.Fatalf("admission hold adm-2 not rolled back: %v", f.adm.released)
	}
}

func TestStartFailureFailClosed(t *testing.T) {
	f := newFixture(t)
	res, err := f.orch.Intake(intakeReq("idem-start-fail"))
	if err != nil {
		t.Fatal(err)
	}
	f.driver.startErr = errors.New("bridge unreachable")
	if _, err := f.orch.Start(context.Background(), res.AllocationID); err == nil {
		t.Fatal("start must fail")
	}
	record, _ := f.store.Get(res.AllocationID)
	if record.State == allocation.StateRunning || record.State == allocation.StateReserved {
		t.Fatalf("failed start left state %s", record.State)
	}
	if len(f.adm.confirmed) != 0 {
		t.Fatal("confirm-started must not run after failed start")
	}
}

// Legacy bundle-less allocation: verified stop completes RELEASED
// directly instead of hanging in RELEASING.
func TestStopEmptyBundleCompletesRelease(t *testing.T) {
	f := newFixture(t)
	record := allocation.NewAllocation("alloc-legacy", "v1", "compute", "normal", testPrincipal)
	record.SelectedGPU, record.SelectedRuntime, record.SelectedModel = "gpu.nvidia.0", "sglang", "qwen3-14b-awq"
	record.AssignedGPU, record.AssignedRuntime, record.AssignedModel, record.AssignedPort =
		"gpu.nvidia.0", "sglang", "qwen3-14b-awq", 30000
	for _, step := range []allocation.State{
		allocation.StateValidating, allocation.StatePlanned, allocation.StateReserving,
		allocation.StateReserved, allocation.StateStarting, allocation.StateReady, allocation.StateRunning,
	} {
		if _, err := record.Transition(step, "legacy fixture"); err != nil {
			t.Fatal(err)
		}
	}
	record.WorkloadRef, record.WorkloadOwned = "container-legacy", true
	if err := f.store.Append(record); err != nil {
		t.Fatal(err)
	}
	stop, err := f.orch.Stop(context.Background(), "alloc-legacy")
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if stop.State != allocation.StateReleased {
		t.Fatalf("empty-bundle stop state = %s, want RELEASED", stop.State)
	}
}

// Stale RELEASING escalates to CLEANUP_REQUIRED with a reason.
func TestReconcilerEscalatesStaleReleasing(t *testing.T) {
	f := newFixture(t)
	res, err := f.orch.Intake(intakeReq("idem-stale"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.orch.Start(context.Background(), res.AllocationID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.orch.Stop(context.Background(), res.AllocationID); err != nil {
		t.Fatal(err)
	}
	// Age the RELEASING state past the timeout; governor never confirms.
	if err := f.store.Update(res.AllocationID, func(r *allocation.Allocation) error {
		r.StateChangedAt = time.Now().UTC().Add(-2 * time.Hour)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	report, err := f.orch.ReconcileOnce()
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Escalated) != 1 {
		t.Fatalf("escalated = %v", report.Escalated)
	}
	record, _ := f.store.Get(res.AllocationID)
	if record.State != allocation.StateCleanupRequired || !strings.Contains(record.LastError, "not confirmed within") {
		t.Fatalf("escalated record: state=%s err=%q", record.State, record.LastError)
	}
}
