"""Write asdesired's command map: CLI name | asbuilt | asdesired | today's package.

Usage: command_map.py <asdesired.lumen.md> <callables dir of bdp main>

Rows are asdesired's operations, in file order. The asbuilt column comes from the
measured sections of the same file (the replay); in a multi-call command the
lookups that rules A and B remove (getIssue, getSetting, listSettings) are left
out. Today's package operation is matched by CLI path, then by a short table of
renames. The map is rewritten between its markers on every run.
"""
import glob, json, re, sys

md, calldir = sys.argv[1:3]
s = open(md).read()
LOOKUPS = {"getIssue", "getSetting", "listSettings"}

# command -> asbuilt ops, from the generated sections
gen = s[s.index("## Compound commands"):]
asb = {}
for m in re.finditer(r"### `bd ([^`]+)`\n\n- \*\*Asbuilt ops called:\*\* (.*)", gen):
    asb[m.group(1)] = re.findall(r"`(\w+)`", m.group(2))
for m in re.finditer(r"^\| `bd ([^`]+)` \| ([^|]*) \|", gen, re.M):
    asb[m.group(1)] = re.findall(r"`(\w+)`", m.group(2))
for c, ops in asb.items():
    work = [o for o in ops if o not in LOOKUPS]
    if work and c != "show":
        asb[c] = work
# asbuilt ops no command called, by the asdesired operation that takes them over
# Keyed by asdesired path (Donna 2026-12-11: the path names the operation).
UNCALLED = {"issue/mol/advance": ["advanceMolecule"], "stdlib/createGraph": ["applyBatch", "batchCreateIssues"],
            "issue/claim": ["claimIssue"], "stdlib/metadata/compareAndSet": ["compareAndSetMetadata"],
            "issue/dep/count": ["countDependencyEdges"], "issue/readyCount": ["countReadyWork"],
            "ops/ping": ["health"], "stdlib/events/tail": ["listEvents", "watchEvents"], "issue/unclaim": ["releaseIssue"]}

# today's package operations by absolute CLI path
today = {}
for f in glob.glob(calldir + "/*.callables.json"):
    if f.endswith("/asdesired.callables.json"):
        continue
    for c in json.load(open(f))["callables"]:
        cli = c.get("metadata", {}).get("extern", {}).get("cli", {})
        n = cli.get("name") or c.get("cli")
        if not n:
            continue
        mount = " ".join(x for x in cli.get("mount", "/").split("/") if x)
        today.setdefault((mount + " " + n).strip(), []).append(c["path"])
        for al in cli.get("aliases", []):
            p = " ".join(x for x in al.split("/") if x)
            today.setdefault(p if al.startswith("/") else (mount + " " + p).strip(), []).append(c["path"])
RENAMED = {"issue/ready": ["issue/ready", "issue/claim-next"], "issue/readyCount": ["issue/ready-count"],
           "issue/blocked": ["issue/blocked", "issue/blocking-annotations"], "issue/claim": ["issue/claim"],
           "issue/mol/advance": ["issue/advance"], "issue/dep/count": ["issue/dep/count"],
           "stdlib/metadata/compareAndSet": ["issue/metadata/compare-and-set"], "stdlib/batch": ["stdlib/batch"],
           "issue/findDuplicates": ["stdlib/similar"], "issue/recomputeBlocked": ["ops/recompute"],
           "issue/status": ["issue/stats"], "issue/purge": ["issue/sweepIssues"], "stdlib/delete": ["stdlib/deleteMany"],
           "stdlib/show": ["stdlib/showMany"], "ops/ping": ["ops/health"]}
paths = {p for ps in today.values() for p in ps}

def flatten(fence):
    """Undo the module nesting: each operation's path is its module stack plus its
    name (Donna, 2026-12-11), written back as a bdp.path line, and each line loses
    its module indentation, so the parsing below sees flat declarations."""
    out, stack = [], []
    for line in fence.split("\n"):
        m = re.match(r"^\s*module (\w+) \{$", line)
        if m:
            stack.append(m.group(1))
            continue
        if re.match(r"^\s*\}$", line) and stack:
            stack.pop()
            continue
        line = line[2 * len(stack):] if line.startswith(" " * 2 * len(stack)) else line
        op = re.match(r"^(readonly )?operation ([\w.]+)\(", line)
        if op and (stack or "." in op.group(2)):
            # A dotted name is the module blocks it names (donnabox/lumen#63).
            *dotted, name = op.group(2).split(".")
            out.append("---bdp.path: " + "/".join(stack + dotted + [name]))
            line = line.replace(op.group(2) + "(", name + "(", 1)
        out.append(line)
    return "\n".join(out)


