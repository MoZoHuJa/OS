package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/MoZoHuJa/OS/scarlihq/internal/admission"
	"github.com/MoZoHuJa/OS/scarlihq/internal/lifecycle"
	"github.com/MoZoHuJa/OS/scarlihq/internal/workload"
)

// ComputeLifecycleTimeout bounds one start/stop operation (v21.0,
// audit V5): the host bridge allows 5m readiness + 6m client/server
// timeouts, so the API context must exceed them — the old 45s
// systematically failed slow model starts into CLEANUP_REQUIRED.
// Handlers also extend the per-request write deadline past it
// (http.ResponseController, the airuntime KPK-02 pattern); the
// server-wide 30s WriteTimeout default stays for every other surface.
const ComputeLifecycleTimeout = 6*time.Minute + 30*time.Second

// ConfigureCompute enables authenticated lifecycle endpoints. The principal is
// server configuration, never a caller-supplied field. Since the current dashboard
// uses one bearer token, this mode is suitable only for a single-principal deployment.
func (h *Handler) ConfigureCompute(manager *workload.Manager, principal string) error {
	if manager == nil || strings.TrimSpace(principal) == "" {
		return errors.New("api: compute manager and trusted principal are required")
	}
	h.computeManager = manager
	h.computePrincipal = strings.TrimSpace(principal)
	return nil
}

// ConfigureLifecycle attaches the joined lifecycle orchestrator
// (v21.0 intake + release driving). Nil = intake answers 503 and
// start/stop keep the direct workload path.
func (h *Handler) ConfigureLifecycle(o *lifecycle.Orchestrator) {
	h.lifecycle = o
}

type computeAllocationRequest struct {
	AllocationID string `json:"allocation_id"`
}

type computeAllocationResponse struct {
	Status       string `json:"status"`
	AllocationID string `json:"allocation_id,omitempty"`
	State        string `json:"state,omitempty"`
	WorkloadRef  string `json:"workload_ref,omitempty"`
	Owned        bool   `json:"owned,omitempty"`
}

func (h *Handler) computeStart(w http.ResponseWriter, r *http.Request) {
	h.computeLifecycle(w, r, true)
}

func (h *Handler) computeStop(w http.ResponseWriter, r *http.Request) {
	h.computeLifecycle(w, r, false)
}

func (h *Handler) computeLifecycle(w http.ResponseWriter, r *http.Request, start bool) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "use POST")
		return
	}
	if h.computeManager == nil || h.computePrincipal == "" {
		writeJSONError(w, http.StatusServiceUnavailable, "compute lifecycle is disabled")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var request computeAllocationRequest
	if err := decoder.Decode(&request); err != nil || strings.TrimSpace(request.AllocationID) == "" || len(request.AllocationID) > 128 {
		writeJSONError(w, http.StatusBadRequest, "invalid allocation request")
		return
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "request must contain exactly one JSON object")
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(ComputeLifecycleTimeout + 30*time.Second))
	ctx, cancel := context.WithTimeout(r.Context(), ComputeLifecycleTimeout)
	defer cancel()

	var result workload.Result
	var err error
	switch {
	case h.lifecycle != nil && start:
		result, err = h.lifecycle.Start(ctx, request.AllocationID)
	case h.lifecycle != nil:
		result, err = h.lifecycle.Stop(ctx, request.AllocationID)
	case start:
		result, err = h.computeManager.Start(ctx, request.AllocationID, h.computePrincipal)
	default:
		result, err = h.computeManager.Stop(ctx, request.AllocationID, h.computePrincipal)
	}
	if err != nil {
		switch {
		case errors.Is(err, workload.ErrOwnerMismatch):
			writeJSONError(w, http.StatusForbidden, "allocation is not owned by the configured principal")
		case errors.Is(err, workload.ErrInvalidState), errors.Is(err, workload.ErrInvalidAllocation):
			writeJSONError(w, http.StatusConflict, "allocation state or assignment does not permit this operation")
		case errors.Is(err, workload.ErrReconciliationRequired):
			writeJSONError(w, http.StatusServiceUnavailable, "lifecycle outcome requires reconciliation; do not retry blindly")
		default:
			writeJSONError(w, http.StatusConflict, "lifecycle operation rejected")
		}
		return
	}
	status := "running"
	if !start {
		// Cleanup is verified here. With the joined lifecycle the
		// bundle release is already requested (or completed for a
		// bundle-less allocation); RELEASED still requires the
		// governor's cleanup confirmation.
		if result.State == "RELEASED" {
			status = "released"
		} else {
			status = "cleanup_verified_reservation_pending"
		}
	}
	writeJSON(w, computeAllocationResponse{
		Status: status, AllocationID: result.AllocationID,
		State: string(result.State), WorkloadRef: result.WorkloadRef, Owned: result.WorkloadOwned,
	})
}

// computeIntake is the joined intake (v21.0, audit V6): admission ->
// allocation -> reservation bundle in one admin act. The body is the
// admission request plus optional task_type/priority. A refusal is
// data (200 + decision.allowed=false), like the admission surface.
func (h *Handler) computeIntake(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "use POST")
		return
	}
	if h.lifecycle == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "joined compute intake is disabled (requires compute + admission + reservation wiring)")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16384)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var body struct {
		Admission admission.AdmissionRequest `json:"admission"`
		TaskType  string                     `json:"task_type,omitempty"`
		Priority  string                     `json:"priority,omitempty"`
	}
	if err := decoder.Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "intake request malformed: "+err.Error())
		return
	}
	result, err := h.lifecycle.Intake(lifecycle.IntakeRequest{
		Admission: body.Admission, TaskType: body.TaskType, Priority: body.Priority,
	})
	if err != nil {
		writeJSONStatus(w, http.StatusConflict, map[string]interface{}{
			"status": "error", "message": err.Error(), "decision": result.Decision,
			"allocation_id": result.AllocationID,
		})
		return
	}
	writeJSON(w, map[string]interface{}{
		"decision": result.Decision, "allocation_id": result.AllocationID,
		"state": string(result.State), "replayed": result.Replayed,
	})
}
