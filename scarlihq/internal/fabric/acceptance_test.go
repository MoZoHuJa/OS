package fabric

import (
	"context"
	"strings"
	"testing"
	"time"
)

var acceptanceTestNow = time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC)

func TestAcceptanceSimulationRun(t *testing.T) {
	report, err := RunAcceptanceSimulation(context.Background(), AcceptanceSimOptions{
		WorkDir: t.TempDir(), Now: acceptanceTestNow,
	})
	if err != nil {
		t.Fatalf("RunAcceptanceSimulation: %v", err)
	}
	if report.Mode != AcceptanceSimulation || report.Schema != AcceptanceSchema {
		t.Fatalf("report header = %s/%s", report.Schema, report.Mode)
	}
	if len(report.Scenarios) != len(AcceptanceCatalog) {
		t.Fatalf("scenarios = %d, want catalog %d", len(report.Scenarios), len(AcceptanceCatalog))
	}
	for _, res := range report.Scenarios {
		sc, _ := acceptanceScenarioByID(res.ID)
		if sc.RequiresTwoHosts {
			if res.Verdict != VerdictUnverified {
				t.Fatalf("two-host scenario %s verdict %s in simulation (want UNVERIFIED)", res.ID, res.Verdict)
			}
			continue
		}
		if res.Verdict != VerdictPass {
			t.Fatalf("scenario %s verdict %s detail %q evidence %v", res.ID, res.Verdict, res.Detail, res.Evidence)
		}
		if len(res.Evidence) == 0 {
			t.Fatalf("scenario %s PASS without evidence", res.ID)
		}
	}
	if report.Summary.Overall != VerdictUnverified {
		t.Fatalf("overall = %s (simulation can never be overall PASS while two-host scenarios are unverified)", report.Summary.Overall)
	}
	if report.Summary.Fail != 0 || report.Summary.Pass != 7 || report.Summary.Unverified != 2 {
		t.Fatalf("summary = %+v", report.Summary)
	}
	// Deterministic with a fixed clock: a second run agrees.
	again, err := RunAcceptanceSimulation(context.Background(), AcceptanceSimOptions{
		WorkDir: t.TempDir(), Now: acceptanceTestNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	if again.Summary != report.Summary {
		t.Fatalf("non-deterministic summary %+v vs %+v", again.Summary, report.Summary)
	}
}

func TestAcceptanceReportRoundTripAndMarkdown(t *testing.T) {
	report, err := RunAcceptanceSimulation(context.Background(), AcceptanceSimOptions{
		WorkDir: t.TempDir(), Now: acceptanceTestNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err := MarshalAcceptanceReport(report)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseAcceptanceReport(data)
	if err != nil {
		t.Fatalf("ParseAcceptanceReport: %v", err)
	}
	if parsed.Summary != report.Summary || len(parsed.Scenarios) != len(report.Scenarios) {
		t.Fatalf("round trip mismatch: %+v", parsed.Summary)
	}
	md := RenderAcceptanceMarkdown(report)
	for _, want := range []string{"SIMULATION", "not multi-host proof", "enroll-dialout", "UNVERIFIED", AcceptanceSchema} {
		if !strings.Contains(md, want) {
			t.Fatalf("markdown missing %q:\n%s", want, md)
		}
	}
	// No secret material may ride in evidence.
	if strings.Contains(string(data), "Secret") || strings.Contains(md, "secret=") {
		t.Fatal("report leaks secret material")
	}
}

func TestAcceptanceTemplateIsAllUnverified(t *testing.T) {
	report := NewAcceptanceTemplate(AcceptanceTwoHost, []string{"host-a", "host-b"}, acceptanceTestNow)
	if err := report.Validate(); err != nil {
		t.Fatalf("template invalid: %v", err)
	}
	if report.Summary.Overall != VerdictUnverified || report.Summary.Pass != 0 {
		t.Fatalf("template summary = %+v", report.Summary)
	}
}

func TestAcceptanceValidateRejectsDishonestReports(t *testing.T) {
	base := func() AcceptanceReport {
		return NewAcceptanceTemplate(AcceptanceTwoHost, []string{"host-a", "host-b"}, acceptanceTestNow)
	}
	fixSummary := func(r *AcceptanceReport) { r.Summary = summarizeAcceptance(r.Scenarios) }

	cases := map[string]func(*AcceptanceReport){
		"pass without evidence": func(r *AcceptanceReport) {
			r.Scenarios[0].Verdict = VerdictPass
			fixSummary(r)
		},
		"pass with blank evidence": func(r *AcceptanceReport) {
			r.Scenarios[0].Verdict = VerdictPass
			r.Scenarios[0].Evidence = []string{"  "}
			fixSummary(r)
		},
		"unknown scenario": func(r *AcceptanceReport) {
			r.Scenarios[0].ID = "made-up"
		},
		"missing scenario": func(r *AcceptanceReport) {
			r.Scenarios = r.Scenarios[:len(r.Scenarios)-1]
			fixSummary(r)
		},
		"duplicate scenario": func(r *AcceptanceReport) {
			r.Scenarios[1].ID = r.Scenarios[0].ID
		},
		"summary disagrees": func(r *AcceptanceReport) {
			r.Summary.Pass = 9
			r.Summary.Overall = VerdictPass
		},
		"bad verdict": func(r *AcceptanceReport) {
			r.Scenarios[0].Verdict = "PROBABLY"
			fixSummary(r)
		},
		"bad schema": func(r *AcceptanceReport) {
			r.Schema = "scarlix.fabric-acceptance/v99"
		},
		"bad mode": func(r *AcceptanceReport) {
			r.Mode = "vibes"
		},
		"no hosts": func(r *AcceptanceReport) {
			r.Hosts = nil
		},
	}
	for name, mutate := range cases {
		report := base()
		mutate(&report)
		if err := report.Validate(); err == nil {
			t.Fatalf("%s: dishonest report accepted", name)
		}
		if _, err := MarshalAcceptanceReport(report); err == nil {
			t.Fatalf("%s: dishonest report marshalled", name)
		}
	}

	// A simulation claiming a two-host PASS is the exact masquerade the
	// matrix exists to prevent.
	sim := NewAcceptanceTemplate(AcceptanceSimulation, []string{"sim-node-a"}, acceptanceTestNow)
	for i, res := range sim.Scenarios {
		if res.ID == "iroh-two-host" {
			sim.Scenarios[i].Verdict = VerdictPass
			sim.Scenarios[i].Evidence = []string{"trust me"}
		}
	}
	fixSummary(&sim)
	if err := sim.Validate(); err == nil {
		t.Fatal("simulation two-host PASS accepted")
	}

	// The same PASS with evidence is legitimate in a two-host report.
	twoHost := base()
	for i, res := range twoHost.Scenarios {
		if res.ID == "iroh-two-host" {
			twoHost.Scenarios[i].Verdict = VerdictPass
			twoHost.Scenarios[i].Evidence = []string{"direct QUIC host-a->host-b, relay disabled, poll observed 2026-12-20"}
		}
	}
	fixSummary(&twoHost)
	if err := twoHost.Validate(); err != nil {
		t.Fatalf("legitimate two-host PASS rejected: %v", err)
	}
}

func TestAcceptanceParseRejectsTamperedJSON(t *testing.T) {
	report := NewAcceptanceTemplate(AcceptanceTwoHost, []string{"host-a", "host-b"}, acceptanceTestNow)
	data, err := MarshalAcceptanceReport(report)
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(data), `"overall": "UNVERIFIED"`, `"overall": "PASS"`, 1)
	if tampered == string(data) {
		t.Fatal("tamper did not apply")
	}
	if _, err := ParseAcceptanceReport([]byte(tampered)); err == nil {
		t.Fatal("tampered overall PASS accepted")
	}
	if _, err := ParseAcceptanceReport([]byte(`{"schema":"x","surprise":true}`)); err == nil {
		t.Fatal("unknown fields accepted")
	}
}
