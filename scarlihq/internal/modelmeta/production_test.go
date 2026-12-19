// Package modelmeta tests — v21.2 slice B: provenance/inventory
// schema, production eligibility, per-file verification statuses,
// and the production gate (verified only with recorded,
// fingerprint-bound byte verification).
package modelmeta

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// productionManifest builds a production-eligible manifest over dir
// with two declared files; returns manifest + file contents.
func productionManifest(t *testing.T, dir string) *Manifest {
	t.Helper()
	weights := strings.Repeat("w", 4096)
	config := `{"architectures":["Qwen3ForCausalLM"]}`
	for name, content := range map[string]string{
		"model.safetensors": weights,
		"config.json":       config,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sum := func(s string) string {
		h := sha256.Sum256([]byte(s))
		return hex.EncodeToString(h[:])
	}
	m := validManifestFor("qwen3-14b-awq", dir, strings.Repeat("b", 64))
	m.Revision = "0123456789abcdef0123456789abcdef01234567"
	m.Source.Kind = "huggingface"
	m.Source.Repo = "Qwen/Qwen3-14B-AWQ"
	m.License = "Apache-2.0"
	m.Files = []ManifestFile{
		{Path: "model.safetensors", SizeBytes: int64(len(weights)), SHA256: sum(weights)},
		{Path: "config.json", SizeBytes: int64(len(config)), SHA256: sum(config)},
	}
	m.Resources.VRAMBytes = 12 << 30
	return m
}

func TestProductionReasons(t *testing.T) {
	dir := t.TempDir()
	m := productionManifest(t, dir)
	if reasons := ProductionReasons(m); len(reasons) != 0 {
		t.Fatalf("production manifest ineligible: %v", reasons)
	}
	if got := m.SourceString(); got != "hf:Qwen/Qwen3-14B-AWQ" {
		t.Errorf("SourceString=%q", got)
	}

	// Each missing production field is a named refusal.
	for name, mutate := range map[string]func(*Manifest){
		"no source":    func(m *Manifest) { m.Source.Kind, m.Source.Repo = "", "" },
		"no license":   func(m *Manifest) { m.License = "" },
		"no files":     func(m *Manifest) { m.Files = nil },
		"no resources": func(m *Manifest) { m.Resources.VRAMBytes = 0 },
		"no path":      func(m *Manifest) { m.Storage.ModelPath = "" },
	} {
		cp := *m
		mutate(&cp)
		if reasons := ProductionReasons(&cp); len(reasons) == 0 {
			t.Errorf("%s: ProductionReasons empty, want refusal", name)
		}
	}
}

func TestValidateManifest_ProductionShape(t *testing.T) {
	dir := t.TempDir()
	base := productionManifest(t, dir)
	for name, mutate := range map[string]func(*Manifest){
		"http url source": func(m *Manifest) {
			m.Source.Kind, m.Source.Repo, m.Source.URL = "url", "", "http://example.com/model"
		},
		"unknown source kind": func(m *Manifest) { m.Source.Kind = "torrent" },
		"escaping file path":  func(m *Manifest) { m.Files[0].Path = "../escape.safetensors" },
		"absolute file path":  func(m *Manifest) { m.Files[0].Path = "/etc/passwd" },
		"duplicate file":      func(m *Manifest) { m.Files[1].Path = m.Files[0].Path },
		"zero file size":      func(m *Manifest) { m.Files[0].SizeBytes = 0 },
		"bad file hash":       func(m *Manifest) { m.Files[0].SHA256 = "xyz" },
	} {
		cp := *base
		cp.Files = append([]ManifestFile(nil), base.Files...)
		mutate(&cp)
		if reasons := ValidateManifest(&cp); len(reasons) == 0 {
			t.Errorf("%s: ValidateManifest empty, want refusal", name)
		}
	}
	// Metadata-only manifest (no slice-B fields) stays schema-valid:
	// production eligibility is the stricter gate, not the schema.
	meta := validManifestFor("meta-only", dir, strings.Repeat("c", 64))
	if reasons := ValidateManifest(meta); len(reasons) != 0 {
		t.Errorf("metadata-only manifest invalid: %v", reasons)
	}
	if reasons := ProductionReasons(meta); len(reasons) == 0 {
		t.Error("metadata-only manifest must not be production-eligible")
	}
}

func TestVerifyFiles_Statuses(t *testing.T) {
	dir := t.TempDir()
	m := productionManifest(t, dir)

	rec := VerifyManifestArtifacts(m, []string{dir})
	if !rec.AllVerified || len(rec.Files) != 2 {
		t.Fatalf("AllVerified=%v files=%+v", rec.AllVerified, rec.Files)
	}
	for _, fv := range rec.Files {
		if fv.Status != "verified" || fv.ComputedSHA256 != fv.DeclaredSHA256 {
			t.Errorf("file %s status=%s", fv.Path, fv.Status)
		}
	}
	if gate := EvaluateGate(m, &rec, true); !gate.Verified() {
		t.Fatalf("gate=%+v, want verified", gate)
	}

	// Missing file.
	if err := os.Remove(filepath.Join(dir, "config.json")); err != nil {
		t.Fatal(err)
	}
	rec = VerifyManifestArtifacts(m, []string{dir})
	if rec.AllVerified {
		t.Fatal("missing file verified")
	}
	if gate := EvaluateGate(m, &rec, true); gate.Status != StatusMissing {
		t.Errorf("gate status=%s, want missing (%s)", gate.Status, gate.Reason)
	}

	// Same-size corruption -> hash mismatch.
	p := filepath.Join(dir, "model.safetensors")
	data, _ := os.ReadFile(p)
	data[0] = 'x'
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	// restore config so mismatch is the only failure
	_ = os.WriteFile(filepath.Join(dir, "config.json"),
		[]byte(`{"architectures":["Qwen3ForCausalLM"]}`), 0o644)
	rec = VerifyManifestArtifacts(m, []string{dir})
	if gate := EvaluateGate(m, &rec, true); gate.Status != StatusMismatch {
		t.Errorf("gate status=%s, want mismatch (%s)", gate.Status, gate.Reason)
	}

	// Size mismatch is caught without hashing.
	if err := os.WriteFile(p, []byte("short"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec = VerifyManifestArtifacts(m, []string{dir})
	for _, fv := range rec.Files {
		if fv.Path == "model.safetensors" && (fv.Status != "mismatch" || fv.ComputedSHA256 != "") {
			t.Errorf("size mismatch record=%+v, want mismatch without computed hash", fv)
		}
	}
}

func TestVerifyFiles_LargeStreaming(t *testing.T) {
	dir := t.TempDir()
	// 8 MiB deterministic content: hashing streams (digestFile uses
	// io.Copy), memory stays bounded regardless of checkpoint size.
	content := strings.Repeat("0123456789abcdef", 512*1024)
	p := filepath.Join(dir, "big.gguf")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256([]byte(content))
	m := productionManifest(t, dir)
	m.Files = []ManifestFile{{Path: "big.gguf", SizeBytes: int64(len(content)), SHA256: hex.EncodeToString(h[:])}}
	rec := VerifyManifestArtifacts(m, []string{dir})
	if !rec.AllVerified {
		t.Fatalf("large file not verified: %+v", rec.Files)
	}
}

func TestEvaluateGate_UnverifiedAndStale(t *testing.T) {
	dir := t.TempDir()
	m := productionManifest(t, dir)

	if gate := EvaluateGate(m, nil, false); gate.Status != StatusUnverified {
		t.Errorf("no record: status=%s, want unverified", gate.Status)
	}
	if gate := EvaluateGate(nil, nil, false); gate.Status != StatusNone {
		t.Errorf("no manifest: status=%s, want none", gate.Status)
	}
	rec := VerifyManifestArtifacts(m, []string{dir})
	// Manifest edited after verification -> fingerprint voids record.
	m2 := *m
	m2.License = "MIT"
	if gate := EvaluateGate(&m2, &rec, true); gate.Status != StatusUnverified {
		t.Errorf("stale record: status=%s, want unverified (%s)", gate.Status, gate.Reason)
	}
	// Not production-eligible -> invalid even with a matching record.
	m3 := *m
	m3.Files = nil
	rec3 := VerifyManifestArtifacts(&m3, []string{dir})
	if gate := EvaluateGate(&m3, &rec3, true); gate.Status != StatusInvalid {
		t.Errorf("ineligible: status=%s, want invalid (%s)", gate.Status, gate.Reason)
	}
}
