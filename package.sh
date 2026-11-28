#!/bin/bash
set -euo pipefail
cd -- "$(dirname -- "$0")"

pnpm run build
stage=$(mktemp -d "$PWD/.deckdrd-package.XXXXXXXX")
cleanup() {
    python3 -c 'import shutil, sys; shutil.rmtree(sys.argv[1])' "$stage"
}
trap cleanup EXIT

mkdir -p "$stage/DeckDRD/bin" "$stage/DeckDRD/py_modules"
(
    cd smb_server
    GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -mod=readonly -trimpath -ldflags="-s -w" \
        -o "$stage/DeckDRD/bin/deckdrd-smb" .
)

cp main.py plugin.json package.json README.md "$stage/DeckDRD/"
cp py_modules/*.py "$stage/DeckDRD/py_modules/"
cp -r dist "$stage/DeckDRD/"
test -s "$stage/DeckDRD/dist/index.js"
file "$stage/DeckDRD/bin/deckdrd-smb" | awk '/ELF 64-bit .*x86-64.*statically linked/ { found = 1 } END { exit !found }'
(cd "$stage" && zip -r -q DeckDRD.zip DeckDRD && unzip -tq DeckDRD.zip)
mkdir -p bin
mv -f -- "$stage/DeckDRD/bin/deckdrd-smb" "$PWD/bin/deckdrd-smb"
mv -f -- "$stage/DeckDRD.zip" "$PWD/DeckDRD.zip"
ls -lh DeckDRD.zip
