"""Draft every asdesired operation's signature from bd's pinned command tree.

Usage: draft_signatures.py <tree.golden> <out .md>

The naming rules (Donna, 2026-12-11): the package prefix qualifies, so an
operation is named by its path's last segment; and identifiers are camelCase,
lowering to the CLI word by splitting before each capital (addWaiter ->
add-waiter). Every package mounts at the root, so a path IS its bd command:
issue/gate/addWaiter is `bd gate add-waiter`. No operation declares
extern.cli.name; aliases and modes are the only CLI names written down.

A signature is drafted, then hand rules are applied:
- positionals come from the command's `use` line, flags from its flag list;
- printing-only flags (G3) and the root's flags are left out;
- on a read over a set, the filter flags fold into one `where` (G2);
- the flags that change what comes back fold into one `select` (G3);
- `--cursor` and `--watch` are pulls, `--offset` is not portable: left out;
- the return type is set by hand per operation (RETURNS).
Each generated parameter keeps bd's own help line as its about text.
"""

import re
import sys

golden, out = sys.argv[1:3]

# ---------------------------------------------------------------- the tree
tree = {}
cur = None
for line in open(golden):
    line = line.rstrip("\n")
    if not line or line.startswith("#"):
        continue
    if not line.startswith(" "):
        cur = {"use": "", "short": "", "flags": [], "aliases": []}
        tree[tuple(line.split()[1:])] = cur
        continue
    s = line.strip()
    m = re.match(r'^(use|short|aliases): (.*)$', s)
    if m:
        k, v = m.groups()
        if k == "aliases":
            cur[k] = re.findall(r'[\w-]+', v)
        else:
            cur[k] = v.strip('"')
        continue
    m = re.match(r'^flag --([\w-]+)( -\w)?(.*)$', s)
    if m:
        name, short, rest = m.groups()
        f = {"name": name, "short": short.strip(" -") if short else None}
        f["type"] = (re.search(r'type=(\S+)', rest) or [None, "string"])[1]
        d = re.search(r'default="((?:[^"\\]|\\.)*)"', rest)
        f["default"] = d.group(1) if d else ""
        f["hidden"] = bool(re.search(r'\shidden\s', rest + " "))
        u = re.search(r'usage="(.*)"?$', rest)
        f["usage"] = u.group(1).rstrip('"') if u else ""
        cur["flags"].append(f)


def camel(w):
    p = w.split("-")
    return p[0] + "".join(x[:1].upper() + x[1:] for x in p[1:])


def first_sentence(t):
    """bd's help line up to its first sentence end outside brackets: a `.` or `;` followed by
    a space or the end, not inside `(...)` and not in an abbreviation such as `e.g.`."""
    t = t.replace('\\"', "'").replace('"', "'").strip()
    depth, end = 0, len(t)
    for k, ch in enumerate(t):
        if ch in "([{":
            depth += 1
        elif ch in ")]}":
            depth = max(0, depth - 1)
        elif ch in ".;" and depth == 0 and (k + 1 == len(t) or t[k + 1] == " "):
            if re.search(r"\b(e\.g|i\.e|etc|vs)$", t[:k]):
                continue
            end = k
            break
    t = t[:end].rstrip(".;")
    return t[:1].upper() + t[1:] if t else t


