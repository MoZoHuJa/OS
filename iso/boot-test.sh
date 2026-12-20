#!/usr/bin/env bash
# Headless QEMU boot smoke test for the built ISO (v21.1 slice B).
#
# Boots the ISO (BIOS/syslinux entry, serial console enabled) and requires kernel +
# systemd messages on the serial log within the timeout. This proves the
# image boots to userspace init; it does not prove the installer GUI,
# installation, or hardware support (v21.1 DoD gates).
#
# Usage: bash iso/boot-test.sh path/to/scarlixos-*.iso
set -euo pipefail

ISO="${1:?usage: boot-test.sh <iso>}"
TIMEOUT="${BOOT_TIMEOUT:-300}"
# BOOT_LOG keeps the serial log at a stable path so CI can upload it as
# an artifact even when the boot fails (run #504 left no evidence but an
# empty tail in the job log). Without it, a temp log is used and removed.
if [[ -n "${BOOT_LOG:-}" ]]; then
    LOG="$BOOT_LOG"
    mkdir -p "$(dirname "$LOG")" 2>/dev/null || true
    if ! : 2>/dev/null > "$LOG"; then
        # Run #507: BOOT_LOG pointed into iso/out, created as root by
        # the privileged build container, and the runner died on
        # Permission denied before QEMU started. Never lose the boot
        # test to log placement again: fall back to a temp log and
        # say so loudly (CI uploads the BOOT_LOG path, so a fallback
        # log is evidence in the job log/annotation only).
        echo "WARNING: BOOT_LOG $LOG is not writable; falling back to a temp serial log" >&2
        LOG="$(mktemp /tmp/scarlix-boot-serial.XXXXXX.log)"
        trap 'rm -f "$LOG"' EXIT
    fi
else
    LOG="$(mktemp /tmp/scarlix-boot-serial.XXXXXX.log)"
    trap 'rm -f "$LOG"' EXIT
fi

command -v qemu-system-x86_64 >/dev/null 2>&1 || {
    echo "qemu-system-x86_64 not found" >&2
    exit 1
}
[[ -f "$ISO" ]] || { echo "ISO not found: $ISO" >&2; exit 1; }

accel=()
[[ -w /dev/kvm ]] && accel=(-enable-kvm -cpu host)

echo "booting $ISO (timeout ${TIMEOUT}s, serial log $LOG)"
# Record how QEMU ended: run #507 failed its whole step in 14s, so it
# did not hang to the 300s timeout like #504 -- but the job log was not
# readable without sign-in, so nobody could tell a fast guest reboot
# (-no-reboot exits) from a QEMU/apt startup failure. Exit code, elapsed
# time and log size distinguish those even from step timing alone, and
# the annotation below surfaces the serial tail in the public checks UI.
start_s=$SECONDS
qemu_rc=0
timeout "$TIMEOUT" qemu-system-x86_64 \
    "${accel[@]}" \
    -m 3072 -smp 2 \
    -cdrom "$ISO" \
    -boot d \
    -display none \
    -serial "file:$LOG" \
    -monitor none \
    -no-reboot || qemu_rc=$?
elapsed_s=$((SECONDS - start_s))
log_bytes=$(wc -c < "$LOG" 2>/dev/null || echo 0)
echo "qemu exit=$qemu_rc elapsed=${elapsed_s}s serial_log_bytes=$log_bytes"

if grep -q 'Linux version' "$LOG" && grep -q 'systemd\[1\]' "$LOG"; then
    echo "BOOT TEST PASSED: kernel and systemd reached on serial console"
    grep -m1 'Linux version' "$LOG" || true
else
    echo "BOOT TEST FAILED: kernel/systemd markers missing; serial log tail:" >&2
    tail -n 50 "$LOG" >&2 || true
    if [[ "${GITHUB_ACTIONS:-}" == "true" ]]; then
        # Annotations are visible without downloading logs/artifacts.
        tail_text=$(tail -c 1500 "$LOG" 2>/dev/null | tr '\n' ' ' | sed 's/%/%25/g' || true)
        echo "::error title=Boot test failed qemu_exit=$qemu_rc elapsed=${elapsed_s}s log_bytes=$log_bytes::${tail_text:-serial log empty}"
    fi
    exit 1
fi
