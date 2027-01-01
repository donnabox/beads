"""Render the two pinned packages for the local opt-in workspace.

Run python3 render_catalog.py PATH_TO_BDP using a checkout of
gastownhall/bdp at 55ee8243499dbd1008488333eda929a7bad5044d.
All inputs are checked against the pinned combined manifest.
This renderer is specific to those declarations and this service's limits.
"""
import yaml
import hashlib, json, pathlib, re, sys
root = pathlib.Path(sys.argv[1])
P = root / 'specs/generated/combined'
out = pathlib.Path(__file__).with_name('catalog.json')

def check(path, expected):
    raw = path.read_bytes()
    if hashlib.sha256(raw).hexdigest() != expected:
        raise ValueError(str(path))
    return raw.decode()
manifest = json.loads(check(P / 'manifest.json', '7bc488d0c084f4b3658027e5c4de85beb14881f9ba12f62b915a809e38359909'))

def locked(name):
    return check(P / name, manifest['sha256'][name])
d = json.loads(locked('set1.schema.json'))['$defs']
ops = json.loads(locked('operations.json'))

def compact(x):
    return json.dumps(x, separators=(',', ':'))

def native(v, owner):
    def lower(d):
        return native(d, owner)
    if 'const' in v:
        return dict(kind='literal', value=v['const'])
    if 'properties' in v:
        result = dict(kind='record', properties=[
            field(k, decl, owner) for k, decl in v['properties'].items()])
        if 'additionalProperties' in v:
            result['additionalProperties'] = lower(v['additionalProperties'])
        return result
    if 'anyOf' in v:
        return dict(kind='union', options=list(map(lower, v['anyOf'])))
    t = v['type']
    if t in ('string', 'bool', 'integer', 'number'):
        return dict(kind='scalar', of=t)
    if t == 'null':
        return dict(kind='literal', value=None)
    if t in ('array', 'sequence', 'stream'):
        return dict(kind=t, element=lower(v['items']))
    if t == 'rep':
        return dict(kind=t, body=lower(v['arguments'][0]))
    if t in ('ref', 'any'):
        assert t == 'any' or v['arguments'] == [{'type':'any'}]
        return dict(kind=t)
    if t.startswith('model.'):
        owner, t = model, t[6:]
    node = dict(kind='type-ref', id=dict(authority=owner, memberName=t))
    if 'arguments' in v:
        node['arguments'] = list(map(lower, v['arguments']))
    return node

def field(k, decl, owner, parameter=False):
    f = dict(name=k, required=not decl.get('optional',False), type=native(decl, owner))
    for key in ('access', 'default'):
        if key in decl:
            f[key] = decl[key]
    meta = decl.get('$metadata', {})
    if 'description' in meta:
        f['about'] = meta['description']
    if parameter and 'extern.cli' in meta:
        f['metadata'] = {'extern.cli': meta['extern.cli']}
    return f

def effective(n, name):
    decl = sources[n]['beadTypes'][name]
    props = {}
    if 'refines' in decl:
        parent = decl['refines']
        pn, _, key = parent.rpartition('.')
        props.update(effective(pn or n, key))
    for key, field_decl in decl['properties'].items():
        # GraphType narrows Type.bodySchema in its original position.
        if key in props:
            assert (name, key) == ('GraphType','bodySchema')
        props[key] = field_decl
    return props

sources = {n: yaml.safe_load(locked(n+'.yaml')) for n in ('model','core')}
auth = ops['core/list']['packageAuthority']
model = auth.removesuffix('core') + 'model'
items = []
limits = {'list': dict(maxResultSize=1000, conditions=['compare'], sort=True, selector=True), 'update': dict(ifRevision=True, ifAbsent=False, precondition=False), 'delete': dict(ifRevision=True, ifAffected=False, precondition=False)}

