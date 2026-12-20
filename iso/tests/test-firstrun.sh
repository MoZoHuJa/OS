#!/usr/bin/env bash
# Fixture tests for scarlix-hw-detect + scarlix-first-run-wizard (v21.1
# slice C). Offline, no root, no system changes: synthetic /proc, /sys
# and lspci outputs in a temp dir.
set -euo pipefail

ISO_DIR="$(cd "$(dirname "$0")/.." && pwd)"
BIN="$ISO_DIR/airootfs/usr/local/bin"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
pass=0
check() { # check DESCRIPTION CONDITION...
    local desc="$1"; shift
    if "$@"; then echo "PASS: $desc"; pass=$((pass+1));
    else echo "FAIL: $desc" >&2; exit 1; fi
}
contains() { grep -qxF "$2" <<<"$1"; }

fixture() { # fixture NAME RAM_GIB LSPCI_LINE [efi]
    local dir="$TMP/$1"
    mkdir -p "$dir/proc" "$dir/sys/block/nvme0n1" "$dir/sys/class/net/eth0"
    printf 'processor\t: 0\nmodel name\t: Fixture CPU\nprocessor\t: 1\n' > "$dir/proc/cpuinfo"
    printf 'MemTotal:       %s kB\n' "$(( $2 * 1024 * 1024 ))" > "$dir/proc/meminfo"
    echo 1000000000 > "$dir/sys/block/nvme0n1/size"
    printf '%s\n' "$3" > "$dir/lspci.txt"
    [[ "${4:-}" == "efi" ]] && mkdir -p "$dir/sys/firmware/efi"
    echo "$dir"
}
detect() { # detect FIXTURE_DIR [ACCEPTANCE_FILE]
    SCARLIX_HW_PROC="$1/proc" SCARLIX_HW_SYS="$1/sys" \
    SCARLIX_HW_LSPCI_FILE="$1/lspci.txt" \
    SCARLIX_HW_ACCEPTANCE="${2:-$TMP/no-acceptance.conf}" \
        bash "$BIN/scarlix-hw-detect"
}

# B: NVIDIA dGPU, plenty RAM, UEFI -> profile nvidia, class B (never A
# from detection alone).
d="$(fixture nvidia 32 '01:00.0 VGA compatible controller [0300]: NVIDIA Corporation GA102 [GeForce RTX 3090] [10de:2204]' efi)"
out="$(detect "$d")"
check "nvidia profile" contains "$out" "profile=nvidia"
check "nvidia class B without acceptance" contains "$out" "support_class=B"
check "uefi detected" contains "$out" "firmware=uefi"

# A: same hardware + acceptance allowlist entry -> class A.
echo "NVIDIA Corporation GA102 [GeForce RTX 3090]" > "$TMP/acceptance.conf"
out="$(detect "$d" "$TMP/acceptance.conf")"
check "acceptance allowlist grants A" contains "$out" "support_class=A"

# B: CPU-only, BIOS, enough RAM -> cpu-only profile, T2 CPU tier.
d="$(fixture cpuonly 16 '00:02.0 VGA compatible controller [0300]: Intel Corporation UHD Graphics 630 [8086:3e92]')"
out="$(detect "$d")"
check "intel igpu profile" contains "$out" "profile=intel"
check "bios detected" contains "$out" "firmware=bios"
d="$(fixture nogpu 16 '')"
out="$(detect "$d")"
check "no gpu cpu-only" contains "$out" "profile=cpu-only"
check "cpu-only tier" contains "$out" "inference_tier=t2-cpu"
check "cpu-only class B" contains "$out" "support_class=B"

# C: too little RAM.
d="$(fixture lowram 4 '01:00.0 VGA compatible controller [0300]: NVIDIA Corporation GP107 [10de:1c81]')"
out="$(detect "$d")"
check "low RAM class C" contains "$out" "support_class=C"
check "low RAM reason named" contains "$out" "class_reasons=ram-below-8GiB;"

# C: unknown GPU vendor.
d="$(fixture unknown 32 '01:00.0 VGA compatible controller [0300]: Acme Graphics Ultra [1234:5678]')"
out="$(detect "$d")"
check "unknown gpu class C" contains "$out" "support_class=C"
check "unknown gpu profile" contains "$out" "profile=unknown-gpu"

