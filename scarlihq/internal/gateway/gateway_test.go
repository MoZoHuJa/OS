package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoZoHuJa/OS/scarlihq/internal/authlimit"
	"github.com/MoZoHuJa/OS/scarlihq/internal/modelmeta"
	"github.com/MoZoHuJa/OS/scarlihq/internal/profiles"
)

const testSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func manifest() *ModelManifest {
	return &ModelManifest{Source: "hf:Qwen/Qwen3-14B-AWQ", Revision: "rev1", SHA256: testSHA, License: "Apache-2.0"}
}

// testEnv builds a profiles manager with an admin (unlimited) and a
// budgeted family profile, plus the authenticator with per-profile keys.
func testEnv(t *testing.T, monthly int64) (*profiles.Authenticator, *profiles.BudgetLedger) {
	t.Helper()
	dir := t.TempDir()
	admin := "name: zmor\ndisplay_name: Zmor\nrole: admin\npermissions: [all]\nscarlix_mode: {default: ai, allowed: [ai], can_switch: true}\nhud_theme: i\ntoken_budget: unlimited\n"
	family := fmt.Sprintf("name: hugo\ndisplay_name: Hugo\nrole: family\npermissions: [chat]\nscarlix_mode: {default: ai, allowed: [ai], can_switch: false}\nhud_theme: g\ntoken_budget: {monthly: %d, model: scarlix-default}\n", monthly)
	if err := os.WriteFile(filepath.Join(dir, "zmor.yaml"), []byte(admin), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hugo.yaml"), []byte(family), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr := profiles.New(dir)
	idx, err := profiles.NewTokenIndex(map[string]string{
		"zmor": "zmor-key-0123456789abcdef0123456789",
		"hugo": "hugo-key-0123456789abcdef0123456789",
	}, "household-key-0123456789abcdef0123")
	if err != nil {
		t.Fatal(err)
	}
	auth, err := profiles.NewAuthenticator(idx, "household-key-0123456789abcdef0123", mgr)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := profiles.NewBudgetLedger(filepath.Join(t.TempDir(), "budget.json"))
	if err != nil {
		t.Fatal(err)
	}
	return auth, ledger
}

type auditSink struct {
	mu      sync.Mutex
	records []AuditRecord
}

func (s *auditSink) add(r AuditRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, r)
}

func (s *auditSink) last() AuditRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.records[len(s.records)-1]
}

func config(t1URL, t2URL string) *Config {
	return &Config{
		Schema: ConfigSchema,
		Tiers: map[string]Tier{
			Tier1: {Engine: "sglang", BaseURL: t1URL},
			Tier2: {Engine: "beellama", BaseURL: t2URL},
			Tier3: {Engine: "infer_ssd", Experimental: true},
		},
		Models: []Model{
			{ID: "scarlix-default", Tier: Tier1, BackendModel: "Qwen3-14B-AWQ",
				FallbackTier: Tier2, FallbackModel: "Qwen3-14B-Q4_K_M.gguf",
				ManifestID: "qwen3-14b-awq", FallbackManifestID: "qwen3-14b-gguf", Manifest: manifest()},
			{ID: "scarlix-embed", Kind: "embedding", Tier: Tier2, BackendModel: "embed.gguf",
				ManifestID: "embed-model", Manifest: manifest()},
			{ID: "scarlix-ssd", Tier: Tier3, BackendModel: "moe-ssd"},
		},
	}
}

// verifiedGate is the slice-B test double: every referenced manifest
// is production-eligible and byte-verified, identity matching the
// inline declaration, engines covering both production tiers.
func verifiedGate(string) modelmeta.GateResult {
	return modelmeta.GateResult{
		Status: modelmeta.StatusVerified, Source: "hf:Qwen/Qwen3-14B-AWQ",
		Revision: "rev1", License: "Apache-2.0", CheckpointSHA256: testSHA,
		SupportedBackends: []string{"sglang", "vllm", "beellama", "llamacpp"},
	}
}

