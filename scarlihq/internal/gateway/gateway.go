// Package gateway — the v21.2 own OpenAI-compatible inference gateway
// (roadmap §3.2, decisions 5A/6C/7A), first vertical slice.
//
// One gateway inside ScarliHQ replaces the LiteLLM role for clients:
// OpenAI-shaped endpoints (chat/completions/embeddings/models, SSE
// streaming), per-profile API keys bound to the existing identity
// system (profiles.Authenticator — never a shared master key), the
// enforced monthly budget ledger (reserve-before-forward, settle by
// reported usage, 429 on exhaustion, fail-closed without a ledger),
// and an audit record per request that never carries prompt content.
//
// Tier registry is 2+1 by construction: t1 (SGLang, vLLM profile) and
// t2 (BeeLlama/llama.cpp) are the production tiers; t3 (InferSSD) may
// be REGISTERED as experimental, but production routing refuses it —
// a model whose only tier is t3 is never forwarded. There is no cloud
// fallback: backend base URLs must pass the airt endpoint validation
// (loopback or single-label service name, explicit port, plain http),
// so a dotted public host is refused at config load, not at dial time.
// Failover t1 -> t2 happens only before the first response byte
// (transport error or backend 5xx); a stream that already started is
// never silently restarted on another tier.
//
// The gateway is opt-in: main registers its routes only when
// SCARLIHQ_GATEWAY_ENABLED=true with a valid config file. Disabled,
// the /v1/* surface does not exist.
package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MoZoHuJa/OS/scarlihq/internal/airt"
	"github.com/MoZoHuJa/OS/scarlihq/internal/authlimit"
	"github.com/MoZoHuJa/OS/scarlihq/internal/modelmeta"
	"github.com/MoZoHuJa/OS/scarlihq/internal/profiles"
)

// ConfigSchema is the versioned gateway config identity. An unknown
// schema is a named load error (fail-closed, the modelmeta discipline).
const ConfigSchema = "scarlix.gateway/v1"

// Tier names are a closed set: the 2+1 registry.
const (
	Tier1 = "t1"
	Tier2 = "t2"
	Tier3 = "t3" // InferSSD, experimental, production routing refuses
)

// Tier is one inference backend slot.
type Tier struct {
	// Engine names the serving stack: t1 sglang|vllm, t2
	// beellama|llamacpp, t3 infer_ssd. Validated closed per tier.
	Engine string `json:"engine"`
	// BaseURL is scheme://host:port (airt.Endpoint shape — loopback
	// or service name only; no cloud shape can be configured).
	BaseURL string `json:"base_url"`
	// Experimental must be true for t3 and false/absent for t1/t2.
	Experimental bool `json:"experimental,omitempty"`
}

// ModelManifest is the inline declaration a gateway config MAY carry
// as a cross-check against the models.d manifest the model references
// by manifest_id (v21.2 slice B): where the weights came from, at
// which revision, with which hash and licence. The manifest in
// models.d is the authority; a disagreeing inline declaration
// refuses routing.
type ModelManifest struct {
	Source   string `json:"source"`
	Revision string `json:"revision"`
	SHA256   string `json:"sha256"`
	License  string `json:"license"`
}

// Model is one client-facing model id routed to a tier. BackendModel
// is the id the backend actually serves (the LiteLLM config's hard
// lesson: alias != backend id). FallbackTier/FallbackModel declare
// the health failover target (production tiers only).
type Model struct {
	ID            string `json:"id"`
	Kind          string `json:"kind,omitempty"` // chat (default) | embedding
	Tier          string `json:"tier"`
	BackendModel  string `json:"backend_model"`
	FallbackTier  string `json:"fallback_tier,omitempty"`
	FallbackModel string `json:"fallback_model,omitempty"`
	// ManifestID references the models.d manifest (scarlix.model/v2)
	// backing this model. Required for production tiers: routing
	// requires a recorded, fingerprint-bound byte verification of a
	// production-eligible manifest (modelmeta gate) — a declared
	// shape alone no longer routes.
	ManifestID string `json:"manifest_id,omitempty"`
	// FallbackManifestID references the fallback weights' manifest
	// (different bytes, different manifest). Required with a
	// fallback; an unverified fallback is dropped from the plan.
	FallbackManifestID string         `json:"fallback_manifest_id,omitempty"`
	Manifest           *ModelManifest `json:"manifest,omitempty"`
}

