package memory

// v21.3 slice B — pipeline and index operations on top of the
// slice A core: session capture into the inbox, consolidation as
// proposal/approval, index rebuild + consistency verification,
// hybrid (vector + lexical) recall, and export. Everything stays
// opt-in behind the same SCARLIHQ_MEMORY_ENABLED surface; no new
// default stack, Qdrant/qmd remain external operator-wired tools.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// --- capture ---------------------------------------------------------------

// CaptureItem is one candidate memory from a session. Sensitivity
// decides the gate exactly as in Remember: sensitive items land in
// the pending inbox, normal items are approved and indexed.
type CaptureItem struct {
	Kind        Kind        `json:"kind"`
	Sensitivity Sensitivity `json:"sensitivity"`
	Title       string      `json:"title"`
	Content     string      `json:"content"`
	SharedWith  []string    `json:"shared_with,omitempty"`
}

// CaptureInput is a batch from one defined source (a session, an
// import, a note drop). Source is provenance for every item; when
// empty it is derived from SessionID, and with neither the batch
// is refused — capture without origin is not stored.
type CaptureInput struct {
	Profile   string
	Author    string
	SessionID string
	Source    string
	Items     []CaptureItem
}

// CaptureResult reports per-batch outcomes honestly: stored
// records, duplicates skipped (by id of the existing record), and
// items refused with the reason. Nothing is silently dropped.
type CaptureResult struct {
	Stored     []*Record        `json:"stored"`
	Duplicates []string         `json:"duplicates,omitempty"` // existing record ids
	Refused    []CaptureRefusal `json:"refused,omitempty"`
}

type CaptureRefusal struct {
	Title  string `json:"title"`
	Reason string `json:"reason"`
}

// contentFingerprint identifies a record for dedup: normalized
// (scrubbed, lower-cased, whitespace-collapsed) title + content.
// The same fact captured twice — in one batch or across sessions —
// is stored once.
func contentFingerprint(title, content string) string {
	norm := func(s string) string {
		return strings.Join(strings.Fields(strings.ToLower(s)), " ")
	}
	sum := sha256.Sum256([]byte(norm(title) + "\n" + norm(content)))
	return hex.EncodeToString(sum[:])
}

// Capture stores a batch through the same scrub + approval gate
// as Remember, deduplicated against the owning profile's existing
// records (pending included) and within the batch itself.
func (s *Service) Capture(ctx context.Context, in CaptureInput) (*CaptureResult, error) {
	source := strings.TrimSpace(in.Source)
	if source == "" && strings.TrimSpace(in.SessionID) != "" {
		source = "capture:session:" + strings.TrimSpace(in.SessionID)
	}
	if source == "" {
		return nil, errors.New("memory: capture source or session id is required (provenance) — a memory without origin is not stored")
	}
	if len(in.Items) == 0 {
		return nil, errors.New("memory: capture batch is empty")
	}
	if len(in.Items) > 100 {
		return nil, fmt.Errorf("memory: capture batch of %d exceeds the 100-item bound", len(in.Items))
	}
	all, err := s.Vault.List()
	if err != nil {
		return nil, err
	}
	seen := map[string]string{} // fingerprint -> existing record id
	for _, r := range all {
		if r.Profile == in.Profile {
			seen[contentFingerprint(r.Title, r.Content)] = r.ID
		}
	}
	res := &CaptureResult{Stored: []*Record{}}
	for _, item := range in.Items {
		title, _ := Scrub(item.Title)
		content, _ := Scrub(item.Content)
		fp := contentFingerprint(title, content)
		if existing, dup := seen[fp]; dup {
			res.Duplicates = append(res.Duplicates, existing)
			continue
		}
		sens := item.Sensitivity
		if sens == "" {
			sens = SensitivityNormal
		}
		rec, err := s.Remember(ctx, RememberInput{
			Profile: in.Profile, Author: in.Author, Kind: item.Kind,
			Sensitivity: sens, Title: item.Title, Content: item.Content,
			Source: source, SharedWith: item.SharedWith,
		})
		if rec == nil {
			res.Refused = append(res.Refused, CaptureRefusal{Title: title, Reason: err.Error()})
			continue
		}
		// Stored (an indexing warning still counts as stored; the
		// vault is the truth and rebuild repairs the index).
		seen[fp] = rec.ID
		res.Stored = append(res.Stored, rec)
		if err != nil {
			res.Refused = append(res.Refused, CaptureRefusal{Title: title, Reason: "stored in vault, indexing failed: " + err.Error()})
		}
	}
	s.audit(in.Author, "capture", "", in.Profile,
		fmt.Sprintf("stored=%d duplicates=%d refused=%d", len(res.Stored), len(res.Duplicates), len(res.Refused)))
	return res, nil
}

// --- consolidation ---------------------------------------------------------