# AMD profile.
d="$(fixture amd 32 '03:00.0 VGA compatible controller [0300]: Advanced Micro Devices, Inc. [AMD/ATI] Navi 31 [1002:744c]' efi)"
out="$(detect "$d")"
check "amd profile" contains "$out" "profile=amd"
check "amd class B" contains "$out" "support_class=B"

# --- wizard -----------------------------------------------------------------
WSTATE="$TMP/wstate"; WETC="$TMP/wetc"
d="$(fixture wiz 32 '01:00.0 VGA compatible controller [0300]: NVIDIA Corporation GA102 [GeForce RTX 3090] [10de:2204]' efi)"
run_wizard() {
    SCARLIX_HW_PROC="$d/proc" SCARLIX_HW_SYS="$d/sys" \
    SCARLIX_HW_LSPCI_FILE="$d/lspci.txt" \
    SCARLIX_HW_DETECT_BIN="$BIN/scarlix-hw-detect" \
    SCARLIX_WIZARD_STATE_DIR="$WSTATE" SCARLIX_WIZARD_ETC_DIR="$WETC" \
    SCARLIX_WIZARD_INSTALL_SH="$TMP/no-install.sh" \
        bash "$BIN/scarlix-first-run-wizard" "$@"
}

out="$(run_wizard --dry-run)"
check "dry-run writes no state" test ! -e "$WSTATE"
check "dry-run prints plan" grep -q "Would write" <<<"$out"

out="$(run_wizard --noninteractive)"
check "wizard done marker" test -f "$WSTATE/.wizard-done"
check "opt-ins all off by default" test ! -s "$WETC/optins.env"
check "conf recorded" grep -qx "support_class=B" "$WETC/first-run.conf"
check "recovery file 0600" test "$(stat -c %a "$WSTATE/recovery-info.txt")" = "600"
check "recovery has no token value" bash -c "! grep -qiE 'token=[^ ]' '$WSTATE/recovery-info.txt'"

# Idempotent re-run + explicit opt-in recorded, others stay off.
out="$(SCARLIX_WIZARD_MEMORY=yes run_wizard --noninteractive)"
check "memory opt-in recorded" grep -qx "SCARLIHQ_MEMORY_ENABLED=true" "$WETC/optins.env"
check "gateway stays off" bash -c "! grep -q GATEWAY '$WETC/optins.env'"

# Provisioning stub is called once, then skipped via state.
echo '#!/usr/bin/env bash' > "$TMP/install.sh"
echo "touch $TMP/provisioned" >> "$TMP/install.sh"
SCARLIX_WIZARD_PROVISION=yes SCARLIX_WIZARD_INSTALL_SH="$TMP/install.sh" \
    SCARLIX_HW_PROC="$d/proc" SCARLIX_HW_SYS="$d/sys" \
    SCARLIX_HW_LSPCI_FILE="$d/lspci.txt" \
    SCARLIX_HW_DETECT_BIN="$BIN/scarlix-hw-detect" \
    SCARLIX_WIZARD_STATE_DIR="$WSTATE" SCARLIX_WIZARD_ETC_DIR="$WETC" \
    bash "$BIN/scarlix-first-run-wizard" --noninteractive >/dev/null
check "provisioning stub ran" test -f "$TMP/provisioned"
rm "$TMP/provisioned"
SCARLIX_WIZARD_PROVISION=yes SCARLIX_WIZARD_INSTALL_SH="$TMP/install.sh" \
    SCARLIX_HW_PROC="$d/proc" SCARLIX_HW_SYS="$d/sys" \
    SCARLIX_HW_LSPCI_FILE="$d/lspci.txt" \
    SCARLIX_HW_DETECT_BIN="$BIN/scarlix-hw-detect" \
    SCARLIX_WIZARD_STATE_DIR="$WSTATE" SCARLIX_WIZARD_ETC_DIR="$WETC" \
    bash "$BIN/scarlix-first-run-wizard" --noninteractive >/dev/null
check "provisioning skipped on re-run" test ! -e "$TMP/provisioned"

echo "test-firstrun: $pass checks passed"