def placement(binding, name, metadata, seen):
    if 'bdp.cli.paths' in metadata:
        raise ValueError('reserved placement')
    words = (binding, name)
    if words in seen or any((not re.fullmatch('[a-z][a-z0-9-]*', w) for w in words)):
        raise ValueError('invalid or colliding command')
    seen.add(words)
    return dict(metadata, **{'bdp.cli.paths': [dict(words=list(words), outside=False)]})
seen = set()
for k, v in ops.items():
    if not k.startswith('core/'):
        continue
    name = v['memberName']
    op = sources['core']['operations'][name]
    params = [field(k, t, auth, True) for k,t in op['parameters'].items()]
    result = native(op['success'], auth)
    body = dict(packageAuthority=auth, memberName=name, signature=dict(parameters=params, success=result), safe=name in ['show', 'list', 'types', 'operations', 'changes', 'revisions', 'export'], atomic=name not in ['changes', 'invoke'])
    body['about'] = op['about']
    if body['safe']:
        body['idempotent'] = True
    if name in limits:
        body.update(limitsFor='0.2.3', limits=limits[name])
    metadata = placement('core', name, {'bdp.path': k, **op.get('$metadata', {})}, seen)
    items.append(dict(metadata=metadata, id=dict(id='sys/packages/' + k), type='Operation', authority=model, storageClass='intrinsic', body=body))

def digest(s):
    return hashlib.sha256(s.encode()).hexdigest()

def seal(r):
    r['id']['rev'] = digest(json.dumps(r, ensure_ascii=False, sort_keys=True, separators=(',', ':')))
    return r['id']

def intrinsic(id, t, b):
    r = dict(id=dict(id=id), type=t, authority=model, storageClass='intrinsic', body=b)
    if t in ("Package", "PackageDefinition"): r.pop("storageClass")
    items.append(r)
    return seal(r)
pkgs = {}
for n, a, parts in [('model', model, ['model', 'values', 'expressions', 'distribution']), ('core', auth, ['core', 'wire'])]:
    y = locked(n + '.yaml')
    assert y.startswith(f'package: {n}\nversion: 0.2.3\nauthority: {a}\n')
    doc = '---\n' + y + '---\n'
    for part in parts:
        path = f'specs/src/packages/{n}/{part}.lumen.md'
        text = check(root / path, manifest['sources'][path])
        if part != n:
            doc += '\n'
        doc += text.split('\n---\n', 1)[1]
    ref = intrinsic('sys/definitions/' + digest(doc), 'PackageDefinition', dict(packageAuthority=a, document=doc))
    members = {}
    graph = y.split('\nbeadTypes:\n')[1].split('\nbeadSchemas:')[0]
    decl = dict(re.findall('^  (\\w+):\\n((?:    .*\\n)+)', graph, re.M))
    assert len(decl) == (9 if n == 'model' else 1)
    for name, src in decl.items():
        key = 'sys/packages/' + n + '/' + name
        supers = []
        while (m := re.search('^    refines: (?:model\\.)?(\\w+)', src, re.M)):
            parent = m[1]
            supers.append(dict(authority=model, memberName=parent))
            src = decl.get(parent, '')
        body = dict(packageAuthority=a, memberName=name, definition=ref, supertypes=supers, bodySchema=native(dict(properties=effective(n, name)), a))
        if supers:
            body['refines'] = dict(kind='type-ref', id=supers[0])
        if '    abstract: true' in decl[name]:
            body['abstract'] = True
        intrinsic(key, 'BeadType', body)
        members[name] = dict(id=key)
    if n == 'core':
        for r in items:
            if r['type'] == 'Operation':
                r['body']['definition'] = ref
                seal(r)
                members[r['body']['memberName']] = dict(id=r['id']['id'])
        assert set(members) == set(decl) | set(re.findall('^  (\\w+):$', y.split('\noperations:\n')[1], re.M))
    pkgs[n] = intrinsic('sys/packages/' + n, 'Package', dict(name=n, version='0.2.3', packageAuthority=a, definition=ref, members=members, imports=dict(pkgs)))
assert len(items) == 26
out.write_text(compact(items) + '\n')
