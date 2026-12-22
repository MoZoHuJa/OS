// scarlix-backup: encrypted backup/restore for ScarLiXoS (v21.7 B).
//
//	scarlix-backup create --out DIR --component name=/path [--component ...] [--keep N]
//	scarlix-backup inspect FILE
//	scarlix-backup restore FILE --target name=/path [--target ...] [--apply --yes-i-understand] [--force]
//
// The passphrase comes from SCARLIX_BACKUP_PASSPHRASE only, never argv.
// Restore is a dry-run (verify decryptability + hashes) unless both
// --apply and --yes-i-understand are given.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MoZoHuJa/OS/scarlihq/internal/backup"
)

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "scarlix-backup: "+format+"\n", args...)
	os.Exit(1)
}

type pairsFlag []string

func (p *pairsFlag) String() string { return strings.Join(*p, ",") }
func (p *pairsFlag) Set(v string) error {
	*p = append(*p, v)
	return nil
}

func parsePairs(pairs []string) map[string]string {
	out := map[string]string{}
	for _, pair := range pairs {
		name, path, ok := strings.Cut(pair, "=")
		if !ok || name == "" || path == "" {
			fatal("expected name=/path, got %q", pair)
		}
		out[name] = path
	}
	return out
}

func passphrase() string {
	p := os.Getenv("SCARLIX_BACKUP_PASSPHRASE")
	if p == "" {
		fatal("SCARLIX_BACKUP_PASSPHRASE is not set")
	}
	return p
}

func main() {
	if len(os.Args) < 2 {
		fatal("usage: scarlix-backup create|inspect|restore ...")
	}
	switch os.Args[1] {
	case "create":
		fs := flag.NewFlagSet("create", flag.ExitOnError)
		out := fs.String("out", "", "output directory")
		keep := fs.Int("keep", 0, "rotate: keep newest N backups (0 = no rotation)")
		var comps pairsFlag
		fs.Var(&comps, "component", "name=/path (repeatable)")
		_ = fs.Parse(os.Args[2:])
		if *out == "" || len(comps) == 0 {
			fatal("create needs --out and at least one --component")
		}
		if err := os.MkdirAll(*out, 0o700); err != nil {
			fatal("%v", err)
		}
		var components []backup.Component
		for name, path := range parsePairs(comps) {
			components = append(components, backup.Component{Name: name, Root: path})
		}
		name := "scarlix-backup-" + time.Now().UTC().Format("20060102T150405Z") + ".bak"
		path := filepath.Join(*out, name)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			fatal("%v", err)
		}
		header, err := backup.Create(f, components, passphrase())
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = os.Remove(path)
			fatal("%v", err)
		}
		fmt.Printf("backup=%s files=%d\n", path, len(header.Files))
		if *keep > 0 {
			removed, err := backup.Prune(*out, *keep)
			if err != nil {
				fatal("rotation: %v", err)
			}
			for _, r := range removed {
				fmt.Printf("pruned=%s\n", r)
			}
		}
	case "inspect":
		if len(os.Args) < 3 {
			fatal("inspect needs a backup file")
		}
		f, err := os.Open(os.Args[2])
		if err != nil {
			fatal("%v", err)
		}
		defer f.Close()
		header, err := backup.Inspect(f)
		if err != nil {
			fatal("%v", err)
		}
		fmt.Printf("schema=%s created_at=%s files=%d\n", header.Schema, header.CreatedAt, len(header.Files))
		for _, e := range header.Files {
			fmt.Printf("%s/%s %d %s\n", e.Component, e.Path, e.Size, e.SHA256)
		}
	case "restore":
		if len(os.Args) < 3 {
			fatal("restore needs a backup file")
		}
		fs := flag.NewFlagSet("restore", flag.ExitOnError)
		apply := fs.Bool("apply", false, "actually write (default dry-run)")
		confirmed := fs.Bool("yes-i-understand", false, "confirm restore writes")
		force := fs.Bool("force", false, "allow non-empty targets")
		var targets pairsFlag
		fs.Var(&targets, "target", "name=/path (repeatable)")
		_ = fs.Parse(os.Args[3:])
		if *apply && !*confirmed {
			fatal("--apply requires --yes-i-understand")
		}
		f, err := os.Open(os.Args[2])
		if err != nil {
			fatal("%v", err)
		}
		defer f.Close()
		header, err := backup.Restore(f, parsePairs(targets), passphrase(), backup.RestoreOptions{
			Approved: *apply && *confirmed,
			Force:    *force,
		})
		if err != nil {
			fatal("%v", err)
		}
		mode := "dry-run verified"
		if *apply {
			mode = "restored"
		}
		fmt.Printf("%s files=%d created_at=%s\n", mode, len(header.Files), header.CreatedAt)
	default:
		fatal("unknown command %q", os.Args[1])
	}
}
