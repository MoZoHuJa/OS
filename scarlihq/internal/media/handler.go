package media

// Minimal API surface for slice B. Mounted by main only when the
// media service is explicitly enabled; disabled, these routes do
// not exist. Profile/admin Bearer token only (the ONE shared
// authenticator). Bodies are decoded with DisallowUnknownFields:
// a caller trying to supply image/command/path/port/workflow is
// rejected by name. Jobs are profile-isolated; admin sees all.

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
	mux.HandleFunc("/api/media/models", h.models)
	mux.HandleFunc("/api/media/jobs", h.jobs)
	mux.HandleFunc("/api/media/jobs/cancel", h.cancel)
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

func (h *Handler) models(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	if _, ok := h.principal(w, r); !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": h.Svc.Inventory()})
}

func (h *Handler) jobs(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		jobs, err := h.Svc.Jobs(p.Name, p.IsAdmin)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"jobs": jobs})
	case http.MethodPost:
		var req SubmitRequest
		if !decodeStrict(w, r, &req) {
			return
		}
		job, err := h.Svc.Submit(r.Context(), p.Name, req)
		if errors.Is(err, ErrIdempotency) {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		status := http.StatusCreated
		if job.State == JobRefused {
			status = http.StatusOK // refusal is data, admission-style
		}
		writeJSON(w, status, job)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "GET or POST only")
	}
}

func (h *Handler) cancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if !decodeStrict(w, r, &req) {
		return
	}
	job, err := h.Svc.Cancel(p.Name, p.IsAdmin, req.ID)
	if errors.Is(err, ErrNotFound) {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, job)
}
