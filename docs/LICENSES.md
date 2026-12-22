# Licences — ScarLiXoS v21.7

Model decided in the v21 roadmap (decision 15A): **MIT core,
copyleft services separate**. Nothing in this document is legal
advice; the OEM gate below needs a real licence audit before sale.

## Core

ScarLiXoS own code (ScarliHQ, ISO profile, scripts, docs) is MIT
(`LICENSE`, © MoZoHuJa). Direct Go dependencies are inventoried by
`scarlix-supplychain modules scarlihq/go.mod` (gorilla/websocket
BSD-2-Clause, yaml.v3 Apache-2.0/MIT — verify against the module
cache at release time; the build SBOM is the full record).

## Image components

The ISO SBOM (`iso/generate-sbom.sh`, CycloneDX 1.5) is generated
from the built image's pacman database, with per-package licences,
plus `THIRD_PARTY_NOTICES.md`; full licence texts ship in the image
under `/usr/share/licenses/`. `scarlix-supplychain sbom <file>`
validates it: every component needs a declared licence — a
`NOASSERTION` blocks the RC. Notable copyleft in the image: Linux
(GPL-2.0-only), systemd (LGPL-2.1-or-later), Hyprland
(BSD-3-Clause), Noctalia (MIT), Steam (proprietary, multilib,
user-installed session only).

**Calamares** is GPL-3.0-or-later, built by CI from the pinned
upstream tarball (`iso/calamares/PKGBUILD` declares the licence),
removed from the installed system. Before any OEM/commercial
distribution: confirm source-offer obligations for the exact
Calamares build and branding, and re-check the MIT-core/copyleft
boundary. This blocks OEM, not the family RC.

## Services and models

- ComfyUI is GPL-3.0-only and runs as an isolated catalogue
  service, never linked into the MIT core; its template declares
  the licence and custom nodes are allowlisted.
- Qdrant (Apache-2.0) and qmd (MIT) sit behind Memory interfaces,
  opt-in, not bundled by default.
- Model weights carry their own licences: a model manifest must
  declare source + licence and pass hash verification before the
  gateway routes to it (v21.2 slice B). No model ships in the ISO.
- Open WebUI, if ever offered, keeps its own licence and branding
  terms — no rebrand, not in the default catalogue.

## Forbidden

Umbrel (PolyForm Noncommercial) and Olares (AGPL/noncommercial
conflict) code must never ship — inspiration only. The gate
(`scarlix-supplychain scan`) fails on either name in code or
configuration and on either component in an SBOM. Documentation
may name them to explain the ban.

## Release checklist

1. `scarlix-supplychain scan .` — no P0.
2. Build ISO; `scarlix-supplychain sbom <iso>.cdx.json` — no P0.
3. THIRD_PARTY_NOTICES.md attached to the release.
4. GPL source offer ready for image copyleft components.
5. Model manifests in the release declare licence + hashes.
