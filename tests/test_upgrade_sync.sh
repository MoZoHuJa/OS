#!/usr/bin/env bash
# v21.0 (audit V1): upgrade sync must not delete runtime data.
# Exercises the shipped exclude list with a real rsync --delete in a
# temp tree, and checks install.sh keeps the backup + no-rm fallback.
set -euo pipefail
REPO_DIR="$(cd "$(dirname "$0")/.." && pwd)"
EXCLUDES="$REPO_DIR/files/usr/local/share/scarlix/upgrade-rsync-excludes.txt"
fail=0
check() { if eval "$2"; then echo "PASS: $1"; else echo "FAIL: $1"; fail=1; fi; }

check "exclude list exists" "[ -f '$EXCLUDES' ]"
check "install.sh uses --exclude-from" "grep -q 'exclude-from=\"\$RSYNC_EXCLUDES\"' '$REPO_DIR/install.sh'"
check "install.sh takes pre-upgrade backup" "grep -q 'pre-upgrade-' '$REPO_DIR/install.sh'"
check "install.sh has no rm -rf stack fallback" "! grep -q 'rm -rf \"/opt/scarlix/\$dir\"' '$REPO_DIR/install.sh'"
check "agent.env not sourced by default (V3)" "grep -q 'SCARLIX_AGENT_ENV_SHELL' '$REPO_DIR/install.sh'"
# -f, not -x: the file lands in git as 100644 via the contents API;
# install.sh chmods it 755 when copying to the target.
check "scarlix-pi-bolt wrapper exists" "[ -f '$REPO_DIR/files/usr/local/bin/scarlix-pi-bolt' ]"

if command -v rsync >/dev/null 2>&1; then
  TMP="$(mktemp -d)"; trap 'rm -rf "$TMP"' EXIT
  mkdir -p "$TMP/src" "$TMP/dst/data" "$TMP/dst/jellyfin/config" "$TMP/dst/coolify/data"
  echo new-code-longer > "$TMP/src/docker-compose.yml"
  echo old-code > "$TMP/dst/docker-compose.yml"
  echo stale > "$TMP/dst/stale-old-file.txt"
  echo runtime-db > "$TMP/dst/data/app.db"
  echo jellyfin-cfg > "$TMP/dst/jellyfin/config/system.xml"
  echo coolify-db > "$TMP/dst/coolify/data/state.db"
  echo secret > "$TMP/dst/.env"
  rsync -a --delete --exclude-from="$EXCLUDES" "$TMP/src/" "$TMP/dst/"
  check "code file updated" "grep -q new-code-longer '$TMP/dst/docker-compose.yml'"
  check "stale code file deleted" "[ ! -e '$TMP/dst/stale-old-file.txt' ]"
  check "runtime data/ preserved" "grep -q runtime-db '$TMP/dst/data/app.db'"
  check "nested config/ preserved" "grep -q jellyfin-cfg '$TMP/dst/jellyfin/config/system.xml'"
  check "nested data/ preserved" "grep -q coolify-db '$TMP/dst/coolify/data/state.db'"
  check ".env preserved" "grep -q secret '$TMP/dst/.env'"
else
  echo "SKIP: rsync not available"
fi
exit $fail