# ---------------------------------------------------------------- the operations
# (package, bd command, kind) where kind is "read" or "write". Order = file order.
OPS = [
    # stdlib: the four reads, the five fine-tuned, then the rest
    ("stdlib", "show", "read"), ("stdlib", "list", "read"), ("stdlib", "query", "read"), ("stdlib", "count", "read"),
    ("stdlib", "create", "write"), ("stdlib", "update", "write"), ("stdlib", "delete", "write"),
    ("stdlib", "search", "read"), ("stdlib", "stale", "read"), ("stdlib", "duplicates", "read"),
    ("stdlib", "find-duplicates", "read"), ("stdlib", "lint", "read"), ("stdlib", "graph", "read"),
    ("stdlib", "history", "read"), ("stdlib", "versions", "read"), ("stdlib", "types", "read"),
    ("stdlib", "comment", "write"), ("stdlib", "comments", "read"),
    ("stdlib", "label add", "write"), ("stdlib", "label remove", "write"), ("stdlib", "label list", "read"),
    ("stdlib", "label list-all", "read"), ("stdlib", "tag", "write"), ("stdlib", "edit", "write"),
    ("stdlib", "link", "write"), ("stdlib", "dep relate", "write"), ("stdlib", "dep unrelate", "write"),
    ("stdlib", "children", "read"), ("stdlib", "orphans", "read"),
    ("stdlib", "kv get", "read"), ("stdlib", "kv set", "write"), ("stdlib", "kv clear", "write"), ("stdlib", "kv list", "read"),
    ("stdlib", "export", "read"), ("stdlib", "import", "write"), ("stdlib", "batch", "write"),
    ("stdlib", "events tail", "read"), ("stdlib", "events export", "read"),
    # issue
    ("issue", "ready", "read"), ("issue", "blocked", "read"), ("issue", "status", "read"),
    ("issue", "close", "write"), ("issue", "reopen", "write"), ("issue", "assign", "write"),
    ("issue", "priority", "write"), ("issue", "q", "write"), ("issue", "note", "write"),
    ("issue", "defer", "write"), ("issue", "undefer", "write"), ("issue", "unclaim", "write"),
    ("issue", "heartbeat", "write"), ("issue", "reclaim", "write"), ("issue", "promote", "write"),
    ("issue", "set-state", "write"), ("issue", "state", "read"), ("issue", "purge", "write"),
    ("issue", "epic status", "read"),
    ("issue", "dep add", "write"), ("issue", "dep remove", "write"), ("issue", "dep list", "read"),
    ("issue", "dep tree", "read"), ("issue", "dep cycles", "read"),
    ("issue", "gate create", "write"), ("issue", "gate list", "read"), ("issue", "gate check", "write"),
    ("issue", "gate add-waiter", "write"),
    ("issue", "mol burn", "write"), ("issue", "mol current", "read"), ("issue", "mol distill", "write"),
    ("issue", "mol progress", "read"), ("issue", "mol squash", "write"),
    # memory
    ("memory", "remember", "write"), ("memory", "forget", "write"), ("memory", "memories", "read"),
    ("memory", "recall", "read"), ("memory", "prime", "read"),
    # ops
    ("ops", "ping", "read"), ("ops", "recompute-blocked", "write"),
    ("ops", "config list", "read"), ("ops", "config get", "read"), ("ops", "config set", "write"),
    ("ops", "config unset", "write"),
]

# The hidden operations and the modes: no command of their own, so named by hand.
HAND = [
    ("issue", "issue/claim", "write", "Claim an issue for the caller: `bd update --claim`.",
     '---extern.cli.modeOf: { of: "stdlib/update", flag: "claim" }',
     ["---: The issue to claim.\n    ref: ref<Issue>"], "rep<Issue>"),
    ("issue", "issue/readyCount", "read", "How many issues are ready.", "---extern.cli.hidden: true",
     ["---: Which issues to consider.\n    where?: QueryExpr"], "integer"),
    ("issue", "issue/dep/count", "read", "How many dependency edges match.", "---extern.cli.hidden: true",
     ["---: Which edges to count.\n    where?: QueryExpr"], "integer"),
    ("issue", "issue/mol/advance", "write", "Advance a molecule to its next step. No bd command calls it today.",
     "---extern.cli.hidden: true", ["---: The molecule.\n    ref: ref<Issue>"], "rep<Issue>"),
    ("stdlib", "stdlib/metadata/compareAndSet", "write",
     "Set a metadata value only if it still holds the expected one. No bd command calls it today.",
     "---extern.cli.hidden: true",
     ["---: The resource.\n    ref: ref<any>", "---: The metadata key.\n    key: string",
      "---: The value it must hold now; absent means it must be unset.\n    expected?: any",
      "---: The value to set.\n    value: any"], "rep<any>"),
    ("stdlib", "stdlib/relationships", "read", "The relationships around resources.", "---extern.cli.hidden: true",
     ["---: The resources.\n    refs: [ ref<any> ]", "---: Which relationships.\n    where?: QueryExpr"],
     "[ Relationship ]"),
    ("stdlib", "stdlib/createGraph", "write",
     "Create resources and the relationships between them as one act: `bd create --graph`. Owned by the batch design.",
     '---extern.cli.modeOf: { of: "stdlib/create", flag: "graph" }',
     ["---: The plan: nodes and edges, joined by plan-local keys.\n    ---extern.cli.source: { file: \"graph\" }\n    plan: GraphPlan"],
     "GraphResult"),
]

