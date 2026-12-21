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

## Named services (experimental)

Use a personal name for a service without running `bd init`. Names and the
default live in your user-level bd config. Registering a name leaves your
workspace, Dolt remotes and federation peers alone.

```sh
bd remote add east https://east.example.com/v-bdp
bd connect https://west.example.com/v-bdp --name west --default
bd remote list
bd remote show east
bd -R east --help
bd show //east/id1@r7
bd -R east show id1 --output-mode json
bd remote east show id1    # if east projects a show command
bd remote default east
bd remote remove west
bd remote default --clear
```

`remote add` is offline. Use `bd remote add NAME URL --default` to register
a name and set the fallback together. First use verifies the endpoint and remembers the
protocol. Supply `--protocol bdp` or `--protocol v0` to choose one explicitly.
`connect URL --name NAME` verifies before saving a new name. Add `--default`
to use it where no workspace is selected. Plain `connect URL` still attaches
the current workspace.

To use built-in commands against an existing workspace or live Dolt database,
register a direct address. Use an absolute workspace path and an explicit SQL
port. Keep passwords out of URLs.

```sh
bd remote add work workspace:///Users/me/project
bd remote add sql dolt://127.0.0.1:13307/tasks
bd -R work list
bd remote sql show tasks-123
bd show //work/local-456
```

These names select live data. Writes affect that workspace or database.
Direct addresses stay local to the client and cannot be passed as BDP scope
URLs. Dolt sync destinations such as `file://` remain under `bd dolt remote`.

### Inspect an OAuth service

Run `bd auth discover east` or `bd auth discover https://api.example.org/tasks`
to inspect public RFC 9728 metadata as JSON. Use the exact HTTPS resource
identifier, including any trailing slash. The command sends no service
credentials, refuses redirects and checks the returned resource identifier.
The reported issuers, scopes and DPoP settings are advertisements. Discovery
does not establish trust, sign in, enforce proof policy or change local state.

### Use two accounts on one HTTP service

Register two names for the same base URL. Enter each bearer at the hidden
prompt to save it in the OS keyring. Choose different account labels to
keep the credentials separate.

```sh
bd remote add work https://example.org/tasks
bd remote add personal https://example.org/tasks
bd login work --account office
bd login personal --account home
bd auth status work
bd show //work/42 //personal/42 --output-mode json
```

Use `bd login https://example.org/tasks --account office` to select an
account for that URL wherever a name has no account of its own. For CI,
`bd login work --account ci --token-env BD_TOKEN_WORK` saves only the
variable name. Supply the variable at login and on each subsequent command.

`bd auth switch work --account home` selects an existing login.
`bd logout work` removes that URL and account's local credential for **all**
names using it. Those names must sign in again or switch accounts.
[Remote authentication design](engdocs/design/remote-auth.md) covers the
lookup rules and limitations.

### Select a service

On a BDP service without issue typing that advertises a safe `stdlib/list`,
plain `bd list` shows the service's resource page. Explicit filters still
require service support.

Set `BD_REMOTE` to a saved name to route built-in commands for a script or
shell session. For example, `BD_REMOTE=west bd list` uses west for one command
without changing the directory connection or user default. A qualified
`//NAME/ID` selects that read. Explicit selectors such as `-R` or `-C` take
precedence over `BD_REMOTE`, which in turn wins over workspace environment
settings, directory discovery and the user fallback. An unknown name stops
the command. Use `unset BD_REMOTE` to resume normal discovery.

For BDP, `bd -R NAME …` and `bd --remote NAME …` are shortcuts for
`bd remote NAME …`, including projected help. For v0, `-R` selects the
endpoint for a built-in command. Relative IDs belong to the selected service.
In `bd show //east/id1 //west/id2@r7` each prefix selects just that read.
In other projected reference arguments, `//NAME/ID` supplies a scope URL
without changing where the operation runs. Projected commands support
`--output-mode text|json|raw|markdown`. For multiple qualified reads,
JSON and raw output are arrays in operand order. The client handles its
global flags locally. For example, if the service declares an operation
parameter named `actor`, use `--param-actor` for that parameter and
`--actor` for the client actor.
Use `bd remote default` to inspect the fallback. Use `bd remote remove NAME --force`
to remove the current default and clear the fallback in one step. Removing a
name leaves the service and its data intact. Existing clone and sync flags retain their own meanings.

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

Run `bd package --help` to browse the connected service's `sys/packages`.
The path after `package` names the package and operation, including any nested
segments. Try `bd package issue dep --help` and `bd package stdlib list --json`.
Unavailable members are listed for discovery and refuse execution locally.

For the experimental native routing and reflected CLI, set
`BD_EXPERIMENTAL_ASDESIRED=1`.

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
never writes a credential to disk. If you selected an account for this
exact URL with `bd login`, the connection uses only that account. A missing
credential stops the request. Without a selected account, bd checks
`BEADS_HTTP_TOKEN=host[:port]=<token>`, then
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
