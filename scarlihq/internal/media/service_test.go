package media

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeExec struct {
	mu      sync.Mutex
	outputs []string
	err     error
	block   chan struct{}
}

func (f *fakeExec) Run(ctx context.Context, job Job) ([]string, error) {
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.outputs, f.err
}

func testService(t *testing.T) *Service {
	t.Helper()
	dir := t.TempDir()
	n := 0
	return &Service{
		Cfg: Config{
			Schema: ConfigSchema, TotalVRAMBytes: 16 << 30,
			OutputRoot:             filepath.Join(dir, "out"),
			AllowlistedCustomNodes: []string{"node-a"},
			Models:                 []ModelEntry{{ID: "model-a", Licence: "MIT"}},
		},
		StatePath: filepath.Join(dir, "jobs.json"),
		Mode:      func() string { return "creative" },
		Gate:      func(string) (bool, string) { return true, "MIT" },
		Executor:  &fakeExec{outputs: []string{"img-1.png"}},
		Now:       func() time.Time { return time.Unix(1700000000, 0).UTC() },
		NewID:     func() string { n++; return "job-" + string(rune('0'+n)) },
	}
}

func submitOK() SubmitRequest {
	return SubmitRequest{ModelID: "model-a", CustomNodes: []string{"node-a"}, RequestedVRAMBytes: 8 << 30}
}

func TestSubmitCompletesAndReleases(t *testing.T) {
	s := testService(t)
	job, err := s.Submit(context.Background(), "alice", submitOK())
	if err != nil || job.State != JobCompleted || len(job.Outputs) != 1 {
		t.Fatalf("job=%+v err=%v", job, err)
	}
	if !strings.HasSuffix(job.OutputDir, filepath.Join("alice", job.ID)) {
		t.Fatalf("output dir not per-profile: %s", job.OutputDir)
	}
	if fi, err := os.Stat(job.OutputDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("output dir mode: %v %v", fi, err)
	}
	if fi, err := os.Stat(s.StatePath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("ledger mode: %v %v", fi, err)
	}
	if r, _ := s.ReservedVRAMBytes(); r != 0 {
		t.Fatalf("reservation not released: %d", r)
	}
	// Idempotent replay returns the same job.
	req := submitOK()
	req.IdempotencyKey = "k1"
	j1, _ := s.Submit(context.Background(), "alice", req)
	j2, _ := s.Submit(context.Background(), "alice", req)
	if j1.ID != j2.ID {
		t.Fatalf("replay created a second job: %s %s", j1.ID, j2.ID)
	}
	req.RequestedVRAMBytes++
	if _, err := s.Submit(context.Background(), "alice", req); !errors.Is(err, ErrIdempotency) {
		t.Fatalf("idempotency conflict not refused: %v", err)
	}
}

func TestSubmitRefusalsReserveNothing(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Service, *SubmitRequest)
		reason string
	}{
		{"wrong mode", func(s *Service, r *SubmitRequest) { s.Mode = func() string { return "ai" } }, "creative_mode_required"},
		{"unknown model", func(s *Service, r *SubmitRequest) { r.ModelID = "nope" }, "model_not_in_inventory"},
		{"unverified", func(s *Service, r *SubmitRequest) {
			s.Gate = func(string) (bool, string) { return false, "" }
		}, "model_manifest_unverified"},
		{"licence mismatch", func(s *Service, r *SubmitRequest) {
			s.Gate = func(string) (bool, string) { return true, "GPL-3.0" }
		}, "model_licence_mismatch"},
		{"node not allowlisted", func(s *Service, r *SubmitRequest) { r.CustomNodes = []string{"evil"} }, "custom_node_not_allowlisted"},
		{"vram too big", func(s *Service, r *SubmitRequest) { r.RequestedVRAMBytes = 32 << 30 }, "vram_unavailable"},
		{"no executor", func(s *Service, r *SubmitRequest) { s.Executor = nil }, "executor_unavailable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := testService(t)
			req := submitOK()
			tc.mutate(s, &req)
			job, err := s.Submit(context.Background(), "alice", req)
			if err != nil || job.State != JobRefused {
				t.Fatalf("job=%+v err=%v", job, err)
			}
			found := false
			for _, r := range job.Reasons {
				if r == tc.reason {
					found = true
				}
			}
			if !found {
				t.Fatalf("reasons %v missing %s", job.Reasons, tc.reason)
			}
			if r, _ := s.ReservedVRAMBytes(); r != 0 {
				t.Fatalf("refusal reserved VRAM: %d", r)
			}
		})
	}
}

func TestConcurrentReservationAndCancel(t *testing.T) {
	s := testService(t)
	block := make(chan struct{})
	s.Executor = &fakeExec{outputs: []string{"a.png"}, block: block}
	done := make(chan Job, 1)
	go func() {
		j, _ := s.Submit(context.Background(), "alice", submitOK())
		done <- j
	}()
	// Wait until the reservation is visible.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if r, _ := s.ReservedVRAMBytes(); r == 8<<30 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reservation never appeared")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Second 8 GiB job fits (16 total), third does not.
	jobs, _ := s.Jobs("alice", false)
	if len(jobs) != 1 {
		t.Fatalf("jobs=%v", jobs)
	}
	if _, err := s.Cancel("bob", false, jobs[0].ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign cancel not refused: %v", err)
	}
	if _, err := s.Cancel("alice", false, jobs[0].ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	j := <-done
	if j.State != JobCancelled {
		t.Fatalf("state=%s", j.State)
	}
	if r, _ := s.ReservedVRAMBytes(); r != 0 {
		t.Fatalf("cancel did not release: %d", r)
	}
}

func TestInterruptedJobReleasedOnLoad(t *testing.T) {
	s := testService(t)
	raw := `{"jobs":[{"id":"job-x","profile_id":"alice","model_id":"model-a","requested_vram_bytes":8589934592,"state":"running","created_at":"2023-11-14T00:00:00Z"}]}`
	if err := os.WriteFile(s.StatePath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	jobs, err := s.Jobs("alice", false)
	if err != nil || len(jobs) != 1 || jobs[0].State != JobFailed {
		t.Fatalf("jobs=%+v err=%v", jobs, err)
	}
	if r, _ := s.ReservedVRAMBytes(); r != 0 {
		t.Fatalf("interrupted reservation kept: %d", r)
	}
	// Profile isolation.
	if jobs, _ := s.Jobs("bob", false); len(jobs) != 0 {
		t.Fatalf("foreign jobs visible: %v", jobs)
	}
	if jobs, _ := s.Jobs("household", true); len(jobs) != 1 {
		t.Fatalf("admin cannot see all: %v", jobs)
	}
}

func TestConfigValidation(t *testing.T) {
	base := testService(t).Cfg
	bad := []func(*Config){
		func(c *Config) { c.Schema = "x" },
		func(c *Config) { c.TotalVRAMBytes = 0 },
		func(c *Config) { c.OutputRoot = "relative" },
		func(c *Config) { c.AllowlistedCustomNodes = []string{"Bad Node"} },
		func(c *Config) { c.Models = nil },
		func(c *Config) { c.Models[0].Licence = "" },
		func(c *Config) { c.Models = append(c.Models, c.Models[0]) },
	}
	for i, mutate := range bad {
		c := base
		c.Models = append([]ModelEntry(nil), base.Models...)
		mutate(&c)
		if err := c.Validate(); err == nil {
			t.Fatalf("case %d accepted", i)
		}
	}
	if err := base.Validate(); err != nil {
		t.Fatal(err)
	}
}
