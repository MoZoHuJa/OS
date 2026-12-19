package hive

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoZoHuJa/OS/scarlihq/internal/agentkernel"
	"github.com/MoZoHuJa/OS/scarlihq/internal/memory"
	"github.com/MoZoHuJa/OS/scarlihq/internal/profiles"
)

func newService(t *testing.T) *Service {
	t.Helper()
	return &Service{StatePath: filepath.Join(t.TempDir(), "hive.json")}
}

func register(t *testing.T, s *Service, actor string, admin bool, id, owner string, caps ...Capability) (*Agent, string) {
	t.Helper()
	_, token, err := s.Register(actor, admin, agentkernel.AgentID(id), owner, caps)
	if err != nil {
		t.Fatalf("register %s: %v", id, err)
	}
	agent, ok := s.AuthenticateAgent(token)
	if !ok {
		t.Fatalf("authenticate %s failed", id)
	}
	return agent, token
}

func TestRegisterScopedTokenAndIsolation(t *testing.T) {
	s := newService(t)
	_, token := register(t, s, "zmor", false, "coder.one", "zmor", CapabilityExecute, CapabilityMemoryRead)
	if !strings.HasPrefix(token, "hive_") {
		t.Fatalf("token %q lacks hive_ prefix", token)
	}
	// The state file holds only the hash, never the token, mode 0600.
	raw, err := os.ReadFile(s.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), token) {
		t.Fatal("state file contains the raw agent token")
	}
	info, err := os.Stat(s.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("state file mode %v, want 0600", info.Mode().Perm())
	}
	// A profile registers only for itself; unknown capability and
	// duplicate registration refuse by name.
	if _, _, err := s.Register("hugo", false, "coder.two", "zmor", []Capability{CapabilityExecute}); err == nil {
		t.Fatal("cross-profile registration by non-admin accepted")
	}
	if _, _, err := s.Register("zmor", false, "coder.two", "zmor", []Capability{"shell.exec"}); err == nil {
		t.Fatal("shell capability accepted into the closed set")
	}
	if _, _, err := s.Register("zmor", false, "coder.one", "zmor", []Capability{CapabilityExecute}); err == nil {
		t.Fatal("duplicate registration accepted")
	}
	// Listing is owner-scoped; disable kills the token.
	if agents, _ := s.ListAgents("hugo", false); len(agents) != 0 {
		t.Fatalf("hugo sees %d agents, want 0", len(agents))
	}
	if err := s.Disable("hugo", false, "coder.one"); err == nil {
		t.Fatal("non-owner disable accepted")
	}
	if err := s.Disable("zmor", false, "coder.one"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.AuthenticateAgent(token); ok {
		t.Fatal("disabled agent token still authenticates")
	}
}

