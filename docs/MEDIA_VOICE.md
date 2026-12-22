# ScarLiXoS media and voice — v21.6 slice A

Roadmap §3.6, decision 14B (ComfyUI + voice now) and 15A (MIT core,
copyleft services separate). Slice A fixes the boundaries and
contracts; it does not claim a running creative or voice service
on hardware.

## ComfyUI: isolated GPL-3.0 service

- ComfyUI is **GPL-3.0** and runs as a separate service. Nothing
  from it is linked into ScarliHQ (MIT core); the only contact is
  the typed policy in `scarlihq/internal/media` and, in later
  slices, the service API. Its licence is declared in the
  catalogue package and belongs in the SBOM/third-party notices.
- Catalogue entry: `deploy/catalogue/comfyui.package.json.template`
  — an unsigned template with a placeholder digest, like the other
  catalogue templates. The loader ignores it (wrong suffix) and
  would refuse it unsigned. Publishing a real entry means pinning
  a real digest, reviewing permissions/licences and signing
  offline; no digest is invented in this repository.
- The definition asks for no privileged mode, no host networking
  and no `docker.sock`; volumes are named volumes only
  (`comfyui-models`, `comfyui-output`). The legacy compose stack in
  `ai/comfyui/` is hardened the same way (named volumes,
  `cap_drop: [ALL]`, `no-new-privileges`, loopback port) and stays
  behind the opt-in `creative` profile.
- **Admission:** `media.EvaluateComfyUI` admits a job only when
  all of these hold, and refuses with stable reason codes
  otherwise (fail-closed):
  - an identified profile owns the job (outputs belong to that
    profile, never to a shared ownerless directory);
  - the host is in `creative` mode, so the GPU has exactly one
    owner and media never competes with inference or a game for
    VRAM (see `docs/MODES.md`);
  - the requested VRAM fits the capacity the admission ledger
    reports as available; the caller records reservation and
    release in the joined lifecycle around the job;
  - the model manifest is verified and its licence declared
    (same manifest discipline as v21.2 — no manifest, no run);
  - every custom node is on the operator allowlist. Custom nodes
    are arbitrary code and a supply-chain risk; a node outside
    the allowlist refuses the whole job.
- Offline by default: the service gets no internet route from
  ScarLiXoS policy; models and nodes arrive through verified
  manifests/allowlist review, not at runtime.

## Voice: contract first, engine after the Slovak test

- Contract: `scarlihq/internal/voice` — typed `Transcriber` and
  `Synthesizer` interfaces, per-profile capabilities
  (`voice.transcribe`, `voice.synthesize`, `voice.command`),
  bounded request sizes, and model/voice IDs that name
  operator-installed, manifest-verified artifacts. A caller never
  supplies a path, a download URL or a shell command.
- **No engine or model is selected in slice A.** sherpa-onnx and
  whisper.cpp are candidates; the choice is made from measured
  Slovak results, not preference. Existing `voice/` compose
  stacks (piper/whisper/wakeword) are legacy opt-in experiments,
  not the v21.6 voice service.
- Slovak test set: `scarlihq/internal/voice/testdata/slovak-test-set.json`
  (`scarlix.voice-test/v1`, language `sk`) — agreed reference
  phrases across command/question/number/diacritics/long
  categories. It contains text only: no recordings, no model
  names, no hashes. Scoring is `voice.WordErrorRate`, which
  preserves diacritics on purpose. Real recordings are collected
  with profile consent during the hardware test; if Slovak
  quality misses the agreed bar, voice ships as experimental,
  not as a family feature.
- Privacy: recordings are **not stored by default**.
  `StoreRecording` without explicit profile consent is refused;
  storing goes through Memory capture/approval like any other
  family data.
- A voice command is a proposal. Read-only intents may proceed
  with the `voice.command` capability; a risky command requires
  an approval recorded by the Agent Kernel approval gate, and
  the audit records identity, capability and decision — never
  the audio.

## Not verified in slice A

ComfyUI on a real GPU (VRAM behaviour, custom-node loading,
offline operation), the deploy executor actually installing the
signed package, ASR/TTS quality in Slovak for either candidate,
wake/VAD streaming, and voice through the gateway/Kernel API.
Those are the following v21.6 slices and the hardware test.

## Slice B: job service behind admission (opt-in)

`SCARLIHQ_MEDIA_ENABLED=true` + `SCARLIHQ_MEDIA_CONFIG=<path>` +
`SCARLIHQ_MEDIA_STATE=<path>` mounts `/api/media/models|jobs`
(profile Bearer token, jobs profile-isolated, admin sees all).
Disabled, the routes do not exist.

- The root-owned config (`scarlix.media/v1`) declares the VRAM
  budget, the per-profile output root, the custom-node allowlist
  and the model licence inventory. Malformed config fails startup;
  capacity is declared, never guessed. The same allowlist is
  declared at install time as `custom_nodes` in the signed deploy
  definition and enforced again at job admission.
- A job (`POST /api/media/jobs`, typed body: model, custom nodes,
  VRAM — no image/command/path/port/workflow) is admitted only
  through `EvaluateComfyUI`: creative mode, manifest verified by
  the production gate, inventory licence matching the manifest
  licence, allowlisted nodes, VRAM fitting what running jobs have
  not reserved. Refusal is data (`state: refused` + reason codes).
