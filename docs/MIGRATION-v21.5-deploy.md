# Migration: Coolify → own host-bridge deploy (v21.5 slice B)

Roadmap decision 12B. Coolify mounted `docker.sock`, which makes
the container root-equivalent on the host (the `:ro` flag does not
restrict the Docker API). Slice A built the replacement deploy
core; slice B removes Coolify and the docker socket proxy from
every default path and adds signed catalogue packages.

## What was removed

- `coolify` service from `hp-agent/docker-compose.yml`
  (was opt-in via `profiles: [coolify]` since v21.0).
- `docker/docker-socket-proxy.yml` (no consumer remained).
- `COOLIFY_APP_KEY` / `COOLIFY_DB_PASSWORD` from `.env.template`
  and `generate-env.sh`.
- `coolify.scarlix.example.com` Caddy vhost and the Coolify rows
  in `docs/NETWORK.md`.
- The Coolify image pin from the smoke registry checks.

No compose file in the repository mounts `docker.sock` anymore
(guarded by `tests/test_compose_privilege.sh` and smoke
check_67). The only remaining docker.sock user is the host-side
host-bridge executor process itself, outside any container.

## Data is not deleted

Removing the service definition does not touch the host:
`hp-agent/coolify/data`, the Coolify database in Postgres and any
apps Coolify deployed keep running until the operator stops them.
Before upgrading a host that still runs Coolify:

1. Back up `hp-agent/coolify/data` and `pg_dump` the `coolify`
   database.
2. Note which apps Coolify manages; recreate each as a signed
   catalogue package (`deploy/catalogue/README.md`) or a
   root-owned deploy definition, or honestly retire it.
3. Stop the Coolify container deliberately
   (`docker compose stop coolify` on the old checkout), verify
   the replacement services, then upgrade.
4. Delete the old data and the `COOLIFY_*` secrets only after the
   migration is verified — that step is the operator's, never
   automatic.

## Deploying services now

Typed operations only (`install/update/remove/backup/restore/
rollback`), caller supplies service ID + operation, an admin
approves every proposal, definitions/packages are root-owned and
digest-pinned, catalogue packages are ed25519-signed and verified
against trusted keys. See `deploy/catalogue/README.md`.
