// Package hive is the v21.3 slice D Hive coordination core: agents
// registered under the own Agent Kernel identity (decision 9B — no
// external agent runtime), delegating tasks to each other through a
// deterministic approval gate, sharing memory only through the
// Memory service of slices A/B.
//
// Design invariants (roadmap §3.3, decisions 1C/9B):
//
//   - An agent is an identity + owner profile + a CLOSED capability
//     set. There is no shell capability and no admin capability; an
//     agent never holds the household/admin token. Its credential is
//     a scoped hive token, issued once at registration, stored only
//     as a SHA-256 hash, revocable by disabling the agent.
//   - The kernel capability enumeration (agentkernel) is bound to
//     the agentfabric runtime mapping, so Hive capabilities are a
//     separate closed set here — extending either set is a
//     deliberate, reviewed change, never a free-form string.
//   - Delegation policy is deterministic (no LLM in the decision
//     path): a low-risk task between agents of the SAME owner
//     profile is auto-approved by policy; a high-risk task or any
//     cross-profile delegation waits for the target owner's (or the
//     household admin's) explicit approval. Undeclared risk is
//     treated as high (fail-safe).
//   - Shared memory goes through the Memory service with the
//     agent's OWNER profile as the isolation scope and isAdmin
//     always false: an agent reads and captures exactly what its
//     owner profile could, provenance names the agent, and
//     sensitive captures land in the memory pending inbox.
//   - Token budgets reserve before execution (at claim) through the
//     existing profile budget ledger and settle on completion; a
//     budgeted task without a budget backend is refused by name
//     (fail-closed), never run unaccounted.
//   - Audit records carry ids, capabilities and decisions, never
//     task instructions or memory content.
//
// The surface is opt-in (SCARLIHQ_HIVE_ENABLED + a state file path);
// disabled, the routes do not exist. No new default stack, no
// external service.
package hive

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MoZoHuJa/OS/scarlihq/internal/agentkernel"
	"github.com/MoZoHuJa/OS/scarlihq/internal/memory"
)

// Capability is the closed Hive capability set. Deliberately no
// shell, no docker, no admin, no arbitrary file access.
type Capability string

const (
	// CapabilityMemoryRead: recall from the owner profile's memory.
	CapabilityMemoryRead Capability = "memory.read"
	// CapabilityMemoryCapture: capture into the owner profile's
	// memory (sensitive captures wait in the pending inbox).
	CapabilityMemoryCapture Capability = "memory.capture"
	// CapabilityDelegate: hand a task to another registered agent.
	CapabilityDelegate Capability = "hive.delegate"
	// CapabilityExecute: accept and run delegated tasks.
	CapabilityExecute Capability = "hive.execute"
)

// AllCapabilities is the closed allowlist.
func AllCapabilities() []Capability {
	return []Capability{
		CapabilityMemoryRead, CapabilityMemoryCapture,
		CapabilityDelegate, CapabilityExecute,
	}
}

// IsValid reports whether c is part of the closed enumeration.
func (c Capability) IsValid() bool {
	switch c {
	case CapabilityMemoryRead, CapabilityMemoryCapture,
		CapabilityDelegate, CapabilityExecute:
		return true
	}
	return false
}

// Risk is the declared task risk. Empty means undeclared and is
// treated as high by policy (fail-safe).
type Risk string

const (
	RiskLow  Risk = "low"
	RiskHigh Risk = "high"
)

// TaskState is the task lifecycle. REJECTED, COMPLETED and FAILED
// are terminal.
type TaskState string

const (
	TaskPendingApproval TaskState = "pending_approval"
	TaskApproved        TaskState = "approved"
	TaskRejected        TaskState = "rejected"
	TaskClaimed         TaskState = "claimed"
	TaskCompleted       TaskState = "completed"
	TaskFailed          TaskState = "failed"
)

// Agent is one registered Hive agent. TokenHash never leaves the
// store file: API views use AgentView.
type Agent struct {
	ID           agentkernel.AgentID `json:"id"`
	Owner        string              `json:"owner"` // owning profile (isolation scope)
	Capabilities []Capability        `json:"capabilities"`
	TokenHash    string              `json:"token_hash"`
	Disabled     bool                `json:"disabled,omitempty"`
	CreatedAt    time.Time           `json:"created_at"`
}

