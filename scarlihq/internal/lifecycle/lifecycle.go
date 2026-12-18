// Package lifecycle joins the compute lifecycle end to end (v21.0,
// audit V6): admission -> allocation -> reservation bundle -> workload
// start -> verified stop -> bundle release -> admission release.
//
// Ledger model (the "one ledger" decision, documented in
// docs/adr or the v21.0 proposal): the ALLOCATION store is the
// lifecycle ledger — the single source of truth for allocation state,
// linked to the admission hold via Allocation.AdmissionID. The
// admission ledger remains the capacity authority for quantitative
// dimensions (VRAM/RAM/CPU/storage) and the reservation store the
// exclusivity authority for concrete resources (GPU device, runtime
// slot, model slot, port); physically merging the three stores would
// cross process/trust boundaries (scarlihq vs the host-side
// reservation governor, flock JSONL vs single-process JSON) for no
// consistency gain. Instead this package is the ONLY writer path that
// joins them, with compensating rollback on partial failure and a
// reconciler that escalates stale RELEASING allocations instead of
// letting them hang silently.
//
// Trust boundary: the orchestrator holds only the reservation USER
// token (reserve + request-release). Confirming a release still
// requires the governor's reconciler identity and its host-side
// cleanup verification — scarlihq never holds that token.
package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/MoZoHuJa/OS/scarlihq/internal/admission"
	"github.com/MoZoHuJa/OS/scarlihq/internal/allocation"
	"github.com/MoZoHuJa/OS/scarlihq/internal/reservation"
	"github.com/MoZoHuJa/OS/scarlihq/internal/workload"
)

// Admission is the capacity-hold surface the orchestrator needs.
type Admission interface {
	Admit(req admission.AdmissionRequest) admission.AdmissionDecision
	Release(admissionID string) (admission.Record, error)
	ConfirmStarted(admissionID, principal string) (admission.Record, error)
	Reconcile() int
}

// Reservations is the exclusivity-bundle surface (user identity only).
type Reservations interface {
	ReserveBundle(requests []reservation.ReserveRequest, token string) (*reservation.ReserveBundleResult, error)
	ListByAllocation(allocationID string) ([]*reservation.Reservation, error)
	RequestRelease(reservationID, token string) (*reservation.Reservation, error)
}

// Workload is the host-bridge start/stop surface.
type Workload interface {
	Start(ctx context.Context, allocationID, principal string) (workload.Result, error)
	Stop(ctx context.Context, allocationID, principal string) (workload.Result, error)
}

// Store is the allocation lifecycle ledger.
type Store interface {
	Append(a *allocation.Allocation) error
	Get(id string) (*allocation.Allocation, error)
	Load() (map[string]*allocation.Allocation, []error, error)
	Update(id string, modify func(*allocation.Allocation) error) error
}

// Config carries the orchestrator's identity and timing policy.
type Config struct {
	// Principal is the server-configured compute principal; it owns
	// every allocation created through intake.
	Principal string
	// ReservationUserToken authenticates Reserve/RequestRelease. It
	// must resolve (in the governor config) to Principal.
	ReservationUserToken string
	// LeaseTTL is the reservation bundle lease (policy: 30s..1h).
	// Zero means 1h, the policy maximum; the governor's reaper and
	// this package's reconciler keep it honest.
	LeaseTTL time.Duration
	// ReleaseTimeout bounds how long an allocation may sit in
	// RELEASING before the reconciler escalates it to
	// CLEANUP_REQUIRED with an explicit reason. Zero means 10m.
	ReleaseTimeout time.Duration
	// Now and NewID are injectable for tests.
	Now   func() time.Time
	NewID func() string
}

// Orchestrator is the joined lifecycle writer path.
type Orchestrator struct {
	admission    Admission
	reservations Reservations
	workload     Workload
	store        Store
	cfg          Config
}

