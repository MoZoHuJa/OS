package voice

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeASR struct{ text string }

func (f fakeASR) Transcribe(_ context.Context, req TranscriptionRequest) (Transcript, error) {
	return Transcript{Text: f.text, Language: req.Language, Confidence: 0.9}, nil
}

// echoASR returns the fixture reference for the audio payload,
// which the test sets to the case ID — a perfect engine.
type echoASR struct{ refs map[string]string }

func (f echoASR) Transcribe(_ context.Context, req TranscriptionRequest) (Transcript, error) {
	return Transcript{Text: f.refs[string(req.Audio)], Language: req.Language}, nil
}

type fakeTTS struct{}

func (fakeTTS) Synthesize(_ context.Context, req SynthesisRequest) (Speech, error) {
	return Speech{Audio: []byte("audio:" + req.Text), MediaType: "audio/wav"}, nil
}

func testConfig(t *testing.T) Config {
	t.Helper()
	return Config{
		Schema: ConfigSchema,
		Profiles: map[string]ProfileGrant{
			"morena": {Capabilities: []string{CapabilityTranscribe, CapabilitySynthesize, CapabilityCommand}, ConsentToStore: true},
			"syn":    {Capabilities: []string{CapabilityTranscribe}},
		},
		ASRModels: []InventoryEntry{
			{ID: "sk-asr-a", Engine: "sherpa-onnx", Language: "sk", Licence: "Apache-2.0"},
			{ID: "sk-asr-b", Engine: "whisper.cpp", Language: "sk", Licence: "MIT"},
		},
		TTSVoices: []InventoryEntry{
			{ID: "sk-voice-a", Engine: "sherpa-onnx", Language: "sk", Licence: "CC-BY-4.0"},
		},
		StorageRoot: t.TempDir(),
	}
}

func TestConfigValidation(t *testing.T) {
	if err := testConfig(t).Validate(); err != nil {
		t.Fatalf("valid config refused: %v", err)
	}
	bad := []func(*Config){
		func(c *Config) { c.Schema = "scarlix.voice/v2" },
		func(c *Config) { c.Profiles = nil },
		func(c *Config) { c.Profiles["morena"] = ProfileGrant{Capabilities: []string{"voice.shell"}} },
		func(c *Config) {
			c.Profiles["morena"] = ProfileGrant{Capabilities: []string{CapabilityCommand, CapabilityCommand}}
		},
		func(c *Config) { c.ASRModels[0].Engine = "vosk" },
		func(c *Config) { c.ASRModels[0].Licence = "" },
		func(c *Config) { c.TTSVoices[0].Language = "SK!" },
		func(c *Config) { c.StorageRoot = "relative/path" },
	}
	for i, mutate := range bad {
		c := testConfig(t)
		mutate(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("bad config %d accepted", i)
		}
	}
}