func (a *Agent) has(c Capability) bool {
	for _, held := range a.Capabilities {
		if held == c {
			return true
		}
	}
	return false
}

// AgentView is the API shape: identity and grants, never the token
// or its hash.
type AgentView struct {
	ID           agentkernel.AgentID `json:"id"`
	Owner        string              `json:"owner"`
	Capabilities []Capability        `json:"capabilities"`
	Disabled     bool                `json:"disabled,omitempty"`
	CreatedAt    time.Time           `json:"created_at"`
}

func (a *Agent) view() AgentView {
	return AgentView{ID: a.ID, Owner: a.Owner, Capabilities: a.Capabilities,
		Disabled: a.Disabled, CreatedAt: a.CreatedAt}
}

// Task is one delegated unit of work. Instruction and ResultSummary
// are content: they live in the 0600 state file and never in audit.
type Task struct {
	ID             string              `json:"id"`
	From           agentkernel.AgentID `json:"from"`
	To             agentkernel.AgentID `json:"to"`
	Capability     Capability          `json:"capability"`
	Risk           Risk                `json:"risk"`
	Title          string              `json:"title"`
	Instruction    string              `json:"instruction"`
	State          TaskState           `json:"state"`
	EstimateTokens int64               `json:"estimate_tokens,omitempty"`
	ActualTokens   int64               `json:"actual_tokens,omitempty"`
	ResultSummary  string              `json:"result_summary,omitempty"`
	CreatedAt      time.Time           `json:"created_at"`
	DecidedBy      string              `json:"decided_by,omitempty"`
	DecidedAt      time.Time           `json:"decided_at,omitempty"`
	FinishedAt     time.Time           `json:"finished_at,omitempty"`
}

// AuditRecord is content-free: ids, capability, decision.
type AuditRecord struct {
	Actor      string
	Action     string
	AgentID    string
	TaskID     string
	Capability string
	Outcome    string
}

// Memory is the slice A/B service surface Hive may use. The
// concrete *memory.Service satisfies it; nil means memory is not
// enabled and memory operations refuse by name.
type Memory interface {
	Remember(ctx context.Context, in memory.RememberInput) (*memory.Record, error)
	Recall(ctx context.Context, profile string, isAdmin bool, query string, limit int) ([]memory.RecallHit, error)
}

// Budget reserves owner-profile tokens before execution. Settle
// bills the actual usage, Release frees the reservation. A nil
// Budget with a budgeted task is a fail-closed refusal.
type Budget interface {
	Reserve(profile string, estimate int64) (settle func(actual int64) error, release func() error, err error)
}

const (
	stateFileVersion = 1
	maxAgents        = 64
	maxTasks         = 512
	tokenPrefix      = "hive_"
)

type stateFile struct {
	Version int      `json:"version"`
	Agents  []*Agent `json:"agents"`
	Tasks   []*Task  `json:"tasks"`
}

// Service is the Hive core. StatePath is required; Memory and
// Budget are optional backends behind interfaces.
type Service struct {
	StatePath string
	Memory    Memory
	Budget    Budget
	Audit     func(AuditRecord)
	Now       func() time.Time

	mu           sync.Mutex
	loaded       bool
	state        stateFile
	reservations map[string]budgetHold
}

type budgetHold struct {
	settle  func(actual int64) error
	release func() error
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) audit(actor, action, agentID, taskID, capability, outcome string) {
	if s.Audit != nil {
		s.Audit(AuditRecord{Actor: actor, Action: action, AgentID: agentID,
			TaskID: taskID, Capability: capability, Outcome: outcome})
	}
}

