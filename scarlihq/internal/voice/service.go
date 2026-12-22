package voice

// Slice C: the opt-in voice service behind the slice A contract,
// in the running process. No engine is selected here either:
// sherpa-onnx and whisper.cpp stay candidates until the Slovak
// test set is measured on real recordings and hardware. The
// service therefore ships the boundary, the rules and the
// measurement harness, and refuses fail-closed without an engine:
//
//   - the root-owned config (scarlix.voice/v1) declares, per
//     profile, the closed capability set and whether storing
//     recordings is consented to, plus the ASR model / TTS voice
//     licence inventory; anything malformed fails the whole load;
//   - a caller can never grant itself a capability or consent:
//     both come from the config, never from the request body;
//   - recordings are discarded unless the profile consented in
//     the config AND the request asks to store AND a storage root
//     is configured; a stored recording lands 0600 under
//     <storage_root>/<profile>/ and is never audited by content;
//   - a risky voice command needs the approval gate: without an
//     Approver wired in, it is refused even if the caller claims
//     approval — approval is recorded by the gate, not asserted;
//   - without a Transcriber/Synthesizer (the engine chosen after
//     the Slovak hardware test) transcribe/synthesize/evaluate
//     refuse with engine_unavailable — the deploy/media executor
//     discipline;
//   - Evaluate is the measurement harness for that test: it runs
//     the agreed Slovak fixture through a candidate engine and
//     reports per-case and per-category WER. CompareReports only
//     recommends a candidate when both reports are complete and
//     the mean WER differs by a clear margin; it never selects.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	ConfigSchema = "scarlix.voice/v1"
	EvalSchema   = "scarlix.voice-eval/v1"

	// EngineUnavailable is the stable refusal reason used while
	// no ASR/TTS engine is wired in.
	EngineUnavailable = "engine_unavailable"

	// DecisionMarginWER is the mean-WER difference a candidate
	// must beat the other by before CompareReports recommends it.
	// Below it the honest verdict is "measure more", not a coin
	// flip dressed as a decision.
	DecisionMarginWER = 0.02
)

var (
	ErrConfig = errors.New("voice: invalid config")
	// ErrEngineUnavailable marks refusals while no engine is wired.
	ErrEngineUnavailable = errors.New("voice: " + EngineUnavailable)

	idRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)
	profileRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
	langRe    = regexp.MustCompile(`^[a-z]{2,3}(-[A-Za-z0-9]{2,8})*$`)
)

var knownCapabilities = map[string]bool{
	CapabilityTranscribe:    true,
	CapabilitySynthesize:    true,
	CapabilityCommand:       true,
	CapabilityAssistant:     true,
	CapabilityMemoryCapture: true,
	CapabilityWake:          true,
}

// CandidateEngines is the closed candidate set for the Slovak
// hardware test. Naming a candidate in the config records which
// engine an inventory row belongs to; it does not select it.
var CandidateEngines = map[string]bool{
	"sherpa-onnx": true,
	"whisper.cpp": true,
}

// ProfileGrant is the root-owned per-profile voice declaration.
// Slice D consents are separate from capabilities on purpose: a
// capability says the profile may use a surface, a consent says
// family data may be retained (Memory capture, wake listening).
type ProfileGrant struct {
	Capabilities           []string `json:"capabilities"`
	ConsentToStore         bool     `json:"consent_to_store,omitempty"`
	ConsentToMemoryCapture bool     `json:"consent_to_memory_capture,omitempty"`
	ConsentToWake          bool     `json:"consent_to_wake,omitempty"`
}

// InventoryEntry is one ASR model or TTS voice the operator has
// installed from a verified manifest. The licence is declared and
// required; the engine names the candidate it belongs to.
type InventoryEntry struct {
	ID       string `json:"id"`
	Engine   string `json:"engine"`
	Language string `json:"language"`
	Licence  string `json:"licence"`
}

// Config is the root-owned voice service declaration. Slice D
// adds the assistant model alias (a gateway model id such as
// scarlix-default, never a URL or path) and the wake phrase;
// both are declared here, never supplied by a caller.
type Config struct {
	Schema         string                  `json:"schema"`
	Profiles       map[string]ProfileGrant `json:"profiles"`
	ASRModels      []InventoryEntry        `json:"asr_models,omitempty"`
	TTSVoices      []InventoryEntry        `json:"tts_voices,omitempty"`
	StorageRoot    string                  `json:"storage_root,omitempty"`
	AssistantModel string                  `json:"assistant_model,omitempty"`
	WakePhrase     string                  `json:"wake_phrase,omitempty"`
}

