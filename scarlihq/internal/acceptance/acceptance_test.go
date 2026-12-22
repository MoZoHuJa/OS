package acceptance

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

var testNow = time.Date(2026, 12, 22, 16, 0, 0, 0, time.UTC)

func TestCatalogClasses(t *testing.T) {
	if got := len(ScenariosForClass(ClassA)); got != 12 {
		t.Fatalf("class A scenarios = %d, want 12", got)
	}
	if got := len(ScenariosForClass(ClassB)); got != 7 {
		t.Fatalf("class B scenarios = %d, want 7", got)
	}
	if got := len(ScenariosForClass(ClassC)); got != 3 {
		t.Fatalf("class C scenarios = %d, want 3", got)
	}
	seen := map[string]bool{}
	for _, s := range Catalog {
		if seen[s.ID] {
			t.Fatalf("duplicate catalog id %q", s.ID)
		}
		seen[s.ID] = true
		if len(s.Classes) == 0 {
			t.Fatalf("scenario %q has no class", s.ID)
		}
	}
}

func TestTemplateIsUnverifiedAndValid(t *testing.T) {
	for _, class := range []Class{ClassA, ClassB, ClassC} {
		r := Template(class, "reference-pc", testNow)
		if r.Summary.Overall != VerdictUnverified || r.Summary.Pass != 0 {
			t.Fatalf("class %s template summary = %+v", class, r.Summary)
		}
		if err := Validate(r); err != nil {
			t.Fatalf("class %s template invalid: %v", class, err)
		}
	}
}

func TestPassRequiresEvidenceAndHardware(t *testing.T) {
	r := Template(ClassC, "pc", testNow)
	r.Scenarios[0].Verdict = VerdictPass
	r.Summary = summarize(r.Scenarios)
	if err := Validate(r); err == nil {
		t.Fatal("PASS without evidence accepted")
	}
	r.Scenarios[0].Evidence = []string{"boot log sha256:abc"}
	r.Mode = ModeSimulation
	if err := Validate(r); err == nil {
		t.Fatal("simulation PASS accepted")
	}
	r.Mode = ModeHardware
	if err := Validate(r); err != nil {
		t.Fatalf("hardware PASS with evidence refused: %v", err)
	}
}

func TestValidateRejectsCherryPickingAndTampering(t *testing.T) {
	base := Template(ClassA, "pc", testNow)

	missing := base
	missing.Scenarios = base.Scenarios[:len(base.Scenarios)-1]
	missing.Summary = summarize(missing.Scenarios)
	if err := Validate(missing); err == nil {
		t.Fatal("missing scenario accepted")
	}

	dup := Template(ClassC, "pc", testNow)
	dup.Scenarios[1] = dup.Scenarios[0]
	if err := Validate(dup); err == nil {
		t.Fatal("duplicate scenario accepted")
	}

	extra := Template(ClassC, "pc", testNow)
	extra.Scenarios = append(extra.Scenarios, ScenarioResult{ID: "dual-boot", Title: "x", Verdict: VerdictUnverified})
	extra.Summary = summarize(extra.Scenarios)
	if err := Validate(extra); err == nil {
		t.Fatal("class C report with class A scenario accepted")
	}

	tampered := Template(ClassC, "pc", testNow)
	tampered.Summary.Overall = VerdictPass
	if err := Validate(tampered); err == nil {
		t.Fatal("tampered summary accepted")
	}

	unknown := Template(ClassC, "pc", testNow)
	unknown.Scenarios[0].ID = "nope"
	if err := Validate(unknown); err == nil {
		t.Fatal("unknown scenario accepted")
	}

	failBare := Template(ClassC, "pc", testNow)
	failBare.Scenarios[0].Verdict = VerdictFail
	failBare.Summary = summarize(failBare.Scenarios)
	if err := Validate(failBare); err == nil {
		t.Fatal("FAIL without evidence or detail accepted")
	}
}

func TestParseReportRoundTripAndStrictness(t *testing.T) {
	r := Template(ClassB, "pc", testNow)
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseReport(data)
	if err != nil {
		t.Fatal(err)
	}
	if got.Class != ClassB || len(got.Scenarios) != 7 {
		t.Fatalf("round trip = %+v", got)
	}
	if _, err := ParseReport(append(data, []byte(" {}")...)); err == nil {
		t.Fatal("trailing data accepted")
	}
	bad := strings.Replace(string(data), `"machine"`, `"machine_name"`, 1)
	if _, err := ParseReport([]byte(bad)); err == nil {
		t.Fatal("unknown field accepted")
	}
}

func TestRenderMarkdownLabelsModeAndClass(t *testing.T) {
	r := Template(ClassA, "pc", testNow)
	r.Mode = ModeSimulation
	md := RenderMarkdown(r)
	if !strings.Contains(md, "class A, mode simulation") || !strings.Contains(md, "UNVERIFIED") {
		t.Fatalf("markdown missing labels:\n%s", md)
	}
}
