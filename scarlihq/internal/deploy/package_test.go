package deploy

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testPackage() Package {
	return Package{
		Schema: PackageSchema, ID: "notes", Version: "1.2.3", Category: "notes",
		Description: "Family notes", Publisher: "scarlix",
		Definition: Definition{
			ID: "notes", Name: "Notes",
			Image:       "example/notes@sha256:" + strings.Repeat("a", 64),
			Ports:       []int{8080},
			Volumes:     []string{"notes-data"},
			Permissions: []string{"network.lan"},
			HealthPath:  "/health",
		},
		Backup:   BackupDecl{Volumes: []string{"notes-data"}, Note: "volume snapshot"},
		Licences: []Licence{{Name: "Example Notes", SPDX: "MIT"}},
	}
}

func signForTest(t *testing.T, p Package) (Package, map[string]ed25519.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := SignPackage(p, "test-key", priv)
	if err != nil {
		t.Fatal(err)
	}
	return signed, map[string]ed25519.PublicKey{"test-key": pub}
}

func TestPackageSignVerify(t *testing.T) {
	signed, trusted := signForTest(t, testPackage())
	if err := signed.Verify(trusted); err != nil {
		t.Fatalf("valid signed package refused: %v", err)
	}
	// Unsigned refused.
	unsigned := testPackage()
	if err := unsigned.Verify(trusted); !errors.Is(err, ErrSignature) {
		t.Fatalf("unsigned: want ErrSignature, got %v", err)
	}
	// Tampered after signing refused.
	tampered := signed
	tampered.Definition.Ports = []int{9999}
	if err := tampered.Verify(trusted); !errors.Is(err, ErrSignature) {
		t.Fatalf("tampered: want ErrSignature, got %v", err)
	}
	// Unknown signer refused.
	other, _ := signForTest(t, testPackage())
	other.SignerKeyID = "attacker"
	if err := other.Verify(trusted); !errors.Is(err, ErrSignature) {
		t.Fatalf("unknown signer: want ErrSignature, got %v", err)
	}
	// Shape rejections.
	for name, mut := range map[string]func(*Package){
		"bad schema":      func(p *Package) { p.Schema = "scarlix.package/v9" },
		"id mismatch":     func(p *Package) { p.ID = "other" },
		"bad version":     func(p *Package) { p.Version = "latest" },
		"no licence":      func(p *Package) { p.Licences = nil },
		"backup outside":  func(p *Package) { p.Backup.Volumes = []string{"host-data"} },
		"self dependency": func(p *Package) { p.Dependencies = []string{"notes"} },
		"privileged def":  func(p *Package) { p.Definition.Privileged = true },
	} {
		p := testPackage()
		mut(&p)
		if err := p.Validate(); err == nil {
			t.Fatalf("%s: expected rejection", name)
		}
	}
}

func TestLoadCatalogue(t *testing.T) {
	dir := t.TempDir()
	signed, trusted := signForTest(t, testPackage())
	raw, _ := json.Marshal(signed)
	if err := os.WriteFile(filepath.Join(dir, "notes.package.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	pkgs, defs, err := LoadCatalogue(dir, trusted)
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 1 || defs["notes"].Version != "1.2.3" {
		t.Fatalf("catalogue = %+v defs=%+v", pkgs, defs)
	}
	// No trusted keys: refused outright.
	if _, _, err := LoadCatalogue(dir, nil); !errors.Is(err, ErrSignature) {
		t.Fatalf("no trusted keys: want ErrSignature, got %v", err)
	}
	// One tampered package fails the whole load.
	bad := signed
	bad.Version = "9.9.9"
	raw, _ = json.Marshal(bad)
	if err := os.WriteFile(filepath.Join(dir, "bad.package.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadCatalogue(dir, trusted); err == nil {
		t.Fatal("tampered package in catalogue must fail the load")
	}
	// Trusted-keys file round-trip.
	keys := map[string]string{"test-key": base64.StdEncoding.EncodeToString(trusted["test-key"])}
	raw, _ = json.Marshal(keys)
	kpath := filepath.Join(dir, "keys.json")
	if err := os.WriteFile(kpath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadTrustedKeys(kpath)
	if err != nil || len(loaded) != 1 {
		t.Fatalf("LoadTrustedKeys = %v, %v", loaded, err)
	}
}

type recordingExecutor struct{ images []string }

func (e *recordingExecutor) Execute(_ context.Context, def Definition, _ Operation) error {
	e.images = append(e.images, def.Image)
	return nil
}

func TestUpdateRecordsPreviousAndRollback(t *testing.T) {
	dir := t.TempDir()
	img := func(c string) string { return "example/notes@sha256:" + strings.Repeat(c, 64) }
	exec := &recordingExecutor{}
	svc := &Service{
		Definitions: map[string]Definition{
			"notes": {ID: "notes", Name: "Notes", Image: img("a"), Version: "1.0.0"},
		},
		StatePath: filepath.Join(dir, "state.json"),
		Executor:  exec,
	}
	decide := func(op Operation) {
		t.Helper()
		p, err := svc.Propose("op", "notes", op, "")
		if err != nil {
			t.Fatalf("propose %s: %v", op, err)
		}
		if _, err := svc.Decide(context.Background(), "admin", true, p.ID, true); err != nil {
			t.Fatalf("decide %s: %v", op, err)
		}
	}
	// Rollback before any update is refused.
	if _, err := svc.Propose("op", "notes", OpRollback, ""); !errors.Is(err, ErrState) {
		t.Fatalf("rollback uninstalled: want ErrState, got %v", err)
	}
	decide(OpInstall)
	// New catalogue version arrives; update records the previous.
	svc.Definitions["notes"] = Definition{ID: "notes", Name: "Notes", Image: img("b"), Version: "2.0.0"}
	decide(OpUpdate)
	inst, err := svc.InstalledServices()
	if err != nil || len(inst) != 1 || inst[0].Version != "2.0.0" || inst[0].PreviousVersion != "1.0.0" {
		t.Fatalf("after update: %+v, %v", inst, err)
	}
	decide(OpRollback)
	inst, _ = svc.InstalledServices()
	if inst[0].Version != "1.0.0" || inst[0].Image != img("a") {
		t.Fatalf("after rollback: %+v", inst)
	}
	if exec.images[len(exec.images)-1] != img("a") {
		t.Fatalf("executor rollback target = %v, want previous image", exec.images)
	}
}
