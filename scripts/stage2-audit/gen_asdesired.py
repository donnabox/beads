"""Generate the asdesired.lumen.md skeleton from a replay audit.

Usage: gen_asdesired.py <run dir> <stage2 plan .md> <openapi.v0.yaml> <out .md>

Sections are by CLI command, since each command becomes one operation:
  ## Compound commands  (two or more asbuilt calls in some run)
  ## 1:1 commands       (exactly one asbuilt call)
  ## Operations no command calls
  ## Local commands     (no asbuilt call)
getContext is ignored throughout (Donna, 2026-12-11).
"""

import collections
import json
import os
import re
import sys

run, plan, openapi, out = sys.argv[1:5]
shapes = json.load(open(os.path.join(run, "shapes.json")))
asbuilt = sorted(set(re.findall(r"operationId: (\w+)", open(openapi).read())) - {"getContext"})

# asbuilt op -> successor, from the Stage 2 plan's ledger tables.
succ = {}
for m in re.finditer(r"^\| `(\w+)` \| `([^`]+)` \|", open(plan).read(), re.M):
    succ[m.group(1)] = m.group(2)

RESOLVE, SETTINGS = {"getIssue"}, {"getSetting", "listSettings"}


def calls(s):
    return [op for op, _ in s["calls"] if op != "getContext"]


def pattern(seq):
    if len(seq) < 2:
        return None
    if set(seq) <= RESOLVE:
        return "fan-out"
    pre, last = seq[:-1], seq[-1]
    if last not in RESOLVE | SETTINGS and set(pre) <= RESOLVE | SETTINGS:
        a, b = bool(set(pre) & RESOLVE), bool(set(pre) & SETTINGS)
        return "A+B" if a and b else ("A" if a else "B")
    return "workflow"


by_cmd = collections.defaultdict(list)
for s in shapes:
    if s["cmd"] != "?":
        by_cmd[s["cmd"]].append(s)

called = set()
for ss in by_cmd.values():
    for s in ss:
        called.update(calls(s))

compound, single, local = [], [], []
for cmd in sorted(by_cmd):
    ss = by_cmd[cmd]
    n = max(len(calls(s)) for s in ss)
    (compound if n >= 2 else single if n == 1 else local).append(cmd)


def seq_lines(ss):
    c = collections.Counter()
    for s in ss:
        seq = calls(s)
        t = " → ".join(f"`{o}`" for o in seq) or "(no call)"
        if s["exit"]:
            t += f" (exited {s['exit']})"
        c[t] += 1
    return [f"  - {k}" + (f" ×{v}" if v > 1 else "") for k, v in c.most_common()]


def ops_of(ss):
    seen = []
    for s in ss:
        for o in calls(s):
            if o not in seen:
                seen.append(o)
    return seen


def successors(ops):
    out_ = []
    for o in ops:
        if o in RESOLVE | SETTINGS and len(ops) > 1:
            continue
        out_.append(f"`{succ[o]}`" if o in succ else f"none yet (`{o}`)")
    return ", ".join(dict.fromkeys(out_)) or "—"


