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
         syslinux/syslinux.cfg \
         calamares/PKGBUILD build-iso.sh boot-test.sh \
         airootfs/etc/calamares/settings.conf \
         airootfs/etc/calamares/branding/scarlix/branding.desc \
         airootfs/usr/local/bin/scarlix-installer \
         airootfs/etc/hostname \
         airootfs/etc/locale.conf \
         airootfs/etc/vconsole.conf \
         airootfs/etc/mkinitcpio.conf.d/archiso.conf \
         airootfs/etc/systemd/system/scarlix-first-run.service \
         airootfs/root/customize_airootfs.sh \
         airootfs/usr/local/bin/scarlix-first-run \
         airootfs/usr/local/bin/scarlix-hw-detect \
         airootfs/usr/local/bin/scarlix-first-run-wizard \
         airootfs/usr/local/bin/scarlix-rollback \
         sign-release.sh verify-iso.sh generate-sbom.sh \
         update-manifest.sh check-update.sh \
         release-signing-key.asc RELEASE.md \
         airootfs/etc/greetd/config.toml \
         airootfs/etc/skel/.config/hypr/hyprland.conf \
         airootfs/etc/skel/.config/noctalia/settings.json \
         airootfs/etc/scarlix/desktop/obsidian-lattice.tokens.json \
         airootfs/usr/local/bin/scarlix-theme-import \
         airootfs/usr/local/bin/scarlix-bar \
         tests/test-firstrun.sh tests/test-slice-d.sh tests/test-desktop.sh \
         airootfs/usr/share/wayland-sessions/scarlix-gamescope.desktop \
         tests/test-gaming.sh; do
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
    grep -q 'chmod 0755 /usr/local/bin/scarlix-installer' "$customize" \
        || err "customize_airootfs.sh does not set exec bit on scarlix-installer"
    grep -q 'chmod 0755 /usr/local/bin/scarlix-hw-detect' "$customize" \
        || err "customize_airootfs.sh does not set exec bit on scarlix-hw-detect"
    grep -q 'chmod 0755 /usr/local/bin/scarlix-first-run-wizard' "$customize" \
        || err "customize_airootfs.sh does not set exec bit on scarlix-first-run-wizard"
    grep -q 'chmod 0755 /usr/local/bin/scarlix-rollback' "$customize" \
        || err "customize_airootfs.sh does not set exec bit on scarlix-rollback"
    grep -q 'chmod 0755 /usr/local/bin/scarlix-theme-import' "$customize" \
        || err "customize_airootfs.sh does not set exec bit on scarlix-theme-import"
    grep -q 'chmod 0755 /usr/local/bin/scarlix-bar' "$customize" \
        || err "customize_airootfs.sh does not set exec bit on scarlix-bar"
fi
# A checked-in enable entry would be a plain file with the target path
# as text if uploaded without symlink mode — that must never ship.
[[ ! -e "$ISO_DIR/airootfs/etc/systemd/system/multi-user.target.wants/scarlix-first-run.service" ]] \
    || err "checked-in multi-user.target.wants entry present; enable via customize hook only"
bash -n "$ISO_DIR/profiledef.sh" || err "profiledef.sh is not valid bash"
bash -n "$ISO_DIR/airootfs/usr/local/bin/scarlix-first-run" || err "scarlix-first-run is not valid bash"
bash -n "$ISO_DIR/airootfs/usr/local/bin/scarlix-installer" || err "scarlix-installer is not valid bash"
bash -n "$ISO_DIR/airootfs/usr/local/bin/scarlix-hw-detect" || err "scarlix-hw-detect is not valid bash"
bash -n "$ISO_DIR/airootfs/usr/local/bin/scarlix-first-run-wizard" || err "scarlix-first-run-wizard is not valid bash"
bash -n "$ISO_DIR/tests/test-firstrun.sh" || err "test-firstrun.sh is not valid bash"
bash -n "$ISO_DIR/tests/test-slice-d.sh" || err "test-slice-d.sh is not valid bash"
for s in sign-release.sh verify-iso.sh generate-sbom.sh \
         update-manifest.sh check-update.sh \
         airootfs/usr/local/bin/scarlix-rollback; do
    bash -n "$ISO_DIR/$s" || err "$s is not valid bash"
