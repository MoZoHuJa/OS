package voice

// Minimal API surface for slice C. Mounted by main only when the
// voice service is explicitly enabled; disabled, these routes do
// not exist. Profile Bearer token only (the ONE shared
// authenticator). Bodies are decoded with DisallowUnknownFields:
// a caller trying to supply a capability, consent, approval,
// path, URL or command line is rejected by name — capabilities
// and consent come from the root-owned config, approval from the
// gate. Audio travels base64 in the JSON body, bounded by
// MaxAudioBytes after decoding.

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/MoZoHuJa/OS/scarlihq/internal/authlimit"
	"github.com/MoZoHuJa/OS/scarlihq/internal/profiles"
)

type Handler struct {
	Svc     *Service
	Auth    *profiles.Authenticator
	Limiter *authlimit.Limiter
}

func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/voice/models", h.models)
	mux.HandleFunc("/api/voice/transcribe", h.transcribe)
	mux.HandleFunc("/api/voice/synthesize", h.synthesize)
	mux.HandleFunc("/api/voice/command", h.command)
	mux.HandleFunc("/api/voice/evaluate", h.evaluate)
	mux.HandleFunc("/api/voice/assistant", h.assistant)
	mux.HandleFunc("/api/voice/wake", h.wake)
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (h *Handler) principal(w http.ResponseWriter, r *http.Request) (*profiles.Principal, bool) {
	auth := r.Header.Get("Authorization")
	token := ""
	if strings.HasPrefix(auth, "Bearer ") {
		token = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	if token == "" {
		writeErr(w, http.StatusUnauthorized, "missing profile Bearer token")
		return nil, false
	}
	if h.Limiter != nil {
		if ok, retry := h.Limiter.Allow(r.RemoteAddr); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
			writeErr(w, http.StatusTooManyRequests, "too many failed authentication attempts")
			return nil, false
		}
	}
	p := h.Auth.ResolveToken(token)
	if p == nil {
		if h.Limiter != nil {
			h.Limiter.Fail(r.RemoteAddr)
		}
		writeErr(w, http.StatusUnauthorized, "invalid token")
		return nil, false
	}
	if h.Limiter != nil {
		h.Limiter.Success(r.RemoteAddr)
	}
	return p, true
}

// decodeStrict bounds the body generously for base64 audio
// (MaxAudioBytes decoded) while still refusing unknown fields.
func decodeStrict(w http.ResponseWriter, r *http.Request, v interface{}) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 40<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func (h *Handler) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrEngineUnavailable), errors.Is(err, ErrAssistantUnavailable),
		errors.Is(err, ErrMemoryUnavailable), errors.Is(err, ErrWakeUnavailable):
		writeErr(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, ErrVoice):
		writeErr(w, http.StatusForbidden, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, err.Error())
	}
}

func (h *Handler) models(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	if _, ok := h.principal(w, r); !ok {
		return
	}
	asr, tts := h.Svc.Inventory()
	writeJSON(w, http.StatusOK, map[string]any{
		"asr_models": asr, "tts_voices": tts,
		"engine_selected":        false,
		"candidates":             []string{"sherpa-onnx", "whisper.cpp"},
		"assistant_model":        h.Svc.Cfg.AssistantModel,
		"assistant_wired":        h.Svc.Assistant != nil,
		"memory_capture_wired":   h.Svc.Memory != nil,
		"wake_phrase_declared":   h.Svc.Cfg.WakePhrase != "",
		"wake_detector_selected": false,
	})
}

func (h *Handler) transcribe(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var req struct {
		Language       string `json:"language"`
		ModelID        string `json:"model_id"`
		AudioBase64    string `json:"audio_base64"`
		StoreRecording bool   `json:"store_recording,omitempty"`
	}
	if !decodeStrict(w, r, &req) {
		return
	}
	audio, err := base64.StdEncoding.DecodeString(req.AudioBase64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "audio_base64 is not valid base64")
		return
	}
	tr, err := h.Svc.Transcribe(r.Context(), p.Name, req.Language, req.ModelID, audio, req.StoreRecording)
	if err != nil {
		h.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"text": tr.Text, "language": tr.Language,
		"confidence": tr.Confidence, "stored": tr.Stored,
	})
}

