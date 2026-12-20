#!/usr/bin/env bash
# Generate the update-channel manifest for a built ISO (v21.1 slice D).
#
# Usage: update-manifest.sh --channel stable|edge --version V \
#            --dir OUT_DIR --out update-manifest.json
#
# The manifest (schema scarlix.update/v1) lists every release artifact
# in OUT_DIR with its sha256 and size, so a client can decide about an
# update and verify downloads without trusting the transport. It is
# signed separately (iso/sign-release.sh -> update-manifest.json.asc);
# an unsigned manifest must be treated as untrusted by clients
# (iso/check-update.sh enforces that). Channels: edge = every manual
# build for testers, stable = tagged releases only (roadmap §3.1).
set -euo pipefail

channel="" version="" dir="" out=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        --channel) channel="$2"; shift 2 ;;
        --version) version="$2"; shift 2 ;;
        --dir) dir="$2"; shift 2 ;;
        --out) out="$2"; shift 2 ;;
        *) echo "update-manifest: unknown argument: $1" >&2; exit 1 ;;
    esac
done
case "$channel" in
    stable|edge) ;;
    *) echo "update-manifest: --channel must be stable or edge" >&2; exit 1 ;;
esac
[[ -n "$version" && -d "$dir" && -n "$out" ]] || {
    echo "usage: update-manifest.sh --channel stable|edge --version V --dir D --out F" >&2
    exit 1
}
ls "$dir"/*.iso >/dev/null 2>&1 || {
    echo "update-manifest: no ISO in $dir" >&2; exit 1
}

python3 - "$channel" "$version" "$dir" "$out" <<'PYEOF'
import hashlib, json, os, pathlib, sys, time

channel, version, dirpath, out = sys.argv[1:5]
roles = {".iso": "iso", ".cdx.json": "sbom", "SHA256SUMS": "checksums",
         "THIRD_PARTY_NOTICES.md": "notices"}
artifacts = []
for path in sorted(pathlib.Path(dirpath).iterdir()):
    if not path.is_file() or path.name == pathlib.Path(out).name:
        continue
    role = next((r for suffix, r in roles.items()
                 if path.name.endswith(suffix)), None)
    if role is None:
        continue
    digest = hashlib.sha256(path.read_bytes()).hexdigest()
    artifacts.append({"name": path.name, "role": role,
                      "sha256": digest, "size": path.stat().st_size})
if not any(a["role"] == "iso" for a in artifacts):
    print("update-manifest: no ISO artifact", file=sys.stderr)
    sys.exit(1)
epoch = int(os.environ.get("SOURCE_DATE_EPOCH", time.time()))
manifest = {
    "schema": "scarlix.update/v1",
    "channel": channel,
    "version": version,
    "released_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(epoch)),
    "artifacts": artifacts,
    "signature": "update-manifest.json.asc",
}
pathlib.Path(out).write_text(json.dumps(manifest, indent=2) + "\n")
print(f"manifest: {channel} {version}, {len(artifacts)} artifacts -> {out}")
PYEOF