done
bash -n "$ISO_DIR/build-iso.sh" || err "build-iso.sh is not valid bash"
bash -n "$ISO_DIR/boot-test.sh" || err "boot-test.sh is not valid bash"
bash -n "$ISO_DIR/calamares/PKGBUILD" || err "calamares PKGBUILD is not valid bash"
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
for required in base linux linux-firmware mkinitcpio-archiso grub syslinux \
                btrfs-progs snapper networkmanager docker \
                calamares cage qt6-wayland; do
    grep -qx "$required" <<<"$pkgs" || err "required package missing: $required"
done
# The overlay being retired and anything AUR-only must never enter the ISO.
if grep -qiE 'endeavour|^yay$|^paru$' <<<"$pkgs"; then
    err "forbidden package in ISO profile (endeavouros/yay/paru)"
fi
# Calamares is not in Arch extra: it may only enter the image from the
# pinned own PKGBUILD built by iso/build-iso.sh, never from AUR.
grep -q '^pkgname=calamares$' "$ISO_DIR/calamares/PKGBUILD" \
    || err "calamares PKGBUILD pkgname mismatch"
grep -qE "^sha256sums=\('[0-9a-f]{64}'\)" "$ISO_DIR/calamares/PKGBUILD" \
    || err "calamares PKGBUILD must pin a sha256 of the upstream tarball"
grep -q 'codeberg.org/Calamares/calamares/releases/download' "$ISO_DIR/calamares/PKGBUILD" \
    || err "calamares PKGBUILD source must be the upstream release tarball"
if grep -qiE 'aur\.archlinux|endeavour' "$ISO_DIR/calamares/PKGBUILD"; then
    err "calamares PKGBUILD references AUR/EndeavourOS"
fi
dupes="$(sort <<<"$pkgs" | uniq -d)"
[[ -z "$dupes" ]] || err "duplicate packages: $dupes"
ok "packages ($(wc -l <<<"$pkgs") entries, no endeavouros/AUR; calamares own-built)"

# --- repository policy -----------------------------------------------------
if grep -qiE '^\[.*endeavour' "$ISO_DIR/pacman.conf"; then
    err "EndeavourOS repository in iso/pacman.conf"
fi
for repo in core extra multilib; do
    grep -q "^\[$repo\]" "$ISO_DIR/pacman.conf" || err "pacman.conf missing [$repo]"
done
ok "pacman.conf: Arch core/extra/multilib only"

# --- boot modes + menus ------------------------------------------------------
# archiso boot modes (current, simplified names): bios.syslinux,
# uefi.grub, uefi.systemd-boot. There is NO GRUB-for-BIOS mode: the
# first iso-build run (CI #501) failed mkarchiso validation on
# 'bios.grub.mbr'/'bios.grub.eltorito', which this validator had let
# through. Deprecated granular names (bios.syslinux.mbr,
# uefi-x64.grub.esp, ...) are rejected too so the profile cannot drift
# back to names current archiso only upgrades with a warning.
# uefi.grub and uefi.systemd-boot must not be combined (mkarchiso
# rejects the pair).
for mode in "${bootmodes[@]}"; do
    case "$mode" in
        bios.syslinux|uefi.grub|uefi.systemd-boot) ;;
        *) err "invalid archiso bootmode: $mode" ;;
    esac
done
printf '%s\n' "${bootmodes[@]}" | grep -qx 'bios.syslinux' \
    || err "bootmodes must include bios.syslinux (BIOS machines, decision 4C)"
printf '%s\n' "${bootmodes[@]}" | grep -qx 'uefi.grub' \
    || err "bootmodes must include uefi.grub"
if printf '%s\n' "${bootmodes[@]}" | grep -qx 'uefi.systemd-boot'; then
    err "uefi.systemd-boot must not be combined with uefi.grub"
fi
grep -q '%ARCHISO_LABEL%' "$ISO_DIR/grub/grub.cfg" \
    || err "grub.cfg missing archiso label placeholder"
grep -q 'vmlinuz-linux' "$ISO_DIR/grub/grub.cfg" \
    || err "grub.cfg has no linux entry"
grep -q '%ARCHISO_LABEL%' "$ISO_DIR/syslinux/syslinux.cfg" \
    || err "syslinux.cfg missing archiso label placeholder"