// Config is the on-disk gateway configuration (JSON, strict fields).
type Config struct {
	Schema string          `json:"schema"`
	Tiers  map[string]Tier `json:"tiers"`
	Models []Model         `json:"models"`
}

var sha256Re = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

// Validate checks the closed config shape. Every refusal names the
// rule; nothing is best-effort parsed.
func (c *Config) Validate() error {
	if c.Schema != ConfigSchema {
		return fmt.Errorf("gateway: config schema %q is not %q", c.Schema, ConfigSchema)
	}
	if len(c.Tiers) == 0 {
		return fmt.Errorf("gateway: config declares no tiers")
	}
	engines := map[string][]string{
		Tier1: {"sglang", "vllm"},
		Tier2: {"beellama", "llamacpp"},
		Tier3: {"infer_ssd"},
	}
	for name, tier := range c.Tiers {
		allowed, ok := engines[name]
		if !ok {
			return fmt.Errorf("gateway: tier %q is not in the closed 2+1 registry (t1, t2, t3)", name)
		}
		engineOK := false
		for _, e := range allowed {
			if tier.Engine == e {
				engineOK = true
			}
		}
		if !engineOK {
			return fmt.Errorf("gateway: tier %s engine %q is not one of %v", name, tier.Engine, allowed)
		}
		if name == Tier3 && !tier.Experimental {
			return fmt.Errorf("gateway: tier t3 (InferSSD) must be declared experimental — production routing refuses it (decision 7A)")
		}
		if name != Tier3 && tier.Experimental {
			return fmt.Errorf("gateway: production tier %s must not be declared experimental", name)
		}
		if tier.BaseURL != "" {
			if err := airt.Endpoint(tier.BaseURL).Validate(); err != nil {
				return fmt.Errorf("gateway: tier %s base_url: %v", name, err)
			}
		} else if name != Tier3 {
			return fmt.Errorf("gateway: production tier %s requires base_url", name)
		}
	}
	if _, ok := c.Tiers[Tier1]; !ok {
		if _, ok := c.Tiers[Tier2]; !ok {
			return fmt.Errorf("gateway: at least one production tier (t1 or t2) is required")
		}
	}
	if len(c.Models) == 0 {
		return fmt.Errorf("gateway: config declares no models")
	}
	seen := map[string]bool{}
	for _, m := range c.Models {
		if m.ID == "" || seen[m.ID] {
			return fmt.Errorf("gateway: model id %q is empty or duplicated", m.ID)
		}
		seen[m.ID] = true
		if m.Kind != "" && m.Kind != "chat" && m.Kind != "embedding" {
			return fmt.Errorf("gateway: model %s kind %q is not chat|embedding", m.ID, m.Kind)
		}
		if _, ok := c.Tiers[m.Tier]; !ok {
			return fmt.Errorf("gateway: model %s routes to undeclared tier %q", m.ID, m.Tier)
		}
		if m.BackendModel == "" {
			return fmt.Errorf("gateway: model %s requires backend_model (the id the backend serves)", m.ID)
		}
		if m.FallbackTier != "" {
			if m.FallbackTier == Tier3 {
				return fmt.Errorf("gateway: model %s fallback tier t3 is experimental — failover never lands on InferSSD", m.ID)
			}
			if _, ok := c.Tiers[m.FallbackTier]; !ok {
				return fmt.Errorf("gateway: model %s fallback tier %q is undeclared", m.ID, m.FallbackTier)
			}
			if m.FallbackTier == m.Tier {
				return fmt.Errorf("gateway: model %s fallback tier equals its primary tier", m.ID)
			}
			if m.FallbackModel == "" {
				return fmt.Errorf("gateway: model %s declares fallback_tier without fallback_model", m.ID)
			}
		}
		if m.Tier != Tier3 {
			// A production model must reference a models.d manifest
			// (roadmap §3.2: manifest_status "none" for production
			// models ends). Whether that manifest is production-
			// eligible AND byte-verified is the runtime gate
			// (Deps.ManifestGate) — config validity is the reference.
			if m.ManifestID == "" {
				return fmt.Errorf("gateway: production model %s requires manifest_id (a models.d manifest; inline declaration alone does not route)", m.ID)
			}
			if m.FallbackTier != "" && m.FallbackManifestID == "" {
				return fmt.Errorf("gateway: model %s declares a fallback without fallback_manifest_id (fallback weights need their own verified manifest)", m.ID)
			}
			if m.Manifest != nil {
				if err := m.Manifest.validate(); err != nil {
					return fmt.Errorf("gateway: model %s manifest: %v", m.ID, err)
				}
			}
		} else if m.Manifest != nil {
			if err := m.Manifest.validate(); err != nil {
				return fmt.Errorf("gateway: model %s manifest: %v", m.ID, err)
			}
		}
	}
	return nil
}

