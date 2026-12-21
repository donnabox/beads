"""Write the projection case corpus: each case is a command line and the operation call the
projection must make from it, or a refusal. The calls come from this folder's `bd`, which
projects them from the catalogs alone; another client that projects the same catalogs (by
reflection or otherwise) must make the same calls.

Usage: gen_cases.py > cases.jsonl

Each line: {"argv": [...], "path": "issue/dep/add", "arguments": {...}} or
{"argv": [...], "refused": true, "why": "..."}. A case marked "convention" depends on a client
convention bdp-cli does not pin yet (how a relative time or a bd-style duration is written).
"""

import importlib.machinery
import importlib.util
import json
import os
import sys

HERE = os.path.dirname(os.path.realpath(__file__))
loader = importlib.machinery.SourceFileLoader("bdcli", os.path.join(HERE, "bd"))
spec = importlib.util.spec_from_loader("bdcli", loader)
bd = importlib.util.module_from_spec(spec)
loader.exec_module(bd)

CASES = [
    "show bd-1", "show bd-1 bd-2 --id bd-3", "view bd-1",
    "list", "list --status open,in_progress", "list -s open -p 1 -a alice",
    "list --priority-min P1 --priority-max 3", "list --no-assignee --deferred",
    "list --title-contains login --desc-contains crash", "list --pinned -n 5",
    "list --sort priority:desc", "list --json --long",
    "query 'status=open AND priority<2'", "count", "count --group-by status", "count --status closed",
    "create 'Fix login'", "create 'Fix login' -t bug -p 1 -l auth,urgent",
    "create --title 'Fix login' -d 'Users cannot log in' --assignee alice",
    "create 'Docs' --body 'via an alias'", "new 'Spelled new'",
    "update bd-1 --status in_progress", "update bd-1 bd-2 -p 0", "update bd-1 --message 'alias of description'",
    "update bd-1 --claim", "update bd-1 bd-2 --claim -p 1", "update bd-1 --type bug",
    "create bug 'Fix login' -p 1", "create -- bug", "create 'Fix' -t epic", "create 'Typed' --properties '{\"priority\":1}'",
    "close bd-1", "close bd-1 bd-2 --reason done", "close bd-1 --resolution fixed",
    "reopen bd-1", "delete bd-1 bd-2", "assign bd-1 alice", "priority bd-1 0",
    "dep add bd-1 bd-2", "dep add bd-1 bd-2 -t parent-child", "dep add bd-1 --blocked-by bd-3",
    "dep add bd-1 --depends-on bd-3", "dep remove bd-1 bd-2", "dep list bd-1", "dep tree bd-1 --direction up",
    "dep relate bd-1 bd-2", "ready", "ready -n 3 --sort oldest", "blocked", "status",
    "label add bd-1 bd-2 auth", "label remove bd-1 auth", "label list bd-1", "label list-all",
    "comment bd-1 'looks good'", "comments add bd-1 'via the group alias'", "comments bd-1",
    "kv set color blue", "kv get color", "kv list", "kv clear color",
    "gate create --type human --blocks bd-9", "gate list", "gate add-waiter bd-g1 alice",
    "mol current", "mol progress bd-m1", "mol burn bd-m1 bd-m2",
    "remember 'the build needs node 24' --key node-version", "recall node-version", "forget node-version",
    "memories", "config get jira.url", "config set jira.url https://example.test", "ping",
    "dep count", "ready-count",
    # refusals
    "show", "list -p 7", "list -p high", "create x -t banana", "dep add bd-1 bd-2 -t sideways",
    "list --stauts open", "list --label bug", "count --by-status", "frob", "dep", "assign bd-1",
    "close", "update bd-1 --claim --status open --no-such-flag",
]
CONVENTION = ["list --due-before 2026-12-24", "heartbeat bd-1 --ttl 30m", "defer bd-1 --until +2d",
              "gate create --type timer --timeout 2h --blocks bd-9"]


def run(line, convention=False):
    import shlex
    argv = shlex.split(line)
    try:
        bd.DISPATCH_NOTES.clear()
        name, c, rest = bd.find_command(argv)
        op, args = bd.parse(name, c, rest, [])
        out = {"argv": argv, "path": op["path"], "arguments": args}
    except bd.Bad as e:
        out = {"argv": argv, "refused": True, "why": str(e)}
    if convention:
        out["convention"] = True
    return out


rows = [run(x) for x in CASES] + [run(x, True) for x in CONVENTION]
for r in rows:
    if "+2d" in " ".join(r["argv"]) and "arguments" in r:
        r["arguments"]["until"] = "<now + 2 days, RFC 3339>"
    print(json.dumps(r, ensure_ascii=False))
print(f"{len(rows)} cases, {sum('refused' in r for r in rows)} refusals", file=sys.stderr)
