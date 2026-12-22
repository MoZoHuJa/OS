package voice

// Slice D: wiring the voice service to the rest of ScarliHQ —
// the own gateway (assistant turns), Memory (capture) and the
// wake/VAD boundary. Everything stays opt-in and fail-closed:
//
//   - an assistant turn needs voice.transcribe + voice.assistant
//     in the root-owned config and the declared assistant_model;
//     the reply comes through the gateway with the profile's own
//     key, so budget, tier routing and content-free audit apply
//     exactly as for any other inference call — no master key,
//     no cloud fallback, no caller-supplied model or URL;
//   - Memory capture is a separate capability AND a separate
//     consent, both from the config; a captured turn lands
//     sensitive/pending in Memory and becomes recallable only
//     after the owner/admin approval there — the voice service
//     never approves its own capture;
//   - wake/VAD is an interface only. No detector is selected
//     (that measurement belongs to the hardware test, like the
//     ASR/TTS engine choice), wake listening needs its own
//     capability + consent + declared phrase, and without a
//     detector wired in it refuses wake_unavailable;
//   - risky commands keep the slice C approval gate; main wires
//     it to the Agent Kernel grant registry (voice.command grant
//     held by the declared agent, owned by the profile).
//
// Audit stays content-free: identity, action, model and decision
// flags — never transcript, reply or audio.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	AssistantUnavailable = "assistant_unavailable"
	MemoryUnavailable    = "memory_unavailable"
	WakeUnavailable      = "wake_unavailable"
)

var (
	ErrAssistantUnavailable = errors.New("voice: " + AssistantUnavailable)
	ErrMemoryUnavailable    = errors.New("voice: " + MemoryUnavailable)
	ErrWakeUnavailable      = errors.New("voice: " + WakeUnavailable)
)

// Assistant is the chat surface behind an assistant turn. In
// production it is the own gateway (GatewayAssistant below);
// model is the config-declared alias, profile the authenticated
// owner whose key and budget the call spends.
type Assistant interface {
	Ask(ctx context.Context, profile, model, language, text string) (string, error)
}

// MemoryCapture stores one voice turn in Memory. The production
// adapter (main) writes it sensitive/pending through the Memory
// capture pipeline; it returns the record id and its status.
type MemoryCapture interface {
	CaptureVoice(ctx context.Context, profile, title, content, source string) (recordID, status string, err error)
}

// WakeRequest is one short clip offered for wake/VAD detection.
// Phrase is the config-declared wake phrase; a caller can never
// supply or change it.
type WakeRequest struct {
	Profile  string
	Language string
	Phrase   string
	Audio    []byte
}

// WakeResult is the detector verdict. Speech bounds are
// milliseconds into the clip; they describe where speech is,
// never what was said.
type WakeResult struct {
	Detected      bool
	Confidence    float64 // 0..1, detector-reported
	SpeechStartMS int
	SpeechEndMS   int
}

// WakeDetector is implemented by the wake/VAD engine chosen
// after the hardware measurement. None is selected in slice D.
type WakeDetector interface {
	DetectWake(ctx context.Context, req WakeRequest) (WakeResult, error)
}

// AssistantTurnRequest is one spoken turn. CaptureToMemory and
// SynthesizeReply are requests, not grants: capability and
// consent from the config decide, exactly like recording storage.
type AssistantTurnRequest struct {
	Language        string
	ModelID         string // ASR inventory id
	Audio           []byte
	StoreRecording  bool
	CaptureToMemory bool
	SynthesizeReply bool
	VoiceID         string // TTS inventory id, required to synthesize
}

// AssistantTurnResult is the completed turn. MemoryStatus is the
// Memory record status (pending until approved there).
type AssistantTurnResult struct {
	Transcript     Transcript
	Reply          string
	Speech         *Speech
	MemoryRecordID string
	MemoryStatus   string
}