func newGateway(t *testing.T, cfg *Config, auth *profiles.Authenticator, ledger *profiles.BudgetLedger, sink *auditSink) *httptest.Server {
	t.Helper()
	h, err := New(cfg, Deps{Auth: auth, Limiter: authlimit.New(), Budget: ledger, Audit: sink.add, ManifestGate: verifiedGate})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func post(t *testing.T, srv *httptest.Server, path, key, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

const zmorKey = "zmor-key-0123456789abcdef0123456789"
const hugoKey = "hugo-key-0123456789abcdef0123456789"

func chatBackend(t *testing.T, hits *atomic.Int32, modelSeen *atomic.Value) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "" {
			t.Errorf("gateway leaked the profile key to the backend")
		}
		var req map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if modelSeen != nil {
			modelSeen.Store(fmt.Sprint(req["model"]))
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"chatcmpl-1","object":"chat.completion","model":%q,"choices":[{"message":{"role":"assistant","content":"ahoj"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`, req["model"])
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestChatNonStreamAndModels(t *testing.T) {
	auth, ledger := testEnv(t, 100000)
	var t1Hits, t2Hits atomic.Int32
	var seen atomic.Value
	t1 := chatBackend(t, &t1Hits, &seen)
	t2 := chatBackend(t, &t2Hits, nil)
	sink := &auditSink{}
	srv := newGateway(t, config(t1.URL, t2.URL), auth, ledger, sink)

	status, body := post(t, srv, "/v1/chat/completions", zmorKey,
		`{"model":"scarlix-default","messages":[{"role":"user","content":"tajny prompt"}]}`)
	if status != 200 || !strings.Contains(body, `"content":"ahoj"`) {
		t.Fatalf("chat: %d %s", status, body)
	}
	if seen.Load() != "Qwen3-14B-AWQ" {
		t.Fatalf("backend model not rewritten: %v", seen.Load())
	}
	if !strings.Contains(body, `"model":"scarlix-default"`) {
		t.Fatalf("response model not aliased back: %s", body)
	}
	rec := sink.last()
	if rec.Profile != "zmor" || rec.Tier != Tier1 || rec.Decision != "primary" || rec.Tokens != 15 {
		t.Fatalf("audit record wrong: %+v", rec)
	}
	raw, _ := json.Marshal(rec)
	if strings.Contains(string(raw), "tajny") {
		t.Fatalf("audit record carries prompt content: %s", raw)
	}

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+zmorKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || !strings.Contains(string(data), "scarlix-default") ||
		strings.Contains(string(data), "scarlix-ssd") {
		t.Fatalf("models list wrong (t3 must not be offered): %d %s", resp.StatusCode, data)
	}
}

func TestStreamPassthroughWithUsage(t *testing.T) {
	auth, ledger := testEnv(t, 100000)
	t1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"1\",\"model\":\"Qwen3-14B-AWQ\",\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"1\",\"model\":\"Qwen3-14B-AWQ\",\"choices\":[],\"usage\":{\"total_tokens\":42}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer t1.Close()
	var t2Hits atomic.Int32
	t2 := chatBackend(t, &t2Hits, nil)
	sink := &auditSink{}
	srv := newGateway(t, config(t1.URL, t2.URL), auth, ledger, sink)

	status, body := post(t, srv, "/v1/chat/completions", hugoKey,
		`{"model":"scarlix-default","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`)
	if status != 200 || !strings.Contains(body, "[DONE]") || !strings.Contains(body, `"model":"scarlix-default"`) {
		t.Fatalf("stream: %d %s", status, body)
	}
	if rec := sink.last(); rec.Tokens != 42 || !rec.Stream {
		t.Fatalf("stream audit/usage wrong: %+v", rec)
	}
	// Settled exactly the reported usage against hugo's budget.
	state := ledger.State("hugo", 100000, sink.last().Time)
	if state.Used != 42 || state.Reserved != 0 {
		t.Fatalf("budget settle wrong: %+v", state)
	}
}

func TestFailoverBeforeFirstByteAndHealthSkip(t *testing.T) {
	auth, ledger := testEnv(t, 100000)
	var t1Hits, t2Hits atomic.Int32
	t1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t1Hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, "engine down")
	}))
	defer t1.Close()
	t2 := chatBackend(t, &t2Hits, nil)
	sink := &auditSink{}
	srv := newGateway(t, config(t1.URL, t2.URL), auth, ledger, sink)
	body := `{"model":"scarlix-default","messages":[{"role":"user","content":"hi"}]}`

	status, resp := post(t, srv, "/v1/chat/completions", zmorKey, body)
	if status != 200 {
		t.Fatalf("failover chat: %d %s", status, resp)
	}
	if rec := sink.last(); rec.Decision != "failover" || rec.Tier != Tier2 {
		t.Fatalf("failover audit wrong: %+v", rec)
	}
	// Second request: t1 is in health cooldown, skipped up front.
	status, _ = post(t, srv, "/v1/chat/completions", zmorKey, body)
	if status != 200 || t1Hits.Load() != 1 {
		t.Fatalf("health skip: status %d t1 hits %d", status, t1Hits.Load())
	}
	if rec := sink.last(); rec.Decision != "health_skip" {
		t.Fatalf("health skip audit wrong: %+v", rec)
	}
}

func TestNoFailoverMidStream(t *testing.T) {
	auth, ledger := testEnv(t, 100000)
	t1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Error("no hijacker")
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		fmt.Fprint(buf, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n")
		chunk := "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"
		fmt.Fprintf(buf, "%x\r\n%s\r\n", len(chunk), chunk)
		_ = buf.Flush()
		_ = conn.Close() // die mid-stream, no [DONE]
	}))
	defer t1.Close()
	var t2Hits atomic.Int32
	t2 := chatBackend(t, &t2Hits, nil)
	sink := &auditSink{}
	srv := newGateway(t, config(t1.URL, t2.URL), auth, ledger, sink)

	_, body := post(t, srv, "/v1/chat/completions", zmorKey,
		`{"model":"scarlix-default","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if !strings.Contains(body, "partial") {
		t.Fatalf("partial stream not delivered: %q", body)
	}
	if t2Hits.Load() != 0 {
		t.Fatalf("gateway failed over mid-stream (t2 hits %d)", t2Hits.Load())
	}
	if rec := sink.last(); rec.Outcome != "stream_error" {
		t.Fatalf("mid-stream audit wrong: %+v", rec)
	}
}

func TestT3RefusedAndUnknownModel(t *testing.T) {
	auth, ledger := testEnv(t, 100000)
	var hits atomic.Int32
	t1 := chatBackend(t, &hits, nil)
	t2 := chatBackend(t, &hits, nil)
	sink := &auditSink{}
	srv := newGateway(t, config(t1.URL, t2.URL), auth, ledger, sink)

	status, body := post(t, srv, "/v1/chat/completions", zmorKey,
		`{"model":"scarlix-ssd","messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "experimental_tier_disabled") {
		t.Fatalf("t3 refusal: %d %s", status, body)
	}
	if hits.Load() != 0 {
		t.Fatalf("t3 request was forwarded somewhere")
	}
	status, body = post(t, srv, "/v1/chat/completions", zmorKey,
		`{"model":"nope","messages":[]}`)
	if status != http.StatusNotFound || !strings.Contains(body, `"code":"model_not_found"`) ||
		!strings.Contains(body, `"type":"invalid_request_error"`) {
		t.Fatalf("unknown model OpenAI error shape: %d %s", status, body)
	}
}

func TestEmbeddingsAndKindMismatch(t *testing.T) {
	auth, ledger := testEnv(t, 100000)
	var t1Hits atomic.Int32
	t1 := chatBackend(t, &t1Hits, nil)
	t2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			t.Errorf("embeddings forwarded to %s", r.URL.Path)
		}
		fmt.Fprint(w, `{"object":"list","model":"embed.gguf","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"usage":{"total_tokens":3}}`)
	}))
	defer t2.Close()
	sink := &auditSink{}
	srv := newGateway(t, config(t1.URL, t2.URL), auth, ledger, sink)

	status, body := post(t, srv, "/v1/embeddings", zmorKey, `{"model":"scarlix-embed","input":"text"}`)
	if status != 200 || !strings.Contains(body, `"model":"scarlix-embed"`) {
		t.Fatalf("embeddings: %d %s", status, body)
	}
	status, body = post(t, srv, "/v1/embeddings", zmorKey, `{"model":"scarlix-default","input":"text"}`)
	if status != http.StatusBadRequest || !strings.Contains(body, "model_kind_mismatch") {
		t.Fatalf("kind mismatch: %d %s", status, body)
	}
}