func TestDelegationApprovalPolicy(t *testing.T) {
	s := newService(t)
	lead, _ := register(t, s, "zmor", false, "lead.one", "zmor", CapabilityDelegate)
	worker, _ := register(t, s, "zmor", false, "coder.one", "zmor", CapabilityExecute, CapabilityMemoryRead)
	kid, _ := register(t, s, "hugo", false, "helper.kid", "hugo", CapabilityExecute, CapabilityMemoryRead)
	_ = kid

	// Low-risk same-profile: auto-approved by policy, named as such.
	task, err := s.Delegate(lead, "coder.one", CapabilityMemoryRead, RiskLow, "recall", "find the note", 0)
	if err != nil {
		t.Fatal(err)
	}
	if task.State != TaskApproved || task.DecidedBy != "policy:low-risk-same-profile" {
		t.Fatalf("low-risk same-profile task = %s by %q, want policy approval", task.State, task.DecidedBy)
	}
	// High-risk: pending until the target owner decides; the sender
	// profile alone cannot decide a cross-profile task.
	high, err := s.Delegate(lead, "coder.one", CapabilityMemoryRead, RiskHigh, "risky", "do it", 0)
	if err != nil {
		t.Fatal(err)
	}
	if high.State != TaskPendingApproval {
		t.Fatalf("high-risk task = %s, want pending_approval", high.State)
	}
	if _, err := s.Claim(worker, high.ID); err == nil {
		t.Fatal("pending task claimed before approval")
	}
	cross, err := s.Delegate(lead, "helper.kid", CapabilityMemoryRead, RiskLow, "cross", "help", 0)
	if err != nil {
		t.Fatal(err)
	}
	if cross.State != TaskPendingApproval {
		t.Fatalf("cross-profile low-risk task = %s, want pending_approval", cross.State)
	}
	if _, err := s.Decide("zmor", false, cross.ID, true); err == nil {
		t.Fatal("sender profile decided a cross-profile task")
	}
	if _, err := s.Decide("hugo", false, cross.ID, false); err != nil {
		t.Fatal(err)
	}
	decided, err := s.Decide("zmor", false, high.ID, true)
	if err != nil || decided.State != TaskApproved {
		t.Fatalf("owner approval = %v %v", decided, err)
	}
	// Capability gates on both sides.
	if _, err := s.Delegate(worker, "coder.one", CapabilityMemoryRead, RiskLow, "x", "y", 0); err == nil {
		t.Fatal("delegation without hive.delegate accepted")
	}
	if _, err := s.Delegate(lead, "coder.one", CapabilityMemoryCapture, RiskLow, "x", "y", 0); err == nil {
		t.Fatal("delegation to agent without the task capability accepted")
	}
	if _, err := s.Delegate(lead, "ghost.agent", CapabilityMemoryRead, RiskLow, "x", "y", 0); err == nil {
		t.Fatal("delegation to unregistered agent accepted")
	}
}

type fakeBudget struct {
	reserved  int64
	settled   int64
	released  bool
	failWith  error
	lastOwner string
}

func (b *fakeBudget) Reserve(profile string, estimate int64) (func(int64) error, func() error, error) {
	if b.failWith != nil {
		return nil, nil, b.failWith
	}
	b.reserved = estimate
	b.lastOwner = profile
	return func(actual int64) error { b.settled = actual; return nil },
		func() error { b.released = true; return nil }, nil
}

func TestBudgetReserveSettleAndFailClosed(t *testing.T) {
	s := newService(t)
	lead, _ := register(t, s, "zmor", false, "lead.one", "zmor", CapabilityDelegate)
	worker, _ := register(t, s, "zmor", false, "coder.one", "zmor", CapabilityExecute, CapabilityMemoryRead)

	task, err := s.Delegate(lead, "coder.one", CapabilityMemoryRead, RiskLow, "budgeted", "work", 5000)
	if err != nil {
		t.Fatal(err)
	}
	// No budget backend: budgeted claim refuses by name.
	if _, err := s.Claim(worker, task.ID); err == nil || !strings.Contains(err.Error(), "no budget ledger") {
		t.Fatalf("budgeted claim without ledger = %v, want fail-closed refusal", err)
	}
	budget := &fakeBudget{}
	s.Budget = budget
	if _, err := s.Claim(worker, task.ID); err != nil {
		t.Fatal(err)
	}
	if budget.reserved != 5000 || budget.lastOwner != "zmor" {
		t.Fatalf("reserved %d for %q, want 5000 for zmor", budget.reserved, budget.lastOwner)
	}
	done, err := s.Finish(worker, task.ID, true, 4200, "done")
	if err != nil || done.State != TaskCompleted {
		t.Fatalf("finish = %v %v", done, err)
	}
	if budget.settled != 4200 {
		t.Fatalf("settled %d, want 4200", budget.settled)
	}
}

type fakeMemory struct {
	remembered *memory.RememberInput
	recallAs   string
	recallAdm  bool
}

func (m *fakeMemory) Remember(_ context.Context, in memory.RememberInput) (*memory.Record, error) {
	m.remembered = &in
	status := memory.StatusApproved
	if in.Sensitivity == memory.SensitivitySensitive {
		status = memory.StatusPending
	}
	return &memory.Record{ID: "mem-1", Profile: in.Profile, Author: in.Author, Status: status}, nil
}

