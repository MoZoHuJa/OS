> **Aktuálny stav (2026-12-22):** kód v21.7, v21.0–v21.6 a v21.7 A–C uzavreté v kóde, slice D HW dôkaz otvorený, pre-release v21.5-alpha unsigned, HW acceptance otvorená, VERSION 20.0.1 historická.

# ScarLiXoS service catalogue v1 (v21.5 slice B)

Curated, deliberately small: media, files, notes, monitoring, and
(v21.6 slice A) comfyui — a GPL-3.0 creative service kept isolated
from the MIT core, GPU use only through creative-mode admission
(see `docs/MEDIA_VOICE.md`). This is not an app store — every
entry is reviewed by the operator before it is signed.

## Package format (`scarlix.package/v1`)

A `*.package.json` manifest wraps a deploy definition with the
metadata visible before install: category, description, publisher,
dependencies, permissions, health check, backup/restore
declaration and licences. The manifest is signed with ed25519 over
its canonical JSON (signature field empty).

- Unsigned, tampered or unknown-signer packages are **refused**.
- One bad package fails the whole catalogue load.
- Images must be digest-pinned; privileged mode, host networking,
  host paths and `docker.sock` volumes are refused by name.
- Dependencies must resolve inside the catalogue.

## Templates in this directory

`*.package.json.template` files are **unsigned templates** with
placeholder digests — the loader ignores them (wrong suffix) and
would refuse them anyway. To publish a real entry:

1. Copy the template to `<id>.package.json` in the catalogue
   directory on the host (root-owned).
2. Pin a real image digest, set real ports/permissions/licences,
   bump the version.
3. Sign offline with the catalogue ed25519 private key
   (`deploy.SignPackage`); ScarliHQ never holds the private key.
4. Put the public key in the trusted-keys file
   (`{"key-id": "<base64 ed25519 public key>"}`) and point
   `SCARLIHQ_DEPLOY_CATALOGUE` + `SCARLIHQ_DEPLOY_TRUSTED_KEYS`
   at the catalogue directory and that file.

Update = publish a new signed version; the deploy `update`
operation records the previous image/version and `rollback`
returns to it through the same approval gate.
