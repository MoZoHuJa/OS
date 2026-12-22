// Package backup implements encrypted backup/restore and the update
// apply path for v21.7 slice B (Family RC).
//
// Backup format scarlix.backup/v1: a JSON header line (KDF parameters,
// component manifest with per-file SHA-256 of the plaintext) followed by
// chunked AES-256-GCM frames over a gzip tar stream. The key is derived
// from the operator passphrase with PBKDF2-HMAC-SHA256. The passphrase
// is never stored; a wrong passphrase or any tampering fails closed.
//
// Restore is a typed operation: dry-run by default, explicit approval
// required to write, target must be empty unless forced, and every
// restored file is hash-verified against the manifest.
package backup

import (
	"archive/tar"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	Schema        = "scarlix.backup/v1"
	kdfIterations = 600_000
	frameSize     = 64 * 1024
)

// Component is one named root included in a backup (config, vault,
// memory, service data...). Names are closed identifiers, paths are
// operator-declared roots.
type Component struct {
	Name string `json:"name"`
	Root string `json:"-"`
}

type FileEntry struct {
	Component string `json:"component"`
	Path      string `json:"path"` // relative to component root, slash-separated
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	Mode      int64  `json:"mode"`
}

type Header struct {
	Schema     string      `json:"schema"`
	CreatedAt  string      `json:"created_at"`
	Salt       string      `json:"salt"` // hex
	Iterations int         `json:"iterations"`
	BaseNonce  string      `json:"base_nonce"` // hex, 12 bytes
	Files      []FileEntry `json:"files"`
}

func pbkdf2(password, salt []byte, iter, keyLen int) []byte {
	hLen := sha256.Size
	blocks := (keyLen + hLen - 1) / hLen
	var dk []byte
	for block := 1; block <= blocks; block++ {
		mac := hmac.New(sha256.New, password)
		mac.Write(salt)
		var buf [4]byte
		binary.BigEndian.PutUint32(buf[:], uint32(block))
		mac.Write(buf[:])
		u := mac.Sum(nil)
		t := append([]byte(nil), u...)
		for i := 1; i < iter; i++ {
			mac = hmac.New(sha256.New, password)
			mac.Write(u)
			u = mac.Sum(nil)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t...)
	}
	return dk[:keyLen]
}

func validComponentName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// collect walks components, refusing symlinks and anything escaping a
// root, and returns the manifest entries.
func collect(components []Component) ([]FileEntry, error) {
	if len(components) == 0 {
		return nil, errors.New("backup: no components declared")
	}
	seen := map[string]bool{}
	var files []FileEntry
	for _, c := range components {
		if !validComponentName(c.Name) {
			return nil, fmt.Errorf("backup: invalid component name %q", c.Name)
		}
		if seen[c.Name] {
			return nil, fmt.Errorf("backup: duplicate component %q", c.Name)
		}
		seen[c.Name] = true
		root, err := filepath.EvalSymlinks(c.Root)
		if err != nil {
			return nil, fmt.Errorf("backup: component %s: %w", c.Name, err)
		}
		err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Type()&fs.ModeSymlink != 0 {
				return fmt.Errorf("backup: symlink refused: %s", path)
			}
			if d.IsDir() {
				return nil
			}
			if !d.Type().IsRegular() {
				return fmt.Errorf("backup: non-regular file refused: %s", path)
			}
			rel, err := filepath.Rel(root, path)
			if err != nil || strings.HasPrefix(rel, "..") {
				return fmt.Errorf("backup: path escapes root: %s", path)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			info, err := d.Info()
			if err != nil {
				return err
			}
			files = append(files, FileEntry{
				Component: c.Name,
				Path:      filepath.ToSlash(rel),
				Size:      int64(len(data)),
				SHA256:    hex.EncodeToString(sum[:]),
				Mode:      int64(info.Mode().Perm()),
			})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].Component != files[j].Component {
			return files[i].Component < files[j].Component
		}
		return files[i].Path < files[j].Path
	})
	return files, nil
}

type frameWriter struct {
	w         io.Writer
	gcm       cipher.AEAD
	baseNonce []byte
	counter   uint64
	buf       []byte
}

func (f *frameWriter) Write(p []byte) (int, error) {
	f.buf = append(f.buf, p...)
	for len(f.buf) >= frameSize {
		if err := f.flush(frameSize); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (f *frameWriter) flush(n int) error {
	nonce := append([]byte(nil), f.baseNonce...)
	binary.BigEndian.PutUint64(nonce[4:], binary.BigEndian.Uint64(nonce[4:])^f.counter)
	f.counter++
	sealed := f.gcm.Seal(nil, nonce, f.buf[:n], nil)
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(sealed)))
	if _, err := f.w.Write(lenBuf[:]); err != nil {
		return err
	}
	if _, err := f.w.Write(sealed); err != nil {
		return err
	}
	f.buf = append([]byte(nil), f.buf[n:]...)
	return nil
}