grep -q '%INSTALL_DIR%' "$ISO_DIR/syslinux/syslinux.cfg" \
    || err "syslinux.cfg missing install dir placeholder"
grep -q 'vmlinuz-linux' "$ISO_DIR/syslinux/syslinux.cfg" \
    || err "syslinux.cfg has no linux entry"
grep -q 'vmlinuz-linux-lts' "$ISO_DIR/syslinux/syslinux.cfg" \
    || err "syslinux.cfg has no linux-lts entry"
grep -q 'console=ttyS0' "$ISO_DIR/syslinux/syslinux.cfg" \
    || err "syslinux.cfg missing serial console for the CI boot test"
grep -qE '^DEFAULT ' "$ISO_DIR/syslinux/syslinux.cfg" \
    || err "syslinux.cfg has no DEFAULT entry (boot test must auto-boot)"
# Boot entry paths must be absolute from the ISO root, as in upstream
# archiso releng (archiso_sys-linux.cfg). Run #504 built the ISO but the
# QEMU boot test timed out with an empty serial log: the syslinux entry
# used relative ../../%INSTALL_DIR%/... paths, which point above the
# medium root from /syslinux/, so the kernel likely never started and
# the bootloader error went only to the (absent) display. This validator
# previously checked placeholders only, not the path shape.
if grep -vE '^\s*#' "$ISO_DIR/syslinux/syslinux.cfg" | grep -qE '(^|[[:space:],])\.\./'; then
    err "syslinux.cfg uses relative ../ paths; kernel/initrd paths must be absolute /%INSTALL_DIR%/..."
fi
for entry in 'LINUX /%INSTALL_DIR%/boot/x86_64/vmlinuz-linux' \
             'LINUX /%INSTALL_DIR%/boot/x86_64/vmlinuz-linux-lts' \
             'INITRD /%INSTALL_DIR%/boot/x86_64/initramfs-linux.img' \
             'INITRD /%INSTALL_DIR%/boot/x86_64/initramfs-linux-lts.img'; do
    grep -qF "$entry" "$ISO_DIR/syslinux/syslinux.cfg" \
        || err "syslinux.cfg missing absolute boot entry: $entry"
done
# Run #510: syslinux looped on missing /scarlix/boot/intel-ucode.img.
# intel-ucode/amd-ucode packages were already present; current Arch
# embeds microcode into initramfs via mkinitcpio 'microcode' hook and
# mkarchiso does not place *-ucode.img on the ISO. Boot entries must
# reference only initramfs, and the hook + packages must stay.
for cfg in syslinux/syslinux.cfg grub/grub.cfg; do
    if grep -vE '^\s*#' "$ISO_DIR/$cfg" | grep -q -- '-ucode.img'; then
        err "$cfg references *-ucode.img, which mkarchiso does not place on the ISO (run #510); microcode is embedded via mkinitcpio hook"
    fi
done
grep -qx 'intel-ucode' "$ISO_DIR/packages.x86_64" || err "packages.x86_64 missing intel-ucode"
grep -qx 'amd-ucode' "$ISO_DIR/packages.x86_64" || err "packages.x86_64 missing amd-ucode"
grep -q 'microcode' "$ISO_DIR/airootfs/etc/mkinitcpio.conf.d/archiso.conf" \
    || err "mkinitcpio archiso.conf missing microcode hook"
if grep -vE '^\s*#' "$ISO_DIR/grub/grub.cfg" | grep -qE '(^|[[:space:]])\.\./'; then
    err "grub.cfg uses relative ../ paths; kernel/initrd paths must be absolute /%INSTALL_DIR%/..."
fi
grep -qE '^SERIAL 0 115200$' "$ISO_DIR/syslinux/syslinux.cfg" \
    || err "syslinux.cfg missing 'SERIAL 0 115200' (bootloader errors must reach the serial log)"
for cfg in syslinux/syslinux.cfg grub/grub.cfg; do
    [[ "$(grep -c 'earlyprintk=serial,ttyS0,115200' "$ISO_DIR/$cfg")" -eq 2 ]] \
        || err "$cfg must carry earlyprintk=serial,ttyS0,115200 on both kernel entries"
    [[ "$(grep -c 'console=ttyS0,115200' "$ISO_DIR/$cfg")" -eq 2 ]] \
        || err "$cfg must carry console=ttyS0,115200 on both kernel entries"
