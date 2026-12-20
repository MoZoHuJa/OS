#!/usr/bin/env bash
# Client-side update check against a ScarLiXoS channel manifest
# (v21.1 slice D). Read-only: it reports, never downloads or applies.
#
# Usage: check-update.sh --manifest FILE|URL --current VERSION \
#            [--channel stable|edge] [--pubkey FILE] [--allow-unsigned]
#
# Fail-closed rules:
#   - schema must be scarlix.update/v1, channel must match if given;
#   - artifact names must be plain file names, hashes 64-hex;
#   - the detached signature (manifest + ".asc") must verify against
#     --pubkey; a missing/unverifiable signature is an error unless
#     --allow-unsigned is given explicitly (Alpha testing only).
# Output: key=value lines (update_available, version, channel, iso).
set -euo pipefail

manifest="" current="" channel="" pubkey="" allow_unsigned=0
while [[ $# -gt 0 ]]; do
    case "$1" in
        --manifest) manifest="$2"; shift 2 ;;
        --current) current="$2"; shift 2 ;;
        --channel) channel="$2"; shift 2 ;;
        --pubkey) pubkey="$2"; shift 2 ;;
        --allow-unsigned) allow_unsigned=1; shift ;;
        *) echo "check-update: unknown argument: $1" >&2; exit 1 ;;
    esac
done
[[ -n "$manifest" && -n "$current" ]] || {
    echo "usage: check-update.sh --manifest FILE|URL --current VERSION" >&2
    exit 1
}

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
case "$manifest" in
    https://*)
        curl -fsSL --proto '=https' -o "$tmp/manifest.json" "$manifest" \
            || { echo "check-update: cannot fetch manifest" >&2; exit 1; }
        curl -fsSL --proto '=https' -o "$tmp/manifest.json.asc" \
            "${manifest}.asc" 2>/dev/null || true
        ;;
    http://*)
        echo "check-update: plain http manifest refused" >&2; exit 1 ;;
    *)
        [[ -f "$manifest" ]] || { echo "check-update: no such file: $manifest" >&2; exit 1; }
        cp "$manifest" "$tmp/manifest.json"
        [[ -f "$manifest.asc" ]] && cp "$manifest.asc" "$tmp/manifest.json.asc"
        ;;
esac

if [[ -f "$tmp/manifest.json.asc" ]]; then
    script_dir="$(cd "$(dirname "$0")" && pwd)"
    pubkey="${pubkey:-$script_dir/release-signing-key.asc}"
    if [[ ! -f "$pubkey" ]] || grep -q 'PLACEHOLDER' "$pubkey"; then
        echo "check-update: signature present but no real public key" \
             "to verify it against (fail-closed)" >&2
        exit 1
    fi
    GNUPGHOME="$tmp/gnupg"; export GNUPGHOME
    mkdir -p "$GNUPGHOME"; chmod 700 "$GNUPGHOME"
    gpg --batch --quiet --import "$pubkey"
    gpg --batch --status-fd 1 --verify \
        "$tmp/manifest.json.asc" "$tmp/manifest.json" 2>/dev/null \
        | grep -q '^\[GNUPG:\] VALIDSIG' \
        || { echo "check-update: manifest signature INVALID" >&2; exit 1; }
    echo "signature=verified"
elif [[ $allow_unsigned -eq 1 ]]; then
    echo "signature=unsigned-allowed" >&2
else
    echo "check-update: manifest is unsigned; refusing" \
         "(--allow-unsigned only for Alpha testing)" >&2
    exit 1
fi

python3 - "$tmp/manifest.json" "$current" "$channel" <<'PYEOF'
import json, re, sys

path, current, channel = sys.argv[1:4]
try:
    m = json.load(open(path))
except Exception as e:
    print(f"check-update: invalid manifest JSON: {e}", file=sys.stderr)
    sys.exit(1)
def fail(msg):
    print(f"check-update: {msg}", file=sys.stderr)
    sys.exit(1)
if m.get("schema") != "scarlix.update/v1":
    fail(f"unknown schema {m.get('schema')!r}")
if m.get("channel") not in ("stable", "edge"):
    fail(f"unknown channel {m.get('channel')!r}")
if channel and m["channel"] != channel:
    fail(f"channel {m['channel']} != requested {channel}")
version = m.get("version", "")
if not re.fullmatch(r"\d+\.\d+\.\d+([-.][0-9A-Za-z.-]+)?", version):
    fail(f"bad version {version!r}")
iso = None
for a in m.get("artifacts", []):
    name = a.get("name", "")
    if not name or "/" in name or name in (".", ".."):
        fail(f"bad artifact name {name!r}")
    if not re.fullmatch(r"[0-9a-f]{64}", a.get("sha256", "")):
        fail(f"bad sha256 for {name}")
    if a.get("role") == "iso":
        iso = a
if iso is None:
    fail("manifest has no ISO artifact")

def key(v):
    return [int(p) for p in re.split(r"[.-]", v) if p.isdigit()]
newer = key(version) > key(current)
print(f"channel={m['channel']}")
print(f"version={version}")
print(f"current={current}")
print(f"update_available={'true' if newer else 'false'}")
print(f"iso={iso['name']}")
print(f"iso_sha256={iso['sha256']}")
PYEOF
