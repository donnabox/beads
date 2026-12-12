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
    ("stdlib", "search", "read"), ("stdlib", "stale", "read"), ("issue", "duplicates", "write"),
    ("issue", "find-duplicates", "read"), ("stdlib", "lint", "read"), ("stdlib", "graph", "read"),
    ("stdlib", "history", "read"), ("stdlib", "versions", "read"), ("stdlib", "types", "read"),
    ("stdlib", "comment", "write"), ("stdlib", "comments", "read"),
    ("stdlib", "label add", "write"), ("stdlib", "label remove", "write"), ("stdlib", "label list", "read"),
    ("stdlib", "label list-all", "read"), ("stdlib", "tag", "write"), ("issue", "edit", "write"),
    ("stdlib", "link", "write"), ("stdlib", "dep relate", "write"), ("stdlib", "dep unrelate", "write"),
    ("stdlib", "children", "read"), ("stdlib", "orphans", "write"),
    ("stdlib", "kv get", "read"), ("stdlib", "kv set", "write"), ("stdlib", "kv clear", "write"), ("stdlib", "kv list", "read"),
    ("stdlib", "export", "read"), ("stdlib", "import", "write"), ("stdlib", "batch", "write"),
    ("stdlib", "events tail", "read"), ("stdlib", "events export", "read"),
    # issue
    ("issue", "ready", "write"), ("issue", "blocked", "read"), ("issue", "status", "read"),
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
    ("ops", "ping", "read"), ("issue", "recompute-blocked", "write"),
    ("ops", "config list", "read"), ("ops", "config get", "read"), ("ops", "config set", "write"),
    ("ops", "config unset", "write"),
]

# The hidden operations and the modes: no command of their own, so named by hand.
HAND = [
    ("issue", "issue/claim", "write", "Claim an issue for the caller: `bd update --claim`.",
     '---extern.cli.modeOf: { of: "stdlib/update", flag: "claim" }',
     ["---: The issue to claim.\n    ---extern.cli.positional: 0\n    ref: ref<Issue>",
      "---: The claim's lease expires this long from now, instead of after the default lease length.\n    ttl?: Duration"],
     "rep<Issue>"),
    ("issue", "issue/readyCount", "read", "How many issues are ready.", "---extern.cli.hidden: true",
     ["---: Which issues to consider.\n    where?: QueryExpr"], "integer"),
    ("issue", "issue/dep/count", "read", "How many dependency edges match.", "---extern.cli.hidden: true",
     ["---: Which edges to count.\n    where?: QueryExpr"], "integer"),
    ("issue", "issue/mol/advance", "write", "Advance a molecule to its next step. No bd command calls it today.",
     "---extern.cli.hidden: true", ["---: The molecule.\n    ref: ref<Molecule>"], "rep<Molecule>"),
    ("stdlib", "stdlib/metadata/compareAndSet", "write",
     "Set a metadata value only if it still holds the expected one. No bd command calls it today.",
     "---extern.cli.hidden: true",
     ["---: The resource.\n    ref: ref<any>", "---: The metadata key.\n    key: string",
      "---: The value it must hold now; absent means it must be unset.\n    expected?: any",
      "---: The value to set.\n    value: any"], "rep<any>"),
    ("stdlib", "stdlib/relationships", "read", "The relationships around resources.", "---extern.cli.hidden: true",
     ["---: The resources.\n    refs: [ ref<any> ]", "---: Which relationships.\n    where?: QueryExpr"],
     "[ GraphEdge ]"),
    ("stdlib", "stdlib/createGraph", "write",
     "Create resources and the relationships between them as one act: `bd create --graph`. Owned by the batch design.",
     '---extern.cli.modeOf: { of: "stdlib/create", flag: "graph" }',
     ["---: The plan: nodes and edges, joined by plan-local keys.\n    ---extern.cli.source: { file: \"graph\" }\n    plan: GraphPlan"],
     "GraphResult"),
]

# Where an operation's issue-ness shows in its refs.
REFTYPE = {"stdlib": "ref<any>", "issue": "ref<Issue>", "memory": "ref<Memory>", "ops": "ref<any>"}
# A positional id that names a subtype.
POSREF = {"epic-id": "ref<Epic>", "gate-id": "ref<Gate>", "molecule-id": "ref<Molecule>"}

