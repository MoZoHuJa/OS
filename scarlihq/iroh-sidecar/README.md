> **Aktuálny stav (2026-12-22):** kód v21.7, v21.0–v21.6 a v21.7 A–C uzavreté v kóde, slice D HW dôkaz otvorený, pre-release v21.5-alpha unsigned, HW acceptance otvorená, VERSION 20.0.1 historická.

# scarlix-iroh-sidecar (v21.4 slice B — skeleton, UNVERIFIED)

Rust sidecar carrying Compute Fabric dial-out over iroh (QUIC).
ScarliHQ (Go) never links iroh via FFI; it speaks a framed JSON
protocol to this process over a Unix socket. See
`scarlihq/internal/fabric/iroh.go` for the Go side and the frame
definition (4-byte big-endian length + JSON, cap 1 MiB, version 1).

**Status: source skeleton only.** It has not been compiled (no Rust
toolchain where it was authored) and no real iroh connection has
been made. The `iroh-transport` cargo feature gates every iroh call;
without it the binary validates configuration and refuses to serve.

## Modes

- `dial` (control plane): listen on `--socket <path>` (Unix, 0600),
  for each request frame open an iroh connection to `iroh_node_id`
  with ALPN `scarlix/fabric/1`, send one request frame
  `{v,id,op,node_id,cp_secret,relay,timeout_ms}`, return the
  response frame verbatim. Refuse frames whose `relay` policy does
  not match this process's `--relay` configuration.
- `serve` (node): accept iroh connections for ALPN
  `scarlix/fabric/1` only from the allowlisted control-plane iroh
  identity (`--allow-cp <64-hex>`), forward `health`/`inventory` to
  the local node-agent (`--agent http://127.0.0.1:8420`) with
  `Authorization: Bearer <cp_secret>` from the frame, return the
  agent's typed JSON. The agent remains the authorization boundary.

## Relay policy (fail-closed)

`--relay disabled` (default, direct QUIC only) |
`--relay self-hosted:https://relay.example` | `--relay public`
(explicit opt-in to iroh public relays/discovery). A home fabric
must never silently use public infrastructure.

## Identity

Each sidecar owns an iroh secret key file (`--key <path>`, 0600,
generated on first run if absent — TODO(iroh): exact API). The
public node id is printed at startup; the operator declares it in
`SCARLIHQ_FABRIC_DIALOUT_ENDPOINTS` as `node-a=iroh://<64-hex>` and
records the binding at enrollment (slice D acceptance).

## Build (when a toolchain exists)

```bash
cargo build --release --features iroh-transport
```

Pin the iroh version in `Cargo.toml` to the then-current stable and
fix every `TODO(iroh)` against its docs before first use.
