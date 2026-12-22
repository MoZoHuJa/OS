// Command scarlix-acceptance creates and validates v21.7 hardware
// acceptance reports (scarlix.hw-acceptance/v1).
//
// Usage:
//
//	scarlix-acceptance template --class A --machine <name> > report.json
//	scarlix-acceptance validate report.json
//	scarlix-acceptance render report.json
//
// The template starts fully UNVERIFIED; the operator fills verdicts
// with evidence per docs/HW_ACCEPTANCE.md. Validate refuses PASS
// without evidence and any PASS in simulation mode.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/MoZoHuJa/OS/scarlihq/internal/acceptance"
)

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "scarlix-acceptance: "+format+"\n", args...)
	os.Exit(1)
}

func main() {
	if len(os.Args) < 2 {
		fail("usage: scarlix-acceptance template|validate|render ...")
	}
	switch os.Args[1] {
	case "template":
		var class, machine string
		args := os.Args[2:]
		for i := 0; i < len(args); i++ {
			switch args[i] {
			case "--class":
				i++
				if i >= len(args) {
					fail("--class needs a value (A, B or C)")
				}
				class = args[i]
			case "--machine":
				i++
				if i >= len(args) {
					fail("--machine needs a value")
				}
				machine = args[i]
			default:
				fail("unknown argument %q", args[i])
			}
		}
		c := acceptance.Class(class)
		if c != acceptance.ClassA && c != acceptance.ClassB && c != acceptance.ClassC {
			fail("--class must be A, B or C")
		}
		if machine == "" {
			fail("--machine is required")
		}
		data, err := json.MarshalIndent(acceptance.Template(c, machine, time.Now()), "", "  ")
		if err != nil {
			fail("%v", err)
		}
		fmt.Println(string(data))
	case "validate", "render":
		if len(os.Args) != 3 {
			fail("usage: scarlix-acceptance %s <report.json>", os.Args[1])
		}
		data, err := os.ReadFile(os.Args[2])
		if err != nil {
			fail("%v", err)
		}
		report, err := acceptance.ParseReport(data)
		if err != nil {
			fail("invalid report: %v", err)
		}
		if os.Args[1] == "validate" {
			fmt.Printf("valid: class %s, mode %s, overall %s (pass %d, fail %d, unverified %d)\n",
				report.Class, report.Mode, report.Summary.Overall,
				report.Summary.Pass, report.Summary.Fail, report.Summary.Unverified)
		} else {
			fmt.Print(acceptance.RenderMarkdown(report))
		}
	default:
		fail("unknown command %q", os.Args[1])
	}
}
