// Package memory is the v21.3 slice A Memory core: the family's
// long-term memory under its own control, inside ScarliHQ.
//
// Design invariants (roadmap §3.3, decisions 1C/9B/10B):
//
//   - The markdown VAULT is the source of truth. Records are plain
//     files a family can read, export and delete without ScarLiXoS;
//     the vector index (Qdrant) and the lexical sidecar (qmd) are
//     derived and rebuildable, never the only copy.
//   - Every record carries provenance: source, author profile, time,
//     sensitivity. Recall answers cite record id + source + time.
//   - Sensitive records pass an APPROVAL GATE: they land as pending
//     and are neither indexed nor recallable until the owning profile
//     (or the household admin) approves them. An agent cannot write
//     its own long-term memory unreviewed.
//   - Secrets are scrubbed BEFORE anything touches vault or index:
//     bearer tokens, API keys and password assignments are redacted,
//     never stored. The scrub is tested with synthetic secrets.
//   - Per-profile isolation is enforced HERE, in ScarliHQ, not by
//     the agent and not only by index payload filters: a profile
//     sees its own records plus records explicitly shared with it.
//     Index hits are re-checked against the vault before serving.
//   - The right to forget deletes the vault file AND the index
//     point. Audit records carry ids and decisions, never content.
//
// The surface is opt-in (SCARLIHQ_MEMORY_ENABLED + a vault path);
// disabled, the routes do not exist. Qdrant and qmd sit behind
// interfaces — neither is vendored, neither runs by default.
package memory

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

// Kind is the closed set of memory record kinds (roadmap §3.3:
// episodic / semantic / procedural, plus plain notes from ScarliNote).
type Kind string

const (
	KindEpisodic   Kind = "episodic"
	KindSemantic   Kind = "semantic"
	KindProcedural Kind = "procedural"
	KindNote       Kind = "note"
)

func (k Kind) valid() bool {
	switch k {
	case KindEpisodic, KindSemantic, KindProcedural, KindNote:
		return true
	}
	return false
}

// Sensitivity decides the approval gate: sensitive records wait for
// explicit approval before they become recallable.
type Sensitivity string

const (
	SensitivityNormal    Sensitivity = "normal"
	SensitivitySensitive Sensitivity = "sensitive"
)

// Status is the record lifecycle: pending (awaiting approval, not
// indexed, not recallable) or approved.
type Status string

const (
	StatusPending  Status = "pending"
	StatusApproved Status = "approved"
)

// Record is one memory entry. Content lives in the vault file body;
// the frontmatter carries the provenance below.
type Record struct {
	ID          string      `json:"id"`
	Profile     string      `json:"profile"` // owning profile (isolation scope)
	Kind        Kind        `json:"kind"`
	Sensitivity Sensitivity `json:"sensitivity"`
	Status      Status      `json:"status"`
	Title       string      `json:"title"`
	Content     string      `json:"content"`
	Source      string      `json:"source"` // provenance: where this came from
	Author      string      `json:"author"` // principal that wrote it
	SharedWith  []string    `json:"shared_with,omitempty"`
	Supersedes  []string    `json:"supersedes,omitempty"` // consolidation proposal: source record ids
	Scrubbed    bool        `json:"scrubbed,omitempty"`   // secrets were redacted on write
	CreatedAt   time.Time   `json:"created_at"`
	ApprovedBy  string      `json:"approved_by,omitempty"`
	ApprovedAt  time.Time   `json:"approved_at,omitempty"`
}

// visibleTo is the isolation rule, enforced on every read path:
// the owner, an explicitly shared profile, or the household admin
// (who can approve and forget, and whose own scope is "household").
func (r *Record) visibleTo(profile string, isAdmin bool) bool {
	if isAdmin || r.Profile == profile {
		return true
	}
	for _, s := range r.SharedWith {
		if s == profile {
			return true
		}
	}
	return false
}

// --- secret scrubbing ----------------------------------------------------