func (c Config) Validate() error {
	if c.Schema != ConfigSchema {
		return fmt.Errorf("%w: unknown schema %q", ErrConfig, c.Schema)
	}
	if len(c.Profiles) == 0 {
		return fmt.Errorf("%w: no profile grants declared (capabilities are declared, never guessed)", ErrConfig)
	}
	for name, grant := range c.Profiles {
		if !profileRe.MatchString(name) {
			return fmt.Errorf("%w: bad profile name %q", ErrConfig, name)
		}
		if len(grant.Capabilities) == 0 {
			return fmt.Errorf("%w: profile %s declares no capabilities", ErrConfig, name)
		}
		seen := map[string]bool{}
		for _, cap := range grant.Capabilities {
			if !knownCapabilities[cap] || seen[cap] {
				return fmt.Errorf("%w: profile %s bad or duplicate capability %q", ErrConfig, name, cap)
			}
			seen[cap] = true
		}
		if grant.ConsentToMemoryCapture && !seen[CapabilityMemoryCapture] {
			return fmt.Errorf("%w: profile %s consents to memory capture without the %s capability", ErrConfig, name, CapabilityMemoryCapture)
		}
		if grant.ConsentToWake && !seen[CapabilityWake] {
			return fmt.Errorf("%w: profile %s consents to wake listening without the %s capability", ErrConfig, name, CapabilityWake)
		}
	}
	for _, inv := range []struct {
		kind    string
		entries []InventoryEntry
	}{{"asr model", c.ASRModels}, {"tts voice", c.TTSVoices}} {
		seen := map[string]bool{}
		for _, e := range inv.entries {
			if !idRe.MatchString(e.ID) || seen[e.ID] {
				return fmt.Errorf("%w: bad or duplicate %s id %q", ErrConfig, inv.kind, e.ID)
			}
			seen[e.ID] = true
			if !CandidateEngines[e.Engine] {
				return fmt.Errorf("%w: %s %s names unknown candidate engine %q (sherpa-onnx|whisper.cpp)", ErrConfig, inv.kind, e.ID, e.Engine)
			}
			if !langRe.MatchString(e.Language) {
				return fmt.Errorf("%w: %s %s bad language %q", ErrConfig, inv.kind, e.ID, e.Language)
			}
			if strings.TrimSpace(e.Licence) == "" {
				return fmt.Errorf("%w: %s %s declares no licence", ErrConfig, inv.kind, e.ID)
			}
		}
	}
	if c.StorageRoot != "" && !filepath.IsAbs(c.StorageRoot) {
		return fmt.Errorf("%w: storage_root must be absolute", ErrConfig)
	}
	if c.AssistantModel != "" && !idRe.MatchString(c.AssistantModel) {
		return fmt.Errorf("%w: bad assistant_model %q (a gateway model alias, never a path or URL)", ErrConfig, c.AssistantModel)
	}
	if phrase := strings.TrimSpace(c.WakePhrase); phrase != c.WakePhrase ||
		len([]rune(phrase)) > 64 || strings.ContainsAny(phrase, "\r\n") {
		return fmt.Errorf("%w: wake_phrase must be 1..64 runes without surrounding space or newlines", ErrConfig)
	}
	for name, grant := range c.Profiles {
		for _, cap := range grant.Capabilities {
			if cap == CapabilityAssistant && c.AssistantModel == "" {
				return fmt.Errorf("%w: profile %s holds %s but no assistant_model is declared", ErrConfig, name, CapabilityAssistant)
			}
			if cap == CapabilityWake && c.WakePhrase == "" {
				return fmt.Errorf("%w: profile %s holds %s but no wake_phrase is declared", ErrConfig, name, CapabilityWake)
			}
		}
	}
	return nil
}

// LoadConfig reads and validates the root-owned config file.
// Unknown fields fail the load.
func LoadConfig(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	var c Config
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("%w: %v", ErrConfig, err)
	}
	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

