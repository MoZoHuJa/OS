// Package acceptance defines the v21.7 hardware acceptance matrix.
//
// v21.7 is the proof phase: everything merged so far is proven in code
// and CI, not on real hardware. This package is how that proof is
// recorded honestly, following the fabric acceptance discipline
// (v21.4 slice D):
//
//   - A closed catalog of scenarios covering everything still
//     unverified (UEFI/GRUB, Calamares, LUKS, dual-boot, desktop and
//     gaming sessions, Sunshine, deploy executor, gateway against a
//     live tier, ComfyUI/GPU, voice engine + Slovak WER, iroh).
//   - Hardware classes A/B/C: class A (reference build) must pass
//     every scenario; class B (supported, best effort) a defined
//     subset; class C (experimental) only that it installs and boots
//     to a desktop. A report carries exactly the scenarios of its
//     class, each once — no cherry-picking.
//   - PASS requires recorded evidence. A report claiming PASS without
//     evidence is invalid, whoever produced it.
//   - Every scenario needs real hardware, so a simulation-mode report
//     can never PASS any of them; the validator rejects such a report
//     instead of letting a stub run masquerade as proof.
//   - UNVERIFIED is the default verdict (template), never PASS.
//
// The operator checklist lives in docs/HW_ACCEPTANCE.md and the
// read-only evidence collector in acceptance/measure-hw.sh; results
// are recorded in this JSON format and checked by ParseReport.
package acceptance

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Schema is the machine-readable hardware acceptance result format.
const Schema = "scarlix.hw-acceptance/v1"

// Verdict is the closed verdict set.
type Verdict string

const (
	VerdictPass       Verdict = "PASS"
	VerdictFail       Verdict = "FAIL"
	VerdictUnverified Verdict = "UNVERIFIED"
)

// Mode distinguishes a stub simulation from a real hardware run.
type Mode string

const (
	ModeSimulation Mode = "simulation"
	ModeHardware   Mode = "hardware"
)

// Class is the hardware support class of the measured machine.
type Class string

const (
	ClassA Class = "A" // reference build: every scenario must pass
	ClassB Class = "B" // supported, best effort: defined subset
	ClassC Class = "C" // experimental: installs and boots to a desktop
)

// Scenario is one catalog entry. Classes lists the hardware classes
// for which the scenario is required.
type Scenario struct {
	ID      string
	Title   string
	Classes []Class
}

// Catalog is the closed scenario set, in execution order.
var Catalog = []Scenario{
	{ID: "uefi-grub-boot", Title: "UEFI boot via GRUB from the installed system", Classes: []Class{ClassA, ClassB, ClassC}},
	{ID: "calamares-install", Title: "Calamares installation onto a real disk, first boot", Classes: []Class{ClassA, ClassB, ClassC}},
	{ID: "luks-encryption", Title: "LUKS2 encrypted root: unlock at boot, wrong passphrase refused", Classes: []Class{ClassA, ClassB}},
	{ID: "dual-boot", Title: "Dual-boot with an existing OS, both entries boot", Classes: []Class{ClassA}},
	{ID: "desktop-session", Title: "Hyprland + Noctalia family desktop session, password login", Classes: []Class{ClassA, ClassB, ClassC}},
	{ID: "gaming-session", Title: "Gamescope/Steam session, mode switch without killing games", Classes: []Class{ClassA}},
	{ID: "sunshine-stream", Title: "Sunshine streaming without privileged mode or host networking", Classes: []Class{ClassA}},
	{ID: "deploy-executor", Title: "Deploy executor installs a signed catalogue service end to end", Classes: []Class{ClassA, ClassB}},
	{ID: "gateway-live-tier", Title: "Gateway against a live inference tier, two OpenAI clients, failover", Classes: []Class{ClassA, ClassB}},
	{ID: "comfyui-gpu", Title: "ComfyUI job on the real GPU under media admission", Classes: []Class{ClassA}},
	{ID: "voice-engine-wer", Title: "Voice engine measured: Slovak fixture WER within threshold", Classes: []Class{ClassA, ClassB}},
	{ID: "iroh-two-host", Title: "Real iroh connection between two hosts (direct and relay)", Classes: []Class{ClassA}},
}

// ScenariosForClass returns the required scenarios for a class, in
// catalog order.
func ScenariosForClass(class Class) []Scenario {
	var out []Scenario
	for _, s := range Catalog {
		for _, c := range s.Classes {
			if c == class {
				out = append(out, s)
			}
		}
	}
	return out
}

func scenarioByID(id string) (Scenario, bool) {
	for _, s := range Catalog {
		if s.ID == id {
			return s, true
		}
	}
	return Scenario{}, false
}

// ScenarioResult is one scenario's outcome. Evidence entries are short
// factual observations (versions, states, measurements, file hashes) —
// never secrets, passphrases or tokens.
type ScenarioResult struct {
	ID       string   `json:"id"`
	Title    string   `json:"title"`
	Verdict  Verdict  `json:"verdict"`
	Evidence []string `json:"evidence,omitempty"`
	Detail   string   `json:"detail,omitempty"`
}

// Summary counts verdicts; Overall is FAIL if any scenario failed,
// else UNVERIFIED if any is unverified, else PASS.
type Summary struct {
	Pass       int     `json:"pass"`
	Fail       int     `json:"fail"`
	Unverified int     `json:"unverified"`
	Overall    Verdict `json:"overall"`
}

// Report is the scarlix.hw-acceptance/v1 document.
type Report struct {
	Schema      string           `json:"schema"`
	Mode        Mode             `json:"mode"`
	Class       Class            `json:"class"`
	Machine     string           `json:"machine"`
	GeneratedAt time.Time        `json:"generated_at"`
	Scenarios   []ScenarioResult `json:"scenarios"`
	Summary     Summary          `json:"summary"`
}