func (m *ModelManifest) validate() error {
	if m.Source == "" || m.Revision == "" || m.License == "" {
		return fmt.Errorf("source, revision and license are required")
	}
	if !sha256Re.MatchString(m.SHA256) {
		return fmt.Errorf("sha256 must be 64 hex characters")
	}
	return nil
}

// LoadConfig reads and validates the gateway config file (strict JSON:
// unknown fields are named errors, never silently ignored).
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("gateway: reading config %s: %v", path, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var cfg Config
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("gateway: parsing config %s: %v", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// AuditRecord is one gateway request's audit entry. It deliberately
// has NO prompt/response content fields — the record proves who asked
// for what model on which tier at what cost, never what was said.
type AuditRecord struct {
	Time      time.Time `json:"time"`
	Profile   string    `json:"profile"`
	Endpoint  string    `json:"endpoint"`
	Model     string    `json:"model,omitempty"`
	Tier      string    `json:"tier,omitempty"`
	Decision  string    `json:"decision"` // primary|failover|health_skip|refused|auth_denied
	Outcome   string    `json:"outcome"`  // ok|backend_error|stream_error|quota|...
	Status    int       `json:"status"`
	Tokens    int64     `json:"tokens,omitempty"` // settled usage, 0 = unknown
	Stream    bool      `json:"stream,omitempty"`
	LatencyMS int64     `json:"latency_ms"`
}

// Deps are the gateway's collaborators, all existing ScarliHQ
// mechanisms: the identity-bound authenticator, the shared failed-auth
// limiter (v21.0), and the enforced budget ledger. Budget may be nil
// only when no profile declares a monthly budget — a budgeted profile
// without a ledger is refused 503 (fail-closed).
type Deps struct {
	Auth    *profiles.Authenticator
	Limiter *authlimit.Limiter
	Budget  *profiles.BudgetLedger
	// Audit receives every record; nil = structured log line.
	Audit func(AuditRecord)
	// Client forwards to backends; nil = no-proxy, no-redirect client
	// with a response-header timeout (streams may run long).
	Client *http.Client
	// HealthCooldown is how long a failed tier is skipped when a
	// fallback exists. Zero = 30s.
	HealthCooldown time.Duration
	Now            func() time.Time
	// ManifestGate answers the production-manifest gate for a
	// manifest_id (modelmeta.ProductionManifestGate in production:
	// production-eligible manifest + recorded, fingerprint-bound
	// byte verification). Nil = nothing is verified (fail-closed:
	// production models are neither offered nor routed).
	ManifestGate func(manifestID string) modelmeta.GateResult
}

// Handler serves the OpenAI-compatible surface.
type Handler struct {
	cfg    *Config
	models map[string]Model
	deps   Deps
	client *http.Client
	now    func() time.Time
	mu     sync.Mutex
	until  map[string]time.Time // tier -> unhealthy until
}

// New validates the config and dependencies. Auth is required: the
// gateway never serves unauthenticated, and per-profile keys are the
// only keys (the household token resolves to the admin principal via
// the same authenticator — there is no gateway master key).
func New(cfg *Config, deps Deps) (*Handler, error) {
	if cfg == nil {
		return nil, fmt.Errorf("gateway: config is required")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if deps.Auth == nil {
		return nil, fmt.Errorf("gateway: the profiles authenticator is required (per-profile keys, no master key)")
	}
	h := &Handler{cfg: cfg, models: map[string]Model{}, deps: deps, until: map[string]time.Time{}}
	for _, m := range cfg.Models {
		h.models[m.ID] = m
	}
	h.client = deps.Client
	if h.client == nil {
		h.client = &http.Client{
			Transport: &http.Transport{
				Proxy:                 nil, // never ambient proxy: local stack only
				ResponseHeaderTimeout: 60 * time.Second,
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse // a redirect is a backend error, not a route
			},
		}
	}
	h.now = deps.Now
	if h.now == nil {
		h.now = time.Now
	}
	if h.deps.HealthCooldown <= 0 {
		h.deps.HealthCooldown = 30 * time.Second
	}
	return h, nil
}

// RegisterRoutes mounts the /v1 surface. Called by main only when the
// gateway is explicitly enabled — disabled means these routes do not
// exist (404), the opt-in discipline of every ScarliHQ surface.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/v1/chat/completions", h.serve("chat"))
	mux.HandleFunc("/v1/completions", h.serve("chat"))
	mux.HandleFunc("/v1/embeddings", h.serve("embedding"))
	mux.HandleFunc("/v1/models", h.modelsList)
}

// --- OpenAI error shape -------------------------------------------------

func writeOpenAIError(w http.ResponseWriter, status int, typ, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"error": map[string]interface{}{
			"message": message,
			"type":    typ,
			"param":   nil,
			"code":    code,
		},
	})
}

