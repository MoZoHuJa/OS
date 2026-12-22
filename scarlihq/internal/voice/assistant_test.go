package voice

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeAssistant struct {
	reply string
	calls int
}

func (f *fakeAssistant) Ask(_ context.Context, _, _, _, _ string) (string, error) {
	f.calls++
	return f.reply, nil
}

type fakeMemory struct {
	calls   int
	profile string
	content string
}

func (f *fakeMemory) CaptureVoice(_ context.Context, profile, _, content, _ string) (string, string, error) {
	f.calls++
	f.profile, f.content = profile, content
	return "mem-0123456789abcdef", "pending", nil
}

type fakeWake struct{ res WakeResult }

func (f fakeWake) DetectWake(_ context.Context, req WakeRequest) (WakeResult, error) {
	if req.Phrase != "hej scarlix" {
		return WakeResult{}, errors.New("phrase not from config")
	}
	return f.res, nil
}

func assistantConfig(t *testing.T) Config {
	t.Helper()
	c := testConfig(t)
	c.AssistantModel = "scarlix-default"
	c.WakePhrase = "hej scarlix"
	grant := c.Profiles["morena"]
	grant.Capabilities = append(grant.Capabilities,
		CapabilityAssistant, CapabilityMemoryCapture, CapabilityWake)
	grant.ConsentToMemoryCapture = true
	grant.ConsentToWake = true
	c.Profiles["morena"] = grant
	return c
}

func TestAssistantConfigValidation(t *testing.T) {
	if err := assistantConfig(t).Validate(); err != nil {
		t.Fatalf("valid assistant config refused: %v", err)
	}
	bad := []func(*Config){
		func(c *Config) { c.AssistantModel = "" },
		func(c *Config) { c.AssistantModel = "https://cloud.example/model" },
		func(c *Config) { c.WakePhrase = "" },
		func(c *Config) { c.WakePhrase = " hej scarlix " },
		func(c *Config) {
			g := c.Profiles["syn"]
			g.ConsentToMemoryCapture = true // no capability
			c.Profiles["syn"] = g
		},
		func(c *Config) {
			g := c.Profiles["syn"]
			g.ConsentToWake = true // no capability
			c.Profiles["syn"] = g
		},
	}
	for i, mutate := range bad {
		c := assistantConfig(t)
		mutate(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("bad assistant config %d accepted", i)
		}
	}
}

func TestAssistantTurnRules(t *testing.T) {
	ctx := context.Background()
	req := AssistantTurnRequest{Language: "sk", ModelID: "sk-asr-a", Audio: []byte("x")}

	// No assistant wired: refuse before transcription spends anything.
	svc := &Service{Cfg: assistantConfig(t), Transcriber: fakeASR{text: "koľko je hodín"}}
	if _, err := svc.AssistantTurn(ctx, "morena", req); !errors.Is(err, ErrAssistantUnavailable) {
		t.Fatalf("no assistant: %v", err)
	}
	// syn lacks voice.assistant.
	svc.Assistant = &fakeAssistant{reply: "Je päť hodín."}
	if _, err := svc.AssistantTurn(ctx, "syn", req); err == nil {
		t.Fatal("syn without assistant capability passed")
	}
	// Capture requested but Memory not wired: refuse up front.
	captureReq := req
	captureReq.CaptureToMemory = true
	if _, err := svc.AssistantTurn(ctx, "morena", captureReq); !errors.Is(err, ErrMemoryUnavailable) {
		t.Fatalf("capture without memory: %v", err)
	}
	// Full turn with capture (pending) and synthesized reply.
	mem := &fakeMemory{}
	svc.Memory = mem
	svc.Synthesizer = fakeTTS{}
	full := captureReq
	full.SynthesizeReply = true
	full.VoiceID = "sk-voice-a"
	turn, err := svc.AssistantTurn(ctx, "morena", full)
	if err != nil {
		t.Fatalf("full turn: %v", err)
	}
	if turn.Reply != "Je päť hodín." || turn.MemoryStatus != "pending" ||
		turn.MemoryRecordID == "" || turn.Speech == nil {
		t.Fatalf("turn result: %+v", turn)
	}
	if mem.calls != 1 || mem.profile != "morena" ||
		!strings.Contains(mem.content, "koľko je hodín") {
		t.Fatalf("capture: %+v", mem)
	}
	// Capture without consent refuses even with capability+memory:
	// revoke consent in a copy.
	c := assistantConfig(t)
	g := c.Profiles["morena"]
	g.ConsentToMemoryCapture = false
	c.Profiles["morena"] = g
	svc2 := &Service{Cfg: c, Transcriber: fakeASR{text: "ahoj"},
		Assistant: &fakeAssistant{reply: "ahoj"}, Memory: &fakeMemory{}}
	if _, err := svc2.AssistantTurn(ctx, "morena", captureReq); err == nil ||
		!strings.Contains(err.Error(), "consent") {
		t.Fatalf("capture without consent: %v", err)
	}
	// Synthesize requested but no TTS engine: refuse before asking.
	svc3 := &Service{Cfg: assistantConfig(t), Transcriber: fakeASR{text: "ahoj"},
		Assistant: &fakeAssistant{reply: "ahoj"}}
	synthReq := req
	synthReq.SynthesizeReply = true
	synthReq.VoiceID = "sk-voice-a"
	if _, err := svc3.AssistantTurn(ctx, "morena", synthReq); !errors.Is(err, ErrEngineUnavailable) {
		t.Fatalf("synthesize without engine: %v", err)
	}
	if svc3.Assistant.(*fakeAssistant).calls != 0 {
		t.Fatal("assistant was asked despite upfront refusal")
	}
}