func TestBudgetQuota429AndFailClosedWithoutLedger(t *testing.T) {
	auth, ledger := testEnv(t, 100) // tiny monthly budget
	var hits atomic.Int32
	t1 := chatBackend(t, &hits, nil)
	t2 := chatBackend(t, &hits, nil)
	sink := &auditSink{}
	srv := newGateway(t, config(t1.URL, t2.URL), auth, ledger, sink)

	// Reserve estimate (input + 4096 output reserve) exceeds 100.
	status, body := post(t, srv, "/v1/chat/completions", hugoKey,
		`{"model":"scarlix-default","messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusTooManyRequests || !strings.Contains(body, "insufficient_quota") {
		t.Fatalf("quota 429: %d %s", status, body)
	}
	if hits.Load() != 0 {
		t.Fatalf("over-budget request was forwarded")
	}
	// With an explicit small max_tokens the reserve fits and settles.
	status, _ = post(t, srv, "/v1/chat/completions", hugoKey,
		`{"model":"scarlix-default","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	if status != 200 {
		t.Fatalf("within-budget chat: %d", status)
	}
	if state := ledger.State("hugo", 100, sink.last().Time); state.Used != 15 || state.Reserved != 0 {
		t.Fatalf("settle wrong: %+v", state)
	}

	// No ledger + budgeted profile = fail closed 503, never forwarded.
	sink2 := &auditSink{}
	srv2 := newGateway(t, config(t1.URL, t2.URL), auth, nil, sink2)
	before := hits.Load()
	status, body = post(t, srv2, "/v1/chat/completions", hugoKey,
		`{"model":"scarlix-default","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`)
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "budget_ledger_unavailable") {
		t.Fatalf("fail-closed without ledger: %d %s", status, body)
	}
	if hits.Load() != before {
		t.Fatalf("request forwarded without a budget ledger")
	}
}