func New(adm Admission, res Reservations, wl Workload, store Store, cfg Config) (*Orchestrator, error) {
	if adm == nil || res == nil || wl == nil || store == nil {
		return nil, errors.New("lifecycle: admission, reservations, workload and store are all required")
	}
	if strings.TrimSpace(cfg.Principal) == "" || strings.TrimSpace(cfg.ReservationUserToken) == "" {
		return nil, errors.New("lifecycle: principal and reservation user token are required")
	}
	if cfg.LeaseTTL == 0 {
		cfg.LeaseTTL = time.Hour
	}
	if cfg.ReleaseTimeout == 0 {
		cfg.ReleaseTimeout = 10 * time.Minute
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	if cfg.NewID == nil {
		cfg.NewID = newUUID
	}
	return &Orchestrator{admission: adm, reservations: res, workload: wl, store: store, cfg: cfg}, nil
}

// IntakeRequest is one joined intake: the admission request plus the
// allocation contract fields admission does not carry.
type IntakeRequest struct {
	Admission admission.AdmissionRequest
	TaskType  string
	Priority  string
}

// IntakeResult reports the joined outcome. When Decision.Allowed is
// false nothing was created (the refusal is data, admission-style).
type IntakeResult struct {
	Decision     admission.AdmissionDecision
	AllocationID string
	State        allocation.State
	Replayed     bool
}

// ErrUnsupportedAssignment marks an admission grant the single-GPU /
// single-port allocation schema cannot represent. Intake rolls the
// admission hold back; nothing is left half-created.
var ErrUnsupportedAssignment = errors.New("lifecycle: admission assignment exceeds the single-GPU/single-port allocation schema")

// Intake runs admission -> allocation(PLANNED) -> reservation bundle
// (RESERVED). Idempotent on Admission.IdempotencyKey: a replay
// returns the original allocation instead of double-booking capacity.
func (o *Orchestrator) Intake(req IntakeRequest) (IntakeResult, error) {
	admReq := req.Admission
	admReq.Principal = o.cfg.Principal
	if admReq.IdempotencyKey != "" {
		if existing, err := o.findByIdempotencyKey(admReq.IdempotencyKey); err != nil {
			return IntakeResult{}, err
		} else if existing != nil {
			return IntakeResult{AllocationID: existing.AllocationID, State: existing.State, Replayed: true,
				Decision: admission.AdmissionDecision{Allowed: true, ReasonCode: admission.ReasonOK, AdmissionID: existing.AdmissionID}}, nil
		}
	}
	decision := o.admission.Admit(admReq)
	if !decision.Allowed {
		return IntakeResult{Decision: decision}, nil
	}
	rollback := func(cause error) (IntakeResult, error) {
		if _, err := o.admission.Release(decision.AdmissionID); err != nil {
			return IntakeResult{Decision: decision}, fmt.Errorf("%w (admission rollback also failed: %v)", cause, err)
		}
		return IntakeResult{Decision: decision}, cause
	}
	gpuCount, portCount := 0, 0
	if decision.Assignment != nil {
		gpuCount, portCount = len(decision.Assignment.GPUs), len(decision.Assignment.Ports)
	}
	if gpuCount != 1 || portCount > 1 {
		return rollback(fmt.Errorf("%w: gpus=%d ports=%d", ErrUnsupportedAssignment, gpuCount, portCount))
	}
	gpu := decision.Assignment.GPUs[0]

	taskType := strings.TrimSpace(req.TaskType)
	if taskType == "" {
		taskType = "compute"
	}
	priority := strings.TrimSpace(req.Priority)
	if priority == "" {
		priority = "normal"
	}
	record := allocation.NewAllocation(o.cfg.NewID(), "v1", taskType, priority, o.cfg.Principal)
	record.RequestID = admReq.RequestID
	record.IDempotencyKey = admReq.IdempotencyKey
	record.AdmissionID = decision.AdmissionID
	record.SelectedGPU = gpu.DeviceID
	record.SelectedRuntime = admReq.BackendID
	record.SelectedModel = admReq.ModelID
	for _, step := range []allocation.State{allocation.StateValidating, allocation.StatePlanned} {
		if _, err := record.Transition(step, "joined intake v21.0"); err != nil {
			return rollback(err)
		}
	}
	if err := o.store.Append(record); err != nil {
		return rollback(fmt.Errorf("lifecycle: persist allocation: %w", err))
	}

	bundle := []reservation.ReserveRequest{
		{AllocationID: record.AllocationID, ResourceID: "gpu.nvidia." + gpu.GPUUUID, ResourceType: reservation.ResourceTypeGPUDevice},
		{AllocationID: record.AllocationID, ResourceID: "runtime." + strings.ToLower(admReq.BackendID), ResourceType: reservation.ResourceTypeRuntimeSlot},
		{AllocationID: record.AllocationID, ResourceID: "model." + strings.ToLower(admReq.ModelID), ResourceType: reservation.ResourceTypeModelSlot},
	}
	if len(decision.Assignment.Ports) == 1 {
		bundle = append(bundle, reservation.ReserveRequest{
			AllocationID: record.AllocationID,
			ResourceID:   fmt.Sprintf("port.%d", decision.Assignment.Ports[0]),
			ResourceType: reservation.ResourceTypePort,
		})
	}
	for i := range bundle {
		bundle[i].LeaseTTL = o.cfg.LeaseTTL
		bundle[i].IdempotencyKey = admReq.IdempotencyKey
	}
	if _, err := o.reservations.ReserveBundle(bundle, o.cfg.ReservationUserToken); err != nil {
		o.failAllocation(record.AllocationID, "reservation bundle failed at intake: "+err.Error())
		return rollback(fmt.Errorf("lifecycle: reserve bundle: %w", err))
	}
	after, err := o.store.Get(record.AllocationID)
	if err != nil {
		return IntakeResult{Decision: decision, AllocationID: record.AllocationID}, err
	}
	return IntakeResult{Decision: decision, AllocationID: record.AllocationID, State: after.State}, nil
}

// Start starts the workload and confirms the admission hold ACTIVE so
// lease expiry can never free capacity under a running workload.
func (o *Orchestrator) Start(ctx context.Context, allocationID string) (workload.Result, error) {
	result, err := o.workload.Start(ctx, allocationID, o.cfg.Principal)
	if err != nil {
		return result, err
	}
	record, err := o.store.Get(allocationID)
	if err == nil && record.AdmissionID != "" {
		if _, cerr := o.admission.ConfirmStarted(record.AdmissionID, o.cfg.Principal); cerr != nil {
			return result, fmt.Errorf("lifecycle: workload running but admission confirm-started failed (hold may expire): %w", cerr)
		}
	}
	return result, nil
}

// Stop stops the workload (verified by the driver) and then drives
// the release as far as the user identity may: bundle members get
// RequestRelease; the governor confirms with host-side cleanup
// evidence and completes RELEASED. A legacy allocation with no
// bundle and verified cleanup is completed here directly — it must
// not hang in RELEASING forever. The admission hold is released once
// the allocation is RELEASED (here, or by the reconciler later).
func (o *Orchestrator) Stop(ctx context.Context, allocationID string) (workload.Result, error) {
	result, err := o.workload.Stop(ctx, allocationID, o.cfg.Principal)
	if err != nil {
		return result, err
	}
	state, rerr := o.driveRelease(allocationID)
	result.State = state
	if rerr != nil {
		return result, rerr
	}
	return result, nil
}

// driveRelease requests bundle release / completes the empty-bundle
// case / releases the admission hold when RELEASED. It returns the
// allocation's current state.
func (o *Orchestrator) driveRelease(allocationID string) (allocation.State, error) {
	record, err := o.store.Get(allocationID)
	if err != nil {
		return "", err
	}
	bundle, err := o.reservations.ListByAllocation(allocationID)
	if err != nil {
		return record.State, fmt.Errorf("lifecycle: list bundle: %w", err)
	}
	if len(bundle) == 0 {
		if record.State == allocation.StateReleasing && record.CleanupVerified {
			if err := o.completeRelease(allocationID, "no reservation bundle; cleanup verified by workload stop"); err != nil {
				return record.State, err
			}
			return o.afterReleased(allocationID)
		}
		return record.State, nil
	}
	for _, member := range bundle {
		if member.Status == reservation.StatusReleased || member.Status == reservation.StatusReleasing {
			continue
		}
		if _, err := o.reservations.RequestRelease(member.ReservationID, o.cfg.ReservationUserToken); err != nil {
			return record.State, fmt.Errorf("lifecycle: request release of %s: %w", member.ReservationID, err)
		}
	}
	after, err := o.store.Get(allocationID)
	if err != nil {
		return record.State, err
	}
	if after.State == allocation.StateReleased {
		return o.afterReleased(allocationID)
	}
	return after.State, nil
}

func (o *Orchestrator) completeRelease(allocationID, reason string) error {
	return o.store.Update(allocationID, func(record *allocation.Allocation) error {
		if record.State == allocation.StateReleased {
			return nil
		}
		if record.State != allocation.StateReleasing || !record.CleanupVerified {
			return fmt.Errorf("lifecycle: allocation %s cannot complete release from %s (cleanup_verified=%v)",
				allocationID, record.State, record.CleanupVerified)
		}
		record.CleanupStatus = "verified"
		if _, err := record.Transition(allocation.StateReleased, reason); err != nil {
			return err
		}
		record.AssignedGPU, record.AssignedRuntime, record.AssignedModel = "", "", ""
		record.AssignedPort = 0
		record.LeaseID, record.LeaseExpiry = "", time.Time{}
		return nil
	})
}

// afterReleased releases the linked admission hold (idempotent: an
// already-closed hold is not an error here).
func (o *Orchestrator) afterReleased(allocationID string) (allocation.State, error) {
	record, err := o.store.Get(allocationID)
	if err != nil {
		return "", err
	}
	if record.AdmissionID != "" {
		if _, err := o.admission.Release(record.AdmissionID); err != nil {
			// Double release / already expired: the capacity is free
			// either way; surface only as state, not failure.
			_ = err
		}
	}
	return record.State, nil
}

// ReconcileReport summarizes one reconciler pass.
type ReconcileReport struct {
	AdmissionExpired int
	ReleaseDriven    []string
	Escalated        []string
	AdmissionFreed   []string
}

// ReconcileOnce is the in-process reconciler tick: sweep expired
// admission holds, drive RELEASING allocations (bundle release
// requests, empty-bundle completion, admission-hold freeing after
// governor-confirmed RELEASED), and escalate allocations stuck in
// RELEASING past ReleaseTimeout to CLEANUP_REQUIRED with an explicit
// reason — RELEASING never hangs silently.
func (o *Orchestrator) ReconcileOnce() (ReconcileReport, error) {
	report := ReconcileReport{AdmissionExpired: o.admission.Reconcile()}
	records, corrupt, err := o.store.Load()
	if err != nil {
		return report, err
	}
	if len(corrupt) > 0 {
		return report, fmt.Errorf("lifecycle: allocation store has %d corrupt records", len(corrupt))
	}
	now := o.cfg.Now()
	for _, record := range records {
		if record == nil {
			continue
		}
		switch record.State {
		case allocation.StateReleasing:
			state, derr := o.driveRelease(record.AllocationID)
			if derr == nil && state == allocation.StateReleased {
				report.ReleaseDriven = append(report.ReleaseDriven, record.AllocationID)
				continue
			}
			if now.Sub(record.StateChangedAt) > o.cfg.ReleaseTimeout {
				reason := fmt.Sprintf("release not confirmed within %s (governor cleanup confirmation pending or blocked); escalated by lifecycle reconciler", o.cfg.ReleaseTimeout)
				if derr != nil {
					reason += ": " + derr.Error()
				}
				if uerr := o.store.Update(record.AllocationID, func(r *allocation.Allocation) error {
					if r.State != allocation.StateReleasing {
						return nil
					}
					r.LastError = truncate(reason, 500)
					r.CleanupStatus = "pending"
					_, terr := r.Transition(allocation.StateCleanupRequired, truncate(reason, 500))
					return terr
				}); uerr == nil {
					report.Escalated = append(report.Escalated, record.AllocationID)
				}
			}
		case allocation.StateReleased:
			if record.AdmissionID != "" {
				if _, err := o.admission.Release(record.AdmissionID); err == nil {
					report.AdmissionFreed = append(report.AdmissionFreed, record.AllocationID)
				}
			}
		}
	}
	return report, nil
}

func (o *Orchestrator) findByIdempotencyKey(key string) (*allocation.Allocation, error) {
	records, corrupt, err := o.store.Load()
	if err != nil {
		return nil, err
	}
	if len(corrupt) > 0 {
		return nil, fmt.Errorf("lifecycle: allocation store has %d corrupt records", len(corrupt))
	}
	for _, record := range records {
		if record != nil && record.IDempotencyKey == key && record.Owner == o.cfg.Principal &&
			record.State != allocation.StateReleased && record.State != allocation.StateFailed {
			return record, nil
		}
	}
	return nil, nil
}

func (o *Orchestrator) failAllocation(allocationID, reason string) {
	_ = o.store.Update(allocationID, func(record *allocation.Allocation) error {
		record.LastError = truncate(reason, 500)
		switch record.State {
		case allocation.StatePlanned, allocation.StateReserving, allocation.StateRequested, allocation.StateValidating:
			_, err := record.Transition(allocation.StateFailed, truncate(reason, 500))
			return err
		}
		return nil
	})
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}