# ---------------------------------------------------------------- the types
# Where each non-Core type a signature names is declared: in a package already, or new in this file
# (the Types section). A type named from another module is written qualified (`issue.Priority` in a
# stdlib signature); Core is the prelude, so Core names stay bare.
TYPE_HOME = {}
for home, names in {
    "stdlib": "QueryExpr Comment Label KvEntry DuplicateGroup SimilarPair LintResult Subgraph GraphEdge "
              "BatchItem BatchResult DeleteOutcome MissingRef ShowResult ShowHit ResourceCount CountGroup TypeSummary "
              "LabelChange LabelCount GraphPlan GraphResult",
    "issue": "Issue Epic Gate Molecule Event Dependency MolType Priority IssueStatus IssueType DependencyType "
             "DepDirection GateType GateCheckScope ReadySort WispType BlockedIssue StatusSummary StateChange "
             "EpicProgress DependencyTreeNode GateCheck MoleculeProgress MoleculeStep MoleculeStats Formula",
    "memory": "Memory MemorySummary MemoryView Prime",
    "ops": "HealthReport ConfigKey ConfigEntry ConfigUnset RecomputeReport PurgeReport",
}.items():
    for n in names.split():
        TYPE_HOME[n] = home


def qualify(expr, pkg):
    """Qualify each type declared in another package's module; `text` is stdlib's and issue's."""
    expr = re.sub(r"\b[A-Z]\w*\b",
                  lambda m: (TYPE_HOME[m.group(0)] + "." + m.group(0))
                  if TYPE_HOME.get(m.group(0), pkg) != pkg else m.group(0), expr)
    if pkg not in ("stdlib", "issue"):
        expr = re.sub(r"\btext\b", "string", expr)
    return expr


# A flag's value type, where bd's `string` (or `int`) means something more exact. By parameter
# name, then by (command, parameter) for a name that means different things on different commands.
TS, DUR = "Timestamp", "Duration"
RETYPE = {
    "defer": TS, "due": TS, "until": TS,
    "ttl": DUR, "olderThan": DUR, "timeout": DUR,
    "priority": "Priority", "priorityMin": "Priority", "priorityMax": "Priority",
    "status": "IssueStatus", "ifStatus": "IssueStatus",
    "parent": "ref<Issue>", "blocks": "ref<Issue>", "waitsFor": "ref<Issue>", "mol": "ref<Molecule>",
    "ifRevision": "Rev", "asOf": "Rev",
    "description": "text", "design": "text", "notes": "text", "acceptance": "text", "appendNotes": "text",
    "reason": "text", "summary": "text", "context": "text", "text": "text", "label": "text",
    "waiter": "text", "dimension": "text", "eventActor": "text", "eventCategory": "text",
    "eventPayload": "text", "eventTarget": "text", "session": "text", "for": "text",
    "metadata": "Metadata", "molType": "MolType", "wispType": "WispType", "direction": "DepDirection",
    "waitsForGate": '"all-children" | "any-children"',
    "storageClass": '"versioned" | "unversioned" | "ephemeral"',
    "threshold": "number", "method": '"mechanical" | "ai"',
    "skills": "[ text ]",
}
CMD_RETYPE = {
    ("create", "type"): "IssueType", ("update", "type"): "IssueType", ("q", "type"): "IssueType",
    ("link", "type"): "DependencyType", ("dep add", "type"): "DependencyType",
    ("gate create", "type"): "GateType", ("gate check", "type"): "GateCheckScope",
    ("ready", "sort"): "ReadySort", ("search", "sort"): "[ SortKey ]",
    ("ops", "key"): "ConfigKey",
}

