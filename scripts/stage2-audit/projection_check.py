"""Check the CLI that asdesired's hints project against bd's real command tree.

Usage: projection_check.py <tree.golden> <asdesired.callables.json> [<asdesired.lumen.md>]

For every operation with a command, the projected CLI is computed from the generated catalog
by bdp-cli §6.2 (`cli-own-flags`, `cli-positional-rest`): its positionals, and its own flags,
spelled by a `flag` hint or the parameter's dashed name, each `source.file`, and the flags of
the modes that target it. Each of bd's flags on that command is then sorted into one bucket:

  kept      the projection has it (a different short flag is reported), including a filter flag
            a property declares (G2), read from the type `where`'s `filters.from` names
  folded    a filter flag no property declares yet, into `where` (G2), a selector flag into
            `select` (G3), `--by-*` into `groupBy`, `--reverse` into `sort`
  left out  printing-only (G3), a pull, not portable, client only, or open, with the reason
  gap       a second spelling of a parameter, which no hint can say yet
  MISSING   none of these: the projection lost a flag

Projected flags that share one short flag on a command are reported as clashes.

and each projected flag bd lacks is listed as new. With a third argument, the report replaces
the section between the projection markers in that file.
"""

import json
import re
import sys

golden, catalog = sys.argv[1:3]
here = __file__.rsplit("/", 1)[0]

# bd's tree, as draft_signatures.py reads it.
tree, cur = {}, None
for line in open(golden):
    line = line.rstrip("\n")
    if not line or line.startswith("#"):
        continue
    if not line.startswith(" "):
        cur = {"use": "", "flags": {}}
        tree[" ".join(line.split()[1:])] = cur
        continue
    s = line.strip()
    if s.startswith("use: "):
        cur["use"] = s[5:].strip('"')
    m = re.match(r"^flag --([\w-]+)( -\w)?", s)
    if m:
        cur["flags"][m.group(1)] = (m.group(2) or "").strip(" -") or None

# The drafting tables: the one record of why each flag went where it went.
src = open(f"{here}/draft_signatures.py").read()
tables = src[src.index("# ---------------------------------------------------------------- the operations"):
             src.index("def flag_type(t):")]
T = {"re": re, "sys": sys, "__file__": f"{here}/draft_signatures.py"}
exec(tables, T)

LEFT_OUT = {
    "cursor": "a pull: the next page is `pull` on the answer's cursor",
    "watch": "a pull: a live sequence is `pull` on a channel",
    "offset": "not portable: BDP pages by cursor",
    "output-mode": "printing", "json": "printing", "format": "printing", "deps": "printing",
    "parse-only": "client only: bd parses and stops",
    "dry-run": "open: a parameter or a client preview",
}


def dashed(name):
    return re.sub(r"(?<!^)(?=[A-Z])", "-", name).lower()


def legacy_layout(doc):
    """bdp#922 moved per-parameter and per-property CLI hints onto each parameter and property.
    Rebuild the older shape this script reads: `extern.cli.parameters` on an operation and
    `extern.cli.properties` on a type, each a map from name to its hints."""
    for c in doc.get("callables", []):
        cli = c.setdefault("metadata", {}).setdefault("extern", {}).setdefault("cli", {})
        if "parameters" not in cli and isinstance(c.get("parameters"), list):
            cli["parameters"] = {q["name"]: q.get("metadata", {}).get("extern", {}).get("cli", {})
                                 for q in c["parameters"]
                                 if q.get("metadata", {}).get("extern", {}).get("cli")}
    for t in doc.get("types", []):
        cli = t.setdefault("metadata", {}).setdefault("extern", {}).setdefault("cli", {})
        if "properties" not in cli and isinstance(t.get("properties"), list):
            cli["properties"] = {q["name"]: q.get("metadata", {}).get("extern", {}).get("cli", {})
                                 for q in t["properties"]
                                 if q.get("metadata", {}).get("extern", {}).get("cli")}
    return doc


def declared_filters(ref):
    """The filter flags a type's properties declare (G2): `issue/Issue` names issue.callables.json."""
    pkg, typ = ref.split("/", 1)
    path = f"{catalog.rsplit('/', 1)[0]}/{pkg}.callables.json"
    for t in legacy_layout(json.load(open(path))).get("types", []):
        if t["type"] == typ:
            props = t["metadata"].get("extern", {}).get("cli", {}).get("properties", {})
            return {f["flag"]: (f.get("short"), f"{prop} (filter)")
                    for prop, h in props.items() for f in h.get("filters", [])}
    sys.exit(f"no type {ref}")


