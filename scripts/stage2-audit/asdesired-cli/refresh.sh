#!/bin/sh
# Copy the catalogs this playtest reads from the asdesired branch's worktree (gastownhall/bdp#871).
set -e
W=${1:-$HOME/lumen-bdp/trees/bdp/brianna__asdesired}
D=$(dirname "$0")/catalog
mkdir -p "$D"
cp "$W"/specs/generated/callables/*.callables.json "$W"/specs/generated/schema/*.schema.json "$D"/
cp "$W"/specs/src/packages/asdesired/asdesired.lumen.md "$D"/
cp "$HOME"/lumen-bdp/playtest/stage2/audit/printing-only.txt "$D"/
git -C "$W" rev-parse --short HEAD > "$D"/COMMIT
echo "catalog refreshed from $(cat "$D"/COMMIT)"
