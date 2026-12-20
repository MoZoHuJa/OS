package deploy

// Minimal API surface for slice A. Mounted by main only when deploy
// is explicitly enabled; disabled, these routes do not exist.
// Profile/admin Bearer tokens only (the ONE shared authenticator).
// Proposal bodies are decoded with DisallowUnknownFields: a caller
// trying to supply image/command/path/port is rejected by name.

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/MoZoHuJa/OS/scarlihq/internal/authlimit"
	"github.com/MoZoHuJa/OS/scarlihq/internal/profiles"
)

type Handler struct {
	Svc     *Service
	Auth    *profiles.Authenticator
	Limiter *authlimit.Limiter
}

func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/deploy/catalogue", h.catalogue)
	mux.HandleFunc("/api/deploy/services", h.services)
	mux.HandleFunc("/api/deploy/proposals", h.proposals)
	mux.HandleFunc("/api/deploy/proposals/approve", h.decide(true))
	mux.HandleFunc("/api/deploy/proposals/reject", h.decide(false))
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (h *Handler) principal(w http.ResponseWriter, r *http.Request) (*profiles.Principal, bool) {
	auth := r.Header.Get("Authorization")
	token := ""
	if strings.HasPrefix(auth, "Bearer ") {
		token = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	if token == "" {
		writeErr(w, http.StatusUnauthorized, "missing profile Bearer token")
		return nil, false
	}
	if h.Limiter != nil {
		if ok, retry := h.Limiter.Allow(r.RemoteAddr); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
			writeErr(w, http.StatusTooManyRequests, "too many failed authentication attempts")
			return nil, false
		}
	}
	p := h.Auth.ResolveToken(token)
	if p == nil {
		if h.Limiter != nil {
			h.Limiter.Fail(r.RemoteAddr)
		}
		writeErr(w, http.StatusUnauthorized, "invalid token")
		return nil, false
	}
	if h.Limiter != nil {
		h.Limiter.Success(r.RemoteAddr)
	}
	return p, true
}

func decodeStrict(w http.ResponseWriter, r *http.Request, v interface{}) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func (h *Handler) catalogue(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.principal(w, r); !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"services": h.Svc.Catalogue()})
}

func (h *Handler) services(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.principal(w, r); !ok {
		return
	}
	inst, err := h.Svc.InstalledServices()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"installed": inst})
}

func (h *Handler) proposals(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := h.Svc.Proposals()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"proposals": list})
	case http.MethodPost:
		var body struct {
			ServiceID      string    `json:"service_id"`
			Op             Operation `json:"op"`
			IdempotencyKey string    `json:"idempotency_key,omitempty"`
		}
		if !decodeStrict(w, r, &body) {
			return
		}
		prop, err := h.Svc.Propose(p.Name, body.ServiceID, body.Op, body.IdempotencyKey)
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, ErrUnknownSvc) {
				status = http.StatusNotFound
			}
			if errors.Is(err, ErrState) || errors.Is(err, ErrIdempotency) {
				status = http.StatusConflict
			}
			writeErr(w, status, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, prop)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (h *Handler) decide(approve bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := h.principal(w, r)
		if !ok {
			return
		}
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var body struct {
			ProposalID string `json:"proposal_id"`
		}
		if !decodeStrict(w, r, &body) {
			return
		}
		prop, err := h.Svc.Decide(r.Context(), p.Name, p.IsAdmin, body.ProposalID, approve)
		if err != nil {
			status := http.StatusBadRequest
			switch {
			case errors.Is(err, ErrNotAdmin):
				status = http.StatusForbidden
			case errors.Is(err, ErrNotPending), errors.Is(err, ErrState):
				status = http.StatusConflict
			case errors.Is(err, ErrNoExecutor):
				status = http.StatusServiceUnavailable
			}
			writeErr(w, status, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, prop)
	}
}
