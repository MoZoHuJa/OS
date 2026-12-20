#!/usr/bin/env bash
# Fixture tests for v21.1 slice D: signing, SBOM, update manifest +
# client check, rollback dry-run. Offline, no root, no real keys:
# a throwaway GPG key is generated in a temp dir for the sign/verify
# round-trip and deleted with it.
set -euo pipefail

ISO_DIR="$(cd "$(dirname "$0")/.." && pwd)"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
pass=0
check() { local desc="$1"; shift
    if "$@" >/dev/null 2>&1; then echo "PASS: $desc"; pass=$((pass+1));
    else echo "FAIL: $desc" >&2; exit 1; fi
}
check_fails() { local desc="$1"; shift
    if "$@" >/dev/null 2>&1; then echo "FAIL (should fail): $desc" >&2; exit 1;
    else echo "PASS: $desc"; pass=$((pass+1)); fi
}
contains() { grep -qF "$2" <<<"$1"; }

# --- fixture release dir ----------------------------------------------------
rel="$TMP/release"; mkdir -p "$rel"
printf 'fake iso bytes\n' > "$rel/scarlixos-20.0.1-x86_64.iso"
(cd "$rel" && sha256sum ./*.iso > SHA256SUMS)

# signing without a key: skipped with warning, --require fails
out="$(bash "$ISO_DIR/sign-release.sh" "$rel/SHA256SUMS" "$rel/SHA256SUMS.asc" 2>&1)"
check "unsigned skip warns" contains "$out" "stays UNSIGNED"
check_fails "sign --require without key fails" \
    bash "$ISO_DIR/sign-release.sh" --require "$rel/SHA256SUMS" "$rel/x.asc"

# verify: hashes ok + unsigned reported, tamper detected
out="$(bash "$ISO_DIR/verify-iso.sh" "$rel" 2>&1)"
check "verify unsigned hashes" contains "$out" "UNSIGNED"
printf 'tampered\n' >> "$rel/scarlixos-20.0.1-x86_64.iso"
check_fails "verify detects tampered ISO" bash "$ISO_DIR/verify-iso.sh" "$rel"
printf 'fake iso bytes\n' > "$rel/scarlixos-20.0.1-x86_64.iso"

# --- SBOM from fixture pacman db ---------------------------------------------
db="$TMP/pacman-local"
for spec in "linux 6.12.1-1 GPL-2.0-only" "snapper 0.11-1 GPL-2.0-or-later" \
            "calamares 3.4.2-1 GPL-3.0-or-later"; do
    set -- $spec
    mkdir -p "$db/$1-$2"
    printf '%%NAME%%\n%s\n\n%%VERSION%%\n%s\n\n%%LICENSE%%\n%s\n' \
        "$1" "$2" "$3" > "$db/$1-$2/desc"
done
bash "$ISO_DIR/generate-sbom.sh" --pacman-local "$db" --version 20.0.1 \
    --out "$rel/scarlixos-20.0.1.cdx.json" --notices "$rel/THIRD_PARTY_NOTICES.md"
check "sbom is CycloneDX with components" python3 -c "
import json,sys
d=json.load(open('$rel/scarlixos-20.0.1.cdx.json'))
assert d['bomFormat']=='CycloneDX' and len(d['components'])==3
assert {c['name'] for c in d['components']}=={'linux','snapper','calamares'}
assert all(c['licenses'] for c in d['components'])"
check "notices list packages" grep -q '| calamares |' "$rel/THIRD_PARTY_NOTICES.md"
check_fails "sbom refuses empty package db" \
    bash "$ISO_DIR/generate-sbom.sh" --pacman-local "$TMP" --version 1 \
        --out "$TMP/x.json" --notices "$TMP/x.md"

# --- update manifest + client check ------------------------------------------
bash "$ISO_DIR/update-manifest.sh" --channel edge --version 20.0.1 \
    --dir "$rel" --out "$rel/update-manifest.json"
check_fails "manifest rejects bad channel" \
    bash "$ISO_DIR/update-manifest.sh" --channel beta --version 1 \
        --dir "$rel" --out "$TMP/m.json"
out="$(bash "$ISO_DIR/check-update.sh" --manifest "$rel/update-manifest.json" \
        --current 20.0.0 --channel edge --allow-unsigned 2>/dev/null)"
check "update available detected" contains "$out" "update_available=true"
out="$(bash "$ISO_DIR/check-update.sh" --manifest "$rel/update-manifest.json" \
        --current 20.0.1 --allow-unsigned 2>/dev/null)"
check "no update when current" contains "$out" "update_available=false"
check_fails "unsigned manifest refused by default" \
    bash "$ISO_DIR/check-update.sh" --manifest "$rel/update-manifest.json" \
        --current 20.0.0
check_fails "channel mismatch refused" \
    bash "$ISO_DIR/check-update.sh" --manifest "$rel/update-manifest.json" \
        --current 20.0.0 --channel stable --allow-unsigned
check_fails "plain http manifest refused" \
    bash "$ISO_DIR/check-update.sh" --manifest http://example.invalid/m.json \
        --current 20.0.0 --allow-unsigned
python3 -c "
import json
m=json.load(open('$rel/update-manifest.json'))
m['artifacts'][0]['name']='../evil.iso'
json.dump(m,open('$TMP/evil.json','w'))"
check_fails "path-traversal artifact refused" \
    bash "$ISO_DIR/check-update.sh" --manifest "$TMP/evil.json" \
        --current 20.0.0 --allow-unsigned

# --- sign/verify round-trip with a throwaway key ------------------------------
if command -v gpg >/dev/null 2>&1; then
    export GNUPGHOME="$TMP/gnupg"; mkdir -p "$GNUPGHOME"; chmod 700 "$GNUPGHOME"
    gpg --batch --quiet --passphrase '' \
        --quick-generate-key 'Slice D Test <test@example.invalid>' ed25519 sign never
    gpg --batch --armor --export-secret-keys > "$TMP/test-key.asc"
    gpg --batch --armor --export > "$TMP/test-pub.asc"
    fpr="$(gpg --batch --with-colons --list-keys | awk -F: '$1=="fpr"{print $10; exit}')"
    SCARLIX_SIGNING_KEY_FILE="$TMP/test-key.asc" \
        bash "$ISO_DIR/sign-release.sh" --require \
            "$rel/SHA256SUMS" "$rel/SHA256SUMS.asc" >/dev/null
    SCARLIX_SIGNING_KEY_FILE="$TMP/test-key.asc" \
        bash "$ISO_DIR/sign-release.sh" --require \
            "$rel/update-manifest.json" "$rel/update-manifest.json.asc" >/dev/null
    out="$(bash "$ISO_DIR/verify-iso.sh" --pubkey "$TMP/test-pub.asc" \
            --fingerprint "$fpr" "$rel")"
    check "signed release verifies" contains "$out" "signature OK"
    check_fails "wrong fingerprint refused" \
        bash "$ISO_DIR/verify-iso.sh" --pubkey "$TMP/test-pub.asc" \
            --fingerprint 0000000000000000000000000000000000000000 "$rel"
    check_fails "placeholder pubkey refused" \
        bash "$ISO_DIR/verify-iso.sh" "$rel"
    out="$(bash "$ISO_DIR/check-update.sh" --manifest "$rel/update-manifest.json" \
            --current 20.0.0 --pubkey "$TMP/test-pub.asc" 2>/dev/null)"
    check "signed manifest verifies" contains "$out" "update_available=true"
    unset GNUPGHOME
else
    echo "SKIP: gpg unavailable, sign/verify round-trip not tested"
fi

# --- rollback dry-run with stub snapper ---------------------------------------
stub="$TMP/snapper"
cat > "$stub" <<'EOF'
#!/usr/bin/env bash
if [[ "$*" == *list* ]]; then
    echo "# | Type | Pre # | Date"
    echo "1 | single | | 2026-12-20"
    echo "2 | pre | | 2026-12-20"
elif [[ "$*" == *rollback* ]]; then
    echo "stub rollback $*"
fi
EOF
chmod +x "$stub"
rb="$ISO_DIR/airootfs/usr/local/bin/scarlix-rollback"
out="$(SNAPPER_BIN="$stub" SCARLIX_LIVE_MARKER="$TMP/no-live" bash "$rb" --list)"
check "rollback list" contains "$out" "single"
out="$(SNAPPER_BIN="$stub" SCARLIX_LIVE_MARKER="$TMP/no-live" bash "$rb" 2)"
check "rollback dry-run default" contains "$out" "dry-run: nothing changed"
check_fails "rollback unknown snapshot refused" \
    env SNAPPER_BIN="$stub" SCARLIX_LIVE_MARKER="$TMP/no-live" bash "$rb" 99
check_fails "rollback apply needs confirmation" \
    env SNAPPER_BIN="$stub" SCARLIX_LIVE_MARKER="$TMP/no-live" bash "$rb" --apply 2
mkdir -p "$TMP/live"
check_fails "rollback refused on live medium" \
    env SNAPPER_BIN="$stub" SCARLIX_LIVE_MARKER="$TMP/live" bash "$rb" --list

echo "slice-d tests: $pass passed"