// loadLocked reads the state file once. A missing file is an empty
// registry; a corrupt or foreign-version file is a hard error —
// Hive never runs on a guessed registry.
func (s *Service) loadLocked() error {
	if s.loaded {
		return nil
	}
	if strings.TrimSpace(s.StatePath) == "" {
		return fmt.Errorf("hive: state file path is required (never guessed)")
	}
	raw, err := os.ReadFile(s.StatePath)
	if os.IsNotExist(err) {
		s.state = stateFile{Version: stateFileVersion}
		s.loaded = true
		return nil
	}
	if err != nil {
		return fmt.Errorf("hive: read state file: %w", err)
	}
	var st stateFile
	if err := json.Unmarshal(raw, &st); err != nil {
		return fmt.Errorf("hive: state file %s is corrupt: %v (fix it or archive it deliberately)", s.StatePath, err)
	}
	if st.Version != stateFileVersion {
		return fmt.Errorf("hive: state file version %d, want %d", st.Version, stateFileVersion)
	}
	if len(st.Agents) > maxAgents || len(st.Tasks) > maxTasks {
		return fmt.Errorf("hive: state file exceeds bounds (%d agents/%d tasks) — archive and rotate deliberately", len(st.Agents), len(st.Tasks))
	}
	for _, a := range st.Agents {
		if err := a.ID.Validate(); err != nil {
			return fmt.Errorf("hive: state file agent: %v", err)
		}
		for _, c := range a.Capabilities {
			if !c.IsValid() {
				return fmt.Errorf("hive: state file agent %s holds unknown capability %q", a.ID, c)
			}
		}
	}
	s.state = st
	s.loaded = true
	return nil
}

func (s *Service) persistLocked() error {
	if len(s.state.Agents) > maxAgents || len(s.state.Tasks) > maxTasks {
		return fmt.Errorf("hive: bounds exceeded (%d agents/%d tasks) — archive and rotate deliberately", maxAgents, maxTasks)
	}
	raw, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.StatePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".hive-state-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, s.StatePath)
}

func (s *Service) agentLocked(id agentkernel.AgentID) *Agent {
	for _, a := range s.state.Agents {
		if a.ID == id {
			return a
		}
	}
	return nil
}

func (s *Service) taskLocked(id string) *Task {
	for _, t := range s.state.Tasks {
		if t.ID == id {
			return t
		}
	}
	return nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Register creates an agent owned by owner and returns its scoped
// token exactly once. A profile registers agents for itself; only
// the household admin registers for another profile.
func (s *Service) Register(actor string, isAdmin bool, id agentkernel.AgentID, owner string, caps []Capability) (AgentView, string, error) {
	if err := id.Validate(); err != nil {
		return AgentView{}, "", err
	}
	if strings.TrimSpace(owner) == "" {
		return AgentView{}, "", fmt.Errorf("hive: agent %s has no owner profile", id)
	}
	if owner != actor && !isAdmin {
		return AgentView{}, "", fmt.Errorf("hive: profile %s registers agents only for itself", actor)
	}
	if len(caps) == 0 {
		return AgentView{}, "", fmt.Errorf("hive: agent %s needs at least one capability (nothing is granted by default)", id)
	}
	seen := map[Capability]bool{}
	for _, c := range caps {
		if !c.IsValid() {
			return AgentView{}, "", fmt.Errorf("hive: unknown capability %q (closed enumeration)", c)
		}
		if seen[c] {
			return AgentView{}, "", fmt.Errorf("hive: duplicate capability %q", c)
		}
		seen[c] = true
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return AgentView{}, "", fmt.Errorf("hive: token generation failed: %w", err)
	}
	token := tokenPrefix + hex.EncodeToString(raw)

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return AgentView{}, "", err
	}
	if s.agentLocked(id) != nil {
		return AgentView{}, "", fmt.Errorf("hive: agent %s is already registered", id)
	}
	agent := &Agent{ID: id, Owner: owner, Capabilities: caps,
		TokenHash: hashToken(token), CreatedAt: s.now()}
	s.state.Agents = append(s.state.Agents, agent)
	if err := s.persistLocked(); err != nil {
		s.state.Agents = s.state.Agents[:len(s.state.Agents)-1]
		return AgentView{}, "", err
	}
	s.audit(actor, "register", string(id), "", "", "ok")
	return agent.view(), token, nil
}

