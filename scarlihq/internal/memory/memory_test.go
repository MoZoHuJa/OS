package memory

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeIndex struct {
	points map[string]*Record
	vecs   map[string][]float32
}

func newFakeIndex() *fakeIndex {
	return &fakeIndex{points: map[string]*Record{}, vecs: map[string][]float32{}}
}
func (f *fakeIndex) Upsert(_ context.Context, r *Record, v []float32) error {
	cp := *r
	f.points[r.ID] = &cp
	f.vecs[r.ID] = v
	return nil
}
func (f *fakeIndex) Delete(_ context.Context, id string) error {
	delete(f.points, id)
	delete(f.vecs, id)
	return nil
}
func (f *fakeIndex) Search(_ context.Context, _ []float32, limit int) ([]Hit, error) {
	var hits []Hit
	for id, r := range f.points {
		hits = append(hits, Hit{ID: id, Profile: r.Profile, Score: 0.9})
		if len(hits) >= limit {
			break
		}
	}
	return hits, nil
}

type fakeEmbedder struct{}

func (fakeEmbedder) Embed(_ context.Context, _, text string) ([]float32, error) {
	return []float32{float32(len(text)%7) + 1, 0.5, 0.25}, nil
}

func newSvc(t *testing.T) (*Service, *fakeIndex, string) {
	t.Helper()
	dir := t.TempDir()
	idx := newFakeIndex()
	return &Service{Vault: &Vault{Dir: dir}, Index: idx, Embedder: fakeEmbedder{}}, idx, dir
}

func remember(t *testing.T, s *Service, profile string, sens Sensitivity, content string) *Record {
	t.Helper()
	r, err := s.Remember(context.Background(), RememberInput{
		Profile: profile, Author: profile, Kind: KindSemantic, Sensitivity: sens,
		Title: "t", Content: content, Source: "test-session",
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRememberProvenanceAndVault(t *testing.T) {
	s, idx, dir := newSvc(t)
	r := remember(t, s, "hugo", SensitivityNormal, "Hugo likes trains.")
	if r.Status != StatusApproved || r.Source != "test-session" || r.Author != "hugo" || r.CreatedAt.IsZero() {
		t.Fatalf("provenance/status wrong: %+v", r)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "hugo", r.ID+".md"))
	if err != nil || !strings.Contains(string(raw), "Hugo likes trains.") {
		t.Fatalf("vault file: %v %s", err, raw)
	}
	if _, ok := idx.points[r.ID]; !ok {
		t.Fatal("approved record not indexed")
	}
	if _, err := s.Remember(context.Background(), RememberInput{
		Profile: "hugo", Author: "hugo", Kind: KindNote, Sensitivity: SensitivityNormal,
		Title: "x", Content: "y", // no source
	}); err == nil {
		t.Fatal("record without provenance source accepted")
	}
}

func TestSensitiveApprovalGate(t *testing.T) {
	s, idx, _ := newSvc(t)
	r := remember(t, s, "hugo", SensitivitySensitive, "family secret fact")
	if r.Status != StatusPending {
		t.Fatalf("sensitive record status = %s, want pending", r.Status)
	}
	if _, ok := idx.points[r.ID]; ok {
		t.Fatal("pending record was indexed before approval")
	}
	hits, err := s.Recall(context.Background(), "hugo", false, "secret", 10)
	if err != nil || len(hits) != 0 {
		t.Fatalf("pending record recallable: %v %+v", err, hits)
	}
	if _, err := s.Approve(context.Background(), "mon", false, r.ID); err == nil {
		t.Fatal("foreign profile approved a sensitive record")
	}
	if _, err := s.Approve(context.Background(), "hugo", false, r.ID); err != nil {
		t.Fatal(err)
	}
	hits, err = s.Recall(context.Background(), "hugo", false, "secret", 10)
	if err != nil || len(hits) != 1 || hits[0].Record.Source != "test-session" {
		t.Fatalf("approved record not recallable with citation: %v %+v", err, hits)
	}
}

func TestProfileIsolationAndSharing(t *testing.T) {
	s, _, _ := newSvc(t)
	remember(t, s, "hugo", SensitivityNormal, "hugo private")
	shared, err := s.Remember(context.Background(), RememberInput{
		Profile: "hugo", Author: "hugo", Kind: KindNote, Sensitivity: SensitivityNormal,
		Title: "shared", Content: "for mon too", Source: "test", SharedWith: []string{"mon"},
	})
	if err != nil {
		t.Fatal(err)
	}
	monList, err := s.ListVisible("mon", false)
	if err != nil || len(monList) != 1 || monList[0].ID != shared.ID {
		t.Fatalf("mon sees %+v, want only the shared record", monList)
	}
	hits, err := s.Recall(context.Background(), "mon", false, "hugo", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if h.Record.Profile == "hugo" && len(h.Record.SharedWith) == 0 {
			t.Fatalf("recall leaked a private record across profiles: %+v", h.Record)
		}
	}
}

func TestForgetDeletesVaultAndIndex(t *testing.T) {
	s, idx, dir := newSvc(t)
	r := remember(t, s, "hugo", SensitivityNormal, "to be forgotten")
	if err := s.Forget(context.Background(), "mon", false, r.ID); err == nil {
		t.Fatal("foreign profile forgot a record")
	}
	if err := s.Forget(context.Background(), "hugo", false, r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "hugo", r.ID+".md")); !os.IsNotExist(err) {
		t.Fatal("vault file survived forget")
	}
	if _, ok := idx.points[r.ID]; ok {
		t.Fatal("index point survived forget")
	}
	if err := s.Forget(context.Background(), "hugo", false, r.ID); err != nil {
		t.Fatalf("forget not idempotent: %v", err)
	}
}

func TestScrubbingKeepsSecretsOut(t *testing.T) {
	s, idx, dir := newSvc(t)
	secret := "Bearer abcdefghijklmnopqrstuvwxyz0123456789"
	r := remember(t, s, "hugo", SensitivityNormal, "key is "+secret+" and password=hunter2secret")
	if !r.Scrubbed {
		t.Fatal("scrubbed flag not set")
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "hugo", r.ID+".md"))
	if strings.Contains(string(raw), "abcdefghijklmnopqrstuvwxyz") || strings.Contains(string(raw), "hunter2secret") {
		t.Fatalf("secret reached the vault: %s", raw)
	}
	if strings.Contains(idx.points[r.ID].Content, "hunter2secret") {
		t.Fatal("secret reached the index")
	}
}