func summarize(results []ScenarioResult) Summary {
	var s Summary
	for _, r := range results {
		switch r.Verdict {
		case VerdictPass:
			s.Pass++
		case VerdictFail:
			s.Fail++
		default:
			s.Unverified++
		}
	}
	switch {
	case s.Fail > 0:
		s.Overall = VerdictFail
	case s.Unverified > 0:
		s.Overall = VerdictUnverified
	default:
		s.Overall = VerdictPass
	}
	return s
}

// Template returns a fresh report for a class with every required
// scenario UNVERIFIED — the honest starting state.
func Template(class Class, machine string, now time.Time) Report {
	scenarios := ScenariosForClass(class)
	results := make([]ScenarioResult, 0, len(scenarios))
	for _, s := range scenarios {
		results = append(results, ScenarioResult{ID: s.ID, Title: s.Title, Verdict: VerdictUnverified})
	}
	return Report{
		Schema:      Schema,
		Mode:        ModeHardware,
		Class:       class,
		Machine:     machine,
		GeneratedAt: now.UTC(),
		Scenarios:   results,
		Summary:     summarize(results),
	}
}

// Validate enforces the verdict discipline on a report.
func Validate(r Report) error {
	if r.Schema != Schema {
		return fmt.Errorf("acceptance: schema %q, want %q", r.Schema, Schema)
	}
	if r.Mode != ModeSimulation && r.Mode != ModeHardware {
		return fmt.Errorf("acceptance: unknown mode %q", r.Mode)
	}
	if r.Class != ClassA && r.Class != ClassB && r.Class != ClassC {
		return fmt.Errorf("acceptance: unknown class %q", r.Class)
	}
	if strings.TrimSpace(r.Machine) == "" {
		return errors.New("acceptance: machine must be named")
	}
	required := ScenariosForClass(r.Class)
	if len(r.Scenarios) != len(required) {
		return fmt.Errorf("acceptance: class %s requires %d scenarios, report has %d", r.Class, len(required), len(r.Scenarios))
	}
	seen := map[string]bool{}
	for _, res := range r.Scenarios {
		sc, ok := scenarioByID(res.ID)
		if !ok {
			return fmt.Errorf("acceptance: unknown scenario %q", res.ID)
		}
		if seen[res.ID] {
			return fmt.Errorf("acceptance: duplicate scenario %q", res.ID)
		}
		seen[res.ID] = true
		applies := false
		for _, c := range sc.Classes {
			if c == r.Class {
				applies = true
			}
		}
		if !applies {
			return fmt.Errorf("acceptance: scenario %q is not required for class %s", res.ID, r.Class)
		}
		switch res.Verdict {
		case VerdictPass:
			if len(res.Evidence) == 0 {
				return fmt.Errorf("acceptance: scenario %q claims PASS without evidence", res.ID)
			}
			if r.Mode == ModeSimulation {
				return fmt.Errorf("acceptance: scenario %q needs real hardware and cannot PASS in simulation", res.ID)
			}
		case VerdictFail:
			if len(res.Evidence) == 0 && strings.TrimSpace(res.Detail) == "" {
				return fmt.Errorf("acceptance: scenario %q claims FAIL without evidence or detail", res.ID)
			}
		case VerdictUnverified:
		default:
			return fmt.Errorf("acceptance: scenario %q has unknown verdict %q", res.ID, res.Verdict)
		}
	}
	for _, s := range required {
		if !seen[s.ID] {
			return fmt.Errorf("acceptance: missing scenario %q for class %s", s.ID, r.Class)
		}
	}
	if want := summarize(r.Scenarios); r.Summary != want {
		return fmt.Errorf("acceptance: summary %+v does not match scenarios %+v", r.Summary, want)
	}
	return nil
}

// ParseReport decodes and validates a report document. Unknown fields
// are refused so a hand-edited report cannot smuggle extra claims.
func ParseReport(data []byte) (Report, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var r Report
	if err := dec.Decode(&r); err != nil {
		return Report{}, fmt.Errorf("acceptance: decode: %w", err)
	}
	if dec.More() {
		return Report{}, errors.New("acceptance: trailing data after report")
	}
	if err := Validate(r); err != nil {
		return Report{}, err
	}
	return r, nil
}

// RenderMarkdown renders a validated report for humans. The mode and
// class are stated first so a simulation can never be misread as
// hardware proof.
func RenderMarkdown(r Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# ScarLiXoS HW acceptance — class %s, mode %s\n\n", r.Class, r.Mode)
	fmt.Fprintf(&b, "Machine: %s\nGenerated: %s\nOverall: %s (pass %d, fail %d, unverified %d)\n\n",
		r.Machine, r.GeneratedAt.UTC().Format(time.RFC3339), r.Summary.Overall,
		r.Summary.Pass, r.Summary.Fail, r.Summary.Unverified)
	ids := make([]string, 0, len(r.Scenarios))
	byID := map[string]ScenarioResult{}
	for _, s := range r.Scenarios {
		ids = append(ids, s.ID)
		byID[s.ID] = s
	}
	sort.Strings(ids)
	for _, id := range ids {
		s := byID[id]
		fmt.Fprintf(&b, "- [%s] %s — %s\n", s.Verdict, s.ID, s.Title)
		for _, e := range s.Evidence {
			fmt.Fprintf(&b, "  - evidence: %s\n", e)
		}
		if s.Detail != "" {
			fmt.Fprintf(&b, "  - detail: %s\n", s.Detail)
		}
	}
	return b.String()
}
