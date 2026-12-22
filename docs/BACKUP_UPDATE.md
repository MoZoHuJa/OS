# Backup, restore and update apply (v21.7 slice B)

Status: implemented in code, drills pass in simulation (unit tests).
A real restore drill on a clean disk and an update/rollback drill on
class-A hardware are slice D — until then this is UNVERIFIED on HW.

## Encrypted backup — `scarlix.backup/v1`

`scarlix-backup` (Go, stdlib only) backs up named components —
typically `config`, `vault` (Memory vault), `memory` and service
data — into one encrypted file:

- AES-256-GCM in 64 KiB frames over a gzip tar stream; key from the
  operator passphrase via PBKDF2-HMAC-SHA256, 600 000 iterations,
  random salt and nonce per backup.
- The header manifest lists every file with size and SHA-256 of the
  plaintext. The manifest is **not** encrypted: file names and sizes
  are visible. Treat backup files as sensitive regardless.
- Symlinks and non-regular files refuse the whole backup. A file that
  changes during backup aborts it.
- The passphrase comes from `SCARLIX_BACKUP_PASSPHRASE` only, never
  argv, and is never stored. Losing it loses the backup.
- Rotation: `--keep N` prunes older `scarlix-backup-*.bak` files in
  the output directory and touches nothing else.

```sh
export SCARLIX_BACKUP_PASSPHRASE='...'   # from the password manager
scarlix-backup create --out /mnt/backup --keep 7 \
  --component config=/etc/scarlix \
  --component vault=/var/lib/scarlix/vault \
  --component memory=/var/lib/scarlix/memory
scarlix-backup inspect /mnt/backup/scarlix-backup-....bak
```

## Restore — dry-run by default, approval to write

```sh
# verify decryptability + every hash, write nothing:
scarlix-backup restore FILE --target vault=/tmp/restore/vault ...
# write (target must be empty unless --force):
scarlix-backup restore FILE --target vault=/var/lib/scarlix/vault ... \
  --apply --yes-i-understand
```

Wrong passphrase, tampering, undeclared files, hash mismatch or a
path escaping the target all fail closed. Already-written files stay
in place on abort for inspection; nothing is silently half-claimed.

## Update apply — verify, snapshot, migrate, commit

`internal/backup.ApplyUpdate` is the D2 path from v21.1, on top of
the read-only `iso/check-update.sh` and `scarlix-rollback`:

1. Explicit approval and a wired snapshotter are required; without a
   pre-update snapshot the update refuses to apply.
2. Every artifact in the `scarlix.update/v1` manifest must be present
   and hash-match before anything changes. Manifest signature
   verification stays with the release tooling (`check-update.sh`).
3. Channel must match the operator's request; downgrades refuse.
   Applying a stable manifest over an edge install is the
   edge→stable promotion; edge never promotes itself.
4. State (0600) records previous version, snapshot ID and a pending
   marker before migrations run. Migrations are ordered and must be
   idempotent; each completed one is recorded.
5. A migration failure leaves the recorded version unchanged, keeps
   the pending marker and snapshot ID, and refuses further applies
   until the operator rolls back (`scarlix-rollback --apply ID
   --yes-i-understand`) or clears the state deliberately.

## Drills (simulation, slice B DoD)

Unit tests cover: backup → wipe → restore with data surviving both
directions, dry-run writing nothing, wrong passphrase, tampering,
symlink refusal, rotation; update apply success, unapproved and
snapshot-less refusal, failing migration with pending state and
rollback snapshot ID, downgrade and tampered-artifact refusal.

Not yet proven: restore onto a real clean disk, snapper-backed
snapshotter wiring, update apply on an installed system, passphrase
handling in the family runbook. Those are slice D.
