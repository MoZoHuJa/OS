package media

// Slice B: the ComfyUI job service behind the slice A admission
// policy, in the running process. Opt-in and fail-closed:
//
//   - the root-owned config (scarlix.media/v1) declares the VRAM
//     budget, the per-profile output root, the custom-node
//     allowlist and the model licence inventory; anything malformed
//     fails the whole load;
//   - a job is admitted only through EvaluateComfyUI (creative
//     mode, verified manifest, declared licence, allowlisted
//     nodes, VRAM that fits what is not already reserved);
//   - the reservation is recorded in a durable 0600 job ledger
//     before the executor runs and released when the job reaches a
//     terminal state; a crash leaves "running" jobs that the next
//     load marks failed/interrupted, never silently resumed;
//   - without an executor (the isolated ComfyUI API client, not
//     wired yet) admitted jobs refuse with executor_unavailable
//     and reserve nothing — the deploy-executor discipline;
//   - outputs land in <output_root>/<profile>/<job>/ (0700) and
//     only plain basenames are recorded.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const ConfigSchema = "scarlix.media/v1"

var (
	ErrConfig      = errors.New("media: invalid config")
	ErrIdempotency = errors.New("media: idempotency key reused with a different request")
	ErrNotFound    = errors.New("media: job not found")
	modelIDRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)
	profileRe      = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
)

// ModelEntry is one row of the model licence inventory. The
// licence is declared by the operator and cross-checked against
// the verified manifest at submit time; a mismatch refuses.
type ModelEntry struct {
	ID      string `json:"id"`
	Licence string `json:"licence"`
}

// Config is the root-owned media service declaration.
type Config struct {
	Schema                 string       `json:"schema"`
	TotalVRAMBytes         uint64       `json:"total_vram_bytes"`
	OutputRoot             string       `json:"output_root"`
	AllowlistedCustomNodes []string     `json:"allowlisted_custom_nodes,omitempty"`
	Models                 []ModelEntry `json:"models"`
}

func (c Config) Validate() error {
	if c.Schema != ConfigSchema {
		return fmt.Errorf("%w: unknown schema %q", ErrConfig, c.Schema)
	}
	if c.TotalVRAMBytes == 0 {
		return fmt.Errorf("%w: total_vram_bytes is required (capacity is declared, never guessed)", ErrConfig)
	}
	if !filepath.IsAbs(c.OutputRoot) {
		return fmt.Errorf("%w: output_root must be absolute", ErrConfig)
	}
	seen := map[string]bool{}
	for _, n := range c.AllowlistedCustomNodes {
		if !customNodeRe.MatchString(n) || seen[n] {
			return fmt.Errorf("%w: bad or duplicate allowlisted custom node %q", ErrConfig, n)
		}
		seen[n] = true
	}
	if len(c.Models) == 0 {
		return fmt.Errorf("%w: model licence inventory is empty", ErrConfig)
	}
	seen = map[string]bool{}
	for _, m := range c.Models {
		if !modelIDRe.MatchString(m.ID) || seen[m.ID] {
			return fmt.Errorf("%w: bad or duplicate model id %q", ErrConfig, m.ID)
		}
		if strings.TrimSpace(m.Licence) == "" {
			return fmt.Errorf("%w: model %s declares no licence", ErrConfig, m.ID)
		}
		seen[m.ID] = true
	}
	return nil
}

// LoadConfig reads and validates the root-owned config file.
// Unknown fields fail the load.
func LoadConfig(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var c Config
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("%w: %v", ErrConfig, err)
	}
	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

// JobState is the closed job lifecycle.
type JobState string

const (
	JobRefused   JobState = "refused"
	JobRunning   JobState = "running"
	JobCompleted JobState = "completed"
	JobFailed    JobState = "failed"
	JobCancelled JobState = "cancelled"
)

func (s JobState) terminal() bool { return s != JobRunning }