// --- auth ---------------------------------------------------------------

// authenticate resolves the Bearer key to a principal + profile policy
// through the ONE shared authorization function. Returns false when a
// refusal was already written (and audited by the caller via rec).
func (h *Handler) authenticate(w http.ResponseWriter, r *http.Request, rec *AuditRecord) (*profiles.Profile, bool) {
	auth := r.Header.Get("Authorization")
	token := ""
	if strings.HasPrefix(auth, "Bearer ") {
		token = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	if token == "" {
		rec.Decision, rec.Outcome, rec.Status = "auth_denied", "unauthorized", http.StatusUnauthorized
		writeOpenAIError(w, http.StatusUnauthorized, "invalid_request_error", "invalid_api_key",
			"missing API key (use Authorization: Bearer <per-profile key>)")
		return nil, false
	}
	if h.deps.Limiter != nil {
		if ok, retry := h.deps.Limiter.Allow(r.RemoteAddr); !ok {
			secs := int(retry.Round(time.Second) / time.Second)
			if secs < 1 {
				secs = 1
			}
			w.Header().Set("Retry-After", fmt.Sprint(secs))
			rec.Decision, rec.Outcome, rec.Status = "auth_denied", "auth_rate_limited", http.StatusTooManyRequests
			writeOpenAIError(w, http.StatusTooManyRequests, "rate_limit_error", "auth_rate_limited",
				"too many failed authentication attempts — retry later")
			return nil, false
		}
	}
	principal := h.deps.Auth.ResolveToken(token)
	if principal == nil {
		if h.deps.Limiter != nil {
			h.deps.Limiter.Fail(r.RemoteAddr)
		}
		rec.Decision, rec.Outcome, rec.Status = "auth_denied", "unauthorized", http.StatusUnauthorized
		writeOpenAIError(w, http.StatusUnauthorized, "invalid_request_error", "invalid_api_key", "invalid API key")
		return nil, false
	}
	if h.deps.Limiter != nil {
		h.deps.Limiter.Success(r.RemoteAddr)
	}
	rec.Profile = principal.Name
	profile, decision := h.deps.Auth.Authorize(principal, "", "gateway")
	if decision.Deny != nil {
		rec.Decision, rec.Outcome, rec.Status = "refused", "profile_unavailable", http.StatusForbidden
		writeOpenAIError(w, http.StatusForbidden, "invalid_request_error", "profile_unavailable", decision.Deny.Error())
		return nil, false
	}
	if profile != nil {
		rec.Profile = profile.Name
	}
	return profile, true
}

func (h *Handler) audit(rec AuditRecord, start time.Time) {
	rec.Time = h.now().UTC()
	rec.LatencyMS = time.Since(start).Milliseconds()
	if h.deps.Audit != nil {
		h.deps.Audit(rec)
		return
	}
	// Structured audit line — identity/model/tier/cost, never content.
	log.Printf("AUDIT gateway profile=%s endpoint=%s model=%s tier=%s decision=%s outcome=%s status=%d tokens=%d stream=%v latency_ms=%d",
		rec.Profile, rec.Endpoint, rec.Model, rec.Tier, rec.Decision, rec.Outcome, rec.Status, rec.Tokens, rec.Stream, rec.LatencyMS)
}

// --- manifest gate (v21.2 slice B) --------------------------------------

// manifestGate evaluates one attempt's manifest: the models.d gate
// (production-eligible + recorded byte verification), the tier
// engine declared in the manifest's supported_backends, and — for
// the primary — the optional inline declaration cross-check. Any
// failure is a named refusal; there is no declared-but-unverified
// production route.
func (h *Handler) manifestGate(m Model, tierName, manifestID string, primary bool) (bool, string) {
	if h.deps.ManifestGate == nil {
		return false, "no manifest gate wired — production models fail closed until models.d verification is available"
	}
	g := h.deps.ManifestGate(manifestID)
	if !g.Verified() {
		return false, fmt.Sprintf("manifest %q status %s: %s", manifestID, g.Status, g.Reason)
	}
	engine := h.cfg.Tiers[tierName].Engine
	engineOK := false
	for _, b := range g.SupportedBackends {
		if b == engine {
			engineOK = true
		}
	}
	if !engineOK {
		return false, fmt.Sprintf("manifest %q does not declare engine %q in supported_backends %v (engine profiles are declared, never assumed)", manifestID, engine, g.SupportedBackends)
	}
	if primary && m.Manifest != nil {
		decl := m.Manifest
		if decl.Source != g.Source || decl.Revision != g.Revision ||
			decl.License != g.License || !strings.EqualFold(decl.SHA256, g.CheckpointSHA256) {
			return false, fmt.Sprintf("inline manifest declaration disagrees with models.d manifest %q (source/revision/license/sha256) — the manifest is the authority, fix the gateway config", manifestID)
		}
	}
	return true, ""
}

// --- /v1/models ---------------------------------------------------------

func (h *Handler) modelsList(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rec := AuditRecord{Endpoint: r.URL.Path}
	defer func() { h.audit(rec, start) }()
	if r.Method != http.MethodGet {
		rec.Decision, rec.Outcome, rec.Status = "refused", "method_not_allowed", http.StatusMethodNotAllowed
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "GET required")
		return
	}
	if _, ok := h.authenticate(w, r, &rec); !ok {
		return
	}
	ids := make([]string, 0, len(h.models))
	for id, m := range h.models {
		if m.Tier == Tier3 {
			continue // experimental models are not offered to clients
		}
		if ok, _ := h.manifestGate(m, m.Tier, m.ManifestID, true); !ok {
			continue // unverified production models are not offered
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	data := make([]map[string]interface{}, 0, len(ids))
	for _, id := range ids {
		m := h.models[id]
		data = append(data, map[string]interface{}{
			"id": id, "object": "model", "created": 0, "owned_by": "scarlix",
			"scarlix_tier": m.Tier, "scarlix_manifest_status": "verified",
		})
	}
	rec.Decision, rec.Outcome, rec.Status = "primary", "ok", http.StatusOK
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"object": "list", "data": data})
}