# Second spellings of one parameter: (command, alias flag) -> the parameter. They become
# `extern.cli.aliases` on that parameter once the generator reads a parameter alias; until then
# they are left out and listed by the projection check.
PARAM_ALIASES = True
ALIASES = {
    ("delete", "force"): "dryRun, negated (no negated-flag hint yet)",
    ("create", "body"): "description", ("create", "message"): "description",
    ("update", "body"): "description", ("update", "message"): "description",
    ("update", "acceptance-criteria"): "acceptance",
    ("close", "comment"): "reason", ("close", "message"): "reason", ("close", "resolution"): "reason",
    ("dep add", "depends-on"): "target",
    ("create", "label"): "labels", ("update", "label"): "labels",
}
# A flag that names a positional parameter too (G1 `flag` on a positional, as `show --id`).
POSFLAG = {("create", "title"): "title", ("dep add", "blocked-by"): "target", ("search", "query"): "text"}
# A flag that reads a parameter from a file (G4 `source`): (command, flag) -> (parameter, stdin).
SOURCES = {
    ("create", "body-file"): ("description", True), ("create", "design-file"): ("design", False),
    ("update", "body-file"): ("description", True), ("update", "design-file"): ("design", False),
    ("close", "reason-file"): ("reason", True), ("note", "file"): ("text", True),
    ("delete", "from-file"): ("refs", False),
}
# A second file flag for one parameter: no hint can say it yet (`create --description-file`).
FILE_ALIASES = {("create", "description-file"): "description", ("update", "description-file"): "description"}
# Where the CLI writes or shows the answer: the service never sees these.
CLIENT = {("export", "output"), ("mol distill", "output"), ("mol current", "range")}
GAPS = []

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
    "create": "rep<any>", "update": "[ UpdateOutcome ]", "delete": "[ DeleteOutcome ]",
    "search": "ResourcePage", "stale": "ResourcePage", "duplicates": "[ DuplicateGroup ]",
    "find-duplicates": "[ SimilarPair ]", "lint": "[ LintResult ]", "graph": "Subgraph",
    "history": "ResourcePage", "versions": "ResourcePage", "types": "[ TypeSummary ]",
    "comment": "rep<Comment>", "comments": "[ rep<Comment> ]",
    "label add": "[ LabelChange ]", "label remove": "[ LabelChange ]", "label list": "[ text ]",
    "label list-all": "[ LabelCount ]", "tag": "LabelChange", "edit": "rep<any>",
    "link": "GraphEdge", "dep relate": "GraphEdge", "dep unrelate": "DeleteResult",
    "children": "ResourcePage", "orphans": "ResourcePage",
    "kv get": "KvEntry", "kv set": "KvEntry", "kv clear": "DeleteResult", "kv list": "[ KvEntry ]",
    "export": "[ ExportRecord ]", "import": "ImportAck", "batch": "[ BatchResult ]",
    "events tail": "Page<ChangeEvent>", "events export": "Page<ChangeEvent>",
    "ready": "ResourcePage", "blocked": "[ BlockedIssue ]", "status": "StatusSummary",
    "close": "[ rep<Issue> ]", "reopen": "[ rep<Issue> ]", "assign": "rep<Issue>", "priority": "rep<Issue>",
    "q": "ref<Issue>", "note": "rep<Issue>", "defer": "[ rep<Issue> ]", "undefer": "[ rep<Issue> ]",
    "unclaim": "[ rep<Issue> ]", "heartbeat": "rep<Issue>", "reclaim": "[ rep<Issue> ]",
    "promote": "rep<Issue>", "set-state": "StateChange", "state": "text", "purge": "PurgeReport",
    "epic status": "[ EpicProgress ]",
    "dep add": "rep<Dependency>", "dep remove": "DeleteResult", "dep list": "[ rep<Dependency> ]",
    "dep tree": "[ DependencyTreeNode ]", "dep cycles": "[ [ ref<Issue> ] ]",
    "gate create": "rep<Gate>", "gate list": "ResourcePage", "gate check": "[ GateCheck ]",
    "gate add-waiter": "rep<Gate>",
    "mol burn": "[ DeleteOutcome ]", "mol current": "[ MoleculeProgress ]", "mol distill": "Formula",
    "mol progress": "MoleculeStats", "mol squash": "rep<Issue>",
    "remember": "rep<Memory>", "forget": "DeleteResult", "memories": "[ MemorySummary ]",
    "recall": "MemoryView", "prime": "Prime",
    "ping": "HealthReport", "recompute-blocked": "RecomputeReport",
    "config list": "[ ConfigEntry ]", "config get": "ConfigEntry", "config set": "ConfigEntry",
    "config unset": "ConfigUnset",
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
    "dep add": ["---: The issue that depends: the edge's source.\n    source: ref<Issue>", "---: The issue it depends on: the edge's target.\n    target: ref<Issue>"],
    "dep remove": ["---: The issue that depends: the edge's source.\n    source: ref<Issue>", "---: The issue it depended on: the edge's target.\n    target: ref<Issue>"],
    "link": ["---: The edge's source.\n    source: ref<any>", "---: The edge's target.\n    target: ref<any>"],
    "set-state": ["---: The issue.\n    ref: ref<Issue>", "---: The dimension and its new value, as `<dimension>=<value>`.\n    assignment: string"],
    "remember": ["---: What to remember.\n    text: markdown"],
    "forget": ["---: The memory's key.\n    key: string"],
    "recall": ["---: The memory's key.\n    key: string"],
    "kv get": ["---: The key.\n    key: string"], "kv clear": ["---: The key.\n    key: string"],
    "kv set": ["---: The key.\n    key: string", "---: The value.\n    value: string"],
    "config get": ["---: The setting's key.\n    key: string"], "config unset": ["---: The setting's key.\n    key: string"],
    "config set": ["---: The setting's key.\n    key: string", "---: The value.\n    value: string"],
    "query": ["---: The expression, in the query language, as typed. The service parses it.\n    q: string"],
    "search": ["---: The text to find in a title, or the start of an id.\n    text?: text"],
    "label add": ["---: The resources.\n    refs: [ ref<any> ]", "---: The labels, comma-separated.\n    labels: [ text ]"],
    "label remove": ["---: The resources.\n    refs: [ ref<any> ]", "---: The labels, comma-separated.\n    labels: [ text ]"],
    "note": ["---: The issue.\n    ref: ref<Issue>", "---: The text to append to its notes.\n    text: text"],
    "comment": ["---: The resource to comment on.\n    target: ref<any>",
                "---: The comment text.\n    ---extern.cli.positional: 1\n    ---extern.cli.source: { file: \"file\", stdin: true }\n    body: text"],
    "import": ["---: The export stream. bd reads it from the file, or `-` for stdin.\n    ---extern.cli.source: { file: \"input\", stdin: true }\n    data: text"],
    "batch": ["---: The writes. bd parses its line script into them.\n    ---extern.cli.source: { file: \"file\", stdin: true }\n    items: [ BatchItem ]"],
    "delete": ["---: The ids, from the positional arguments.\n    refs: [ ref<any> ]"],
    "priority": ["---: The issue.\n    ---extern.cli.positional: 0\n    ref: ref<Issue>", "---: The new priority.\n    ---extern.cli.positional: 1\n    priority: Priority"],
    "assign": ["---: The issue.\n    ---extern.cli.positional: 0\n    ref: ref<Issue>", "---: Who to assign it to; empty clears it.\n    ---extern.cli.positional: 1\n    assignee: string"],
    "show": ["---: The ids, from the positional arguments and each `--id`.\n    ---extern.cli.flag: id\n    refs?: [ ref<any> ]"],
}
# Flags consumed by a positional or override, so not drafted again.
# A flag a mode operation takes over (modeOf) is not also a parameter of its target.
SKIPFLAGS = {"create": {"graph", "stdin"}, "update": {"claim", "stdin", "ttl"}, "note": {"stdin"}, "comment": {"file", "stdin"}, "comments add": {"file"}, "batch": {"file"}, "show": {"id"},
             "import": {"input", "i"}}
