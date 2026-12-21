# bd - Beads

**Distributed graph issue tracker for AI agents, powered by [Dolt](https://github.com/dolthub/dolt).**

**Platforms:** macOS, Linux, Windows, FreeBSD

[![License](https://img.shields.io/github/license/gastownhall/beads)](LICENSE)
[![Go Report Card](https://goreportcard.com/badge/github.com/steveyegge/beads)](https://goreportcard.com/report/github.com/steveyegge/beads)
[![Release](https://img.shields.io/github/v/release/gastownhall/beads)](https://github.com/gastownhall/beads/releases)
[![npm version](https://img.shields.io/npm/v/@beads/bd)](https://www.npmjs.com/package/@beads/bd)
[![PyPI](https://img.shields.io/pypi/v/beads-mcp)](https://pypi.org/project/beads-mcp/)

**Docs:** https://beads.gascity.com/

Beads provides a persistent, structured memory for coding agents. It replaces messy markdown plans with a dependency-aware graph, allowing agents to handle long-horizon tasks without losing context.

```mermaid
flowchart LR
    create["bd create<br/>new bead"] --> depgraph["dependency<br/>graph"]
    depgraph --> ready["bd ready<br/>claimable work"]
    ready --> claim["bd update --claim<br/>agent takes it"]
    claim --> close["bd close<br/>work done"]
    close -->|blockers released| ready
    depgraph <-->|"bd dolt push / pull"| remote[("other machines<br/>and agents")]
```

## ⚡ Quick Start

```bash
# Install beads CLI (system-wide - don't clone this repo into your project)
curl -fsSL https://raw.githubusercontent.com/gastownhall/beads/main/scripts/install.sh | bash

# Initialize in YOUR project
cd your-project
bd init

# Optional: refresh or install richer instructions for your agent
bd setup codex    # Codex CLI - installs skill, AGENTS.md guidance, and hooks
bd setup claude   # Claude Code - installs hooks/settings
bd setup factory  # Factory.ai Droid - creates/updates AGENTS.md
```

**Note:** Beads is a CLI tool you install once and use everywhere. You don't need to clone this repository into your project.

`bd init` creates or updates `AGENTS.md` by default so agents can discover the beads workflow, and also installs the project Claude Code, Codex, and Cursor integrations unless you pass `--skip-agents` or `--stealth`. Use `bd setup --list` to see supported integrations, including `bd setup codex`, `bd setup factory`, `bd setup claude`, `bd setup mux`, `bd setup cursor`, and more. See [Agent and IDE setup](docs/getting-started/ide-setup.md).

Manual copy-paste is only for unsupported agents, existing projects where you cannot rerun `bd init`/`bd setup`, or custom instruction files. In those cases, run `bd onboard` and paste the printed snippet into the file your agent reads.

If your agent is not covered by `bd setup`, add this minimal `AGENTS.md` section:

```markdown
This project uses bd (beads) for issue tracking.

- Run `bd prime` for workflow context and command guidance.
- Use `bd ready`, `bd show <id>`, `bd update <id> --claim`, and `bd close <id>`.
- Use `bd remember "a project insight"` for durable project facts; keep per-operator preferences in your harness's own memory.
- Do not use markdown TODO lists for task tracking.
```

## 🛠 Features

* **[Dolt](https://github.com/dolthub/dolt)-Powered:** Version-controlled SQL database with cell-level merge, native branching, and built-in sync via Dolt remotes.
* **Agent-Optimized:** JSON output, dependency tracking, and auto-ready task detection.
* **Zero Conflict:** Hash-based IDs (`bd-a1b2`) prevent merge collisions in multi-agent/multi-branch workflows.
* **Compaction:** Semantic "memory decay" summarizes old closed tasks to save context window.
* **Messaging:** Message issue type with threading (`--thread`), ephemeral lifecycle, and mail delegation.
* **Graph Links:** `relates-to`, `duplicates`, `supersedes`, and `replies-to` for knowledge graphs.

## 📖 Essential Commands

| Command | Action |
| --- | --- |
| `bd ready` | List tasks with no open blockers. |
| `bd create "Title" -p 0` | Create a P0 task. |
| `bd update <id> --claim` | Atomically claim a task (sets assignee + in_progress). |
| `bd dep add <child> <parent>` | Link tasks (blocks, related, parent-child). |
| `bd show <id>` | View task details and audit trail. |
| `bd prime` | Print agent workflow context and persistent memories. |
| `bd remember "a project insight"` | Store project memory that `bd prime` injects later. |
| `bd remember some-key` | Recall an exact key, including long and dotted ones like `api.v2`; a missing key fails without storing anything. Use `--key some-key` to write single-word content, and `bd recall` for keys with other characters. |

Date flags such as `--defer`, `--due`, `bd defer --until` and `--created-after`
take compact durations from now (`+6h`, `-1d`), natural language (`tomorrow`,
`next monday`) or an absolute time: `YYYY-MM-DD`, `YYYY-MM-DD[T| ]HH:MM`,
`YYYY-MM-DD[T| ]HH:MM:SS[.fff]` (a space or a `T` before the time; optional
fractional seconds), or RFC3339 with `Z` or an offset (`2025-01-15T10:00:00Z`,
`2025-01-15T10:00:00-05:00`). Only the RFC3339 form takes a zone; times
without one are local. `bd query` date filters take the same forms, except
that a duration is unsigned and counts back from now (`updated>7d` means
updated in the last 7 days). Any other input that starts with a dashed date
(`2025-1-15`, `01-15-2025`, `2025-01-15 10:00 PM`) is rejected.

## Connected BDP services

When a BDP service advertises Core list without issue-type filtering,
plain `bd list` returns its unfiltered inventory. Explicit filters still
require service support. A missing pinned revision fails the read without
retrying against the current version.

On a connected RC7 workspace with the verified Issue package, native
`bd undefer ID...` takes exact local IDs. Each change checks the observed
type, status, defer timestamp and available revision in one Core update.
A timed deferral on an otherwise active issue clears only the timestamp.
When Annotation is installed, `bd tag ID LABEL` uses the same operation as
`bd label add` and returns the service's label application receipts.
The command checks all IDs first. Writes are atomic per issue.

## 🔗 Hierarchy & Workflow

Beads supports hierarchical IDs for epics:

* `bd-a3f8` (Epic)
* `bd-a3f8.1` (Task)
* `bd-a3f8.1.1` (Sub-task)

Deferring a parent hides its direct children from `bd ready` too, whether it
was deferred to a date (`bd defer --until`) or indefinitely (plain `bd defer`).
`bd ready --include-deferred` lists those children again; the deferred parent
itself still stays out of the listing. Once a dated deferral's date passes, the
next `bd ready` returns the parent to open, and its children with it. A read
that cannot write that change, such as `bd --readonly ready`, keeps the
children hidden until a writable read has woken the parent.

**Stealth Mode:** Run `bd init --stealth` to use Beads locally without committing files to the main repo. Perfect for personal use on shared projects. See [Git-Free Usage](#-git-free-usage) below.

**Contributor vs Maintainer:** When working on open-source projects:

* **Contributors** (forked repos): Run `bd init --contributor` to route planning issues to a separate repo (e.g., `~/.beads-planning`). Keeps experimental work out of PRs.
* **Maintainers** (write access): Beads auto-detects maintainer role via SSH URLs or HTTPS with credentials. Only need `git config beads.role maintainer` if using GitHub HTTPS without credentials but you have write access.

## 📦 Installation

```bash
brew install beads           # macOS / Linux (recommended)
npm install -g @beads/bd     # Node.js users
```

**Other methods:** [install script](docs/getting-started/installation.md#quick-install-script-all-platforms) | [go install](docs/getting-started/installation.md#a-note-on-go-install-capability) | [from source](docs/getting-started/installation.md#build-dependencies-contributors-only) | [Windows](docs/getting-started/installation.md#windows-11) | [Arch AUR](docs/getting-started/installation.md#linux)

**Requirements:** macOS, Linux, Windows, or FreeBSD. See [docs/getting-started/installation.md](docs/getting-started/installation.md) for complete installation guide.

**Upgrading?** Replacing the binary is not always the whole story. Short
version: sync remote-backed databases with your current `bd`, back up with
`bd export --all`, upgrade the binary, then run `bd info --whats-new`,
`bd hooks install`, and `bd version`. If the upgrade crosses a schema
migration on a remote-backed database, exactly one designated clone runs
`bd migrate schema` and `bd dolt push`; other clones install the new
binary and run `bd bootstrap`. See the full
[upgrade guide](https://beads.gascity.com/getting-started/upgrading)
or [docs/getting-started/installation.md](docs/getting-started/installation.md#updating-bd).

### Security And Verification

Command and credential-target settings must come from your shell environment or
user configuration, not `.beads/.env`. `.beads/.env` only admits non-command
`BEADS_*` and `BD_*` variables plus the two Dolt remote credential variables
(`DOLT_REMOTE_USER`, `DOLT_REMOTE_PASSWORD`); Beads ignores credential commands,
mail delegates, editor, pager, Dolt executable/host/credential-file/root-path
overrides, the rest of the dolt-owned `DOLT_*` namespace (such as
`DOLT_SSH_COMMAND` and `DOLT_PAGER`), and non-Beads process variables (such as
`GIT_*`, `SSH_*`, `LD_*`, and `DYLD_*`) in that file and prints a warning for
each. Any `BEADS_*` or `BD_*` key named as a command or executable (ending in
`_COMMAND`, `_BIN` or `_BINARY`) is ignored the same way, as are the http
backend's bearer token `BEADS_HTTP_TOKEN` and plaintext grant
`BEADS_HTTP_ALLOW_INSECURE`, the token file `bd serve` accepts bearers from
(`BEADS_SERVE_TOKEN_FILE`), and the files bd writes to: the heap profile and
MemStats summary (`BEADS_MEM_PROFILE`, `BEADS_MEM_STATS`) and the proxied Dolt
server's log (`BEADS_PROXIED_SERVER_LOG`). Values in `.beads/.env` are taken
literally: a value that uses `$VAR` or `${VAR}` is ignored with a warning
instead of being filled in from your environment, so a committed file cannot
copy a secret out of your environment into a setting the workspace sends
elsewhere. Write the value out, or set it in your shell.
`bd config set mail.delegate "gt mail"` writes to user-global YAML rather than
the replicated database; the workspace settings API rejects `mail.delegate`.
Mail delegation also ignores project `.beads/config.yaml`; only shell environment
variables and user-global YAML can select the delegate.

Before trusting any downloaded binary, verify its checksum against the release `checksums.txt`.

The install scripts verify release checksums before install. For manual installs, do this verification yourself before first run.

On macOS, `scripts/install.sh` preserves the downloaded signature by default. Local ad-hoc re-signing is explicit opt-in via `BEADS_INSTALL_RESIGN_MACOS=1`.

See [docs/reference/antivirus.md](docs/reference/antivirus.md) for Windows AV false-positive guidance and verification workflow.

## 💾 Storage Modes

Beads uses [Dolt](https://github.com/dolthub/dolt) as its database. Two modes:

- **Embedded (default)** — `bd init`. Dolt runs in-process, data lives in
  `.beads/embeddeddolt/`, single writer. Recommended for most users.
- **Server** — `bd init --server`. Connects to an external `dolt sql-server`
  for multiple concurrent writers; data lives in `.beads/dolt/`.

Cross-machine sync uses `bd dolt push` / `bd dolt pull` against
`refs/dolt/data` on your git remote; `.beads/issues.jsonl` is an export for
viewers and interchange, not the source of truth or a backup. Back up and
migrate between modes with `bd backup`; reclaim space with `bd prune` /
`bd purge`.

Full detail — connection flags, sockets, maintenance, backup, and migration —
in the [Dolt backend guide](docs/architecture/dolt.md).

### Schema Version Guard

`bd` checks the database schema version at open time. If the database has been
migrated by a newer binary and an older binary tries to open it, `bd` exits
with an actionable error rather than issuing queries that fail with cryptic SQL
errors:

````
schema version mismatch: database is at v45, binary knows up to v42 (3 migrations ahead)

  Your bd binary is stale. Queries for dropped or renamed columns will fail
  with cryptic SQL errors (e.g. "column X could not be found in any table in scope").

  Rebuild from main:
    CGO_ENABLED=0 go build -tags gms_pure_go ./cmd/bd

  Or install the latest release:
    CGO_ENABLED=0 go install -tags gms_pure_go github.com/steveyegge/beads/cmd/bd@latest

  To proceed despite the risk (some read commands may still work):
    BD_IGNORE_SCHEMA_SKEW=1 bd <command>
    bd --ignore-schema-skew <command>
````

**When this fires:** only when the database schema is *ahead* of the binary
(a newer binary migrated the database; this binary doesn't know those
migrations). Normal upgrades, where the binary migrates the database forward,
are unaffected. The check runs whenever a store opens: embedded, server mode,
a proxied-server workspace, and `bd serve` at startup. A `bd serve` that was
already running when a newer `bd` migrated the database keeps serving until it
is restarted, and proxied `--dry-run`/`--inspect` previews don't check, so
restart long-running servers after migrating with a newer `bd`.

**Escape hatch:** `BD_IGNORE_SCHEMA_SKEW=1` (or `--ignore-schema-skew`) bypasses
the guard with a warning on stderr. Use this only if you know the forward
migrations are additive and safe for your specific workload.

## 🔌 HTTP Backend (experimental)

For a disposable workspace start `bd serve --protocol bdp --addr 127.0.0.1:12345`.
From a separate client workspace run `bd connect http://127.0.0.1:12345`.
BDP discovery is served at the root. The old `/v-bdp` prefix remains an alias.
Connect tries v0 first and selects BDP if the service offers BDP instead.
With `bd serve --protocol both`, pass `--protocol bdp` to `bd connect` to
choose BDP explicitly.

For isolated RC7 generic storage experiments, see the [adapter setup and limitations](internal/bdpbead/README.md). For the dedicated Issue workflow, see [claiming, deferring and releasing work](internal/bdpbead/issue-cutover.md#connected-cli). Set `BEADS_ACTOR` for claim operations. Use `bd stats` for queue totals and `bd package issue context --assignee NAME` for the projected working set. Bare `bd context` remains local. In this profile `bd reclaim` releases expired local claims and returns the affected Issues. Use a separate workspace for the OSS pilot.

On a BDP-only connection with `BD_EXPERIMENTAL_GENERIC_SNAPSHOT=builtin:rc7`,
native Memory, label and comment commands require matching installed members.
For example, `bd remember "Release notes" --key notes` stores the text as
content, and `bd label add demo-a demo-b red,blue` applies both labels to
both targets. Use `bd label remove demo-a demo-b --prefix team:` for literal
prefix removal. Projected array flags accept one CSV record per occurrence.
For example, `bd package annotation label add --refs demo-a,demo-b --labels red,blue --labels '"one,two"'`
adds three labels to each target. A positional value containing a comma
stays one element in the projected CLI. Annotation commands print the service results, including
public IDs. The server decides whether to allow `comments add --author`.
In the dedicated Go profile, use `bd comments add demo-a "Reviewed"` and
`bd comments demo-a`. Comments have separate public IDs and appear in
append order. An explicit author must match the caller. A label application
has its own ID. Repeating an add keeps that ID. Preview a rename with
`bd label rename urgent critical --dry-run`. Use `bd label propagate demo-a urgent`
for direct children only. Memory forget still needs a compatible provider.

For the disposable Beads OSS pilot, set `BD_EXPERIMENTAL_CORE_WRITES=1`,
`BD_EXPERIMENTAL_STDLIB_READS=1` and `BD_EXPERIMENTAL_BEADS_OSS=1` on both
ends before starting the service and connecting. Try `bd provenance by-ref REF`,
`bd reflected provenance by-ref REF` or `bd package beads-oss provenance byRef REF`.
Each reads the same installed operation. The pilot supports `mol show ID --parallel`
and `gate resolve ID --reason REASON` on all three surfaces. The latter requires
an actor and closes only the gate version inspected by the service. This pilot also enables a write in
the disposable workspace. Try `bd provenance record --issue ISSUE --source pilot --kind commit --ref sample`
or use the same flags under `bd reflected provenance record` and
`bd package beads-oss provenance record`. The first event returns `inserted: true`.
Repeating the same source, issue, kind and reference returns the same event ID
with `inserted: false`. This is event deduplication. Request replay keys are unsupported. Use `bd provenance log ISSUE --kind commit`
to filter one issue's events. The server resolves abbreviated IDs on its own store. Use `label propagate PARENT LABEL` for a single transactional fan-out or
`label rename OLD NEW --dry-run` for an estimated preview. Omit the flag to
rename and report actual merge counts. Reserved `provides:` labels are refused.
The pilot includes `bd human list --status all`, `bd human stats` and
`bd todo list --all` through the same three surfaces. Use `bd graph check`, `bd state list ISSUE` and `bd statuses` to inspect cycles,
state dimensions, workflow vocabulary, gate details, merge slot availability,
molecule activity, stale molecules, wisp inventories and swarm list, status
and validation.

Tracker reads are disabled by default. Set `BD_EXPERIMENTAL_OSS_TRACKERS=github,linear`
on the service to allow those two providers. The available names are `ado`,
`github`, `gitlab`, `jira`, `linear` and `notion`. Each enabled provider exposes
`bd PROVIDER status`. Enabling a provider also permits its inventory command
where available (`bd ado projects`, `bd github repos`, `bd gitlab projects` or
`bd linear teams`). Inventory and Notion readiness checks can contact the
tracker using the service account. Enable only accounts whose results may
be shared with all callers.

The pilot catalog has 119 declarations. A service installs a subset, depending
on storage, credentials and explicit policy. Inspect the connected service with
`bd package beads-oss --help`. For example, the same operation appears as
`bd admin cleanup --dry-run`, `bd reflected admin cleanup --dry-run` and
`bd package beads-oss admin cleanup --dry-run` when enabled. Refused calls do
not retry against a local database. The CI checks for catalog installation and
projection are separate from provider-specific tests and external accounts.

Tracker writes require a trusted loopback server with `--auth-token-file`,
the provider list above, and an exact comma-separated list such as
`BD_EXPERIMENTAL_OSS_TRACKER_WRITES=github/pull,jira/pull`. Start with
`bd github pull 42 --dry-run` on a disposable repository. The service uses
its own credentials. A pull selects IDs, never arbitrary URLs. A parent
filter applies to pushes only. Azure bootstrap matching requires a pull-only
bulk operation. Azure reconciliation is refused because it can close
unselected issues. Notion setup needs a transactional provider,
`NOTION_TOKEN` and an exact `BD_EXPERIMENTAL_OSS_NOTION_TARGET`.

Use the following opt-ins only on isolated loopback workspaces. These grant
authority to callers on the service. A principal name alone does not
authenticate a person. Set the switches in the service process environment.

* `BD_EXPERIMENTAL_OSS_MAINTENANCE=admin/cleanup,prune,restore` selects
  individual operations. Prune requires a pattern or age. Restore previews
  archived content unless given `--apply`. Other choices include
  `events/prune`, `admin/compact`, `gc`, `flatten`, `compact`, `conflicts/resolve`,
  `migrate/issues`, `migrate/schema`, `migrate/sync`, `audit/record`,
  `audit/label` and `sql`. Audit requires the local audit sidecar enabled.
  SQL accepts only `SELECT 1 AS ok` and `SELECT count(*) AS total FROM issues`.
  Journaled workspaces permit only journal pruning from this list.
* History rewrites require an explicit `--force`, a clean single main branch,
  no remote refs or tags and a separate exact operator policy
  `BD_EXPERIMENTAL_OSS_HISTORY_APPLY=flatten@HEAD_HASH`,
  `compact/DAYS@HEAD_HASH`, `gc@HEAD_HASH` or `gc/full@HEAD_HASH`.
  Substitute the actual commit hash. GC also requires `--skip-decay`.
  Keep non-atomic text compaction offline.
* `BD_EXPERIMENTAL_OSS_ADMIN='{"branch":"main","operations":["vc/commit"]}'`
  selects version control, federation, backup and repository operations.
  Authorize individual member names, such as `dolt/commit`, `vc/merge`,
  `federation/status`, `sync`, `backup/sync` or `repo/sync`.
  The operator supplies `mergeFrom`, `remote`, `backup` or `repo` as appropriate.
  Use a dedicated local file remote and existing canonical directories.
  Backup restore requires `restoreInto` naming a new database. It leaves
  the live database connected and refuses overwrites.
* `BD_EXPERIMENTAL_OSS_WORKFLOW_MAINTENANCE=1` enables rename, prefix and
  blocked-state repair. Use `BD_EXPERIMENTAL_OSS_ORPHANS=1` with a standalone
  Git checkout and `BD_EXPERIMENTAL_OSS_GATE_REPO=OWNER/REPO` for gate
  discovery. Molecule writes require a transactional service.


Use `bd vc status` to read the active branch and HEAD, then
`bd diff FROM TO` to compare issues at two branch names or commit hashes.
`bd info --schema` shows the service mode, issue count, sample issue IDs
and schema details. The service only includes the issue prefix from
configuration and omits local paths. `bd federation list-peers` uses the
same remote disclosure rule as the Dolt list below.

On a trusted loopback OSS service, `BD_EXPERIMENTAL_OSS_CONFIG_SET_MANY=1`
also enables `bd config set-many types.custom=review status.custom=triage`.
This replaces the supplied lists in one transaction. Only these two database
keys accept comma-separated simple names. Duplicate keys, repeated names,
the reserved name `bdp` and `--force-git-tracked` are refused. Every writer
requires a principal. Keep this disabled on shared machines.

Set `BD_EXPERIMENTAL_OSS_BRANCHES=main,review` only on a trusted local
direct BDP service. The first name must be the active branch. Further names
authorize creation from current HEAD. An unlisted branch blocks the whole
request. `bd branch` and `bd branch review` both require a principal and
write access. Creation never checks out a branch.

Set `BD_EXPERIMENTAL_OSS_CONFIG_SHOW=1` on the service to enable
`bd config show --source database`. The public view is limited to the
issue prefix, simple custom type and status names, and the boolean
versioned history setting. Native `bd config show` also includes selected
client boolean defaults and project switches after a successful request.
It excludes client environment, Git and metadata values.

To expose `bd backup status`, set `BD_EXPERIMENTAL_OSS_BACKUP_STATUS=1`
on the service. Only the current workspace's backup state is supported.
External `backup.git-repo` destinations and unsupported proxied topologies
are refused. The service returns timestamps, commit, sync duration and
size cap status. Destination URLs, names and optional database sizes stay
local. A size scan refuses special files or more than 10,000 entries.

To enable `bd repo list`, set `BD_EXPERIMENTAL_OSS_REPO_IDS=.,alpha,beta`
on the service. The dot authorizes the default primary repository. Each
other configured repository must be a listed name starting with an ASCII
letter or digit and containing only letters, digits, hyphens or underscores.
The service reads its own `config.yaml`, never opens listed repositories
and rejects the entire list on unapproved paths or duplicate identities.

Use `bd conflicts list` to inspect issue keys and merge blockers, or
`bd conflicts show --table issues` for field differences. The pilot refuses
unscoped requests that include other tables. It also refuses details when
a requested field falls outside the issue ID, title, description, status,
type and priority. This includes `--all-fields` on a full storage row.

The pilot also supports `bd dolt remote list`,
`bd reflected dolt remote list` and `bd package beads-oss dolt remote list`.
For a populated list, set `BD_EXPERIMENTAL_OSS_REMOTE_URL` on the service
to the exact `file:///` URL of the disposable remote. The entire request is
refused if any remote is outside that allowance. This fixture uses a test
authority. Use a disposable workspace with no sensitive data.
The OSS pilot supports `swarm create ID [--coordinator NAME]`. It validates
an epic or molecule before writing. A standalone task gets a wrapper epic
in the same transaction as the swarm and both links. Use the existing epic
for a task that already has a parent. Only `--force` allows another swarm
for an existing epic. A lost response may follow a successful commit.
The OSS pilot supports `ship CAPABILITY`. Use `--dry-run` to inspect one
unique exporter. A real publication requires a closed exporter or explicit
`--force`. The command checks the exporter's version before labeling it.
The OSS pilot's `merge-slot create`, `acquire` and `release` use the serving
workspace's canonical slot. Supply `--holder` to check ownership on release.
Acquire returns an explicit `acquired` boolean. Only true grants access.
Use `merge-slot check` after contention or a lost response.
The OSS pilot accepts `duplicate ID --of CANONICAL` and
`supersede ID --with REPLACEMENT`. It resolves both IDs on the service,
then closes the source and adds its outgoing edge in a single transaction.
Self-links and conflicting existing edges leave the source unchanged.
The OSS pilot routes `todo add` and `todo done` to the installed package.
Native add carries the client's optional Git owner in request metadata.
Projected add uses only the attested actor and leaves owner unset.
Done closes each exact ID independently, preserving successful IDs in
input order. Compare the returned `closed` list with the request to detect
refusals. After a transport error, check the store before resubmitting.
The OSS pilot also accepts `human respond ID --response TEXT` and
`human dismiss ID --reason TEXT`. A response appends the structured comment
and closes the issue in one transaction. Repeating a response on a closed
issue is refused. Response bodies can also come from a client-side file.

On a BDP-only connection, `bd delete` previews by default. Use `--force` to
confirm deletion. It never implies `--cascade`, and an explicit `--dry-run`
keeps the command in preview mode even with `--force`.

The experimental Core profile installs only create, update, delete, show
and list. It disables the v0 call bridge and requires no proposed catalog.
Start an initialized disposable issue store with
`BD_EXPERIMENTAL_CORE_WRITES=1 bd serve --protocol bdp --addr 127.0.0.1:12345`.
In a fresh client directory, run `bd connect http://127.0.0.1:12345`.
Use native commands, `bd package core`, or set
`BD_EXPERIMENTAL_CORE_WRITES=1` on the client to use `bd reflected`.

Connected Core reads default to Markdown on the native, `bd package core`
and `bd reflected` command trees. Try `bd show ID` for a rendered terminal
view, `bd show ID > issue.md` to save the source, or `bd list --output-mode
markdown` to see the table source. The `text` alias uses automatic terminal
rendering. Use `--output-mode json` or `--output-mode raw` for scripts.

Single current reads request the service’s Markdown after field selection.
If the service answers with JSON, the client renders that response directly.
Pinned reads, multi-item reads and local field selection use structured data
so the client can check revisions, preserve individual errors and apply
the selection before rendering.

On this connection, `bd types` and `bd operations` read the installed
descriptors through `GET /-/types` and `GET /-/operations`. These reads
also appear under `bd package core` and `bd reflected`. Local and v0
`bd types` still list issue types. The service returns an array even when
empty, or one descriptor per line for `Accept: application/jsonl`.
Discovery uses GET only in RC6, independently of the installed package
inventory. A schema definition alone does not install a type.
This unversioned profile offers
no durable retry protection and rejects idempotency keys before dispatch.

To add the experimental Stdlib reads, set `BD_EXPERIMENTAL_STDLIB_READS=1`
alongside `BD_EXPERIMENTAL_CORE_WRITES=1` on the server. Try `bd query status=open`,
`bd count --status open` and `bd search needle`. The projected equivalents
use `bd package stdlib` or `bd reflected` and take a JSON predicate for
`--where`. The service URL selects the store. An explicit `scope` argument
is invalid. Lexical search ranks matches in string values and returns
references. Native display fetches those resources with GET. Use
`bd graph demo-one` to traverse issue dependencies through `stdlib/graph`.
On the reviewed versioned RC7 peer, native graph needs one Issue root and
reads each node at the returned revision. It checks parent and dependency
links against those revisions. Use `bd package stdlib graph demo-one` or
`bd reflected graph demo-one` for the generic graph (one outgoing hop by
default). That installation disables selectors. Native `--all` requires
additional query support and is unavailable on this peer.
The new relationship command family remains outside this profile. Currently,
grouped counts, inline search expansion and semantic search are unavailable.

- `bd show demo-one` and `bd package core show demo-one` use HTTP GET.
  Native multi-ID reads preserve input order and duplicates without promising
  a common snapshot. The disposable provider is unversioned.
- `bd list --status open` uses the native issue filters. For the generic
  inventory, use `bd package core list --limit 0`. Core list returns a single
  array. Zero or an omitted wire limit asks for every match. This provider
  rejects negative limits and limits above 1,000 before dispatch with a
  bare HTTP 400 `invalid-parameter` Problem. If an unlimited request matches
  more than 1,000 resources, the Call returns a `limit-exceeded` fault.
- For a flat walk of whole resources, request `GET /-/list?limit=2` and
  continue with the last `id.id` as the URL-encoded `after` value until the
  result is empty. Pages include system resources in byte order by full ID.
  Request `application/jsonl` for one record per line. The default JSON
  response is an array. This profile advertises the positive page limit
  under `body.basis.list.maxLimit` in `sys/capabilities`. The legacy
  profile keeps `body.core` and `/-/enumerate`. The client reads either shape.
- `bd package core delete demo-one` previews the effect. Add
  `--dryRun=false` to commit. Both `bd package` and `bd reflected` default to preview
  even when a provider omits the Core delete CLI hints. Use only with
  trusted package definitions.

The experimental Core profile exposes the scope descriptor and
`/sys/capabilities` anonymously. If bearer authentication is configured,
it still protects the installed descriptors, issue data and Calls.
Installed operations use the Model authority and the type `Operation`.
The member's own package authority identifies its contract.

Only Stdlib query offers both JSON and JSONL Call results. A JSONL Call
ends with an unterminated Reply after zero or more LF-terminated items.
An unacceptable format returns 406 before any effects. The profile is
unversioned and does not offer changes, revisions or backup transfer.
Those four HTTP primitives return 501. Use a legacy profile for legacy
backup transfer. A full JSONL download must finish cleanly before the
client emits the closing record.

On a versioned provider, `bd bdp revisions ID` reads one window. Pass its
cursor with `--cursor` and the same limit to continue. For Protocol array
responses, `bd history ID` and `bd versions ID` follow the next links on
the same resource before printing newest first. An expired cursor fails
the read. Start again to read a fresh snapshot.

When converting BDP backups to native JSONL, bd checks the closing
record and its count before returning any rows. A truncated stream or
a record after the closing line fails conversion. BDP imports accept
both a direct import report and the older acknowledgement with tallies.
For services advertising the Basis import primitive, `bd import` checks the
complete backup before upload. Current-state reports preserve `created`,
`updated` and `unchanged`, including zeroes. A partial commit exits nonzero
and includes `acceptedThrough` in JSON output. Check the destination before
retrying. On disposable dedicated stores, start the writable `builtin:rc7` server
with `BD_EXPERIMENTAL_GENERIC_IMPORT=1` to enable atomic current-state
import. The restore profile also exposes the complete Core and Stdlib
binding maps at `sys/packages/core` and `sys/packages/stdlib`. The default
profile withholds these maps when Core import is unavailable.
Use `bd import --dry-run snapshot.jsonl --json` before applying
with `bd import snapshot.jsonl --json`. The default stops on the first
conflict. When the service advertises Core import, preview the same file with
`bd package core import --records snapshot.jsonl --dryRun` or
`bd reflected import --records - --dryRun < snapshot.jsonl`. Omitting
`--dryRun` applies the import. Use `--conflict skip` to leave conflicting
records untouched or `--conflict replace` to overwrite supported records.
A completed skip prints the JSON report, including skipped positions,
and exits successfully. Restored replies must refer to a comment on the
same target. Parent comments may follow replies in the file. The service
requires a matching principal for comment imports. The CLI does not
supply comment attribution for backups.
Check the target before retrying an
interrupted upload.
History, foreign identities and source provenance are unsupported. Do
not use this experimental mode for disaster recovery.

With the RC7 Annotation package installed, `bd label list ID --json`
lists the names of live Label applications for that target using Core list.
It requires type and comparison filters. It never derives IDs from names.

Run `bd package --help` to browse the connected service's `sys/packages`.
The path after `package` names the package and operation, including any nested
segments. Try `bd package issue dep --help` and `bd package stdlib list --json`.
Unavailable members are listed for discovery and refuse execution locally.

> **Superseded — `proposed.lumen.md` and its generated catalogs.**
> Use Core, Stdlib, Issue, Annotation and Memory for current contracts.
> The byte-locked vendor snapshot and the test fixtures under
> `internal/httpapi/bdpcatalog/proposed` preserve earlier behavior for comparison.

The production binary has retired the `BD_EXPERIMENTAL_PROPOSED=1`
switch. Unset it before running either the client or the server. Stale
launch scripts fail before workspace selection. Only the Bazel compatibility
fixtures include the frozen proposal. Those tests still compare native and
projected commands against the old contract separately from RC7.

The earlier local projection experiment uses `BD_EXPERIMENTAL_ASDESIRED=1`
separately. Its tests exercise a different catalog.

Run `bd reflected --help` for the live command tree,
`bd reflected dep --help` for a dependency group when offered, and
`bd reflect --commands` for its operation bindings. The client asks the
connected service for declarations on every invocation. It uses the
operation address, signature and CLI metadata to build the command, sends
the typed arguments to the service and renders the returned value generically.
Use `--json` for the value as JSON. Discovery failures stop the command.
Preview-only operations are unavailable for execution.

The available commands depend on the service. For example, try
`bd reflected ready` on a service offering ready work or
`bd reflected list` on one offering a resource list. Use the command's
`--help` to inspect the parameters before issuing a write.

The client accepts whole operation beads and the older CLI declarations under
`urn:beads:cli:reflected`. Whole beads supply the operation address in
`id.id`, the signature in `body.signature` and placement in
`metadata.extern.cli`. In the older format, a bound member such as
`bd/list` accepts a call at `POST /v-bdp/sys/packages/bd/list/-/call`.

### Local parity experiment

`bd asdesired` retains the earlier local catalog projection for comparing
native command behavior against the
connect cases in `backend/http/testdata/connect_front_door.yaml`. It can share
native handlers and formatters. The examples below apply to this experiment.
Use separate disposable workspaces with identical initial data for write
comparisons to avoid applying a change twice.

The CLI parameter overlay in `cmd/bd/asdesired.parameters.json` describes
command-local flags. A matching parser does not guarantee that the server
can honor every combination. Cursor continuation, historical reads and
remote claim leases have restrictions. Use a disposable workspace for writes,
especially cleanup commands. Prefer `--dry-run` where available.

| Current CLI | Projected CLI |
| --- | --- |
| `bd label add ID LABEL --json` | `bd asdesired label add ID LABEL --json` |
| `bd label remove ID LABEL --json` | `bd asdesired label remove ID LABEL --json` |
| `bd comment ID TEXT --json` | `bd asdesired comment ID TEXT --json` |
| `bd comments add ID TEXT --json` | `bd asdesired comments add ID TEXT --json` |
| `bd label list ID --json` | `bd asdesired label list ID --json` |
| `bd dep add SOURCE TARGET --json` | `bd asdesired dep add SOURCE TARGET --json` |
| `bd link SOURCE TARGET --json` | `bd asdesired link SOURCE TARGET --json` |
| `bd dep remove SOURCE TARGET --json` | `bd asdesired dep remove SOURCE TARGET --json` |
| `bd heartbeat ID --json` | `bd asdesired heartbeat ID --json` |
| `bd set-state ID DIMENSION=VALUE [--reason TEXT] --json` | `bd asdesired set-state ID DIMENSION=VALUE [--reason TEXT] --json` |
| `bd state ID DIMENSION --json` | `bd asdesired state ID DIMENSION --json` |
| `bd comments ID --json` | `bd asdesired comments ID --json` |
| `bd forget KEY --json` | `bd asdesired forget KEY --json` |
| `bd recall KEY --json` | `bd asdesired recall KEY --json` |
| `bd types --json` | `bd asdesired types --json` |
| `bd ping --json` | `bd asdesired ping --json` |
| `bd config get KEY --json` | `bd asdesired config get KEY --json` |
| `bd config set KEY VALUE --json` | `bd asdesired config set KEY VALUE --json` |
| `bd config unset KEY --json` | `bd asdesired config unset KEY --json` |
| `bd config list --json` | `bd asdesired config list --json` |
| `bd mol progress ID --json` | `bd asdesired mol progress ID --json` |
| `bd status --json` | `bd asdesired status --json` |
| `bd count [--include-ephemeral] --json` | `bd asdesired count [--include-ephemeral] --json` |

Use full, unversioned issue IDs and literal memory keys. Label edits accept
one issue and one label at a time. Quote multiword comment text as a single
argument. Both parsers reject the reserved issue IDs `list`, `add`, `rm` and
`delete` on comment writes. To read comments, use `comments ID`. Both parsers
write to the connected project. `forget` and `dep remove`
require `--json` because the deletion result omits the previous memory text and
issue titles. Use exact local issue IDs for both ends of a dependency.
For `dep add` and `link` use two positional IDs, the default `blocks` type
and `--json`. The second issue blocks the first.
`heartbeat` uses the server's default lease length and refuses `--ttl`.

The default `status` summary requires every issue to be open, in progress,
closed or deferred. Other statuses make the breakdown incomplete, so the
server refuses that request.

Configuration commands cover database settings only. For `config set`, use a
lowercase key without surrounding whitespace and a nonempty value. Protected
keys and the versioned history switch are excluded. If any requested value is
withheld or empty, the whole request fails because the catalog requires a value
for each key. Both forms of `config unset` also clear the matching local
config.yaml entry after the server confirms deletion or absence. Servers
without an exact deletion count refuse the operation before writing.

The experiment blocks implicit fallback to the v0 bridge for data operations. Other
commands may fail while it is enabled. Unset the variable to restore the
default BDP behavior. The separate `bd asbuilt` tree reflects v0 operations.

A workspace can also talk to a remote `bd serve` over HTTP instead of opening
a local Dolt database — useful for a thin client against a shared server, or
for embedding beads in another program as a library.

```bash
# Point this workspace at a server (verifies the server first; writes nothing on failure)
bd connect https://bd.example.com --expect-project-id my-project

# The everyday commands work the same way: create, show, list, update, close,
# dependencies (including `bd dep tree`), comments, ready/count queries, and
# batch apply all round-trip over the wire with the same semantics as a local
# database. So does `bd ready --claim`, except against an older server or while
# any issue holds an unsatisfied external ref: then it lists and claims in two
# steps rather than one transaction (ledger row L14, linked below).
bd create "Fix auth bug" -p 1 -t bug
bd ready --json
bd close bd-a1b2 "Fixed"

# Loopback needs no TLS
bd connect http://127.0.0.1:8080

# Forget the server and restore this workspace's previous backend selection
bd connect --clear
```

HTTP mode is not a byte-for-byte mirror of local mode, though: some
operations are knowingly refused (the wire has no way to express them) or
degrade to a different-but-not-misreadable behavior (for example, a few
unbounded listing shapes lose single-query snapshot isolation and instead
walk the server page by page). Every one of these is a deliberate, tested
row, never a silent gap — see
[`engdocs/design/http-divergence-ledger.md`](engdocs/design/http-divergence-ledger.md)
for the full, generated list of what differs and why before depending on an
HTTP-backed workspace for a workflow you haven't checked against it. One
refusal to know up front: `bd close --claim-next` needs a server that
advertises `issues.batchClose.claimNext` and applies the external-dependency
policy itself (`policy.external_dependencies`), as a current `bd serve` does.
Against any other server it closes nothing; close without it, then run
`bd ready --claim`. The token does not fix the claim's order: a current
`bd serve` claims in `priority` order, as local bd does, while bd-enterprise
builds without their claim-order fix, the hosted Beads Cloud among them until
its next upgrade, claim in `hybrid` order.

[Cross-repo dependencies](docs/core-concepts/dependencies.md#cross-repo-dependencies)
keep their policy over HTTP. The client resolves each `external:` reference
against its own `external_projects` configuration. `bd dep tree` shows the
reference as a leaf, and while it is unsatisfied the issue stays out of
`bd ready` and `bd ready --claim`, and `bd close` refuses it without
`--force`. A server that advertises enforcing that policy itself is trusted
to do so instead.

Three CLI-level differences are worth knowing up front:

- IDs resolve exactly: an abbreviated id is not expanded (the wire has no
  substring search), and a missing id is reported as not found after one
  lookup.
- `bd update -s closed` records `closed_by_session` (from `--session`,
  `CLAUDE_SESSION_ID` or `CLAUDE_CODE_SESSION_ID`) against a server that
  advertises `issues.update.closedBySession`. Older servers, and Beads Cloud
  today, cannot take it: there bd omits the session with a notice on stderr
  and the close itself happens as usual. `bd close` records the session
  everywhere. `bd reopen`'s history entry carries the server's own label.
- Contributor auto-routing (`routing.*` settings) is read from local
  `config.yaml` / environment only, never from the server's settings: its
  targets are local paths.

`bd connect` writes two things on success: `.beads/metadata.json` gets
`"backend": "http"`, and a per-user, never-git-tracked sidecar
(`.beads/http_target.json`) records the server URL and pinned project id. It
never writes a credential to disk. A bearer credential, if the server
requires one, comes from `BEADS_HTTP_TOKEN=host[:port]=<token>`, then
`BEADS_HTTP_TOKEN_COMMAND=host[:port]=<command>` (a helper that prints a
token), then the credentials file, then no credential at all. Both variables
must name the server they are for (a pattern without a port matches that
host on any port); a bare value is refused, because it would be sent to
whatever server the workspace's `http_target.json` names. Connecting to a
non-loopback server over plain `http://` is refused by default (a bearer
credential would cross the network unencrypted) — pass `--allow-plaintext` to
override, or use `https://`. Switching a workspace that already selects a
different backend needs `--force`.

Each read (a GET, or the POST batch get) gives its first attempt 15s, from
when the request is sent, to get the server's response headers
(`BEADS_HTTP_RESPONSE_HEADER_TIMEOUT`: a duration such as `30s`, a number of
seconds, or `off`). A read whose headers do not arrive in time, or whose
connection is reset, is retried once on another connection, and each retry
is logged to stderr with its count. The retry has no header timer, but it
runs on what is left of the 60s bound on the whole request, counted from
when the first attempt was sent: a slow but healthy read still finishes if
the retry's headers and body together fit in that remainder (about 45s after
a header timeout), and one that needs longer now fails at 60s. The header
timer never cuts off a body that is still streaming; the 60s bound still
does. The events:watch stream's connect gets neither the header timer nor
the retry. On Windows a reset connection is retried only when it surfaces as
an early EOF, because the check matches the Unix reset error (`ECONNRESET`),
which a Windows reset (`WSAECONNRESET`) is not. A write gets no
header timer (the server answers a write only after it commits, so a large
one can be slow and healthy) and is never retried; if the 60s bound expires
after it was sent but before its headers, it fails with an error naming the
server's host, because it may or may not have been applied. A batch apply of
more than 100 items (a large `bd create --graph` plan, say) gets 6 minutes
instead of 60s, because `bd serve` gives such a request its
`--large-apply-ceiling` (5 minutes by default) and finishes it even after the
client has given up. A server whose ceiling is raised past about 5m15s can
still outlast the client. A dial or TLS timeout stays a plain connection
error, since the server never saw the request, and a connect that fails says
so: it names the address that refused the connection (nothing listening) or
never answered (a filtered port or a down host, after the dialer's 30s), or
the host name that did not resolve. `off` turns off only the
header timer: a reset read is still retried, and a write's timeout is still
reported as above.

Whether the server applies bd's external-dependency policy itself (the
`policy.external_dependencies` capability) is remembered for 5 minutes per
server URL and pinned project, in `beads/http-policy/` under the user cache
directory, so `bd ready` does not fetch the server's context before every
listing just to learn it. `BEADS_HTTP_POLICY_CACHE_TTL` sets that window (a
duration such as `1m`, a number of seconds, or `off`); a server restarted
with a different composition is seen once it passes. Claims and closes never
use the cached answer: they ask the server, since a stale one could skip the
client-side refusal of externally blocked work. A workspace connected without
a project pin is not cached.

`bd search`, `bd show --current` and `bd recompute-blocked` work over HTTP
too, each in its own way. `bd search` asks the server's listing with its text (`q`, behind the `issues.list.search` capability) and
refuses before dialing against a server that does not advertise it. `bd list
--no-assignee`, `--title` and `--id` likewise ride the listing's
`no_assignee`, `title` and repeatable `id`, each behind its own capability
(`issues.list.noAssignee`, `issues.list.title`, `issues.list.ids`), and the
rest of `bd list`'s filters (`--updated-*`, `--closed-*`, `--defer-*`,
`--due-*`, `--priority*`, the text and external-ref matches, `--spec`,
`--label-pattern`/`--label-regex`, `--exclude-type`, `--no-parent`,
`--no-labels`, `--empty-description`, `--pinned`/`--no-pinned`,
`--deferred`, `--overdue`, `--mol-type`, `--wisp-type`) ride it behind one
capability, `issues.list.filters`. Time bounds are resolved on the client as
they are locally; `--overdue` compares against the server's clock. The
default `--parent` tree view does not carry those filters yet and refuses one
rather than drop it; `--flat` or `--json` applies them to the parent's direct
children (not its whole subtree).
`bd show --current` finds the actor's in-progress or hooked issue through the
server's boolean query. `bd recompute-blocked` is a no-op that exits 0: the
server maintains `is_blocked` on every write, and repairing a stale flag is
done in the server's own workspace (`--json` reports
`{"rows_corrected": 0, "rows_abstained": 0, "maintained_by": "server"}`).

An embedding program that links beads as a library rather than running
`cmd/bd` registers this backend itself through the public
[`backend/http`](backend/http) package (`bdhttp.Register`), and can open a
workspace with a credential scoped to one caller via
`beads.OpenBestAvailableWith` — see that package's doc comment for the
multi-tenant case. This surface is EXPERIMENTAL: pin an exact beads version.

## 🧹 Compacting Claude Rules

`bd rules audit` scans `.claude/rules/*.md` for contradictions and
near-duplicates; `bd rules compact` merges related rules into one composite.

```bash
bd rules compact --auto           # Preview: composite, dropped lines, backups, deletes
bd rules compact --auto --force   # Apply
```

Compact only previews unless you pass `--force`. A composite keeps only the
`**Do:**` and `**Don't:**` lines of its sources, and the preview lists every
other line it drops. Applying writes the composite, copies each source to
`<name>.md.backup`, then deletes the sources; it refuses a group whose
composite or backup path already exists. To undo a merge, delete the composite
and rename each `<name>.md.backup` back to `<name>.md`.

## 🔁 GitHub Issues Sync

`bd github sync` (and `bd github pull`/`push`) syncs the one repository named
by `github.owner` and `github.repo`, but a database can hold beads from
several repositories. In releases after v1.3.2, sync matches, fetches and
updates only beads whose issue URL points at the configured repository, so
pulling issue 1313 from a second repository creates a new bead instead of
overwriting the bead linked to the first repository's issue 1313. A
`github:<number>` ref has no repository and is always read as the configured
one. A repository you renamed or transferred keeps syncing whichever of its
names the config holds: GitHub redirects a former name to the repository, and
sync asks GitHub which repository each other name your beads link under
belongs to now (one request per name), so beads linked under the old name and
under the new one stay matched to their issues, and a pull relinks them to the
current URL. If the old name now belongs to another repository, beads still
linked under it count as another repository's: relink them
(`bd update <id> --external-ref <new-url>`), or the next pull imports their
issues again as new beads. If GitHub gives no answer to one of these requests
(any failure but a 404: an outage, a dropped connection, a rate limit, a
refused token), the command stops with an error that names the repository,
instead of syncing without knowing which beads are the configured
repository's: a sync that skipped them would move its cursor past their edits,
and a later sync could overwrite those edits with no conflict. If the failure
is temporary, run the command again. If the error names another repository
your beads link to and GitHub refuses the token for it (a 403), give the token
read access to it. If the name is a former name of the configured repository,
relinking those beads to their issues' current URLs also ends the lookup. An
issue transferred to another repository counts as that repository's: pull,
push and conflict detection leave it and its bead alone, with a warning, as a
push does for any bead linked outside the configured repository. Telling it
from an issue of a renamed repository takes the repository's current name,
which sync reads from GitHub first. If GitHub answers that request with a 404,
push and conflict detection handle the issue as the configured repository's;
any other failure stops the command, as above.

## 🌐 Community Tools

See [docs/community-tools.md](docs/community-tools.md) for a curated list of community-built UIs, extensions, and integrations—including terminal interfaces, web UIs, editor extensions, and native apps.

See [docs/related-projects.md](docs/related-projects.md) for adjacent or complementary projects that solve different problems in the same neighborhood.

## 🚀 Git-Free Usage

Beads works without git. The Dolt database is the storage backend — git
integration (hooks, repo discovery, identity) is optional.

```bash
# Initialize without git
export BEADS_DIR=/path/to/your/project/.beads
bd init --quiet --stealth

# All core commands work with zero git calls
bd create "Fix auth bug" -p 1 -t bug
bd ready --json
bd update bd-a1b2 --claim
bd prime
bd close bd-a1b2 "Fixed"
```

`BEADS_DIR` tells bd where to put the `.beads/` database directory,
bypassing git repo discovery. `--stealth` sets `no-git-ops: true` in
config, disabling bd's own git hook installation and git commands. It
does not stop Dolt network sync; set `dolt.local-only: true` for that.

This is useful for:
- **Non-git VCS** (Sapling, Jujutsu, Piper) — no `.git/` directory needed
- **Monorepos** — point `BEADS_DIR` at a specific subdirectory
- **CI/CD** — isolated task tracking without repo-level side effects
- **Evaluation/testing** — ephemeral databases in `/tmp`

## 📝 Documentation

* [Documentation site](https://beads.gascity.com/) | [Installing](docs/getting-started/installation.md) | [Sync Concepts](docs/core-concepts/sync-concepts.md) | [Agent Setup](docs/getting-started/ide-setup.md) | [Copilot CLI Setup](docs/integrations/copilot-cli.md) | [Copilot VS Code MCP](docs/integrations/github-copilot.md) | [Articles](ARTICLES.md) | [Sync Branch Mode](docs/reference/protected-branches.md) | [Troubleshooting](docs/reference/troubleshooting.md) | [FAQ](docs/reference/faq.md)
* Contributing: [CONTRIBUTING.md](CONTRIBUTING.md) (Bazel builds and tests beads: install [Bazelisk](https://github.com/bazelbuild/bazelisk), then `make test`) | [Roadmap](ROADMAP.md) | [Contributor agent instructions](AGENTS.md)
* [![Ask DeepWiki](https://deepwiki.com/badge.svg)](https://deepwiki.com/gastownhall/beads)

### Local Notion qualification

For disposable workspaces only, start a local fixture on an unprivileged
port and set `BD_EXPERIMENTAL_OSS_NOTION_FIXTURE_PORT` to that decimal port
and `NOTION_TOKEN=notion-fixture-only` in the process making Notion requests.
The client uses HTTP on 127.0.0.1 under /v1, disables redirects and proxies,
and refuses any other credential in this mode. The dummy token alone also
fails closed. Existing server authentication and tracker write permissions
still apply. Use synthetic data only.

### Gate fields in the dedicated RC7 profile

Core create and update accept a Gate body with `awaitType`, `awaitId`,
`waiters`, `timeout`, `sourceFormula` and `sourceLocation`. For example,
`"timeout": "PT15M"` represents 15 minutes. Use fixed durations, since
calendar years and months have no fixed native timeout. An empty waiter list
is preserved. Use JSON Patch remove to omit it. These edits require the
dedicated provider. They do not change the ordinary native update flags.

### Export a dedicated RC7 workspace

With the combined Issue, Annotation and Memory profile, use a connected
client and run `bd export --all --format bdp --output snapshot.jsonl`.
The installed Core member also supports `bd package core export`,
`bd reflected export`.
These commands stream the whole backup as JSONL via GET. Omit `--history`
or use `--history=false`. A request for history fails on this profile.
Explicit native `--all=false` keeps the default Issue filter, which this profile
refuses. Check the exit status before using the file. The service reads all live
durable resources in one transaction and writes them in public ID order.
The file includes whole resources and computed fields. Retired records,
installed descriptors and private storage metadata are excluded.

This profile offers current state only. The service holds the snapshot
in memory and does not support filters, pagination, history or import.
Use a fresh output path so an interrupted transfer leaves any earlier
backup intact.

### Read the installed Annotation and Memory packages

On the writable dedicated RC7 service, GET `/sys/packages/annotation`
returns the pinned Package. Resolve each name through `body.members`
and read its local ID. The map is also in Protocol and Core list results.
Only descriptors appear in the types and operations inventories.
The read-only profile withholds the map because its write operations
are unavailable. The writable profile also exposes the complete
`/sys/packages/memory` map. Issue has incomplete bindings, so its installed
members remain discoverable individually.

On the new profile, `bd forget KEY` retires that Memory, even if it has
a successor. Preview with `bd package memory forget KEY --dryRun=true`.
The default commits without cascade consent. Incoming managed links can
prevent retirement. This unversioned service rejects revision guards.

### Create only when absent on a dedicated RC7 service

Use Core update with `upsert: true`, `ifAbsent: true`, a local target ID,
a declared type and a complete initial state. A live ID fails with 412
without changing the target. An omitted or false `ifAbsent` applies normal
update semantics to a live resource. Creation accepts replace or merge
edits, with merge starting from an empty object. JSON Patch needs a live
resource. Do not combine an absence guard with a revision or predicate
guard. This unversioned workspace does not provide historical revival.

On a dedicated RC7 service, follow the Annotation package's Model import
to `/sys/packages/model`. Both read-only and writable services expose its
five BeadType bindings. Resolve each local ID through the members map.
This installation is generated from the pinned Model distribution with
`python3.11 internal/httpapi/generate_rc7_model.py` and PyYAML 6.0.5.
The compiler bundle stays unchanged. The Core import still lacks a
complete installed Package.

Dedicated RC7 Issue writes store UTC seconds in native DATETIME columns.
For fractional instants the adapter also stores the exact timestamp in
private metadata. Reads verify the native second before restoring precision.
This applies to dueAt, startedAt, closedAt and deferUntil. Existing rows
that lost precision in earlier builds cannot recover the discarded fraction.

For JSON Patch, use canonical decimal array indexes such as `/items/1`.
The path `/items/01` is valid only when `items` is an object with key
`01`. Use an empty path to replace the entire metadata object.

### Retire an Issue on a dedicated RC7 service

Preview Core delete with `dryRun: true`. A surviving Issue's dependency or
parent link blocks preview and commit, even with `cascade: true`. Unlink it
first. Deleting the source removes its outgoing links and keeps their targets.
Live labels and comments appear in the preview. Committing their retirement
requires explicit cascade consent. The service checks the full set again
inside the write transaction.

### Traverse references on a dedicated RC7 service

Use `bd graph demo-aaa --json` for an Issue component. The client requests
parent and dependency occurrences with their owner bodies in one snapshot.
A versioned peer that lacks inline selection must supply pinned nodes.

For other types, use `bd package stdlib graph demo-aaa --direction both --depth 2 --json`.
Each edge identifies its source, declared field path, JSON Pointer into that
source, and target. The service follows stored references between visible
local resources. Computed inverses do not create extra occurrences. Use
`--select '{}'` on the dedicated Go service to include entire reached resources.
The current implementation scans the visible snapshot for each traversal.

Memory reference, referenced-by and subject lists return complete resources
including computed fields. An ordinary citation survives retirement of its
target, which then drops out of live traversal.

### Release a claimed Issue

On a dedicated RC7 service, the current holder can pass `ifAssignee` on
`issue/unclaim`. A stale value returns HTTP 412 with `precondition-failed`.
A different actor who supplies the current assignee still receives HTTP 409
with `not-owner`. Both refusals leave the claim and lease intact.

### Read the dedicated RC7 inventory

The discovery root, capabilities, types and operations default to Markdown.
Ask for `application/json` to read the descriptor or the inventories in code.
Types and operations also support `application/jsonl`. Protocol List keeps
its JSON default. Point reads link back to the mounted discovery root.

When reading an installed workspace bead over HTTP, omitting `Accept`
selects Markdown. Use `Accept: application/json` for the machine-readable
representation. An explicit `*/*` also selects JSON. Projection applies
before rendering, and validators are specific to the returned bytes.

Send installed RC7 Calls with `Content-Type: application/json`. A missing
or unsupported request media type returns HTTP 415 before dispatch.
Core list and Stdlib query support JSON, Markdown, JSON Lines and
server-sent events. Both advertise a finite sequence with a ProjectedResource
element schema. Their JSON results remain arrays.
Stdlib count supports JSON and Markdown. JSON is
the default. Markdown contains only the successful value. For JSON Lines
and server-sent events, wait for the final Reply before treating the result
as complete. The separate import endpoint still takes JSON Lines.

Connected native commands use the installed Issue hierarchy. For example,
`bd query 'type=task'`, `bd count --type task` and `bd search launch` read
Issues. A projected command can also read Memory and system resources.
To count only matching resources, use a wire predicate.

```sh
bd package stdlib count --where '{"kind":"cond","condition":{"kind":"is-type","type":{"type":"issue/Task"}}}' --json
bd reflected search launch --limit 5 --json
```

Connected native `bd show` and `bd list` can read visible linked resources
from the verified Issue and Annotation packages. For linked Issues,
`--json` retains the original body and adds `issueDetails` with label names
and counts. Show includes outgoing records. Use `--include-dependents`
on show for incoming records and `--include-comments` on either command
for comment bodies. List counts blocks edges even when a blocker is closed.
Each extra GET uses the same connection. The reads do not share a snapshot.
Pinned show never joins current records to historical data. Use projected
Core commands for the original resource without the native details.

Use `bd count --by-status --json` for grouped Issue counts. The installed
`groupCount` operation takes a nonempty field path and an optional predicate.
Missing and null share one bucket. A label collection is not a scalar key.

Query orders matches before applying a positive limit. Search ranks lexical
matches and returns resource references with scores. This profile supports
substring and glob matching. It refuses regex, relationship traversal via
a predicate, and inline selectors on query and search. Use graph for traversal.

In the dedicated RC7 workspace, read `sys/capabilities` for service limits.
Its type is `Capabilities` under the installed Core authority. The workspace
stores durable resources and exposes intrinsics separately. Read the two
Core type descriptors at `sys/packages/core/Capabilities` and
`sys/packages/core/Alias`. Visibility of the Alias definition alone does
not advertise alias support. Request `text/markdown` on `sys/capabilities`
for a summary. Intrinsics with no declared options appear as supported.

Core update and delete preconditions in this workspace see the same computed
fields as a whole resource read. The service checks those fields inside the
transaction for each edit, deletion preview and committed deletion.

On first connection to a BDP service advertising an operation inventory,
`bd connect` checks that inventory before calling the legacy
`asbuilt/getContext` bridge. A service without that entry can be used directly
through its packages. It cannot confirm a v0 project pin.

In this dedicated workspace, a Task with status `in_progress` can be
unassigned. To take a lease on that Task, use `bd claim ID` with an explicit
ID. The Task must have no owner or lease. Automatic selection with
`bd claim-next` continues to use the ready queue.