// AssistantTurn runs transcribe -> gateway assistant -> optional
// Memory capture -> optional synthesized reply. Every gate is
// checked before the first side effect: a turn that would refuse
// at capture or synthesis never spends inference first.
func (s *Service) AssistantTurn(ctx context.Context, profile string, req AssistantTurnRequest) (AssistantTurnResult, error) {
	grant := s.Cfg.Profiles[profile]
	id := s.Cfg.IdentityFor(profile)
	for _, cap := range []string{CapabilityTranscribe, CapabilityAssistant} {
		if err := id.require(cap); err != nil {
			return AssistantTurnResult{}, s.refuse(profile, "assistant", s.Cfg.AssistantModel, err)
		}
	}
	if s.Cfg.AssistantModel == "" {
		return AssistantTurnResult{}, s.refuse(profile, "assistant", "",
			fmt.Errorf("%w: no assistant_model declared in the voice config", ErrVoice))
	}
	if s.Assistant == nil {
		return AssistantTurnResult{}, s.refuse(profile, "assistant", s.Cfg.AssistantModel,
			fmt.Errorf("%w: no gateway assistant wired (declare gateway keys for the voice service)", ErrAssistantUnavailable))
	}
	if req.CaptureToMemory {
		if err := id.require(CapabilityMemoryCapture); err != nil {
			return AssistantTurnResult{}, s.refuse(profile, "assistant", s.Cfg.AssistantModel, err)
		}
		if !grant.ConsentToMemoryCapture {
			return AssistantTurnResult{}, s.refuse(profile, "assistant", s.Cfg.AssistantModel,
				fmt.Errorf("%w: memory capture requires explicit profile consent in the config", ErrVoice))
		}
		if s.Memory == nil {
			return AssistantTurnResult{}, s.refuse(profile, "assistant", s.Cfg.AssistantModel,
				fmt.Errorf("%w: Memory is not enabled, capture cannot be stored", ErrMemoryUnavailable))
		}
	}
	if req.SynthesizeReply {
		if err := id.require(CapabilitySynthesize); err != nil {
			return AssistantTurnResult{}, s.refuse(profile, "assistant", s.Cfg.AssistantModel, err)
		}
		if s.Synthesizer == nil {
			return AssistantTurnResult{}, s.refuse(profile, "assistant", s.Cfg.AssistantModel,
				fmt.Errorf("%w: no TTS engine wired (decided by the Slovak hardware test)", ErrEngineUnavailable))
		}
		if _, ok := s.Cfg.ttsVoice(req.VoiceID); !ok {
			return AssistantTurnResult{}, s.refuse(profile, "assistant", s.Cfg.AssistantModel,
				fmt.Errorf("%w: voice %q is not in the licence inventory", ErrVoice, req.VoiceID))
		}
	}

	tr, err := s.Transcribe(ctx, profile, req.Language, req.ModelID, req.Audio, req.StoreRecording)
	if err != nil {
		return AssistantTurnResult{}, err
	}
	if strings.TrimSpace(tr.Text) == "" {
		return AssistantTurnResult{}, s.refuse(profile, "assistant", s.Cfg.AssistantModel,
			fmt.Errorf("%w: empty transcript, nothing to ask", ErrVoice))
	}
	reply, err := s.Assistant.Ask(ctx, profile, s.Cfg.AssistantModel, req.Language, tr.Text)
	if err != nil {
		return AssistantTurnResult{}, s.refuse(profile, "assistant", s.Cfg.AssistantModel, err)
	}
	if strings.TrimSpace(reply) == "" {
		return AssistantTurnResult{}, s.refuse(profile, "assistant", s.Cfg.AssistantModel,
			fmt.Errorf("%w: assistant returned an empty reply", ErrVoice))
	}
	out := AssistantTurnResult{Transcript: tr, Reply: reply}
	if req.CaptureToMemory {
		content := "Používateľ: " + tr.Text + "\nAsistent: " + reply
		recordID, status, err := s.Memory.CaptureVoice(ctx, profile,
			"Hlasový rozhovor", content, "voice:assistant")
		if err != nil {
			return AssistantTurnResult{}, s.refuse(profile, "assistant", s.Cfg.AssistantModel,
				fmt.Errorf("voice: memory capture failed: %w", err))
		}
		out.MemoryRecordID, out.MemoryStatus = recordID, status
	}
	if req.SynthesizeReply {
		sp, err := s.Synthesize(ctx, profile, req.Language, req.VoiceID, reply)
		if err != nil {
			return AssistantTurnResult{}, err
		}
		out.Speech = &sp
	}
	s.audit(AuditRecord{Profile: profile, Action: "assistant", ModelID: s.Cfg.AssistantModel,
		Stored: tr.Stored, Decision: "ok",
		Reason: fmt.Sprintf("captured=%v synthesized=%v", req.CaptureToMemory, req.SynthesizeReply)})
	return out, nil
}

