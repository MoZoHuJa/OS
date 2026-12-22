// scarlix-supplychain is the v21.7 slice C release gate CLI.
//
//	scarlix-supplychain scan <repo-root>      forbidden code / privilege scan
//	scarlix-supplychain sbom <file.cdx.json>  validate a build SBOM
//	scarlix-supplychain modules <go.mod>      direct Go module inventory
//
// Exit 1 when any P0 finding exists; the RC does not ship with an
// open P0. Offline and read-only.
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/MoZoHuJa/OS/scarlihq/internal/supplychain"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: scarlix-supplychain scan|sbom|modules <path>")
		os.Exit(2)
	}
	var findings []supplychain.Finding
	var err error
	switch os.Args[1] {
	case "scan":
		findings, err = supplychain.ScanTree(os.Args[2])
	case "sbom":
		var data []byte
		data, err = os.ReadFile(os.Args[2])
		if err == nil {
			findings, err = supplychain.ValidateSBOM(data)
		}
	case "modules":
		var data []byte
		data, err = os.ReadFile(os.Args[2])
		if err == nil {
			for _, m := range supplychain.GoModules(data) {
				fmt.Println(m)
			}
			return
		}
	default:
		fmt.Fprintln(os.Stderr, "usage: scarlix-supplychain scan|sbom|modules <path>")
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "scarlix-supplychain:", err)
		os.Exit(1)
	}
	out, _ := json.MarshalIndent(findings, "", "  ")
	if findings == nil {
		out = []byte("[]")
	}
	fmt.Println(string(out))
	if len(findings) > 0 {
		fmt.Fprintf(os.Stderr, "FAIL: %d P0 finding(s) — release candidate blocked\n", len(findings))
		os.Exit(1)
	}
	fmt.Fprintln(os.Stderr, "OK: no P0 findings")
}
