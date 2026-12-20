#!/usr/bin/env bash
# Fixture tests for the v21.5 slice D gaming/modes layer. Offline:
# package/session shape, confirmation instead of killall, Sunshine
# boundary, mode table drift. Does NOT start Gamescope/Steam/Sunshine
# — the session itself is UNVERIFIED until hardware (headless VM).
set -euo pipefail
ISO_DIR="$(cd "$(dirname "$0")/.." && pwd)"
REPO_DIR="$(cd "$ISO_DIR/.." && pwd)"
pass=0; fail=0
check() { if eval "$2"; then pass=$((pass+1)); else echo "FAIL: $1"; fail=$((fail+1)); fi; }

PKGS="$ISO_DIR/packages.x86_64"
for pkg in gamescope steam mangohud lib32-mangohud gamemode \
           lib32-gamemode vulkan-icd-loader lib32-vulkan-icd-loader; do
    check "gaming package present: $pkg" "grep -qx '$pkg' '$PKGS'"
done
check "sunshine not in ISO (AUR-only, 7C)" "! grep -qx 'sunshine' '$PKGS'"
check "no second compositor (2A)" "! grep -qx 'niri' '$PKGS'"
check "multilib enabled for steam/lib32" \
    "grep -q '^\[multilib\]' '$ISO_DIR/pacman.conf'"

SESSION="$ISO_DIR/airootfs/usr/share/wayland-sessions/scarlix-gamescope.desktop"
check "gamescope session exists" "[[ -f '$SESSION' ]]"
check "session execs gamescope + steam tenfoot" \
    "grep -q '^Exec=/usr/bin/gamescope -e -- /usr/bin/steam -tenfoot\$' '$SESSION'"

MODE="$REPO_DIR/files/usr/local/bin/scarlix-mode"
check "scarlix-mode has no killall" "! grep -q 'killall' '$MODE'"
check "confirmation flag present" "grep -q -- '--confirm-kill-games' '$MODE'"
check "refusal without confirmation" \
    "grep -q 'refusing to stop foreign processes' '$MODE'"
check "confirmed stop is SIGTERM by name" \
    "grep -q 'pkill -TERM -x' '$MODE'"
check "scarlix-mode syntax" "bash -n '$MODE'"

COMPOSE="$REPO_DIR/gaming/docker-compose.yml"
check "sunshine-tv has no host networking" \
    "! grep -qE '^[[:space:]]+network_mode:' '$COMPOSE'"
check "sunshine-tv is not privileged" \
    "! grep -qE '^[[:space:]]+privileged:' '$COMPOSE'"
check "sunshine ports published explicitly" \
    "grep -q '47984:47984/tcp' '$COMPOSE' && grep -q '47998-48000:47998-48000/udp' '$COMPOSE'"
check "sunshine stays opt-in tv profile" "grep -q 'profiles: \[tv\]' '$COMPOSE'"

for mode in ai game creative tv offline turbo stop; do
    check "MODES.md documents $mode" \
        "grep -q '^| $mode |' '$REPO_DIR/docs/MODES.md'"
    check "definitions.go defines $mode" \
        "grep -q 'ID: \"$mode\"' '$REPO_DIR/scarlihq/internal/scarlix_mode/definitions.go'"
done

check "hw-detect reports gaming_drivers" \
    "bash '$ISO_DIR/airootfs/usr/local/bin/scarlix-hw-detect' 2>/dev/null | grep -q '^gaming_drivers='"

echo "gaming fixture: $pass passed, $fail failed"
[[ $fail -eq 0 ]]
