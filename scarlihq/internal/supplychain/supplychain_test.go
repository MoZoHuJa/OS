package supplychain

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoZoHuJa/OS/scarlihq/internal/authlimit"
	"github.com/MoZoHuJa/OS/scarlihq/internal/deploy"
)

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestScanTreeCleanAndDocsMayNameTheBan(t *testing.T) {
	root := t.TempDir()
	write(t, root, "docs/LICENSES.md", "Umbrel and Olares are banned.\n")
	write(t, root, "docker-compose.yml", "services:\n  app:\n    image: example/app@sha256:abc\n")
	write(t, root, "main.go", "package main\n")
	findings, err := ScanTree(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 {
		t.Fatalf("clean tree must pass, got %+v", findings)
	}
}

func TestScanTreeFindsEveryP0(t *testing.T) {
	root := t.TempDir()
	write(t, root, "compose.yml", "services:\n  a:\n    privileged: true\n    network_mode: host\n    volumes:\n      - /var/run/docker.sock:/var/run/docker.sock\n")
	write(t, root, "vendor.go", "package x // copied from umbrel\n")
	write(t, root, "key.go", "package x\nconst k = \"-----BEGIN PRIVATE KEY-----\n"+
		strings.Repeat("A", 64)+"\n\"\n")
	findings, err := ScanTree(root)
	if err != nil {
		t.Fatal(err)
	}
	rules := map[string]bool{}
	for _, f := range findings {
		if f.Severity != "P0" {
			t.Fatalf("finding must be P0: %+v", f)
		}
		rules[f.Rule] = true
	}
	for _, want := range []string{"privileged-container", "host-network", "docker-sock", "forbidden-component", "private-key"} {
		if !rules[want] {
			t.Fatalf("missing rule %s in %+v", want, findings)
		}
	}
}

func TestValidateSBOM(t *testing.T) {
	good := []byte(`{"bomFormat":"CycloneDX","specVersion":"1.5","components":[
		{"name":"linux","version":"6.12","licenses":[{"license":{"name":"GPL-2.0-only"}}]},
		{"name":"hyprland","version":"0.45","licenses":[{"license":{"name":"BSD-3-Clause"}}]}]}`)
	findings, err := ValidateSBOM(good)
	if err != nil || len(findings) != 0 {
		t.Fatalf("good SBOM must pass: %v %+v", err, findings)
	}
	bad := []byte(`{"bomFormat":"CycloneDX","specVersion":"1.5","components":[
		{"name":"mystery","version":"1","licenses":[{"license":{"name":"NOASSERTION"}}]},
		{"name":"umbrel-app","version":"1","licenses":[{"license":{"name":"MIT"}}]},
		{"name":"noversion","licenses":[{"license":{"name":"MIT"}}]}]}`)
	findings, err = ValidateSBOM(bad)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 3 {
		t.Fatalf("want 3 findings, got %+v", findings)
	}
	if _, err := ValidateSBOM([]byte("{")); err == nil {
		t.Fatal("invalid JSON must error")
	}
	empty, _ := ValidateSBOM([]byte(`{"bomFormat":"CycloneDX","components":[]}`))
	if len(empty) != 1 {
		t.Fatalf("empty SBOM must be refused: %+v", empty)
	}
}

func TestGoModules(t *testing.T) {
	mods := GoModules([]byte("module x\n\ngo 1.23\n\nrequire (\n\tgithub.com/gorilla/websocket v1.5.3\n\tgopkg.in/yaml.v3 v3.0.1\n)\n"))
	if len(mods) != 2 || mods[0] != "github.com/gorilla/websocket v1.5.3" {
		t.Fatalf("unexpected modules: %v", mods)
	}
}

// Penetration-style checks against live surfaces, in-process:
// auth rate limiting and deploy definition validation must refuse
// the attacks the threat model names.
func TestPentestAuthLimiterBlocksBruteForce(t *testing.T) {
	now := time.Now()
	limiter := authlimit.NewCustom(3, time.Minute, time.Minute, func() time.Time { return now })
	for i := 0; i < 3; i++ {
		limiter.Fail("203.0.113.7:1234")
	}
	if ok, _ := limiter.Allow("203.0.113.7:9999"); ok {
		t.Fatal("brute-forcing IP must be blocked across ports")
	}
	if ok, _ := limiter.Allow("198.51.100.2:1234"); !ok {
		t.Fatal("unrelated IP must stay allowed")
	}
}

func TestPentestDeployDefinitionRefusesEscapes(t *testing.T) {
	base := deploy.Definition{
		ID: "notes", Name: "Notes", Version: "1.0.0",
		Image: "example/notes@sha256:" + strings.Repeat("a", 64),
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("valid definition refused: %v", err)
	}
	for name, mutate := range map[string]func(*deploy.Definition){
		"privileged":   func(d *deploy.Definition) { d.Privileged = true },
		"host network": func(d *deploy.Definition) { d.HostNetwork = true },
		"docker sock":  func(d *deploy.Definition) { d.Volumes = []string{"/var/run/docker.sock:/run/docker.sock"} },
		"host path":    func(d *deploy.Definition) { d.Volumes = []string{"/etc:/etc"} },
		"unpinned":     func(d *deploy.Definition) { d.Image = "example/notes:latest" },
	} {
		d := base
		mutate(&d)
		if err := d.Validate(); err == nil {
			t.Fatalf("%s escape must be refused", name)
		}
	}
}
