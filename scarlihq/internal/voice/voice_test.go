package voice

import "testing"

func identity(capability string) Identity {
	return Identity{ProfileID: "operator", Capabilities: map[string]bool{capability: true}}
}

func TestTranscriptionConsentAndCapability(t *testing.T) {
	req := TranscriptionRequest{
		Identity: identity(CapabilityTranscribe), Language: "sk",
		ModelID: "operator-chosen-asr", Audio: []byte{1, 2, 3},
	}
	if err := req.Validate(); err != nil {
		t.Fatalf("valid request refused: %v", err)
	}
	req.StoreRecording = true
	if err := req.Validate(); err == nil {
		t.Fatal("storing without consent must be refused")
	}
	req.ConsentToStore = true
	if err := req.Validate(); err != nil {
		t.Fatalf("storing with consent refused: %v", err)
	}
	req.Identity = identity(CapabilitySynthesize)
	if err := req.Validate(); err == nil {
		t.Fatal("wrong capability must be refused")
	}
}

func TestSynthesisBounds(t *testing.T) {
	req := SynthesisRequest{
		Identity: identity(CapabilitySynthesize), Language: "sk",
		VoiceID: "operator-chosen-voice", Text: "Dobrý deň.",
	}
	if err := req.Validate(); err != nil {
		t.Fatalf("valid request refused: %v", err)
	}
	req.Text = ""
	if err := req.Validate(); err == nil {
		t.Fatal("empty text must be refused")
	}
}

func TestRiskyCommandNeedsApproval(t *testing.T) {
	p := CommandProposal{Identity: identity(CapabilityCommand),
		Intent: "switch-mode", Risk: RiskRisky}
	if err := p.Validate(); err == nil {
		t.Fatal("risky command without approval must be refused")
	}
	p.Approved = true
	if err := p.Validate(); err != nil {
		t.Fatalf("approved risky command refused: %v", err)
	}
	p.Risk = "unknown"
	if err := p.Validate(); err == nil {
		t.Fatal("unknown risk must be refused")
	}
}

func TestSlovakTestSetFixture(t *testing.T) {
	set, err := LoadSlovakTestSet()
	if err != nil {
		t.Fatalf("fixture: %v", err)
	}
	if len(set.Cases) < 10 {
		t.Fatalf("cases=%d, want at least 10", len(set.Cases))
	}
}

func TestWordErrorRatePreservesDiacritics(t *testing.T) {
	if got := WordErrorRate("Zapni svetlo v obývačke.", "zapni svetlo v obývačke"); got != 0 {
		t.Fatalf("identical WER=%v, want 0", got)
	}
	if got := WordErrorRate("žltý čaj", "zlty caj"); got != 1 {
		t.Fatalf("stripped-diacritics WER=%v, want 1", got)
	}
	if got := WordErrorRate("jedna dva tri štyri", "jedna dva tri"); got != 0.25 {
		t.Fatalf("deletion WER=%v, want 0.25", got)
	}
	if got := WordErrorRate("", "čokoľvek"); got != 1 {
		t.Fatalf("empty reference WER=%v, want 1", got)
	}
}