func (f *frameWriter) Close() error {
	if len(f.buf) > 0 {
		return f.flush(len(f.buf))
	}
	return nil
}

// Create writes an encrypted backup of components to w.
func Create(w io.Writer, components []Component, passphrase string) (Header, error) {
	if len(passphrase) < 12 {
		return Header{}, errors.New("backup: passphrase must be at least 12 characters")
	}
	files, err := collect(components)
	if err != nil {
		return Header{}, err
	}
	salt := make([]byte, 16)
	baseNonce := make([]byte, 12)
	if _, err := rand.Read(salt); err != nil {
		return Header{}, err
	}
	if _, err := rand.Read(baseNonce); err != nil {
		return Header{}, err
	}
	header := Header{
		Schema:     Schema,
		CreatedAt:  time.Now().UTC().Format(time.RFC3339),
		Salt:       hex.EncodeToString(salt),
		Iterations: kdfIterations,
		BaseNonce:  hex.EncodeToString(baseNonce),
		Files:      files,
	}
	headerJSON, err := json.Marshal(header)
	if err != nil {
		return Header{}, err
	}
	if _, err := w.Write(append(headerJSON, '\n')); err != nil {
		return Header{}, err
	}
	key := pbkdf2([]byte(passphrase), salt, kdfIterations, 32)
	block, err := aes.NewCipher(key)
	if err != nil {
		return Header{}, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return Header{}, err
	}
	fw := &frameWriter{w: w, gcm: gcm, baseNonce: baseNonce}
	gz := gzip.NewWriter(fw)
	tw := tar.NewWriter(gz)
	roots := map[string]string{}
	for _, c := range components {
		root, err := filepath.EvalSymlinks(c.Root)
		if err != nil {
			return Header{}, err
		}
		roots[c.Name] = root
	}
	for _, entry := range files {
		data, err := os.ReadFile(filepath.Join(roots[entry.Component], filepath.FromSlash(entry.Path)))
		if err != nil {
			return Header{}, err
		}
		// Re-verify: a file changed between collect and read must not
		// silently enter the backup under the old hash.
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != entry.SHA256 {
			return Header{}, fmt.Errorf("backup: %s/%s changed during backup", entry.Component, entry.Path)
		}
		hdr := &tar.Header{
			Name: entry.Component + "/" + entry.Path,
			Mode: entry.Mode,
			Size: entry.Size,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return Header{}, err
		}
		if _, err := tw.Write(data); err != nil {
			return Header{}, err
		}
	}
	if err := tw.Close(); err != nil {
		return Header{}, err
	}
	if err := gz.Close(); err != nil {
		return Header{}, err
	}
	if err := fw.Close(); err != nil {
		return Header{}, err
	}
	return header, nil
}

type frameReader struct {
	r         io.Reader
	gcm       cipher.AEAD
	baseNonce []byte
	counter   uint64
	buf       []byte
	eof       bool
}

func (f *frameReader) Read(p []byte) (int, error) {
	for len(f.buf) == 0 {
		if f.eof {
			return 0, io.EOF
		}
		var lenBuf [4]byte
		if _, err := io.ReadFull(f.r, lenBuf[:]); err != nil {
			if errors.Is(err, io.EOF) {
				f.eof = true
				return 0, io.EOF
			}
			return 0, fmt.Errorf("backup: truncated frame header: %w", err)
		}
		n := binary.BigEndian.Uint32(lenBuf[:])
		if n == 0 || n > frameSize+64 {
			return 0, fmt.Errorf("backup: invalid frame size %d", n)
		}
		sealed := make([]byte, n)
		if _, err := io.ReadFull(f.r, sealed); err != nil {
			return 0, fmt.Errorf("backup: truncated frame: %w", err)
		}
		nonce := append([]byte(nil), f.baseNonce...)
		binary.BigEndian.PutUint64(nonce[4:], binary.BigEndian.Uint64(nonce[4:])^f.counter)
		f.counter++
		plain, err := f.gcm.Open(nil, nonce, sealed, nil)
		if err != nil {
			return 0, errors.New("backup: decryption failed (wrong passphrase or tampered backup)")
		}
		f.buf = plain
	}
	n := copy(p, f.buf)
	f.buf = f.buf[n:]
	return n, nil
}