func (h *Handler) synthesize(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var req struct {
		Language string `json:"language"`
		VoiceID  string `json:"voice_id"`
		Text     string `json:"text"`
	}
	if !decodeStrict(w, r, &req) {
		return
	}
	sp, err := h.Svc.Synthesize(r.Context(), p.Name, req.Language, req.VoiceID, req.Text)
	if err != nil {
		h.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"audio_base64": base64.StdEncoding.EncodeToString(sp.Audio),
		"media_type":   sp.MediaType,
	})
}

func (h *Handler) command(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var req struct {
		Intent string      `json:"intent"`
		Risk   CommandRisk `json:"risk"`
	}
	if !decodeStrict(w, r, &req) {
		return
	}
	proposal, err := h.Svc.Command(p.Name, req.Intent, req.Risk)
	if err != nil {
		h.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"intent": proposal.Intent, "risk": proposal.Risk,
		"approved": proposal.Approved, "audit_note": proposal.AuditNote,
	})
}

func (h *Handler) evaluate(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var req struct {
		ModelID    string            `json:"model_id"`
		Recordings map[string]string `json:"recordings"` // case ID -> base64 audio
	}
	if !decodeStrict(w, r, &req) {
		return
	}
	recordings := make(map[string][]byte, len(req.Recordings))
	for id, encoded := range req.Recordings {
		audio, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "recording "+id+" is not valid base64")
			return
		}
		recordings[id] = audio
	}
	report, err := h.Svc.Evaluate(r.Context(), p.Name, req.ModelID, recordings)
	if err != nil {
		h.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// assistant runs one spoken turn through the gateway. The body
// carries no model alias for the assistant, no capability, no
// consent and no approval — those come from the config/gate.
func (h *Handler) assistant(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var req struct {
		Language        string `json:"language"`
		ModelID         string `json:"model_id"`
		AudioBase64     string `json:"audio_base64"`
		StoreRecording  bool   `json:"store_recording,omitempty"`
		CaptureToMemory bool   `json:"capture_to_memory,omitempty"`
		SynthesizeReply bool   `json:"synthesize_reply,omitempty"`
		VoiceID         string `json:"voice_id,omitempty"`
	}
	if !decodeStrict(w, r, &req) {
		return
	}
	audio, err := base64.StdEncoding.DecodeString(req.AudioBase64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "audio_base64 is not valid base64")
		return
	}
	turn, err := h.Svc.AssistantTurn(r.Context(), p.Name, AssistantTurnRequest{
		Language: req.Language, ModelID: req.ModelID, Audio: audio,
		StoreRecording: req.StoreRecording, CaptureToMemory: req.CaptureToMemory,
		SynthesizeReply: req.SynthesizeReply, VoiceID: req.VoiceID,
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	out := map[string]any{
		"transcript": turn.Transcript.Text, "reply": turn.Reply,
		"stored": turn.Transcript.Stored,
	}
	if turn.MemoryRecordID != "" {
		out["memory_record_id"] = turn.MemoryRecordID
		out["memory_status"] = turn.MemoryStatus
	}
	if turn.Speech != nil {
		out["audio_base64"] = base64.StdEncoding.EncodeToString(turn.Speech.Audio)
		out["media_type"] = turn.Speech.MediaType
	}
	writeJSON(w, http.StatusOK, out)
}

// wake offers one short clip to the wake/VAD detector. The
// phrase comes from the config; without a detector selected it
// refuses wake_unavailable (503).
func (h *Handler) wake(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var req struct {
		Language    string `json:"language"`
		AudioBase64 string `json:"audio_base64"`
	}
	if !decodeStrict(w, r, &req) {
		return
	}
	audio, err := base64.StdEncoding.DecodeString(req.AudioBase64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "audio_base64 is not valid base64")
		return
	}
	res, err := h.Svc.Wake(r.Context(), p.Name, req.Language, audio)
	if err != nil {
		h.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"detected": res.Detected, "confidence": res.Confidence,
		"speech_start_ms": res.SpeechStartMS, "speech_end_ms": res.SpeechEndMS,
	})
}
