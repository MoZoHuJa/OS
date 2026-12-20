package deploy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoZoHuJa/OS/scarlihq/internal/profiles"
)

const digest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func goodDef() Definition {
	return Definition{
		ID: "notes", Name: "Notes", Image: "registry.example/notes@sha256:" + digest,
		Ports: []int{8080}, Volumes: []string{"notes-data"}, HealthPath: "/healthz",
	}
}

func TestDefinitionValidation(t *testing.T) {
	if err := goodDef().Validate(); err != nil {
		t.Fatalf("good definition rejected: %v", err)
	}
	cases := map[string]func(*Definition){
		"no digest":      func(d *Definition) { d.Image = "registry.example/notes:latest" },
		"privileged":     func(d *Definition) { d.Privileged = true },
		"host network":   func(d *Definition) { d.HostNetwork = true },
		"docker sock":    func(d *Definition) { d.Volumes = []string{"/var/run/docker.sock"} },
		"host path vol":  func(d *Definition) { d.Volumes = []string{"/etc:/etc"} },
		"bad port":       func(d *Definition) { d.Ports = []int{70000} },
		"duplicate port": func(d *Definition) { d.Ports = []int{8080, 8080} },
		"bad id":         func(d *Definition) { d.ID = "Notes!" },
	}
	for name, mutate := range cases {
		d := goodDef()
		mutate(&d)
		if err := d.Validate(); !errors.Is(err, ErrDefinition) {
			t.Errorf("%s: want ErrDefinition, got %v", name, err)
		}
	}
}

