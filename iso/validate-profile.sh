#!/usr/bin/env bash
# Validate the ScarLiXoS archiso profile without building the ISO.
# Offline and read-only: structure, package policy, repository policy,
# version sync with the repository VERSION file, first-run skeleton.
# Exit 0 = profile is buildable in principle; it does NOT prove the ISO
# builds or boots — that needs mkarchiso on an Arch host (slice B).
set -euo pipefail

ISO_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO_DIR="$(cd "$ISO_DIR/.." && pwd)"
fail=0
err() { echo "FAIL: $1" >&2; fail=1; }
ok()  { echo "OK: $1"; }

# --- structure -------------------------------------------------------------
for f in profiledef.sh packages.x86_64 pacman.conf grub/grub.cfg \
         airootfs/etc/hostname \
         airootfs/etc/mkinitcpio.conf.d/archiso.conf \
         airootfs/etc/systemd/system/scarlix-first-run.service \
         airootfs/root/customize_airootfs.sh \
         airootfs/usr/local/bin/scarlix-first-run; do
    [[ -f "$ISO_DIR/$f" ]] || err "missing iso/$f"
done
# The enable symlink and exec bits are created at build time by the
# mkarchiso customize hook, not stored in git (the upload path cannot
# represent git modes 120000/100755). Require the hook and both of its
# operations instead of a checked-in symlink.
customize="$ISO_DIR/airootfs/root/customize_airootfs.sh"
if [[ -f "$customize" ]]; then
    bash -n "$customize" || err "customize_airootfs.sh is not valid bash"
    grep -q 'set -euo pipefail' "$customize" \
        || err "customize_airootfs.sh is not fail-closed (set -euo pipefail)"
    grep -q 'ln -sf ../scarlix-first-run.service' "$customize" \
        || err "customize_airootfs.sh does not enable scarlix-first-run.service"
    grep -q 'multi-user.target.wants/scarlix-first-run.service' "$customize" \
        || err "customize_airootfs.sh enable symlink target missing"
    grep -q 'chmod 0755 /usr/local/bin/scarlix-first-run' "$customize" \
        || err "customize_airootfs.sh does not set exec bit on scarlix-first-run"
fi
# A checked-in enable entry would be a plain file with the target path
# as text if uploaded without symlink mode — that must never ship.
[[ ! -e "$ISO_DIR/airootfs/etc/systemd/system/multi-user.target.wants/scarlix-first-run.service" ]] \
    || err "checked-in multi-user.target.wants entry present; enable via customize hook only"
bash -n "$ISO_DIR/profiledef.sh" || err "profiledef.sh is not valid bash"
bash -n "$ISO_DIR/airootfs/usr/local/bin/scarlix-first-run" || err "scarlix-first-run is not valid bash"
ok "structure"

# --- version sync ----------------------------------------------------------
# shellcheck disable=SC1091
source "$ISO_DIR/profiledef.sh"
repo_version="$(cat "$REPO_DIR/VERSION")"
[[ "$iso_version" == "$repo_version" ]] \
    || err "iso_version '$iso_version' != VERSION '$repo_version'"
[[ "$iso_name" == "scarlixos" ]] || err "iso_name must be scarlixos"
[[ "$arch" == "x86_64" ]] || err "arch must be x86_64"
ok "version $iso_version matches VERSION"

# --- package policy --------------------------------------------------------
pkgs="$(grep -vE '^\s*#|^\s*$' "$ISO_DIR/packages.x86_64")"
for required in base linux linux-firmware mkinitcpio-archiso grub \
                btrfs-progs snapper networkmanager docker; do
    grep -qx "$required" <<<"$pkgs" || err "required package missing: $required"
done
# The overlay being retired and anything AUR-only must never enter the ISO.
if grep -qiE 'endeavour|^yay$|^paru$|calamares' <<<"$pkgs"; then
    err "forbidden package in ISO profile (endeavouros/yay/paru/calamares)"
fi
dupes="$(sort <<<"$pkgs" | uniq -d)"
[[ -z "$dupes" ]] || err "duplicate packages: $dupes"
ok "packages ($(wc -l <<<"$pkgs") entries, no endeavouros/AUR/calamares)"

# --- repository policy -----------------------------------------------------
if grep -qiE '^\[.*endeavour' "$ISO_DIR/pacman.conf"; then
    err "EndeavourOS repository in iso/pacman.conf"
fi
for repo in core extra multilib; do
    grep -q "^\[$repo\]" "$ISO_DIR/pacman.conf" || err "pacman.conf missing [$repo]"
done
ok "pacman.conf: Arch core/extra/multilib only"

# --- boot menu -------------------------------------------------------------
grep -q '%ARCHISO_LABEL%' "$ISO_DIR/grub/grub.cfg" \
    || err "grub.cfg missing archiso label placeholder"
grep -q 'vmlinuz-linux' "$ISO_DIR/grub/grub.cfg" \
    || err "grub.cfg has no linux entry"
ok "grub menu"

# --- first-run skeleton safety ---------------------------------------------
# Slice A first-run must stay read-only apart from its own report: no
# account/token creation, no downloads, no service or network changes.
if grep -qE 'useradd|usermod|curl|wget|systemctl (enable|start)|pacman' \
        "$ISO_DIR/airootfs/usr/local/bin/scarlix-first-run"; then
    err "first-run skeleton performs actions reserved for slice C"
fi
grep -q 'ConditionPathExists=!/var/lib/scarlix/.first-run-done' \
    "$ISO_DIR/airootfs/etc/systemd/system/scarlix-first-run.service" \
    || err "first-run unit missing run-once condition"
ok "first-run skeleton is report-only"

if [[ $fail -ne 0 ]]; then
    echo "ISO profile validation FAILED" >&2
    exit 1
fi
echo "ISO profile validation passed (structure/policy only — ISO not built)"
