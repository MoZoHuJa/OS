# ScarLiXoS modes — canonical definitions (v21.5 slice D)

Single source of truth in code: `scarlihq/internal/scarlix_mode/definitions.go`.
`scarlix-mode` (host) implements transitions; ScarliHQ requests them and
arbitrates GPU admission. Smoke check_69 fails if this table drifts from
the code.

| Mode | GPU owner | Meaning |
|---|---|---|
| ai | inference | AI inference owns the GPU |
| game | game | Gamescope/Steam session owns the GPU |
| creative | creative | ComfyUI creative workload owns the GPU |
| tv | streaming | Sunshine TV streaming owns the GPU |
| offline | cpu | CPU-only BeeLlama, no GPU inference |
| turbo | inference | All inference engines, max GPU |
| stop | none | AI stack stopped, dashboard/infra stay |

## GPU arbitration

Exactly one GPU owner at a time. New GPU inference is admitted only in
`ai`/`turbo`; in `game`/`creative`/`tv`/`offline`/`stop` (and for an
unknown mode) admission fails closed instead of competing for VRAM.

## Confirmation before stopping foreign processes

Switching to `ai`/`turbo` used to `killall steam lutris` silently. Since
v21.5 slice D it refuses while steam/lutris run, unless the operator
confirms: `scarlix-mode ai --confirm-kill-games`,
`SCARLIX_CONFIRM_KILL_GAMES=1`, or an interactive yes on a TTY. Confirmed
stops use SIGTERM to the named processes only. An aborted switch leaves
the state file unchanged.

## Gaming session

The ISO ships `gamescope` (Arch extra) and `steam`, `mangohud`,
`gamemode` plus lib32 variants (multilib), with a
`scarlix-gamescope.desktop` Wayland session (Steam Big Picture in
Gamescope, password login via greetd as in slice C). GPU drivers are
per HW profile, not baked in for every vendor:
`scarlix-hw-detect` reports `gaming_drivers` (nvidia/amd/intel/cpu-only,
including lib32 Vulkan packages).

## Sunshine boundary (7C)

Sunshine is AUR-only on Arch, so it is **not** in the ISO and nothing in
the image depends on AUR; Apollo is not used. Two bounded paths remain:

- Native `sunshine.service` for game mode: user-managed, never installed
  by ScarLiXoS; `scarlix-mode game` only starts it if present.
- `sunshine-tv` container (opt-in `tv` profile): no `privileged`, no
  host networking since slice D — Sunshine ports are published
  explicitly (LAN-facing; pair Moonlight by host IP, mDNS does not cross
  the bridge; never expose to the internet). Bounded exception that
  remains: `SYS_ADMIN` cap + explicit devices + `no-new-privileges`,
  tv profile only. Streaming/input without host networking is
  **unverified on hardware**; if a capability is missing, add the single
  cap — do not restore privileged or host networking.
