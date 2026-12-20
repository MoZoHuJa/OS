# Fabric multi-host akceptácia — checklist pre dva reálne hosty (v21.4 slice D)

Tento checklist je postup, ako premeniť `UNVERIFIED` scenáre matice
`scarlix.fabric-acceptance/v1` na dôkazmi podložené `PASS`/`FAIL` na
dvoch reálnych hostoch. Simulácia (`RunAcceptanceSimulation`, stub
agenti v jednom procese) dokazuje logiku scenárov, **nie** multi-host
správanie — scenáre `iroh-two-host` a `real-workload-gpu` v nej
zostávajú `UNVERIFIED` a validátor odmietne report, ktorý by tvrdil
opak.

## Pravidlá verdiktu

- `PASS` len s konkrétnym dôkazom zapísaným v poli `evidence`
  (ID uzlov/alokácií, časy, chybové kódy, hashe). „Fungovalo to“
  nie je dôkaz.
- Scenár, ktorý sa nespustil, zostáva `UNVERIFIED`. Nikdy sa
  nevynecháva zo zoznamu.
- `FAIL` sa zapisuje rovnako poctivo ako `PASS`, s detailom zlyhania.
- Výsledok sa zapisuje do JSON formátu `scarlix.fabric-acceptance/v1`
  (šablóna: `NewAcceptanceTemplate(AcceptanceTwoHost, …)`) a pred
  citovaním sa overí cez `ParseAcceptanceReport` — ten odmietne
  `PASS` bez dôkazu, chýbajúci/duplicitný scenár aj summary, ktoré
  nesedí so scenármi.
- Do dôkazov nikdy nepatria secrety (invite, credential, CP secret).

## Predpoklady

- [ ] Host A = control plane (ScarliHQ), host B = druhý uzol
      (node-agent). Oba na ScarLiXoS builde z toho istého commitu;
      commit zapísať do dôkazu prvého scenára.
- [ ] Čas na oboch hostoch synchronizovaný (NTP); rozdiel zapísať.
- [ ] Rozhodnutá relay politika (`disabled` / `self-hosted:<https>` /
      explicitne `public`) a zapísaná — scenár `relay-policy` ju
      overuje proti skutočnému správaniu.
- [ ] Záloha identity store a ledgeru pred začiatkom; akceptácia
      revokuje uzol, takže B sa po nej musí re-enrollovať cez trusted
      recovery.

## Scenáre (v poradí katalógu)

### 1. `enroll-dialout`
- [ ] Na A vytvor invite pre B, na B ho spotrebuj (enroll), over
      `ACTIVE` a autentifikáciu credentialu.
- [ ] Zopakuj enroll s tým istým invite — musí byť odmietnutý (replay).
- [ ] Zapni dial-out deklaráciu pre B, over pozorovanie (snapshot ID,
      čas) a prechod admission guardu.
- Dôkaz: node ID, snapshot ID, čas pozorovania, odmietnutie replayu.

### 2. `staging-activation`
- [ ] Stage reálny model/artefakt na B cez deklarovaný transport;
      over hash manifestu a aktiváciu (cesta + veľkosť).
- [ ] Pošli pozmenené bajty pod tým istým manifestom — musí byť
      odmietnuté a predchádzajúci artefakt nedotknutý.
- Dôkaz: artifact ID, sha256, veľkosť, výsledok tamper pokusu.

### 3. `task-lifecycle`
- [ ] Umiestni úlohu na B (intake → reservation → start), over
      `RUNNING` na B aj v ledgeri A.
- [ ] Stopni úlohu, over potvrdené uvoľnenie (governor) a nulovú
      živú prácu na B.
- Dôkaz: allocation ID, stavy a časy prechodov.

### 4. `lease-expiry`
- [ ] Pri dlhej úlohe over renew lease pred expiráciou (nový expiry
      v ledgeri).
- [ ] Nechaj testovací lease expirovať bez renewu — kapacita sa musí
      stať reclaimable a expirovaný lease sa nesmie obnoviť.
- Dôkaz: allocation ID, expiry pred/po, výsledok expirácie.

### 5. `node-outage`
- [ ] Pri bežiacej úlohe na B odpoj B od siete (alebo zastav agenta).
- [ ] Over: kapacita `UNKNOWN`, posledný snapshot zachovaný,
      admission na B odmietnutá, rezervácia **nie** je recyklovaná.
- [ ] Pripoj B späť, over nové pozorovanie a reconcile záznamov.
- Dôkaz: snapshot ID pred/po, chybový kód admission, stav rezervácie.

### 6. `relay-policy`
- [ ] Over, že bez deklarácie je relay `disabled` (len priame
      spojenie) a verejný relay sa nepoužíva.
- [ ] Ak je deklarovaný self-hosted relay, over spojenie cez neho
      a odmietnutie nesúladnej politiky sidecarom.
- [ ] Iroh endpoint bez sidecar socketu musí zlyhať nahlas, nikdy
      ticho prejsť na HTTP.
- Dôkaz: deklarovaná politika, pozorovaná cesta spojenia, odmietnutia.

### 7. `revocation`
- [ ] Pri živej práci na B revokuj B (QUARANTINED).
- [ ] Over: nová práca na B odmietnutá, živá práca zastavená podľa
      politiky `stop` (alebo označená pri `mark-only`), audit záznam
      na každú alokáciu, dial-out pozorovanie odmietnuté.
- Dôkaz: allocation ID, politika, audit záznamy, odmietnutia.

### 8. `iroh-two-host` (len reálne hosty)
- [ ] Priame iroh spojenie A↔B (rovnaká LAN aj cez NAT, ak je to
      cieľové nasadenie): health + inventory cez iroh transport.
- [ ] Cesta cez relay podľa deklarovanej politiky; over, že bez
      explicitnej deklarácie sa verejný relay nepoužil.
- [ ] Sidecar reštart na B aj na A; spojenie sa obnoví, identita
      (iroh node ID ↔ enrolled node) sedí.
- Dôkaz: iroh node ID oboch strán, typ cesty (direct/relay), časy.
- Predpoklad: Rust sidecar skompilovaný a funkčný — kostra zo
  slice B je zatiaľ `UNVERIFIED`.

### 9. `real-workload-gpu` (len reálne hosty)
- [ ] Reálny inference workload na GPU hosta B cez gateway/Fabric
      umiestnenie, vrátane stagingu modelu zo scenára 2.
- [ ] Stop a release po skončení; telemetria (tok/s, VRAM) zapísaná
      ako pozorovanie, nie ako benchmark tvrdenie.
- Dôkaz: model + manifest hash, allocation ID, namerané hodnoty.

## Po skončení

- [ ] Vyplnený JSON report overený cez `ParseAcceptanceReport`,
      markdown render priložený k záznamu o akceptácii.
- [ ] B re-enrollovaný cez trusted recovery (ak má ďalej slúžiť),
      testovacie artefakty/alokácie upratané.
- [ ] Každý `FAIL` má založený follow-up; `UNVERIFIED` scenáre sa
      v stavových reportoch naďalej uvádzajú ako neoverené.