done
grep -q 'BOOT_LOG' "$ISO_DIR/boot-test.sh" \
    || err "boot-test.sh must keep the serial log at BOOT_LOG for CI artifacts"
# Run #507: BOOT_LOG inside iso/out (root-owned from the privileged
# build container) killed the boot test before QEMU started. The
# fallback in boot-test.sh is a safety net, not the plan: CI must
# point BOOT_LOG at runner-owned storage and upload it from there.
grep -q 'not writable; falling back' "$ISO_DIR/boot-test.sh" \
    || err "boot-test.sh missing unwritable-BOOT_LOG fallback (run #507)"
CI_YML="$ISO_DIR/../.github/workflows/ci.yml"
if [[ -f "$CI_YML" ]]; then
    grep -qF 'BOOT_LOG=${{ runner.temp }}/boot-serial.log' "$CI_YML" \
        || err "ci.yml must set BOOT_LOG under runner.temp, not iso/out (run #507)"
    if grep -q 'iso/out/boot-serial.log' "$CI_YML"; then
        err "ci.yml still references iso/out/boot-serial.log (root-owned, run #507)"
    fi
    grep -q 'scarlixos-boot-log' "$CI_YML" \
        || err "ci.yml missing standalone scarlixos-boot-log artifact"
fi
# Run #513: kernel + systemd booted, but systemd-firstboot waited on
# ttyS0 for a timezone answer until the 300s timeout. Like upstream
# releng, the live medium must preset hostname + locale + timezone
# (+ keymap) so firstboot has nothing to ask. Calamares machineid/
# localecfg/locale/keyboard/networkcfg/hwclock modules overwrite all
# of these on the installed system.
grep -qx 'LANG=C.UTF-8' "$ISO_DIR/airootfs/etc/locale.conf" \
    || err "airootfs/etc/locale.conf must preset LANG=C.UTF-8 (firstboot, run #513)"
grep -qx 'KEYMAP=us' "$ISO_DIR/airootfs/etc/vconsole.conf" \
    || err "airootfs/etc/vconsole.conf must preset KEYMAP=us (firstboot, run #513)"
[[ -s "$ISO_DIR/airootfs/etc/hostname" ]] \
    || err "airootfs/etc/hostname must preset the live hostname (firstboot, run #513)"
grep -q 'ln -sf /usr/share/zoneinfo/UTC /etc/localtime' "$customize" \
    || err "customize_airootfs.sh must preset /etc/localtime -> UTC (firstboot, run #513)"
[[ ! -e "$ISO_DIR/airootfs/etc/localtime" ]] \
    || err "checked-in airootfs/etc/localtime present; symlink via customize hook only"
# Boot test must pass on userspace markers and fail fast on the
# firstboot prompt; 'Linux version'/'systemd[1]' never reached the
# serial log in run #513 even though systemd targets were reached.
grep -q 'SCARLIX_FIRST_RUN_DONE' "$ISO_DIR/boot-test.sh" \
    || err "boot-test.sh missing first-run pass marker"
grep -q 'Please enter the new timezone' "$ISO_DIR/boot-test.sh" \
    || err "boot-test.sh must fail fast on the systemd-firstboot prompt (run #513)"
grep -q 'SCARLIX_FIRST_RUN_DONE' "$ISO_DIR/airootfs/usr/local/bin/scarlix-first-run" \
    || err "scarlix-first-run does not emit the boot-test marker"
grep -q 'StandardOutput=journal+console' \
    "$ISO_DIR/airootfs/etc/systemd/system/scarlix-first-run.service" \
    || err "first-run unit must send its marker to the console"
ok "bootmodes bios.syslinux + uefi.grub, grub + syslinux menus, absolute boot paths + serial"

# --- first-run safety (slices A+C) -----------------------------------------
# First-run stays read-only apart from its own report/markers: no
# account/token creation, no downloads, no service or network changes.
# HW detection is pure read; the wizard records choices and delegates
# provisioning to install.sh, opt-ins off unless explicitly enabled.
if grep -qE 'useradd|usermod|curl|wget|systemctl (enable|start)|pacman' \
        "$ISO_DIR/airootfs/usr/local/bin/scarlix-first-run"; then
    err "first-run skeleton performs actions reserved for slice C"
