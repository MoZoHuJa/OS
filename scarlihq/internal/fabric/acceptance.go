package fabric

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MoZoHuJa/OS/scarlihq/internal/inventory"
	"github.com/MoZoHuJa/OS/scarlihq/internal/nodeagent"
	"github.com/MoZoHuJa/OS/scarlihq/internal/nodeidentity"
)

// Multi-host acceptance matrix (v21.4 slice D).
//
// Slices A-C built the fabric pieces (dial-out, iroh sidecar seam,
// staging/revocation/lease). This file defines how multi-host behaviour
// is ACCEPTED: a closed catalog of scenarios, a machine-readable result
// format (scarlix.fabric-acceptance/v1), a simulation runner that
// executes the scenarios against stub agents in one process, and the
// verdict discipline that keeps simulation honest:
//
//   - PASS requires recorded evidence. A report claiming PASS without
//     evidence is invalid, whoever produced it.
//   - Scenarios that inherently need two real hosts (a real iroh
//     connection across NAT/relay, a real GPU workload on the second
//     host) can never PASS in simulation mode; the validator rejects
//     such a report instead of letting a stub run masquerade as proof.
//   - UNVERIFIED is the default verdict (template), never PASS.
//
// The operator checklist for the real two-host run lives in
// docs/FABRIC_MULTI_HOST_ACCEPTANCE.md; its results are recorded in the
// same JSON format and checked by ParseAcceptanceReport.

// AcceptanceSchema is the machine-readable acceptance result format.
const AcceptanceSchema = "scarlix.fabric-acceptance/v1"

// AcceptanceVerdict is the closed verdict set.
type AcceptanceVerdict string

const (
	VerdictPass       AcceptanceVerdict = "PASS"
	VerdictFail       AcceptanceVerdict = "FAIL"
	VerdictUnverified AcceptanceVerdict = "UNVERIFIED"
)

// AcceptanceMode distinguishes a stub simulation from a real two-host run.
type AcceptanceMode string

const (
	AcceptanceSimulation AcceptanceMode = "simulation"
	AcceptanceTwoHost    AcceptanceMode = "two-host"
)

// AcceptanceScenario is one catalog entry.
type AcceptanceScenario struct {
	ID               string
	Title            string
	RequiresTwoHosts bool
}

// AcceptanceCatalog is the closed scenario set, in execution order.
// A valid report carries every scenario exactly once.
var AcceptanceCatalog = []AcceptanceScenario{
	{ID: "enroll-dialout", Title: "Enroll (invite consumed, replay refused) and CP dial-out observation"},
	{ID: "staging-activation", Title: "Artifact staging: hash-verified atomic activation, tamper refused"},
	{ID: "task-lifecycle", Title: "Task lifecycle on a remote node: place, start, stop, release"},
	{ID: "lease-expiry", Title: "Lease renewal before expiry; expired lease reported, never renewed"},
	{ID: "node-outage", Title: "Node outage: capacity UNKNOWN, snapshot retained, reservations held, recovery"},
	{ID: "relay-policy", Title: "Relay policy fail-closed; no silent HTTP fallback for iroh endpoints"},
	{ID: "revocation", Title: "Revocation: new work refused, live work stopped under policy, audit recorded"},
	{ID: "iroh-two-host", Title: "Real iroh connection between two hosts (direct and relay paths)", RequiresTwoHosts: true},
	{ID: "real-workload-gpu", Title: "Real workload on the second host's GPU end to end", RequiresTwoHosts: true},
}

func acceptanceScenarioByID(id string) (AcceptanceScenario, bool) {
	for _, s := range AcceptanceCatalog {
		if s.ID == id {
			return s, true
		}
	}
	return AcceptanceScenario{}, false
}

// ScenarioResult is one scenario's outcome. Evidence entries are short
// factual observations (IDs, states, error codes) — never secrets.
type ScenarioResult struct {
	ID       string            `json:"id"`
	Title    string            `json:"title"`
	Verdict  AcceptanceVerdict `json:"verdict"`
	Evidence []string          `json:"evidence,omitempty"`
	Detail   string            `json:"detail,omitempty"`
}