// ProposeConsolidation creates a semantic summary record that
// supersedes the named records. The proposal is ALWAYS sensitive:
// it lands pending and changes nothing until the owner or admin
// approves it, and the originals are never deleted by proposing
// or approving — retiring them is a separate explicit act
// (RetireSuperseded) after approval.
func (s *Service) ProposeConsolidation(ctx context.Context, actor string, isAdmin bool, profile string, ids []string, title, content string) (*Record, error) {
	if len(ids) < 2 {
		return nil, errors.New("memory: consolidation needs at least two source records")
	}
	if !isAdmin && actor != profile {
		s.audit(actor, "denied", "", profile, "consolidate_foreign")
		return nil, fmt.Errorf("memory: only the owning profile or the household admin may consolidate this scope")
	}
	for _, id := range ids {
		r, err := s.find(id)
		if err != nil {
			return nil, fmt.Errorf("memory: consolidation source %s: %w", id, err)
		}
		if r.Profile != profile {
			return nil, fmt.Errorf("memory: consolidation source %s belongs to another profile — cross-profile consolidation is refused", id)
		}
		if r.Status != StatusApproved {
			return nil, fmt.Errorf("memory: consolidation source %s is %s, not approved", id, r.Status)
		}
	}
	rec, err := s.Remember(ctx, RememberInput{
		Profile: profile, Author: actor, Kind: KindSemantic,
		Sensitivity: SensitivitySensitive, Title: title, Content: content,
		Source: "consolidation:" + strings.Join(ids, ","),
	})
	if rec == nil {
		return nil, err
	}
	rec.Supersedes = append([]string(nil), ids...)
	if perr := s.Vault.Put(rec); perr != nil {
		return nil, perr
	}
	s.audit(actor, "consolidate", rec.ID, profile, fmt.Sprintf("proposed sources=%d", len(ids)))
	return rec, err
}

// RetireSuperseded forgets the originals of an APPROVED
// consolidation proposal. Before approval it refuses by name; the
// proposal itself is kept. Owner or admin only.
func (s *Service) RetireSuperseded(ctx context.Context, actor string, isAdmin bool, proposalID string) ([]string, error) {
	proposal, err := s.find(proposalID)
	if err != nil {
		return nil, err
	}
	if !isAdmin && proposal.Profile != actor {
		s.audit(actor, "denied", proposalID, proposal.Profile, "retire_foreign")
		return nil, fmt.Errorf("memory: only the owning profile or the household admin may retire superseded records")
	}
	if len(proposal.Supersedes) == 0 {
		return nil, fmt.Errorf("memory: record %s is not a consolidation proposal", proposalID)
	}
	if proposal.Status != StatusApproved {
		return nil, fmt.Errorf("memory: consolidation %s is still %s — originals are retired only after approval", proposalID, proposal.Status)
	}
	var retired []string
	for _, id := range proposal.Supersedes {
		if err := s.Forget(ctx, actor, isAdmin, id); err != nil {
			return retired, fmt.Errorf("memory: retiring %s: %w", id, err)
		}
		retired = append(retired, id)
	}
	s.audit(actor, "consolidate", proposalID, proposal.Profile, fmt.Sprintf("retired=%d", len(retired)))
	return retired, nil
}

// --- index operations --------------------------------------------------------

// IndexAdmin is the optional operations surface of an index
// backend: collection creation and point listing for rebuild /
// consistency checks. Qdrant implements it; a plain Index without
// it still serves recall, but rebuild then refuses by name.
type IndexAdmin interface {
	EnsureCollection(ctx context.Context, dim int) error
	ListIDs(ctx context.Context) ([]string, error)
}

// IndexReport is the vault↔index consistency picture. Orphans are
// index points with no approved vault record (forgotten or pending
// records, stale writes); Missing are approved vault records the
// index does not hold (failed indexing, lost collection).
type IndexReport struct {
	VaultApproved int      `json:"vault_approved"`
	VaultPending  int      `json:"vault_pending"`
	IndexPoints   int      `json:"index_points"`
	Orphans       []string `json:"orphans,omitempty"`
	Missing       []string `json:"missing,omitempty"`
	Indexed       int      `json:"indexed,omitempty"` // rebuild only
	Removed       int      `json:"removed,omitempty"` // rebuild only
}

func (s *Service) indexAdmin() (IndexAdmin, error) {
	if s.Index == nil || s.Embedder == nil {
		return nil, errors.New("memory: index operations unavailable — no vector index/embedder configured")
	}
	admin, ok := s.Index.(IndexAdmin)
	if !ok {
		return nil, errors.New("memory: configured index does not support collection/list operations (rebuild unavailable)")
	}
	return admin, nil
}

func (s *Service) vaultSets() (approved map[string]*Record, pending int, err error) {
	all, err := s.Vault.List()
	if err != nil {
		return nil, 0, err
	}
	approved = map[string]*Record{}
	for _, r := range all {
		if r.Status == StatusApproved {
			approved[r.ID] = r
		} else {
			pending++
		}
	}
	return approved, pending, nil
}

