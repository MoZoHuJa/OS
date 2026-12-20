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
    mkdir -p "$(dirname "$LOG")"
    : > "$LOG"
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
timeout "$TIMEOUT" qemu-system-x86_64 \
    "${accel[@]}" \
    -m 3072 -smp 2 \
    -cdrom "$ISO" \
    -boot d \
    -display none \
    -serial "file:$LOG" \
    -monitor none \
    -no-reboot || true

if grep -q 'Linux version' "$LOG" && grep -q 'systemd\[1\]' "$LOG"; then
    echo "BOOT TEST PASSED: kernel and systemd reached on serial console"
    grep -m1 'Linux version' "$LOG" || true
else
    echo "BOOT TEST FAILED: kernel/systemd markers missing; serial log tail:" >&2
    tail -n 50 "$LOG" >&2 || true
    exit 1
fi