// AcceptanceSummary counts verdicts; Overall is FAIL if any scenario
// failed, else UNVERIFIED if any is unverified, else PASS.
type AcceptanceSummary struct {
	Pass       int               `json:"pass"`
	Fail       int               `json:"fail"`
	Unverified int               `json:"unverified"`
	Overall    AcceptanceVerdict `json:"overall"`
}

// AcceptanceReport is the scarlix.fabric-acceptance/v1 document.
type AcceptanceReport struct {
	Schema      string            `json:"schema"`
	Mode        AcceptanceMode    `json:"mode"`
	GeneratedAt time.Time         `json:"generated_at"`
	Hosts       []string          `json:"hosts"`
	Scenarios   []ScenarioResult  `json:"scenarios"`
	Summary     AcceptanceSummary `json:"summary"`
}

func summarizeAcceptance(results []ScenarioResult) AcceptanceSummary {
	var s AcceptanceSummary
	for _, r := range results {
		switch r.Verdict {
		case VerdictPass:
			s.Pass++
		case VerdictFail:
			s.Fail++
		default:
			s.Unverified++
		}
	}
	switch {
	case s.Fail > 0:
		s.Overall = VerdictFail
	case s.Unverified > 0:
		s.Overall = VerdictUnverified
	default:
		s.Overall = VerdictPass
	}
	return s
}

// Validate enforces the verdict discipline on any report, simulated or
// hand-recorded from a two-host run. PASS without evidence, a PASS for
// a two-host scenario in simulation mode, unknown/duplicate/missing
// scenarios and a summary that disagrees with the scenarios are all
// invalid — the report is rejected, never silently repaired.
func (r AcceptanceReport) Validate() error {
	if r.Schema != AcceptanceSchema {
		return fmt.Errorf("fabric: acceptance schema %q refused (want %s)", r.Schema, AcceptanceSchema)
	}
	if r.Mode != AcceptanceSimulation && r.Mode != AcceptanceTwoHost {
		return fmt.Errorf("fabric: acceptance mode %q refused (simulation|two-host)", r.Mode)
	}
	if r.GeneratedAt.IsZero() {
		return errors.New("fabric: acceptance report generated_at is required")
	}
	if len(r.Hosts) == 0 {
		return errors.New("fabric: acceptance report hosts are required")
	}
	seen := map[string]bool{}
	for _, res := range r.Scenarios {
		sc, ok := acceptanceScenarioByID(res.ID)
		if !ok {
			return fmt.Errorf("fabric: acceptance scenario %q is not in the catalog", res.ID)
		}
		if seen[res.ID] {
			return fmt.Errorf("fabric: acceptance scenario %q recorded twice", res.ID)
		}
		seen[res.ID] = true
		switch res.Verdict {
		case VerdictPass:
			evidence := 0
			for _, e := range res.Evidence {
				if strings.TrimSpace(e) != "" {
					evidence++
				}
			}
			if evidence == 0 {
				return fmt.Errorf("fabric: acceptance scenario %q claims PASS without evidence", res.ID)
			}
			if r.Mode == AcceptanceSimulation && sc.RequiresTwoHosts {
				return fmt.Errorf("fabric: acceptance scenario %q requires two real hosts and cannot PASS in simulation", res.ID)
			}
		case VerdictFail, VerdictUnverified:
		default:
			return fmt.Errorf("fabric: acceptance scenario %q verdict %q refused (PASS|FAIL|UNVERIFIED)", res.ID, res.Verdict)
		}
	}
	for _, sc := range AcceptanceCatalog {
		if !seen[sc.ID] {
			return fmt.Errorf("fabric: acceptance scenario %q missing (record UNVERIFIED, never omit)", sc.ID)
		}
	}
	if want := summarizeAcceptance(r.Scenarios); r.Summary != want {
		return fmt.Errorf("fabric: acceptance summary %+v disagrees with scenarios %+v", r.Summary, want)
	}
	return nil
}

