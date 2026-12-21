# Playtest: bd as asdesired projects it

This `bd` is the CLI that asdesired's hints describe. It **sends nothing**. Run a command, and it prints the operation call bd would make, or the error the hints produce.

Nothing about any one command is written in the tool. It reads:
- **Commands, flags, positionals, short flags, aliases, defaults, modes and filter flags:** the generated catalogs (`catalog/*.callables.json`).
- **Type checks, such as enums and priority bounds:** the schema bundles (`catalog/*.schema.json`).
- **Help text:** asdesired's source (`catalog/asdesired.lumen.md`).

So what you feel here is the design itself. If something is wrong, the fix is in asdesired, not in the tool.

The catalog comes from gastownhall/bdp#871. `catalog/COMMIT` names the commit it was copied from.

## Start

```bash
cd ~/lumen-bdp/trees/beads/brianna__stage2/scripts/stage2-audit/asdesired-cli
```

```bash
./bd
```

```bash
./bd list --help
```

Or put it first on your path for this shell, and use plain `bd`:

```bash
export PATH=~/lumen-bdp/trees/beads/brianna__stage2/scripts/stage2-audit/asdesired-cli:$PATH
```

## Things to try

| Try | What it shows |
|---|---|
| `bd list --status open,in_progress -p 1 --assignee alice` | Filter flags (G2) folding into one `where` |
| `bd list --priority-min P1 --due-before +3d --no-assignee` | Typed filter values: priority, time, absence |
| `bd create "Fix login" -t bug -p 1 -l auth,urgent --due 2026-12-24` | Types and the CLI's defaults |
| `bd create "Docs" --body-file notes.md` | A file flag filling a parameter (G4) |
| `bd update bd-1 bd-2 --claim -p 1` | A flag only `issue/update` has: bd sends the default type's update, claiming and changing in one write |
| `bd create bug "Fix login" -p 1` | The type is the subcommand: `bug` reaches `issue/create` (G5, hard-coded for now) |
| `bd create -- bug` | `--` forces a title that happens to be a type word |
| `bd create x --properties '{"priority":1}'` | A typed default yields to the body's member |
| `bd update bd-1 --message "wip"` | An alias: `--message` is `--description` |
| `bd close bd-1 bd-2 --resolution done` | A rest positional and an alias |
| `bd dep add bd-1 bd-2 -t parent-child` | `source` and `target`, and a typed enum |
| `bd heartbeat bd-1 --ttl 30m` | `30m` becomes `PT30M` on the wire |
| `bd count --group-by status` | bd's `--by-status` is now one `--group-by` |
| `echo hi \| bd comment bd-1 -` | A parameter read from stdin |
| `bd list -p 7`, `bd create x -t banana`, `bd list --stauts open` | The errors the types and hints give |
| `bd list --label bug` | A known gap, named |

bd's printing flags (`--json`, `--long` and the like) are accepted and noted: they don't change the call.

## What it does not do yet

- **Type dispatch is hard-coded.** `create <type>` and `update` pick `issue/create` and `issue/update` from a table in the tool, because the hint that says so (G5) is not spelled yet. `BDP_DEFAULT_TYPE` sets the default type (`issue/task` when unset).

These are open in asdesired (*How this file is checked*), and the tool says so when you hit one:
- **Label, type, created and updated filters.** They aren't properties of `Issue`, so G2 can't declare them yet.
- **Short flags on a file flag:** `import -i`, `batch -f`.
- **`--dry-run`:** open.
- **The batch design:** `--graph` and `batch` take the plan as JSON. The final shape is the batch design's.

## Refresh

After asdesired changes, copy the new catalogs in:

```bash
./refresh.sh
```

It reads the worktree `~/lumen-bdp/trees/bdp/brianna__asdesired`. Regenerate there first (`python3 scripts/check-generated.py`).