EXTRA = {
    "show": ["---: Show the caller's current issue instead: in progress and assigned to them, else hooked to them.\n    current?: bool",
             "---: Read each resource as it was at this revision.\n    asOf?: Rev"],
    "list": ["---: Sort keys, primary first.\n    sort?: [ SortKey ]", "---: The most resources in the reply.\n    ---extern.cli.short: n\n    ---extern.cli.default: 50\n    limit?: integer"],
    "query": ["---: Sort keys, primary first.\n    sort?: [ SortKey ]", "---: The most resources in the reply.\n    ---extern.cli.short: n\n    ---extern.cli.default: 50\n    limit?: integer"],
    "count": ["---: Group the count by the value at this field (`--by-*`).\n    groupBy?: FieldPath"],
    # Kept from stdlib on main (§2.4): all-or-nothing. bd always sends a transaction, so its CLI default is true.
    "blocked": ["---: With --flags: the ids to test, one per line on stdin.\n    ---extern.cli.source: { stdin: true }\n    refs?: [ ref<Issue> ]"],
    "batch": ["---: All items commit, or none do.\n    ---extern.cli.default: true\n    atomic?: bool"],
}
ALIAS_OF_GROUP = {"comment": ["comments add"]}


def flag_type(t):
    return {"bool": "bool", "int": "integer", "int32": "integer", "int64": "integer", "uint": "integer",
            "float64": "number", "stringSlice": "[ string ]", "stringArray": "[ string ]",
            "duration": "Duration"}.get(t, "string")


