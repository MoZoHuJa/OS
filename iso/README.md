> **Aktuálny stav (2026-12-22):** kód v21.7, v21.0–v21.6 a v21.7 A–C uzavreté v kóde, slice D HW dôkaz otvorený, pre-release v21.5-alpha unsigned, HW acceptance otvorená, VERSION 20.0.1 historická.

# ScarLiXoS Arch ISO Alpha — archiso profile (v21.1 slices A–D)

Slice A defined the profile skeleton; slice B adds the Calamares
installer configuration and the first real CI build. The ISO built for
the first time in CI run #504 (2026-12-20); run #516 boot-tested
green in headless QEMU (BIOS/syslinux, 32s) after the boot-path,
boot-log, microcode-reference and systemd-firstboot fixes. Slice D
adds release plumbing: checksum signing, update-channel manifest,
rollback tool and SBOM (see `iso/RELEASE.md`). UEFI boot, Calamares
install, LUKS/dual-boot and hardware acceptance are still unproven.

## Build

In CI: run the `iso-build` job (Actions → CI → Run workflow, or push a
`v*` tag). It builds Calamares, runs `mkarchiso` in a privileged Arch
container, boot-tests the ISO in headless QEMU, and uploads the ISO +
`SHA256SUMS` as an artifact. The job is manual/tag only — too heavy
for every pull request; `iso-profile` validates the profile on PRs.

Locally (Arch host or privileged Arch container, repository at /work):

```sh
bash iso/build-iso.sh
bash iso/boot-test.sh iso/out/*.iso
```

**Calamares is not in the Arch repositories** (checked 2026-12-20: only
AUR carries it, and nothing in the image may depend on AUR). CI builds
it from `iso/calamares/PKGBUILD` — pinned upstream 3.4.2 tarball with
published SHA256 — into a build-only local repository. The installed
system never sees that repository, and the installer removes Calamares
and cage from the target. The live session runs the installer in a
minimal cage Wayland kiosk (`scarlix-installer`); there is no desktop
until v21.5. Installation is offline (unpacks the live squashfs);
ScarliHQ provisioning stays with the first-run wizard (slice C).

Validate without building (any Linux, offline):

```sh
bash iso/validate-profile.sh
```

## Decisions in this slice

- **Boot loaders: syslinux (BIOS) + GRUB (UEFI)** on the live medium —
  the combination archiso supports (`bootmodes=('bios.syslinux'
  'uefi.grub')`); archiso has no GRUB-for-BIOS boot mode, which the
  first `iso-build` run (CI #501) proved by rejecting `bios.grub.*`.
  Broad hardware reach (4C) is preserved; systemd-boot is UEFI-only
  and would exclude BIOS machines. The **installed** system still gets
  GRUB for BIOS and UEFI from Calamares: dual-boot via os-prober and
  Btrfs snapshot entries in one menu.
- **Arch repositories only** (`core`/`extra`/`multilib`). No EndeavourOS
  repo — the overlay is being retired (2B). No AUR helper in the image:
  nothing ScarLiXoS needs may depend on AUR.
- **Minimal package set**: bootable base, both kernels (`linux` +
  `linux-lts` fallback), firmware/microcode, Btrfs + snapper, networking,
  Docker, plus the Calamares installer and cage kiosk (slice B). No
  desktop/gaming (v21.5), no GPU drivers/CUDA (recommended per HW
  profile by slice C detection, installed at provisioning), no models
  (download with hash verification stays with install.sh).
- **Version from `../VERSION`** so the ISO label can never drift from the
  release it was built from.
- **Enable symlink + exec bits are made at build time**, not stored in
  git: `airootfs/root/customize_airootfs.sh` (the standard mkarchiso
  chroot hook) creates the `multi-user.target.wants` symlink and sets
  `0755` on `scarlix-first-run`; `profiledef.sh` `file_permissions`
  pins the same modes. The upload path used for this repository cannot
  represent git modes `120000`/`100755`, so nothing in the profile may
  rely on them. `validate-profile.sh` is likewise invoked via `bash`.
- **First-run + HW detection (slice C)**: a run-once unit writes the
  structured HW report (`scarlix-hw-detect`, read-only) and, on the
  installed system only, a `.wizard-pending` marker. The interactive
  `scarlix-first-run-wizard` records profile/network/opt-in choices
  (gateway/memory/hive OFF unless explicitly enabled) and delegates
  provisioning to the existing `install.sh`. Support class A is never
  claimed from detection alone — it requires an entry in
  `/etc/scarlix/hw-acceptance.conf` (v21.7 acceptance evidence).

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

- **B — Installer**: Calamares configuration/modules
  (partitions with the layout above, optional LUKS, user, GRUB, minimal
  post-install), own-built Calamares package, first real `mkarchiso`
  build in CI, headless QEMU boot test. Proof exists only after the
  `iso-build` job runs green.
- **C — First-run + HW detection** (this slice): structured HW report,
  GPU/CPU profiles (NVIDIA/AMD/Intel/CPU-only), support class A/B/C,
  first-run wizard with opt-ins off by default. Starter-model download
  and self-test stay with install.sh/doctor; family profiles are
  ScarliHQ profile files, not wizard state.
- **D — Signing + update channel** (this slice): detached GPG
  signature of `SHA256SUMS` + update manifest when the CI secret
  exists (loud warning otherwise; key publication is Morena's
  offline step, `iso/RELEASE.md`), stable/edge manifest +
  fail-closed client check, `scarlix-rollback` (dry-run default) +
  drill checklist, CycloneDX SBOM + third-party notices generated
  from the image package database. Applying updates is D2.

Hardware acceptance (clean install on class-A and CPU-only machines,
rollback drill, encryption/dual-boot in VM) stays a v21.1 DoD gate and
needs real machines; nothing in slice A claims it.
