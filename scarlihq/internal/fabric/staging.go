package fabric

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
)

// Artifact staging (v21.4 slice C): content-addressed delivery of model /
// artifact files to a node, transport-agnostic. The Source is whatever
// carries bytes (iroh-blobs later, HTTP today); staging owns the safety
// contract: manifest hash verification BEFORE activation, a hard quota,
// atomic swap into place, and cleanup of every partial state. Fail-closed:
// any mismatch leaves the previously active artifact untouched.

var (
	ErrStagingQuota    = errors.New("fabric: artifact exceeds staging quota")
	ErrStagingHash     = errors.New("fabric: staged file hash mismatch")
	ErrStagingManifest = errors.New("fabric: invalid artifact manifest")
)

// ArtifactFile is one file of an artifact manifest.
type ArtifactFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// ArtifactManifest declares an artifact: a closed file list with sizes and
// hashes. Nothing outside the manifest is ever activated.
type ArtifactManifest struct {
	ID    string         `json:"id"`
	Files []ArtifactFile `json:"files"`
}

// TotalBytes sums declared sizes.
func (m ArtifactManifest) TotalBytes() int64 {
	var total int64
	for _, f := range m.Files {
		total += f.Size
	}
	return total
}

// Validate checks the manifest shape fail-closed: safe ID, relative clean
// paths without traversal, no duplicates, positive sizes, lowercase hex
// sha256.
func (m ArtifactManifest) Validate() error {
	if !validArtifactID(m.ID) {
		return fmt.Errorf("%w: bad artifact id %q", ErrStagingManifest, m.ID)
	}
	if len(m.Files) == 0 {
		return fmt.Errorf("%w: no files", ErrStagingManifest)
	}
	seen := map[string]bool{}
	for _, f := range m.Files {
		clean := path.Clean(f.Path)
		if clean != f.Path || path.IsAbs(f.Path) || clean == "." ||
			strings.HasPrefix(clean, "../") || strings.Contains(f.Path, "\\") {
			return fmt.Errorf("%w: unsafe path %q", ErrStagingManifest, f.Path)
		}
		if seen[f.Path] {
			return fmt.Errorf("%w: duplicate path %q", ErrStagingManifest, f.Path)
		}
		seen[f.Path] = true
		if f.Size <= 0 {
			return fmt.Errorf("%w: non-positive size for %q", ErrStagingManifest, f.Path)
		}
		if len(f.SHA256) != 64 || strings.ToLower(f.SHA256) != f.SHA256 {
			return fmt.Errorf("%w: sha256 must be 64 lowercase hex for %q", ErrStagingManifest, f.Path)
		}
		if _, err := hex.DecodeString(f.SHA256); err != nil {
			return fmt.Errorf("%w: sha256 not hex for %q", ErrStagingManifest, f.Path)
		}
	}
	return nil
}

func validArtifactID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return !strings.HasPrefix(id, ".") && !strings.Contains(id, "..")
}

// ArtifactSource carries artifact bytes. Implementations must return
// exactly the manifest-declared content; staging verifies regardless.
type ArtifactSource interface {
	Open(ctx context.Context, artifactID, filePath string) (io.ReadCloser, error)
}

// Stager stages artifacts under Root/<id>, one staging operation at a time.
type Stager struct {
	Root     string
	MaxBytes int64 // hard quota per artifact; must be positive
	mu       sync.Mutex
}

// NewStager validates configuration fail-closed.
func NewStager(root string, maxBytes int64) (*Stager, error) {
	if strings.TrimSpace(root) == "" {
		return nil, fmt.Errorf("%w: staging root is required", ErrStagingManifest)
	}
	if maxBytes <= 0 {
		return nil, fmt.Errorf("%w: staging quota must be positive", ErrStagingQuota)
	}
	return &Stager{Root: root, MaxBytes: maxBytes}, nil
}

// Stage fetches, verifies and atomically activates an artifact. On any
// failure the staging directory is removed and a previously active
// artifact with the same ID is left untouched.
func (s *Stager) Stage(ctx context.Context, manifest ArtifactManifest, src ArtifactSource) error {
	if src == nil {
		return fmt.Errorf("%w: artifact source is required", ErrStagingManifest)
	}
	if err := manifest.Validate(); err != nil {
		return err
	}
	if manifest.TotalBytes() > s.MaxBytes {
		return fmt.Errorf("%w: %d bytes over quota %d", ErrStagingQuota, manifest.TotalBytes(), s.MaxBytes)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(s.Root, 0o750); err != nil {
		return err
	}
	stagingDir := filepath.Join(s.Root, ".staging-"+manifest.ID)
	_ = os.RemoveAll(stagingDir)
	if err := os.MkdirAll(stagingDir, 0o750); err != nil {
		return err
	}
	cleanup := func(err error) error {
		_ = os.RemoveAll(stagingDir)
		return err
	}
	for _, f := range manifest.Files {
		if err := s.stageFile(ctx, stagingDir, manifest.ID, f, src); err != nil {
			return cleanup(err)
		}
	}
	// Atomic swap: move any previous artifact aside, rename staging into
	// place, then drop the old copy. A crash between renames leaves either
	// the old or the new artifact, never a half-written one.
	activeDir := filepath.Join(s.Root, manifest.ID)
	oldDir := filepath.Join(s.Root, ".old-"+manifest.ID)
	_ = os.RemoveAll(oldDir)
	hadOld := false
	if _, err := os.Stat(activeDir); err == nil {
		if err := os.Rename(activeDir, oldDir); err != nil {
			return cleanup(err)
		}
		hadOld = true
	}
	if err := os.Rename(stagingDir, activeDir); err != nil {
		if hadOld {
			_ = os.Rename(oldDir, activeDir)
		}
		return cleanup(err)
	}
	_ = os.RemoveAll(oldDir)
	return nil
}

func (s *Stager) stageFile(ctx context.Context, stagingDir, artifactID string, f ArtifactFile, src ArtifactSource) error {
	rc, err := src.Open(ctx, artifactID, f.Path)
	if err != nil {
		return err
	}
	defer rc.Close()
	dst := filepath.Join(stagingDir, filepath.FromSlash(f.Path))
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	hash := sha256.New()
	// Read at most declared size + 1: an oversized stream is a mismatch,
	// never a quota bypass.
	written, copyErr := io.Copy(io.MultiWriter(out, hash), io.LimitReader(rc, f.Size+1))
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if written != f.Size {
		return fmt.Errorf("%w: %q size %d, manifest %d", ErrStagingHash, f.Path, written, f.Size)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != f.SHA256 {
		return fmt.Errorf("%w: %q sha256 %s, manifest %s", ErrStagingHash, f.Path, got, f.SHA256)
	}
	return nil
}

// Remove deletes an activated artifact and any staging residue. Unknown or
// unsafe IDs are refused.
func (s *Stager) Remove(artifactID string) error {
	if !validArtifactID(artifactID) {
		return fmt.Errorf("%w: bad artifact id %q", ErrStagingManifest, artifactID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, dir := range []string{artifactID, ".staging-" + artifactID, ".old-" + artifactID} {
		if err := os.RemoveAll(filepath.Join(s.Root, dir)); err != nil {
			return err
		}
	}
	return nil
}

// ActivePath returns where an activated artifact lives.
func (s *Stager) ActivePath(artifactID string) string {
	return filepath.Join(s.Root, artifactID)
}