# Where an operation's issue-ness shows in its refs.
REFTYPE = {"stdlib": "ref<any>", "issue": "ref<Issue>", "memory": "ref<Memory>", "ops": "ref<any>"}

# Flags that filter a set fold into one `where` (G2) on these operations.
FILTERED = {"list", "count", "search", "stale", "ready", "blocked", "children", "orphans", "duplicates",
            "lint", "export", "gate list", "dep list", "status", "epic status", "mol current", "reclaim",
            "purge", "memories", "find-duplicates"}
FILTER_FLAGS = {
    "status", "state", "type", "assignee", "priority", "title", "title-contains", "desc-contains",
    "notes-contains", "external-contains", "external-ref", "spec", "mol-type", "wisp-type",
    "priority-min", "priority-max", "created-after", "created-before", "updated-after", "updated-before",
    "closed-after", "closed-before", "defer-after", "defer-before", "due-after", "due-before",
    "no-assignee", "empty-description", "deferred", "pinned", "no-pinned", "exclude-type",
    "exclude-status", "exclude-label", "label", "label-any", "no-labels", "label-pattern", "label-regex",
    "parent", "filter-parent", "no-parent", "metadata-field", "has-metadata-key", "where", "overdue",
    "ready", "all", "include-gates", "include-infra", "include-templates", "include-ephemeral",
    "include-all-types", "unassigned", "mine",
}
# Flags that change what comes back fold into one `select` (G3).
SELECT_FLAGS = {"brief", "include-comments", "include-dependents", "skip-labels", "no-relationships",
                "no-inbound", "no-outbound", "refs", "children", "thread", "head", "comments-tail", "brief-deps"}
# Never parameters: pulls, not portable, printing-only, or the root's own.
DROP = {"cursor", "watch", "offset", "output-mode", "json", "parse-only", "format", "deps", "dry-run"}
PRINTING = {l.strip() for l in open(__file__.rsplit("/", 1)[0] + "/printing-only.txt")
            if l.strip() and not l.startswith("#")}

RETURNS = {
    "show": "ShowResult", "list": "ResourcePage", "query": "ResourcePage", "count": "ResourceCount",
    "create": "rep<any>", "update": "[ rep<any> ]", "delete": "DeleteResult",
    "search": "ResourcePage", "stale": "ResourcePage", "duplicates": "[ DuplicateGroup ]",
    "find-duplicates": "[ SimilarPair ]", "lint": "[ LintFinding ]", "graph": "Graph",
    "history": "ResourcePage", "versions": "ResourcePage", "types": "[ TypeSummary ]",
    "comment": "rep<Comment>", "comments": "[ rep<Comment> ]",
    "label add": "[ LabelChange ]", "label remove": "[ LabelChange ]", "label list": "[ string ]",
    "label list-all": "[ LabelCount ]", "tag": "LabelChange", "edit": "rep<any>",
    "link": "Relationship", "dep relate": "Relationship", "dep unrelate": "Relationship",
    "children": "ResourcePage", "orphans": "ResourcePage",
    "kv get": "string", "kv set": "KvEntry", "kv clear": "KvEntry", "kv list": "[ KvEntry ]",
    "export": "ExportStream", "import": "ImportAck", "batch": "[ BatchResult ]",
    "events tail": "ChangePage", "events export": "ChangePage",
    "ready": "ResourcePage", "blocked": "[ BlockedIssue ]", "status": "IssueStatus",
    "close": "[ rep<Issue> ]", "reopen": "[ rep<Issue> ]", "assign": "rep<Issue>", "priority": "rep<Issue>",
    "q": "rep<Issue>", "note": "rep<Issue>", "defer": "[ rep<Issue> ]", "undefer": "[ rep<Issue> ]",
    "unclaim": "[ rep<Issue> ]", "heartbeat": "rep<Issue>", "reclaim": "[ rep<Issue> ]",
    "promote": "rep<Issue>", "set-state": "StateChange", "state": "string", "purge": "PurgeResult",
    "epic status": "[ EpicProgress ]",
    "dep add": "Dependency", "dep remove": "Dependency", "dep list": "[ Dependency ]",
    "dep tree": "DependencyTree", "dep cycles": "[ [ ref<Issue> ] ]",
    "gate create": "rep<Issue>", "gate list": "ResourcePage", "gate check": "[ GateCheck ]",
    "gate add-waiter": "rep<Issue>",
    "mol burn": "DeleteResult", "mol current": "MoleculeProgress", "mol distill": "rep<Formula>",
    "mol progress": "MoleculeProgress", "mol squash": "rep<Issue>",
    "remember": "rep<Memory>", "forget": "DeleteResult", "memories": "[ rep<Memory> ]",
    "recall": "rep<Memory>", "prime": "Prime",
    "ping": "Health", "recompute-blocked": "RecomputeResult",
    "config list": "[ Setting ]", "config get": "Setting", "config set": "Setting", "config unset": "Setting",
}
# Positional placeholders that name resources.
IDWORDS = {"id", "issue-id", "molecule-id", "gate-id", "parent-id", "epic-id", "wisp-id", "id1", "id2",
           "depends-on-id", "key"}
