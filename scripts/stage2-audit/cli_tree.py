"""Read bd's pinned command tree (cmd/bd/testdata/command_tree/tree.golden).

Returns {path tuple: {"use", "hidden", "runnable", "flags": {name: {...}}, "aliases"}}.
A flag carries name, short, type, default, hidden. Persistent flags of the root
are kept apart under the () path's "persistent".
"""

import re
import shlex


def load(path):
    tree = {}
    cur = None
    for line in open(path):
        line = line.rstrip("\n")
        if not line or line.startswith("#"):
            continue
        if not line.startswith(" "):
            cur = {"use": "", "hidden": False, "runnable": False, "flags": {}, "persistent": {}, "aliases": []}
            tree[tuple(line.split()[1:])] = cur
            continue
        s = line.strip()
        m = re.match(r'^(use|short|hidden|runnable|aliases|group): (.*)$', s)
        if m:
            k, v = m.groups()
            if k in ("hidden", "runnable"):
                cur[k] = v == "true"
            elif k == "use":
                cur[k] = v.strip('"')
            elif k == "aliases":
                cur[k] = re.findall(r'[\w-]+', v)
            continue
        m = re.match(r'^(persistent-flag|flag) --([\w-]+)( -\w)?(.*)$', s)
        if m:
            kind, name, short, rest = m.groups()
            f = {"name": name, "short": short.strip(" -") if short else None, "hidden": False}
            # rest: type=T default="D" [hidden] usage="..."
            mt = re.search(r'type=(\S+)', rest)
            f["type"] = mt.group(1) if mt else None
            md = re.search(r'default="((?:[^"\\]|\\.)*)"', rest)
            f["default"] = md.group(1) if md else None
            f["hidden"] = bool(re.search(r'\shidden\s', rest + " "))
            (cur["persistent"] if kind == "persistent-flag" else cur["flags"])[name] = f
    return tree


def positionals(use):
    """The positional argument words of a cobra Use string, after the command name."""
    words = use.split()[1:]
    return [w for w in words if not w.startswith("-")]
