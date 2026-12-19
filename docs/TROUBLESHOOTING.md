# SCARLIX OS v19 — Troubleshooting

> v19.0.3: Rewritten from v12 Ubuntu edition. v12 used apt purge/apt install —
> on EndeavourOS (Arch) the package manager is pacman. Commands now match v19.
> v21.2: Ollama/LiteLLM/SMG removed; inference troubleshooting targets the
> opt-in ScarliHQ gateway `/v1` on :8090 and the 2+1 tiers (T1 :30000/:8089,
> T2 :11438) — migration: `docs/MIGRATION-v21.2-gateway.md`.

## Common Issues

### NVIDIA Driver Issues

**Problem:** `nvidia-smi` fails or shows no GPUs
```bash
# Reinstall driver (EndeavourOS/Arch — NOT apt)
sudo pacman -Rns --noconfirm nvidia-open nvidia-utils lib32-nvidia-utils 2>/dev/null || true
sudo pacman -S --noconfirm nvidia-open nvidia-utils lib32-nvidia-utils
sudo mkinitcpio -P
sudo reboot

# Verify
nvidia-smi
cat /proc/driver/nvidia/version | head -1
# Should say "NVIDIA UNIX Open Kernel Module"
```

### SGLang OOM

**Problem:** SGLang container runs out of VRAM
```bash
# Reduce memory fraction
# Edit ai/sglang/docker-compose.yml:
#   --mem-fraction-static 0.80  # was 0.90
docker compose -f /opt/scarlix/ai/sglang/docker-compose.yml up -d
```

### Gateway Connection Refused

**Problem:** the ScarliHQ gateway (`/v1` on :8090, opt-in) does not answer
or cannot reach a tier. Ollama/LiteLLM/SMG were removed in v21.2 — the old
:4000/:4001/:11435 endpoints no longer exist (migration:
`docs/MIGRATION-v21.2-gateway.md`).
```bash
# Gateway is opt-in: SCARLIHQ_GATEWAY_ENABLED=true + a scarlix.gateway/v1
# config; disabled, /v1/* does not exist (404). Check ScarliHQ logs:
docker logs scarlihq

# List served models (per-profile key, verified manifests only):
curl -H "Authorization: Bearer <per-profile key>" http://127.0.0.1:8090/v1/models

# Test the tiers directly
curl http://127.0.0.1:30000/v1/models  # T1 SGLang
curl http://127.0.0.1:11438/v1/models  # T2 BeeLlama
```

### Buzz Relay Crash

**Status (v19.4.3, KPK-03):** the `[buzz]` workspace is **formally disabled** —
`workspace/buzz/docker-compose.yml` was renamed to `docker-compose.yml.disabled`
because the pinned `minio/minio` image is dead upstream (all official channels
discontinued; source archived 2026-04-24 — evidence + re-enable runbook in the
file header and `docs/KPK_2026-10-22_REMEDIATION.md`). The steps below apply
ONLY after a deliberate re-enable per that runbook.

**Problem:** Buzz relay won't start
```bash
# Check dependencies
docker logs buzz-postgres
docker logs buzz-redis
docker logs buzz-minio

# Restart all (only after re-enabling the profile per the runbook)
cd /opt/scarlix/workspace/buzz
docker compose down
docker compose up -d
```

### Hermes Not Responding

**Problem:** Hermes agent doesn't respond on Telegram
```bash
# Check health
curl http://localhost:7999/health

# Check logs
docker logs hermes

# Verify the gateway is reachable from Hermes (per-profile key required)
docker exec hermes curl -H "Authorization: Bearer $SCARLIHQ_PROFILE_TOKEN" http://scarlihq:8090/v1/models

# Check Telegram token
docker exec hermes env | grep TELEGRAM
```

### Caddy 502 Bad Gateway

**Problem:** Reverse proxy returns 502
```bash
# Backend not running
docker ps | grep <service>

# Restart backend
docker compose -f /opt/scarlix/<service>/docker-compose.yml up -d

# Check Caddy logs
docker logs caddy
```

### GPU Handoff Fails

**Problem:** scarlix-mode game/turbo doesn't switch properly
```bash
# Check current mode
scarlix-mode status

# Manual switch
docker stop sglang
docker compose -f /opt/scarlix/gaming/docker-compose.yml up -d sunshine

# Check GPU memory
nvidia-smi
```

### Whisper CUDA Error

**Problem:** Whisper can't use GPU 1
```bash
# Check GPU 1 is free
nvidia-smi

# Stop other GPU 1 processes
docker stop vllm  # temporarily (GPU 1 T1 profile, if running)
docker restart whisper-sk
docker start vllm
```

### Docker Network Issues

**Problem:** Containers can't reach each other
```bash
# Verify networks exist
docker network ls | grep scarlix

# Recreate if needed
docker network rm scarlix_net scarlix_ai
bash /opt/scarlix/docker/networks.sh

# Restart all containers
docker compose -f /opt/scarlix/ai/sglang/docker-compose.yml up -d
# ... etc
```

## Emergency Recovery

### Full System Reset
```bash
# Stop all containers
docker stop $(docker ps -q)

# Restore from backup
restic restore latest --target /

# Reboot
sudo reboot
```

### Offline Mode (No Internet)
```bash
scarlix-mode offline
# All services continue to work locally
# Only model downloads require internet
```
