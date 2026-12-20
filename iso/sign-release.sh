#!/usr/bin/env bash
# Detached-sign a release file (SHA256SUMS / update-manifest.json),
# v21.1 slice D.
#
# Usage: sign-release.sh [--require] INPUT OUTPUT.asc
#
# The private key comes only from the environment, never from the
# repository: SCARLIX_SIGNING_KEY_FILE (path to an armored private key)
# or SCARLIX_SIGNING_KEY_ASC (armored private key text, e.g. a CI
# secret). Optional SCARLIX_SIGNING_PASSPHRASE. Without a key the step
# is skipped with a loud warning and exit 0, so unsigned Alpha builds
# keep working; --require (release builds) fails instead. No key is
# created here and none may be committed — see iso/RELEASE.md.
set -euo pipefail

require=0
if [[ "${1:-}" == "--require" ]]; then require=1; shift; fi
input="${1:?usage: sign-release.sh [--require] INPUT OUTPUT.asc}"
output="${2:?usage: sign-release.sh [--require] INPUT OUTPUT.asc}"
[[ -f "$input" ]] || { echo "sign-release: input not found: $input" >&2; exit 1; }

if [[ -z "${SCARLIX_SIGNING_KEY_FILE:-}" && -z "${SCARLIX_SIGNING_KEY_ASC:-}" ]]; then
    echo "WARNING: no signing key in environment" \
         "(SCARLIX_SIGNING_KEY_FILE / SCARLIX_SIGNING_KEY_ASC);" \
         "$input stays UNSIGNED" >&2
    [[ $require -eq 1 ]] && { echo "sign-release: --require given, failing" >&2; exit 1; }
    exit 0
fi
command -v gpg >/dev/null 2>&1 || { echo "sign-release: gpg not found" >&2; exit 1; }

GNUPGHOME="$(mktemp -d)"
export GNUPGHOME
chmod 700 "$GNUPGHOME"
trap 'rm -rf "$GNUPGHOME"' EXIT

if [[ -n "${SCARLIX_SIGNING_KEY_FILE:-}" ]]; then
    gpg --batch --quiet --import "$SCARLIX_SIGNING_KEY_FILE"
else
    printf '%s\n' "$SCARLIX_SIGNING_KEY_ASC" | gpg --batch --quiet --import
fi

# Exactly one secret key may be imported: signing with an ambiguous
# key would make the published fingerprint meaningless.
keys="$(gpg --batch --with-colons --list-secret-keys | grep -c '^sec:' || true)"
[[ "$keys" -eq 1 ]] || { echo "sign-release: expected exactly 1 secret key, got $keys" >&2; exit 1; }
fingerprint="$(gpg --batch --with-colons --list-secret-keys \
    | awk -F: '$1=="fpr"{print $10; exit}')"

args=(--batch --yes --armor --detach-sign --output "$output")
if [[ -n "${SCARLIX_SIGNING_PASSPHRASE:-}" ]]; then
    args+=(--pinentry-mode loopback --passphrase "$SCARLIX_SIGNING_PASSPHRASE")
fi
gpg "${args[@]}" "$input"
echo "signed $input -> $output (key $fingerprint)"
