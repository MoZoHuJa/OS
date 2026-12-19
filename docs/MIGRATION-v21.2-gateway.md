# Migrácia v21.2 — Ollama / LiteLLM / SMG → vlastná ScarliHQ gateway

Od v21.2 nie sú **Ollama, LiteLLM ani SMG** súčasťou default zostavy
ScarLiXoS. Jediným OpenAI-kompatibilným vstupným bodom pre klientov je
vlastná gateway v ScarliHQ (`/v1` na porte 8090) nad 2+1 inference
tiermi:

| Tier | Engine | Poznámka |
|------|--------|----------|
| T1 | SGLang (GPU 0) | default; vLLM (GPU 1) je alternatívny T1 profil, len s `.experimental` |
| T2 | BeeLlama (llama.cpp, CPU) | offline fallback, GGUF |
| T3 | InferSSD | **len experimentálny** — v configu sa dá registrovať, produkčné routovanie ho odmieta |

Tento návod je pre existujúce inštalácie, ktoré ešte používajú staré
endpointy. Nová inštalácia nič z toho nepotrebuje — gateway je opt-in
(pozri nižšie).

## 1. Mapovanie endpointov

| Staré (do v21.1) | Nové (v21.2) |
|------------------|--------------|
| LiteLLM `http://127.0.0.1:4001/v1` | ScarliHQ gateway `http://127.0.0.1:8090/v1` |
| SMG `http://127.0.0.1:4000` | ScarliHQ gateway `http://127.0.0.1:8090/v1` |
| Ollama `http://127.0.0.1:11435` (aj `/v1`) | ScarliHQ gateway `http://127.0.0.1:8090/v1` (model `scarlix-default`, fallback T1 → T2) |

Porty **4000, 4001 a 11435 po upgrade nepočúvajú** — žiadny klient sa na
ne nesmie spoliehať. Gateway beží na existujúcom porte ScarliHQ (8090,
host loopback only; v rámci `scarlix-net` je dostupná ako
`http://scarlihq:8090/v1`).

Model alias **`scarlix-default` zostáva zachovaný** — klienti, ktorí ho
používajú, menia len `base_url` a API kľúč. Staré LiteLLM fallback
aliasy (napr. `scarlix-ollama`, `scarlix-beellama`) sa automaticky
neprenášajú; ak ich nejaký klient potrebuje, deklaruj ich ako vlastné
modely v gateway configu (pozri §3).

## 2. Zapnutie gateway (opt-in)

Gateway je **vypnutá, kým ju výslovne nezapneš** — vypnutá znamená, že
`/v1/*` plocha vôbec neexistuje. Zapnutie v `scarlihq/docker-compose.yml`
(environment ScarliHQ):

```yaml
environment:
  - SCARLIHQ_GATEWAY_ENABLED=true
  - SCARLIHQ_GATEWAY_CONFIG=/etc/scarlix/gateway.json
  - SCARLIHQ_GATEWAY_BUDGET_LEDGER=/var/lib/scarlihq-budget/token-budget.json
```

- `SCARLIHQ_GATEWAY_ENABLED=true` bez `SCARLIHQ_GATEWAY_CONFIG` =
  ScarliHQ **nenaštartuje** (fail-closed; tiery a modely sa deklarujú,
  nikdy nehádajú).
- `SCARLIHQ_GATEWAY_BUDGET_LEDGER` je cesta k budget ledgeru ScarliHQ.
  Bez ledgeru (ani gateway, ani AI-runtime) profily s mesačným token
  budgetom dostanú **503** — gateway radšej odmietne, než by obišla
  budget.

## 3. Gateway config (`scarlix.gateway/v1`)

Config je JSON so striktnými poľami; neznáma schéma alebo neznáme pole
je pomenovaná chyba pri štarte. Príklad `/etc/scarlix/gateway.json`
(ScarliHQ ho číta read-only z `/etc/scarlix`):

```json
{
  "schema": "scarlix.gateway/v1",
  "tiers": {
    "t1": { "engine": "sglang",   "base_url": "http://sglang:30000" },
    "t2": { "engine": "beellama", "base_url": "http://beellama:8080" },
    "t3": { "engine": "infer_ssd", "experimental": true }
  },
  "models": [
    {
      "id": "scarlix-default",
      "tier": "t1",
      "backend_model": "Qwen3-14B-AWQ",
      "manifest_id": "qwen3-14b-awq",
      "fallback_tier": "t2",
      "fallback_model": "Qwen3-14B-Q4_K_M.gguf",
      "fallback_manifest_id": "qwen3-14b-gguf"
    }
  ]
}
```

Poznámky:

- `base_url` sú adresy **vnútri `scarlix-net`** (ScarliHQ beží v
  kontajneri): BeeLlama je tam `beellama:8080`, hoci na hoste počúva na
  11438. Povolený je len loopback alebo single-label service name s
  explicitným portom a plain `http` — cloud tvar (bodkovaný host) sa
  odmietne už pri načítaní configu. Žiadny cloud fallback neexistuje.
- Alternatívny T1 profil vLLM: `"t1": { "engine": "vllm", "base_url":
  "http://vllm:8000" }` (na hoste 8089, len s `.experimental`).
- `id` je klientský alias, `backend_model` je id, ktoré backend reálne
  servíruje — alias ≠ backend id.
- Produkčné modely musia odkazovať na manifest v `models.d`
  (`manifest_id`, pri fallbacku aj `fallback_manifest_id`) a routujú
  len vtedy, keď je manifest produkčne oprávnený a bajtovo overený
  (`scarlix-inventory --verify-manifests`). Neoverený fallback sa z
  plánu vyhodí; neoverený primárny model neroutuje (fail-closed).