func TestAuthAndRateLimit(t *testing.T) {
	auth, ledger := testEnv(t, 100000)
	var hits atomic.Int32
	t1 := chatBackend(t, &hits, nil)
	t2 := chatBackend(t, &hits, nil)
	sink := &auditSink{}
	h, err := New(config(t1.URL, t2.URL), Deps{
		Auth: auth, Budget: ledger, Audit: sink.add,
		Limiter: authlimit.NewCustom(3, time.Minute, time.Minute, time.Now),
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	body := `{"model":"scarlix-default","messages":[{"role":"user","content":"hi"}]}`

	if status, resp := post(t, srv, "/v1/chat/completions", "", body); status != 401 ||
		!strings.Contains(resp, "invalid_api_key") {
		t.Fatalf("missing key: %d %s", status, resp)
	}
	for i := 0; i < 3; i++ {
		if status, _ := post(t, srv, "/v1/chat/completions", "wrong-key", body); status != 401 {
			t.Fatalf("wrong key attempt %d: %d", i, status)
		}
	}
	// Blocked now — even the correct key is refused during the window.
	if status, resp := post(t, srv, "/v1/chat/completions", zmorKey, body); status != 429 ||
		!strings.Contains(resp, "auth_rate_limited") {
		t.Fatalf("rate limited: %d %s", status, resp)
	}
	if hits.Load() != 0 {
		t.Fatalf("unauthenticated request reached a backend")
	}
}

func TestDisabledSurfaceDoesNotExist(t *testing.T) {
	// Opt-in discipline: without RegisterRoutes (gateway disabled in
	// main) the /v1 surface is absent, not merely refusing.
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	status, _ := post(t, srv, "/v1/chat/completions", zmorKey, `{"model":"scarlix-default"}`)
	if status != http.StatusNotFound {
		t.Fatalf("disabled gateway surface: %d", status)
	}
}

func TestConfigValidation(t *testing.T) {
	good := config("http://127.0.0.1:30000", "http://beellama:8080")
	if err := good.Validate(); err != nil {
		t.Fatalf("good config refused: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"cloud backend", func(c *Config) {
			tier := c.Tiers[Tier1]
			tier.BaseURL = "https://api.openai.com:443"
			c.Tiers[Tier1] = tier
		}, "base_url"},
		{"t3 not experimental", func(c *Config) {
			tier := c.Tiers[Tier3]
			tier.Experimental = false
			c.Tiers[Tier3] = tier
		}, "experimental"},
		{"fallback to t3", func(c *Config) { c.Models[0].FallbackTier = Tier3 }, "fallback"},
		{"missing manifest_id", func(c *Config) { c.Models[0].ManifestID = "" }, "manifest_id"},
		{"missing fallback_manifest_id", func(c *Config) { c.Models[0].FallbackManifestID = "" }, "fallback_manifest_id"},
		{"bad sha", func(c *Config) { c.Models[0].Manifest.SHA256 = "xyz" }, "sha256"},
		{"unknown tier", func(c *Config) { c.Tiers["t9"] = Tier{Engine: "sglang", BaseURL: "http://127.0.0.1:1"} }, "closed 2+1"},
		{"wrong engine", func(c *Config) {
			tier := c.Tiers[Tier1]
			tier.Engine = "ollama"
			c.Tiers[Tier1] = tier
		}, "engine"},
	}
	for _, tc := range cases {
		cfg := config("http://127.0.0.1:30000", "http://beellama:8080")
		tc.mutate(cfg)
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want error containing %q, got %v", tc.name, tc.want, err)
		}
	}
	// Strict JSON: unknown fields are named errors.
	path := filepath.Join(t.TempDir(), "gateway.json")
	_ = os.WriteFile(path, []byte(`{"schema":"scarlix.gateway/v1","tiers":{},"models":[],"bogus":1}`), 0o600)
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("unknown config field accepted")
	}
}

