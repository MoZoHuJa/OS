# HW acceptance matrix (v21.7 slice A)

Everything merged through v21.6 is proven in code and CI, not on real
hardware. This checklist is how that proof is recorded. The machine
format is `scarlix.hw-acceptance/v1`
(`scarlihq/internal/acceptance`), with the same verdict discipline as
the fabric matrix: **PASS only with evidence, UNVERIFIED is the
default, simulation can never PASS a hardware scenario.**

## Hardware classes

| Class | Meaning | Required scenarios |
|---|---|---|
| A | Reference build (family release target) | all 12 |
| B | Supported, best effort | 7 (no dual-boot, gaming, Sunshine, ComfyUI, iroh) |
| C | Experimental | 3 (UEFI boot, Calamares install, desktop session) |

A report carries exactly the scenarios of its class. Missing,
duplicate, unknown or extra scenarios make it invalid — no
cherry-picking.

## Procedure

1. Collect read-only evidence on the machine:
   `bash acceptance/measure-hw.sh` (changes nothing, hashes its output).
2. Create the report template:
   `scarlix-acceptance template --class A --machine <name> > report.json`
3. Run each scenario below, set `verdict` and add `evidence` entries:
   short factual observations with file names and sha256 from the
   evidence directory. Never paste passphrases, tokens or keys.
4. Validate: `scarlix-acceptance validate report.json`
   Render for humans: `scarlix-acceptance render report.json`
5. Keep `report.json` with the evidence directory. Signing the report
   (GPG) is slice D together with the release key; until then the
   sha256 manifest is integrity, not authenticity.

## Scenarios and required evidence

- **uefi-grub-boot** (A/B/C): installed system boots via UEFI/GRUB;
  evidence: firmware mode from evidence dir, GRUB entry, boot log.
- **calamares-install** (A/B/C): Calamares installs onto a real disk
  and the installed system first-boots; evidence: installer log,
  partition layout, first-run report.
- **luks-encryption** (A/B): LUKS2 root unlocks at boot and a wrong
  passphrase is refused; evidence: crypttab/luksDump summary (no
  passphrase), boot outcome both ways.
- **dual-boot** (A): existing OS still boots and ScarLiXoS boots;
  evidence: GRUB menu entries, both boot outcomes.
- **desktop-session** (A/B/C): greetd password login (no auto-login),
  Hyprland + Noctalia session for two family users, portal and audio;
  evidence: session list, user list, screenshot or log.
- **gaming-session** (A): Gamescope/Steam session starts a game; mode
  switch to AI asks before stopping games; evidence: session log,
  mode-switch outcome.
- **sunshine-stream** (A): Sunshine streams without privileged mode
  and without host networking; evidence: container inspect summary,
  client pairing and stream outcome.
- **deploy-executor** (A/B): a signed catalogue service installs,
  updates and rolls back through the approval gate; evidence: audit
  log excerpt, service health before/after.
- **gateway-live-tier** (A/B): gateway answers two different OpenAI
  clients against a live tier, failover T1→T2 before first byte,
  budget refusal; evidence: client outputs, gateway audit (no prompt
  content), model manifest verification.
- **comfyui-gpu** (A): ComfyUI job runs on the real GPU under media
  admission, VRAM reservation released after; evidence: job record,
  GPU memory before/during/after, output file hash.
- **voice-engine-wer** (A/B): chosen engine measured on the Slovak
  fixture via `/api/voice/evaluate`; evidence: eval report
  (`scarlix.voice-eval/v1`) with mean WER and completeness.
- **iroh-two-host** (A): real iroh connection between two hosts,
  direct and relay paths, per the fabric checklist
  (`docs/FABRIC_MULTI_HOST_ACCEPTANCE.md`); evidence: fabric
  acceptance report in two-host mode.

## Honest state

After slice A the matrix exists and every scenario is UNVERIFIED.
Filling it is slice D and needs the reference machine; until then no
hardware, family-release or production claim is made.
