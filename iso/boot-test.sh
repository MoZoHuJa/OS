#!/usr/bin/env bash
# Headless QEMU boot smoke test for the built ISO (v21.1 slice B).
#
# Boots the ISO (BIOS/syslinux entry, serial console enabled) and requires a
# userspace marker on the serial log (first-run done, multi-user target, or
# login prompt), failing fast if systemd-firstboot waits for input. This
# proves the image boots to userspace; it does not prove the installer GUI,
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
# Run #513 booted kernel + systemd but systemd-firstboot waited on the
# serial console for a timezone answer, so the test burned the whole
# 300s and still failed on markers that never print in that state
# ('Linux version'/'systemd[1]' were absent from the serial log even
# though systemd targets were reached). Poll the log instead: pass as
# soon as userspace proves itself, fail fast on the firstboot prompt.
# Pass markers, any one suffices: our first-run unit completed, the
# multi-user target was reached, or a login prompt appeared (systemd
# spawns serial-getty@ttyS0 for console=ttyS0).
PASS_RE='SCARLIX_FIRST_RUN_DONE|Reached target Multi-User|login:'
FAIL_RE='Please enter the new timezone|Please configure the system'
setsid qemu-system-x86_64 \
    "${accel[@]}" \
    -m 3072 -smp 2 \
    -cdrom "$ISO" \
    -boot d \
    -display none \
    -serial "file:$LOG" \
    -monitor none \
    -no-reboot &
qemu_pid=$!
verdict=""
while kill -0 "$qemu_pid" 2>/dev/null; do
    if grep -qE "$FAIL_RE" "$LOG" 2>/dev/null; then verdict=firstboot; break; fi
    if grep -qE "$PASS_RE" "$LOG" 2>/dev/null; then verdict=pass; break; fi
    if (( SECONDS - start_s >= TIMEOUT )); then verdict=timeout; break; fi
    sleep 2
done
if kill -0 "$qemu_pid" 2>/dev/null; then
    # Whole process group (setsid above): no orphaned helpers.
    kill -- "-$qemu_pid" 2>/dev/null || kill "$qemu_pid" 2>/dev/null || true
fi
qemu_rc=0
wait "$qemu_pid" || qemu_rc=$?
elapsed_s=$((SECONDS - start_s))
log_bytes=$(wc -c < "$LOG" 2>/dev/null || echo 0)
echo "qemu exit=$qemu_rc elapsed=${elapsed_s}s serial_log_bytes=$log_bytes verdict=${verdict:-qemu-exited}"

# Final check on the complete log (QEMU may have exited on its own,
# e.g. guest reboot with -no-reboot, before the poll saw a marker).
if [[ "$verdict" != "firstboot" ]] && ! grep -qE "$FAIL_RE" "$LOG" \
        && grep -qE "$PASS_RE" "$LOG"; then
    echo "BOOT TEST PASSED: live system reached userspace (first-run/multi-user/login marker on serial console)"
    grep -m1 -E "$PASS_RE" "$LOG" || true
else
    if grep -qE "$FAIL_RE" "$LOG"; then
        echo "BOOT TEST FAILED: systemd-firstboot wizard is waiting on the console (preset locale/timezone/hostname missing); serial log tail:" >&2
    else
        echo "BOOT TEST FAILED: userspace markers missing (verdict=${verdict:-qemu-exited}); serial log tail:" >&2
    fi
    tail -n 50 "$LOG" >&2 || true
    if [[ "${GITHUB_ACTIONS:-}" == "true" ]]; then
        # Annotations are visible without downloading logs/artifacts.
        tail_text=$(tail -c 1500 "$LOG" 2>/dev/null | tr '\n' ' ' | sed 's/%/%25/g' || true)
        echo "::error title=Boot test failed qemu_exit=$qemu_rc elapsed=${elapsed_s}s log_bytes=$log_bytes::${tail_text:-serial log empty}"
    fi
    exit 1
fi
