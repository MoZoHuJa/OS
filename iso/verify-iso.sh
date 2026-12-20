#!/usr/bin/env bash
# Verify a downloaded ScarLiXoS ISO release directory (v21.1 slice D).
#
# Usage: verify-iso.sh [--pubkey FILE] [--fingerprint HEX] DIR
#
# Checks, fail-closed:
#   1. SHA256SUMS exists and every listed file matches its hash.
#   2. If SHA256SUMS.asc exists, its detached signature must verify
#      against --pubkey (default: iso/release-signing-key.asc next to
#      this script) and, when --fingerprint is given, the signing key
#      fingerprint must equal it exactly.
#   3. A placeholder public key (no key published yet) is refused:
#      a signature that cannot be checked against a real key must
#      never be reported as verified.
# Without a signature the hashes are still checked and the result is
# reported as UNSIGNED, never as verified.
set -euo pipefail

pubkey=""
fingerprint=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        --pubkey) pubkey="$2"; shift 2 ;;
        --fingerprint) fingerprint="${2//[[:space:]]/}"; shift 2 ;;
        *) break ;;
    esac
done
dir="${1:?usage: verify-iso.sh [--pubkey FILE] [--fingerprint HEX] DIR}"
[[ -d "$dir" ]] || { echo "verify-iso: not a directory: $dir" >&2; exit 1; }
[[ -f "$dir/SHA256SUMS" ]] || { echo "verify-iso: $dir/SHA256SUMS missing" >&2; exit 1; }

(cd "$dir" && sha256sum --check --strict SHA256SUMS)
echo "hashes OK"

if [[ ! -f "$dir/SHA256SUMS.asc" ]]; then
    echo "UNSIGNED: no SHA256SUMS.asc — hashes match, origin NOT verified" >&2
    exit 0
fi

script_dir="$(cd "$(dirname "$0")" && pwd)"
pubkey="${pubkey:-$script_dir/release-signing-key.asc}"
[[ -f "$pubkey" ]] || { echo "verify-iso: public key not found: $pubkey" >&2; exit 1; }
if grep -q 'PLACEHOLDER' "$pubkey"; then
    echo "verify-iso: $pubkey is still the placeholder — no release" \
         "signing key is published yet, signature cannot be verified" >&2
    exit 1
fi
command -v gpg >/dev/null 2>&1 || { echo "verify-iso: gpg not found" >&2; exit 1; }

GNUPGHOME="$(mktemp -d)"
export GNUPGHOME
chmod 700 "$GNUPGHOME"
trap 'rm -rf "$GNUPGHOME"' EXIT
gpg --batch --quiet --import "$pubkey"
actual="$(gpg --batch --with-colons --list-keys | awk -F: '$1=="fpr"{print $10; exit}')"
if [[ -n "$fingerprint" && "$actual" != "$fingerprint" ]]; then
    echo "verify-iso: key fingerprint $actual != pinned $fingerprint" >&2
    exit 1
fi
gpg --batch --status-fd 1 --verify "$dir/SHA256SUMS.asc" "$dir/SHA256SUMS" \
    | grep -q '^\[GNUPG:\] VALIDSIG' \
    || { echo "verify-iso: signature INVALID" >&2; exit 1; }
echo "signature OK (key $actual)"