// Slice B: an unverified production model is neither offered in
// /v1/models nor routed; the refusal is named and audited, and the
// backend is never touched.
func TestManifestGate_UnverifiedRefusedAndNotOffered(t *testing.T) {
	auth, ledger := testEnv(t, 100000)
	var t1Hits, t2Hits atomic.Int32
	t1 := chatBackend(t, &t1Hits, nil)
	t2 := chatBackend(t, &t2Hits, nil)
	sink := &auditSink{}
	h, err := New(config(t1.URL, t2.URL), Deps{
		Auth: auth, Limiter: authlimit.New(), Budget: ledger, Audit: sink.add,
		ManifestGate: func(id string) modelmeta.GateResult {
			return modelmeta.GateResult{Status: modelmeta.StatusUnverified,
				Reason: "no artifact verification recorded"}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	status, body := post(t, srv, "/v1/chat/completions", zmorKey,
		`{"model":"scarlix-default","messages":[{"role":"user","content":"ahoj"}]}`)
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "model_manifest_unverified") {
		t.Fatalf("status=%d body=%s, want 503 model_manifest_unverified", status, body)
	}
	if t1Hits.Load() != 0 || t2Hits.Load() != 0 {
		t.Fatalf("backend touched for unverified model: t1=%d t2=%d", t1Hits.Load(), t2Hits.Load())
	}
	if rec := sink.last(); rec.Outcome != "model_manifest_unverified" || rec.Decision != "refused" {
		t.Errorf("audit=%+v", rec)
	}

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+zmorKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(data), "scarlix-default") || strings.Contains(string(data), "scarlix-embed") {
		t.Errorf("unverified models offered: %s", data)
	}
}

// Slice B: nil gate fails closed; inline declaration disagreeing
// with the manifest refuses; unverified fallback is dropped (no
// failover to unverified bytes) while the verified primary serves.
func TestManifestGate_NilInlineMismatchAndFallbackDrop(t *testing.T) {
	auth, ledger := testEnv(t, 100000)
	var t1Hits, t2Hits atomic.Int32
	t1 := chatBackend(t, &t1Hits, nil)
	t2 := chatBackend(t, &t2Hits, nil)
	chat := `{"model":"scarlix-default","messages":[{"role":"user","content":"ahoj"}]}`

	// Nil gate.
	sink := &auditSink{}
	h, err := New(config(t1.URL, t2.URL), Deps{Auth: auth, Limiter: authlimit.New(), Budget: ledger, Audit: sink.add})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	status, _ := post(t, srv, "/v1/chat/completions", zmorKey, chat)
	srv.Close()
	if status != http.StatusServiceUnavailable {
		t.Fatalf("nil gate status=%d, want 503 fail-closed", status)
	}

	// Inline mismatch.
	h, err = New(config(t1.URL, t2.URL), Deps{
		Auth: auth, Limiter: authlimit.New(), Budget: ledger, Audit: sink.add,
		ManifestGate: func(string) modelmeta.GateResult {
			g := verifiedGate("")
			g.Revision = "other-rev"
			return g
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mux = http.NewServeMux()
	h.RegisterRoutes(mux)
	srv = httptest.NewServer(mux)
	status, body := post(t, srv, "/v1/chat/completions", zmorKey, chat)
	srv.Close()
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "disagrees") {
		t.Fatalf("inline mismatch status=%d body=%s", status, body)
	}

	// Primary verified, fallback unverified, primary backend down:
	// no failover to unverified fallback bytes.
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(down.Close)
	h, err = New(config(down.URL, t2.URL), Deps{
		Auth: auth, Limiter: authlimit.New(), Budget: ledger, Audit: sink.add,
		ManifestGate: func(id string) modelmeta.GateResult {
			if id == "qwen3-14b-gguf" {
				return modelmeta.GateResult{Status: modelmeta.StatusMismatch, Reason: "file mismatch"}
			}
			return verifiedGate(id)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mux = http.NewServeMux()
	h.RegisterRoutes(mux)
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	before := t2Hits.Load()
	status, _ = post(t, srv, "/v1/chat/completions", zmorKey, chat)
	if status != http.StatusBadGateway {
		t.Fatalf("status=%d, want 502 (primary down, fallback unverified)", status)
	}
	if t2Hits.Load() != before {
		t.Fatal("failover landed on unverified fallback weights")
	}
}
