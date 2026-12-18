# ScarLiX OS v20.0.1 — Release Notes (návrh)

**Dátum:** 2026-12-18 · **Typ:** údržbový (maintenance) release nad
v20.0.0 · **Rozsah:** zosúladenie verzií, CI pokrytie, environment-citlivé
testy. **Žiadna zmena runtime správania control plane, žiadny nový povrch,
žiadna zmena inštalátora ani compose stackov.**

> Stav: návrh pripravený lokálne na schválenie. Hardware acceptance
> (KPK-06, Phase3 G1, multi-host) zostáva OPEN rovnako ako pri v20.0.0 —
> tento release ju nenahrádza ani netvrdí opak.

---

## 1. Zmeny

### Verzie zosúladené na 20.0.1

- `VERSION`, `scarlihq/cmd/scarlihq/main.go` (default `Version`),
  `scarlihq/Dockerfile` (`ARG SCARLIX_VERSION`) → `20.0.1`.
- `README.md`: riadok **Version** a inštalačná sekcia už nehovoria
  o v19.6.8 mainline (historický changelog sa nemení).
- `AGENTS.md`: hlavička z v19.2.9 na v20.0.1 s poznámkou, že architektonický
  súhrn bol naposledy plne revidovaný pre v19.2.9 a aktuálny stav popisujú
  release notes/runbook v20.0.0.

### CI pokrytie (`.github/workflows/ci.yml`)

- Explicitný build všetkých **10/10** `cmd/` binárok — doplnené
  `scarlix-host-workload-bridge` a `scarlix-node-agent` (doteraz len
  vet/test, nie build krok).
- Do CI zapojené zvyšné dva shell testy: `tests/test_dependency_inventory.sh`
  a `tests/test_media_tools.sh` (s inštaláciou `ffmpeg` pre reálne
  konverzné asercie). Doteraz bežal len `test_registry_classification.sh`.
- Race zoznam rozšírený o `admission`, `agentfabric`, `agentkernel`,
  `profiles`.
- Top-level `permissions: contents: read` a `concurrency` (zrušenie
  zastaraných behov pre ten istý ref).

### Environment-citlivé testy

- `internal/agentfabric`: 5 permission-rollback testov sa pri behu ako
  root preskočí (`t.Skip`) — root zapisuje aj do 0500 adresára, takže
  persist-failure cestu nemožno ako root vyvolať a test hlásil falošné
  porušenie persist disciplíny.
- `internal/agentkernel`: `TestGrantRegistry_LoadFailClosedOnPermissions`
  po `os.WriteFile` explicitne `os.Chmod`, aby režim na disku nebol
  ovplyvnený umask runnera (umask 0007 menil 0604 na 0600 a fail-closed
  kontrola správne prešla — test zlyhával na prostredí, nie na kóde).

### Drobnosť

- `scarlix-bridge-reader --help` / `-h` vypíše usage a skončí s kódom 0;
  nesprávny počet argumentov je odmietnutý (doteraz sa `--help` bral ako
  cesta k súboru a nadbytočné argumenty sa ignorovali). Čítacia cesta
  (O_NOFOLLOW, validácia owner/mode) sa nemení.

## 2. Čo zámerne NIE je zahrnuté

Nasledujúce auditné nálezy vyžadujú hlbšie review a/alebo hardware
akceptáciu a **nie sú** súčasťou tohto údržbového releasu:

- `rsync -a --delete` pri upgrade môže mazať runtime dáta v `/opt/scarlix`
  (chýba oddelenie dát / exclude / záloha + rollback).
- Privilegované komponenty: Coolify `docker.sock`, Sunshine privileged +
  host network, docker skupina.
- Admin token v používateľskom shell prostredí (`agent.env`).
- Plain HTTP + bind na všetky rozhrania bez auth rate-limitu a minimálnej
  sily tokenu.
- Compute timeout nesúlad (API 45 s vs readiness 5–6 min) a chýbajúci
  reservation/allocation intake; inventory v kontajneri meria kontajner.
- Nenasadené časti inštalátora (`profiles/`, `models.d/`, monitor jednotky),
  Caddy/Authelia/headscale/crowdsec configy.
- Supply-chain piny (actions na SHA, digest piny image, HF revízie),
  toolchain upgrade (Go 1.23), THIRD_PARTY_NOTICES.
- Rozhodnutie o zastaraných PR #3 / #5 / #6.

## 3. Overenie

- `go vet ./...`, `gofmt -l .` — čisté.
- `go test ./internal/agentfabric ./internal/agentkernel` ako root:
  pred opravou 6 FAIL (environment), po oprave PASS (5× SKIP s dôvodom).
- Build všetkých 10 binárok — OK.
- `bash tests/test_dependency_inventory.sh` — 44 run, 0 failed.
- `bash tests/test_media_tools.sh` — 42 run, 0 failed, 0 skipped (s ffmpeg).
- `go test ./...` ako root — všetky balíky OK (33 s testami), bez FAIL;
  pred opravou 2 balíky FAIL (6 environment testov).

Žiadny inštalátor, systemd ani Docker z repozitára sa pri príprave
tohto návrhu nespúšťal; overenie prebehlo v izolovanom VM bez GPU.
