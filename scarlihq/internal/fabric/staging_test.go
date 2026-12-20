package fabric

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type memSource map[string]string

func (m memSource) Open(_ context.Context, _, filePath string) (io.ReadCloser, error) {
	content, ok := m[filePath]
	if !ok {
		return nil, errors.New("not found")
	}
	return io.NopCloser(strings.NewReader(content)), nil
}

func manifestFor(id string, files map[string]string) ArtifactManifest {
	m := ArtifactManifest{ID: id}
	for p, c := range files {
		sum := sha256.Sum256([]byte(c))
		m.Files = append(m.Files, ArtifactFile{Path: p, Size: int64(len(c)), SHA256: hex.EncodeToString(sum[:])})
	}
	return m
}

func TestStageActivatesVerifiedArtifact(t *testing.T) {
	root := t.TempDir()
	stager, err := NewStager(root, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"model.gguf": "weights", "cfg/config.json": "{}"}
	if err := stager.Stage(context.Background(), manifestFor("qwen-14b", files), memSource(files)); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, "qwen-14b", "model.gguf"))
	if err != nil || string(got) != "weights" {
		t.Fatalf("active artifact = %q, %v", got, err)
	}
	// Re-stage replaces atomically.
	files2 := map[string]string{"model.gguf": "weights-v2"}
	if err := stager.Stage(context.Background(), manifestFor("qwen-14b", files2), memSource(files2)); err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(filepath.Join(root, "qwen-14b", "model.gguf"))
	if string(got) != "weights-v2" {
		t.Fatalf("after swap = %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, ".staging-qwen-14b")); !os.IsNotExist(err) {
		t.Fatal("staging residue left behind")
	}
}

func TestStageHashMismatchKeepsPrevious(t *testing.T) {
	root := t.TempDir()
	stager, _ := NewStager(root, 1<<20)
	good := map[string]string{"model.gguf": "good"}
	if err := stager.Stage(context.Background(), manifestFor("m", good), memSource(good)); err != nil {
		t.Fatal(err)
	}
	bad := manifestFor("m", map[string]string{"model.gguf": "evil"})
	err := stager.Stage(context.Background(), bad, memSource(map[string]string{"model.gguf": "good"}))
	if !errors.Is(err, ErrStagingHash) {
		t.Fatalf("err = %v, want ErrStagingHash", err)
	}
	got, _ := os.ReadFile(filepath.Join(root, "m", "model.gguf"))
	if string(got) != "good" {
		t.Fatalf("previous artifact clobbered: %q", got)
	}
}

func TestStageQuotaAndManifestRefusals(t *testing.T) {
	stager, _ := NewStager(t.TempDir(), 4)
	files := map[string]string{"big.bin": "12345"}
	if err := stager.Stage(context.Background(), manifestFor("m", files), memSource(files)); !errors.Is(err, ErrStagingQuota) {
		t.Fatalf("quota err = %v", err)
	}
	for name, m := range map[string]ArtifactManifest{
		"traversal": {ID: "m", Files: []ArtifactFile{{Path: "../x", Size: 1, SHA256: strings.Repeat("a", 64)}}},
		"absolute":  {ID: "m", Files: []ArtifactFile{{Path: "/x", Size: 1, SHA256: strings.Repeat("a", 64)}}},
		"bad id":    {ID: "../m", Files: []ArtifactFile{{Path: "x", Size: 1, SHA256: strings.Repeat("a", 64)}}},
		"bad hash":  {ID: "m", Files: []ArtifactFile{{Path: "x", Size: 1, SHA256: "zz"}}},
		"empty":     {ID: "m"},
	} {
		if err := stager.Stage(context.Background(), m, memSource{}); !errors.Is(err, ErrStagingManifest) {
			t.Fatalf("%s: err = %v, want ErrStagingManifest", name, err)
		}
	}
	if _, err := NewStager("", 1); err == nil {
		t.Fatal("empty root accepted")
	}
	if _, err := NewStager(t.TempDir(), 0); err == nil {
		t.Fatal("zero quota accepted")
	}
}