// scrubPatterns redact credential-shaped substrings before storage.
// The list is deliberately conservative: a false redaction costs a
// mangled sentence; a missed secret costs the family's trust.
var scrubPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._\-+/=]{8,}`),
	regexp.MustCompile(`(?i)\b(sk|api[_-]?key|token|secret|password|passwd|heslo)\s*[:=]\s*\S+`),
	regexp.MustCompile(`\b[A-Za-z0-9_\-]{32,}\.[A-Za-z0-9_\-]{16,}\.[A-Za-z0-9_\-]{16,}\b`), // JWT shape
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----`),
}

const redacted = "[REDACTED]"

// Scrub redacts credential-shaped substrings. It reports whether
// anything was redacted so the record can say so honestly.
func Scrub(s string) (string, bool) {
	out := s
	hit := false
	for _, p := range scrubPatterns {
		if p.MatchString(out) {
			hit = true
			out = p.ReplaceAllString(out, redacted)
		}
	}
	return out, hit
}

// --- vault (source of truth) ---------------------------------------------

// Vault stores records as markdown files:
// <dir>/<profile>/<id>.md with a JSON frontmatter block. JSON (not
// YAML) keeps the parser exact and dependency-free; the body stays
// plain markdown a human can read and edit.
type Vault struct{ Dir string }

var profileShape = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
var idShape = regexp.MustCompile(`^mem-[0-9a-f]{16}$`)

func (v *Vault) path(profile, id string) (string, error) {
	if !profileShape.MatchString(profile) || !idShape.MatchString(id) {
		return "", fmt.Errorf("memory: invalid profile or record id shape")
	}
	return filepath.Join(v.Dir, profile, id+".md"), nil
}