func (m *fakeMemory) Recall(_ context.Context, profile string, isAdmin bool, _ string, _ int) ([]memory.RecallHit, error) {
	m.recallAs, m.recallAdm = profile, isAdmin
	return nil, nil
}

func TestMemoryThroughOwnerScope(t *testing.T) {
	s := newService(t)
	agent, _ := register(t, s, "hugo", false, "helper.kid", "hugo", CapabilityExecute, CapabilityMemoryRead, CapabilityMemoryCapture)
	// Memory disabled: refuse by name, never silently succeed.
	if _, err := s.MemoryRecall(context.Background(), agent, "q", 5); err == nil {
		t.Fatal("recall without memory backend accepted")
	}
	fake := &fakeMemory{}
	s.Memory = fake
	if _, err := s.MemoryRecall(context.Background(), agent, "q", 5); err != nil {
		t.Fatal(err)
	}
	if fake.recallAs != "hugo" || fake.recallAdm {
		t.Fatalf("recall scope = %q admin=%v, want hugo/false", fake.recallAs, fake.recallAdm)
	}
	rec, err := s.MemoryCapture(context.Background(), agent, "note", "body", memory.SensitivitySensitive)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Status != memory.StatusPending {
		t.Fatalf("sensitive agent capture = %s, want pending", rec.Status)
	}
	if fake.remembered.Profile != "hugo" || fake.remembered.Author != "helper.kid" || fake.remembered.Source != "hive" {
		t.Fatalf("provenance = %+v", fake.remembered)
	}
	// Capability gate: an execute-only agent cannot touch memory.
	plain, _ := register(t, s, "hugo", false, "helper.plain", "hugo", CapabilityExecute)
	if _, err := s.MemoryRecall(context.Background(), plain, "q", 5); err == nil {
		t.Fatal("recall without memory.read accepted")
	}
}

func TestAuditWithoutContent(t *testing.T) {
	s := newService(t)
	var records []AuditRecord
	s.Audit = func(a AuditRecord) { records = append(records, a) }
	lead, _ := register(t, s, "zmor", false, "lead.one", "zmor", CapabilityDelegate)
	register(t, s, "zmor", false, "coder.one", "zmor", CapabilityExecute, CapabilityMemoryRead)
	if _, err := s.Delegate(lead, "coder.one", CapabilityMemoryRead, RiskLow, "secret title", "secret instruction", 0); err != nil {
		t.Fatal(err)
	}
	for _, r := range records {
		blob, _ := json.Marshal(r)
		if strings.Contains(string(blob), "secret") {
			t.Fatalf("audit record leaks content: %s", blob)
		}
	}
	if len(records) == 0 {
		t.Fatal("no audit records")
	}
}

func TestHandlerCredentialSpaces(t *testing.T) {
	s := newService(t)
	auth, err := profiles.NewAuthenticator(nil, "household-token-0123456789abcdef", profiles.New(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{Svc: s, Auth: auth}
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	// No token: 401. Agent token on a profile route: 401.
	req := httptest.NewRequest(http.MethodGet, "/api/hive/agents", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token = %d, want 401", rec.Code)
	}
	// Register via the household (admin) token.
	body := strings.NewReader(`{"id":"coder.one","owner":"zmor","capabilities":["hive.execute","memory.read"]}`)
	req = httptest.NewRequest(http.MethodPost, "/api/hive/agents", body)
	req.Header.Set("Authorization", "Bearer household-token-0123456789abcdef")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register = %d: %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.Token == "" {
		t.Fatalf("register response = %s", rec.Body.String())
	}
	// Agent token works on whoami, not on profile routes; the
	// household token is not an agent.
	req = httptest.NewRequest(http.MethodGet, "/api/hive/whoami", nil)
	req.Header.Set("Authorization", "Bearer "+created.Token)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("whoami = %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/hive/agents", nil)
	req.Header.Set("Authorization", "Bearer "+created.Token)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("agent token on profile route = %d, want 401", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/hive/whoami", nil)
	req.Header.Set("Authorization", "Bearer household-token-0123456789abcdef")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("household token as agent = %d, want 401", rec.Code)
	}
}