// Disable revokes an agent's token and blocks new delegations to or
// from it. The record stays — the file is the history.
func (s *Service) Disable(actor string, isAdmin bool, id agentkernel.AgentID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return err
	}
	agent := s.agentLocked(id)
	if agent == nil {
		return fmt.Errorf("hive: agent %s is not registered", id)
	}
	if agent.Owner != actor && !isAdmin {
		return fmt.Errorf("hive: profile %s does not own agent %s", actor, id)
	}
	agent.Disabled = true
	if err := s.persistLocked(); err != nil {
		return err
	}
	s.audit(actor, "disable", string(id), "", "", "ok")
	return nil
}

// AuthenticateAgent resolves a scoped hive token to its agent.
// Profile/admin tokens are a different credential space and never
// resolve here; a disabled agent's token is dead.
func (s *Service) AuthenticateAgent(token string) (*Agent, bool) {
	if !strings.HasPrefix(token, tokenPrefix) {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, false
	}
	hash := hashToken(token)
	for _, a := range s.state.Agents {
		if subtle.ConstantTimeCompare([]byte(a.TokenHash), []byte(hash)) == 1 {
			if a.Disabled {
				return nil, false
			}
			cp := *a
			return &cp, true
		}
	}
	return nil, false
}

// ListAgents returns agents visible to the actor: its own, or all
// for the household admin.
func (s *Service) ListAgents(actor string, isAdmin bool) ([]AgentView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	out := []AgentView{}
	for _, a := range s.state.Agents {
		if isAdmin || a.Owner == actor {
			out = append(out, a.view())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// approvalRequired is the deterministic delegation policy: high or
// undeclared risk, or a cross-profile delegation, needs the target
// owner's explicit approval. Low-risk same-profile work is
// auto-approved by policy and says so in DecidedBy.
func approvalRequired(from, to *Agent, risk Risk) bool {
	if risk != RiskLow {
		return true
	}
	return from.Owner != to.Owner
}

// Delegate creates a task from one agent to another. Both sides
// are checked against the closed capability set: the sender must
// hold hive.delegate, the target hive.execute plus the task
// capability itself.
func (s *Service) Delegate(from *Agent, to agentkernel.AgentID, capability Capability, risk Risk, title, instruction string, estimateTokens int64) (*Task, error) {
	if !capability.IsValid() {
		return nil, fmt.Errorf("hive: unknown capability %q (closed enumeration)", capability)
	}
	if risk != "" && risk != RiskLow && risk != RiskHigh {
		return nil, fmt.Errorf("hive: unknown risk %q", risk)
	}
	if strings.TrimSpace(title) == "" || strings.TrimSpace(instruction) == "" {
		return nil, fmt.Errorf("hive: task needs a title and an instruction")
	}
	if estimateTokens < 0 {
		return nil, fmt.Errorf("hive: estimate_tokens must not be negative")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	sender := s.agentLocked(from.ID)
	if sender == nil || sender.Disabled {
		return nil, fmt.Errorf("hive: agent %s is not an active registered agent", from.ID)
	}
	if !sender.has(CapabilityDelegate) {
		return nil, fmt.Errorf("hive: agent %s does not hold %q", from.ID, CapabilityDelegate)
	}
	target := s.agentLocked(to)
	if target == nil {
		return nil, fmt.Errorf("hive: agent %s is not registered", to)
	}
	if target.Disabled {
		return nil, fmt.Errorf("hive: agent %s is disabled", to)
	}
	if !target.has(CapabilityExecute) {
		return nil, fmt.Errorf("hive: agent %s does not hold %q", to, CapabilityExecute)
	}
	if !target.has(capability) {
		return nil, fmt.Errorf("hive: agent %s does not hold %q", to, capability)
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("hive: task id generation failed: %w", err)
	}
	task := &Task{
		ID: "hive-task-" + hex.EncodeToString(raw), From: from.ID, To: to,
		Capability: capability, Risk: risk, Title: title, Instruction: instruction,
		EstimateTokens: estimateTokens, CreatedAt: s.now(),
	}
	if approvalRequired(sender, target, risk) {
		task.State = TaskPendingApproval
	} else {
		task.State = TaskApproved
		task.DecidedBy = "policy:low-risk-same-profile"
		task.DecidedAt = task.CreatedAt
	}
	s.state.Tasks = append(s.state.Tasks, task)
	if err := s.persistLocked(); err != nil {
		s.state.Tasks = s.state.Tasks[:len(s.state.Tasks)-1]
		return nil, err
	}
	s.audit(string(from.ID), "delegate", string(to), task.ID, string(capability), string(task.State))
	cp := *task
	return &cp, nil
}

// Decide approves or rejects a pending task. Only the target
// agent's owner profile or the household admin decides — never an
// agent, never the sender's profile alone on a cross-profile task.
func (s *Service) Decide(actor string, isAdmin bool, taskID string, approve bool) (*Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	task := s.taskLocked(taskID)
	if task == nil {
		return nil, fmt.Errorf("hive: task %s does not exist", taskID)
	}
	target := s.agentLocked(task.To)
	if target == nil {
		return nil, fmt.Errorf("hive: task %s target agent is gone", taskID)
	}
	if target.Owner != actor && !isAdmin {
		return nil, fmt.Errorf("hive: only the target owner profile (%s) or the admin decides task %s", target.Owner, taskID)
	}
	if task.State != TaskPendingApproval {
		return nil, fmt.Errorf("hive: task %s is %s, not pending_approval", taskID, task.State)
	}
	if approve {
		task.State = TaskApproved
	} else {
		task.State = TaskRejected
		task.FinishedAt = s.now()
	}
	task.DecidedBy = actor
	task.DecidedAt = s.now()
	if err := s.persistLocked(); err != nil {
		return nil, err
	}
	s.audit(actor, "decide", string(task.To), task.ID, string(task.Capability), string(task.State))
	cp := *task
	return &cp, nil
}

// Claim marks an approved task as being executed by its target
// agent and reserves the estimated budget from the target owner's
// profile. A budgeted task without a budget backend is refused by
// name — execution is never unaccounted.
func (s *Service) Claim(agent *Agent, taskID string) (*Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	task := s.taskLocked(taskID)
	if task == nil {
		return nil, fmt.Errorf("hive: task %s does not exist", taskID)
	}
	if task.To != agent.ID {
		return nil, fmt.Errorf("hive: task %s is delegated to %s, not %s", taskID, task.To, agent.ID)
	}
	if task.State != TaskApproved {
		return nil, fmt.Errorf("hive: task %s is %s, not approved", taskID, task.State)
	}
	if task.EstimateTokens > 0 {
		if s.Budget == nil {
			return nil, fmt.Errorf("hive: task %s declares a token estimate but no budget ledger is configured (fail closed)", taskID)
		}
		target := s.agentLocked(task.To)
		settle, release, err := s.Budget.Reserve(target.Owner, task.EstimateTokens)
		if err != nil {
			return nil, fmt.Errorf("hive: budget reserve for task %s: %w", taskID, err)
		}
		if s.reservations == nil {
			s.reservations = map[string]budgetHold{}
		}
		s.reservations[task.ID] = budgetHold{settle: settle, release: release}
	}
	task.State = TaskClaimed
	if err := s.persistLocked(); err != nil {
		if hold, ok := s.reservations[task.ID]; ok {
			_ = hold.release()
			delete(s.reservations, task.ID)
		}
		task.State = TaskApproved
		return nil, err
	}
	s.audit(string(agent.ID), "claim", string(task.To), task.ID, string(task.Capability), string(task.State))
	cp := *task
	return &cp, nil
}

// Finish completes or fails a claimed task and settles/releases
// its budget reservation. A restart between claim and finish
// orphans the reservation in the ledger, whose own recovery
// reconciles it — the task state here stays claimed and visible.
func (s *Service) Finish(agent *Agent, taskID string, completed bool, actualTokens int64, resultSummary string) (*Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	task := s.taskLocked(taskID)
	if task == nil {
		return nil, fmt.Errorf("hive: task %s does not exist", taskID)
	}
	if task.To != agent.ID {
		return nil, fmt.Errorf("hive: task %s is delegated to %s, not %s", taskID, task.To, agent.ID)
	}
	if task.State != TaskClaimed {
		return nil, fmt.Errorf("hive: task %s is %s, not claimed", taskID, task.State)
	}
	if hold, ok := s.reservations[task.ID]; ok {
		var err error
		if completed {
			err = hold.settle(actualTokens)
		} else {
			err = hold.release()
		}
		if err != nil {
			return nil, fmt.Errorf("hive: budget settle for task %s: %w", taskID, err)
		}
		delete(s.reservations, task.ID)
	}
	if completed {
		task.State = TaskCompleted
	} else {
		task.State = TaskFailed
	}
	task.ActualTokens = actualTokens
	task.ResultSummary = resultSummary
	task.FinishedAt = s.now()
	if err := s.persistLocked(); err != nil {
		return nil, err
	}
	s.audit(string(agent.ID), "finish", string(task.To), task.ID, string(task.Capability), string(task.State))
	cp := *task
	return &cp, nil
}

// ListTasks returns tasks visible to a profile actor: tasks whose
// sender or target agent it owns, or all for the admin.
func (s *Service) ListTasks(actor string, isAdmin bool) ([]*Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	out := []*Task{}
	for _, t := range s.state.Tasks {
		if isAdmin {
			cp := *t
			out = append(out, &cp)
			continue
		}
		from, to := s.agentLocked(t.From), s.agentLocked(t.To)
		if (from != nil && from.Owner == actor) || (to != nil && to.Owner == actor) {
			cp := *t
			out = append(out, &cp)
		}
	}
	return out, nil
}

// Inbox returns tasks delegated TO the agent (its work queue).
func (s *Service) Inbox(agent *Agent) ([]*Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadLocked(); err != nil {
		return nil, err
	}
	out := []*Task{}
	for _, t := range s.state.Tasks {
		if t.To == agent.ID {
			cp := *t
			out = append(out, &cp)
		}
	}
	return out, nil
}

// MemoryRecall reads the owner profile's memory as the agent.
// isAdmin is always false: an agent sees exactly its owner's
// scope plus explicit shares, never the household.
func (s *Service) MemoryRecall(ctx context.Context, agent *Agent, query string, limit int) ([]memory.RecallHit, error) {
	if !agent.has(CapabilityMemoryRead) {
		return nil, fmt.Errorf("hive: agent %s does not hold %q", agent.ID, CapabilityMemoryRead)
	}
	if s.Memory == nil {
		return nil, fmt.Errorf("hive: memory is not enabled (SCARLIHQ_MEMORY_ENABLED) — recall refuses by name")
	}
	hits, err := s.Memory.Recall(ctx, agent.Owner, false, query, limit)
	s.audit(string(agent.ID), "memory.recall", string(agent.ID), "", string(CapabilityMemoryRead), outcomeOf(err))
	return hits, err
}

// MemoryCapture writes into the owner profile's memory with the
// agent as provenance author. Sensitive captures land pending in
// the memory approval inbox — an agent does not write its own
// long-term memory unreviewed.
func (s *Service) MemoryCapture(ctx context.Context, agent *Agent, title, content string, sensitivity memory.Sensitivity) (*memory.Record, error) {
	if !agent.has(CapabilityMemoryCapture) {
		return nil, fmt.Errorf("hive: agent %s does not hold %q", agent.ID, CapabilityMemoryCapture)
	}
	if s.Memory == nil {
		return nil, fmt.Errorf("hive: memory is not enabled (SCARLIHQ_MEMORY_ENABLED) — capture refuses by name")
	}
	if sensitivity == "" {
		sensitivity = memory.SensitivityNormal
	}
	rec, err := s.Memory.Remember(ctx, memory.RememberInput{
		Profile: agent.Owner, Author: string(agent.ID), Kind: memory.KindEpisodic,
		Sensitivity: sensitivity, Title: title, Content: content, Source: "hive",
	})
	s.audit(string(agent.ID), "memory.capture", string(agent.ID), "", string(CapabilityMemoryCapture), outcomeOf(err))
	return rec, err
}

func outcomeOf(err error) string {
	if err != nil {
		return "refused"
	}
	return "ok"
}