- T3 (`infer_ssd`, `"experimental": true`) sa smie registrovať, ale
  model, ktorého jediný tier je T3, sa nikdy neforwarduje.
- Failover T1 → T2 nastáva len **pred prvým bajtom odpovede**
  (transportná chyba alebo backend 5xx). Rozbehnutý stream sa nikdy
  potichu nereštartuje na inom tieri.

## 4. Kľúče: master key → per-profil kľúče

LiteLLM master key (`LITELLM_MASTER_KEY`) **prestáva platiť** — gateway
žiadny zdieľaný master key nemá. Každý profil má vlastný API kľúč
naviazaný na existujúcu identitu profilov:

- rodinné profily: `/etc/scarlix/profile-tokens.conf` (jeden
  `profil:token` na riadok, `chmod 400`), prípadne inline
  `SCARLIHQ_PROFILE_TOKENS=hugo:token,mon:token`;
- household token `SCARLIHQ_TOKEN` zostáva admin identitou.

Klient posiela kľúč ako `Authorization: Bearer <per-profil kľúč>`.
Kľúč sa nikdy neforwarduje backendu a audit záznam per request nikdy
nenesie obsah promptu. Staré `LITELLM_MASTER_KEY` (a prípadné SMG
kľúče) po migrácii z `.env` odstráň a považuj ich za neplatné — ak boli
niekde zdieľané, rotácia nie je potrebná, lebo už nič neotvárajú.

## 5. Klienti

### Hermes (kontajner na `scarlix-net`)

V `agents/hermes/config.yaml` top-level `base_url` + `api_key`:

```yaml
provider: custom
model: scarlix-default
base_url: http://scarlihq:8090/v1
api_key: ${OPENAI_API_KEY}   # per-profil kľúč Hermesa z prostredia kontajnera
```

### pi-bolt (host, non-root user)

V `agents/pi-bolt/config.template.json` (resp. vygenerovanom configu):

```json
"baseURL": "http://127.0.0.1:8090/v1"
```

API kľúč je per-profil kľúč z prostredia používateľa — nie
`LITELLM_MASTER_KEY`.

### Generický OpenAI-kompatibilný klient

```
base_url = http://127.0.0.1:8090/v1
api_key  = <per-profil kľúč>
model    = scarlix-default
```

Podporované sú chat completions, embeddings a models vrátane SSE
streamovania.

## 6. Dáta: čo sa maže, čo zostáva

Upgrade zastaví a odstráni staré kontajnery (`litellm`, `smg`,
`ollama-agent`) **bez mazania volume a dát** (žiadne `down -v`).
Konkrétne:

- **Ollama modely v `/var/lib/scarlix/ollama` sa NEMAŽÚ.** Zostávajú na
  disku nedotknuté; gateway ich nepoužíva (T2 BeeLlama číta GGUF z
  `/models`). Po overení, že ich nepotrebuješ (napr. na rollback),
  ich môžeš zmazať ručne a uvoľniť miesto.
- **LiteLLM SQLite história (`ai/litellm/data/`) sa archivuje, nie
  migruje.** Spend/usage história z LiteLLM sa do ScarliHQ neimportuje;
  adresár zostáva na disku ako archív na prípadný audit a môžeš ho
  neskôr ručne odstrániť. Rovnako `ai/smg/data/` zostáva ako archív.
- **Zdroj pravdy pre budgety je budget ledger ScarliHQ**
  (`/var/lib/scarlihq-budget/token-budget.json`): mesačné token budgety
  profilov sa rezervujú pred forwardovaním a vyúčtujú podľa nahlásenej
  usage; vyčerpaný budget = 429. Historická spotreba z LiteLLM sa do
  ledgeru neprenáša — budgety bežia od ledgeru, nie od LiteLLM histórie.

## 7. Overenie po upgrade

```bash
# gateway žije a alias existuje (per-profil kľúč, nie master key)
curl -s http://127.0.0.1:8090/v1/models \
  -H "Authorization: Bearer <per-profil kľúč>"

# chat cez scarlix-default (T1, prípadne fallback T2)
curl -s http://127.0.0.1:8090/v1/chat/completions \
  -H "Authorization: Bearer <per-profil kľúč>" \
  -H "Content-Type: application/json" \
  -d '{"model":"scarlix-default","messages":[{"role":"user","content":"ahoj"}]}'

# staré porty už nepočúvajú (očakáva sa prázdny výstup)
ss -ltn | grep -E ':(4000|4001|11435)\b'
```

Ak `/v1/*` vracia 404, gateway nie je zapnutá (§2). Ak profil s
budgetom dostáva 503, chýba budget ledger (§2). Ak model neroutuje,
skontroluj overenie manifestu (`scarlix-inventory --verify-manifests`,
§3).

## 8. Rollback

Rollback = návrat na predchádzajúci release (tag pred v21.2) bežným
upgrade/rollback postupom. Pretože upgrade dáta nemazal:

- staré compose (`ai/ollama`, `ai/litellm`, `ai/smg`) sa s predchádzajúcim
  releasom vrátia a kontajnery nájdu svoje dáta (`/var/lib/scarlix/ollama`,
  `ai/litellm/data/`) nedotknuté;
- klientov vráť na staré `base_url` (`:4001/v1` resp. `:11435`) a staré
  kľúče — preto `LITELLM_MASTER_KEY` z `.env` maž až po úspešnom
  overení v21.2 (§7), nie pred ním;
- gateway vypneš odstránením `SCARLIHQ_GATEWAY_ENABLED=true` (plocha
  `/v1/*` prestane existovať); gateway config aj budget ledger môžu na
  disku zostať, ničomu neprekážajú;
- spotreba zaznamenaná v budget ledgeri ScarliHQ sa do LiteLLM histórie
  spätne neprenáša (a naopak) — počas rollback okna sú to dve oddelené
  histórie.
