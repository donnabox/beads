"""Turn a replay's call log into the Stage 2 audit tables.

Usage: analyze.py <run dir> <tree.golden> <openapi.v0.yaml>

Reads calls.jsonl and results.json from the run dir; writes audit.md there.
Only a shape's own run step counts (not seed or setup). A command's first
getContext is reported apart as the handshake. A shape is:
  local     no call;
  single    exactly one call;
  COMPOUND  two or more calls (Donna's rule: one command, one round trip).
A command is COMPOUND if any of its shapes is.
"""

import collections
import json
import os
import re
import sys

sys.path.insert(0, os.path.dirname(__file__))
import cli_tree  # noqa: E402

run, golden, openapi = sys.argv[1:4]
tree = cli_tree.load(golden)
asbuilt = sorted(set(re.findall(r"operationId: (\w+)", open(openapi).read())))
CALL = re.compile(r"^/v-bdp/sys/packages/asbuilt/([^/]+)/-/call")

results = {r["id"]: r for r in json.load(open(os.path.join(run, "results.json")))}
reqs = collections.defaultdict(list)
for line in open(os.path.join(run, "calls.jsonl")):
    r = json.loads(line)
    if r["step"] == "run":
        reqs[r["label"]].append(r)


ROOTFLAGS = tree[()]["persistent"]
ALIAS = {}
for path, node in tree.items():
    for al in node["aliases"]:
        ALIAS[path[:-1] + (al,)] = path


def command_of(args):
    args = list(args)
    while args and args[0].startswith("--"):
        f = ROOTFLAGS.get(args[0][2:].split("=")[0])
        args = args[2:] if f and f["type"] != "bool" and "=" not in args[0] else args[1:]
    best = ()
    for n in range(1, len(args) + 1):
        key = tuple(args[:n])
        key = ALIAS.get(key, key)
        if key in tree:
            best = key
    return " ".join(best) or "?"


shapes = []
for sid, res in results.items():
    calls, other, handshake = [], [], False
    for i, r in enumerate(reqs.get(sid, [])):
        m = CALL.match(r["path"])
        if m:
            op = m.group(1)
            if op == "getContext" and not calls and command_of(res["args"]) != "context":
                handshake = True
                continue
            calls.append((op, r["status"]))
        else:
            other.append((r["method"] + " " + r["path"].split("?")[0], r["status"]))
    n = len(calls)
    shapes.append({"id": sid, "cmd": command_of(res["args"]), "args": res["args"], "exit": res["exit"],
                   "calls": calls, "other": other, "handshake": handshake,
                   "class": "local" if n == 0 else ("single" if n == 1 else "COMPOUND")})

by_cmd = collections.defaultdict(list)
for s in shapes:
    by_cmd[s["cmd"]].append(s)

op_cmds = collections.defaultdict(set)
for s in shapes:
    for op, st in s["calls"]:
        op_cmds[op].add(s["cmd"])


def seqtxt(s):
    t = " → ".join(op + (f" ({st})" if st >= 400 else "") for op, st in s["calls"]) or "(no call)"
    if s["other"]:
        t += " · also " + ", ".join(sorted({o for o, _ in s["other"]}))
    if s["exit"]:
        t += f" · exit {s['exit']}"
    return t


out = []
cls_count = collections.Counter()
rows = []
for cmd in sorted(by_cmd):
    ss = by_cmd[cmd]
    cls = "COMPOUND" if any(s["class"] == "COMPOUND" for s in ss) else (
        "single" if any(s["class"] == "single" for s in ss) else "local")
    cls_count[cls] += 1
    ops = sorted({op for s in ss for op, _ in s["calls"]})
    maxn = max(len(s["calls"]) for s in ss)
    seqs = collections.Counter(seqtxt(s) for s in ss)
    rows.append((cls, cmd, len(ss), maxn, ops, seqs))

out.append("# Stage 2 audit: bd command → asbuilt calls\n")
out.append(f"Evidence: {len(shapes)} shapes ({sum(1 for s in shapes if s['id'].startswith(('gc-', 'mc-')))} from the served corpus, "
           f"the rest audit probes) replayed over BDP against bd serve; every request recorded by a proxy.\n")
hs = sum(1 for s in shapes if s["handshake"])
out.append(f"**Handshake:** {hs} of {len(shapes)} shape runs open with an asbuilt `getContext` call before the command's own calls. It is counted apart below.\n")
out.append(f"**Commands:** {len(by_cmd)}: {cls_count['COMPOUND']} COMPOUND, {cls_count['single']} single, {cls_count['local']} local.\n")
for want in ("COMPOUND", "single", "local"):
    out.append(f"\n## {want}\n")
    out.append("| command | shapes | most calls | asbuilt ops used | call sequences (shape count) |")
    out.append("|---|---|---|---|---|")
    for cls, cmd, n, maxn, ops, seqs in rows:
        if cls != want:
            continue
        st = "<br>".join(f"{k} ×{v}" if v > 1 else k for k, v in seqs.most_common())
        out.append(f"| `bd {cmd}` | {n} | {maxn} | {', '.join(ops) or '—'} | {st} |")

out.append("\n## asbuilt operations → the commands that call them\n")
out.append("| asbuilt op | called by |")
out.append("|---|---|")
for op in asbuilt:
    out.append(f"| `{op}` | {', '.join('`bd ' + c + '`' for c in sorted(op_cmds.get(op, ()))) or '**no command in this run**'} |")

open(os.path.join(run, "audit.md"), "w").write("\n".join(out) + "\n")
json.dump(shapes, open(os.path.join(run, "shapes.json"), "w"), indent=1)
print(f"{len(by_cmd)} commands: {dict(cls_count)}; uncalled ops: {[o for o in asbuilt if o not in op_cmds]}")
