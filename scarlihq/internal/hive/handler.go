package hive

// Minimal API surface for slice D. Mounted by main only when Hive
// is explicitly enabled; disabled, these routes do not exist.
//
// Two credential spaces, never mixed:
//   - profile/admin Bearer tokens (the ONE shared authenticator)
//     register/disable agents, list, and decide approvals;
//   - scoped hive agent tokens (hive_…) delegate, claim, finish
//     and use memory. An agent token is not a profile token and
//     resolves nowhere else; a profile token is not an agent.

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/MoZoHuJa/OS/scarlihq/internal/agentkernel"
	"github.com/MoZoHuJa/OS/scarlihq/internal/authlimit"
	"github.com/MoZoHuJa/OS/scarlihq/internal/memory"
	"github.com/MoZoHuJa/OS/scarlihq/internal/profiles"
)

type Handler struct {
	Svc     *Service
	Auth    *profiles.Authenticator
	Limiter *authlimit.Limiter
}

func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/hive/agents", h.agents)
	mux.HandleFunc("/api/hive/agents/disable", h.disable)
	mux.HandleFunc("/api/hive/tasks", h.tasks)
	mux.HandleFunc("/api/hive/tasks/approve", h.decide(true))
	mux.HandleFunc("/api/hive/tasks/reject", h.decide(false))
	mux.HandleFunc("/api/hive/whoami", h.whoami)
	mux.HandleFunc("/api/hive/delegate", h.delegate)
	mux.HandleFunc("/api/hive/inbox", h.inbox)
	mux.HandleFunc("/api/hive/tasks/claim", h.claim)
	mux.HandleFunc("/api/hive/tasks/complete", h.finish(true))
	mux.HandleFunc("/api/hive/tasks/fail", h.finish(false))
	mux.HandleFunc("/api/hive/memory/recall", h.memoryRecall)
	mux.HandleFunc("/api/hive/memory/capture", h.memoryCapture)
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func bearer(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	return ""
}

func (h *Handler) rateOK(w http.ResponseWriter, r *http.Request) bool {
	if h.Limiter != nil {
		if ok, retry := h.Limiter.Allow(r.RemoteAddr); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
			writeErr(w, http.StatusTooManyRequests, "too many failed authentication attempts")
			return false
		}
	}
	return true
}

// principal resolves a profile/admin token; a refusal is written.
func (h *Handler) principal(w http.ResponseWriter, r *http.Request) (*profiles.Principal, bool) {
	token := bearer(r)
	if token == "" || strings.HasPrefix(token, tokenPrefix) {
		writeErr(w, http.StatusUnauthorized, "missing profile Bearer token")
		return nil, false
	}
	if !h.rateOK(w, r) {
		return nil, false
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

// agent resolves a scoped hive token; a refusal is written.
func (h *Handler) agent(w http.ResponseWriter, r *http.Request) (*Agent, bool) {
	token := bearer(r)
	if !strings.HasPrefix(token, tokenPrefix) {
		writeErr(w, http.StatusUnauthorized, "missing hive agent token")
		return nil, false
	}
	if !h.rateOK(w, r) {
		return nil, false
	}
	a, ok := h.Svc.AuthenticateAgent(token)
	if !ok {
		if h.Limiter != nil {
			h.Limiter.Fail(r.RemoteAddr)
		}
		writeErr(w, http.StatusUnauthorized, "invalid or disabled agent token")
		return nil, false
	}
	if h.Limiter != nil {
		h.Limiter.Success(r.RemoteAddr)
	}
	return a, true
}

func decode(w http.ResponseWriter, r *http.Request, v interface{}) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}
	return true
}

