#!/usr/bin/env bash
# Generate the ISO SBOM + third-party notices (v21.1 slice D).
#
# Usage: generate-sbom.sh --pacman-local DIR --version V \
#            --out SBOM.cdx.json --notices THIRD_PARTY_NOTICES.md
#
# Reads the pacman local database of the built airootfs
# (var/lib/pacman/local/*/desc) so the SBOM describes what is actually
# in the image, not what packages.x86_64 asked for. Format: CycloneDX
# 1.5 JSON — one JSON document, license expressions per component,
# consumable by common scanners without an SPDX toolchain in the build
# container. Notices list name/version/licenses for the release page.
set -euo pipefail

pacman_local="" version="" out="" notices=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        --pacman-local) pacman_local="$2"; shift 2 ;;
        --version) version="$2"; shift 2 ;;
        --out) out="$2"; shift 2 ;;
        --notices) notices="$2"; shift 2 ;;
        *) echo "generate-sbom: unknown argument: $1" >&2; exit 1 ;;
    esac
done
[[ -d "$pacman_local" && -n "$version" && -n "$out" && -n "$notices" ]] || {
    echo "usage: generate-sbom.sh --pacman-local DIR --version V --out F --notices F" >&2
    exit 1
}

python3 - "$pacman_local" "$version" "$out" "$notices" <<'PYEOF'
import json, pathlib, sys

local, version, out, notices = sys.argv[1:5]
components = []
for desc in sorted(pathlib.Path(local).glob("*/desc")):
    fields, key = {}, None
    for line in desc.read_text(errors="replace").splitlines():
        if line.startswith("%") and line.endswith("%"):
            key = line.strip("%")
            fields[key] = []
        elif key and line.strip():
            fields[key].append(line.strip())
    name = (fields.get("NAME") or [""])[0]
    ver = (fields.get("VERSION") or [""])[0]
    if not name or not ver:
        print(f"generate-sbom: skipping malformed desc {desc}", file=sys.stderr)
        continue
    licenses = fields.get("LICENSE") or ["NOASSERTION"]
    components.append({
        "type": "operating-system" if name == "base" else "library",
        "name": name,
        "version": ver,
        "purl": f"pkg:alpm/arch/{name}@{ver}?arch=x86_64",
        "licenses": [{"license": {"name": lic}} for lic in licenses],
    })
if not components:
    print("generate-sbom: no packages found — refusing empty SBOM", file=sys.stderr)
    sys.exit(1)
components.sort(key=lambda c: c["name"])
sbom = {
    "bomFormat": "CycloneDX",
    "specVersion": "1.5",
    "version": 1,
    "metadata": {
        "component": {
            "type": "operating-system",
            "name": "ScarLiXoS",
            "version": version,
        },
        "tools": [{"vendor": "ScarLiXoS", "name": "iso/generate-sbom.sh"}],
    },
    "components": components,
}
pathlib.Path(out).write_text(json.dumps(sbom, indent=2) + "\n")
lines = [
    "# Third-party notices — ScarLiXoS ISO",
    "",
    f"Generated at ISO build time from the image package database"
    f" (ScarLiXoS {version}, {len(components)} packages).",
    "License names are as declared by the Arch packages; full license",
    "texts ship in the image under /usr/share/licenses/.",
    "",
    "| Package | Version | Licenses |",
    "|---|---|---|",
]
for c in components:
    lics = ", ".join(l["license"]["name"] for l in c["licenses"])
    lines.append(f"| {c['name']} | {c['version']} | {lics} |")
pathlib.Path(notices).write_text("\n".join(lines) + "\n")
print(f"SBOM: {len(components)} components -> {out}, {notices}")
PYEOF