rows = []
TYPED = {"issue/create": "create", "issue/update": "update"}
GENERIC_TYPED = {"stdlib/create": "create", "stdlib/update": "update"}
for f in map(flatten, re.findall(r"```lumen!\n(.*?)```", s, re.S)):
    for blk in re.split(r"\n(?=---: )", f):
        m = re.search(r"operation (\w+)\(", blk)
        if not m:
            continue
        op = m.group(1)
        path = re.search(r"---bdp.path: (\S+)", blk).group(1)
        # The command is the path's words lowered to CLI words (addWaiter -> add-waiter).
        hidden = re.search(r"^---extern.cli.(hidden: true|modeOf)", blk, re.M)
        words = [re.sub(r"(?<=[a-z0-9])([A-Z])", r"-\1", w).lower() for w in path.split("/")[1:]]
        n = re.search(r'---extern.cli.name: "([^"]+)"', blk) or (None if hidden else [None, " ".join(words)])
        mode = re.search(r'---extern.cli.modeOf: \{ of: "([^"]+)", flag: "([^"]+)"', blk)
        als = re.findall(r'"([^"]+)"', (re.search(r"^---extern.cli.aliases: \[([^\]]*)\]", blk, re.M) or [None, ""])[1])
        # Aliases are absolute command paths since bdp#885 (`/dep/rm`); show them as bd words.
        als = [" ".join(w for w in x.split("/") if w) for x in als]
        # Type-owned writes (2026-12-12): bd's typed `create`/`update` reach the default type's
        # registered operation; the generic one is `create <type>` for a type with none.
        if path in TYPED:
            cmd = TYPED[path]
            cli = "`create` (default type; `create <issue type>`)" if cmd == "create" else "`update` (default type's flags)"
        elif path in GENERIC_TYPED:
            cmd, cli = None, ("`create <type>`" if GENERIC_TYPED[path] == "create" else "`update` (generic flags only)") + (" (" + ", ".join(f"`{a}`" for a in als) + ")" if als else "")
        elif n:
            cmd = n[1]
            cli = f"`{cmd}`" + (" (" + ", ".join(f"`{a}`" for a in als) + ")" if als else "")
        elif mode:
            base = mode.group(1).split("/")[-1]
            cmd, cli = base, f"`{base} --{mode.group(2)}`"
        else:
            cmd, cli = None, "(hidden)"
        ab = list(asb.get(cmd, [])) if (n or path in TYPED) and path not in GENERIC_TYPED else []
        for a in als:
            a = a if " " in a or not cmd or " " not in cmd else a
            ab += [o for o in asb.get(a, []) if o not in ab]
        ab += [o for o in UNCALLED.get(path, []) if o not in ab]
        # bd create calls applyBatch only for --graph, which is createGraph's row.
        if path == "issue/create":
            ab = [o for o in ab if o != "applyBatch"]
        if any(o not in LOOKUPS for o in ab) and cmd != "show":
            ab = [o for o in ab if o not in LOOKUPS]
        td = RENAMED.get(path) or (today.get(cmd, []) if n or path in TYPED else []) or ([path] if path in paths else [])
        rows.append((cli, ", ".join(f"`{o}`" for o in ab) or "—", f"`{path}`", ", ".join(f"`{t}`" for t in td) or "—"))

ORDER = ["stdlib", "issue", "memory", "ops"]
# by package, then by command, hidden last
rows.sort(key=lambda r: (ORDER.index(r[2].strip("`").split("/")[0]), r[0] == "(hidden)", r[0]))
L = ["| CLI name | asbuilt name(s) | asdesired path | today's package name |", "|---|---|---|---|"]
L += ["| " + " | ".join(r) + " |" for r in rows]
BEGIN, END = "<!-- generated by scripts/stage2-audit/command_map.py: begin -->", "<!-- command map: end -->"
block = BEGIN + "\n\n" + "\n".join(L) + "\n\n" + END
if BEGIN in s:
    pre, _, rest = s.partition(BEGIN)
    s = pre + block + rest.partition(END)[2]
else:
    sys.exit("no command-map markers in " + md)
open(md, "w").write(s)
print(len(rows), "rows;", sum(1 for r in rows if r[1] == "—"), "with no asbuilt op;", sum(1 for r in rows if r[3] == "—"), "with no package op today")
