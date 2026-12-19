package memory

// Minimal profile-gated API surface for slice A. Mounted by main
// only when memory is explicitly enabled; disabled, these routes
// do not exist. Identity is the ONE shared authenticator — the
// owning profile is derived from the token, never declared by the
// caller (an admin may act for a named profile explicitly).

import (
	"encoding/json"
	"net/http"
	"os"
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
	mux.HandleFunc("/api/memory/records", h.records)
	mux.HandleFunc("/api/memory/recall", h.recall)
	mux.HandleFunc("/api/memory/approve", h.approve)
	mux.HandleFunc("/api/memory/forget", h.forget)
	// Slice B pipeline + index operations, same opt-in surface.
	mux.HandleFunc("/api/memory/capture", h.capture)
	mux.HandleFunc("/api/memory/consolidate", h.consolidate)
	mux.HandleFunc("/api/memory/consolidate/retire", h.retire)
	mux.HandleFunc("/api/memory/index/rebuild", h.indexRebuild)
	mux.HandleFunc("/api/memory/index/verify", h.indexVerify)
	mux.HandleFunc("/api/memory/export", h.export)
	// Slice C ScarliNote UI: same opt-in registration — memory
	// disabled, the page does not exist either.
	mux.HandleFunc("/scarlinote", h.scarliNote)
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// principal resolves the Bearer token; a refusal is already written.
func (h *Handler) principal(w http.ResponseWriter, r *http.Request) (*profiles.Principal, bool) {
	auth := r.Header.Get("Authorization")
	token := ""
	if strings.HasPrefix(auth, "Bearer ") {
		token = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	if token == "" {
		writeErr(w, http.StatusUnauthorized, "missing Bearer token")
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

// scope is the profile a write lands in: the principal's own, or —
// admin only — an explicitly named profile.
func scope(p *profiles.Principal, declared string) (string, bool) {
	if declared == "" || declared == p.Name {
		return p.Name, true
	}
	if p.IsAdmin {
		return declared, true
	}
	return "", false
}

func (h *Handler) records(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		recs, err := h.Svc.ListVisible(p.Name, p.IsAdmin)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if recs == nil {
			recs = []*Record{}
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"records": recs})
	case http.MethodPost:
		var in struct {
			Profile     string      `json:"profile"`
			Kind        Kind        `json:"kind"`
			Sensitivity Sensitivity `json:"sensitivity"`
			Title       string      `json:"title"`
			Content     string      `json:"content"`
			Source      string      `json:"source"`
			SharedWith  []string    `json:"shared_with"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		owner, ok := scope(p, in.Profile)
		if !ok {
			writeErr(w, http.StatusForbidden, "a profile token writes only into its own memory scope")
			return
		}
		if in.Sensitivity == "" {
			in.Sensitivity = SensitivityNormal
		}
		rec, err := h.Svc.Remember(r.Context(), RememberInput{
			Profile: owner, Author: p.Name, Kind: in.Kind, Sensitivity: in.Sensitivity,
			Title: in.Title, Content: in.Content, Source: in.Source, SharedWith: in.SharedWith,
		})
		if err != nil && rec == nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		status := http.StatusCreated
		resp := map[string]interface{}{"record": rec}
		if err != nil { // stored in vault, indexing failed — say so
			resp["warning"] = err.Error()
		}
		writeJSON(w, status, resp)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "GET or POST")
	}
}

func (h *Handler) recall(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET")
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeErr(w, http.StatusBadRequest, "q is required")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	hits, err := h.Svc.Recall(r.Context(), p.Name, p.IsAdmin, q, limit)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if hits == nil {
		hits = []RecallHit{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"hits": hits})
}

func (h *Handler) approve(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST")
		return
	}
	var in struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil || in.ID == "" {
		writeErr(w, http.StatusBadRequest, "id is required")
		return
	}
	rec, err := h.Svc.Approve(r.Context(), p.Name, p.IsAdmin, in.ID)
	if err != nil && rec == nil {
		if os.IsNotExist(err) {
			writeErr(w, http.StatusNotFound, "record not found")
			return
		}
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	resp := map[string]interface{}{"record": rec}
	if err != nil {
		resp["warning"] = err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) forget(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST")
		return
	}
	var in struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil || in.ID == "" {
		writeErr(w, http.StatusBadRequest, "id is required")
		return
	}
	if err := h.Svc.Forget(r.Context(), p.Name, p.IsAdmin, in.ID); err != nil {
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"forgotten": true})
}

// decodeID reads the {"id": ...} body shared by approve/forget/retire.
func decodeID(w http.ResponseWriter, r *http.Request) (string, bool) {
	var in struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&in); err != nil || in.ID == "" {
		writeErr(w, http.StatusBadRequest, "id is required")
		return "", false
	}
	return in.ID, true
}

func (h *Handler) capture(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST")
		return
	}
	var in struct {
		Profile   string        `json:"profile"`
		SessionID string        `json:"session_id"`
		Source    string        `json:"source"`
		Items     []CaptureItem `json:"items"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	owner, ok := scope(p, in.Profile)
	if !ok {
		writeErr(w, http.StatusForbidden, "a profile token captures only into its own memory scope")
		return
	}
	res, err := h.Svc.Capture(r.Context(), CaptureInput{
		Profile: owner, Author: p.Name, SessionID: in.SessionID,
		Source: in.Source, Items: in.Items,
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (h *Handler) consolidate(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST")
		return
	}
	var in struct {
		Profile string   `json:"profile"`
		IDs     []string `json:"ids"`
		Title   string   `json:"title"`
		Content string   `json:"content"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	owner, ok := scope(p, in.Profile)
	if !ok {
		writeErr(w, http.StatusForbidden, "a profile token consolidates only its own memory scope")
		return
	}
	rec, err := h.Svc.ProposeConsolidation(r.Context(), p.Name, p.IsAdmin, owner, in.IDs, in.Title, in.Content)
	if err != nil && rec == nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	resp := map[string]interface{}{"record": rec, "status": "pending approval — originals untouched"}
	if err != nil {
		resp["warning"] = err.Error()
	}
	writeJSON(w, http.StatusCreated, resp)
}

func (h *Handler) retire(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST")
		return
	}
	id, ok := decodeID(w, r)
	if !ok {
		return
	}
	retired, err := h.Svc.RetireSuperseded(r.Context(), p.Name, p.IsAdmin, id)
	if err != nil {
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"retired": retired})
}

func (h *Handler) indexRebuild(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST")
		return
	}
	rep, err := h.Svc.RebuildIndex(r.Context(), p.Name, p.IsAdmin)
	if err != nil && rep == nil {
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	resp := map[string]interface{}{"report": rep}
	if err != nil {
		resp["warning"] = err.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) indexVerify(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET")
		return
	}
	rep, err := h.Svc.VerifyIndex(r.Context(), p.Name, p.IsAdmin)
	if err != nil {
		writeErr(w, http.StatusForbidden, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"report": rep})
}

func (h *Handler) export(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET")
		return
	}
	bundle, err := h.Svc.Export(p.Name, p.IsAdmin)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, bundle)
}