POSNAME = {"id1": "a", "id2": "b", "depends-on-id": "to", "issue-id": "ref", "id": "ref",
           "molecule-id": "ref", "gate-id": "gate", "parent-id": "parent", "epic-id": "epic", "wisp-id": "ref",
           "formula-name": "formula", "label[,label...]": "labels", "dimension>=<value": "assignment",
           "file|-": "data", "text...": "text", "title...": "title", "expression": "q"}
# Hand corrections to the drafted positionals.
POS_OVERRIDE = {
    "dep add": ["---: The issue that depends.\n    from: ref<Issue>", "---: The issue it depends on.\n    to: ref<Issue>"],
    "dep remove": ["---: The issue that depends.\n    from: ref<Issue>", "---: The issue it depended on.\n    to: ref<Issue>"],
    "link": ["---: One end.\n    from: ref<any>", "---: The other end.\n    to: ref<any>"],
    "set-state": ["---: The issue.\n    ref: ref<Issue>", "---: `<dimension>=<value>`.\n    assignment: string"],
    "remember": ["---: What to remember.\n    text: string"],
    "forget": ["---: The memory's key.\n    key: string"],
    "recall": ["---: The memory's key.\n    key: string"],
    "kv get": ["---: The key.\n    key: string"], "kv clear": ["---: The key.\n    key: string"],
    "kv set": ["---: The key.\n    key: string", "---: The value.\n    value: string"],
    "config get": ["---: The setting's key.\n    key: string"], "config unset": ["---: The setting's key.\n    key: string"],
    "config set": ["---: The setting's key.\n    key: string", "---: The value.\n    value: string"],
    "query": ["---: The expression, in the query language, as typed. The service parses it.\n    q: string"],
    "search": ["---: The text to find in a title, or the start of an id.\n    text?: string"],
    "label add": ["---: The resources.\n    refs: [ ref<any> ]", "---: The labels, comma-separated.\n    labels: [ string ]"],
    "label remove": ["---: The resources.\n    refs: [ ref<any> ]", "---: The labels, comma-separated.\n    labels: [ string ]"],
    "note": ["---: The issue.\n    ref: ref<Issue>", "---: The text to append to its notes.\n    text: string"],
    "comment": ["---: The resource to comment on.\n    target: ref<any>",
                "---: The comment text.\n    ---extern.cli.source: { file: \"file\", stdin: true }\n    body: text"],
    "import": ["---: The export stream. bd reads it from the file, or `-` for stdin.\n    ---extern.cli.source: { stdin: true }\n    data: text"],
    "batch": ["---: The writes. bd parses its line script into them.\n    ---extern.cli.source: { file: \"file\", stdin: true }\n    items: [ BatchItem ]"],
    "delete": ["---: The ids, from the positional arguments.\n    refs: [ ref<any> ]"],
    "priority": ["---: The issue.\n    ---extern.cli.positional: 0\n    ref: ref<Issue>", "---: The new priority, 0 (highest) to 4.\n    ---extern.cli.positional: 1\n    priority: integer"],
    "assign": ["---: The issue.\n    ---extern.cli.positional: 0\n    ref: ref<Issue>", "---: Who to assign it to; empty clears it.\n    ---extern.cli.positional: 1\n    assignee: string"],
    "show": ["---: The ids, from the positional arguments and each `--id`.\n    ---extern.cli.flag: id\n    refs?: [ ref<any> ]"],
}
# Flags consumed by a positional or override, so not drafted again.
# A flag a mode operation takes over (modeOf) is not also a parameter of its target.
SKIPFLAGS = {"create": {"graph"}, "update": {"claim"}, "comment": {"file", "stdin"}, "comments add": {"file"}, "batch": {"file"}, "show": {"id"},
             "import": {"input", "i"}}
