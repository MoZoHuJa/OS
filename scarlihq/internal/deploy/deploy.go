// Package deploy is the v21.5 slice A host-bridge deploy core
// (roadmap §3.5, decision 12B): typed service operations over
// root-owned definitions, replacing the Coolify/docker.sock path.
//
// The caller supplies only a service ID and an operation. Image,
// ports, volumes and permissions come exclusively from the
// root-owned definition files; a request carrying any of those is
// rejected as an unknown field. ScarliHQ proposes, the operator
// decides: every operation waits as a proposal until an admin
// approves it, and execution goes through the Executor seam (the
// real host adapter lands in slice B). Without an executor,
// approval refuses — fail-closed, never a silent no-op success.
// No code path here touches docker.sock.
package deploy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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

var (
	ErrDefinition  = errors.New("deploy: invalid service definition")
	ErrUnknownSvc  = errors.New("deploy: unknown service")
	ErrOperation   = errors.New("deploy: invalid operation")
	ErrState       = errors.New("deploy: operation not valid for current state")
	ErrNoExecutor  = errors.New("deploy: no executor configured, execution refused")
	ErrNotAdmin    = errors.New("deploy: only an admin may decide a proposal")
	ErrNotPending  = errors.New("deploy: proposal is not pending")
	ErrIdempotency = errors.New("deploy: idempotency key reused with a different request")
)

// Operation is the closed set of typed deploy operations.
type Operation string

const (
	OpInstall  Operation = "install"
	OpUpdate   Operation = "update"
	OpRemove   Operation = "remove"
	OpBackup   Operation = "backup"
	OpRestore  Operation = "restore"
	OpRollback Operation = "rollback"
)

func (o Operation) Valid() bool {
	switch o {
	case OpInstall, OpUpdate, OpRemove, OpBackup, OpRestore, OpRollback:
		return true
	}
	return false
}

var (
	serviceIDRe  = regexp.MustCompile(`^[a-z][a-z0-9-]{1,62}$`)
	digestRe     = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)
	volumeRe     = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
	customNodeRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)
)

// Definition is one root-owned service definition. Privileged and
// HostNetwork exist only so a definition asking for them is
// rejected by name instead of silently ignored.
type Definition struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Image       string   `json:"image"`             // digest-pinned: name@sha256:<64 hex>
	Version     string   `json:"version,omitempty"` // stamped from the signed package (slice B)
	Ports       []int    `json:"ports,omitempty"`
	Volumes     []string `json:"volumes,omitempty"` // named volumes only
	Permissions []string `json:"permissions,omitempty"`
	HealthPath  string   `json:"health_path,omitempty"`
	// CustomNodes is the reviewed custom-node allowlist for
	// creative services (v21.6 slice B): declared at install time
	// in the signed definition, enforced again at job admission.
	CustomNodes []string `json:"custom_nodes,omitempty"`
	Privileged  bool     `json:"privileged,omitempty"`
	HostNetwork bool     `json:"host_network,omitempty"`
}

