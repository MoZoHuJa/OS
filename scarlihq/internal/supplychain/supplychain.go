// Package supplychain implements the v21.7 slice C release gate:
// SBOM validation, licence inventory and forbidden-code checks.
//
// The gate is fail-closed and offline. It never fetches anything and
// never treats a mention in documentation as shipped code: docs may
// name a banned project to explain the ban, code and configuration
// may not contain it.
package supplychain

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Finding is one gate violation. Severity is "P0" for anything that
// must block a release candidate.
type Finding struct {
	Severity string `json:"severity"`
	Rule     string `json:"rule"`
	Path     string `json:"path"`
	Detail   string `json:"detail"`
}

// ForbiddenComponents may never ship in an image or catalogue,
// whatever their licence: Umbrel (PolyForm Noncommercial) and
// Olares (AGPL/noncommercial conflict) are inspiration only, decided
// in the v21 roadmap licence review.
var ForbiddenComponents = []string{"umbrel", "olares"}

var (
	privilegedRe  = regexp.MustCompile(`(?m)^\s*privileged:\s*true\s*$`)
	hostNetworkRe = regexp.MustCompile(`(?m)^\s*network_mode:\s*host\s*$`)
	dockerSockRe  = regexp.MustCompile(`(?m)^\s*-\s*[^#\n]*docker\.sock`)
	privateKeyRe  = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----\s*\n[A-Za-z0-9+/=]{40,}`)
)

// codeExtensions are scanned for forbidden component names. Markdown
// is documentation and may discuss the ban itself.
var codeExtensions = map[string]bool{
	".go": true, ".sh": true, ".yml": true, ".yaml": true,
	".json": true, ".toml": true, ".rs": true, ".py": true,
	".js": true, ".ts": true, ".conf": true, ".service": true,
}

// ScanTree walks root and returns every P0 finding, sorted. The
// scanner's own package and its tests are exempt from the forbidden
// name rule because they must name what they ban; every other rule
// still applies to them.
func ScanTree(root string) ([]Finding, error) {
	var findings []Finding
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		ext := filepath.Ext(path)
		if !codeExtensions[ext] && filepath.Base(path) != "PKGBUILD" && filepath.Base(path) != "Dockerfile" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if len(data) > 4<<20 {
			return nil // generated bundles; SBOM covers shipped content
		}
		text := string(data)
		self := strings.Contains(rel, "internal/supplychain") ||
			strings.Contains(rel, "cmd/scarlix-supplychain")
		if !self {
			lower := strings.ToLower(text)
			for _, name := range ForbiddenComponents {
				if strings.Contains(lower, name) {
					findings = append(findings, Finding{"P0", "forbidden-component", rel,
						name + " code/config must never ship (licence ban)"})
				}
			}
		}
		if ext == ".yml" || ext == ".yaml" {
			if privilegedRe.MatchString(text) {
				findings = append(findings, Finding{"P0", "privileged-container", rel,
					"privileged: true needs a written, approved exception"})
			}
			if hostNetworkRe.MatchString(text) {
				findings = append(findings, Finding{"P0", "host-network", rel,
					"network_mode: host needs a written, approved exception"})
			}
			if dockerSockRe.MatchString(text) {
				findings = append(findings, Finding{"P0", "docker-sock", rel,
					"docker.sock mount is root-equivalent and banned"})
			}
		}
		if privateKeyRe.MatchString(text) {
			findings = append(findings, Finding{"P0", "private-key", rel,
				"private key material must never be committed"})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(findings, func(i, j int) bool {
		if findings[i].Path != findings[j].Path {
			return findings[i].Path < findings[j].Path
		}
		return findings[i].Rule < findings[j].Rule
	})
	return findings, nil
}

// SBOM is the CycloneDX subset the gate validates.
type SBOM struct {
	BomFormat   string `json:"bomFormat"`
	SpecVersion string `json:"specVersion"`
	Components  []struct {
		Name     string `json:"name"`
		Version  string `json:"version"`
		Licenses []struct {
			License struct {
				Name string `json:"name"`
			} `json:"license"`
		} `json:"licenses"`
	} `json:"components"`
}

// ValidateSBOM checks a CycloneDX document from a real build: format,
// non-empty components, a declared licence for every component (a
// NOASSERTION is an unknown licence and blocks the RC), and no
// forbidden component.
func ValidateSBOM(data []byte) ([]Finding, error) {
	var sbom SBOM
	if err := json.Unmarshal(data, &sbom); err != nil {
		return nil, fmt.Errorf("sbom is not valid JSON: %w", err)
	}
	var findings []Finding
	if sbom.BomFormat != "CycloneDX" {
		findings = append(findings, Finding{"P0", "sbom-format", "", "bomFormat must be CycloneDX"})
	}
	if len(sbom.Components) == 0 {
		findings = append(findings, Finding{"P0", "sbom-empty", "", "SBOM has no components"})
	}
	for _, c := range sbom.Components {
		lower := strings.ToLower(c.Name)
		for _, name := range ForbiddenComponents {
			if strings.Contains(lower, name) {
				findings = append(findings, Finding{"P0", "forbidden-component", c.Name,
					name + " must never ship (licence ban)"})
			}
		}
		if c.Version == "" {
			findings = append(findings, Finding{"P0", "sbom-version", c.Name, "component without version"})
		}
		declared := false
		for _, l := range c.Licenses {
			if l.License.Name != "" && l.License.Name != "NOASSERTION" {
				declared = true
			}
		}
		if !declared {
			findings = append(findings, Finding{"P0", "sbom-license", c.Name,
				"component without a declared licence"})
		}
	}
	return findings, nil
}

// GoModules lists the direct module dependencies from go.mod content
// for the licence inventory. Transitive closure is covered by the
// build SBOM; this keeps the (small) direct set reviewable by eye.
func GoModules(goMod []byte) []string {
	var mods []string
	inBlock := false
	for _, line := range strings.Split(string(goMod), "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "require (":
			inBlock = true
		case inBlock && trimmed == ")":
			inBlock = false
		case inBlock && trimmed != "":
			mods = append(mods, strings.Fields(trimmed)[0]+" "+strings.Fields(trimmed)[1])
		case strings.HasPrefix(trimmed, "require ") && !strings.Contains(trimmed, "("):
			f := strings.Fields(trimmed)
			if len(f) >= 3 {
				mods = append(mods, f[1]+" "+f[2])
			}
		}
	}
	sort.Strings(mods)
	return mods
}