// --- forwarding ---------------------------------------------------------

const (
	maxRequestBytes  = 16 << 20
	maxResponseBytes = 32 << 20
)

type attempt struct {
	tier         string
	backendModel string
	decision     string
}

func (h *Handler) tierHealthy(tier string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	until, ok := h.until[tier]
	return !ok || h.now().After(until)
}

func (h *Handler) markTier(tier string, healthy bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if healthy {
		delete(h.until, tier)
	} else {
		h.until[tier] = h.now().Add(h.deps.HealthCooldown)
	}
}

// planAttempts orders the routing attempts: primary first, declared
// fallback second; a primary inside its health cooldown is skipped
// when a fallback exists (health-aware routing, audited as such).
func (h *Handler) planAttempts(m Model) []attempt {
	primary := attempt{tier: m.Tier, backendModel: m.BackendModel, decision: "primary"}
	if m.FallbackTier == "" {
		return []attempt{primary}
	}
	if ok, _ := h.manifestGate(m, m.FallbackTier, m.FallbackManifestID, false); !ok {
		// Unverified fallback weights never receive traffic; the
		// primary stands alone rather than failing over to bytes
		// nobody verified.
		return []attempt{primary}
	}
	fallback := attempt{tier: m.FallbackTier, backendModel: m.FallbackModel, decision: "failover"}
	if !h.tierHealthy(m.Tier) && h.tierHealthy(m.FallbackTier) {
		fallback.decision = "health_skip"
		return []attempt{fallback, primary}
	}
	return []attempt{primary, fallback}
}

