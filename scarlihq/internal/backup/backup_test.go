package backup

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func fixture(t *testing.T) ([]Component, map[string]string) {
	t.Helper()
	base := t.TempDir()
	roots := map[string]string{}
	for _, name := range []string{"config", "vault", "memory"} {
		roots[name] = filepath.Join(base, name)
		if err := os.MkdirAll(roots[name], 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeTree(t, roots["config"], map[string]string{"scarlix.env": "MODE=ai\n"})
	writeTree(t, roots["vault"], map[string]string{"notes/secret.md": "heslo-nie-je-tu\n"})
	writeTree(t, roots["memory"], map[string]string{"records/a.md": "záznam\n", "records/b.md": strings.Repeat("x", 200_000)})
	return []Component{
		{Name: "config", Root: roots["config"]},
		{Name: "vault", Root: roots["vault"]},
		{Name: "memory", Root: roots["memory"]},
	}, roots
}

const testPass = "spravna-heslova-fraza"

func TestBackupRestoreRoundTripDrill(t *testing.T) {
	components, _ := fixture(t)
	var buf bytes.Buffer
	header, err := Create(&buf, components, testPass)
	if err != nil {
		t.Fatal(err)
	}
	if len(header.Files) != 4 {
		t.Fatalf("files = %d, want 4", len(header.Files))
	}
	if bytes.Contains(buf.Bytes(), []byte("heslo-nie-je-tu")) {
		t.Fatal("plaintext leaked into backup")
	}
	// Dry-run verifies without writing.
	targets := map[string]string{}
	base := t.TempDir()
	for _, name := range []string{"config", "vault", "memory"} {
		targets[name] = filepath.Join(base, name)
	}
	if _, err := Restore(bytes.NewReader(buf.Bytes()), targets, testPass, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(targets["vault"], "notes/secret.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("dry-run wrote files")
	}
	// Approved restore onto a clean target: data survives the drill.
	if _, err := Restore(bytes.NewReader(buf.Bytes()), targets, testPass, RestoreOptions{Approved: true}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(targets["vault"], "notes/secret.md"))
	if err != nil || string(data) != "heslo-nie-je-tu\n" {
		t.Fatalf("restored vault = %q, %v", data, err)
	}
	big, err := os.ReadFile(filepath.Join(targets["memory"], "records/b.md"))
	if err != nil || len(big) != 200_000 {
		t.Fatalf("restored big file len = %d, %v", len(big), err)
	}
	// Non-empty target without force refuses.
	if _, err := Restore(bytes.NewReader(buf.Bytes()), targets, testPass, RestoreOptions{Approved: true}); err == nil {
		t.Fatal("restore over non-empty target must refuse without force")
	}
}

func TestBackupRefusals(t *testing.T) {
	components, roots := fixture(t)
	if _, err := Create(&bytes.Buffer{}, components, "short"); err == nil {
		t.Fatal("short passphrase must refuse")
	}
	var buf bytes.Buffer
	if _, err := Create(&buf, components, testPass); err != nil {
		t.Fatal(err)
	}
	targets := map[string]string{"config": t.TempDir(), "vault": t.TempDir(), "memory": t.TempDir()}
	if _, err := Restore(bytes.NewReader(buf.Bytes()), targets, "zla-heslova-fraza-123", RestoreOptions{Approved: true}); err == nil {
		t.Fatal("wrong passphrase must fail")
	}
	tampered := append([]byte(nil), buf.Bytes()...)
	tampered[len(tampered)-10] ^= 0xff
	if _, err := Restore(bytes.NewReader(tampered), targets, testPass, RestoreOptions{Approved: true}); err == nil {
		t.Fatal("tampered backup must fail")
	}
	// Symlink in a component refuses the whole backup.
	if err := os.Symlink("/etc/passwd", filepath.Join(roots["config"], "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(&bytes.Buffer{}, components, testPass); err == nil {
		t.Fatal("symlink must refuse backup")
	}
	if _, err := Inspect(bytes.NewReader([]byte(`{"schema":"other/v9"}` + "\n"))); err == nil {
		t.Fatal("unknown schema must refuse")
	}
}

func TestPruneRotation(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{
		"scarlix-backup-20261220T000000Z.bak",
		"scarlix-backup-20261221T000000Z.bak",
		"scarlix-backup-20261222T000000Z.bak",
		"unrelated.txt",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := Prune(dir, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || removed[0] != "scarlix-backup-20261220T000000Z.bak" {
		t.Fatalf("removed = %v", removed)
	}
	if _, err := os.Stat(filepath.Join(dir, "unrelated.txt")); err != nil {
		t.Fatal("prune touched unrelated file")
	}
	if _, err := Prune(dir, 0); err == nil {
		t.Fatal("keep=0 must refuse")
	}
}

type fakeSnapshotter struct{ id string }

func (f fakeSnapshotter) Snapshot(string) (string, error) { return f.id, nil }

func updateFixture(t *testing.T) (UpdateManifest, string, string) {
	t.Helper()
	dir := t.TempDir()
	iso := []byte("fake-iso-bytes")
	if err := os.WriteFile(filepath.Join(dir, "scarlixos.iso"), iso, 0o644); err != nil {
		t.Fatal(err)
	}
	manifestJSON := `{"schema":"scarlix.update/v1","channel":"stable","version":"21.7.0","artifacts":[{"name":"scarlixos.iso","role":"iso","sha256":"` +
		sha256Hex(iso) + `","size":14}]}`
	m, err := ParseUpdateManifest([]byte(manifestJSON))
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(dir, "update-state.json")
	if err := saveUpdateState(statePath, UpdateState{Version: "21.6.0", Channel: "edge"}); err != nil {
		t.Fatal(err)
	}
	return m, dir, statePath
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestUpdateApplyAndFailureDrill(t *testing.T) {
	m, dir, statePath := updateFixture(t)
	// No approval, no snapshotter: refuse.
	if _, err := ApplyUpdate(m, "stable", ApplyOptions{ArtifactDir: dir, StatePath: statePath}); err == nil {
		t.Fatal("unapproved apply must refuse")
	}
	if _, err := ApplyUpdate(m, "stable", ApplyOptions{Approved: true, ArtifactDir: dir, StatePath: statePath}); err == nil {
		t.Fatal("apply without snapshotter must refuse")
	}
	// Failing migration: version stays, pending + snapshot recorded.
	_, err := ApplyUpdate(m, "stable", ApplyOptions{
		Approved: true, ArtifactDir: dir, StatePath: statePath,
		Snapshotter: fakeSnapshotter{id: "42"},
		Migrations: []Migration{
			{ID: "m1", Apply: func() error { return nil }},
			{ID: "m2", Apply: func() error { return errors.New("boom") }},
		},
	})
	if err == nil || !strings.Contains(err.Error(), "roll back snapshot 42") {
		t.Fatalf("migration failure = %v", err)
	}
	state, err := LoadUpdateState(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if state.Version != "21.6.0" || state.PendingVersion != "21.7.0" || state.SnapshotID != "42" {
		t.Fatalf("state after failure = %+v", state)
	}
	// A second apply refuses while pending (operator rolls back first).
	if _, err := ApplyUpdate(m, "stable", ApplyOptions{
		Approved: true, ArtifactDir: dir, StatePath: statePath,
		Snapshotter: fakeSnapshotter{id: "43"},
	}); err == nil {
		t.Fatal("apply with pending state must refuse")
	}
}

func TestUpdateApplySuccessAndDowngradeRefusal(t *testing.T) {
	m, dir, statePath := updateFixture(t)
	ran := 0
	state, err := ApplyUpdate(m, "stable", ApplyOptions{
		Approved: true, ArtifactDir: dir, StatePath: statePath,
		Snapshotter: fakeSnapshotter{id: "7"},
		Migrations:  []Migration{{ID: "m1", Apply: func() error { ran++; return nil }}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if state.Version != "21.7.0" || state.Channel != "stable" || state.Previous != "21.6.0" || ran != 1 {
		t.Fatalf("state = %+v ran=%d", state, ran)
	}
	// Same version again is a downgrade/no-op: refused.
	if _, err := ApplyUpdate(m, "stable", ApplyOptions{
		Approved: true, ArtifactDir: dir, StatePath: statePath,
		Snapshotter: fakeSnapshotter{id: "8"},
	}); err == nil {
		t.Fatal("re-applying same version must refuse")
	}
	// Tampered artifact refuses before snapshot.
	if err := os.WriteFile(filepath.Join(dir, "scarlixos.iso"), []byte("tampered-iso!!"), 0o644); err != nil {
		t.Fatal(err)
	}
	m2 := m
	m2.Version = "21.7.1"
	if _, err := ApplyUpdate(m2, "stable", ApplyOptions{
		Approved: true, ArtifactDir: dir, StatePath: statePath,
		Snapshotter: fakeSnapshotter{id: "9"},
	}); err == nil {
		t.Fatal("tampered artifact must refuse")
	}
	if _, err := ParseUpdateManifest([]byte(`{"schema":"scarlix.update/v1","channel":"beta","version":"1.0.0","artifacts":[]}`)); err == nil {
		t.Fatal("unknown channel must refuse")
	}
}
