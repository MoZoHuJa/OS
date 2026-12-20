#!/usr/bin/env bash
# shellcheck disable=SC2034  # variables are consumed by mkarchiso
# ScarLiXoS Arch ISO Alpha profile (v21.1 slice A).
# Build (Arch host, root): mkarchiso -v -w /tmp/scarlix-work -o out iso/
# The version comes from the repository VERSION file so the ISO can never
# silently drift from the release it was built from.
_iso_version="$(cat "$(dirname "${BASH_SOURCE[0]}")/../VERSION" 2>/dev/null || echo unknown)"
iso_name="scarlixos"
iso_label="SCARLIXOS_${_iso_version//./_}"
iso_publisher="ScarLiXoS <https://github.com/MoZoHuJa/OS>"
iso_application="ScarLiXoS Live/Install Alpha"
iso_version="${_iso_version}"
install_dir="scarlix"
buildmodes=('iso')
# Live medium boot loaders, as archiso supports them: syslinux for BIOS,
# GRUB for UEFI (archiso has no GRUB-for-BIOS boot mode; the first
# iso-build run, CI #501, rejected bios.grub.*). Broad hardware reach
# (decision 4C) is preserved. The INSTALLED system still gets GRUB for
# BIOS and UEFI from Calamares (dual-boot via os-prober, Btrfs snapshot
# entries in one menu) — that is separate from the live medium.
bootmodes=('bios.syslinux'
           'uefi.grub')
arch="x86_64"
pacman_conf="pacman.conf"
airootfs_image_type="squashfs"
airootfs_image_tool_options=('-comp' 'xz' '-Xbcj' 'x86' '-b' '1M' '-Xdict-size' '1M')
declare -A file_permissions
file_permissions=(
  ["/etc/shadow"]="0:0:400"
  ["/usr/local/bin/scarlix-first-run"]="0:0:755"
  ["/usr/local/bin/scarlix-installer"]="0:0:755"
  ["/usr/local/bin/scarlix-hw-detect"]="0:0:755"
  ["/usr/local/bin/scarlix-first-run-wizard"]="0:0:755"
  ["/usr/local/bin/scarlix-rollback"]="0:0:755"
  ["/root/customize_airootfs.sh"]="0:0:755"
)