func TestRecallUnavailableWithoutBackends(t *testing.T) {
	s := &Service{Vault: &Vault{Dir: t.TempDir()}}
	if _, err := s.Recall(context.Background(), "hugo", false, "q", 5); err == nil {
		t.Fatal("recall without index/embedder/qmd did not refuse")
	}
	// Vault-only writes still work.
	remember(t, s, "hugo", SensitivityNormal, "vault only")
}

func TestQdrantAdapterAgainstFake(t *testing.T) {
	var sawUpsert, sawDelete bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/points"):
			sawUpsert = true
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case strings.Contains(r.URL.Path, "/points/delete"):
			sawDelete = true
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case strings.Contains(r.URL.Path, "/points/search"):
			_, _ = w.Write([]byte(`{"result":[{"id":"mem-0123456789abcdef","score":0.8,"payload":{"profile":"hugo"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	q, err := NewQdrantIndex(srv.URL, "scarlix-memory")
	if err != nil {
		t.Fatal(err)
	}
	rec := &Record{ID: "mem-0123456789abcdef", Profile: "hugo", Kind: KindNote, Status: StatusApproved}
	if err := q.Upsert(context.Background(), rec, []float32{1, 2}); err != nil || !sawUpsert {
		t.Fatalf("upsert: %v saw=%v", err, sawUpsert)
	}
	hits, err := q.Search(context.Background(), []float32{1, 2}, 5)
	if err != nil || len(hits) != 1 || hits[0].Profile != "hugo" {
		t.Fatalf("search: %v %+v", err, hits)
	}
	if err := q.Delete(context.Background(), rec.ID); err != nil || !sawDelete {
		t.Fatalf("delete: %v saw=%v", err, sawDelete)
	}
	if _, err := NewQdrantIndex("http://example.com:6333", "x"); err == nil {
		t.Fatal("cloud qdrant URL accepted")
	}
}

func TestGatewayEmbedderPerProfileKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer hugo-key" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"data": []map[string]interface{}{{"embedding": []float32{0.1, 0.2}}},
		})
	}))
	defer srv.Close()
	g, err := NewGatewayEmbedder(srv.URL, "scarlix-embed", map[string]string{"hugo": "hugo-key"})
	if err != nil {
		t.Fatal(err)
	}
	vec, err := g.Embed(context.Background(), "hugo", "text")
	if err != nil || len(vec) != 2 {
		t.Fatalf("embed: %v %v", err, vec)
	}
	if _, err := g.Embed(context.Background(), "mon", "text"); err == nil {
		t.Fatal("embedding without a per-profile key succeeded")
	}
}

func TestAuditCarriesNoContent(t *testing.T) {
	s, _, _ := newSvc(t)
	var lines []AuditRecord
	s.Audit = func(a AuditRecord) { lines = append(lines, a) }
	remember(t, s, "hugo", SensitivityNormal, "very private content xyz")
	raw, _ := json.Marshal(lines)
	if strings.Contains(string(raw), "very private") {
		t.Fatalf("audit leaked content: %s", raw)
	}
}
