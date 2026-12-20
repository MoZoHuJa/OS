package deploy

// v21.5 slice B: signed service packages and the curated catalogue
// (roadmap §3.5, decision 12B). A package is a manifest wrapping a
// slice-A Definition with the metadata an operator must see before
// install: dependencies, permissions (in the definition), health
// check, backup/restore declaration and licences. The manifest is
// signed with ed25519 over its canonical JSON (signature field
// empty); verification needs a trusted key by ID. Unsigned,
// tampered or unknown-signer packages are refused, and one bad
// package fails the whole catalogue load — never a half catalogue.

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	ErrPackage   = errors.New("deploy: invalid service package")
	ErrSignature = errors.New("deploy: package signature verification failed")
)

const PackageSchema = "scarlix.package/v1"

var (
	versionRe  = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+([-.+][a-zA-Z0-9.-]+)?$`)
	categoryRe = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)
	spdxRe     = regexp.MustCompile(`^[A-Za-z0-9.+-]{2,64}$`)
)

// Licence is one declared licence of a packaged service.
type Licence struct {
	Name string `json:"name"`
	SPDX string `json:"spdx"`
	URL  string `json:"url,omitempty"`
}

// BackupDecl declares what backup/restore covers. Volumes must be a
// subset of the definition's named volumes.
type BackupDecl struct {
	Volumes []string `json:"volumes,omitempty"`
	Note    string   `json:"note,omitempty"`
}

// Package is one signed catalogue entry.
type Package struct {
	Schema       string     `json:"schema"`
	ID           string     `json:"id"`
	Version      string     `json:"version"`
	Category     string     `json:"category"`
	Description  string     `json:"description"`
	Publisher    string     `json:"publisher"`
	Definition   Definition `json:"definition"`
	Dependencies []string   `json:"dependencies,omitempty"`
	Backup       BackupDecl `json:"backup,omitempty"`
	Licences     []Licence  `json:"licences"`
	SignerKeyID  string     `json:"signer_key_id"`
	Signature    string     `json:"signature"` // base64 ed25519 over canonical manifest
}

// Validate checks manifest shape fail-closed (not the signature).
func (p Package) Validate() error {
	if p.Schema != PackageSchema {
		return fmt.Errorf("%w: unknown schema %q", ErrPackage, p.Schema)
	}
	if p.ID != p.Definition.ID || !serviceIDRe.MatchString(p.ID) {
		return fmt.Errorf("%w: package id %q does not match definition id %q", ErrPackage, p.ID, p.Definition.ID)
	}
	if !versionRe.MatchString(p.Version) {
		return fmt.Errorf("%w: %s bad version %q", ErrPackage, p.ID, p.Version)
	}
	if !categoryRe.MatchString(p.Category) {
		return fmt.Errorf("%w: %s bad category %q", ErrPackage, p.ID, p.Category)
	}
	if strings.TrimSpace(p.Description) == "" || strings.TrimSpace(p.Publisher) == "" {
		return fmt.Errorf("%w: %s needs description and publisher (visible before install)", ErrPackage, p.ID)
	}
	if err := p.Definition.Validate(); err != nil {
		return err
	}
	for _, dep := range p.Dependencies {
		if !serviceIDRe.MatchString(dep) || dep == p.ID {
			return fmt.Errorf("%w: %s bad dependency %q", ErrPackage, p.ID, dep)
		}
	}
	vols := map[string]bool{}
	for _, v := range p.Definition.Volumes {
		vols[v] = true
	}
	for _, v := range p.Backup.Volumes {
		if !vols[v] {
			return fmt.Errorf("%w: %s backup volume %q is not a definition volume", ErrPackage, p.ID, v)
		}
	}
	if len(p.Licences) == 0 {
		return fmt.Errorf("%w: %s declares no licence", ErrPackage, p.ID)
	}
	for _, l := range p.Licences {
		if strings.TrimSpace(l.Name) == "" || !spdxRe.MatchString(l.SPDX) {
			return fmt.Errorf("%w: %s bad licence %+v", ErrPackage, p.ID, l)
		}
	}
	return nil
}

// canonical returns the signed bytes: the manifest JSON with the
// signature field empty. Struct field order makes it deterministic.
func (p Package) canonical() ([]byte, error) {
	p.Signature = ""
	return json.Marshal(p)
}

// SignPackage signs a manifest with an ed25519 private key. Used by
// the catalogue publisher offline; ScarliHQ never holds this key.
func SignPackage(p Package, keyID string, priv ed25519.PrivateKey) (Package, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return p, fmt.Errorf("%w: bad private key size", ErrSignature)
	}
	p.SignerKeyID = keyID
	p.Signature = ""
	if err := p.Validate(); err != nil {
		return p, err
	}
	raw, err := p.canonical()
	if err != nil {
		return p, err
	}
	p.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, raw))
	return p, nil
}

// Verify checks shape and signature against trusted keys
// (key ID -> ed25519 public key). Unsigned, tampered and
// unknown-signer packages are refused.
func (p Package) Verify(trusted map[string]ed25519.PublicKey) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if p.Signature == "" || p.SignerKeyID == "" {
		return fmt.Errorf("%w: %s is unsigned, refused", ErrSignature, p.ID)
	}
	pub, ok := trusted[p.SignerKeyID]
	if !ok || len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("%w: %s signer %q is not trusted", ErrSignature, p.ID, p.SignerKeyID)
	}
	sig, err := base64.StdEncoding.DecodeString(p.Signature)
	if err != nil {
		return fmt.Errorf("%w: %s signature is not base64", ErrSignature, p.ID)
	}
	raw, err := p.canonical()
	if err != nil {
		return err
	}
	if !ed25519.Verify(pub, raw, sig) {
		return fmt.Errorf("%w: %s signature does not match manifest (tampered?)", ErrSignature, p.ID)
	}
	return nil
}

// LoadTrustedKeys reads {"key-id": "<base64 ed25519 public key>"}.
func LoadTrustedKeys(path string) (map[string]ed25519.PublicKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%w: trusted keys: %v", ErrSignature, err)
	}
	if len(m) == 0 {
		return nil, fmt.Errorf("%w: no trusted keys in %s", ErrSignature, path)
	}
	out := map[string]ed25519.PublicKey{}
	for id, b64 := range m {
		pub, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(pub) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("%w: trusted key %q is not a base64 ed25519 public key", ErrSignature, id)
		}
		out[id] = ed25519.PublicKey(pub)
	}
	return out, nil
}

// LoadCatalogue reads *.package.json manifests from dir, verifies
// every signature, checks dependencies resolve inside the
// catalogue, and returns packages sorted by ID plus their
// definitions (version stamped) for the deploy Service. Any bad
// package fails the whole load.
func LoadCatalogue(dir string, trusted map[string]ed25519.PublicKey) ([]Package, map[string]Definition, error) {
	if len(trusted) == 0 {
		return nil, nil, fmt.Errorf("%w: catalogue without trusted keys is refused", ErrSignature)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("deploy: read catalogue dir: %w", err)
	}
	var pkgs []Package
	defs := map[string]Definition{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".package.json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, nil, err
		}
		var p Package
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&p); err != nil {
			return nil, nil, fmt.Errorf("%w: %s: %v", ErrPackage, e.Name(), err)
		}
		if err := p.Verify(trusted); err != nil {
			return nil, nil, err
		}
		if _, dup := defs[p.ID]; dup {
			return nil, nil, fmt.Errorf("%w: duplicate package id %q", ErrPackage, p.ID)
		}
		def := p.Definition
		def.Version = p.Version
		defs[p.ID] = def
		pkgs = append(pkgs, p)
	}
	if len(pkgs) == 0 {
		return nil, nil, fmt.Errorf("%w: no packages in %s", ErrPackage, dir)
	}
	for _, p := range pkgs {
		for _, dep := range p.Dependencies {
			if _, ok := defs[dep]; !ok {
				return nil, nil, fmt.Errorf("%w: %s depends on %q which is not in the catalogue", ErrPackage, p.ID, dep)
			}
		}
	}
	sort.Slice(pkgs, func(i, j int) bool { return pkgs[i].ID < pkgs[j].ID })
	return pkgs, defs, nil
}