// IdentityFor builds the contract Identity for a profile from the
// root-owned grants. A profile with no grant gets no capabilities
// and every request refuses — including an admin/household token,
// whose profile name must be granted explicitly like any other.
func (c Config) IdentityFor(profile string) Identity {
	id := Identity{ProfileID: profile, Capabilities: map[string]bool{}}
	for _, cap := range c.Profiles[profile].Capabilities {
		id.Capabilities[cap] = true
	}
	return id
}

func (c Config) asrModel(id string) (InventoryEntry, bool) {
	for _, m := range c.ASRModels {
		if m.ID == id {
			return m, true
		}
	}
	return InventoryEntry{}, false
}

func (c Config) ttsVoice(id string) (InventoryEntry, bool) {
	for _, v := range c.TTSVoices {
		if v.ID == id {
			return v, true
		}
	}
	return InventoryEntry{}, false
}

// AuditRecord is the content-free audit line: identity,
// capability, model/voice and decision — never audio or text.
type AuditRecord struct {
	Profile  string
	Action   string // transcribe|synthesize|command|evaluate
	ModelID  string
	Stored   bool
	Decision string // ok|refused
	Reason   string
}

// Service is the voice service. Transcriber/Synthesizer stay nil
// until the Slovak hardware test picks an engine; Approver is
// the Agent Kernel approval gate for risky commands.
type Service struct {
	Cfg         Config
	Transcriber Transcriber
	Synthesizer Synthesizer
	Approver    func(CommandProposal) bool
	// Slice D collaborators, all opt-in and nil-refusing:
	// Assistant is the gateway chat surface, Memory the Memory
	// capture pipeline, WakeDetector the wake/VAD engine chosen
	// after the hardware test.
	Assistant    Assistant
	Memory       MemoryCapture
	WakeDetector WakeDetector
	Audit        func(AuditRecord)
	Now          func() time.Time
}

func (s *Service) audit(r AuditRecord) {
	if s.Audit != nil {
		s.Audit(r)
	}
}

func (s *Service) refuse(profile, action, modelID string, err error) error {
	s.audit(AuditRecord{Profile: profile, Action: action, ModelID: modelID, Decision: "refused", Reason: err.Error()})
	return err
}

// Inventory returns the declared ASR models and TTS voices.
func (s *Service) Inventory() (asr, tts []InventoryEntry) {
	return s.Cfg.ASRModels, s.Cfg.TTSVoices
}

// Transcribe validates identity/capability/consent/inventory
// fail-closed, then delegates to the wired engine. Consent to
// store comes from the config grant, never from the caller: the
// request may ask to store, the config decides.
func (s *Service) Transcribe(ctx context.Context, profile, language, modelID string, audio []byte, store bool) (Transcript, error) {
	grant := s.Cfg.Profiles[profile]
	req := TranscriptionRequest{
		Identity:       s.Cfg.IdentityFor(profile),
		Language:       language,
		ModelID:        modelID,
		Audio:          audio,
		StoreRecording: store,
		ConsentToStore: grant.ConsentToStore,
	}
	if err := req.Validate(); err != nil {
		return Transcript{}, s.refuse(profile, "transcribe", modelID, err)
	}
	entry, ok := s.Cfg.asrModel(modelID)
	if !ok {
		return Transcript{}, s.refuse(profile, "transcribe", modelID,
			fmt.Errorf("%w: model %q is not in the licence inventory", ErrVoice, modelID))
	}
	if entry.Language != language {
		return Transcript{}, s.refuse(profile, "transcribe", modelID,
			fmt.Errorf("%w: model %s is declared for %q, not %q", ErrVoice, modelID, entry.Language, language))
	}
	if store && s.Cfg.StorageRoot == "" {
		return Transcript{}, s.refuse(profile, "transcribe", modelID,
			fmt.Errorf("%w: storing requested but no storage_root is configured", ErrVoice))
	}
	if s.Transcriber == nil {
		return Transcript{}, s.refuse(profile, "transcribe", modelID,
			fmt.Errorf("%w: no ASR engine wired (sherpa-onnx vs whisper.cpp is decided by the Slovak hardware test)", ErrEngineUnavailable))
	}
	tr, err := s.Transcriber.Transcribe(ctx, req)
	if err != nil {
		return Transcript{}, s.refuse(profile, "transcribe", modelID, err)
	}
	tr.Stored = false
	if store {
		if err := s.storeRecording(profile, audio); err != nil {
			return Transcript{}, s.refuse(profile, "transcribe", modelID, err)
		}
		tr.Stored = true
	}
	s.audit(AuditRecord{Profile: profile, Action: "transcribe", ModelID: modelID, Stored: tr.Stored, Decision: "ok"})
	return tr, nil
}