fi
grep -q 'ConditionPathExists=!/var/lib/scarlix/.first-run-done' \
    "$ISO_DIR/airootfs/etc/systemd/system/scarlix-first-run.service" \
    || err "first-run unit missing run-once condition"
grep -q 'scarlix-hw-detect' "$ISO_DIR/airootfs/usr/local/bin/scarlix-first-run" \
    || err "first-run does not use scarlix-hw-detect"
grep -q 'wizard-pending' "$ISO_DIR/airootfs/usr/local/bin/scarlix-first-run" \
    || err "first-run does not leave the wizard-pending marker"
if grep -qE 'useradd|usermod|curl|wget|pacman|systemctl (enable|start)' \
        "$ISO_DIR/airootfs/usr/local/bin/scarlix-hw-detect"; then
    err "hw-detect performs system changes; detection must stay read-only"
fi
grep -q 'support_class' "$ISO_DIR/airootfs/usr/local/bin/scarlix-hw-detect" \
    || err "hw-detect does not classify the support class"
grep -q 'hw-acceptance' "$ISO_DIR/airootfs/usr/local/bin/scarlix-hw-detect" \
    || err "hw-detect class A must require the acceptance allowlist"
if grep -qE 'echo.*TOKEN|printf.*TOKEN' \
        "$ISO_DIR/airootfs/usr/local/bin/scarlix-first-run-wizard"; then
    err "wizard prints a token; tokens must never reach stdout/logs"
fi
grep -q 'SCARLIHQ_GATEWAY_ENABLED' "$ISO_DIR/airootfs/usr/local/bin/scarlix-first-run-wizard" \
    || err "wizard does not record the gateway opt-in"
grep -q -- '--dry-run' "$ISO_DIR/airootfs/usr/local/bin/scarlix-first-run-wizard" \
    || err "wizard has no dry-run mode"
bash "$ISO_DIR/tests/test-firstrun.sh" >/dev/null \
    || err "firstrun fixture tests failed"
ok "first-run report-only, hw-detect read-only, wizard opt-ins off by default"

# --- calamares installer config (slice B) ----------------------------------
# YAML validity (when PyYAML is available), module sequence sanity,
# Btrfs subvolumes identical to the iso/README.md layout table, offline
# install invariants (no downloads, installer removed from target).
python3 - "$ISO_DIR" <<'PYEOF' || err "calamares config validation failed"
import pathlib, re, sys
iso = pathlib.Path(sys.argv[1])
cal = iso / "airootfs/etc/calamares"
errors = []
try:
    import yaml
except ImportError:
    yaml = None
    print("NOTE: PyYAML unavailable, structural checks only")

def load(path):
    text = path.read_text()
    if yaml is not None:
        try:
            return yaml.safe_load(text)
        except Exception as e:
            errors.append(f"{path.name}: invalid YAML: {e}")
            return None
    return text

settings = load(cal / "settings.conf")
known = {"welcome","locale","keyboard","partition","users","summary",
         "mount","unpackfs","machineid","fstab","localecfg","networkcfg",
         "hwclock","services-systemd","bootloader","shellprocess",
         "packages","umount","finished"}
seq_modules = []
if isinstance(settings, dict):
    if settings.get("branding") != "scarlix":
        errors.append("settings.conf branding must be scarlix")
    for phase in settings.get("sequence", []):
        for _kind, mods in phase.items():
            seq_modules += [m.split("@")[0] for m in mods]
    unknown = set(seq_modules) - known
    if unknown:
        errors.append(f"unknown calamares modules in sequence: {sorted(unknown)}")
    for required in ("partition","users","bootloader","packages","unpackfs"):
        if required not in seq_modules:
            errors.append(f"required module missing from sequence: {required}")
    # every configured module file must exist for modules we configure
    for conf in (cal / "modules").glob("*.conf"):
        load(conf)
mount = load(cal / "modules/mount.conf")
readme = (iso / "README.md").read_text()
layout = re.findall(r"^\| `(@[a-z_]*)` \| `([^`]+)`", readme, re.M)
readme_map = {mount_point: "/" + sub for sub, mount_point in layout}
if isinstance(mount, dict):
    conf_map = {e["mountPoint"]: e["subvolume"]
                for e in mount.get("btrfsSubvolumes", [])}
    if conf_map != readme_map:
        errors.append(f"btrfsSubvolumes {conf_map} != README layout {readme_map}")
