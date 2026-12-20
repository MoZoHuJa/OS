#!/usr/bin/env bash
# v21.0 (audit V2) + v21.5 slice B (decision 12B): privilege
# invariants for compose stacks.
# - No privileged:true anywhere.
# - Coolify and the docker socket proxy are removed; no compose
#   file mounts docker.sock at all.
# - sunshine-tv stays behind its tv profile (opt-in).
set -euo pipefail
REPO_DIR="$(cd "$(dirname "$0")/.." && pwd)"
fail=0
check() { if eval "$2"; then echo "PASS: $1"; else echo "FAIL: $1"; fail=1; fi; }

if grep -rn 'privileged:[[:space:]]*true' --include='*.yml' "$REPO_DIR/ai" "$REPO_DIR/agents" "$REPO_DIR/gaming" "$REPO_DIR/voice" "$REPO_DIR/network" "$REPO_DIR/security" "$REPO_DIR/monitoring" "$REPO_DIR/workspace" "$REPO_DIR/scarlihq" "$REPO_DIR/hp-agent" "$REPO_DIR/media-tools" "$REPO_DIR/docker" 2>/dev/null | grep -vE ':[[:space:]]*#' | grep -q .; then
  echo "FAIL: no privileged:true in any compose"; fail=1
else
  echo "PASS: no privileged:true in any compose"
fi
check "coolify service removed (v21.5 slice B)" "! grep -qE '^[[:space:]]*coolify:' '$REPO_DIR/hp-agent/docker-compose.yml'"
check "docker socket proxy removed (v21.5 slice B)" "[ ! -f '$REPO_DIR/docker/docker-socket-proxy.yml' ]"
check "sunshine-tv stays opt-in (profiles: [tv])" "grep -q 'profiles: \\[tv\\]' '$REPO_DIR/gaming/docker-compose.yml'"
check "ScarliHQ compose has no docker.sock" "! grep -q 'docker.sock' '$REPO_DIR/scarlihq/docker-compose.yml'"
# docker.sock mounts: none in any compose file (v21.5 slice B).
sock_files="$(grep -rln '/var/run/docker.sock' --include='*.yml' "$REPO_DIR" 2>/dev/null | grep -v '/.github/' | sort || true)"
echo "docker.sock in: $sock_files"
check "docker.sock in no compose file" "[ -z \"$sock_files\" ]"
exit $fail
