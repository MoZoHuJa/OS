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

// adminFakeIndex adds the slice B operations surface to fakeIndex.
type adminFakeIndex struct {
	*fakeIndex
	ensuredDim int
}

func (a *adminFakeIndex) EnsureCollection(_ context.Context, dim int) error {
	a.ensuredDim = dim
	return nil
}
func (a *adminFakeIndex) ListIDs(_ context.Context) ([]string, error) {
	var ids []string
	for id := range a.points {
		ids = append(ids, id)
	}
	return ids, nil
}

type fakeLexical struct{ hits []Hit }

func (f fakeLexical) Search(_ context.Context, _, _ string, _ int) ([]Hit, error) {
	return f.hits, nil
}

func TestCaptureDedupGateAndScrub(t *testing.T) {
	s, idx, _ := newSvc(t)
	existing := remember(t, s, "hugo", SensitivityNormal, "Hugo likes trains.")
	res, err := s.Capture(context.Background(), CaptureInput{
		Profile: "hugo", Author: "hugo", SessionID: "sess-1",
		Items: []CaptureItem{
			{Kind: KindSemantic, Title: "t", Content: "hugo   likes TRAINS."},                         // dup of existing
			{Kind: KindEpisodic, Title: "trip", Content: "Went to the lake."},                         // stored
			{Kind: KindEpisodic, Title: "trip", Content: "Went to the lake."},                         // dup in batch
			{Kind: KindNote, Sensitivity: SensitivitySensitive, Title: "s", Content: "family matter"}, // pending inbox
			{Kind: KindNote, Title: "k", Content: "password=hunter2secret"},                           // scrubbed
			{Kind: Kind("bogus"), Title: "x", Content: "y"},                                           // refused
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Stored) != 3 || len(res.Duplicates) != 2 || len(res.Refused) != 1 {
		t.Fatalf("capture result: stored=%d dup=%d refused=%d (%+v)", len(res.Stored), len(res.Duplicates), len(res.Refused), res)
	}
	if res.Duplicates[0] != existing.ID {
		t.Fatalf("duplicate points at %s, want existing %s", res.Duplicates[0], existing.ID)
	}
	for _, r := range res.Stored {
		if r.Source != "capture:session:sess-1" {
			t.Fatalf("provenance = %q", r.Source)
		}
		if strings.Contains(r.Content, "hunter2secret") {
			t.Fatal("secret survived capture scrubbing")
		}
		if r.Sensitivity == SensitivitySensitive {
			if r.Status != StatusPending {
				t.Fatal("sensitive capture not pending")
			}
			if _, ok := idx.points[r.ID]; ok {
				t.Fatal("pending capture indexed")
			}
		}
	}
	if _, err := s.Capture(context.Background(), CaptureInput{
		Profile: "hugo", Author: "hugo",
		Items: []CaptureItem{{Kind: KindNote, Title: "x", Content: "y"}},
	}); err == nil {
		t.Fatal("capture without source/session accepted")
	}
}

func TestConsolidationProposalApprovalRetire(t *testing.T) {
	s, _, _ := newSvc(t)
	a := remember(t, s, "hugo", SensitivityNormal, "Hugo likes trains.")
	b := remember(t, s, "hugo", SensitivityNormal, "Hugo collects model trains.")
	foreign := remember(t, s, "mon", SensitivityNormal, "mon fact")

	if _, err := s.ProposeConsolidation(context.Background(), "hugo", false, "hugo",
		[]string{a.ID, foreign.ID}, "x", "y"); err == nil {
		t.Fatal("cross-profile consolidation accepted")
	}
	prop, err := s.ProposeConsolidation(context.Background(), "hugo", false, "hugo",
		[]string{a.ID, b.ID}, "Trains", "Hugo likes and collects model trains.")
	if err != nil {
		t.Fatal(err)
	}
	if prop.Status != StatusPending || len(prop.Supersedes) != 2 {
		t.Fatalf("proposal not pending with supersedes: %+v", prop)
	}
	// Originals untouched and still recallable; retire refused pre-approval.
	if _, err := s.RetireSuperseded(context.Background(), "hugo", false, prop.ID); err == nil {
		t.Fatal("retired originals before approval")
	}
	if _, err := s.find(a.ID); err != nil {
		t.Fatal("original deleted by proposing")
	}
	if _, err := s.Approve(context.Background(), "hugo", false, prop.ID); err != nil {
		t.Fatal(err)
	}
	retired, err := s.RetireSuperseded(context.Background(), "hugo", false, prop.ID)
	if err != nil || len(retired) != 2 {
		t.Fatalf("retire: %v %v", retired, err)
	}
	if _, err := s.find(a.ID); !os.IsNotExist(err) {
		t.Fatal("original survived retire")
	}
	if _, err := s.find(prop.ID); err != nil {
		t.Fatal("proposal deleted by retire")
	}
}

func TestRebuildAndVerifyIndex(t *testing.T) {
	dir := t.TempDir()
	idx := &adminFakeIndex{fakeIndex: newFakeIndex()}
	s := &Service{Vault: &Vault{Dir: dir}, Index: idx, Embedder: fakeEmbedder{}}
	keep := remember(t, s, "hugo", SensitivityNormal, "keep me")
	remember(t, s, "hugo", SensitivitySensitive, "pending, never indexed")
	// Simulate drift: an orphan point and a missing approved record.
	idx.points["mem-0000000000000000"] = &Record{ID: "mem-0000000000000000", Profile: "hugo"}
	delete(idx.points, keep.ID)

	rep, err := s.VerifyIndex(context.Background(), "hugo", false)
	if err == nil || rep != nil {
		t.Fatal("non-admin verified the index")
	}
	rep, err = s.VerifyIndex(context.Background(), "household", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Orphans) != 1 || len(rep.Missing) != 1 || rep.Missing[0] != keep.ID || rep.VaultPending != 1 {
		t.Fatalf("verify report: %+v", rep)
	}
	rep, err = s.RebuildIndex(context.Background(), "household", true)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Indexed != 1 || rep.Removed != 1 || idx.ensuredDim != 3 {
		t.Fatalf("rebuild report: %+v dim=%d", rep, idx.ensuredDim)
	}
	if _, ok := idx.points[keep.ID]; !ok {
		t.Fatal("approved record not re-indexed")
	}
	if _, ok := idx.points["mem-0000000000000000"]; ok {
		t.Fatal("orphan survived rebuild")
	}
	rep, err = s.VerifyIndex(context.Background(), "household", true)
	if err != nil || len(rep.Orphans) != 0 || len(rep.Missing) != 0 {
		t.Fatalf("post-rebuild verify: %+v %v", rep, err)
	}
}

func TestHybridRecallFusionAndIsolation(t *testing.T) {
	s, _, _ := newSvc(t)
	both := remember(t, s, "hugo", SensitivityNormal, "trains and lakes")
	vecOnly := remember(t, s, "hugo", SensitivityNormal, "vector neighbour")
	lexOnly := remember(t, s, "hugo", SensitivityNormal, "exact keyword hit")
	foreign := remember(t, s, "mon", SensitivityNormal, "mon private")
	// Deterministic vector ranking: both, vecOnly, foreign.
	s.Index = &rankedIndex{hits: []Hit{
		{ID: both.ID, Profile: "hugo", Score: 0.9},
		{ID: vecOnly.ID, Profile: "hugo", Score: 0.8},
		{ID: foreign.ID, Profile: "mon", Score: 0.99},
	}}
	s.Lexical = fakeLexical{hits: []Hit{
		{ID: lexOnly.ID, Profile: "hugo", Score: 5},
		{ID: both.ID, Profile: "hugo", Score: 4},
	}}
	hits, err := s.Recall(context.Background(), "hugo", false, "trains", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 3 {
		t.Fatalf("hybrid hits = %d, want 3 (foreign filtered): %+v", len(hits), hits)
	}
	if hits[0].Record.ID != both.ID || len(hits[0].Sources) != 2 {
		t.Fatalf("record found by both backends must rank first with both sources: %+v", hits[0])
	}
	if hits[0].Record.Source == "" {
		t.Fatal("recall hit without citation source")
	}
}

type rankedIndex struct{ hits []Hit }

func (r *rankedIndex) Upsert(_ context.Context, _ *Record, _ []float32) error { return nil }
func (r *rankedIndex) Delete(_ context.Context, _ string) error               { return nil }
func (r *rankedIndex) Search(_ context.Context, _ []float32, _ int) ([]Hit, error) {
	return r.hits, nil
}

func TestQdrantAdminOpsAgainstFake(t *testing.T) {
	var createdDim int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/collections/scarlix-memory":
			http.NotFound(w, r)
		case r.Method == http.MethodPut && r.URL.Path == "/collections/scarlix-memory":
			var body struct {
				Vectors struct {
					Size int `json:"size"`
				} `json:"vectors"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			createdDim = body.Vectors.Size
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case strings.Contains(r.URL.Path, "/points/scroll"):
			_, _ = w.Write([]byte(`{"result":{"points":[{"id":"` +
				qdrantPointID("mem-0123456789abcdef") +
				`","payload":{"record_id":"mem-0123456789abcdef"}}],"next_page_offset":null}}`))
		case strings.Contains(r.URL.Path, "/points/search"):
			_, _ = w.Write([]byte(`{"result":[{"id":"` +
				qdrantPointID("mem-0123456789abcdef") +
				`","score":0.8,"payload":{"record_id":"mem-0123456789abcdef","profile":"hugo"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	q, err := NewQdrantIndex(srv.URL, "scarlix-memory")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.EnsureCollection(context.Background(), 384); err != nil || createdDim != 384 {
		t.Fatalf("ensure: %v dim=%d", err, createdDim)
	}
	ids, err := q.ListIDs(context.Background())
	if err != nil || len(ids) != 1 || ids[0] != "mem-0123456789abcdef" {
		t.Fatalf("listids: %v %v", ids, err)
	}
	hits, err := q.Search(context.Background(), []float32{1}, 5)
	if err != nil || len(hits) != 1 || hits[0].ID != "mem-0123456789abcdef" {
		t.Fatalf("search must surface the vault record id, not the point uuid: %v %+v", err, hits)
	}
	// Point ids are UUID-shaped (real Qdrant rejects "mem-...").
	pid := qdrantPointID("mem-0123456789abcdef")
	if len(pid) != 36 || pid[14] != '5' {
		t.Fatalf("point id not uuid-shaped: %s", pid)
	}
}

func TestQmdContractAgainstFakeTool(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "qmd")
	script := "#!/bin/sh\necho '{\"id\":\"mem-0123456789abcdef\",\"score\":2.5}'\necho 'not json'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	q := &QmdSearcher{Bin: bin, VaultDir: dir}
	hits, err := q.Search(context.Background(), "hugo", "trains", 5)
	if err != nil || len(hits) != 1 || hits[0].Score != 2.5 {
		t.Fatalf("qmd contract: %v %+v", err, hits)
	}
}

func TestExportRespectsIsolation(t *testing.T) {
	s, _, _ := newSvc(t)
	remember(t, s, "hugo", SensitivityNormal, "hugo fact")
	remember(t, s, "mon", SensitivityNormal, "mon fact")
	bundle, err := s.Export("hugo", false)
	if err != nil || len(bundle.Records) != 1 || bundle.Records[0].Profile != "hugo" {
		t.Fatalf("export leaked across profiles: %+v %v", bundle, err)
	}
	bundle, err = s.Export("household", true)
	if err != nil || len(bundle.Records) != 2 {
		t.Fatalf("admin export: %+v %v", bundle, err)
	}
}