def projected(c, modes):
    hints = c["metadata"].get("extern", {}).get("cli", {}).get("parameters", {})
    pos, flags = [], {}
    for p in c["parameters"]:
        h = hints.get(p["name"], {})
        if "filters" in h:
            if isinstance(h["filters"], dict) and "from" in h["filters"]:
                flags.update(declared_filters(h["filters"]["from"]))
            continue
        if "source" in h and h["source"].get("file"):
            flags[h["source"]["file"]] = (None, p["name"] + " (from a file)")
        for al in h.get("aliases", []):
            flags[al] = (None, p["name"] + " (alias)")
        if "positional" in h:
            pos.append((h["positional"], p["name"]))
            if "flag" in h:
                flags[h["flag"]] = (h.get("short"), p["name"])
            continue
        if "source" in h and "flag" not in h:
            continue
        flags[h.get("flag", dashed(p["name"]))] = (h.get("short"), p["name"])
    for flag, path in modes.get(c["path"], []):
        flags[flag] = (None, f"mode: {path}")
        # G1: a mode's own parameters are flags of the command too, used with the mode flag.
        mc = by_path[path]
        mh = mc["metadata"].get("extern", {}).get("cli", {}).get("parameters", {})
        for p in mc["parameters"]:
            h = mh.get(p["name"], {})
            if "positional" in h and "flag" not in h:
                continue
            flags.setdefault(h.get("flag", dashed(p["name"])), (h.get("short"), f"{p['name']} (mode: {path})"))
    return [n for _, n in sorted(pos)], flags


def bd_positionals(use):
    """bd's positional words; `<id> [id...]` is one rest positional, as `cli-positional-rest`."""
    out = []
    for w in use.split()[1:]:
        if w.startswith("-") or w.startswith("[--"):
            continue
        name = w.strip("[]<>").replace("...", "")
        if out and out[-1] == name and "..." in w:
            continue
        out.append(name)
    return out


callables = legacy_layout(json.load(open(catalog)))["callables"]
by_path = {c["path"]: c for c in callables}
modes = {}
for c in callables:
    m = c["metadata"].get("extern", {}).get("cli", {}).get("modeOf")
    if m:
        modes.setdefault(m["of"], []).append((m["flag"], c["path"]))

cmd_of_path = {}
def camel(w):
    p = w.split("-")
    return p[0] + "".join(x[:1].upper() + x[1:] for x in p[1:])
# A mode of the generic `create`/`update` is a flag of `bd create`/`bd update`, whose flags are
# checked against the default type's registered operation (TYPE_DISPATCH).
for generic, registered in (("stdlib/create", "issue/create"), ("stdlib/update", "issue/update")):
    modes[registered] = modes.get(registered, []) + modes.get(generic, [])
# Ruled out, not lost: `bd query --all` lifted a default hiding that no longer exists (2026-12-12).
RULED_OUT = {("query", "all")}


for pkg, cmd, kind in T["OPS"]:
    cmd_of_path[pkg + "/" + "/".join(camel(w) for w in cmd.split())] = cmd
# Type-owned writes (asdesired, 2026-12-12): `bd create` and `bd update` with typed flags reach the
# default type's registered operation, so bd's flags are checked against it, not the generic one.
TYPE_DISPATCH = {"issue/create": "create", "issue/update": "update"}
for generic, registered in (("stdlib/create", "issue/create"), ("stdlib/update", "issue/update")):
    cmd_of_path.pop(generic, None)
cmd_of_path.update(TYPE_DISPATCH)