// Put writes one record atomically (temp file + rename), 0600 in a
// 0700 profile directory — family memory is not world-readable.
func (v *Vault) Put(r *Record) error {
	p, err := v.path(r.Profile, r.ID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	meta := *r
	meta.Content = ""
	front, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	body := "---\n" + string(front) + "\n---\n\n# " + r.Title + "\n\n" + r.Content + "\n"
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte(body), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// Get reads one record by owner profile and id.
func (v *Vault) Get(profile, id string) (*Record, error) {
	p, err := v.path(profile, id)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	return parseRecord(raw)
}

func parseRecord(raw []byte) (*Record, error) {
	s := string(raw)
	if !strings.HasPrefix(s, "---\n") {
		return nil, errors.New("memory: vault file without frontmatter")
	}
	rest := s[4:]
	end := strings.Index(rest, "\n---\n")
	if end < 0 {
		return nil, errors.New("memory: vault frontmatter not closed")
	}
	var r Record
	if err := json.Unmarshal([]byte(rest[:end]), &r); err != nil {
		return nil, fmt.Errorf("memory: vault frontmatter: %w", err)
	}
	body := strings.TrimPrefix(rest[end+5:], "\n")
	// Strip the "# Title" heading Put wrote; content is the rest.
	if strings.HasPrefix(body, "# ") {
		if nl := strings.Index(body, "\n"); nl >= 0 {
			body = strings.TrimPrefix(body[nl+1:], "\n")
		}
	}
	r.Content = strings.TrimRight(body, "\n")
	return &r, nil
}

// Delete removes the vault file (the forget path). A missing file
// is not an error — forget is idempotent.
func (v *Vault) Delete(profile, id string) error {
	p, err := v.path(profile, id)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// List returns every record in the vault (all profiles). Callers
// filter by visibility; the vault itself makes no policy decision.
func (v *Vault) List() ([]*Record, error) {
	entries, err := os.ReadDir(v.Dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*Record
	for _, e := range entries {
		if !e.IsDir() || !profileShape.MatchString(e.Name()) {
			continue
		}
		files, err := os.ReadDir(filepath.Join(v.Dir, e.Name()))
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			if !strings.HasSuffix(f.Name(), ".md") {
				continue
			}
			id := strings.TrimSuffix(f.Name(), ".md")
			r, err := v.Get(e.Name(), id)
			if err != nil {
				return nil, fmt.Errorf("memory: vault record %s/%s unreadable (fail closed, never silently skipped): %w", e.Name(), id, err)
			}
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// --- index / embedder / lexical interfaces -------------------------------

// Hit is one index result. Payload carries the isolation scope so
// the service can re-check visibility against the vault record.
type Hit struct {
	ID      string
	Profile string
	Score   float64
}

// Index is the derived vector index (Qdrant in production). It is
// rebuildable from the vault; losing it loses recall speed, never
// memory itself.
type Index interface {
	Upsert(ctx context.Context, r *Record, vector []float32) error
	Delete(ctx context.Context, id string) error
	Search(ctx context.Context, vector []float32, limit int) ([]Hit, error)
}

// Embedder turns text into a vector. Production goes through the
// own gateway /v1/embeddings (per-profile key, budget, audit);
// tests use a fake.
type Embedder interface {
	Embed(ctx context.Context, profile, text string) ([]float32, error)
}

// LexicalSearcher is the qmd sidecar boundary: hybrid lexical
// search over the vault files, run as an external tool, never
// vendored. Nil = lexical recall unavailable (named, not silent).
type LexicalSearcher interface {
	Search(ctx context.Context, profile, query string, limit int) ([]Hit, error)
}

// --- service ---------------------------------------------------------------

// AuditRecord is one memory audit line: who did what to which
// record — never the content, never the title.
type AuditRecord struct {
	Time     time.Time `json:"time"`
	Actor    string    `json:"actor"`
	Action   string    `json:"action"` // remember|approve|forget|recall|denied
	RecordID string    `json:"record_id,omitempty"`
	Profile  string    `json:"profile,omitempty"`
	Outcome  string    `json:"outcome"`
}

// Service is the Memory core. Index/Embedder/Lexical may be nil:
// writes, approval, listing and forgetting still work on the vault
// alone; recall then refuses by name instead of guessing.
type Service struct {
	Vault    *Vault
	Index    Index
	Embedder Embedder
	Lexical  LexicalSearcher
	Audit    func(AuditRecord)
	Now      func() time.Time

	mu sync.Mutex
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) audit(actor, action, id, profile, outcome string) {
	if s.Audit != nil {
		s.Audit(AuditRecord{Time: s.now(), Actor: actor, Action: action, RecordID: id, Profile: profile, Outcome: outcome})
	}
}

func newID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "mem-" + hex.EncodeToString(b[:]), nil
}

// RememberInput is a write request. Profile is the owning scope;
// Author is the authenticated principal (never caller-declared).
type RememberInput struct {
	Profile     string
	Author      string
	Kind        Kind
	Sensitivity Sensitivity
	Title       string
	Content     string
	Source      string
	SharedWith  []string
}

// Remember scrubs, stores to the vault, and — for approved
// (non-sensitive) records — indexes. Sensitive records land
// pending: stored, but neither indexed nor recallable until
// Approve. A scrubbed secret never reaches vault or index.
func (s *Service) Remember(ctx context.Context, in RememberInput) (*Record, error) {
	if s.Vault == nil {
		return nil, errors.New("memory: vault is not configured (fail closed)")
	}
	if !profileShape.MatchString(in.Profile) {
		return nil, fmt.Errorf("memory: profile %q is not a profile name shape", in.Profile)
	}
	if !in.Kind.valid() {
		return nil, fmt.Errorf("memory: kind %q is not in the closed set (episodic|semantic|procedural|note)", in.Kind)
	}
	if in.Sensitivity != SensitivityNormal && in.Sensitivity != SensitivitySensitive {
		return nil, fmt.Errorf("memory: sensitivity %q is not normal|sensitive", in.Sensitivity)
	}
	if strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Content) == "" {
		return nil, errors.New("memory: title and content are required")
	}
	if strings.TrimSpace(in.Source) == "" {
		return nil, errors.New("memory: source (provenance) is required — a memory without origin is not stored")
	}
	for _, sh := range in.SharedWith {
		if !profileShape.MatchString(sh) {
			return nil, fmt.Errorf("memory: shared_with %q is not a profile name shape", sh)
		}
	}
	id, err := newID()
	if err != nil {
		return nil, err
	}
	title, tHit := Scrub(in.Title)
	content, cHit := Scrub(in.Content)
	r := &Record{
		ID: id, Profile: in.Profile, Kind: in.Kind, Sensitivity: in.Sensitivity,
		Title: title, Content: content, Source: in.Source, Author: in.Author,
		SharedWith: in.SharedWith, Scrubbed: tHit || cHit, CreatedAt: s.now(),
	}
	if in.Sensitivity == SensitivitySensitive {
		r.Status = StatusPending
	} else {
		r.Status = StatusApproved
		r.ApprovedBy = in.Author
		r.ApprovedAt = r.CreatedAt
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.Vault.Put(r); err != nil {
		return nil, err
	}
	if r.Status == StatusApproved {
		if err := s.indexRecord(ctx, r); err != nil {
			// The vault holds the truth; a failed index write is
			// reported, never hidden — recall degrades, memory does not.
			s.audit(in.Author, "remember", r.ID, r.Profile, "index_failed")
			return r, fmt.Errorf("memory: record stored in vault but indexing failed: %w", err)
		}
	}
	s.audit(in.Author, "remember", r.ID, r.Profile, string(r.Status))
	return r, nil
}

func (s *Service) indexRecord(ctx context.Context, r *Record) error {
	if s.Index == nil || s.Embedder == nil {
		return nil // vault-only mode: named in the handler, not an error here
	}
	vec, err := s.Embedder.Embed(ctx, r.Profile, r.Title+"\n"+r.Content)
	if err != nil {
		return err
	}
	return s.Index.Upsert(ctx, r, vec)
}

// find locates a record by id across profiles (ids are unguessable;
// visibility is checked by the caller, existence is not leaked to
// profiles that may not see it).
func (s *Service) find(id string) (*Record, error) {
	all, err := s.Vault.List()
	if err != nil {
		return nil, err
	}
	for _, r := range all {
		if r.ID == id {
			return r, nil
		}
	}
	return nil, os.ErrNotExist
}

// Approve moves a pending record to approved and indexes it. Only
// the owning profile or the household admin may approve.
func (s *Service) Approve(ctx context.Context, actor string, isAdmin bool, id string) (*Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.find(id)
	if err != nil {
		return nil, err
	}
	if !isAdmin && r.Profile != actor {
		s.audit(actor, "denied", id, r.Profile, "approve_foreign")
		return nil, fmt.Errorf("memory: only the owning profile or the household admin may approve this record")
	}
	if r.Status == StatusApproved {
		return r, nil
	}
	r.Status = StatusApproved
	r.ApprovedBy = actor
	r.ApprovedAt = s.now()
	if err := s.Vault.Put(r); err != nil {
		return nil, err
	}
	if err := s.indexRecord(ctx, r); err != nil {
		s.audit(actor, "approve", id, r.Profile, "index_failed")
		return r, fmt.Errorf("memory: approved in vault but indexing failed: %w", err)
	}
	s.audit(actor, "approve", id, r.Profile, "approved")
	return r, nil
}

// Forget deletes a record from the vault AND the index (the right
// to be forgotten). Owner or admin only; idempotent.
func (s *Service) Forget(ctx context.Context, actor string, isAdmin bool, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.find(id)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !isAdmin && r.Profile != actor {
		s.audit(actor, "denied", id, r.Profile, "forget_foreign")
		return fmt.Errorf("memory: only the owning profile or the household admin may forget this record")
	}
	if s.Index != nil {
		if err := s.Index.Delete(ctx, id); err != nil {
			return fmt.Errorf("memory: index delete failed, vault record kept (forget must be complete or reported): %w", err)
		}
	}
	if err := s.Vault.Delete(r.Profile, id); err != nil {
		return err
	}
	s.audit(actor, "forget", id, r.Profile, "forgotten")
	return nil
}

// ListVisible returns the records a profile may see (own + shared;
// admin sees all). Pending records are visible to their owner and
// the admin so the approval queue is reviewable, never to others.
func (s *Service) ListVisible(profile string, isAdmin bool) ([]*Record, error) {
	all, err := s.Vault.List()
	if err != nil {
		return nil, err
	}
	var out []*Record
	for _, r := range all {
		if r.Status == StatusPending && !isAdmin && r.Profile != profile {
			continue
		}
		if r.visibleTo(profile, isAdmin) {
			out = append(out, r)
		}
	}
	return out, nil
}

// RecallHit is one recall answer with its citation. Sources
// names which backends produced it (vector, lexical, or both in
// hybrid mode); Score is the fused reciprocal-rank score then.
type RecallHit struct {
	Record  *Record  `json:"record"`
	Score   float64  `json:"score"`
	Sources []string `json:"sources,omitempty"`
}

// Recall searches approved records visible to the profile. With
// both a vector index and the qmd lexical sidecar configured the
// two rankings are fused (reciprocal rank fusion, k=60) — exact
// terms and semantic neighbours both surface, and a record found
// by both outranks one found by either alone. With one backend it
// is used as-is; with neither, recall refuses by name. Every hit
// is re-checked against the vault record (status + visibility) —
// payload filters are a hint, this check is the boundary.
func (s *Service) Recall(ctx context.Context, profile string, isAdmin bool, query string, limit int) ([]RecallHit, error) {
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	type ranked struct {
		hit     Hit
		score   float64
		sources map[string]bool
	}
	fused := map[string]*ranked{}
	var order []string
	add := func(hits []Hit, source string) {
		for i, h := range hits {
			r, ok := fused[h.ID]
			if !ok {
				r = &ranked{hit: h, sources: map[string]bool{}}
				fused[h.ID] = r
				order = append(order, h.ID)
			}
			r.score += 1.0 / float64(60+i+1)
			r.sources[source] = true
		}
	}
	backends := 0
	if s.Index != nil && s.Embedder != nil {
		vec, err := s.Embedder.Embed(ctx, profile, query)
		if err != nil {
			return nil, fmt.Errorf("memory: embedding the recall query failed: %w", err)
		}
		hits, err := s.Index.Search(ctx, vec, limit*4)
		if err != nil {
			return nil, fmt.Errorf("memory: index search failed: %w", err)
		}
		add(hits, "vector")
		backends++
	}
	if s.Lexical != nil {
		hits, err := s.Lexical.Search(ctx, profile, query, limit*4)
		if err != nil {
			return nil, fmt.Errorf("memory: lexical (qmd) search failed: %w", err)
		}
		add(hits, "lexical")
		backends++
	}
	if backends == 0 {
		s.audit(profile, "recall", "", profile, "unavailable")
		return nil, errors.New("memory: recall is unavailable — no vector index/embedder and no qmd sidecar configured (vault writes still work)")
	}
	sort.SliceStable(order, func(i, j int) bool { return fused[order[i]].score > fused[order[j]].score })
	var out []RecallHit
	for _, id := range order {
		r, err := s.find(id)
		if err != nil {
			continue // stale index point; the vault is the truth
		}
		if r.Status != StatusApproved || !r.visibleTo(profile, isAdmin) {
			continue
		}
		var sources []string
		for _, name := range []string{"vector", "lexical"} {
			if fused[id].sources[name] {
				sources = append(sources, name)
			}
		}
		out = append(out, RecallHit{Record: r, Score: fused[id].score, Sources: sources})
		if len(out) >= limit {
			break
		}
	}
	s.audit(profile, "recall", "", profile, fmt.Sprintf("hits=%d backends=%d", len(out), backends))
	return out, nil
}