EXTRA = {
    "show": ["---: Show the caller's current issue instead: in progress and assigned to them, else hooked to them.\n    current?: bool",
             "---: Read each resource as it was at this revision.\n    asOf?: string"],
    "list": ["---: Sort keys, primary first.\n    sort?: [ SortKey ]", "---: The most resources in the reply.\n    ---extern.cli.short: n\n    ---extern.cli.default: 50\n    limit?: integer"],
    "query": ["---: Sort keys, primary first.\n    sort?: [ SortKey ]", "---: The most resources in the reply.\n    ---extern.cli.short: n\n    ---extern.cli.default: 50\n    limit?: integer"],
    "count": ["---: Group the count by the value at this field (`--by-*`).\n    groupBy?: FieldPath"],
}
ALIAS_OF_GROUP = {"comment": ["comments add"]}


def flag_type(t):
    return {"bool": "bool", "int": "integer", "int32": "integer", "int64": "integer", "uint": "integer",
            "stringSlice": "[ string ]", "stringArray": "[ string ]", "duration": "string"}.get(t, "string")


def positionals(cmd, use, pkg):
    words = use.split()[1:]
    out = []
    for i, w in enumerate(words):
        if w.startswith("-") or w.startswith("[--"):
            continue
        opt = w.startswith("[")
        rest = w.rstrip("]").endswith("...")
        core = w.strip("[]<>").replace("...", "")
        if core in IDWORDS or core.endswith("id"):
            name = POSNAME.get(core, "ref")
            typ = REFTYPE[pkg]
            if rest:
                name, typ = "refs", f"[ {typ} ]"
        else:
            name = camel(POSNAME.get(core, core).replace("|", "-").replace("[", "").replace("]", ""))
            typ = "string"
        out.append(f"---: {core}.\n    ---extern.cli.positional: {len(out)}\n    {name}{'?' if opt else ''}: {typ}")
    return out


def param(f):
    lines = [f"---: {first_sentence(f['usage']) or f['name']}."]
    if f["short"]:
        lines.append(f"---extern.cli.short: {f['short']}")
    d = f["default"]
    if d not in ("", "false", "0", "[]") and f["type"] != "bool":
        lines.append(f"---extern.cli.default: {d if f['type'].startswith('int') else repr(d).replace(chr(39), chr(34))}")
    if f["hidden"]:
        lines.append("---extern.cli.hidden: true")
    lines.append(f"{camel(f['name'])}?: {flag_type(f['type'])}")
    return "\n    ".join(lines)


def operation(pkg, cmd, kind):
    node = tree[tuple(cmd.split())]
    path = pkg + "/" + "/".join(camel(w) for w in cmd.split())
    name = path.rsplit("/", 1)[1]
    head = [f"---: {first_sentence(node['short'])}."]
    als = [a for a in node["aliases"]] + ALIAS_OF_GROUP.get(cmd, [])
    if als:
        parent = cmd.split()[:-1]
        full = [" ".join(parent + [a]) if a not in ALIAS_OF_GROUP.get(cmd, []) else a for a in als]
        head.append("---extern.cli.aliases: [ " + ", ".join(f'"{a}"' for a in full) + " ]")
    params = ["---: Where to look.\n    scope: Scope"] if kind == "read" and pkg == "stdlib" else []
    if cmd in POS_OVERRIDE:
        # A hand-set positional gets its index here, unless it is read from a file or stdin.
        i = 0
        for x in POS_OVERRIDE[cmd]:
            if "positional:" not in x and "source:" not in x:
                head_, _, rest_ = x.partition("\n    ")
                x = f"{head_}\n    ---extern.cli.positional: {i}\n    {rest_}"
                i += 1
            params.append(x)
    else:
        params += positionals(cmd, node["use"], pkg)
    params += EXTRA.get(cmd, [])
    flt = sel = False
    for f in node["flags"]:
        n = f["name"]
        taken = {re.search(r"^    (\w+)\??:", x, re.M).group(1) for x in EXTRA.get(cmd, [])}
        if n in DROP or n in SKIPFLAGS.get(cmd, ()) or n in PRINTING or camel(n) in taken:
            continue
        if cmd == "count" and n.startswith("by-"):
            continue
        if cmd in FILTERED and n in FILTER_FLAGS:
            flt = True
            continue
        if n in SELECT_FLAGS:
            sel = True
            continue
        if cmd in ("list", "query") and n in ("sort", "reverse", "limit"):
            continue
        if cmd == "query" and n == "all":
            params.append("---: Include closed resources even when the expression does not test status or close time.\n    ---extern.cli.short: a\n    all?: bool")
            continue
        params.append(param(f))
    if flt:
        params.insert(1 if params and params[0].endswith("scope: Scope") else 0,
                      "---: Which resources. bd builds it from the filter flags (G2) and the type's default hiding.\n"
                      "    ---extern.cli.filters: { from: \"issue/Issue\" }\n    where?: QueryExpr")
    if sel or cmd in ("show", "list", "query"):
        params.append("---: Projects each resource. The selector flags and the text selector send it (G3).\n    select?: selector")
    kw = "readonly operation" if kind == "read" else "operation"
    body = ",\n\n    ".join(params)
    sig = f"{kw} {name}(\n    {body}\n  )" if params else f"{kw} {name}()"
    return path, "\n".join(head) + f"\n{sig}\n  -> {RETURNS[cmd]}"


