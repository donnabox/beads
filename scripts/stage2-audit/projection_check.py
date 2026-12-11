"""Projection check: does each package operation's projected CLI match bd's real one?

Usage: projection_check.py <bdp checkout> <tree.golden> <out .md>

For every callable in specs/generated/callables/*.callables.json that carries a
CLI name, project the command bd would build from it and compare it with the
command bd actually has, as pinned in cmd/bd/testdata/command_tree/tree.golden.

Projection reads hints from both layouts, so it works before and after the
generator move: gastownhall/bdp#841's op-level extern.cli.parameters.<name>,
and gastownhall/bdp#873's per-parameter bag (each parameter's own
metadata.extern.cli). Where both give a hint, the parameter's own bag wins:
- the command path is extern.cli.mount (segments; "/" is the root) plus the
  name's space-separated words;
- a parameter with `positional: n` is the n-th positional argument;
- every other parameter is a flag: extern.cli.flag, else the parameter name in
  kebab case; `short`, `default` and `hidden` as hinted.
Compared: the command exists; positional count; for each flag, present on both
sides, then type, short, default and hidden. Flags the product has and the
projection lacks are the main gap list. Root persistent flags (--json, …) are
global and not compared.
"""

import glob
import json
import os
import re
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import cli_tree  # noqa: E402

bdp, golden, out = sys.argv[1:4]
tree = cli_tree.load(golden)
# bd's printing-only flags (G3): excluded from the gap, but always counted in the report.
PRINTING = set()
if len(sys.argv) > 4:
    PRINTING = {l.strip() for l in open(sys.argv[4]) if l.strip() and not l.startswith("#")}
excluded = set()


def kebab(s):
    return re.sub(r"(?<=[a-z0-9])([A-Z])", r"-\1", s).lower()


def flag_type(t):
    t = t.strip()
    if t == "bool":
        return "bool"
    if t in ("integer", "Priority", "Ordinal"):
        return "int"
    if t.startswith("["):
        return "list"
    return "string"


def product_type(t):
    if t in ("bool",):
        return "bool"
    if t in ("int", "int32", "int64", "uint"):
        return "int"
    if t and ("Slice" in t or "Array" in t):
        return "list"
    return "string"


def hints(c):
    cli = c.get("metadata", {}).get("extern", {}).get("cli", {})
    per = dict(cli.get("parameters", {}))
    for p in c.get("parameters", []):
        own = p.get("metadata", {}).get("extern", {}).get("cli", {})
        if own:
            per.setdefault(p["name"], {}).update(own)
    return cli, per