// Wake runs one clip through the wake/VAD detector. Listening
// needs the voice.wake capability AND consent_to_wake in the
// config AND the declared phrase; without a detector it refuses
// wake_unavailable — no engine is selected before measurement.
func (s *Service) Wake(ctx context.Context, profile, language string, audio []byte) (WakeResult, error) {
	grant := s.Cfg.Profiles[profile]
	if err := s.Cfg.IdentityFor(profile).require(CapabilityWake); err != nil {
		return WakeResult{}, s.refuse(profile, "wake", "", err)
	}
	if !grant.ConsentToWake {
		return WakeResult{}, s.refuse(profile, "wake", "",
			fmt.Errorf("%w: wake listening requires explicit profile consent in the config", ErrVoice))
	}
	if s.Cfg.WakePhrase == "" {
		return WakeResult{}, s.refuse(profile, "wake", "",
			fmt.Errorf("%w: no wake_phrase declared in the voice config", ErrVoice))
	}
	if !langRe.MatchString(language) {
		return WakeResult{}, s.refuse(profile, "wake", "",
			fmt.Errorf("%w: bad language %q", ErrVoice, language))
	}
	if len(audio) == 0 || len(audio) > MaxWakeAudioBytes {
		return WakeResult{}, s.refuse(profile, "wake", "",
			fmt.Errorf("%w: wake clip must be 1..%d bytes", ErrVoice, MaxWakeAudioBytes))
	}
	if s.WakeDetector == nil {
		return WakeResult{}, s.refuse(profile, "wake", "",
			fmt.Errorf("%w: no wake/VAD detector wired (chosen by the hardware measurement)", ErrWakeUnavailable))
	}
	res, err := s.WakeDetector.DetectWake(ctx, WakeRequest{
		Profile: profile, Language: language, Phrase: s.Cfg.WakePhrase, Audio: audio,
	})
	if err != nil {
		return WakeResult{}, s.refuse(profile, "wake", "", err)
	}
	if res.Confidence < 0 || res.Confidence > 1 ||
		res.SpeechStartMS < 0 || res.SpeechEndMS < res.SpeechStartMS ||
		(res.Detected && res.SpeechEndMS == res.SpeechStartMS) {
		return WakeResult{}, s.refuse(profile, "wake", "",
			fmt.Errorf("%w: detector returned an invalid result", ErrVoice))
	}
	s.audit(AuditRecord{Profile: profile, Action: "wake", Decision: "ok",
		Reason: fmt.Sprintf("detected=%v", res.Detected)})
	return res, nil
}

// --- gateway assistant adapter ---------------------------------------------

// localOnlyURL mirrors the Memory adapter rule: voice traffic
// never leaves the house; a cloud URL is a named refusal.
func localOnlyURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Host == "" {
		return nil, fmt.Errorf("voice: %q is not an http URL", raw)
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil {
		if !ip.IsLoopback() {
			return nil, fmt.Errorf("voice: %q is not loopback — the gateway stays in the house", raw)
		}
		return u, nil
	}
	if strings.Contains(host, ".") && host != "localhost" {
		return nil, fmt.Errorf("voice: %q is not a local service name — the gateway stays in the house", raw)
	}
	return u, nil
}

// GatewayAssistant asks through the own ScarliHQ gateway
// (/v1/chat/completions) with the profile's own key, so budget,
// tier failover and content-free audit apply. The key is supplied
// per profile by the wiring — never a master key.
type GatewayAssistant struct {
	Base   string // http://127.0.0.1:8090
	Keys   map[string]string
	Client *http.Client
}

func NewGatewayAssistant(base string, keys map[string]string) (*GatewayAssistant, error) {
	if _, err := localOnlyURL(base); err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("voice: no per-profile gateway keys configured")
	}
	return &GatewayAssistant{
		Base: strings.TrimRight(base, "/"), Keys: keys,
		Client: &http.Client{
			Timeout:   120 * time.Second,
			Transport: &http.Transport{Proxy: nil},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func (g *GatewayAssistant) Ask(ctx context.Context, profile, model, language, text string) (string, error) {
	key := g.Keys[profile]
	if key == "" {
		return "", fmt.Errorf("voice: no gateway key configured for profile %q (assistant is per-profile, never a master key)", profile)
	}
	raw, _ := json.Marshal(map[string]interface{}{
		"model": model,
		"messages": []map[string]string{
			{"role": "system", "content": "Si hlasový asistent domácnosti ScarLiXoS. Odpovedaj stručne a vecne v jazyku používateľa (" + language + ")."},
			{"role": "user", "content": text},
		},
		"stream": false,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.Base+"/v1/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := g.Client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("voice: gateway chat HTTP %d", resp.StatusCode)
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &out); err != nil || len(out.Choices) == 0 ||
		strings.TrimSpace(out.Choices[0].Message.Content) == "" {
		return "", fmt.Errorf("voice: gateway chat response carries no reply")
	}
	return out.Choices[0].Message.Content, nil
}