// NewAcceptanceTemplate returns a report with every scenario UNVERIFIED:
// the starting point for a two-host run, and the honest default state.
func NewAcceptanceTemplate(mode AcceptanceMode, hosts []string, now time.Time) AcceptanceReport {
	results := make([]ScenarioResult, 0, len(AcceptanceCatalog))
	for _, sc := range AcceptanceCatalog {
		results = append(results, ScenarioResult{
			ID: sc.ID, Title: sc.Title, Verdict: VerdictUnverified, Detail: "not run",
		})
	}
	return AcceptanceReport{
		Schema: AcceptanceSchema, Mode: mode, GeneratedAt: now.UTC(),
		Hosts: append([]string(nil), hosts...), Scenarios: results,
		Summary: summarizeAcceptance(results),
	}
}

// MarshalAcceptanceReport renders the report as indented JSON after
// validating it; an invalid report is never written out as a result.
func MarshalAcceptanceReport(r AcceptanceReport) ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	return json.MarshalIndent(r, "", "  ")
}

// ParseAcceptanceReport loads a recorded report and validates it with
// the same discipline (this is how a hand-filled two-host result file
// is checked before anyone quotes it).
func ParseAcceptanceReport(data []byte) (AcceptanceReport, error) {
	var r AcceptanceReport
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return AcceptanceReport{}, fmt.Errorf("fabric: acceptance report parse: %w", err)
	}
	if err := r.Validate(); err != nil {
		return AcceptanceReport{}, err
	}
	return r, nil
}

// RenderAcceptanceMarkdown renders the human-readable report. A
// simulation report is labelled as such in the first lines so it can
// never be quoted as multi-host proof.
func RenderAcceptanceMarkdown(r AcceptanceReport) string {
	var b strings.Builder
	b.WriteString("# ScarLiXoS Fabric multi-host acceptance\n\n")
	if r.Mode == AcceptanceSimulation {
		b.WriteString("**SIMULATION** — stub agents in one process. This is not multi-host proof; " +
			"two-host scenarios stay UNVERIFIED until run on real hosts " +
			"(docs/FABRIC_MULTI_HOST_ACCEPTANCE.md).\n\n")
	}
	fmt.Fprintf(&b, "- Schema: `%s`\n- Mode: `%s`\n- Generated: %s\n- Hosts: %s\n- Overall: **%s** (PASS %d, FAIL %d, UNVERIFIED %d)\n\n",
		r.Schema, r.Mode, r.GeneratedAt.UTC().Format(time.RFC3339),
		strings.Join(r.Hosts, ", "), r.Summary.Overall,
		r.Summary.Pass, r.Summary.Fail, r.Summary.Unverified)
	b.WriteString("| Scenario | Verdict | Evidence |\n|---|---|---|\n")
	for _, res := range r.Scenarios {
		evidence := strings.Join(res.Evidence, "; ")
		if res.Detail != "" {
			if evidence != "" {
				evidence += " — "
			}
			evidence += res.Detail
		}
		if evidence == "" {
			evidence = "—"
		}
		fmt.Fprintf(&b, "| `%s` %s | %s | %s |\n", res.ID, res.Title, res.Verdict,
			strings.ReplaceAll(evidence, "|", "\\|"))
	}
	return b.String()
}

// --- simulation runner -------------------------------------------------

// AcceptanceSimOptions configures the simulation run. WorkDir holds the
// identity store and staging root; empty means a temp dir that is
// removed afterwards. Now seeds the fake clock (zero = wall clock).
type AcceptanceSimOptions struct {
	WorkDir string
	Now     time.Time
}

type acceptanceClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *acceptanceClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *acceptanceClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// stubAgent is the in-process node agent the dial-out poller talks to.
// It can be switched "down" to simulate an outage. It is a stub: no
// network, no workload, no GPU — which is exactly why two-host
// scenarios cannot PASS here.
type stubAgent struct {
	clock *acceptanceClock
	mu    sync.Mutex
	down  bool
	polls int
}

func (a *stubAgent) setDown(down bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.down = down
}

func (a *stubAgent) Health(context.Context) (nodeagent.HealthReport, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.down {
		return nodeagent.HealthReport{}, errors.New("stub agent unreachable")
	}
	return nodeagent.HealthReport{Status: "ok", AgentTime: a.clock.Now()}, nil
}