- The reservation is recorded in the durable 0600 job ledger
  before execution and released at the terminal state
  (completed/failed/cancelled). A process restart marks running
  jobs failed/interrupted and releases their reservation; nothing
  is silently resumed. Outputs belong to
  `<output_root>/<profile>/<job>/` (0700), basenames only.
- The executor (isolated ComfyUI API client) is **not wired yet**:
  admitted jobs refuse `executor_unavailable` and reserve nothing.
  Wiring it needs the signed package installed by the deploy
  executor and hardware acceptance — neither is proven yet.

## Slice C: voice service and Slovak measurement harness (opt-in)

`SCARLIHQ_VOICE_ENABLED=true` + `SCARLIHQ_VOICE_CONFIG=<path>`
mounts `/api/voice/models|transcribe|synthesize|command|evaluate`
(profile Bearer token). Disabled, the routes do not exist.

- The root-owned config (`scarlix.voice/v1`) declares per profile
  the closed capability set (`voice.transcribe`,
  `voice.synthesize`, `voice.command`) and whether storing
  recordings is consented to, plus the ASR model / TTS voice
  licence inventory (candidate engine, language, licence per
  row). Malformed config fails startup. A caller can never grant
  itself a capability or consent: both come from the config,
  never from the request body (unknown fields such as
  `capabilities`, `consent` or `approved` are rejected by name).
  An admin/household token gets no implicit grant either — its
  profile name must be declared like any other.
- Recordings are discarded unless the profile consented in the
  config AND the request asks to store AND a `storage_root` is
  configured; a stored recording lands 0600 under
  `<storage_root>/<profile>/`. The audit records identity,
  capability, model and decision — never audio or text.
- A voice command is a proposal: read-only intents pass with
  `voice.command`; a risky command passes only when the approval
  gate approves it. The caller's own approval claim is ignored,
  and without a gate wired in it refuses.
- **No engine is selected.** sherpa-onnx and whisper.cpp remain
  candidates; without a transcriber/synthesizer wired in,
  transcribe/synthesize/evaluate refuse `engine_unavailable`
  (503), fail-closed like the media executor.
- `POST /api/voice/evaluate` is the measurement harness for the
  Slovak hardware test: it runs the agreed fixture
  (`scarlix.voice-test/v1`) through a candidate model and returns
  a `scarlix.voice-eval/v1` report — per-case and per-category
  WER (diacritics preserved), completeness and missing cases.
  Recordings are supplied per case ID, collected with profile
  consent, and are never stored by the harness. An incomplete
  report must not decide the engine; `CompareReports` recommends
  a candidate only when both reports are complete and the mean
  WER differs by more than 0.02 — otherwise the honest verdict is
  to measure more. If Slovak quality misses the agreed bar,
  voice ships as experimental, not as a family feature.

## Slice D: voice wired to gateway, Kernel and Memory (opt-in)

`POST /api/voice/assistant` and `POST /api/voice/wake` join the
slice C surface. Everything below is declared in the root-owned
config or the wiring environment — a caller supplies none of it.

- **Assistant turn:** needs `voice.transcribe` + `voice.assistant`
  and the config-declared `assistant_model` (a gateway alias such
  as `scarlix-default`). The reply comes through the own gateway
  (`/v1/chat/completions`) with the profile's own key
  (`SCARLIHQ_VOICE_GATEWAY_KEYS=profile:key,...`, optional
  `SCARLIHQ_VOICE_GATEWAY_URL`, loopback/local only), so budget,
  tier failover and content-free audit apply. Declared model
  without keys (or keys without a model) fails startup; without
  the wiring a turn refuses `assistant_unavailable` (503) before
  any transcription is spent. A synthesized reply additionally
  needs `voice.synthesize` and a wired TTS engine.
- **Memory capture:** a separate capability
  (`voice.memory.capture`) AND a separate consent
  (`consent_to_memory_capture`) in the config. A captured turn is
  written through the Memory capture pipeline as
  sensitive/pending in the owner's scope — recallable only after
  owner/admin approval in Memory; the voice service never
  approves its own capture. Consenting in the config while
  Memory is disabled fails startup; requesting capture without
  Memory wired refuses `memory_unavailable`.
- **Kernel approval gate:** risky commands keep refusing without
  a gate. With `SCARLIHQ_VOICE_KERNEL_AGENT=<kind.name>` the gate
  is the Agent Kernel grant registry: the declared agent must
  hold an active, non-disabled `voice.command` grant and be
  owned by the requesting profile. The grant is the admin's
  standing, revocable approval; declaring the agent without the
  registry enabled fails startup.
- **Wake/VAD:** interface only (`voice.wake` capability +
  `consent_to_wake` + declared `wake_phrase`, short bounded
  clips). No detector is selected — that measurement belongs to
  the hardware test with the ASR/TTS choice — so
  `POST /api/voice/wake` refuses `wake_unavailable` (503) until
  a detector is wired. Audit records identity, action, model
  and decision flags, never transcript, reply or audio.

Not verified in slice D: a real ASR/TTS/wake engine and Slovak
quality (hardware test), microphone/speaker behaviour, an
assistant turn against a live gateway tier, and Memory capture
approval in the family UI on hardware.