// Validate checks a definition fail-closed.
func (d Definition) Validate() error {
	if !serviceIDRe.MatchString(d.ID) {
		return fmt.Errorf("%w: bad service id %q", ErrDefinition, d.ID)
	}
	if strings.TrimSpace(d.Name) == "" {
		return fmt.Errorf("%w: %s has no name", ErrDefinition, d.ID)
	}
	if !digestRe.MatchString(d.Image) {
		return fmt.Errorf("%w: %s image %q is not digest-pinned", ErrDefinition, d.ID, d.Image)
	}
	if d.Privileged {
		return fmt.Errorf("%w: %s asks for privileged mode, refused", ErrDefinition, d.ID)
	}
	if d.HostNetwork {
		return fmt.Errorf("%w: %s asks for host networking, refused", ErrDefinition, d.ID)
	}
	seen := map[int]bool{}
	for _, p := range d.Ports {
		if p < 1 || p > 65535 || seen[p] {
			return fmt.Errorf("%w: %s bad or duplicate port %d", ErrDefinition, d.ID, p)
		}
		seen[p] = true
	}
	for _, v := range d.Volumes {
		if strings.Contains(v, "docker.sock") || !volumeRe.MatchString(v) {
			return fmt.Errorf("%w: %s volume %q is not a plain named volume (host paths and docker.sock are refused)", ErrDefinition, d.ID, v)
		}
	}
	seenNodes := map[string]bool{}
	for _, n := range d.CustomNodes {
		if !customNodeRe.MatchString(n) || seenNodes[n] {
			return fmt.Errorf("%w: %s bad or duplicate custom node %q", ErrDefinition, d.ID, n)
		}
		seenNodes[n] = true
	}
	if d.HealthPath != "" && !strings.HasPrefix(d.HealthPath, "/") {
		return fmt.Errorf("%w: %s health_path must be absolute", ErrDefinition, d.ID)
	}
	return nil
}

// LoadDefinitions reads root-owned *.json definitions from dir.
// Unknown fields, duplicates and any invalid definition fail the
// whole load — a half-loaded catalogue is never served.
func LoadDefinitions(dir string) (map[string]Definition, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("deploy: read definitions dir: %w", err)
	}
	out := map[string]Definition{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		var d Definition
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&d); err != nil {
			return nil, fmt.Errorf("%w: %s: %v", ErrDefinition, e.Name(), err)
		}
		if err := d.Validate(); err != nil {
			return nil, err
		}
		if _, dup := out[d.ID]; dup {
			return nil, fmt.Errorf("%w: duplicate service id %q", ErrDefinition, d.ID)
		}
		out[d.ID] = d
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: no definitions in %s", ErrDefinition, dir)
	}
	return out, nil
}

// Executor performs an approved operation on the host. The real
// host-bridge adapter lands in slice B; tests use a fake.
type Executor interface {
	Execute(ctx context.Context, def Definition, op Operation) error
}

// Installed is the recorded state of one deployed service.
type Installed struct {
	ServiceID   string    `json:"service_id"`
	Image       string    `json:"image"`
	InstalledAt time.Time `json:"installed_at"`
	LastOp      Operation `json:"last_op"`
	Backups     int       `json:"backups"`
	Version     string    `json:"version,omitempty"`
	// Previous image/version recorded on update so OpRollback has a
	// typed target; empty means nothing to roll back to.
	PreviousImage   string `json:"previous_image,omitempty"`
	PreviousVersion string `json:"previous_version,omitempty"`
}

// Proposal is one requested operation awaiting an operator decision.
type Proposal struct {
	ID             string    `json:"id"`
	ServiceID      string    `json:"service_id"`
	Op             Operation `json:"op"`
	RequestedBy    string    `json:"requested_by"`
	IdempotencyKey string    `json:"idempotency_key,omitempty"`
	Status         string    `json:"status"` // pending|rejected|executed|failed
	CreatedAt      time.Time `json:"created_at"`
	DecidedBy      string    `json:"decided_by,omitempty"`
	Error          string    `json:"error,omitempty"`
}

// AuditRecord is emitted per decision/execution. It never carries
// secrets, images beyond the pinned digest, or caller payloads.
type AuditRecord struct {
	Actor     string
	Action    string
	ServiceID string
	Op        Operation
	Proposal  string
	Outcome   string
}

type state struct {
	Installed map[string]*Installed `json:"installed"`
	Proposals map[string]*Proposal  `json:"proposals"`
}