def short_about(t):
    """An about line is a hover line (<= 120 characters, Donna 2026-12-10): cut a long one at its
    last clause break that fits."""
    if len(t) <= 118:
        return t
    cut = max(t.rfind(sep, 0, 116) for sep in (", ", " (", " — ", ": "))
    return (t[:cut] if cut > 40 else t[:115].rsplit(" ", 1)[0]).rstrip(",:(— ")


def retype(cmd, name, typ, pkg):
    if (cmd, name) in CMD_RETYPE:
        return CMD_RETYPE[(cmd, name)]
    if pkg == "ops" and name == "key":
        return "ConfigKey"
    if typ in ("string", "integer") and name in RETYPE:
        return RETYPE[name]
    return typ


def positionals(cmd, use, pkg):
    words = use.split()[1:]
    out = []
    for i, w in enumerate(words):
        if w.startswith("-") or w.startswith("[--"):
            continue
        opt = w.startswith("[")
        rest = w.rstrip("]").endswith("...")
        core = w.strip("[]<>").replace("...", "")
        # `<id> [id...]` is one rest positional (`cli-positional-rest`): the first word goes.
        if rest and out and words[i - 1].strip("[]<>").replace("...", "") == core:
            out.pop()
            opt = False
        if core in IDWORDS or core.endswith("id"):
            name = POSNAME.get(core, "ref")
            typ = POSREF.get(core, REFTYPE[pkg]) if pkg == "issue" else REFTYPE[pkg]
            if rest:
                name, typ = "refs", f"[ {typ} ]"
        else:
            name = camel(POSNAME.get(core, core).replace("|", "-").replace("[", "").replace("]", ""))
            typ = retype(cmd, name, "string", pkg)
        out.append(f"---: The {core.replace('-', ' ')}.\n    ---extern.cli.positional: {len(out)}\n    {name}{'?' if opt else ''}: {typ}")
    return out


def param(cmd, f, pkg):
    lines = [f"---: {short_about(first_sentence(f['usage']) or f['name'])}."]
    if f["short"]:
        lines.append(f"---extern.cli.short: {f['short']}")
    name = camel(f["name"])
    typ = retype(cmd, name, flag_type(f['type']), pkg)
    d = f["default"]
    # A Duration default is ISO 8601 on the wire; bd's zero ("0s") means "none", so no default.
    if typ == "Duration":
        m = re.fullmatch(r"(\d+)([smh])", d)
        d = "" if not m or m.group(1) == "0" else f"PT{m.group(1)}{m.group(2).upper()}"
    if d not in ("", "false", "0", "[]") and f["type"] != "bool":
        bare = typ in ("integer", "number", "Priority") or f["type"].startswith("int")
        lines.append(f"---extern.cli.default: {d if bare else repr(d).replace(chr(39), chr(34))}")
    if f["hidden"]:
        lines.append("---extern.cli.hidden: true")
    lines.append(f"{name}?: {typ}")
    return "\n    ".join(lines)