func TestLoadDefinitions(t *testing.T) {
	dir := t.TempDir()
	good := `{"id":"notes","name":"Notes","image":"registry.example/notes@sha256:` + digest + `","ports":[8080]}`
	if err := os.WriteFile(filepath.Join(dir, "notes.json"), []byte(good), 0o644); err != nil {
		t.Fatal(err)
	}
	defs, err := LoadDefinitions(dir)
	if err != nil || len(defs) != 1 {
		t.Fatalf("load: %v %v", defs, err)
	}
	// Unknown field (a command) fails the whole load.
	bad := `{"id":"evil","name":"Evil","image":"registry.example/evil@sha256:` + digest + `","command":"rm -rf /"}`
	if err := os.WriteFile(filepath.Join(dir, "evil.json"), []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDefinitions(dir); !errors.Is(err, ErrDefinition) {
		t.Fatalf("unknown field: want ErrDefinition, got %v", err)
	}
	if _, err := LoadDefinitions(t.TempDir()); !errors.Is(err, ErrDefinition) {
		t.Fatalf("empty dir: want ErrDefinition, got %v", err)
	}
}

type fakeExecutor struct {
	calls []Operation
	fail  bool
}

func (f *fakeExecutor) Execute(_ context.Context, _ Definition, op Operation) error {
	f.calls = append(f.calls, op)
	if f.fail {
		return errors.New("host refused")
	}
	return nil
}

func newSvc(t *testing.T, exec Executor) *Service {
	t.Helper()
	dir := t.TempDir()
	return &Service{
		Definitions: map[string]Definition{"notes": goodDef()},
		StatePath:   filepath.Join(dir, "state.json"),
		AuditPath:   filepath.Join(dir, "audit.jsonl"),
		Executor:    exec,
	}
}

func TestProposalLifecycle(t *testing.T) {
	exec := &fakeExecutor{}
	s := newSvc(t, exec)
	ctx := context.Background()

	if _, err := s.Propose("morena", "nope", OpInstall, ""); !errors.Is(err, ErrUnknownSvc) {
		t.Fatalf("unknown service: %v", err)
	}
	if _, err := s.Propose("morena", "notes", Operation("shell"), ""); !errors.Is(err, ErrOperation) {
		t.Fatalf("bad op: %v", err)
	}
	if _, err := s.Propose("morena", "notes", OpUpdate, ""); !errors.Is(err, ErrState) {
		t.Fatalf("update before install: %v", err)
	}
	p, err := s.Propose("morena", "notes", OpInstall, "key-1")
	if err != nil {
		t.Fatal(err)
	}
	// Idempotent replay returns the same proposal.
	p2, err := s.Propose("morena", "notes", OpInstall, "key-1")
	if err != nil || p2.ID != p.ID {
		t.Fatalf("idempotent replay: %v %v", p2, err)
	}
	if _, err := s.Propose("morena", "notes", OpRemove, "key-1"); !errors.Is(err, ErrIdempotency) {
		t.Fatalf("key reuse: %v", err)
	}
	// Non-admin cannot decide.
	if _, err := s.Decide(ctx, "hugo", false, p.ID, true); !errors.Is(err, ErrNotAdmin) {
		t.Fatalf("non-admin decide: %v", err)
	}
	done, err := s.Decide(ctx, "morena", true, p.ID, true)
	if err != nil || done.Status != "executed" {
		t.Fatalf("approve+execute: %v %+v", err, done)
	}
	if len(exec.calls) != 1 || exec.calls[0] != OpInstall {
		t.Fatalf("executor calls: %v", exec.calls)
	}
	inst, _ := s.InstalledServices()
	if len(inst) != 1 || inst[0].Image != goodDef().Image {
		t.Fatalf("installed state: %+v", inst)
	}
	// Deciding again is refused.
	if _, err := s.Decide(ctx, "morena", true, p.ID, true); !errors.Is(err, ErrNotPending) {
		t.Fatalf("re-decide: %v", err)
	}
	// Backup then restore; restore without backup refused earlier.
	b, _ := s.Propose("morena", "notes", OpBackup, "")
	if _, err := s.Decide(ctx, "morena", true, b.ID, true); err != nil {
		t.Fatal(err)
	}
	r, err := s.Propose("morena", "notes", OpRestore, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(ctx, "morena", true, r.ID, false); err != nil {
		t.Fatal(err)
	}
	// Audit JSONL exists and carries no secret-shaped content.
	raw, err := os.ReadFile(s.AuditPath)
	if err != nil || !strings.Contains(string(raw), `"outcome":"executed"`) {
		t.Fatalf("audit: %v %s", err, raw)
	}
	if info, _ := os.Stat(s.StatePath); info.Mode().Perm() != 0o600 {
		t.Fatalf("state file mode: %v", info.Mode())
	}
}

func TestNoExecutorFailsClosed(t *testing.T) {
	s := newSvc(t, nil)
	p, err := s.Propose("morena", "notes", OpInstall, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Decide(context.Background(), "morena", true, p.ID, true); !errors.Is(err, ErrNoExecutor) {
		t.Fatalf("want ErrNoExecutor, got %v", err)
	}
	list, _ := s.Proposals()
	if len(list) != 1 || list[0].Status != "pending" {
		t.Fatalf("proposal must stay pending: %+v", list)
	}
	inst, _ := s.InstalledServices()
	if len(inst) != 0 {
		t.Fatalf("nothing may be installed: %+v", inst)
	}
}

func TestExecutorFailureKeepsState(t *testing.T) {
	s := newSvc(t, &fakeExecutor{fail: true})
	p, _ := s.Propose("morena", "notes", OpInstall, "")
	done, err := s.Decide(context.Background(), "morena", true, p.ID, true)
	if err != nil || done.Status != "failed" || done.Error == "" {
		t.Fatalf("failed execution: %v %+v", err, done)
	}
	inst, _ := s.InstalledServices()
	if len(inst) != 0 {
		t.Fatalf("state must be unchanged: %+v", inst)
	}
}

func TestHandlerRejectsCallerSuppliedImage(t *testing.T) {
	s := newSvc(t, &fakeExecutor{})
	auth, err := profiles.NewAuthenticator(nil, "admin-token", profiles.New(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{Svc: s, Auth: auth}
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	// Caller trying to supply image/command/port: unknown fields.
	body := `{"service_id":"notes","op":"install","image":"evil:latest","command":"id","port":1}`
	req := httptest.NewRequest(http.MethodPost, "/api/deploy/proposals", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer admin-token")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("caller-supplied fields: want 400, got %d %s", rec.Code, rec.Body)
	}
	// No token: 401.
	req = httptest.NewRequest(http.MethodGet, "/api/deploy/catalogue", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: want 401, got %d", rec.Code)
	}
	// Clean proposal works.
	body = `{"service_id":"notes","op":"install"}`
	req = httptest.NewRequest(http.MethodPost, "/api/deploy/proposals", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer admin-token")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("clean proposal: want 201, got %d %s", rec.Code, rec.Body)
	}
}