packages = load(cal / "modules/packages.conf")
if isinstance(packages, dict):
    if packages.get("update_db") or packages.get("update_system"):
        errors.append("packages.conf must stay offline (update_db/update_system false)")
    removed = [p for op in packages.get("operations", [])
               for p in op.get("remove", [])]
    for pkg in ("calamares", "cage"):
        if pkg not in removed:
            errors.append(f"packages.conf must remove {pkg} from the target")
unpack = load(cal / "modules/unpackfs.conf")
if isinstance(unpack, dict):
    src = unpack["unpack"][0]["source"]
    if not src.endswith("/scarlix/x86_64/airootfs.sfs"):
        errors.append(f"unpackfs source does not match install_dir: {src}")
for path in cal.rglob("*"):
    if path.is_file() and re.search(r"endeavour|aur\.archlinux",
                                    path.read_text(errors="ignore"), re.I):
        errors.append(f"{path.relative_to(cal)} references EndeavourOS/AUR")
for e in errors:
    print(f"FAIL: {e}", file=sys.stderr)
sys.exit(1 if errors else 0)
PYEOF
ok "calamares config (modules, btrfs layout = README, offline, branding)"

# --- release plumbing (slice D) --------------------------------------------
# Signing key only from the environment/CI secret, never the repo;
# unsigned builds warn loudly; verification refuses the placeholder
# key; update check is fail-closed; SBOM comes from the image package
# database; rollback is dry-run by default.
if grep -rq 'PRIVATE KEY[ ]BLOCK' "$ISO_DIR" --exclude-dir=out; then
    err "private key material in iso/ — signing keys never enter the repo"
fi
grep -q 'SCARLIX_SIGNING_KEY_ASC' "$ISO_DIR/sign-release.sh" \
    || err "sign-release.sh must take the key from the environment"
grep -q 'stays UNSIGNED' "$ISO_DIR/sign-release.sh" \
    || err "sign-release.sh must warn loudly when unsigned"
grep -q 'PLACEHOLDER' "$ISO_DIR/verify-iso.sh" \
    || err "verify-iso.sh must refuse the placeholder public key"
grep -q 'scarlix.update/v1' "$ISO_DIR/update-manifest.sh" \
    || err "update-manifest.sh missing scarlix.update/v1 schema"
grep -q 'allow-unsigned' "$ISO_DIR/check-update.sh" \
    || err "check-update.sh must refuse unsigned manifests by default"
grep -q 'CycloneDX' "$ISO_DIR/generate-sbom.sh" \
    || err "generate-sbom.sh must emit CycloneDX"
grep -q 'var/lib/pacman/local' "$ISO_DIR/build-iso.sh" \
    || err "build-iso.sh must generate the SBOM from the image package database"
grep -q 'update-manifest.sh' "$ISO_DIR/build-iso.sh" \
    || err "build-iso.sh must generate the update manifest"
grep -q 'dry-run: nothing changed' "$ISO_DIR/airootfs/usr/local/bin/scarlix-rollback" \
    || err "scarlix-rollback must default to dry-run"
grep -q 'yes-i-understand' "$ISO_DIR/airootfs/usr/local/bin/scarlix-rollback" \
    || err "scarlix-rollback --apply must need explicit confirmation"
if [[ -f "$CI_YML" ]]; then
    grep -q 'sign-release.sh' "$CI_YML" \
        || err "ci.yml missing the release signing step"
    grep -q 'SCARLIX_CHANNEL' "$CI_YML" \
        || err "ci.yml must pass the update channel to the build"
    grep -q 'cdx.json' "$CI_YML" \
        || err "ci.yml must upload the SBOM artifact"
    grep -q 'update-manifest.json' "$CI_YML" \
        || err "ci.yml must upload the update manifest artifact"
fi
bash "$ISO_DIR/tests/test-slice-d.sh" >/dev/null \
    || err "slice-d fixture tests failed"
ok "release plumbing: signing/SBOM/update/rollback (slice D)"