def add_hint(params, name, hint):
    """Put a hint line on the parameter called `name`, just above its declaration line."""
    for k, x in enumerate(params):
        h, sep, decl = x.rpartition("\n    ")
        if re.match(rf"{name}\??:", decl):
            params[k] = f"{h}\n    {hint}\n    {decl}"
            return True
    return False


def operation(pkg, cmd, kind):
    node = tree[tuple(cmd.split())]
    path = pkg + "/" + "/".join(camel(w) for w in cmd.split())
    head = [f"---: {short_about(first_sentence(node['short']))}."]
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
            if "extern.cli.positional:" not in x and "extern.cli.source:" not in x:
                head_, _, rest_ = x.partition("\n    ")
                x = f"{head_}\n    ---extern.cli.positional: {i}\n    {rest_}"
                i += 1
            params.append(x)
    else:
        params += positionals(cmd, node["use"], pkg)
    params += EXTRA.get(cmd, [])
    flt = sel = False
    later = []
    aliases = {}
    for f in node["flags"]:
        n = f["name"]
        taken = {re.search(r"^    (\w+)\??:", x, re.M).group(1) for x in EXTRA.get(cmd, [])}
        if n in DROP or n in SKIPFLAGS.get(cmd, ()) or n in PRINTING or camel(n) in taken:
            continue
        if (cmd, n) in CLIENT:
            GAPS.append((cmd, n, "client only: where the CLI writes or shows the answer"))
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
        if (cmd, n) in POSFLAG:
            later.append((POSFLAG[(cmd, n)], f"---extern.cli.flag: {n}"))
            if (cmd, n) not in ALIASES:
                continue
        if (cmd, n) in ALIASES:
            target = ALIASES[(cmd, n)]
            if PARAM_ALIASES:
                aliases.setdefault(target, []).append(n)
            elif (cmd, n) not in POSFLAG:
                GAPS.append((cmd, n, f"a second spelling of `{target}`: needs a parameter alias hint"))
            continue
        if (cmd, n) in SOURCES:
            target, stdin = SOURCES[(cmd, n)]
            src = f'{{ file: "{n}", stdin: true }}' if stdin else f'{{ file: "{n}" }}'
            later.append((target, f"---extern.cli.source: {src}"))
            # A parameter read from a source keeps its own flag only when a `flag` hint says so
            # (bdp-cli `cli-own-flags`): `--description` stays beside `--body-file`.
            if target in [camel(g["name"]) for g in node["flags"]]:
                later.append((target, f"---extern.cli.flag: {target and re.sub(r'(?<!^)(?=[A-Z])', '-', target).lower()}"))
            continue
        if (cmd, n) in FILE_ALIASES:
            GAPS.append((cmd, n, f"a second file flag for `{FILE_ALIASES[(cmd, n)]}`: one `source.file` per parameter"))
            continue
        params.append(param(cmd, f, pkg))
    later += [(t, "---extern.cli.aliases: [ " + ", ".join(f'"{x}"' for x in a) + " ]") for t, a in aliases.items()]
    for target, hint in later:
        if not add_hint(params, target, hint):
            sys.exit(f"{cmd}: no parameter {target} for {hint}")
    if flt:
        params.insert(1 if params and params[0].endswith("scope: Scope") else 0,
                      "---: Which resources. bd builds it from the filter flags (G2) and the type's default hiding.\n"
                      "    ---extern.cli.filters: { from: \"issue/Issue\" }\n    where?: QueryExpr")
    if sel or cmd in ("show", "list", "query"):
        params.append("---: Projects each resource. The selector flags and the text selector send it (G3).\n    select?: selector")
    return path, kind, head, params, RETURNS[cmd]


def hand(pkg, path, kind, about, hint, params, ret):
    return path, kind, [f"---: {about}", hint], list(params), ret


def render(pkg, path, kind, head, params, ret):
    """One operation, at the top level of its own fence: its dotted name places it in its modules."""
    kw = "readonly operation" if kind == "read" else "operation"
    dotted = path.replace("/", ".")
    def q(x):
        h, sep, decl = x.rpartition("\n    ")
        name, colon, typ = decl.partition(":")
        return (h + sep + name + colon + qualify(typ, pkg)).replace("\n    ", "\n  ")
    body = ",\n\n  ".join(q(x) for x in params)
    sig = f"{kw} {dotted}(\n  {body}\n)" if params else f"{kw} {dotted}()"
    return "\n".join(head) + f"\n{sig}\n  -> {qualify(ret, pkg)}"