L = []
L.append("""# asdesired: the operations bd's commands should call

This is the Stage 2 working file (donnabox/beads#392). It sits beside `asbuilt.lumen.md` and lists every bd command that touches the store, with the asbuilt (v0) operations it calls today. Each command becomes ONE package operation: one command, one round trip.

The list is measured, not hand-written, by `scripts/stage2-audit/` on donnabox/beads#392 (`replay.py`, then `analyze.py`, then `gen_asdesired.py`). Every command shape gc and its packs issue (the served corpus), plus probes for the commands the corpus misses, was replayed over BDP against `bd serve`, and a proxy recorded each call. `getContext` is left out: it opens nearly every command, and its replacement is designed separately (see *Before the first operation*).

> **Todo** — This skeleton carries no declarations yet. A section gains a ` ```lumen! ` draft only where its operation is new or changes; where an existing package operation already fits, the section links to it. Approved drafts move to their package file.

## How to read a section

- **Calls today:** the asbuilt operations the command calls, in order, one line per distinct sequence, with how many runs took it.
- **Pattern:** why a compound command makes more than one call.
  - **A**: it looks each issue up (`getIssue`) and then acts. Ruled (2026-12-11): a package operation takes the id as given and resolves it on the server, so the lookup goes away.
  - **B**: it reads settings (`getSetting`, `listSettings`) and then acts. Ruled (2026-12-11): the server applies its own config, so the read goes away.
  - **A+B**: both, then one action.
  - **fan-out**: it repeats one read per item, which a many-item operation replaces.
  - **workflow**: a real multi-step workflow. It needs its own designed operation.
- **Successor:** the package operation the plan's ledger names for the asbuilt call that does the work. "none yet" means no package operation is declared for it.

## Before the first operation: the operation-signature read

Ruled 2026-12-11:

- **The read is Core `show`.** `GET /sys/packages/<binding>/<name>` returns the `Operation` resource: its signature, its effect markers and its bead metadata. Core already says an Operation is a resource that `show` reads. There is no new operation and no Core change. `bd serve` gains the route, which serves the descriptor that `stdlib/reflect` already builds.
- **bd caches the descriptor.** It reads the descriptor again only when its copy is cold or the service says the operation changed, so a command stays one round trip. The server still validates every call, so a stale copy can only produce a worse error message, never wrong behavior.
- **Over BDP, bd stops calling `getContext`.** Capabilities come from discovery, and the project pin comes from `/sys/capabilities` metadata (gastownhall/bdp#689). `getContext` stays in asbuilt for v0.
- **Help text and CLI hints live where Core declares them** (gastownhall/bdp#873, ruled 2026-12-11; this replaces the D3.a bootstrap):
  - every operation, type, channel, parameter and record property has a declared `about`. There is no copy in `metadata.about`;
  - each parameter has its own `metadata` bag, which carries tool hints only: `metadata.extern.cli` = `{ "positional", "flag", "short", "default", "hidden", "source" }`. `default` keeps the parameter's own JSON type;
  - a record property has the same `about` and `metadata` bag, which carries G2's `filters`;
  - the return clause has `Signature.returns` = `{ about?, metadata? }`;
  - the operation-level `extern.cli` keeps `mount`, `name`, `aliases`, `hidden` and G1's `modeOf`; the type-level one carries G3's `selectors`;
  - a server serves `about` and the bags verbatim and never interprets `extern`;
  - CLI short help is the first sentence of `about`, derived by the client. The catalog's `summary` is dropped.
""")

L.append(f"## Compound commands\n\n{len(compound)} commands make two or more asbuilt calls in at least one run.\n")
for cmd in compound:
    ss = by_cmd[cmd]
    pats = collections.Counter(pattern(calls(s)) for s in ss if pattern(calls(s)))
    ops = ops_of(ss)
    L.append(f"### `bd {cmd}`\n")
    L.append(f"- **Asbuilt ops called:** {', '.join(f'`{o}`' for o in ops)}")
    L.append(f"- **Pattern:** {', '.join(f'{p} ×{n}' if n > 1 else p for p, n in pats.most_common())}")
    L.append(f"- **Successor:** {successors(ops)}")
    L.append("- **Calls today:**")
    L.extend(seq_lines(ss))
    L.append("")

L.append(f"## 1:1 commands\n\n{len(single)} commands make exactly one asbuilt call.\n")
L.append("| command | asbuilt op | successor | runs |")
L.append("|---|---|---|---|")
for cmd in single:
    ss = by_cmd[cmd]
    ops = ops_of(ss)
    note = "" if not any(s["exit"] for s in ss) else " (a run exited nonzero; its sequence may be cut short)"
    L.append(f"| `bd {cmd}` | {', '.join(f'`{o}`' for o in ops)} | {successors(ops)} | {len(ss)}{note} |")
L.append("")

uncalled = [o for o in asbuilt if o not in called]
L.append(f"## Operations no command calls\n\n{len(uncalled)} asbuilt operations were called by no command in the replay. "
         "Some have no CLI caller (only `bd serve` uses them); for others, no probe reached them.\n")
L.append("| asbuilt op | successor |")
L.append("|---|---|")
for o in uncalled:
    L.append(f"| `{o}` | {('`' + succ[o] + '`') if o in succ else 'none yet'} |")
L.append("")

L.append(f"## Local commands\n\n{len(local)} commands made no asbuilt call in the replay: they work locally, or refused before calling.\n")
L.append(", ".join(f"`bd {c}`" for c in local) + "\n")

BEGIN, END = "<!-- generated by scripts/stage2-audit/gen_asdesired.py: begin -->", "<!-- generated: end -->"
gen = "\n".join(L).rstrip() + "\n"
# The head (title, how to read, the signature-read rulings) is generated whole on the
# first run. After that only the measured sections between the markers are rewritten;
# everything outside them is hand-written and kept.
head, _, rest = gen.partition("## Compound commands")
body = BEGIN + "\n\n## Compound commands" + rest + "\n" + END + "\n"
if os.path.exists(out) and BEGIN in open(out).read():
    cur = open(out).read()
    pre, _, tail = cur.partition(BEGIN)
    _, _, post = tail.partition(END + "\n")
    open(out, "w").write(pre + body + post)
else:
    open(out, "w").write(head + body)
print(f"compound {len(compound)}, 1:1 {len(single)}, uncalled ops {len(uncalled)}, local {len(local)}")