func TestTranscribeRules(t *testing.T) {
	ctx := context.Background()
	svc := &Service{Cfg: testConfig(t)}

	// No engine wired: refuse engine_unavailable, store nothing.
	if _, err := svc.Transcribe(ctx, "morena", "sk", "sk-asr-a", []byte("x"), true); !errors.Is(err, ErrEngineUnavailable) {
		t.Fatalf("no engine: %v", err)
	}
	// Unknown profile, missing capability, unknown model, wrong
	// language all refuse before any engine.
	svc.Transcriber = fakeASR{text: "zapni svetlo"}
	for _, tc := range []struct{ profile, lang, model string }{
		{"cudzí", "sk", "sk-asr-a"},
		{"syn", "sk", "sk-asr-a"}, // has transcribe; must pass below
		{"morena", "sk", "neznámy"},
		{"morena", "en", "sk-asr-a"},
	} {
		_, err := svc.Transcribe(ctx, tc.profile, tc.lang, tc.model, []byte("x"), false)
		if tc.profile == "syn" {
			if err != nil {
				t.Errorf("syn transcribe refused: %v", err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%+v accepted", tc)
		}
	}
	// syn has no consent grant: storing refuses even though the
	// caller asks.
	if _, err := svc.Transcribe(ctx, "syn", "sk", "sk-asr-a", []byte("x"), true); err == nil ||
		!strings.Contains(err.Error(), "consent") {
		t.Fatalf("store without consent: %v", err)
	}
	// morena consented in config: stored 0600 under the profile.
	tr, err := svc.Transcribe(ctx, "morena", "sk", "sk-asr-a", []byte("zvuk"), true)
	if err != nil || !tr.Stored {
		t.Fatalf("consented store: %+v %v", tr, err)
	}
	entries, err := os.ReadDir(filepath.Join(svc.Cfg.StorageRoot, "morena"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("stored recordings: %v %v", entries, err)
	}
	info, err := entries[0].Info()
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("stored mode: %v %v", info.Mode(), err)
	}
	// Default: not stored.
	tr, err = svc.Transcribe(ctx, "morena", "sk", "sk-asr-a", []byte("zvuk"), false)
	if err != nil || tr.Stored {
		t.Fatalf("default store: %+v %v", tr, err)
	}
}

func TestSynthesizeRules(t *testing.T) {
	ctx := context.Background()
	svc := &Service{Cfg: testConfig(t)}
	if _, err := svc.Synthesize(ctx, "morena", "sk", "sk-voice-a", "ahoj"); !errors.Is(err, ErrEngineUnavailable) {
		t.Fatalf("no engine: %v", err)
	}
	svc.Synthesizer = fakeTTS{}
	if _, err := svc.Synthesize(ctx, "syn", "sk", "sk-voice-a", "ahoj"); err == nil {
		t.Fatal("syn lacks synthesize capability but passed")
	}
	sp, err := svc.Synthesize(ctx, "morena", "sk", "sk-voice-a", "ahoj")
	if err != nil || string(sp.Audio) != "audio:ahoj" {
		t.Fatalf("synthesize: %+v %v", sp, err)
	}
}

func TestCommandApprovalGate(t *testing.T) {
	svc := &Service{Cfg: testConfig(t)}
	if _, err := svc.Command("morena", "koľko je hodín", RiskReadOnly); err != nil {
		t.Fatalf("read-only refused: %v", err)
	}
	// Risky without a gate refuses; the caller cannot self-approve.
	if _, err := svc.Command("morena", "vymaž zálohy", RiskRisky); err == nil {
		t.Fatal("risky command passed without approval gate")
	}
	svc.Approver = func(CommandProposal) bool { return false }
	if _, err := svc.Command("morena", "vymaž zálohy", RiskRisky); err == nil {
		t.Fatal("risky command passed despite gate refusal")
	}
	svc.Approver = func(p CommandProposal) bool { return p.Intent == "vymaž zálohy" }
	p, err := svc.Command("morena", "vymaž zálohy", RiskRisky)
	if err != nil || !p.Approved {
		t.Fatalf("approved risky command: %+v %v", p, err)
	}
	if _, err := svc.Command("syn", "koľko je hodín", RiskReadOnly); err == nil {
		t.Fatal("syn lacks command capability but passed")
	}
	if _, err := svc.Command("morena", "niečo", CommandRisk("extreme")); err == nil {
		t.Fatal("unknown risk accepted")
	}
}

func TestEvaluateHarnessAndCompare(t *testing.T) {
	ctx := context.Background()
	set, err := LoadSlovakTestSet()
	if err != nil {
		t.Fatal(err)
	}
	refs := map[string]string{}
	recordings := map[string][]byte{}
	for _, c := range set.Cases {
		refs[c.ID] = c.Reference
		recordings[c.ID] = []byte(c.ID)
	}
	svc := &Service{Cfg: testConfig(t), Transcriber: echoASR{refs: refs}}

	perfect, err := svc.Evaluate(ctx, "morena", "sk-asr-a", recordings)
	if err != nil {
		t.Fatal(err)
	}
	if !perfect.Complete || perfect.MeanWER != 0 || perfect.Engine != "sherpa-onnx" {
		t.Fatalf("perfect report: %+v", perfect)
	}
	if len(perfect.CategoryWER) == 0 {
		t.Fatal("category WER missing")
	}

	// Incomplete: missing cases are named, report not complete.
	partial := map[string][]byte{set.Cases[0].ID: []byte(set.Cases[0].ID)}
	inc, err := svc.Evaluate(ctx, "morena", "sk-asr-b", partial)
	if err != nil || inc.Complete || len(inc.MissingCases) != len(set.Cases)-1 {
		t.Fatalf("incomplete report: %+v %v", inc, err)
	}
	// Unknown case ID refuses the whole run.
	if _, err := svc.Evaluate(ctx, "morena", "sk-asr-a", map[string][]byte{"nope": []byte("x")}); err == nil {
		t.Fatal("unknown fixture case accepted")
	}

	// A bad engine: every hypothesis empty-ish.
	svc.Transcriber = fakeASR{text: "neviem"}
	bad, err := svc.Evaluate(ctx, "morena", "sk-asr-b", recordings)
	if err != nil || !bad.Complete || bad.MeanWER < 0.5 {
		t.Fatalf("bad report: %+v %v", bad, err)
	}
	winner, reason := CompareReports(perfect, bad)
	if winner != "sherpa-onnx" {
		t.Fatalf("compare: %q %s", winner, reason)
	}
	if winner, _ := CompareReports(perfect, inc); winner != "" {
		t.Fatalf("incomplete report decided: %q", winner)
	}
	close := bad
	close.Engine = "whisper.cpp"
	close.MeanWER = perfect.MeanWER + 0.01
	if winner, _ := CompareReports(perfect, close); winner != "" {
		t.Fatalf("within-margin reports decided: %q", winner)
	}
}