def command_of(path, head):
    """The command the CLI derives (bdp-cli §6.2), or how the operation is reached."""
    text = "\n".join(head)
    m = re.search(r'modeOf: \{ of: "(\w+)/(\w+)", flag: "([\w-]+)" \}', text)
    if m:
        return f"Reached by `bd {m.group(2)} --{m.group(3)}`."
    if "hidden: true" in text:
        return "No command: hidden."
    words = " ".join(re.sub(r"(?<!^)(?=[A-Z])", "-", seg).lower() for seg in path.split("/")[1:])
    al = re.search(r"aliases: \[ (.*) \]", text)
    also = f" Also `bd {'`, `bd '.join(a.strip(chr(34)) for a in al.group(1).split(', '))}`." if al else ""
    return f"`bd {words}`.{also}"


by_pkg = {"stdlib": [], "issue": [], "memory": [], "ops": []}
for pkg, cmd, kind in OPS:
    by_pkg[pkg].append(operation(pkg, cmd, kind))
for h in HAND:
    by_pkg[h[0]].append(hand(*h))

# Prose after an operation's fence, where its signature alone does not say how it answers.
NOTES = {
    "stdlib/update": "The answer is one `UpdateOutcome` per id, in the order given. It is best-effort, like "
    "`stdlib/delete`: a blocked or failed id does not stop the others, so read each outcome's `status`. The call "
    "faults only for an error in the whole request (malformed input, or more ids than the scope's `maxBatch`). "
    "Carried over from gastownhall/bdp#820's `updateResources`.",
    "stdlib/createGraph": "A graph plan's later nodes and edges use ids the plan creates. The general form is a "
    "`batch/run` batch, whose calls use earlier calls' results: see the batch package "
    "(`specs/src/packages/batch/batch.lumen.md`), *Batches: calls that use earlier results*. `batch/run` replaces `stdlib/batch` (Donna, 2026-12-12). `bd batch` moves to it when the batch "
    "package's blocks are generated; until then this file names `stdlib/batch`.",
}

INTRO = {
    "stdlib": "Generic operations: nothing in them needs to know what an issue is.",
    "issue": "Operations that need issue meaning: status and close, readiness, claims, blocking, gates, molecules, dependencies.",
    "memory": "Memories. bd's commands for them are top-level (`bd remember`), so the package mounts at the root like the others.",
    "ops": "Service operations: health, settings, maintenance.",
}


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
    L.append(f"### `{pkg}`\n\n{INTRO[pkg]}\n")
    # Folder order: each folder's operations after the package's own, in order of first appearance.
    ops = sorted(by_pkg[pkg], key=lambda o: (o[0].count("/") > 1, [x[0] for x in by_pkg[pkg]].index(
        next(y[0] for y in by_pkg[pkg] if y[0].rsplit("/", 1)[0] == o[0].rsplit("/", 1)[0]))))
    for path, kind, head, params, ret in ops:
        L.append(f"#### `{path}`\n\n{command_of(path, head)}\n\n```lumen!\n"
                 + yaml_safe(render(pkg, path, kind, head, params, ret)) + "\n```\n")
        if path in NOTES:
            L.append(NOTES[path] + "\n")
        n += 1
BEGIN, END = "<!-- generated by scripts/stage2-audit/draft_signatures.py: begin -->", "<!-- signatures: end -->"
block = BEGIN + "\n\n" + "\n".join(L) + END
s = open(out).read()
if BEGIN not in s:
    sys.exit("no signature markers in " + out)
pre, _, rest = s.partition(BEGIN)
open(out, "w").write(pre + block + rest.partition(END)[2])
print(n, "operations drafted")
for cmd, flag, why in GAPS:
    print(f"gap: bd {cmd} --{flag}: {why}", file=sys.stderr)