rows, details = [], []
totals = {"ops": 0, "missing_cmd": 0, "new_group": 0, "exact": 0}
for f in sorted(glob.glob(os.path.join(bdp, "specs/generated/callables/*.callables.json"))):
    pack = json.load(open(f))
    for c in pack["callables"]:
        cli, per = hints(c)
        name = cli.get("name") or c.get("cli")
        if not name:
            continue
        totals["ops"] += 1
        mount = [m for m in cli.get("mount", "/").split("/") if m]
        path = tuple(mount + name.split())
        node = tree.get(path)
        # An alias is an absolute command path the operation also answers to
        # (memory's remember/recall/forget/memories are top-level in bd).
        if node is None:
            for al in cli.get("aliases", []):
                ap = tuple(w for seg in al.split("/") if seg for w in seg.split())
                if ap in tree:
                    path, node = ap, tree[ap]
                    break
        label = f"`{c['path']}` → `bd {' '.join(path)}`"
        if node is None:
            # A command group bd has no root for yet (bd memory, bd ops) is new surface the
            # package declares, not a misplacement; report it apart.
            if path[:1] and (path[0],) not in tree and len(path) > 1:
                totals["new_group"] += 1
                rows.append((c["path"], " ".join(path), "NEW (bd has no `" + path[0] + "` group)", "", "", ""))
            else:
                totals["missing_cmd"] += 1
                rows.append((c["path"], " ".join(path), "NO SUCH COMMAND", "", "", ""))
            continue
        ppos = [p for p in c.get("parameters", []) if "positional" in per.get(p["name"], {})]
        pflags = {}
        for p in c.get("parameters", []):
            h = per.get(p["name"], {})
            if "positional" in h:
                continue
            pflags[h.get("flag", kebab(p["name"]))] = (p, h)
        prod = node["flags"]
        prod_pos = cli_tree.positionals(node["use"])
        issues = []
        if len(ppos) != len(prod_pos):
            issues.append(f"positionals: projected {len(ppos)} ({', '.join(p['name'] for p in ppos) or '—'}), product {len(prod_pos)} ({' '.join(prod_pos) or '—'})")
        matched = 0
        for fl, (p, h) in sorted(pflags.items()):
            if fl not in prod:
                issues.append(f"extra flag --{fl} (parameter `{p['name']}`)")
                continue
            matched += 1
            pf = prod[fl]
            if flag_type(p["type"]) != product_type(pf["type"]):
                issues.append(f"--{fl}: type {p['type']} vs product {pf['type']}")
            if (h.get("short") or None) != (pf["short"] or None):
                issues.append(f"--{fl}: short {h.get('short')} vs product {pf['short']}")
            if "default" in h and str(h["default"]).lower() != str(pf["default"]).lower():
                issues.append(f"--{fl}: default {h['default']!r} vs product {pf['default']!r}")
            if bool(h.get("hidden")) != pf["hidden"]:
                issues.append(f"--{fl}: hidden {bool(h.get('hidden'))} vs product {pf['hidden']}")
        excluded.update((path, fl) for fl in prod if fl not in pflags and fl in PRINTING)
        missing = sorted(fl for fl in prod if fl not in pflags and fl not in PRINTING)
        vis_missing = [fl for fl in missing if not prod[fl]["hidden"]]
        hid_missing = [fl for fl in missing if prod[fl]["hidden"]]
        if not issues and not missing:
            totals["exact"] += 1
        rows.append((c["path"], " ".join(path), f"{matched}/{len(prod)}", len(vis_missing), len(hid_missing), len(issues)))
        if issues or missing:
            d = [f"### {label}\n"]
            if vis_missing:
                d.append(f"- **Product flags the projection lacks ({len(vis_missing)}):** " + ", ".join(f"`--{m}`" for m in vis_missing))
            if hid_missing:
                d.append(f"- **Hidden product flags it lacks ({len(hid_missing)}):** " + ", ".join(f"`--{m}`" for m in hid_missing))
            for i in issues:
                d.append(f"- {i}")
            details.append("\n".join(d) + "\n")

L = ["# Projection check: package operations vs bd's command tree\n",
     f"{totals['ops']} operations carry a CLI name. {totals['exact']} project exactly; "
     f"{totals['new_group']} belong to a command group bd does not have yet (new surface); "
     f"{totals['missing_cmd']} name a command bd does not have.\n",
     f"Printing-only flags excluded from the gap: {len({f for _, f in excluded})} distinct, "
     f"{len(excluded)} command-flag pairs (list: {sys.argv[4] if len(sys.argv) > 4 else 'none given'}).\n",
     "| operation | command | flags matched / product flags | product flags missing | hidden missing | other mismatches |",
     "|---|---|---|---|---|---|"]
for r in rows:
    L.append("| " + " | ".join(f"`{x}`" if i < 2 else str(x) for i, x in enumerate(r)) + " |")
L.append("\n## Details\n")
L.extend(details)
open(out, "w").write("\n".join(L) + "\n")
print(f"{totals['ops']} ops; exact {totals['exact']}; new group {totals['new_group']}; no such command {totals['missing_cmd']}; "
      f"printing-only excluded {len({f for _, f in excluded})} distinct / {len(excluded)} pairs")