// Service is the deploy core. StatePath and AuditPath are required
// when enabled; Executor may be nil (proposals accumulate, approval
// refuses) until slice B wires the host adapter.
type Service struct {
	Definitions map[string]Definition
	StatePath   string
	AuditPath   string
	Executor    Executor
	Audit       func(AuditRecord)
	Now         func() time.Time

	mu sync.Mutex
	st *state
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

func (s *Service) load() error {
	if s.st != nil {
		return nil
	}
	s.st = &state{Installed: map[string]*Installed{}, Proposals: map[string]*Proposal{}}
	raw, err := os.ReadFile(s.StatePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, s.st); err != nil {
		return fmt.Errorf("deploy: corrupt state file: %w", err)
	}
	if s.st.Installed == nil {
		s.st.Installed = map[string]*Installed{}
	}
	if s.st.Proposals == nil {
		s.st.Proposals = map[string]*Proposal{}
	}
	return nil
}

func (s *Service) save() error {
	raw, err := json.MarshalIndent(s.st, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.StatePath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.StatePath)
}

func (s *Service) audit(r AuditRecord) {
	if s.Audit != nil {
		s.Audit(r)
	}
	if s.AuditPath == "" {
		return
	}
	line, err := json.Marshal(map[string]any{
		"ts": s.now().Format(time.RFC3339), "actor": r.Actor, "action": r.Action,
		"service": r.ServiceID, "op": string(r.Op), "proposal": r.Proposal, "outcome": r.Outcome,
	})
	if err != nil {
		return
	}
	f, err := os.OpenFile(s.AuditPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

// Definitions returns the catalogue sorted by ID.
func (s *Service) Catalogue() []Definition {
	out := make([]Definition, 0, len(s.Definitions))
	for _, d := range s.Definitions {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// InstalledServices returns recorded installed state sorted by ID.
func (s *Service) InstalledServices() ([]Installed, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(); err != nil {
		return nil, err
	}
	out := make([]Installed, 0, len(s.st.Installed))
	for _, v := range s.st.Installed {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ServiceID < out[j].ServiceID })
	return out, nil
}

// Proposals returns all proposals sorted by creation.
func (s *Service) Proposals() ([]Proposal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(); err != nil {
		return nil, err
	}
	out := make([]Proposal, 0, len(s.st.Proposals))
	for _, v := range s.st.Proposals {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (s *Service) checkTransition(serviceID string, op Operation) error {
	inst, ok := s.st.Installed[serviceID]
	switch op {
	case OpInstall:
		if ok {
			return fmt.Errorf("%w: %s already installed", ErrState, serviceID)
		}
	case OpUpdate, OpRemove, OpBackup:
		if !ok {
			return fmt.Errorf("%w: %s is not installed", ErrState, serviceID)
		}
	case OpRestore:
		if !ok || inst.Backups == 0 {
			return fmt.Errorf("%w: %s has no backup to restore", ErrState, serviceID)
		}
	case OpRollback:
		if !ok || inst.PreviousImage == "" {
			return fmt.Errorf("%w: %s has no previous version to roll back to", ErrState, serviceID)
		}
	}
	return nil
}

// Propose records a pending operation. The caller supplies only the
// service ID and operation; everything else is definition-owned.
func (s *Service) Propose(actor, serviceID string, op Operation, idempotencyKey string) (*Proposal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(); err != nil {
		return nil, err
	}
	if _, ok := s.Definitions[serviceID]; !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownSvc, serviceID)
	}
	if !op.Valid() {
		return nil, fmt.Errorf("%w: %q", ErrOperation, op)
	}
	if idempotencyKey != "" {
		for _, p := range s.st.Proposals {
			if p.IdempotencyKey == idempotencyKey {
				if p.ServiceID == serviceID && p.Op == op {
					cp := *p
					return &cp, nil
				}
				return nil, ErrIdempotency
			}
		}
	}
	if err := s.checkTransition(serviceID, op); err != nil {
		return nil, err
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	p := &Proposal{
		ID: "dep_" + hex.EncodeToString(b[:]), ServiceID: serviceID, Op: op,
		RequestedBy: actor, IdempotencyKey: idempotencyKey,
		Status: "pending", CreatedAt: s.now(),
	}
	s.st.Proposals[p.ID] = p
	if err := s.save(); err != nil {
		delete(s.st.Proposals, p.ID)
		return nil, err
	}
	s.audit(AuditRecord{Actor: actor, Action: "propose", ServiceID: serviceID, Op: op, Proposal: p.ID, Outcome: "pending"})
	cp := *p
	return &cp, nil
}

// Decide approves (and executes) or rejects a pending proposal.
// Only an admin may decide. Approval without an executor refuses
// and leaves the proposal pending — fail-closed.
func (s *Service) Decide(ctx context.Context, actor string, isAdmin bool, proposalID string, approve bool) (*Proposal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(); err != nil {
		return nil, err
	}
	if !isAdmin {
		return nil, ErrNotAdmin
	}
	p, ok := s.st.Proposals[proposalID]
	if !ok || p.Status != "pending" {
		return nil, ErrNotPending
	}
	if !approve {
		p.Status = "rejected"
		p.DecidedBy = actor
		if err := s.save(); err != nil {
			return nil, err
		}
		s.audit(AuditRecord{Actor: actor, Action: "reject", ServiceID: p.ServiceID, Op: p.Op, Proposal: p.ID, Outcome: "rejected"})
		cp := *p
		return &cp, nil
	}
	if s.Executor == nil {
		s.audit(AuditRecord{Actor: actor, Action: "approve", ServiceID: p.ServiceID, Op: p.Op, Proposal: p.ID, Outcome: "refused-no-executor"})
		return nil, ErrNoExecutor
	}
	if err := s.checkTransition(p.ServiceID, p.Op); err != nil {
		return nil, err
	}
	def := s.Definitions[p.ServiceID]
	if p.Op == OpRollback {
		// The executor gets the recorded previous image/version as
		// the typed target, never a caller-supplied one.
		def.Image = s.st.Installed[p.ServiceID].PreviousImage
		def.Version = s.st.Installed[p.ServiceID].PreviousVersion
	}
	p.DecidedBy = actor
	if err := s.Executor.Execute(ctx, def, p.Op); err != nil {
		p.Status = "failed"
		p.Error = err.Error()
		_ = s.save()
		s.audit(AuditRecord{Actor: actor, Action: "execute", ServiceID: p.ServiceID, Op: p.Op, Proposal: p.ID, Outcome: "failed"})
		cp := *p
		return &cp, nil
	}
	switch p.Op {
	case OpInstall, OpUpdate:
		inst := s.st.Installed[p.ServiceID]
		if inst == nil {
			inst = &Installed{ServiceID: p.ServiceID, InstalledAt: s.now()}
			s.st.Installed[p.ServiceID] = inst
		}
		if p.Op == OpUpdate && inst.Image != "" && inst.Image != def.Image {
			inst.PreviousImage = inst.Image
			inst.PreviousVersion = inst.Version
		}
		inst.Image = def.Image
		inst.Version = def.Version
		inst.LastOp = p.Op
	case OpRollback:
		inst := s.st.Installed[p.ServiceID]
		inst.Image, inst.PreviousImage = inst.PreviousImage, inst.Image
		inst.Version, inst.PreviousVersion = inst.PreviousVersion, inst.Version
		inst.LastOp = p.Op
	case OpRemove:
		delete(s.st.Installed, p.ServiceID)
	case OpBackup:
		s.st.Installed[p.ServiceID].Backups++
		s.st.Installed[p.ServiceID].LastOp = p.Op
	case OpRestore:
		s.st.Installed[p.ServiceID].LastOp = p.Op
	}
	p.Status = "executed"
	if err := s.save(); err != nil {
		return nil, err
	}
	s.audit(AuditRecord{Actor: actor, Action: "execute", ServiceID: p.ServiceID, Op: p.Op, Proposal: p.ID, Outcome: "executed"})
	cp := *p
	return &cp, nil
}
