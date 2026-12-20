# ScarLiXoS ISO release: signing, update channel, rollback, SBOM (v21.1 slice D)

State after run #516: the ISO builds in CI and boot-tests green in
headless QEMU (BIOS/syslinux). Slice D adds the release plumbing.
Nothing here claims hardware acceptance: clean install, UEFI boot,
LUKS/dual-boot and the rollback drill on a real machine stay v21.1
DoD gates.

## Signing

Every `iso-build` run produces `SHA256SUMS` next to the ISO. When a
signing key is available to CI, `iso/sign-release.sh` also creates
detached armored signatures `SHA256SUMS.asc` and
`update-manifest.json.asc`. Without a key the build stays unsigned
and the CI log carries a loud `WARNING: ... stays UNSIGNED` — an
unsigned Alpha is honest, a silently unsigned "release" is not.

Key handling (Morena, once, offline — never in this repository):

1. Generate the release key on an offline machine:
   `gpg --quick-generate-key "ScarLiXoS Release <...>" ed25519 sign never`
   (or with an expiry + rotation plan). Back up the private key and
   revocation certificate offline.
2. Publish the public key: replace `iso/release-signing-key.asc`
   (currently a placeholder that verification refuses) with
   `gpg --armor --export <fingerprint>` and record the fingerprint
   in the release notes.
3. Give CI the private key as the `SCARLIX_SIGNING_KEY_ASC` secret
   (armored export of a signing subkey, not the master key, if a
   subkey setup is used) and, if protected,
   `SCARLIX_SIGNING_PASSPHRASE`.

Verify a download:

```sh
bash iso/verify-iso.sh --fingerprint <published fingerprint> <release-dir>
```

Hashes always check; a signature is only reported verified against
the real published key, and a fingerprint mismatch fails.

## Update channel

Channels (roadmap §3.1): **edge** = manual CI builds for testers,
**stable** = tagged `v*` releases only. Each build emits
`update-manifest.json` (schema `scarlix.update/v1`: channel, version,
artifacts with sha256+size) via `iso/update-manifest.sh`, signed like
the checksums when a key exists.

Client check (read-only; applying an update is D2):

```sh
bash iso/check-update.sh --manifest <file-or-https-url> \
    --current "$(cat /etc/scarlix-version 2>/dev/null || echo 0.0.0)" \
    --channel edge
```

Fail-closed: unknown schema/channel, path-traversal artifact names,
bad hashes, plain-http manifests and missing/unverifiable signatures
are all errors. `--allow-unsigned` exists for Alpha testing only and
says so on stderr.

D2 (not in this slice): download + hash-verify artifacts, snapshot
before update, apply via the ScarLiXoS package/update mechanism,
migration steps between versions, stable-channel promotion after the
edge soak.

## Rollback drill

Installed layout keeps `@` (system) separate from `@home`,
`/var/log`, `/var/lib/scarlix` and `/models`, so a system rollback
never touches user data, ScarLiXoS state or models. snapper +
snap-pac snapshot before package transactions.

```sh
scarlix-rollback --list
scarlix-rollback <id>                       # dry-run plan (default)
sudo scarlix-rollback --apply <id> --yes-i-understand
```

Drill checklist (VM first, then class-A hardware; record date,
machine, snapshot id, result):

1. Install from ISO, boot, note `scarlix-rollback --list`.
2. Make a visible system change (install a package / edit /etc).
3. Snapshot, break something harmless, roll back, reboot.
4. Verify: system change gone, /home file intact, ScarLiXoS state
   intact, dashboard/service state as before, GRUB still boots both
   kernels.
5. Repeat choosing the snapshot from the GRUB menu instead of the
   CLI. Only then is the drill evidence, not a plan.

## SBOM

`iso/generate-sbom.sh` reads the built image's pacman database
(`var/lib/pacman/local/*/desc`) and emits `scarlixos-<version>.cdx.json`
(CycloneDX 1.5 — single JSON document with per-component license
names, readable by common scanners without an SPDX toolchain in the
build container) plus `THIRD_PARTY_NOTICES.md`. Both are CI artifacts
and manifest entries. License names are as declared by Arch
packages; this is inventory, not a legal audit — the OEM licence
review (Calamares custom package, GPL services) stays a v21.7 gate.