func (s *Service) storeRecording(profile string, audio []byte) error {
	if !profileRe.MatchString(profile) {
		return fmt.Errorf("%w: bad profile name %q", ErrVoice, profile)
	}
	dir := filepath.Join(s.Cfg.StorageRoot, profile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return err
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	name := now().UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(raw[:]) + ".audio"
	return os.WriteFile(filepath.Join(dir, name), audio, 0o600)
}

// Synthesize validates identity/capability/inventory fail-closed,
// then delegates to the wired engine.
func (s *Service) Synthesize(ctx context.Context, profile, language, voiceID, text string) (Speech, error) {
	req := SynthesisRequest{
		Identity: s.Cfg.IdentityFor(profile),
		Language: language,
		VoiceID:  voiceID,
		Text:     text,
	}
	if err := req.Validate(); err != nil {
		return Speech{}, s.refuse(profile, "synthesize", voiceID, err)
	}
	entry, ok := s.Cfg.ttsVoice(voiceID)
	if !ok {
		return Speech{}, s.refuse(profile, "synthesize", voiceID,
			fmt.Errorf("%w: voice %q is not in the licence inventory", ErrVoice, voiceID))
	}
	if entry.Language != language {
		return Speech{}, s.refuse(profile, "synthesize", voiceID,
			fmt.Errorf("%w: voice %s is declared for %q, not %q", ErrVoice, voiceID, entry.Language, language))
	}
	if s.Synthesizer == nil {
		return Speech{}, s.refuse(profile, "synthesize", voiceID,
			fmt.Errorf("%w: no TTS engine wired (decided by the Slovak hardware test)", ErrEngineUnavailable))
	}
	sp, err := s.Synthesizer.Synthesize(ctx, req)
	if err != nil {
		return Speech{}, s.refuse(profile, "synthesize", voiceID, err)
	}
	s.audit(AuditRecord{Profile: profile, Action: "synthesize", ModelID: voiceID, Decision: "ok"})
	return sp, nil
}

// Command validates a voice-command proposal. Read-only intents
// pass with the voice.command capability. A risky command passes
// only when the approval gate approves it; the caller's own
// Approved claim is ignored, and without a gate it refuses.
func (s *Service) Command(profile, intent string, risk CommandRisk) (CommandProposal, error) {
	p := CommandProposal{Identity: s.Cfg.IdentityFor(profile), Intent: intent, Risk: risk}
	// Validate identity/capability/intent/risk shape first, with
	// approval provisionally granted so only shape errors surface.
	probe := p
	probe.Approved = true
	if err := probe.Validate(); err != nil {
		return CommandProposal{}, s.refuse(profile, "command", "", err)
	}
	if risk == RiskRisky {
		if s.Approver == nil || !s.Approver(p) {
			return CommandProposal{}, s.refuse(profile, "command", "",
				fmt.Errorf("%w: risky voice command requires approval from the approval gate", ErrVoice))
		}
		p.Approved = true
	}
	p.AuditNote = fmt.Sprintf("profile=%s capability=%s risk=%s approved=%v", profile, CapabilityCommand, risk, p.Approved)
	s.audit(AuditRecord{Profile: profile, Action: "command", Decision: "ok", Reason: p.AuditNote})
	return p, nil
}

// EvalCaseResult is one measured fixture case. Hypothesis text is
// kept (it is the measurement); audio never is.
type EvalCaseResult struct {
	CaseID     string  `json:"case_id"`
	Category   string  `json:"category"`
	Reference  string  `json:"reference"`
	Hypothesis string  `json:"hypothesis"`
	WER        float64 `json:"wer"`
}

// EvalReport is the machine-readable Slovak measurement report
// (scarlix.voice-eval/v1). Complete means every fixture case was
// measured; an incomplete report must not decide the engine.
type EvalReport struct {
	Schema       string             `json:"schema"`
	Language     string             `json:"language"`
	Engine       string             `json:"engine"`
	ModelID      string             `json:"model_id"`
	Complete     bool               `json:"complete"`
	Cases        []EvalCaseResult   `json:"cases"`
	MeanWER      float64            `json:"mean_wer"`
	CategoryWER  map[string]float64 `json:"category_wer"`
	MissingCases []string           `json:"missing_cases,omitempty"`
}

// Evaluate runs the Slovak fixture through the wired transcriber
// for one inventory model. Recordings are supplied per case ID
// (collected with profile consent on hardware) and are never
// stored by the harness. Unknown case IDs refuse the whole run:
// a measurement against a different fixture is not comparable.
func (s *Service) Evaluate(ctx context.Context, profile, modelID string, recordings map[string][]byte) (EvalReport, error) {
	set, err := LoadSlovakTestSet()
	if err != nil {
		return EvalReport{}, err
	}
	entry, ok := s.Cfg.asrModel(modelID)
	if !ok {
		return EvalReport{}, s.refuse(profile, "evaluate", modelID,
			fmt.Errorf("%w: model %q is not in the licence inventory", ErrVoice, modelID))
	}
	known := map[string]bool{}
	for _, c := range set.Cases {
		known[c.ID] = true
	}
	for id := range recordings {
		if !known[id] {
			return EvalReport{}, s.refuse(profile, "evaluate", modelID,
				fmt.Errorf("%w: recording for unknown fixture case %q", ErrVoice, id))
		}
	}
	if s.Transcriber == nil {
		return EvalReport{}, s.refuse(profile, "evaluate", modelID,
			fmt.Errorf("%w: no ASR engine wired to measure", ErrEngineUnavailable))
	}
	report := EvalReport{
		Schema: EvalSchema, Language: set.Language,
		Engine: entry.Engine, ModelID: modelID,
		CategoryWER: map[string]float64{},
	}
	catSum := map[string]float64{}
	catN := map[string]int{}
	var sum float64
	for _, c := range set.Cases {
		audio, ok := recordings[c.ID]
		if !ok {
			report.MissingCases = append(report.MissingCases, c.ID)
			continue
		}
		tr, err := s.Transcribe(ctx, profile, set.Language, modelID, audio, false)
		if err != nil {
			return EvalReport{}, err
		}
		wer := WordErrorRate(c.Reference, tr.Text)
		report.Cases = append(report.Cases, EvalCaseResult{
			CaseID: c.ID, Category: c.Category,
			Reference: c.Reference, Hypothesis: tr.Text, WER: wer,
		})
		sum += wer
		catSum[c.Category] += wer
		catN[c.Category]++
	}
	sort.Strings(report.MissingCases)
	report.Complete = len(report.MissingCases) == 0 && len(report.Cases) == len(set.Cases)
	if len(report.Cases) > 0 {
		report.MeanWER = sum / float64(len(report.Cases))
	}
	for cat, n := range catN {
		report.CategoryWER[cat] = catSum[cat] / float64(n)
	}
	s.audit(AuditRecord{Profile: profile, Action: "evaluate", ModelID: modelID, Decision: "ok",
		Reason: fmt.Sprintf("engine=%s complete=%v mean_wer=%.4f", entry.Engine, report.Complete, report.MeanWER)})
	return report, nil
}

// CompareReports recommends the candidate with the lower mean WER
// only when both reports are complete, same language and the
// margin is clear. Otherwise it returns "" with the reason — the
// engine choice stays open until the hardware test settles it.
func CompareReports(a, b EvalReport) (string, string) {
	if a.Schema != EvalSchema || b.Schema != EvalSchema {
		return "", "unknown eval report schema"
	}
	if a.Language != b.Language {
		return "", "reports measured different languages"
	}
	if !a.Complete || !b.Complete {
		return "", "incomplete report: every fixture case must be measured before deciding"
	}
	if a.Engine == b.Engine {
		return "", "both reports are the same candidate engine"
	}
	diff := a.MeanWER - b.MeanWER
	switch {
	case diff <= -DecisionMarginWER:
		return a.Engine, fmt.Sprintf("%s mean WER %.4f beats %s %.4f by more than %.2f", a.Engine, a.MeanWER, b.Engine, b.MeanWER, DecisionMarginWER)
	case diff >= DecisionMarginWER:
		return b.Engine, fmt.Sprintf("%s mean WER %.4f beats %s %.4f by more than %.2f", b.Engine, b.MeanWER, a.Engine, a.MeanWER, DecisionMarginWER)
	default:
		return "", fmt.Sprintf("mean WER %.4f vs %.4f within %.2f margin: measure more recordings", a.MeanWER, b.MeanWER, DecisionMarginWER)
	}
}
