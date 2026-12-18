#!/usr/bin/env bash
# Build the isolated five-operation Core profile from the pinned Set 1 build, without changing
# the released BDP pin. Requires BDP node_modules (Ajv) and the Python 3.11
# environment from the pinned BDP scripts/set1/README.md.
# bash scripts/bdp-core-writes-vendor.sh BDP_CHECKOUT [--check]
set -euo pipefail
base=3cba332cfb16603cc965bd49fcd5eb4846c8948c
tooling=57f0fbefa703bc54e99109b379be9ee2859a0dbf
manifest=ffe88c925bb27c6fea20246383f27ad609c5f91cc6bb3601a130467fcef00679
bdp=$(cd "${1:?BDP checkout required}" && pwd)
dir=$(cd "$(dirname "$0")/.." && pwd)/internal/httpapi/bdpcatalog/core
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
git -C "$bdp" archive "$tooling" | tar -x -C "$tmp"
ln -s "$bdp/node_modules" "$tmp/node_modules"
(
  cd "$tmp"
  python3.11 -B scripts/set1/build.py generated
  printf '%s  generated/manifest.json\n' "$manifest" | shasum -a 256 -c -
  mkdir out
  python3.11 -B -c 'import json,yaml; print(json.dumps(yaml.safe_load(open("generated/core.yaml"))))' >generated/core.json
  cp specs/generated/schema/issue.schema.json out/
  node - "$base" <<'JS'
const assert = require('node:assert/strict');
const fs = require('node:fs');
const Ajv = require('ajv/dist/2020.js');
const rev = process.argv[2];
const schema = require('./generated/set1.schema.json');
const defs = schema.$defs;
const ops = require('./generated/operations.json');
const core = require('./generated/core.json');
const packageAuthority = core.authority;
assert.equal(packageAuthority.rev, rev);
schema.$id = 'urn:beads:core';
assert.deepEqual(defs['model.integer'], {type:'integer', multipleOf:1});
// The Go validator already enforces integer. Keep the original inline schemas.
const local = {};
for (const [name, value] of Object.entries(defs)) {
  if (name.startsWith('stdlib.') || name.includes('__stdlib.')) continue;
  local[name] = name === 'model.integer' ? {type:'integer'} : value;
  // Issue bodies and the Go provider reference Model and Core by local name.
  const match = /^(?:core|model)\.(\w+)$/.exec(name);
  if (match) {
    assert(!Object.hasOwn(local, match[1]), name);
    local[match[1]] = {$ref:'#/$defs/' + name};
  }
}
function typeName(p) {
  if (p.anyOf) return p.anyOf.map(typeName).join(' | ');
  if (p.type === 'array') return '[' + typeName(p.items) + ']';
  const name = p.type.replace(/^model\./, '');
  if (!p.arguments) return name;
  const args = p.arguments.map(typeName);
  // Generic sidecar types use their erased spelling. Arguments themselves
  // are validated with the exact specialized Args_* schema below.
  const specialization = 'core.' + name + '__' + args.join('__');
  if (Object.hasOwn(local, specialization) && !Object.hasOwn(local, name)) {
    local[name] = {$ref:'#/$defs/' + specialization};
  }
  return name + '<' + args.join(',') + '>';
}
// Descriptors include scope:'uri', so assert URI disjointness. Timestamp
// formats occur in the embedded payload schemas only, validated at call time.
const ajv = new Ajv({strict:false, formats:{'date-time':true, duration:true}});
ajv.addFormat('uri', text => URL.canParse(text));
ajv.addSchema(schema);
const validate = name => ajv.compile({$ref:schema.$id + '#/$defs/' + name});
const resource = validate('core.Resource');
const operation = validate('model.Operation');

// Every inline schema is self-contained, including recursive Filter nodes.
// Preserve the compiler's specialized Edit<Metadata> and unpinned constraints.
function shape(root) {
  const closure = Object.create(null);
  function walk(node) {
    if (!node || typeof node !== 'object') return;
    if (node.$ref) {
      const match = /^#\/\$defs\/([\w.]+)$/.exec(node.$ref);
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
const authority = require('./generated/manifest.json').authorities.model;
assert.deepEqual(authority, {scope:'uri', id:'https://pkg.gastownhall.dev/model', rev});
const members = [];
const types = {};
for (const name of ['create','update','delete','show','list']) {
  const path = 'core/' + name;
  const op = ops[path];
  assert.equal(op.transport, name === 'show' ? 'GET' : 'Call');
  assert.deepEqual(op.responseFormat, ['json']);
  const args = defs[op.arguments.split('/').pop()];
  const decl = core.operations[name];
  assert.equal(op.memberName, name);
  assert.deepEqual(op.packageAuthority, packageAuthority);
  assert.equal(args.additionalProperties, false);
  assert(!Object.hasOwn(args.properties, 'scope'));
  local['Args_' + name] = args;
  const parameters = Object.entries(decl.parameters).map(([key, value]) => {
    const p = {name:key, required:!value.optional};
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
  const safe = decl.safe === true;
  assert.equal(safe, name === 'show' || name === 'list');
  const body = {memberName:name, packageAuthority, safe, signature, responseFormat:op.responseFormat};
  if (!safe) body.atomic = true;
  if (name === 'list' || name === 'update' || name === 'delete') {
    const key = 'core.' + name + '.limits';
    assert.equal(op.limits, '#/$defs/' + key);
    const limits = validate(key);
    body.limitsFor = '0.2.3';
    // Unversioned Beads supports state preconditions but no revision guard.
    body.limits = name === 'list' ? {maxLimit:1000} : {ifRevision:false};
    assert(limits(body.limits), ajv.errorsText(limits.errors));
  } else {
    assert.equal(op.limits, undefined);
  }
  const member = {id:{id:'sys/packages/' + path, rev}, type:'Operation', storageClass:'intrinsic',
    authority, body, metadata:{extern:{cli:{name}}}};
  assert(operation(body), ajv.errorsText(operation.errors));
  assert(resource(member), ajv.errorsText(resource.errors));
  members.push(member);
  types[path] = {
    parameters:Object.fromEntries(Object.entries(decl.parameters).map(([k,v]) => [k,typeName(v)])),
    returns:typeName(decl.success)
  };
}
fs.writeFileSync('out/core.schema.json', JSON.stringify({...schema,$defs:local}, null, 2) + '\n');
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
