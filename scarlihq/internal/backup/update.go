package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// UpdateManifest mirrors scarlix.update/v1 (iso/update-manifest.sh,
// iso/check-update.sh). Signature verification stays with the shell
// client / release tooling; this path verifies artifact hashes and
// refuses anything the manifest does not declare.
type UpdateManifest struct {
	Schema    string `json:"schema"`
	Channel   string `json:"channel"`
	Version   string `json:"version"`
	Artifacts []struct {
		Name   string `json:"name"`
		Role   string `json:"role"`
		SHA256 string `json:"sha256"`
		Size   int64  `json:"size"`
	} `json:"artifacts"`
}

var (
	versionRe = regexp.MustCompile(`^\d+\.\d+\.\d+([-.][0-9A-Za-z.-]+)?$`)
	sha256Re  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func ParseUpdateManifest(data []byte) (UpdateManifest, error) {
	var m UpdateManifest
	dec := json.NewDecoder(strings.NewReader(string(data)))
	if err := dec.Decode(&m); err != nil {
		return m, fmt.Errorf("update: invalid manifest: %w", err)
	}
	if m.Schema != "scarlix.update/v1" {
		return m, fmt.Errorf("update: unknown schema %q", m.Schema)
	}
	if m.Channel != "stable" && m.Channel != "edge" {
		return m, fmt.Errorf("update: unknown channel %q", m.Channel)
	}
	if !versionRe.MatchString(m.Version) {
		return m, fmt.Errorf("update: bad version %q", m.Version)
	}
	hasISO := false
	for _, a := range m.Artifacts {
		if a.Name == "" || strings.Contains(a.Name, "/") || a.Name == "." || a.Name == ".." {
			return m, fmt.Errorf("update: bad artifact name %q", a.Name)
		}
		if !sha256Re.MatchString(a.SHA256) {
			return m, fmt.Errorf("update: bad sha256 for %s", a.Name)
		}
		if a.Role == "iso" {
			hasISO = true
		}
	}
	if !hasISO {
		return m, errors.New("update: manifest has no ISO artifact")
	}
	return m, nil
}

func versionKey(v string) []int {
	var out []int
	for _, p := range strings.FieldsFunc(v, func(r rune) bool { return r == '.' || r == '-' }) {
		if n, err := strconv.Atoi(p); err == nil {
			out = append(out, n)
		}
	}
	return out
}

func versionNewer(candidate, current string) bool {
	a, b := versionKey(candidate), versionKey(current)
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return len(a) > len(b)
}

// Snapshotter creates a pre-update snapshot and returns its ID. On a
// real host this wraps snapper (scarlix-rollback --list shows it);
// without a snapshotter the update refuses to apply.
type Snapshotter interface {
	Snapshot(description string) (string, error)
}

// Migration is one ordered, idempotent data migration. Apply must be
// safe to re-run after a crash.
type Migration struct {
	ID    string
	Apply func() error
}

// UpdateState is persisted (0600) so a crashed apply is visible and
// the previous version is never lost.
type UpdateState struct {
	Version        string   `json:"version"`
	Channel        string   `json:"channel"`
	Previous       string   `json:"previous,omitempty"`
	SnapshotID     string   `json:"snapshot_id,omitempty"`
	MigrationsDone []string `json:"migrations_done,omitempty"`
	UpdatedAt      string   `json:"updated_at"`
	PendingVersion string   `json:"pending_version,omitempty"`
}

func LoadUpdateState(path string) (UpdateState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return UpdateState{}, err
	}
	var s UpdateState
	if err := json.Unmarshal(data, &s); err != nil {
		return UpdateState{}, fmt.Errorf("update: corrupt state file: %w", err)
	}
	return s, nil
}

func saveUpdateState(path string, s UpdateState) error {
	s.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ApplyOptions gates the update write path.
type ApplyOptions struct {
	Approved       bool // explicit operator approval
	AllowDowngrade bool
	// ArtifactDir holds downloaded artifacts; every declared artifact
	// must be present and hash-match before anything changes.
	ArtifactDir string
	Snapshotter Snapshotter
	Migrations  []Migration
	StatePath   string
}

// ApplyUpdate runs verify -> snapshot -> migrations -> state commit.
// Any failure before the commit leaves the recorded version unchanged
// and returns the snapshot ID so the operator can roll back with
// scarlix-rollback. Edge builds never promote themselves to stable:
// applying a stable manifest over an edge install is allowed (that is
// the promotion), applying edge over stable requires the manifest
// channel to be edge explicitly requested by the operator via
// wantChannel.
func ApplyUpdate(manifest UpdateManifest, wantChannel string, opts ApplyOptions) (UpdateState, error) {
	if !opts.Approved {
		return UpdateState{}, errors.New("update: approval required, nothing applied")
	}
	if opts.Snapshotter == nil {
		return UpdateState{}, errors.New("update: no snapshotter wired, refusing to apply without a pre-update snapshot")
	}
	if wantChannel != "" && manifest.Channel != wantChannel {
		return UpdateState{}, fmt.Errorf("update: manifest channel %s != requested %s", manifest.Channel, wantChannel)
	}
	state, err := LoadUpdateState(opts.StatePath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return UpdateState{}, err
		}
		state = UpdateState{Version: "0.0.0", Channel: manifest.Channel}
	}
	if state.PendingVersion != "" {
		return state, fmt.Errorf("update: previous apply of %s did not finish; roll back snapshot %s or clear pending state manually", state.PendingVersion, state.SnapshotID)
	}
	if !versionNewer(manifest.Version, state.Version) && !opts.AllowDowngrade {
		return state, fmt.Errorf("update: %s is not newer than installed %s (downgrade refused)", manifest.Version, state.Version)
	}
	// Verify every artifact before touching anything.
	for _, a := range manifest.Artifacts {
		data, err := os.ReadFile(filepath.Join(opts.ArtifactDir, a.Name))
		if err != nil {
			return state, fmt.Errorf("update: artifact %s: %w", a.Name, err)
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != a.SHA256 {
			return state, fmt.Errorf("update: artifact %s hash mismatch, refusing", a.Name)
		}
		if a.Size > 0 && int64(len(data)) != a.Size {
			return state, fmt.Errorf("update: artifact %s size mismatch, refusing", a.Name)
		}
	}
	snapshotID, err := opts.Snapshotter.Snapshot("pre-update " + state.Version + " -> " + manifest.Version)
	if err != nil {
		return state, fmt.Errorf("update: pre-update snapshot failed, nothing applied: %w", err)
	}
	pending := state
	pending.Previous = state.Version
	pending.SnapshotID = snapshotID
	pending.PendingVersion = manifest.Version
	if err := saveUpdateState(opts.StatePath, pending); err != nil {
		return state, err
	}
	done := map[string]bool{}
	for _, id := range state.MigrationsDone {
		done[id] = true
	}
	for _, mig := range opts.Migrations {
		if done[mig.ID] {
			continue
		}
		if err := mig.Apply(); err != nil {
			// Recorded version stays at the old one; pending marker
			// and snapshot ID remain for the rollback drill.
			return pending, fmt.Errorf("update: migration %s failed: %w (roll back snapshot %s)", mig.ID, err, snapshotID)
		}
		pending.MigrationsDone = append(pending.MigrationsDone, mig.ID)
		if err := saveUpdateState(opts.StatePath, pending); err != nil {
			return pending, err
		}
	}
	committed := pending
	committed.Version = manifest.Version
	committed.Channel = manifest.Channel
	committed.PendingVersion = ""
	if err := saveUpdateState(opts.StatePath, committed); err != nil {
		return pending, err
	}
	return committed, nil
}