// readHeader parses and validates the header line.
func readHeader(r io.Reader) (Header, io.Reader, error) {
	// Header is one JSON line; read byte-wise up to a sane cap so the
	// frame stream stays intact.
	var line []byte
	one := make([]byte, 1)
	for len(line) < 16<<20 {
		n, err := r.Read(one)
		if n == 1 {
			if one[0] == '\n' {
				var h Header
				if err := json.Unmarshal(line, &h); err != nil {
					return Header{}, nil, fmt.Errorf("backup: invalid header: %w", err)
				}
				if h.Schema != Schema {
					return Header{}, nil, fmt.Errorf("backup: unknown schema %q", h.Schema)
				}
				if h.Iterations < 100_000 {
					return Header{}, nil, errors.New("backup: KDF iterations too low, refusing")
				}
				return h, r, nil
			}
			line = append(line, one[0])
		}
		if err != nil {
			return Header{}, nil, fmt.Errorf("backup: reading header: %w", err)
		}
	}
	return Header{}, nil, errors.New("backup: header too large")
}

// Inspect returns the manifest without decrypting file contents. The
// manifest itself is not encrypted, so it leaks file names and sizes;
// treat backup files as sensitive anyway.
func Inspect(r io.Reader) (Header, error) {
	h, _, err := readHeader(r)
	return h, err
}

// RestoreOptions gates the write path.
type RestoreOptions struct {
	Approved bool // explicit operator approval; without it, dry-run
	Force    bool // allow non-empty target component roots
}

// Restore decrypts and writes files under targets[component]. Without
// Approved it only verifies decryptability and hashes (dry-run) and
// writes nothing. Every file is hash-verified; a mismatch aborts and
// reports, leaving already-written files in place for inspection.
func Restore(r io.Reader, targets map[string]string, passphrase string, opts RestoreOptions) (Header, error) {
	header, rest, err := readHeader(r)
	if err != nil {
		return Header{}, err
	}
	salt, err := hex.DecodeString(header.Salt)
	if err != nil {
		return Header{}, errors.New("backup: bad salt in header")
	}
	baseNonce, err := hex.DecodeString(header.BaseNonce)
	if err != nil || len(baseNonce) != 12 {
		return Header{}, errors.New("backup: bad nonce in header")
	}
	key := pbkdf2([]byte(passphrase), salt, header.Iterations, 32)
	block, err := aes.NewCipher(key)
	if err != nil {
		return Header{}, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return Header{}, err
	}
	manifest := map[string]FileEntry{}
	for _, e := range header.Files {
		manifest[e.Component+"/"+e.Path] = e
		if opts.Approved {
			root, ok := targets[e.Component]
			if !ok {
				return header, fmt.Errorf("backup: no restore target for component %q", e.Component)
			}
			if !opts.Force {
				entries, err := os.ReadDir(root)
				if err == nil && len(entries) > 0 {
					return header, fmt.Errorf("backup: target for %q is not empty (use force to overwrite)", e.Component)
				}
			}
		}
	}
	fr := &frameReader{r: rest, gcm: gcm, baseNonce: baseNonce}
	gz, err := gzip.NewReader(fr)
	if err != nil {
		return header, fmt.Errorf("backup: %w", err)
	}
	tr := tar.NewReader(gz)
	seen := map[string]bool{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return header, fmt.Errorf("backup: %w", err)
		}
		entry, ok := manifest[hdr.Name]
		if !ok {
			return header, fmt.Errorf("backup: archive contains undeclared file %q", hdr.Name)
		}
		if hdr.Size != entry.Size {
			return header, fmt.Errorf("backup: size mismatch for %q", hdr.Name)
		}
		data, err := io.ReadAll(io.LimitReader(tr, entry.Size+1))
		if err != nil {
			return header, err
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != entry.SHA256 {
			return header, fmt.Errorf("backup: hash mismatch for %q, refusing", hdr.Name)
		}
		seen[hdr.Name] = true
		if !opts.Approved {
			continue
		}
		dest := filepath.Join(targets[entry.Component], filepath.FromSlash(entry.Path))
		if !strings.HasPrefix(dest, filepath.Clean(targets[entry.Component])+string(os.PathSeparator)) {
			return header, fmt.Errorf("backup: restore path escapes target: %q", hdr.Name)
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return header, err
		}
		mode := fs.FileMode(entry.Mode)
		if mode == 0 {
			mode = 0o600
		}
		if err := os.WriteFile(dest, data, mode); err != nil {
			return header, err
		}
	}
	if len(seen) != len(manifest) {
		return header, fmt.Errorf("backup: archive missing %d declared files", len(manifest)-len(seen))
	}
	return header, nil
}

// Prune keeps the newest keep backups matching scarlix-backup-*.bak in
// dir and removes older ones. It never touches other files.
func Prune(dir string, keep int) ([]string, error) {
	if keep < 1 {
		return nil, errors.New("backup: keep must be at least 1")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var backups []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "scarlix-backup-") && strings.HasSuffix(e.Name(), ".bak") {
			backups = append(backups, e.Name())
		}
	}
	sort.Strings(backups) // timestamped names sort chronologically
	if len(backups) <= keep {
		return nil, nil
	}
	var removed []string
	for _, name := range backups[:len(backups)-keep] {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return removed, err
		}
		removed = append(removed, name)
	}
	return removed, nil
}
