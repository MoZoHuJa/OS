#!/usr/bin/env bash
# measure-hw.sh — read-only evidence collector for the v21.7 hardware
# acceptance matrix (docs/HW_ACCEPTANCE.md).
#
# It changes nothing on the machine: it only reads firmware, CPU, RAM,
# GPU, disk and OS facts into an output directory and hashes them.
# The operator then fills the acceptance report with verdicts and
# evidence references (file names + sha256) and validates it with
# scarlix-acceptance. No secrets are collected; do not add any.
#
# Usage: acceptance/measure-hw.sh [output-dir]
set -euo pipefail

OUT="${1:-scarlix-hw-evidence-$(date +%Y%m%d-%H%M%S)}"
mkdir -p "$OUT"

collect() {
    local name="$1"; shift
    { "$@" || echo "unavailable: $*"; } > "$OUT/$name.txt" 2>&1 || true
}

collect uname uname -a
collect os-release cat /etc/os-release
collect cpu lscpu
collect memory free -h
collect firmware sh -c 'test -d /sys/firmware/efi && echo UEFI || echo BIOS-or-unknown'
collect secure-boot sh -c 'mokutil --sb-state 2>/dev/null || echo unknown'
collect gpu sh -c 'lspci | grep -Ei "vga|3d|display" || echo none-found'
collect disks lsblk -o NAME,SIZE,TYPE,FSTYPE,MOUNTPOINTS
collect filesystems df -h
collect scarlix-version sh -c 'cat /etc/scarlix/version 2>/dev/null || cat VERSION 2>/dev/null || echo unknown'
if command -v scarlix-hw-detect >/dev/null 2>&1; then
    collect hw-detect scarlix-hw-detect
fi
if command -v nvidia-smi >/dev/null 2>&1; then
    collect nvidia-smi nvidia-smi
fi

( cd "$OUT" && sha256sum ./*.txt > SHA256SUMS )
echo "Evidence written to $OUT (read-only collection, nothing changed)."
echo "Next: scarlix-acceptance template --class A --machine <name> > report.json"
echo "Fill verdicts with evidence per docs/HW_ACCEPTANCE.md, then:"
echo "  scarlix-acceptance validate report.json"