// Job is one ledger record. It carries no prompt/workflow payload:
// that belongs to the isolated service, never to this ledger.
type Job struct {
	ID                 string    `json:"id"`
	ProfileID          string    `json:"profile_id"`
	ModelID            string    `json:"model_id"`
	ModelLicence       string    `json:"model_licence,omitempty"`
	CustomNodes        []string  `json:"custom_nodes,omitempty"`
	RequestedVRAMBytes uint64    `json:"requested_vram_bytes"`
	State              JobState  `json:"state"`
	Reasons            []string  `json:"reasons,omitempty"`
	Outputs            []string  `json:"outputs,omitempty"`
	OutputDir          string    `json:"output_dir,omitempty"`
	IdempotencyKey     string    `json:"idempotency_key,omitempty"`
	Error              string    `json:"error,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
	FinishedAt         time.Time `json:"finished_at,omitempty"`
}

// Executor runs one admitted job against the isolated ComfyUI
// service and returns output basenames written into job.OutputDir.
// The real API client is not wired yet; tests use a fake.
type Executor interface {
	Run(ctx context.Context, job Job) ([]string, error)
}

// Gate resolves manifest verification for a model id (production:
// modelmeta.ProductionManifestGate). Licence may be empty when the
// manifest declares none; a non-empty licence must match the
// inventory declaration.
type Gate func(modelID string) (verified bool, licence string)

// Service is the media job service.
type Service struct {
	Cfg       Config
	StatePath string
	Mode      func() string // current host mode; nil = unknown = refuse
	Gate      Gate          // nil = nothing verified = refuse
	Executor  Executor      // nil = executor_unavailable refusal
	Audit     func(Job)
	Now       func() time.Time
	NewID     func() string

	mu      sync.Mutex
	loaded  bool
	jobs    []Job
	cancels map[string]context.CancelFunc
}

type ledger struct {
	Jobs []Job `json:"jobs"`
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

func (s *Service) newID() string {
	if s.NewID != nil {
		return s.NewID()
	}
	return fmt.Sprintf("job-%d", s.now().UnixNano())
}

// loadLocked reads the ledger once; running jobs from a previous
// process are marked failed/interrupted so their reservation is
// released and never silently resumed.
func (s *Service) loadLocked() error {
	if s.loaded {
		return nil
	}
	s.loaded = true
	s.cancels = map[string]context.CancelFunc{}
	raw, err := os.ReadFile(s.StatePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var l ledger
	if err := json.Unmarshal(raw, &l); err != nil {
		return fmt.Errorf("media: corrupt job ledger (fail closed): %w", err)
	}
	s.jobs = l.Jobs
	changed := false
	for i := range s.jobs {
		if s.jobs[i].State == JobRunning {
			s.jobs[i].State = JobFailed
			s.jobs[i].Error = "interrupted: process restarted while job was running; reservation released"
			s.jobs[i].FinishedAt = s.now()
			changed = true
		}
	}
	if changed {
		return s.saveLocked()
	}
	return nil
}

func (s *Service) saveLocked() error {
	raw, err := json.MarshalIndent(ledger{Jobs: s.jobs}, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.StatePath + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.StatePath)
}

func (s *Service) audit(j Job) {
	if s.Audit != nil {
		s.Audit(j)
	}
}

// ReservedVRAMBytes sums the VRAM held by running jobs.
func (s *Service) ReservedVRAMBytes() (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return 0, err
	}
	return s.reservedLocked(), nil
}

func (s *Service) reservedLocked() uint64 {
	var sum uint64
	for _, j := range s.jobs {
		if j.State == JobRunning {
			sum += j.RequestedVRAMBytes
		}
	}
	return sum
}

// SubmitRequest is the typed caller input: model, nodes, VRAM.
// No image, command, path, port or workflow payload.
type SubmitRequest struct {
	ModelID            string   `json:"model_id"`
	CustomNodes        []string `json:"custom_nodes,omitempty"`
	RequestedVRAMBytes uint64   `json:"requested_vram_bytes"`
	IdempotencyKey     string   `json:"idempotency_key,omitempty"`
}

// Submit evaluates admission, records the reservation, runs the
// executor and releases the reservation at the terminal state.
// A refusal is data (job with state refused + reasons), not an
// error; errors are ledger/IO failures and idempotency conflicts.
func (s *Service) Submit(ctx context.Context, profileID string, req SubmitRequest) (Job, error) {
	s.mu.Lock()
	if err := s.loadLocked(); err != nil {
		s.mu.Unlock()
		return Job{}, err
	}
	if req.IdempotencyKey != "" {
		for _, j := range s.jobs {
			if j.ProfileID == profileID && j.IdempotencyKey == req.IdempotencyKey {
				s.mu.Unlock()
				if j.ModelID != req.ModelID || j.RequestedVRAMBytes != req.RequestedVRAMBytes ||
					strings.Join(j.CustomNodes, ",") != strings.Join(req.CustomNodes, ",") {
					return Job{}, ErrIdempotency
				}
				return j, nil
			}
		}
	}
	job := Job{
		ID: s.newID(), ProfileID: profileID, ModelID: req.ModelID,
		CustomNodes:        append([]string(nil), req.CustomNodes...),
		RequestedVRAMBytes: req.RequestedVRAMBytes,
		IdempotencyKey:     req.IdempotencyKey, CreatedAt: s.now(),
	}
	var entry *ModelEntry
	for i := range s.Cfg.Models {
		if s.Cfg.Models[i].ID == req.ModelID {
			entry = &s.Cfg.Models[i]
		}
	}
	verified, gateLicence := false, ""
	if s.Gate != nil && entry != nil {
		verified, gateLicence = s.Gate(req.ModelID)
	}
	licence := ""
	if entry != nil {
		licence = entry.Licence
	}
	job.ModelLicence = licence
	mode := "unknown"
	if s.Mode != nil {
		mode = s.Mode()
	}
	allow := map[string]bool{}
	for _, n := range s.Cfg.AllowlistedCustomNodes {
		allow[n] = true
	}
	available := uint64(0)
	if reserved := s.reservedLocked(); reserved < s.Cfg.TotalVRAMBytes {
		available = s.Cfg.TotalVRAMBytes - reserved
	}
	dec := EvaluateComfyUI(ComfyUIRequest{
		ProfileID: profileID, Mode: mode,
		RequestedVRAMBytes: req.RequestedVRAMBytes, AvailableVRAMBytes: available,
		ModelManifestVerified: verified, ModelLicence: licence,
		CustomNodes: req.CustomNodes, AllowlistedNodes: allow,
	})
	reasons := dec.Reasons
	if entry == nil {
		reasons = append(reasons, "model_not_in_inventory")
	} else if gateLicence != "" && gateLicence != licence {
		reasons = append(reasons, "model_licence_mismatch")
	}
	if !profileRe.MatchString(profileID) {
		reasons = append(reasons, "profile_required")
	}
	sort.Strings(reasons)
	if len(reasons) > 0 {
		job.State, job.Reasons, job.FinishedAt = JobRefused, reasons, s.now()
		s.jobs = append(s.jobs, job)
		err := s.saveLocked()
		s.mu.Unlock()
		s.audit(job)
		return job, err
	}
	if s.Executor == nil {
		job.State, job.Reasons, job.FinishedAt = JobRefused, []string{"executor_unavailable"}, s.now()
		s.jobs = append(s.jobs, job)
		err := s.saveLocked()
		s.mu.Unlock()
		s.audit(job)
		return job, err
	}
	job.State = JobRunning
	job.OutputDir = filepath.Join(s.Cfg.OutputRoot, profileID, job.ID)
	if err := os.MkdirAll(job.OutputDir, 0o700); err != nil {
		s.mu.Unlock()
		return Job{}, err
	}
	s.jobs = append(s.jobs, job)
	if err := s.saveLocked(); err != nil {
		s.mu.Unlock()
		return Job{}, err
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.cancels[job.ID] = cancel
	s.mu.Unlock()
	s.audit(job)

	outputs, runErr := s.Executor.Run(runCtx, job)
	cancel()

	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cancels, job.ID)
	for i := range s.jobs {
		if s.jobs[i].ID != job.ID {
			continue
		}
		if s.jobs[i].State == JobCancelled {
			job = s.jobs[i]
			break
		}
		s.jobs[i].FinishedAt = s.now()
		if runErr != nil {
			s.jobs[i].State = JobFailed
			s.jobs[i].Error = runErr.Error()
		} else if err := validateOutputs(outputs); err != nil {
			s.jobs[i].State = JobFailed
			s.jobs[i].Error = err.Error()
		} else {
			s.jobs[i].State = JobCompleted
			s.jobs[i].Outputs = outputs
		}
		job = s.jobs[i]
	}
	err := s.saveLocked()
	s.audit(job)
	return job, err
}

func validateOutputs(outputs []string) error {
	seen := map[string]bool{}
	for _, o := range outputs {
		if o == "" || o != filepath.Base(o) || strings.Contains(o, "..") || seen[o] {
			return fmt.Errorf("media: executor returned non-basename or duplicate output %q", o)
		}
		seen[o] = true
	}
	return nil
}

// Cancel cancels a running job owned by profileID (admin: any).
// The reservation is released when the executor returns; the
// ledger marks the job cancelled immediately.
func (s *Service) Cancel(profileID string, isAdmin bool, jobID string) (Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return Job{}, err
	}
	for i := range s.jobs {
		j := &s.jobs[i]
		if j.ID != jobID || (!isAdmin && j.ProfileID != profileID) {
			continue
		}
		if j.State.terminal() {
			return *j, nil
		}
		j.State = JobCancelled
		j.FinishedAt = s.now()
		if cancel := s.cancels[jobID]; cancel != nil {
			cancel()
		}
		err := s.saveLocked()
		s.audit(*j)
		return *j, err
	}
	return Job{}, ErrNotFound
}

// Jobs lists jobs visible to profileID (admin: all), newest last.
func (s *Service) Jobs(profileID string, isAdmin bool) ([]Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	out := []Job{}
	for _, j := range s.jobs {
		if isAdmin || j.ProfileID == profileID {
			out = append(out, j)
		}
	}
	return out, nil
}

// Inventory returns the model licence inventory with gate status.
type InventoryEntry struct {
	ModelEntry
	ManifestVerified bool `json:"manifest_verified"`
}

func (s *Service) Inventory() []InventoryEntry {
	out := make([]InventoryEntry, 0, len(s.Cfg.Models))
	for _, m := range s.Cfg.Models {
		verified := false
		if s.Gate != nil {
			verified, _ = s.Gate(m.ID)
		}
		out = append(out, InventoryEntry{ModelEntry: m, ManifestVerified: verified})
	}
	return out
}