func (a *stubAgent) Inventory(context.Context) (*inventory.InventorySnapshotV2, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.down {
		return nil, errors.New("stub agent unreachable")
	}
	a.polls++
	return &inventory.InventorySnapshotV2{
		SchemaVersion: "scarlix.inventory/v2",
		SnapshotID:    fmt.Sprintf("sim-snap-%d", a.polls),
		ObservedAt:    a.clock.Now(),
	}, nil
}

// stubLedger is the in-process allocation/lease ledger the lifecycle,
// revocation and lease scenarios act on.
type stubLedger struct {
	clock *acceptanceClock
	mu    sync.Mutex
	work  map[string]*LiveWork
	audit []string
}

func newStubLedger(clock *acceptanceClock) *stubLedger {
	return &stubLedger{clock: clock, work: map[string]*LiveWork{}}
}

func (l *stubLedger) place(w LiveWork) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cp := w
	l.work[w.AllocationID] = &cp
}

func (l *stubLedger) state(allocationID string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if w, ok := l.work[allocationID]; ok {
		return w.State
	}
	return ""
}

func (l *stubLedger) liveOn(nodeID string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, w := range l.work {
		if w.NodeID == nodeID && liveStates[w.State] {
			n++
		}
	}
	return n
}

func (l *stubLedger) ListLiveWork(context.Context) ([]LiveWork, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]LiveWork, 0, len(l.work))
	for _, w := range l.work {
		out = append(out, *w)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AllocationID < out[j].AllocationID })
	return out, nil
}

func (l *stubLedger) StopWork(_ context.Context, allocationID, _ string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	w, ok := l.work[allocationID]
	if !ok || !liveStates[w.State] {
		return fmt.Errorf("stub ledger: allocation %s is not live", allocationID)
	}
	w.State = "STOPPED"
	return nil
}

func (l *stubLedger) confirmRelease(allocationID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if w, ok := l.work[allocationID]; ok && w.State == "STOPPED" {
		w.State = "RELEASED"
	}
}

func (l *stubLedger) ListLeases(context.Context) ([]LeaseItem, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]LeaseItem, 0, len(l.work))
	for _, w := range l.work {
		out = append(out, LeaseItem{AllocationID: w.AllocationID, State: w.State, LeaseExpiry: w.LeaseExpiry})
	}
	return out, nil
}

func (l *stubLedger) RenewBundleLease(allocationID string, ttl time.Duration) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	w, ok := l.work[allocationID]
	if !ok || !liveStates[w.State] {
		return fmt.Errorf("stub ledger: allocation %s is not live", allocationID)
	}
	w.LeaseExpiry = l.clock.Now().Add(ttl)
	return nil
}

func (l *stubLedger) RecordRevocation(nodeID, allocationID string, policy RevocationPolicy, outcome string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.audit = append(l.audit, fmt.Sprintf("%s/%s %s %s", nodeID, allocationID, policy, outcome))
}

type simWorld struct {
	clock    *acceptanceClock
	identity *nodeidentity.Registry
	registry *Registry
	poller   *Poller
	agents   map[string]*stubAgent
	ledger   *stubLedger
	workDir  string
}

// scenarioOutcome accumulates evidence; fail records the first broken
// expectation. A scenario PASSes only with evidence and no failure.
type scenarioOutcome struct {
	evidence []string
	failure  string
}

func (o *scenarioOutcome) note(format string, args ...any) {
	o.evidence = append(o.evidence, fmt.Sprintf(format, args...))
}

func (o *scenarioOutcome) expect(cond bool, format string, args ...any) bool {
	if !cond && o.failure == "" {
		o.failure = fmt.Sprintf(format, args...)
	}
	return cond
}

func (o *scenarioOutcome) result(sc AcceptanceScenario) ScenarioResult {
	res := ScenarioResult{ID: sc.ID, Title: sc.Title, Evidence: o.evidence}
	switch {
	case o.failure != "":
		res.Verdict = VerdictFail
		res.Detail = o.failure
	case len(o.evidence) == 0:
		// No evidence, no PASS — by construction, not by convention.
		res.Verdict = VerdictUnverified
		res.Detail = "scenario produced no evidence"
	default:
		res.Verdict = VerdictPass
	}
	return res
}