rows, gaps, missing, new, shorts, posdiff, clashes = [], [], [], [], [], [], []
newfilters = {}
tot = {"kept": 0, "folded": 0, "left out": 0, "gap": 0, "MISSING": 0}
for c in callables:
    cli = c["metadata"].get("extern", {}).get("cli", {})
    if "modeOf" in cli or (cli.get("hidden") and c["path"] not in TYPE_DISPATCH) \
            or c["path"] not in cmd_of_path:
        continue
    cmd = cmd_of_path[c["path"]]
    bd = tree[cmd]
    pos, flags = projected(c, modes)
    count = {k: 0 for k in tot}
    for f, bshort in bd["flags"].items():
        if f == "stdin" and any(h.get("source", {}).get("stdin") for h in
                                c["metadata"].get("extern", {}).get("cli", {}).get("parameters", {}).values()):
            b = "kept"
        elif f in flags:
            b = "kept"
            if bshort and flags[f][0] != bshort:
                shorts.append(f"`bd {cmd} --{f}`: bd has `-{bshort}`, the projection "
                              + (f"`-{flags[f][0]}`" if flags[f][0] else "none"))
        elif cmd in T["FILTERED"] and f in T["FILTER_FLAGS"] or f in T["SELECT_FLAGS"] \
                or (cmd == "count" and f.startswith("by-")) or (cmd in ("list", "query") and f == "reverse"):
            b = "folded"
        elif f in T["PRINTING"] or f in LEFT_OUT or (cmd, f) in T["CLIENT"] or (cmd, f) in RULED_OUT \
                or f in T["SKIPFLAGS"].get(cmd, ()) and any(f == m[0] for m in modes.get(c["path"], [])):
            b = "left out" if f not in [m[0] for m in modes.get(c["path"], [])] else "kept"
        elif (cmd, f) in T["ALIASES"] or (cmd, f) in T["FILE_ALIASES"]:
            b = "gap"
            gaps.append(f"`bd {cmd} --{f}`: a second spelling of "
                        f"`{T['ALIASES'].get((cmd, f)) or T['FILE_ALIASES'].get((cmd, f))}`")
        else:
            b = "MISSING"
            missing.append(f"`bd {cmd} --{f}`")
        count[b] += 1
        tot[b] += 1
    for f, (_, p) in flags.items():
        if f not in bd["flags"]:
            if p.endswith(" (filter)"):
                newfilters.setdefault(cmd, []).append(f)
            else:
                new.append(f"`bd {cmd} --{f}` ({p})")
    by_short = {}
    for f, (sh, _) in flags.items():
        if sh:
            by_short.setdefault(sh, []).append(f)
    for sh, fs in sorted(by_short.items()):
        if len(fs) > 1:
            clashes.append(f"`bd {cmd}`: `-{sh}` for " + ", ".join(f"`--{f}`" for f in sorted(fs)))
    bpos = bd_positionals(bd["use"])
    if len(bpos) != len(pos):
        posdiff.append(f"`bd {cmd}`: bd takes {len(bpos)} ({', '.join(bpos) or 'none'}), "
                       f"the projection {len(pos)} ({', '.join(pos) or 'none'})")
    rows.append((c["cli"] if "cli" in c else cmd, count))

L = ["<!-- generated by scripts/stage2-audit/projection_check.py: begin -->", ""]
L.append(f"Checked: {len(rows)} commands, {sum(tot.values())} bd flags. "
         + ", ".join(f"{v} {k}" for k, v in tot.items()) + ".")
L.append("")
L.append("| bd flags | how many |")
L.append("|---|---|")
for k, v in tot.items():
    L.append(f"| {k} | {v} |")
for title, items in (("Missing: a bd flag the projection lost", missing),
                     ("Gaps: a second spelling no hint can say yet", gaps),
                     ("Short flags that clash: one short, two projected flags", clashes),
                     ("Short flags that differ", shorts),
                     ("Positionals that differ", posdiff),
                     ("New: a projected flag bd does not have", new),
                     ("New filter flags: a declared filter (G2) bd does not offer on this command",
                      [f"`bd {c}` ({len(fs)}): " + ", ".join(f"`--{f}`" for f in fs)
                       for c, fs in newfilters.items()])):
    L.append("")
    L.append(f"**{title}** ({len(items)})" + (":" if items else "."))
    if items:
        L.append("")
        L += [f"- {x}" for x in items]
L += ["", "<!-- projection: end -->"]
report = "\n".join(L)
if len(sys.argv) > 3:
    s = open(sys.argv[3]).read()
    b, e = L[0], L[-1]
    if b not in s:
        sys.exit("no projection markers in " + sys.argv[3])
    pre, _, rest = s.partition(b)
    open(sys.argv[3], "w").write(pre + report + rest.partition(e)[2])
print(report)