func (h *Handler) serve(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := AuditRecord{Endpoint: r.URL.Path}
		defer func() { h.audit(rec, start) }()

		if r.Method != http.MethodPost {
			rec.Decision, rec.Outcome, rec.Status = "refused", "method_not_allowed", http.StatusMethodNotAllowed
			writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "POST required")
			return
		}
		profile, ok := h.authenticate(w, r, &rec)
		if !ok {
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes+1))
		if err != nil || len(body) > maxRequestBytes {
			rec.Decision, rec.Outcome, rec.Status = "refused", "invalid_request", http.StatusBadRequest
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "request body unreadable or too large")
			return
		}
		var req map[string]json.RawMessage
		if err := json.Unmarshal(body, &req); err != nil {
			rec.Decision, rec.Outcome, rec.Status = "refused", "invalid_request", http.StatusBadRequest
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "request body must be a JSON object")
			return
		}
		var modelID string
		_ = json.Unmarshal(req["model"], &modelID)
		rec.Model = modelID
		model, known := h.models[modelID]
		if modelID == "" || !known {
			rec.Decision, rec.Outcome, rec.Status = "refused", "model_not_found", http.StatusNotFound
			writeOpenAIError(w, http.StatusNotFound, "invalid_request_error", "model_not_found",
				fmt.Sprintf("model %q is not served by this gateway (see GET /v1/models)", modelID))
			return
		}
		modelKind := model.Kind
		if modelKind == "" {
			modelKind = "chat"
		}
		if modelKind != kind {
			rec.Decision, rec.Outcome, rec.Status = "refused", "model_kind_mismatch", http.StatusBadRequest
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "model_kind_mismatch",
				fmt.Sprintf("model %q is a %s model, not usable on this endpoint", modelID, modelKind))
			return
		}
		if model.Tier == Tier3 {
			// Decision 7A: InferSSD is registered experimental and
			// production routing refuses it — no forwarding, no
			// silent substitute tier, no cloud.
			rec.Tier = Tier3
			rec.Decision, rec.Outcome, rec.Status = "refused", "experimental_tier_disabled", http.StatusServiceUnavailable
			writeOpenAIError(w, http.StatusServiceUnavailable, "invalid_request_error", "experimental_tier_disabled",
				"model routes to the experimental InferSSD tier (t3), which production routing refuses")
			return
		}
		if ok, reason := h.manifestGate(model, model.Tier, model.ManifestID, true); !ok {
			rec.Tier = model.Tier
			rec.Decision, rec.Outcome, rec.Status = "refused", "model_manifest_unverified", http.StatusServiceUnavailable
			writeOpenAIError(w, http.StatusServiceUnavailable, "server_error", "model_manifest_unverified",
				fmt.Sprintf("model %q is not backed by a verified production manifest — %s", modelID, reason))
			return
		}
		var stream bool
		_ = json.Unmarshal(req["stream"], &stream)
		rec.Stream = stream

		// Budget: reserve BEFORE forwarding. A budgeted profile
		// without a ledger fails closed — unlike the informational
		// degradation on /api/ai/chat, the gateway is the client
		// surface LiteLLM's budgets are replaced by.
		estimate := estimateTokens(req, kind)
		var reservation *profiles.Reservation
		if profile != nil && !profile.TokenBudget.Unlimited && profile.TokenBudget.Monthly > 0 {
			if h.deps.Budget == nil {
				rec.Decision, rec.Outcome, rec.Status = "refused", "budget_ledger_unavailable", http.StatusServiceUnavailable
				writeOpenAIError(w, http.StatusServiceUnavailable, "server_error", "budget_ledger_unavailable",
					"profile declares a monthly token budget but no budget ledger is configured (fail closed)")
				return
			}
			res, rerr := h.deps.Budget.Reserve(profile.Name, profile.TokenBudget.Monthly, estimate, h.now().UTC())
			if rerr != nil {
				if errors.Is(rerr, profiles.ErrQuotaExceeded) {
					rec.Decision, rec.Outcome, rec.Status = "refused", "quota_exceeded", http.StatusTooManyRequests
					state := h.deps.Budget.State(profile.Name, profile.TokenBudget.Monthly, h.now().UTC())
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusTooManyRequests)
					_ = json.NewEncoder(w).Encode(map[string]interface{}{
						"error": map[string]interface{}{
							"message": rerr.Error(), "type": "insufficient_quota",
							"param": nil, "code": "insufficient_quota",
						},
						"quota": state,
					})
					return
				}
				rec.Decision, rec.Outcome, rec.Status = "refused", "budget_ledger_unavailable", http.StatusServiceUnavailable
				writeOpenAIError(w, http.StatusServiceUnavailable, "server_error", "budget_ledger_unavailable", rerr.Error())
				return
			}
			reservation = res
		}
		settle := func(actual int64) {
			rec.Tokens = actual
			if reservation != nil {
				if serr := reservation.Settle(actual, modelID, h.now().UTC()); serr != nil {
					log.Printf("gateway: budget settle failed for profile %s: %v", rec.Profile, serr)
				}
			}
		}
		release := func() {
			if reservation != nil {
				_ = reservation.Release()
			}
		}

		attempts := h.planAttempts(model)
		var lastErr string
		for i, att := range attempts {
			rec.Tier = att.tier
			rec.Decision = att.decision
			status, tokens, outcome, retryable := h.forward(w, r, req, modelID, att, stream)
			if outcome == "ok" {
				h.markTier(att.tier, true)
				rec.Outcome, rec.Status = "ok", status
				if tokens > 0 {
					settle(tokens)
				} else {
					settle(estimate) // provider reported no usage: the estimate stands
				}
				return
			}
			if outcome == "stream_error" {
				// Bytes already reached the client: NEVER fail over
				// mid-stream. Partial usage is unknown; the
				// reservation estimate stands.
				h.markTier(att.tier, false)
				rec.Outcome, rec.Status = "stream_error", status
				settle(estimate)
				return
			}
			if outcome == "client_error" {
				// Backend 4xx: the request is at fault, another tier
				// would refuse it too. Not billed.
				rec.Outcome, rec.Status = "client_error", status
				release()
				return
			}
			// backend_error before the first byte: failover is safe.
			h.markTier(att.tier, false)
			lastErr = outcome
			if !retryable || i == len(attempts)-1 {
				rec.Outcome, rec.Status = "backend_error", http.StatusBadGateway
				release()
				writeOpenAIError(w, http.StatusBadGateway, "server_error", "backend_unavailable",
					fmt.Sprintf("inference backend unavailable (%s) — no cloud fallback is configured", lastErr))
				return
			}
		}
	}
}