func (h *Handler) agents(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	switch r.Method {
	case http.MethodGet:
		agents, err := h.Svc.ListAgents(p.Name, p.IsAdmin)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"agents": agents})
	case http.MethodPost:
		var in struct {
			ID           agentkernel.AgentID `json:"id"`
			Owner        string              `json:"owner"`
			Capabilities []Capability        `json:"capabilities"`
		}
		if !decode(w, r, &in) {
			return
		}
		owner := in.Owner
		if owner == "" {
			owner = p.Name
		}
		view, token, err := h.Svc.Register(p.Name, p.IsAdmin, in.ID, owner, in.Capabilities)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		// The scoped token is returned exactly once, here.
		writeJSON(w, http.StatusCreated, map[string]interface{}{"agent": view, "token": token})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (h *Handler) disable(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var in struct {
		ID agentkernel.AgentID `json:"id"`
	}
	if !decode(w, r, &in) {
		return
	}
	if err := h.Svc.Disable(p.Name, p.IsAdmin, in.ID); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "disabled"})
}

func (h *Handler) tasks(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	tasks, err := h.Svc.ListTasks(p.Name, p.IsAdmin)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"tasks": tasks})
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
		var in struct {
			TaskID string `json:"task_id"`
		}
		if !decode(w, r, &in) {
			return
		}
		task, err := h.Svc.Decide(p.Name, p.IsAdmin, in.TaskID, approve)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"task": task})
	}
}

func (h *Handler) whoami(w http.ResponseWriter, r *http.Request) {
	a, ok := h.agent(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"agent": a.view()})
}

func (h *Handler) delegate(w http.ResponseWriter, r *http.Request) {
	a, ok := h.agent(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var in struct {
		To             agentkernel.AgentID `json:"to"`
		Capability     Capability          `json:"capability"`
		Risk           Risk                `json:"risk"`
		Title          string              `json:"title"`
		Instruction    string              `json:"instruction"`
		EstimateTokens int64               `json:"estimate_tokens"`
	}
	if !decode(w, r, &in) {
		return
	}
	task, err := h.Svc.Delegate(a, in.To, in.Capability, in.Risk, in.Title, in.Instruction, in.EstimateTokens)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]interface{}{"task": task})
}

func (h *Handler) inbox(w http.ResponseWriter, r *http.Request) {
	a, ok := h.agent(w, r)
	if !ok {
		return
	}
	tasks, err := h.Svc.Inbox(a)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"tasks": tasks})
}

func (h *Handler) claim(w http.ResponseWriter, r *http.Request) {
	a, ok := h.agent(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var in struct {
		TaskID string `json:"task_id"`
	}
	if !decode(w, r, &in) {
		return
	}
	task, err := h.Svc.Claim(a, in.TaskID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"task": task})
}

func (h *Handler) finish(completed bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a, ok := h.agent(w, r)
		if !ok {
			return
		}
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var in struct {
			TaskID        string `json:"task_id"`
			ActualTokens  int64  `json:"actual_tokens"`
			ResultSummary string `json:"result_summary"`
		}
		if !decode(w, r, &in) {
			return
		}
		task, err := h.Svc.Finish(a, in.TaskID, completed, in.ActualTokens, in.ResultSummary)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"task": task})
	}
}

func (h *Handler) memoryRecall(w http.ResponseWriter, r *http.Request) {
	a, ok := h.agent(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var in struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if !decode(w, r, &in) {
		return
	}
	hits, err := h.Svc.MemoryRecall(r.Context(), a, in.Query, in.Limit)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if hits == nil {
		hits = []memory.RecallHit{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"hits": hits})
}

func (h *Handler) memoryCapture(w http.ResponseWriter, r *http.Request) {
	a, ok := h.agent(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var in struct {
		Title       string             `json:"title"`
		Content     string             `json:"content"`
		Sensitivity memory.Sensitivity `json:"sensitivity"`
	}
	if !decode(w, r, &in) {
		return
	}
	rec, err := h.Svc.MemoryCapture(r.Context(), a, in.Title, in.Content, in.Sensitivity)
	if err != nil && rec == nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]interface{}{"record": rec})
}
