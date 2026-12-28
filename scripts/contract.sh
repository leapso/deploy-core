#!/bin/sh
# Refuses a change of api/openapi.yaml whose contract version was not raised, by comparing it with the
# last published version. The interface and Deploy rely on that number to refuse to work together.
#   scripts/contract.sh [tag to compare with]
#     something added                  minor: 1.4 -> 1.5
#     something removed or changed     major: 1.4 -> 2.0, except on the routes marked stable, where it is forbidden
set -eu
cd "$(dirname "$0")/.."
OASDIFF=${OASDIFF:-go run github.com/oasdiff/oasdiff@v1.46.0}
FILE=api/openapi.yaml
die() { echo "$FILE: $1" >&2; exit 1; }
number() { sed -n 's/^  version: "\([0-9]*\.[0-9]*\)"$/\1/p' "$1"; }

new=$(number $FILE)
[ -n "$new" ] || die "contract version expected: version: \"1.0\""
base=${1:-$(git describe --tags --abbrev=0 --match 'v*' --exclude '*-*' HEAD^ 2>/dev/null || true)}
[ -n "$base" ] || { echo "Contract $new: nothing published yet to compare with"; exit 0; }

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
git show "$base:$FILE" > "$tmp/old.yaml"
old=$(number "$tmp/old.yaml")
cp $FILE "$tmp/new.yaml"
$OASDIFF breaking "$tmp/old.yaml" "$tmp/new.yaml" --format json > "$tmp/breaking.json"
$OASDIFF diff "$tmp/old.yaml" "$tmp/new.yaml" --exclude-elements description,examples,title,summary,extensions --format json > "$tmp/diff.json"

# Routes needed to update: "METHOD /path", one per line.
sed -n 's/^	stable(.*r("\([A-Z]*\)", "\([^"]*\)".*/\1 \2/p' internal/api/routes.go > "$tmp/stable"
[ -s "$tmp/stable" ] || die "stable routes not found in internal/api/routes.go"
broken=$(jq -r '.[]? | "\(.operation) \(.path)\t\(.text)"' "$tmp/breaking.json" | while IFS='	' read -r route text; do ! grep -qxF "$route" "$tmp/stable" || echo "  $route: $text"; done)
[ -z "$broken" ] || die "these routes must work with every version of the interface:
$broken"

count=$(jq 'length' "$tmp/breaking.json")
changed=$(jq 'del(.info) | length' "$tmp/diff.json")
oM=${old%.*} om=${old#*.} nM=${new%.*} nm=${new#*.}
if [ "$nM" -lt "$oM" ] || { [ "$nM" -eq "$oM" ] && [ "$nm" -lt "$om" ]; }; then die "contract $new is older than $old, published in $base"; fi
if [ "$count" -gt 0 ] && [ "$nM" -eq "$oM" ]; then
  jq -r '.[] | "  \(.operation) \(.path): \(.text)"' "$tmp/breaking.json" >&2
  die "incompatible change since $base: contract $old must become $((oM + 1)).0"
fi
if [ "$changed" -gt 0 ] && [ "$new" = "$old" ]; then die "changed since $base: contract $old must become $oM.$((om + 1))"; fi
echo "Contract $new, compared with $old of $base: fine"
