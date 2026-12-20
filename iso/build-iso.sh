#!/usr/bin/env bash
# Build the ScarLiXoS ISO inside an Arch container (v21.1 slice B).
#
# Run as root in a privileged archlinux container with the repository
# mounted at /work (see the iso-build CI job). Steps:
#   1. install archiso + build tools,
#   2. build Calamares from iso/calamares/PKGBUILD as an unprivileged
#      user (makepkg refuses root) into a build-only local repository —
#      Calamares is not in Arch extra and the ISO must not depend on AUR,
#   3. copy the profile, point its pacman.conf at the local repository,
#   4. mkarchiso, then sha256sum the result.
# The local repository exists only inside this build; the installed
# system never sees it.
set -euo pipefail

REPO_DIR="${REPO_DIR:-/work}"
OUT_DIR="${OUT_DIR:-$REPO_DIR/iso/out}"
WORK_DIR="${WORK_DIR:-/tmp/scarlix-archiso-work}"
LOCAL_REPO="/tmp/scarlix-local-repo"
PROFILE_COPY="/tmp/scarlix-profile"

if [[ "$(id -u)" -ne 0 ]]; then
    echo "build-iso.sh must run as root inside the Arch container" >&2
    exit 1
fi
command -v pacman >/dev/null 2>&1 || {
    echo "build-iso.sh requires an Arch environment (pacman not found)" >&2
    exit 1
}

echo "== installing build tools =="
pacman -Sy --noconfirm archlinux-keyring
pacman -Syu --noconfirm
pacman -S --noconfirm --needed archiso grub base-devel sudo git

echo "== building calamares from pinned PKGBUILD =="
id builder >/dev/null 2>&1 || useradd -m builder
echo 'builder ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/builder
chmod 440 /etc/sudoers.d/builder
rm -rf /tmp/calamares-build "$LOCAL_REPO"
mkdir -p /tmp/calamares-build "$LOCAL_REPO"
cp "$REPO_DIR/iso/calamares/PKGBUILD" /tmp/calamares-build/
chown -R builder:builder /tmp/calamares-build "$LOCAL_REPO"
sudo -u builder bash -euo pipefail -c \
    'cd /tmp/calamares-build && makepkg -s --noconfirm'
cp /tmp/calamares-build/calamares-*.pkg.tar.zst "$LOCAL_REPO/"
repo-add "$LOCAL_REPO/scarlix-local.db.tar.gz" "$LOCAL_REPO"/*.pkg.tar.zst

echo "== preparing profile copy with build-only local repository =="
rm -rf "$PROFILE_COPY" "$WORK_DIR"
cp -a "$REPO_DIR/iso" "$PROFILE_COPY"
# profiledef reads ../VERSION relative to the profile; keep that working.
cp "$REPO_DIR/VERSION" /tmp/VERSION
cat >> "$PROFILE_COPY/pacman.conf" <<EOF2

# Build-only local repository (Calamares). Appended by iso/build-iso.sh
# on the profile copy; the checked-in pacman.conf stays Arch-only.
[scarlix-local]
SigLevel = Optional TrustAll
Server = file://$LOCAL_REPO
EOF2

echo "== mkarchiso =="
mkdir -p "$OUT_DIR"
mkarchiso -v -w "$WORK_DIR" -o "$OUT_DIR" "$PROFILE_COPY"

echo "== SBOM + notices (slice D) =="
# From the built image's own pacman database, not packages.x86_64:
# the SBOM must describe what is actually in the ISO.
VERSION="$(cat "$REPO_DIR/VERSION")"
bash "$REPO_DIR/iso/generate-sbom.sh" \
    --pacman-local "$WORK_DIR/x86_64/airootfs/var/lib/pacman/local" \
    --version "$VERSION" \
    --out "$OUT_DIR/scarlixos-$VERSION.cdx.json" \
    --notices "$OUT_DIR/THIRD_PARTY_NOTICES.md"

echo "== checksum =="
cd "$OUT_DIR"
sha256sum ./*.iso | tee SHA256SUMS

echo "== update manifest (slice D) =="
# edge = manual builds for testers, stable = tagged releases; CI sets
# SCARLIX_CHANNEL from the ref, local builds default to edge.
bash "$REPO_DIR/iso/update-manifest.sh" \
    --channel "${SCARLIX_CHANNEL:-edge}" \
    --version "$VERSION" \
    --dir "$OUT_DIR" \
    --out "$OUT_DIR/update-manifest.json"
ls -lh ./*.iso