// VerifyIndex compares the vault (truth) with the index (derived)
// without changing either. Admin only — it enumerates every
// profile's record ids.
func (s *Service) VerifyIndex(ctx context.Context, actor string, isAdmin bool) (*IndexReport, error) {
	if !isAdmin {
		s.audit(actor, "denied", "", "", "index_verify_nonadmin")
		return nil, fmt.Errorf("memory: index verification is a household-admin operation")
	}
	admin, err := s.indexAdmin()
	if err != nil {
		return nil, err
	}
	approved, pending, err := s.vaultSets()
	if err != nil {
		return nil, err
	}
	ids, err := admin.ListIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("memory: listing index points failed: %w", err)
	}
	rep := &IndexReport{VaultApproved: len(approved), VaultPending: pending, IndexPoints: len(ids)}
	inIndex := map[string]bool{}
	for _, id := range ids {
		inIndex[id] = true
		if _, ok := approved[id]; !ok {
			rep.Orphans = append(rep.Orphans, id)
		}
	}
	for id := range approved {
		if !inIndex[id] {
			rep.Missing = append(rep.Missing, id)
		}
	}
	sort.Strings(rep.Orphans)
	sort.Strings(rep.Missing)
	s.audit(actor, "index_verify", "", "", fmt.Sprintf("orphans=%d missing=%d", len(rep.Orphans), len(rep.Missing)))
	return rep, nil
}

// RebuildIndex re-embeds and upserts every approved vault record
// and deletes orphan points, so the derived index again mirrors
// the vault exactly. Pending records are never indexed. Admin
// only. A per-record failure is counted and reported, never
// hidden; the vault is untouched either way.
func (s *Service) RebuildIndex(ctx context.Context, actor string, isAdmin bool) (*IndexReport, error) {
	if !isAdmin {
		s.audit(actor, "denied", "", "", "index_rebuild_nonadmin")
		return nil, fmt.Errorf("memory: index rebuild is a household-admin operation")
	}
	admin, err := s.indexAdmin()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	approved, pending, err := s.vaultSets()
	if err != nil {
		return nil, err
	}
	rep := &IndexReport{VaultApproved: len(approved), VaultPending: pending}
	// Collection first, sized by a probe embedding of the first
	// approved record; with an empty vault there is nothing to size.
	ids := make([]string, 0, len(approved))
	for id := range approved {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var firstVec []float32
	if len(ids) > 0 {
		r := approved[ids[0]]
		vec, err := s.Embedder.Embed(ctx, r.Profile, r.Title+"\n"+r.Content)
		if err != nil {
			return nil, fmt.Errorf("memory: embedding probe for collection sizing failed: %w", err)
		}
		firstVec = vec
		if err := admin.EnsureCollection(ctx, len(vec)); err != nil {
			return nil, fmt.Errorf("memory: ensuring index collection failed: %w", err)
		}
	}
	var failures []string
	for i, id := range ids {
		r := approved[id]
		vec := firstVec
		if i > 0 {
			v, err := s.Embedder.Embed(ctx, r.Profile, r.Title+"\n"+r.Content)
			if err != nil {
				failures = append(failures, id)
				continue
			}
			vec = v
		}
		if err := s.Index.Upsert(ctx, r, vec); err != nil {
			failures = append(failures, id)
			continue
		}
		rep.Indexed++
	}
	existing, err := admin.ListIDs(ctx)
	if err != nil {
		return rep, fmt.Errorf("memory: rebuild indexed %d but listing points for orphan cleanup failed: %w", rep.Indexed, err)
	}
	for _, id := range existing {
		if _, ok := approved[id]; ok {
			continue
		}
		if err := s.Index.Delete(ctx, id); err != nil {
			failures = append(failures, id)
			continue
		}
		rep.Removed++
		rep.Orphans = append(rep.Orphans, id)
	}
	rep.IndexPoints = rep.Indexed
	rep.Missing = failures
	sort.Strings(rep.Orphans)
	sort.Strings(rep.Missing)
	s.audit(actor, "index_rebuild", "", "", fmt.Sprintf("indexed=%d removed=%d failed=%d", rep.Indexed, rep.Removed, len(failures)))
	if len(failures) > 0 {
		return rep, fmt.Errorf("memory: rebuild finished with %d failed records (named in the report)", len(failures))
	}
	return rep, nil
}

// --- export ------------------------------------------------------------------

// ExportBundle is everything a profile may see, as one document —
// the vault files remain the export of last resort; this is the
// API form for backup/migration tooling.
type ExportBundle struct {
	Profile string    `json:"profile"`
	Records []*Record `json:"records"`
}

func (s *Service) Export(profile string, isAdmin bool) (*ExportBundle, error) {
	recs, err := s.ListVisible(profile, isAdmin)
	if err != nil {
		return nil, err
	}
	if recs == nil {
		recs = []*Record{}
	}
	s.audit(profile, "export", "", profile, fmt.Sprintf("records=%d", len(recs)))
	return &ExportBundle{Profile: profile, Records: recs}, nil
}