def hand(pkg, path, kind, about, hint, params, ret):
    name = path.rsplit("/", 1)[1]
    kw = "readonly operation" if kind == "read" else "operation"
    body = ",\n\n    ".join(params)
    return path, f"---: {about}\n{hint}\n{kw} {name}(\n    {body}\n  )\n  -> {ret}"


by_pkg = {"stdlib": [], "issue": [], "memory": [], "ops": []}
for pkg, cmd, kind in OPS:
    by_pkg[pkg].append(operation(pkg, cmd, kind))
for h in HAND:
    by_pkg[h[0]].append(hand(*h))

INTRO = {
    "stdlib": "Generic operations: nothing in them needs to know what an issue is.",
    "issue": "Operations that need issue meaning: status and close, readiness, claims, blocking, gates, molecules, dependencies.",
    "memory": "Memories. bd's commands for them are top-level (`bd remember`), so the package mounts at the root like the others.",
    "ops": "Service operations: health, settings, maintenance.",
}
def indent(text, n):
    return "\n".join((" " * n + x) if x else x for x in text.split("\n"))


def module_block(name, ops, depth=0):
    """One module per path folder (Donna, 2026-12-11): the path is derived from the
    nesting, so no operation carries bdp.path. Operations first, then child modules
    in order of first appearance."""
    here = [d for p, d in ops if p.count("/") == depth + 1]
    kids = {}
    for p, d in ops:
        if p.count("/") > depth + 1:
            kids.setdefault(p.split("/")[depth + 1], []).append((p, d))
    parts = [indent(d, 2) for d in here]
    parts += [indent(module_block(k, v, depth + 1), 2) for k, v in kids.items()]
    return f"module {name} {{\n" + "\n\n".join(parts) + "\n}"


def yaml_safe(text):
    """An about line is a YAML attribute value: quote it when plain YAML would
    misread it (a `: ` inside, or a leading backtick or other indicator)."""
    def q(m):
        v = m.group(2)
        if ": " in v or " #" in v or v[:1] in "`@&*!|>%'\"[]{},?-":
            v = '"' + v.replace("\\", "\\\\").replace('"', '\\"') + '"'
        return m.group(1) + v
    return re.sub(r"^(\s*---: )(.*)$", q, text, flags=re.M)


L = []
n = 0
for pkg in ("stdlib", "issue", "memory", "ops"):
    L.append(f"### `{pkg}`\n\n{INTRO[pkg]}\n\n```lumen!")
    L.append(yaml_safe(module_block(pkg, by_pkg[pkg])))
    L.append("```\n")
    n += len(by_pkg[pkg])
BEGIN, END = "<!-- generated by scripts/stage2-audit/draft_signatures.py: begin -->", "<!-- signatures: end -->"
block = BEGIN + "\n\n" + "\n".join(L) + END
s = open(out).read()
if BEGIN not in s:
    sys.exit("no signature markers in " + out)
pre, _, rest = s.partition(BEGIN)
open(out, "w").write(pre + block + rest.partition(END)[2])
print(n, "operations drafted")
