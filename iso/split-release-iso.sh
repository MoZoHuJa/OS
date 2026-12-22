#!/usr/bin/env bash
# Rozdelí ISO z artifactu scarlixos-iso (run 50677939883) na časti pod 2 GiB
# pre GitHub release v21.5-alpha. Nič nenahráva a nič nepublikuje.
#
# Použitie (na počítači prihlásenom do GitHubu):
#   gh run download 50677939883 --repo MoZoHuJa/OS --name scarlixos-iso --dir artifact
#   bash rozdel-iso-v21.5-alpha.sh artifact release-assets
#
# Výstup v release-assets/: *.iso.part00, *.iso.part01, SHA256SUMS (celok,
# pôvodný z CI), SHA256SUMS.parts (časti), update-manifest.json,
# *.cdx.json, THIRD_PARTY_NOTICES.md a zoznam.txt s veľkosťami a hashmi.
set -euo pipefail

SRC="${1:?použitie: $0 <adresár-s-artifactom> <výstupný-adresár>}"
OUT="${2:?použitie: $0 <adresár-s-artifactom> <výstupný-adresár>}"
PART_SIZE="${PART_SIZE:-1900M}"   # bezpečne pod 2 GiB limitom GitHub assetu

[ -d "$SRC" ] || { echo "CHYBA: $SRC nie je adresár" >&2; exit 1; }

echo "== Súbory v artifacte =="
find "$SRC" -type f -printf '%s\t%p\n' | sort -k2

# Podpisy by odporovali release textu (unsigned) — zastav, nech sa text opraví.
if find "$SRC" -name '*.asc' | grep -q .; then
  echo "CHYBA: v artifacte sú .asc podpisy, release text hovorí unsigned. Zastavujem." >&2
  exit 1
fi

# Artifact z CI má vnorenú štruktúru (upload-artifact zachováva cestu od
# spoločného predka iso/out a runner.temp), preto hľadaj rekurzívne
# a adresár s ISO ber ako koreň artifactu.
ISO_COUNT="$(find "$SRC" -name '*.iso' | wc -l)"
[ "$ISO_COUNT" -eq 1 ] || { echo "CHYBA: v $SRC je $ISO_COUNT .iso súborov, čakám presne 1" >&2; exit 1; }
ISO="$(find "$SRC" -name '*.iso')"
ISO_NAME="$(basename "$ISO")"
[ "$ISO_NAME" = "scarlixos-20.0.1-x86_64.iso" ] || { echo "CHYBA: nečakané ISO $ISO_NAME" >&2; exit 1; }
SRC="$(dirname "$ISO")"
echo "Koreň artifactu: $SRC"

for f in SHA256SUMS update-manifest.json THIRD_PARTY_NOTICES.md; do
  [ -f "$SRC/$f" ] || { echo "CHYBA: chýba $SRC/$f" >&2; exit 1; }
done
SBOM="$(find "$SRC" -maxdepth 1 -name '*.cdx.json' | head -n1)"
[ -n "$SBOM" ] || { echo "CHYBA: chýba *.cdx.json (SBOM)" >&2; exit 1; }

echo "== Overenie celku podľa pôvodného SHA256SUMS z CI =="
(cd "$SRC" && sha256sum -c SHA256SUMS)

mkdir -p "$OUT"
echo "== Delenie $ISO_NAME na časti po $PART_SIZE =="
split -b "$PART_SIZE" -d -a 2 "$ISO" "$OUT/$ISO_NAME.part"
ls -l "$OUT/$ISO_NAME".part*

# Každá časť musí byť pod 2 GiB.
for p in "$OUT/$ISO_NAME".part*; do
  size="$(stat -c%s "$p")"
  if [ "$size" -ge 2147483648 ]; then
    echo "CHYBA: $p má $size B, teda nie je pod 2 GiB" >&2; exit 1
  fi
done

cp "$SRC/SHA256SUMS" "$SRC/update-manifest.json" "$SRC/THIRD_PARTY_NOTICES.md" "$SBOM" "$OUT/"

echo "== SHA256SUMS.parts =="
(cd "$OUT" && sha256sum "$ISO_NAME".part* > SHA256SUMS.parts && cat SHA256SUMS.parts)

echo "== Kontrola spojenia: hash spojených častí vs. pôvodné SHA256SUMS =="
# SHA256SUMS z CI má cestu s prefixom ./ (sha256sum ./iso), preto prefix
# aj binárny marker * pred porovnaním odstráň.
EXPECTED="$(awk -v n="$ISO_NAME" '{f=$2; sub(/^\*?\.\//,"",f); sub(/^\*/,"",f); if (f==n) print $1}' "$SRC/SHA256SUMS")"
[ -n "$EXPECTED" ] || { echo "CHYBA: v SHA256SUMS nie je záznam pre $ISO_NAME" >&2; exit 1; }
ACTUAL="$(cat "$OUT/$ISO_NAME".part* | sha256sum | awk '{print $1}')"
echo "očakávaný: $EXPECTED"
echo "spojený:   $ACTUAL"
[ "$EXPECTED" = "$ACTUAL" ] || { echo "CHYBA: hash spojeného ISO nesedí" >&2; exit 1; }

{
  echo "Release assety v21.5-alpha (rozdelené ISO)"
  echo "ISO celok: $ISO_NAME  $(stat -c%s "$ISO") B  sha256 $ACTUAL"
  for p in "$OUT/$ISO_NAME".part*; do
    echo "časť: $(basename "$p")  $(stat -c%s "$p") B  sha256 $(sha256sum "$p" | awk '{print $1}')"
  done
  for f in SHA256SUMS SHA256SUMS.parts update-manifest.json THIRD_PARTY_NOTICES.md "$(basename "$SBOM")"; do
    echo "asset: $f  $(stat -c%s "$OUT/$f") B"
  done
} | tee "$OUT/zoznam.txt"

echo "Hotovo. Nič nebolo nahrané; assety sú v $OUT (zoznam.txt do releasu nepatrí)."
