#!/bin/sh
# Prepares the files of a release in dist/: binaries, checksums.txt, latest.json and notes.md.
#   scripts/release.sh v1.2.3
# Notes: NOTES, otherwise the message of the annotated tag, otherwise the commits since the previous tag.
#   NOTES     text of the release already written on GitHub
#   REPO      owner/repository of the downloads
set -eu
cd "$(dirname "$0")/.."
TAG=${1:?usage: scripts/release.sh v1.2.3}
REPO=${REPO:-leapso/deploy-core}
die() { echo "$1" >&2; exit 1; }
printf '%s\n' "$TAG" | grep -qE '^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$' || die "Invalid tag: $TAG (expected v1.2.3 or v1.2.3-rc1)"
VERSION=${TAG#v}

rm -rf dist
mkdir dist
make build-linux VERSION="$VERSION"
cp bin/deploy-core-linux-amd64 bin/deploy-core-linux-arm64 dist/
(cd dist && if command -v sha256sum >/dev/null; then sha256sum deploy-core-linux-*; else shasum -a 256 deploy-core-linux-*; fi > checksums.txt)
sum() { awk -v f="$1" '$2 == f { print $1 }' dist/checksums.txt; }

notes=$(printf '%s' "${NOTES:-}" | tr -d '\r')
if [ -n "$notes" ]; then :
elif [ "$(git cat-file -t "refs/tags/$TAG")" = tag ]; then
  notes=$(git for-each-ref --format='%(contents)' "refs/tags/$TAG" | sed '/^-----BEGIN .* SIGNATURE-----$/,$d')
else
  previous=$(git describe --tags --abbrev=0 "$TAG^" 2>/dev/null || true)
  notes=$(git log --no-merges --format='- %s' "${previous:+$previous..}$TAG")
fi
printf '%s\n' "$notes" > dist/notes.md

contract=$(sed -n 's/^  version: "\([0-9]*\.[0-9]*\)"$/\1/p' api/openapi.yaml)
[ -n "$contract" ] || die "Contract version not found in api/openapi.yaml"

jq -n --arg version "$VERSION" --rawfile notes dist/notes.md --arg at "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  --arg from "https://github.com/$REPO/releases/download/$TAG" --arg contract "$contract" \
  --arg amd64 "$(sum deploy-core-linux-amd64)" --arg arm64 "$(sum deploy-core-linux-arm64)" '
  { version: $version, contract: $contract, notes: ($notes | rtrimstr("\n")), publishedAt: $at, assets: {
      "linux-amd64": { url: "\($from)/deploy-core-linux-amd64", sha256: $amd64 },
      "linux-arm64": { url: "\($from)/deploy-core-linux-arm64", sha256: $arm64 } } }' > dist/latest.json