// forward performs one attempt. It writes the client response only on
// success, client_error, or a started stream; a retryable backend
// error writes nothing, so the caller may fail over cleanly.
func (h *Handler) forward(w http.ResponseWriter, r *http.Request, req map[string]json.RawMessage, modelID string, att attempt, stream bool) (status int, tokens int64, outcome string, retryable bool) {
	tier := h.cfg.Tiers[att.tier]
	out := make(map[string]json.RawMessage, len(req))
	for k, v := range req {
		out[k] = v
	}
	backendModel, _ := json.Marshal(att.backendModel)
	out["model"] = backendModel
	payload, err := json.Marshal(out)
	if err != nil {
		return 0, 0, "request_encode_failed", false
	}
	url := strings.TrimSuffix(tier.BaseURL, "/") + r.URL.Path
	breq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return 0, 0, "request_build_failed", false
	}
	breq.Header.Set("Content-Type", "application/json")
	if stream {
		breq.Header.Set("Accept", "text/event-stream")
	}
	// Deliberately NO Authorization forwarding: the per-profile key
	// is a gateway credential and never leaks to a backend.
	resp, err := h.client.Do(breq)
	if err != nil {
		return 0, 0, "transport_error", true
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 500 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return resp.StatusCode, 0, fmt.Sprintf("backend_http_%d", resp.StatusCode), true
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		writeBackendError(w, resp.StatusCode, body)
		return resp.StatusCode, 0, "client_error", false
	}
	if stream {
		return h.forwardStream(w, resp, modelID)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(body) > maxResponseBytes {
		return resp.StatusCode, 0, "backend_response_unreadable", true
	}
	body, tokens = rewriteModelAndUsage(body, modelID)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return http.StatusOK, tokens, "ok", false
}

