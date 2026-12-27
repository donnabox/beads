"""Render the two pinned packages for the local opt-in workspace.

Run python3 render_catalog.py PATH_TO_BDP using a checkout of
gastownhall/bdp at f9dc15d225461f46b4ef4541e45037a500ef97cb.
All inputs are checked against the pinned combined manifest.
This renderer is specific to those declarations and this service's limits.
"""
import hashlib, json, pathlib, re, sys
root = pathlib.Path(sys.argv[1])
P = root / 'specs/generated/combined'
out = pathlib.Path(__file__).with_name('catalog.json')

def check(path, expected):
    raw = path.read_bytes()
    if hashlib.sha256(raw).hexdigest() != expected:
        raise ValueError(str(path))
    return raw.decode()
manifest = json.loads(check(P / 'manifest.json', '9ce698ea57428172cb49aa380dd808f33a99519890a9ba0bc73d11ed46718847'))

def locked(name):
    return check(P / name, manifest['sha256'][name])
d = json.loads(locked('set1.schema.json'))['$defs']
ops = json.loads(locked('operations.json'))

def compact(x):
    return json.dumps(x, separators=(',', ':'))

def typ(v):
    defs = {}

    def visit(x):
        for k in re.findall('"\\$ref":"#/\\$defs/([^"]+)"', compact(x)):
            if k not in defs:
                defs[k] = d[k]
                visit(d[k])
    visit(v)
    return dict(kind='json-type', jsonSchema=dict(kind='inline', text=compact(dict(v, **{'$defs': defs}))))
auth = ops['core/list']['packageAuthority']
model = auth.removesuffix('core') + 'model'
items = []
limits = {'list': dict(maxLimit=1000, conditions=['compare'], sort=True, selector=True), 'update': dict(ifRevision=True, ifAbsent=False, precondition=False), 'delete': dict(ifRevision=True, ifAffected=False, precondition=False)}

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
    a = d['core.' + name + '.arguments']
    params = []
    for n, t in a['properties'].items():
        p = dict(name=n, required=n in a.get('required', []), type=typ(t))
        if n == 'records':
            p['type'] = dict(kind='sequence', element=typ(t['items']))
        if n == 'target' and name != 'invoke':
            p['metadata'] = {'extern.cli': dict(positional=0, flag='target')}
        if n in ['select', 'ifRevision', 'includeSystem']:
            p['metadata'] = {'extern.cli': dict(flag={'select': 'select', 'ifRevision': 'if-revision', 'includeSystem': 'include-system'}[n])}
        if n == 'includeSystem':
            p['default'] = False
            p['about'] = 'Include visible system resources alongside ordinary resources.'
        if n == 'dryRun' and name == 'delete':
            p['metadata'] = {'extern.cli': {'default': True}}
        params.append(p)
    result = typ(d[v.get('responseItem', v['success']).split('/')[-1]])
    if 'responseItem' in v:
        result = dict(kind='stream' if name == 'changes' else 'sequence', element=result)
    body = dict(packageAuthority=auth, memberName=name, signature=dict(parameters=params, success=result), safe=name in ['show', 'list', 'types', 'operations', 'changes', 'revisions', 'export'], atomic=name not in ['changes', 'invoke'])
    if body['safe']:
        body['idempotent'] = True
    if name in limits:
        body.update(limitsFor='0.2.3', limits=limits[name])
    metadata = placement('core', name, {'bdp.path': k}, seen)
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
        body = dict(packageAuthority=a, memberName=name, definition=ref, supertypes=supers, bodySchema=typ(d[n + '.' + name]))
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