func TestWakeRules(t *testing.T) {
	ctx := context.Background()
	svc := &Service{Cfg: assistantConfig(t)}
	// No detector selected: wake_unavailable, fail-closed.
	if _, err := svc.Wake(ctx, "morena", "sk", []byte("x")); !errors.Is(err, ErrWakeUnavailable) {
		t.Fatalf("no detector: %v", err)
	}
	svc.WakeDetector = fakeWake{res: WakeResult{Detected: true, Confidence: 0.9, SpeechStartMS: 100, SpeechEndMS: 900}}
	res, err := svc.Wake(ctx, "morena", "sk", []byte("x"))
	if err != nil || !res.Detected {
		t.Fatalf("wake: %+v %v", res, err)
	}
	// syn has neither capability nor consent.
	if _, err := svc.Wake(ctx, "syn", "sk", []byte("x")); err == nil {
		t.Fatal("syn wake passed without capability/consent")
	}
	// Oversized clip and invalid detector result refuse.
	if _, err := svc.Wake(ctx, "morena", "sk", make([]byte, MaxWakeAudioBytes+1)); err == nil {
		t.Fatal("oversized wake clip accepted")
	}
	svc.WakeDetector = fakeWake{res: WakeResult{Detected: true, Confidence: 1.5}}
	if _, err := svc.Wake(ctx, "morena", "sk", []byte("x")); err == nil {
		t.Fatal("invalid detector result accepted")
	}
}

func TestGatewayAssistantPerProfileKey(t *testing.T) {
	var gotAuth, gotModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel = body.Model
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": "Ahoj."}}},
		})
	}))
	defer srv.Close()

	gw, err := NewGatewayAssistant(srv.URL, map[string]string{"morena": "morena-key"})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := gw.Ask(context.Background(), "morena", "scarlix-default", "sk", "ahoj")
	if err != nil || reply != "Ahoj." {
		t.Fatalf("ask: %q %v", reply, err)
	}
	if gotAuth != "Bearer morena-key" || gotModel != "scarlix-default" {
		t.Fatalf("gateway call auth=%q model=%q", gotAuth, gotModel)
	}
	// No key for the profile: refuse, never a master key.
	if _, err := gw.Ask(context.Background(), "syn", "scarlix-default", "sk", "ahoj"); err == nil {
		t.Fatal("ask without per-profile key passed")
	}
	// Cloud URL refused at construction.
	if _, err := NewGatewayAssistant("http://example.com:8090", map[string]string{"morena": "k"}); err == nil {
		t.Fatal("cloud gateway URL accepted")
	}
	if _, err := NewGatewayAssistant(srv.URL, nil); err == nil {
		t.Fatal("empty key set accepted")
	}
}