// forwardStream copies SSE line by line with flushing, rewriting the
// model id per chunk and harvesting usage when the backend reports it
// (stream_options.include_usage). [DONE] passes through untouched.
func (h *Handler) forwardStream(w http.ResponseWriter, resp *http.Response, modelID string) (int, int64, string, bool) {
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if flusher != nil {
		flusher.Flush()
	}
	var tokens int64
	reader := bufio.NewReaderSize(resp.Body, 64<<10)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimRight(line, "\r\n")
			if bytes.HasPrefix(trimmed, []byte("data:")) {
				data := bytes.TrimSpace(trimmed[len("data:"):])
				if !bytes.Equal(data, []byte("[DONE]")) && len(data) > 0 {
					rewritten, usage := rewriteModelAndUsage(data, modelID)
					if usage > 0 {
						tokens = usage
					}
					line = append([]byte("data: "), rewritten...)
					line = append(line, '\n')
				}
			}
			if _, werr := w.Write(line); werr != nil {
				return http.StatusOK, tokens, "stream_error", false
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return http.StatusOK, tokens, "ok", false
			}
			return http.StatusOK, tokens, "stream_error", false
		}
	}
}

// rewriteModelAndUsage replaces the backend model id with the
// client-facing alias and extracts usage.total_tokens when present.
// Unparseable bodies pass through unchanged with zero usage.
func rewriteModelAndUsage(body []byte, modelID string) ([]byte, int64) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return body, 0
	}
	var tokens int64
	if raw, ok := obj["usage"]; ok {
		var usage struct {
			TotalTokens int64 `json:"total_tokens"`
		}
		if json.Unmarshal(raw, &usage) == nil {
			tokens = usage.TotalTokens
		}
	}
	if _, ok := obj["model"]; ok {
		alias, _ := json.Marshal(modelID)
		obj["model"] = alias
		if rewritten, err := json.Marshal(obj); err == nil {
			return rewritten, tokens
		}
	}
	return body, tokens
}

// writeBackendError passes a backend 4xx through in OpenAI shape:
// already-shaped errors verbatim, anything else wrapped.
func writeBackendError(w http.ResponseWriter, status int, body []byte) {
	var probe struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &probe) == nil && len(probe.Error) > 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
		return
	}
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		msg = http.StatusText(status)
	}
	if len(msg) > 512 {
		msg = msg[:512]
	}
	writeOpenAIError(w, status, "invalid_request_error", "backend_rejected", msg)
}

// estimateTokens is the reserve-before-forward estimate: input text
// at the profiles heuristic (~4 chars/token) plus the declared output
// cap (max_tokens / max_completion_tokens) or the shared output
// reserve. Embeddings reserve input only.
func estimateTokens(req map[string]json.RawMessage, kind string) int64 {
	var chars int64
	var walk func(v interface{})
	walk = func(v interface{}) {
		switch t := v.(type) {
		case string:
			chars += int64(len([]rune(t)))
		case []interface{}:
			for _, e := range t {
				walk(e)
			}
		case map[string]interface{}:
			for _, key := range []string{"content", "text", "prompt", "input"} {
				if sub, ok := t[key]; ok {
					walk(sub)
				}
			}
		}
	}
	for _, key := range []string{"messages", "prompt", "input"} {
		if raw, ok := req[key]; ok {
			var v interface{}
			if json.Unmarshal(raw, &v) == nil {
				walk(v)
			}
		}
	}
	est := chars / profiles.BudgetInputCharsPerToken
	if est < 1 {
		est = 1
	}
	if kind == "embedding" {
		return est
	}
	output := int64(profiles.BudgetOutputReserveTokens)
	for _, key := range []string{"max_completion_tokens", "max_tokens"} {
		var n int64
		if raw, ok := req[key]; ok && json.Unmarshal(raw, &n) == nil && n > 0 {
			output = n
			break
		}
	}
	return est + output
}