// RunAcceptanceSimulation executes the catalog against stub agents in
// this process and returns the report. Two-host scenarios are recorded
// UNVERIFIED. The report is validated before it is returned.
func RunAcceptanceSimulation(ctx context.Context, opts AcceptanceSimOptions) (AcceptanceReport, error) {
	workDir := opts.WorkDir
	cleanup := func() {}
	if workDir == "" {
		dir, err := os.MkdirTemp("", "scarlix-fabric-acceptance-sim-")
		if err != nil {
			return AcceptanceReport{}, err
		}
		workDir = dir
		cleanup = func() { _ = os.RemoveAll(dir) }
	}
	defer cleanup()
	if err := os.MkdirAll(workDir, 0o750); err != nil {
		return AcceptanceReport{}, err
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	clock := &acceptanceClock{now: now.UTC()}

	identity, err := nodeidentity.NewRegistry(
		nodeidentity.NewStore(filepath.Join(workDir, "nodes.jsonl")), clock, nodeidentity.RegistryConfig{})
	if err != nil {
		return AcceptanceReport{}, err
	}
	registry, err := NewRegistry(clock, NewIdentityStatusSource(identity), 0)
	if err != nil {
		return AcceptanceReport{}, err
	}
	agents := map[string]*stubAgent{
		"sim-node-a": {clock: clock},
		"sim-node-b": {clock: clock},
	}
	endpoints, err := ParseEndpoints("sim-node-a=http://sim-node-a:8420;sim-node-b=http://sim-node-b:8420")
	if err != nil {
		return AcceptanceReport{}, err
	}
	poller, err := NewPoller(registry, endpoints, func(ep Endpoint) (Transport, error) {
		agent, ok := agents[ep.NodeID]
		if !ok {
			return nil, fmt.Errorf("no stub agent for %s", ep.NodeID)
		}
		return agent, nil
	}, 0)
	if err != nil {
		return AcceptanceReport{}, err
	}
	world := &simWorld{
		clock: clock, identity: identity, registry: registry, poller: poller,
		agents: agents, ledger: newStubLedger(clock), workDir: workDir,
	}

	runners := map[string]func(context.Context, *simWorld, *scenarioOutcome){
		"enroll-dialout":     simEnrollDialout,
		"staging-activation": simStaging,
		"task-lifecycle":     simTaskLifecycle,
		"lease-expiry":       simLease,
		"node-outage":        simOutage,
		"relay-policy":       simRelayPolicy,
		"revocation":         simRevocation,
	}
	results := make([]ScenarioResult, 0, len(AcceptanceCatalog))
	for _, sc := range AcceptanceCatalog {
		if sc.RequiresTwoHosts {
			results = append(results, ScenarioResult{
				ID: sc.ID, Title: sc.Title, Verdict: VerdictUnverified,
				Detail: "requires two real hosts; simulation cannot prove this",
			})
			continue
		}
		outcome := &scenarioOutcome{}
		func() {
			defer func() {
				if r := recover(); r != nil {
					outcome.failure = fmt.Sprintf("scenario panicked: %v", r)
				}
			}()
			runners[sc.ID](ctx, world, outcome)
		}()
		results = append(results, outcome.result(sc))
	}
	report := AcceptanceReport{
		Schema: AcceptanceSchema, Mode: AcceptanceSimulation,
		GeneratedAt: clock.Now(), Hosts: []string{"sim-node-a", "sim-node-b"},
		Scenarios: results, Summary: summarizeAcceptance(results),
	}
	if err := report.Validate(); err != nil {
		return AcceptanceReport{}, err
	}
	return report, nil
}

func simEnrollDialout(ctx context.Context, w *simWorld, o *scenarioOutcome) {
	for _, nodeID := range []string{"sim-node-a", "sim-node-b"} {
		invite, err := w.identity.CreateInvite("acceptance-sim", nodeID, 30*time.Minute)
		if !o.expect(err == nil, "create invite %s: %v", nodeID, err) {
			return
		}
		cred, err := w.identity.Enroll(nodeID, invite.Secret, "sim-nonce-"+nodeID)
		if !o.expect(err == nil && cred != nil, "enroll %s: %v", nodeID, err) {
			return
		}
		if _, err := w.identity.Authenticate(nodeID, cred.Secret); !o.expect(err == nil, "authenticate %s: %v", nodeID, err) {
			return
		}
		// The invite is consumed: replaying it must be refused.
		_, replayErr := w.identity.Enroll(nodeID, invite.Secret, "sim-nonce-replay")
		if !o.expect(replayErr != nil, "invite replay for %s was accepted", nodeID) {
			return
		}
		o.note("%s enrolled ACTIVE, credential authenticates, invite replay refused", nodeID)
	}
	results := w.poller.PollOnce(ctx)
	for _, res := range results {
		if !o.expect(res.Observed && res.Err == nil, "dial-out poll %s: observed=%v err=%v", res.NodeID, res.Observed, res.Err) {
			return
		}
		obs, ok := w.registry.Observation(res.NodeID)
		if !o.expect(ok && obs.Reachable && obs.Snapshot != nil, "observation for %s missing/unreachable", res.NodeID) {
			return
		}
		if err := w.registry.AdmissionGuard(res.NodeID, w.clock.Now()); !o.expect(err == nil, "admission guard %s: %v", res.NodeID, err) {
			return
		}
		o.note("dial-out observed %s snapshot %s, admission guard passes", res.NodeID, obs.Snapshot.SnapshotID)
	}
}

type simArtifactSource struct{ files map[string][]byte }

func (s simArtifactSource) Open(_ context.Context, _, filePath string) (io.ReadCloser, error) {
	data, ok := s.files[filePath]
	if !ok {
		return nil, fmt.Errorf("sim source: no file %q", filePath)
	}
	return io.NopCloser(strings.NewReader(string(data))), nil
}

func simManifest(id string, files map[string][]byte) ArtifactManifest {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	m := ArtifactManifest{ID: id}
	for _, p := range paths {
		sum := sha256.Sum256(files[p])
		m.Files = append(m.Files, ArtifactFile{
			Path: p, Size: int64(len(files[p])), SHA256: hex.EncodeToString(sum[:]),
		})
	}
	return m
}

func simStaging(ctx context.Context, w *simWorld, o *scenarioOutcome) {
	stager, err := NewStager(filepath.Join(w.workDir, "staging"), 1<<20)
	if !o.expect(err == nil, "new stager: %v", err) {
		return
	}
	good := map[string][]byte{"model.gguf": []byte("sim-model-bytes-v1"), "config.json": []byte(`{"sim":true}`)}
	if err := stager.Stage(ctx, simManifest("sim-model", good), simArtifactSource{good}); !o.expect(err == nil, "stage good artifact: %v", err) {
		return
	}
	active := filepath.Join(stager.ActivePath("sim-model"), "model.gguf")
	data, err := os.ReadFile(active)
	if !o.expect(err == nil && string(data) == "sim-model-bytes-v1", "active artifact content mismatch: %q err=%v", data, err) {
		return
	}
	o.note("artifact sim-model staged, hash-verified and activated atomically")
	// Tampered bytes under the same manifest must be refused and must
	// leave the active artifact untouched.
	tampered := map[string][]byte{"model.gguf": []byte("sim-model-bytes-XX"), "config.json": []byte(`{"sim":true}`)}
	err = stager.Stage(ctx, simManifest("sim-model", good), simArtifactSource{tampered})
	if !o.expect(errors.Is(err, ErrStagingHash), "tampered artifact: err=%v (want hash mismatch)", err) {
		return
	}
	data, err = os.ReadFile(active)
	if !o.expect(err == nil && string(data) == "sim-model-bytes-v1", "active artifact changed after refused stage: %q", data) {
		return
	}
	o.note("tampered re-stage refused with hash mismatch, previous artifact intact")
}

func simTaskLifecycle(_ context.Context, w *simWorld, o *scenarioOutcome) {
	alloc := "sim-alloc-lifecycle"
	w.ledger.place(LiveWork{
		AllocationID: alloc, NodeID: "sim-node-a", State: "RESERVED",
		LeaseExpiry: w.clock.Now().Add(30 * time.Minute),
	})
	if err := GuardNewWork(NewIdentityStatusSource(w.identity), "sim-node-a"); !o.expect(err == nil, "guard new work: %v", err) {
		return
	}
	w.ledger.mu.Lock()
	w.ledger.work[alloc].State = "RUNNING"
	w.ledger.mu.Unlock()
	o.note("allocation %s placed on sim-node-a and RUNNING (stub workload)", alloc)
	if err := w.ledger.StopWork(context.Background(), alloc, "acceptance sim stop"); !o.expect(err == nil, "stop: %v", err) {
		return
	}
	w.ledger.confirmRelease(alloc)
	if !o.expect(w.ledger.state(alloc) == "RELEASED", "allocation state %q after stop+release", w.ledger.state(alloc)) {
		return
	}
	if !o.expect(w.ledger.liveOn("sim-node-a") == 0, "live work remains on sim-node-a after release") {
		return
	}
	o.note("allocation stopped, release confirmed, no live work remains on sim-node-a")
}

func simLease(ctx context.Context, w *simWorld, o *scenarioOutcome) {
	now := w.clock.Now()
	w.ledger.place(LiveWork{AllocationID: "sim-alloc-lease-due", NodeID: "sim-node-a", State: "RUNNING", LeaseExpiry: now.Add(2 * time.Minute)})
	w.ledger.place(LiveWork{AllocationID: "sim-alloc-lease-expired", NodeID: "sim-node-a", State: "RUNNING", LeaseExpiry: now.Add(-time.Minute)})
	renewer, err := NewLeaseRenewer(w.clock, w.ledger, w.ledger, 30*time.Minute, 5*time.Minute)
	if !o.expect(err == nil, "new lease renewer: %v", err) {
		return
	}
	report, err := renewer.Tick(ctx)
	if !o.expect(err == nil, "lease tick: %v", err) {
		return
	}
	if !o.expect(len(report.Renewed) == 1 && report.Renewed[0] == "sim-alloc-lease-due", "renewed=%v", report.Renewed) {
		return
	}
	if !o.expect(len(report.Expired) == 1 && report.Expired[0] == "sim-alloc-lease-expired", "expired=%v", report.Expired) {
		return
	}
	o.note("lease inside window renewed; already-expired lease reported and never renewed")
	// Clean up so later scenarios see only their own work.
	w.ledger.mu.Lock()
	delete(w.ledger.work, "sim-alloc-lease-due")
	delete(w.ledger.work, "sim-alloc-lease-expired")
	w.ledger.mu.Unlock()
}

func simOutage(ctx context.Context, w *simWorld, o *scenarioOutcome) {
	// A reservation is held on sim-node-b while it goes down.
	w.ledger.place(LiveWork{
		AllocationID: "sim-alloc-outage", NodeID: "sim-node-b", State: "RUNNING",
		LeaseExpiry: w.clock.Now().Add(30 * time.Minute),
	})
	before, ok := w.registry.Observation("sim-node-b")
	if !o.expect(ok && before.Snapshot != nil, "no pre-outage observation for sim-node-b") {
		return
	}
	w.agents["sim-node-b"].setDown(true)
	results := w.poller.PollOnce(ctx)
	var nodeB *PollResult
	for i := range results {
		if results[i].NodeID == "sim-node-b" {
			nodeB = &results[i]
		}
	}
	if !o.expect(nodeB != nil && !nodeB.Observed && nodeB.Err != nil, "outage poll result %+v", nodeB) {
		return
	}
	obs, _ := w.registry.Observation("sim-node-b")
	if !o.expect(!obs.Reachable && obs.Snapshot != nil && obs.Snapshot.SnapshotID == before.Snapshot.SnapshotID,
		"outage observation reachable=%v snapshot=%v (want unreachable, snapshot retained)", obs.Reachable, obs.Snapshot) {
		return
	}
	err := w.registry.AdmissionGuard("sim-node-b", w.clock.Now())
	if !o.expect(errors.Is(err, ErrNodeUnreachable), "admission during outage: err=%v (want NODE_UNREACHABLE)", err) {
		return
	}
	if !o.expect(w.ledger.state("sim-alloc-outage") == "RUNNING", "reservation recycled during outage: state=%q", w.ledger.state("sim-alloc-outage")) {
		return
	}
	o.note("sim-node-b unreachable: capacity UNKNOWN, snapshot %s retained, admission refused, reservation held", before.Snapshot.SnapshotID)
	// Recovery: the agent returns and is observed again.
	w.agents["sim-node-b"].setDown(false)
	w.clock.Advance(10 * time.Second)
	results = w.poller.PollOnce(ctx)
	for _, res := range results {
		if res.NodeID == "sim-node-b" {
			if !o.expect(res.Observed && res.Err == nil, "recovery poll: observed=%v err=%v", res.Observed, res.Err) {
				return
			}
		}
	}
	o.note("sim-node-b recovered and observed again after outage")
}

func simRelayPolicy(_ context.Context, _ *simWorld, o *scenarioOutcome) {
	def, err := ParseRelayPolicy("")
	if !o.expect(err == nil && def.Mode == "disabled", "default relay policy %+v err=%v", def, err) {
		return
	}
	o.note("relay default is disabled (direct only), never public by default")
	if _, err := ParseRelayPolicy("public"); !o.expect(err == nil, "explicit public relay refused: %v", err) {
		return
	}
	if _, err := ParseRelayPolicy("self-hosted:https://relay.example"); !o.expect(err == nil, "self-hosted relay refused: %v", err) {
		return
	}
	for _, bad := range []string{"self-hosted:http://relay.example", "sometimes", "public-please"} {
		if _, err := ParseRelayPolicy(bad); !o.expect(err != nil, "relay policy %q accepted", bad) {
			return
		}
	}
	o.note("public relay only when explicit; self-hosted requires https; garbage refused")
	// An iroh endpoint without a sidecar must fail, never fall back to HTTP.
	irohID := strings.Repeat("ab", 32)
	eps, err := ParseEndpoints("sim-node-a=iroh://" + irohID)
	if !o.expect(err == nil && len(eps) == 1 && eps[0].Scheme == "iroh", "iroh endpoint parse: %+v err=%v", eps, err) {
		return
	}
	mixed := MixedTransportFactory(HTTPTransportFactory("sim-secret", time.Second), nil)
	_, err = mixed(eps[0])
	if !o.expect(err != nil, "iroh endpoint without sidecar silently fell back") {
		return
	}
	o.note("iroh endpoint without sidecar refused (no silent HTTP fallback)")
}

func simRevocation(ctx context.Context, w *simWorld, o *scenarioOutcome) {
	// Live work on sim-node-b (from the outage scenario) plus a fresh one.
	w.ledger.place(LiveWork{
		AllocationID: "sim-alloc-revoked", NodeID: "sim-node-b", State: "RUNNING",
		LeaseExpiry: w.clock.Now().Add(30 * time.Minute),
	})
	if err := w.identity.Revoke("acceptance-sim", "sim-node-b"); !o.expect(err == nil, "revoke sim-node-b: %v", err) {
		return
	}
	status := NewIdentityStatusSource(w.identity)
	if err := GuardNewWork(status, "sim-node-b"); !o.expect(err != nil, "new work accepted on revoked node") {
		return
	}
	o.note("sim-node-b revoked (QUARANTINED); GuardNewWork refuses new placements")
	effector := &RevocationEffector{Lister: w.ledger, Stopper: w.ledger, Audit: w.ledger}
	report, err := effector.Apply(ctx, "sim-node-b", RevocationStop)
	if !o.expect(err == nil && len(report.Failed) == 0, "revocation apply: %+v err=%v", report, err) {
		return
	}
	if !o.expect(w.ledger.liveOn("sim-node-b") == 0, "live work remains on revoked sim-node-b: stopped=%v", report.Stopped) {
		return
	}
	if !o.expect(len(w.ledger.audit) == len(report.Stopped) && len(report.Stopped) > 0,
		"audit records=%v stopped=%v", w.ledger.audit, report.Stopped) {
		return
	}
	o.note("revocation stop policy stopped %d live allocation(s) with audit per allocation", len(report.Stopped))
	// Dial-out observation of a quarantined node is refused too.
	results := w.poller.PollOnce(ctx)
	for _, res := range results {
		if res.NodeID == "sim-node-b" {
			if !o.expect(!res.Observed && res.Err != nil, "quarantined node still observed") {
				return
			}
		}
	}
	o.note("dial-out observation of quarantined sim-node-b refused")
}
