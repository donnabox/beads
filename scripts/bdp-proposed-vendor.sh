#!/usr/bin/env bash
# Generate the runtime catalog from the exact BDP source in the Beads pin.
# Usage: bash scripts/bdp-proposed-vendor.sh BDP_CHECKOUT LUMEN_CHECKOUT [--check]
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
pin="$root/third_party/bdp/bdp.pin"
base=$(awk '$1=="commit" {print $2}' "$pin")
core=$(awk '$1=="spec-revision" {print $2}' "$pin")
compiler=71084a64b87b6f2343314ab474ce7e5a000c682a
dir="$root/internal/httpapi/bdpcatalog/proposed"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
src=specs/src/packages/proposed/proposed.lumen.md
git -C "${1:?BDP checkout required}" archive "$base" specs/src/core/core.lumen.md \
  "$src" specs/src/packages/{issue/issue,stdlib/stdlib,memory/memory,ops/ops}.lumen.md \
  specs/generated/schema/{core,issue,stdlib,memory,ops}.schema.json | tar -x -C "$tmp"
cmp "$root/third_party/bdp/spec/$src" "$tmp/$src"
git -C "${2:?Lumen checkout required}" archive "$compiler" python/lumen | tar -x -C "$tmp"
revision=$(shasum -a 256 "$tmp/$src" | cut -d' ' -f1)
python3 - "$revision" "$core" >"$tmp/authorities.json" <<'PY'
import json, sys
authorities = {name: dict(scope="uri", id="urn:beads:proposed:" + name, rev=sys.argv[1])
               for name in ("issue", "stdlib", "memory", "ops")}
authorities["core"] = dict(scope="uri", id="https://github.com/gastownhall/bdp/blob/main/specs/generated/core.md", rev=sys.argv[2])
print(json.dumps(authorities))
PY
# Keep the compiler's filenames and schema identifiers byte-for-byte.
PYTHONPATH="$tmp/python" python3 -B -m lumen.backends.asdesired "$tmp/specs/src" "$tmp/out" \
  --authorities "$tmp/authorities.json" --overlay "$tmp/$src"
cp -f "$tmp"/specs/generated/schema/*.schema.json "$tmp/out/"
(
  cd "$tmp/out"
  echo "commit $base"
  echo "compiler $compiler"
  echo "source $revision $src"
  for file in *.json; do
    printf 'file %s %s %s\n' "$(shasum -a 256 "$file" | cut -d' ' -f1)" "$file" "$file"
  done
) >"$tmp/out/PIN"
case "${3:-}" in
  --check) diff -ru "$dir" "$tmp/out" ;;
  "") mkdir -p "$dir"; cp -f "$tmp"/out/* "$dir/" ;;
  *) exit 2 ;;
esac