# --- desktop (v21.5 slice C) -----------------------------------------------
# Family desktop from the start (1B), Hyprland only (2A), Obsidian
# Lattice + SUDP themes + free per-user Noctalia settings (3B+3C),
# bar with typed actions (4B), password login without auto-login
# (5A), minimal app set (6A), gaming deferred to slice D (7C).
# Hyprland and Noctalia are both in Arch extra (verified 2026-12-20),
# so no own PKGBUILD is needed; the session itself is UNVERIFIED
# until it runs on hardware — this validator checks configuration
# and policy only.
for required in hyprland noctalia greetd greetd-tuigreet firefox thunar foot; do
    grep -qx "$required" <<<"$pkgs" || err "desktop package missing: $required"
done
if grep -qxE 'sunshine|niri' <<<"$pkgs"; then
    err "sunshine (AUR-only) or second compositor in profile (7C/2A)"
fi
if grep -q '^\[initial_session\]' "$ISO_DIR/airootfs/etc/greetd/config.toml"; then
    err "greetd initial_session present: auto-login is forbidden (5A)"
fi
grep -q 'tuigreet' "$ISO_DIR/airootfs/etc/greetd/config.toml" \
    || err "greetd must use tuigreet"
grep -q 'doAutologin: false' "$ISO_DIR/airootfs/etc/calamares/modules/users.conf" \
    || err "installer auto-login must stay off (5A)"
if grep -qE '^    - docker$' "$ISO_DIR/airootfs/etc/calamares/modules/users.conf"; then
    err "docker group must not be a family default (1B)"
fi
grep -q 'name: greetd' "$ISO_DIR/airootfs/etc/calamares/modules/services-systemd.conf" \
    || err "greetd must be enabled on the installed system"
grep -q 'exec-once = noctalia' "$ISO_DIR/airootfs/etc/skel/.config/hypr/hyprland.conf" \
    || err "skel Hyprland config must start Noctalia"
python3 -m json.tool "$ISO_DIR/airootfs/etc/skel/.config/noctalia/settings.json" >/dev/null \
    || err "skel Noctalia settings are not valid JSON"
python3 -m json.tool "$ISO_DIR/airootfs/etc/scarlix/desktop/obsidian-lattice.tokens.json" >/dev/null \
    || err "Obsidian Lattice tokens are not valid JSON"
python3 -m py_compile "$ISO_DIR/airootfs/usr/local/bin/scarlix-theme-import" \
    "$ISO_DIR/airootfs/usr/local/bin/scarlix-bar" \
    || err "desktop helper scripts do not compile"
if grep -qE 'os\.system|shell=True|subprocess' "$ISO_DIR/airootfs/usr/local/bin/scarlix-bar"; then
    err "scarlix-bar must use typed API actions only, no shell (4B)"
fi
bash "$ISO_DIR/tests/test-desktop.sh" >/dev/null \
    || err "desktop fixture tests failed"
ok "desktop: Hyprland+Noctalia, greetd password login, family profiles (slice C)"

# --- gaming + modes (v21.5 slice D) -----------------------------------------
# Gamescope/Steam session (7C), canonical mode definitions with GPU
# arbitration, confirmation instead of killall, Sunshine without
# privileged/host networking. Session UNVERIFIED until hardware.
for required in gamescope steam mangohud lib32-mangohud gamemode lib32-gamemode; do
    grep -qx "$required" <<<"$pkgs" || err "gaming package missing: $required"
done
grep -q '^Exec=/usr/bin/gamescope -e -- /usr/bin/steam -tenfoot$' \
    "$ISO_DIR/airootfs/usr/share/wayland-sessions/scarlix-gamescope.desktop" \
    || err "gamescope session must exec gamescope + steam -tenfoot"
grep -q 'gaming_drivers=' "$ISO_DIR/airootfs/usr/local/bin/scarlix-hw-detect" \
    || err "hw-detect must report per-profile gaming_drivers"
bash "$ISO_DIR/tests/test-gaming.sh" >/dev/null \
    || err "gaming fixture tests failed"
ok "gaming: Gamescope/Steam session, modes, bounded Sunshine (slice D)"

if [[ $fail -ne 0 ]]; then
    echo "ISO profile validation FAILED" >&2
    exit 1
fi
echo "ISO profile validation passed (structure/policy only — ISO not built)"
