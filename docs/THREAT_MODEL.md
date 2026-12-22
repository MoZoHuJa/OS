# Threat model — ScarLiXoS v21.7 (Family RC)

Current as of v21.7 slice C. This replaces the historical
`docs/SCARLIX_SECURITY_MAP.md` (v19.6.7 snapshot) as the document to
review against; the map stays as history.

## Assets

1. Family data: Memory vault, ScarliNote records, voice recordings,
   media outputs, backups. The most sensitive asset in the house.
2. Credentials: admin/profile/gateway keys, Hive agent tokens, node
   identities, release signing key, backup passphrase.
3. The host itself: root via docker.sock, privileged containers,
   host networking, the deploy executor, the host bridge.
4. Availability of the household system and its GPU capacity
   (budgets, reservations, admission).
5. Release integrity: ISO, update manifest, catalogue packages.

## Actors

- LAN attacker (compromised IoT, guest device): reaches ScarliHQ
  ports, tries credential brute force and unauthenticated surfaces.
- Malicious or compromised family profile / agent: holds a valid
  low-privilege token, tries privilege escalation and cross-profile
  data access.
- Compromised catalogue service or model: runs in a container,
  tries host escape (docker.sock, privileged, host paths).
- Compromised node in the Fabric: holds a node identity, tries to
  claim capacity, stage artifacts or keep access after revocation.
- Supply-chain attacker: poisoned package, image, model or
  dependency; unsigned or unlicensed component in the image.
- Physical access: stolen disk (LUKS), stolen backup (encryption),
  release key on the operator machine.

Out of scope for Family RC: nation-state attackers, side channels,
and a malicious operator with root — the operator is trusted.

## Boundaries and controls

| Surface | Control | Evidence |
|---|---|---|
| ScarliHQ auth | per-profile tokens, shared auth rate limit (429), loopback bind default, plain-HTTP warning | v21.0 security P0; `internal/authlimit` |
| Gateway `/v1` | opt-in, per-profile keys, budget reserve/settle, audit without content, T3 refused in production | v21.2 slices A/B |
| Memory/Hive | profile isolation, sensitive = pending, scoped agent tokens (hash only), approval gates | v21.3 |
| Fabric/iroh | enrollment identity, quarantine, revocation effect, relay fail-closed, staging hash/quota | v21.4 |
| Deploy/catalogue | typed operations only, signed packages, privileged/host-network/docker.sock refused by name | v21.5 slices A/B |
| Media/voice | admission policy, capability + consent, recordings not stored by default, risky commands gated | v21.6 |
| Backup/update | AES-256-GCM + PBKDF2, dry-run restore, snapshot before update, hash-verified manifest | v21.7 slice B |
| Release | GPG-signed checksums/manifest (key pending), CycloneDX SBOM, supply-chain gate | v21.1 D1, v21.7 slice C |
| Host bridge | no docker.sock in ScarliHQ, typed operations, TOCTOU-safe reader | v19/v21.0 |

## Privileged exceptions

None active in default paths. The gate
(`scarlix-supplychain scan`) fails the RC on any `privileged: true`,
`network_mode: host` or docker.sock mount in compose files, any
forbidden component (Umbrel/Olares) in code/config, and any
committed private key. An exception requires a written entry here,
approved by the operator, and a scanner allowlist change in the
same commit — never a silent edit.

Known bounded exception, opt-in only: Sunshine (tv profile) keeps
`SYS_ADMIN` + explicit devices with `no-new-privileges` and
published ports; no host networking, not in the ISO (AUR-only).
Streaming behaviour is unverified until slice D.

## P0/P1 register

P0 = blocks the RC. P1 = ships only with owner + date or written
risk acceptance.

| ID | Item | Severity | Status |
|---|---|---|---|
| TM-01 | Release signing key not generated; ISO unsigned | P1 | Owner: Morena, slice D (needs a computer). Alpha stays labelled unsigned. |
| TM-02 | Real deploy/media/voice executors unwired; approval refuses fail-closed | P1 | Accepted for RC: refusal is the safe state. HW wiring slice D. |
| TM-03 | iroh Rust sidecar uncompiled; two-host behaviour unverified | P1 | Accepted: transport refuses without sidecar. Slice D. |
| TM-04 | Admin token scope broader than capability tokens | P1 | Hive scoped tokens exist; general narrowing post-RC. |
| TM-05 | TLS is reverse-proxy/operator responsibility; plain HTTP on LAN possible with warning | P1 | Accepted for family LAN; revisit before community release. |
| TM-06 | Calamares GPL-3.0-or-later packaging: source offer + licence check before any OEM sale | P1 | See `docs/LICENSES.md`; blocks OEM, not family RC. |

No open P0 at slice C. The scanner result on the release tree is
the evidence; a red gate reopens this register automatically.

## Penetration checks (slice C, in-process)

`internal/supplychain` tests attack the surfaces directly: auth
brute-force blocking across ports, deploy definitions asking for
privileged/host-network/docker.sock/host-path/unpinned image, SBOM
with unknown licence or forbidden component, tree scan with every
P0 rule planted. Gateway, Kernel, Memory, Hive, voice and Fabric
refusal paths keep their own package tests; this slice does not
replace them, it gates the release on all of them being green.

## Security audit additions (TM-07 to TM-10)

### TM-07 — Secret leakage through version control

Threat: `.env.*` variants, private keys or certificates are committed by accident and remain recoverable from git history even after deletion.
Mitigations: `.gitignore` covers `.env.*` (except `.env.example`), private-key and certificate formats (`*.key`, `*.pem`, `*.p12`, `*.pfx`, SSH key names) and disk images; `SECURITY.md` requires immediate rotation of any exposed credential. Residual risk: ignore rules do not stop `git add -f`; enable secret scanning / push protection and review diffs before merging.

### TM-08 — Sunshine streaming ports exposed on all interfaces

Threat: Sunshine (Moonlight) ports published without a bind address are reachable from every interface, including untrusted networks if routing or port-forwarding changes.
Mitigations: `gaming/docker-compose.yml` binds every Sunshine TCP/UDP port to `${SUNSHINE_BIND_ADDRESS:-127.0.0.1}`; the operator explicitly sets it to a trusted LAN or Tailscale address in the local `.env`. Residual risk: setting `0.0.0.0` or router port-forwarding re-exposes the service; keep Sunshine pairing and web UI credentials strong.

### TM-09 — Supply-chain drift in Actions and Docker images

Threat: unpatched or silently changed GitHub Actions and Docker image tags introduce vulnerabilities or malicious code into builds and the home host.
Mitigations: `.github/dependabot.yml` checks GitHub Actions and Docker references weekly and opens reviewable update PRs; updates are reviewed before merging, especially major versions. Residual risk: mutable tags such as `latest` can still change between reviews; pin digests for sensitive services where practical.

### TM-10 — Line-ending corruption and binary/ISO mishandling

Threat: CRLF conversion breaks shell scripts, compose files or signing inputs on Linux, while text diffs/merge tools corrupt or bloat the repository with ISO and disk images that may embed secrets.
Mitigations: `.gitattributes` forces LF for text, scripts and configuration and marks images, archives, `*.iso` and disk images as binary; `.gitignore` keeps ISO/disk images out of the repository. Residual risk: release ISOs still need checksum/signature verification outside git before installation.
