// Package voice is the v21.6 slice A ASR/TTS contract
// (roadmap §3.6, decision 14B).
//
// No engine or model is selected here. sherpa-onnx and
// whisper.cpp remain candidates until the Slovak test set in
// testdata is measured on real recordings and hardware; this
// package only fixes the typed boundary both candidates must
// satisfy, plus the privacy and approval rules around it:
// recordings are not stored by default, storage needs explicit
// profile consent, and a risky voice command is a proposal that
// still needs approval before it may act.
package voice

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

const (
	CapabilityTranscribe    = "voice.transcribe"
	CapabilitySynthesize    = "voice.synthesize"
	CapabilityCommand       = "voice.command"
	CapabilityAssistant     = "voice.assistant"
	CapabilityMemoryCapture = "voice.memory.capture"
	CapabilityWake          = "voice.wake"

	// MaxAudioBytes bounds one transcription request. Streaming
	// wake/VAD sessions get their own contract in a later slice.
	MaxAudioBytes = 25 << 20
	// MaxTextRunes bounds one synthesis request.
	MaxTextRunes = 4000
	// MaxWakeAudioBytes bounds one wake/VAD clip. Wake listening is
	// short-clip detection, never an open-ended recording stream.
	MaxWakeAudioBytes = 5 << 20
)

var ErrVoice = errors.New("voice: request refused")

// Identity is the authenticated profile behind a voice request.
// Capabilities are closed strings granted per profile; a voice
// request never carries an admin token or a shell command.
type Identity struct {
	ProfileID    string
	Capabilities map[string]bool
}

func (id Identity) require(capability string) error {
	if strings.TrimSpace(id.ProfileID) == "" {
		return fmt.Errorf("%w: profile identity required", ErrVoice)
	}
	if !id.Capabilities[capability] {
		return fmt.Errorf("%w: profile %q lacks capability %s", ErrVoice, id.ProfileID, capability)
	}
	return nil
}

// TranscriptionRequest is one ASR job. ModelID names a manifest-
// verified model chosen by the operator; it is never a path or a
// download URL supplied by the caller.
type TranscriptionRequest struct {
	Identity       Identity
	Language       string // BCP-47-ish tag; "sk" for the Slovak test
	ModelID        string
	Audio          []byte
	StoreRecording bool // default false: audio is discarded
	ConsentToStore bool // explicit profile consent, required to store
}

// Transcript is the ASR result. Stored reports whether the audio
// was retained; it can be true only with consent (see Validate).
type Transcript struct {
	Text       string
	Language   string
	Confidence float64 // 0..1, engine-reported; 0 means unreported
	Stored     bool
}

// Validate checks the request fail-closed before any engine runs.
func (r TranscriptionRequest) Validate() error {
	if err := r.Identity.require(CapabilityTranscribe); err != nil {
		return err
	}
	if strings.TrimSpace(r.Language) == "" || strings.TrimSpace(r.ModelID) == "" {
		return fmt.Errorf("%w: language and model id are required", ErrVoice)
	}
	if len(r.Audio) == 0 || len(r.Audio) > MaxAudioBytes {
		return fmt.Errorf("%w: audio must be 1..%d bytes", ErrVoice, MaxAudioBytes)
	}
	if r.StoreRecording && !r.ConsentToStore {
		return fmt.Errorf("%w: storing a recording requires explicit profile consent", ErrVoice)
	}
	return nil
}

// SynthesisRequest is one TTS job. VoiceID names an operator-
// installed voice from a verified manifest, never a file path.
type SynthesisRequest struct {
	Identity Identity
	Language string
	VoiceID  string
	Text     string
}

// Speech is the TTS result.
type Speech struct {
	Audio     []byte
	MediaType string
}

// Validate checks the request fail-closed before any engine runs.
func (r SynthesisRequest) Validate() error {
	if err := r.Identity.require(CapabilitySynthesize); err != nil {
		return err
	}
	if strings.TrimSpace(r.Language) == "" || strings.TrimSpace(r.VoiceID) == "" {
		return fmt.Errorf("%w: language and voice id are required", ErrVoice)
	}
	if n := len([]rune(strings.TrimSpace(r.Text))); n == 0 || n > MaxTextRunes {
		return fmt.Errorf("%w: text must be 1..%d runes", ErrVoice, MaxTextRunes)
	}
	return nil
}

// Transcriber is implemented by the ASR engine chosen after the
// Slovak test (sherpa-onnx or whisper.cpp candidate).
type Transcriber interface {
	Transcribe(ctx context.Context, req TranscriptionRequest) (Transcript, error)
}

// Synthesizer is implemented by the TTS engine chosen after the
// Slovak test.
type Synthesizer interface {
	Synthesize(ctx context.Context, req SynthesisRequest) (Speech, error)
}

// CommandRisk classifies what a voice command would do.
type CommandRisk string

const (
	RiskReadOnly CommandRisk = "read-only"
	RiskRisky    CommandRisk = "risky"
)

// CommandProposal is a voice command after transcription. It is a
// proposal, not an action: a risky command may proceed only with
// an approval recorded by the Agent Kernel approval gate.
type CommandProposal struct {
	Identity  Identity
	Intent    string
	Risk      CommandRisk
	Approved  bool
	AuditNote string // identity/capability/decision summary, no audio
}

// Validate checks identity, capability and the approval rule.
func (p CommandProposal) Validate() error {
	if err := p.Identity.require(CapabilityCommand); err != nil {
		return err
	}
	if strings.TrimSpace(p.Intent) == "" {
		return fmt.Errorf("%w: command intent is required", ErrVoice)
	}
	switch p.Risk {
	case RiskReadOnly:
		return nil
	case RiskRisky:
		if !p.Approved {
			return fmt.Errorf("%w: risky voice command requires approval", ErrVoice)
		}
		return nil
	default:
		return fmt.Errorf("%w: unknown command risk %q", ErrVoice, p.Risk)
	}
}
