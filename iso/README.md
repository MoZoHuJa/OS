# ScarLiXoS Arch ISO Alpha — archiso profile (v21.1 slice A)

First slice of v21.1: the profile skeleton. It defines what the ISO will
contain and proves the profile is internally consistent; it does **not**
yet produce a tested bootable image.

## Build (not yet verified)

Requires an Arch host (or Arch container) with `archiso` installed and
root privileges for `mkarchiso`:

```sh
sudo pacman -S archiso
sudo mkarchiso -v -w /tmp/scarlix-work -o out iso/
```

Validate without building (any Linux, offline):

```sh
bash iso/validate-profile.sh
```

## Decisions in this slice

- **Bootloader: GRUB** for BIOS and UEFI. Broad hardware reach (4C),
  dual-boot via os-prober, and Btrfs snapshot entries in one menu.
  systemd-boot is UEFI-only and would exclude BIOS machines.
- **Arch repositories only** (`core`/`extra`/`multilib`). No EndeavourOS
  repo — the overlay is being retired (2B). No AUR helper in the image:
  nothing ScarLiXoS needs may depend on AUR.
- **Minimal package set**: bootable base, both kernels (`linux` +
  `linux-lts` fallback), firmware/microcode, Btrfs + snapper, networking,
  Docker. No desktop/gaming (v21.5), no GPU drivers/CUDA (HW profiles,
  slice C), no Calamares yet (slice B), no models (first-run download
  with hash verification, slice C).
- **Version from `../VERSION`** so the ISO label can never drift from the
  release it was built from.
- **Enable symlink + exec bits are made at build time**, not stored in
  git: `airootfs/root/customize_airootfs.sh` (the standard mkarchiso
  chroot hook) creates the `multi-user.target.wants` symlink and sets
  `0755` on `scarlix-first-run`; `profiledef.sh` `file_permissions`
  pins the same modes. The upload path used for this repository cannot
  represent git modes `120000`/`100755`, so nothing in the profile may
  rely on them. `validate-profile.sh` is likewise invoked via `bash`.
- **First-run is a skeleton**: a run-once unit that writes a local
  hardware report and nothing else. Accounts, tokens, network setup and
  the wizard are slice C.

## Btrfs layout (installer target, slice B)

| Subvolume | Mount | Purpose |
|---|---|---|
| `@` | `/` | system, snapshotted before updates |
| `@home` | `/home` | user data, not rolled back with the system |
| `@var_log` | `/var/log` | logs survive rollback |
| `@var_lib_scarlix` | `/var/lib/scarlix` | ScarLiXoS state, excluded from system rollback |
| `@models` | `/models` | model weights, large, never snapshotted |
| `@snapshots` | `/.snapshots` | snapper snapshots |

Rollback = boot a snapshot from the GRUB menu; `@home`, ScarLiXoS state
and models are untouched by a system rollback.

## Remaining v21.1 slices

- **B — Installer**: Calamares configuration/modules (partitions with the
  layout above, optional disk encryption, user, GRUB, post-install
  provisioning), first real `mkarchiso` build in CI, boot test in VM.
- **C — First-run + HW detection**: wizard (admin account/tokens, family
  profiles, network, starter model with hash check, self-test), GPU/CPU
  profiles (NVIDIA/AMD/Intel/CPU-only), support class A/B/C, HW report.
- **D — Signing + update channel**: ISO checksum/signature and
  verification guide, stable/edge channels, snapshot-before-update and
  rollback drill, SBOM generation at build time.

Hardware acceptance (clean install on class-A and CPU-only machines,
rollback drill, encryption/dual-boot in VM) stays a v21.1 DoD gate and
needs real machines; nothing in slice A claims it.
