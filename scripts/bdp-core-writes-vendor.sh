#!/usr/bin/env bash
# Build the isolated five-operation Core profile from the pinned draft, without changing
# the released BDP pin. Requires an installed BDP checkout for Ajv.
# bash scripts/bdp-core-writes-vendor.sh BDP_CHECKOUT [--check]
set -euo pipefail
base=0f52b3a482fbf9c87f0ef95a4354c559725b0f12
manifest=37f4ffc8bc69a35bf56836df1042c03ce85713e87d41f2a46570e59ce5b191d1
bdp=$(cd "${1:?BDP checkout required}" && pwd)
dir=$(cd "$(dirname "$0")/.." && pwd)/internal/httpapi/bdpcatalog/core
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
git -C "$bdp" archive "$base" | tar -x -C "$tmp"
ln -s "$bdp/node_modules" "$tmp/node_modules"
(
  cd "$tmp"
  node docs/design/basis/check.cjs
  node specs/src/packages/package/check-writes.cjs --downstream --emit generated
  printf '%s  generated/manifest.json\n' "$manifest" | shasum -a 256 -c -
  mkdir out
  cp generated/split.schema.json out/core.schema.json
  cp specs/generated/schema/issue.schema.json out/
  node - "$base" <<'JS'
const assert = require('node:assert/strict');
const fs = require('node:fs');
const Ajv = require('ajv/dist/2020.js');
const rev = process.argv[2];
const schema = require('./out/core.schema.json');
const defs = schema.$defs;
const ops = require('./generated/operations.json');
const {packageAuthority} = require('./generated/manifest.json');
// Descriptors include scope:'uri', so assert URI disjointness. Timestamp
// formats occur in the embedded payload schemas only, validated at call time.
const ajv = new Ajv({strict:false, formats:{'date-time':true, duration:true}});
ajv.addFormat('uri', text => URL.canParse(text));
ajv.addSchema(schema);
const validate = name => ajv.compile({$ref:schema.$id + '#/$defs/' + name});
const resource = validate('Resource');
const operation = validate('Operation');

// Every inline schema is self-contained, including recursive Filter nodes.
// Preserve the compiler's specialized Edit<Metadata> and unpinned constraints.
function shape(root) {
  const closure = Object.create(null);
  function walk(node) {
    if (!node || typeof node !== 'object') return;
    if (node.$ref) {
      const match = /^#\/\$defs\/(\w+)$/.exec(node.$ref);
      assert(match && Object.hasOwn(defs, match[1]), node.$ref);
      const key = match[1];
      if (!Object.hasOwn(closure, key)) {
        closure[key] = defs[key];
        walk(defs[key]);
      }
    }
    Object.values(node).forEach(walk);
  }
  walk(root);
  const standalone = Object.keys(closure).length ? {...root, $defs:closure} : root;
  ajv.compile(standalone);
  return {kind:'json-type', jsonSchema:{kind:'inline', text:JSON.stringify(standalone)}};
}
const authority = {scope:'uri', id:'urn:beads:rc6:package', rev};
const members = [];
const types = {};
for (const name of ['create','update','delete','show','list']) {
  const path = 'core/' + name;
  const op = ops[path];
  assert.equal(op.transport, name === 'show' ? 'GET' : 'Call');
  assert.deepEqual(op.responseFormat, ['json']);
  const args = defs[op.arguments.split('/').pop()];
  const parameters = op.parameters.map(p => {
    assert(Object.hasOwn(args.properties, p.name));
    assert.equal(p.required, (args.required ?? []).includes(p.name));
    const param = {name:p.name, required:p.required, type:shape(args.properties[p.name])};
    // The Core integration notes require explicit preview absent force.
    // This is a CLI hint only. The wire default remains false.
    if (name === 'delete' && p.name === 'dryRun') {
      param.metadata = {extern:{cli:{default:true}}};
    }
    return param;
  });
  assert.equal(parameters.length, Object.keys(args.properties).length);
  const signature = {parameters, success:shape({$ref:op.success})};
  if (name === 'create') signature.creates = true;
  const safe = name === 'show' || name === 'list';
  const body = {memberName:name, packageAuthority, safe, signature, responseFormat:op.responseFormat};
  if (!safe) body.atomic = true;
  if (name === 'list') {
    assert.equal(op.limits, '#/$defs/ListLimits');
    const limits = validate('ListLimits');
    body.limitsFor = '0.2.3';
    body.limits = {maxLimit:1000};
    assert(limits(body.limits), ajv.errorsText(limits.errors));
  } else {
    assert.equal(op.limits, undefined);
  }
  const member = {id:{id:'sys/packages/' + path, rev}, type:'package/Operation', storageClass:'intrinsic',
    authority, body, metadata:{extern:{cli:{name}}}};
  assert(operation(body), ajv.errorsText(operation.errors));
  assert(resource(member), ajv.errorsText(resource.errors));
  members.push(member);
  types[path] = {parameters:Object.fromEntries(op.parameters.map(p => [p.name,p.type])), returns:op.returns};
}
for (const [file, data] of Object.entries({members,types})) {
  fs.writeFileSync('out/' + file + '.json', JSON.stringify(data, null, 2) + '\n');
}
JS
  cd out
  {
    echo "commit $base"
    echo "manifest $manifest"
    for file in *.json; do
      printf 'file %s %s %s\n' "$(shasum -a 256 "$file" | cut -d' ' -f1)" "$file" "$file"
    done
  } >PIN
)
case "${2:-}" in
  --check) diff -ru "$dir" "$tmp/out" ;;
  "") mkdir -p "$dir"; cp -f "$tmp"/out/* "$dir/" ;;
  *) exit 2 ;;
esac
