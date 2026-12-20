#!/usr/bin/env bash
# ScarLiXoS archiso build hook (v21.1 slice A).
#
# mkarchiso runs this inside the airootfs chroot at build time and
# deletes it afterwards. It exists because the repository cannot rely
# on git file modes for the enable symlink (120000) or the exec bit
# (100755): both are created here, deterministically, at build time.
# Idempotent and fail-closed.
set -euo pipefail

# Enable the first-run unit (equivalent of `systemctl enable`).
mkdir -p /etc/systemd/system/multi-user.target.wants
ln -sf ../scarlix-first-run.service \
    /etc/systemd/system/multi-user.target.wants/scarlix-first-run.service

# First-run entry point must be executable in the image regardless of
# the mode it had in git (profiledef file_permissions also pins this).
chmod 0755 /usr/local/bin/scarlix-first-run
chmod 0755 /usr/local/bin/scarlix-installer
chmod 0755 /usr/local/bin/scarlix-hw-detect
chmod 0755 /usr/local/bin/scarlix-first-run-wizard
chmod 0755 /usr/local/bin/scarlix-rollback
chmod 0755 /usr/local/bin/scarlix-theme-import
chmod 0755 /usr/local/bin/scarlix-bar

# Live medium timezone preset (run #513): without /etc/localtime,
# systemd-firstboot opens its interactive wizard on the console and
# the headless boot test waits on the timezone prompt until timeout.
# Upstream releng ships the same preset (hostname + locale.conf +
# localtime symlink). The symlink is created here because the upload
# path cannot represent git mode 120000. Calamares locale/hwclock
# modules set the real timezone on the installed system, so UTC here
# never reaches an installed ScarLiXoS.
ln -sf /usr/share/zoneinfo/UTC /etc/localtime
