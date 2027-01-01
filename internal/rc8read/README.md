## Ordinary BDP listener

`bd serve --protocol bdp` opens one previously provisioned local journal.
Both supported installations serve the 0.2.3-rc.8.1.3 kernel.
A catalog consisting of the two bytes `[]` binds an empty journal at
position zero. It has empty inventories and offers neither Call nor Import.
The other supported catalog installs Core and one closed record extension.
A missing or invalid installation always stops startup. Clients should check capabilities for intrinsic
routes and the Operations inventory for installed members. The server does
not install asbuilt, translate native issue commands, or initialize a store.
Default v0 and `--protocol both` retain their original services.

This profile requires native records with properties in declaration order.
To regenerate the Model and Core catalog, use Python 3.11 with PyYAML and
run `python3 internal/rc8read/render_catalog.py PATH_TO_BDP` from the repository
root. Use BDP commit `55ee8243499dbd1008488333eda929a7bad5044d`. The renderer
checks the combined manifest before reading its declarations. The embedded
catalog alone does not provision the extension.

In the provisioned directory set `BEADS_BDP_SERVICE` to the absolute path
of a trusted, operator-owned JSON file outside the data directory. It has
the following fields.

| Field | Required value |
| --- | --- |
| directory | Absolute path of the dedicated working directory |
| epoch | Exact string recorded at provisioning |
| doltPort | Integer port of the dedicated anonymous loopback Dolt server |
| catalog | Absolute path of the independently approved local installation JSON |
| sha256 | Lowercase SHA-256 of those exact bytes |
| mount | Optional `/v-bdp/` (default) or `/` |

Keep the configuration, its parent directories and catalog under operator
control. Obtain the digest and epoch independently of HTTP discovery.
No credentials, host overrides, native .beads directory or shared database
are supported. Every local process with access to the port can read and
write the installed data. Use only isolated disposable data.

Use the existing `--addr 127.0.0.1:0` default or a dedicated loopback
port. Read the mounted URL from stdout. Stop with Ctrl-C before reopening
the same journal. A missing marker or failed identity check stops startup.
There is no automatic provisioning or repair.

The listener uses `no-store` and issues no entity tags. A successful
finite GET with `If-None-Match: *` returns a bodyless 304 without new
Call correlation headers. Conditional Changes SSE requests return 400
before the stream opens, even when the caller supplies a limit.

# Disposable indexed HTTP read rehearsal

This package exercises the first read-only prerequisite in
[BDP #1314](https://github.com/gastownhall/bdp/issues/1314#issuecomment-8075952731).
It uses the [RC8.1 wire contract](https://github.com/gastownhall/bdp/blob/4ea876c2472d4c4d97ec3431a1917428a999af41/specs/src/protocol.lumen.md)
for a bounded JSON exercise. Both rehearsal entrypoints belong exclusively to the test executable.
Build it in the checkout before using the isolated examples below.

```sh
bazel build //internal/rc8read:rc8read_unit_test
TEST_BIN="$PWD/bazel-bin/internal/rc8read/rc8read_unit_test_/rc8read_unit_test"
```

These exercises provide regression evidence only. They do not exercise shipping bd.

Run from the checkout with Bazel and the local Dolt server test prerequisites
in [TESTING.md](../../engdocs/TESTING.md).

```sh
bazel test //internal/bdpbead:bdpbead_test //internal/rc8read:rc8read_test \
  --config=doltserver --test_output=all
```

Look for both TestGenericIndexServer and TestIndexedHTTP passing without skips.
The test seeds a temporary database, closes the writer, opens a read-only
server store and acquires the exclusive workspace gate. Each listener uses
its actual loopback address. The only mounts tested are / and /v-bdp/.

The anonymous fixture exposes nodes/2 and nodes/4. It hides rows before and
between them. A one-item page under a two-item limit must have both visible
results in order across two requests. The test counts hydration and inventory
calls, closes the pinned connection before Show and List, and checks that each
fails with 503. Only a later request may rebuild. Closing the reader prevents
that recovery. The persistent database hash must stay unchanged.

## Optional Rust peer

Set PEER_BIN to a trusted local directory containing a compatible bdp
executable with the same opt-in syntax and exact RC8.1 wire version.
The earlier RC8 peer at 023bdbb0 is incompatible. The test gives each peer a temporary
home and passes an explicit scope for discovery, Show, List and page retrieval.

```sh
for rows in 105 10000; do
  bazel test //internal/rc8read:rc8read_test --config=doltserver \
    --test_env=PATH="$PEER_BIN:$PATH" --test_env=BDP_TEST_RC8_PEER=1 \
    --test_env=BDP_TEST_ROWS="$rows" --test_output=all || exit 1
done
```

The log includes method, path, version, requested format and peer responses.
Expect eight bdp invocations per listener pair. Check the two warm samples for eight
hydrations and zero inventory scans each. This counts adapter calls, not
physical SQL rows examined. The cold build reads the complete inventory.

## Reciprocal binary test

Build from the checkout. Set PEER_BIN as above. TestNoteListener provisions
a disposable server-mode Dolt database, starts the test executable once for each
mount, and runs both clients against it. It checks the database hash after
shutdown. To run with only the test executable, omit BDP_TEST_RC8_PEER and the PEER_BIN path.

```sh
bazel test //internal/rc8read:rc8read_test --config=doltserver \
  --test_env=PATH="$PEER_BIN:$PATH" \
  --test_env=BDP_TEST_BD=1 --test_env=BDP_TEST_RC8_PEER=1 --test_output=all
```

The explicit server invocation is `"$TEST_BIN" --rc8-read serve --mount /v-bdp/`
(or `/`). It prints a loopback URL including the trailing slash. Run it only
inside a preprovisioned test directory matching TestNoteListener. The test
creates .beads/metadata.json for a local root connection on a dedicated TCP
port, database rc8read, workspace marker generic-v1:rc8read-v1 and Note rows
with authority urn:test:rc8read. The body requires a string title and a
boolean public. Only public rows are returned. Do not point this anonymous
listener at real data. Stop it with Ctrl-C.

With BASE set to a running listener URL, the commands below discover the
scope before each read. The client accepts a numeric loopback address and
an explicit port. It ignores saved connections and refuses redirects.
Supply NEXT exactly as returned in the first page.

```sh
"$TEST_BIN" --rc8-read --scope "$BASE" scope
"$TEST_BIN" --rc8-read --scope "$BASE" types
"$TEST_BIN" --rc8-read --scope "$BASE" operations
"$TEST_BIN" --rc8-read --scope "$BASE" show nodes/2
"$TEST_BIN" --rc8-read --scope "$BASE" list --include-system
"$TEST_BIN" --rc8-read --scope "$BASE" list --limit 2 --page-size 1
"$TEST_BIN" --rc8-read --scope "$BASE" page "$NEXT"
```

TestNoteListener has six ordinary visible rows including bdp/notes,
notes/sys/x and sysadmin/x. Only IDs starting with lowercase sys/ are
excluded from ordinary List. The positive switch includes sys/public in
the same ordered walk. It cannot reveal sys/hidden. Show can read
sys/public directly. Repeat the switch to check a local usage refusal.
A single hyphen segment is invalid even when encoded. To show a literal
percent sequence like b/%2D, pass it verbatim to the CLI.

The Note listener uses unversioned reusable IDs. The opt-in client can
also read current values from permanent scopes. It requires an explicit
provenance boolean and accepts versioned scopes only with permanent IDs
and provenance enabled. It preserves returned revision tokens without
requesting historical reads. The client requires Show and List, plus the
requested inventory for Types or Operations. It expects exact wire version
0.2.3-rc.8.1 and JSON responses at most 8 MiB. Usage errors exit 1, HTTP
Problems exit 4 and invalid or incomplete responses exit 5.
A missing or null body invalidates the whole current read, including a
List page. False, zero and nested nulls remain intact.

## Boundaries

The test owns its synthetic inputs and anonymous visibility policy. Keep the
database immutable while the reader is open. The workspace gate coordinates
participants using the same workspace directory. It cannot exclude arbitrary
external SQL writers or other paths to the database.

Discovery has empty type and operation inventories. Page handles are scoped to
one listener and live in memory. The only read examples here are JSON, local
stored Show, List with a limit, and explicit JSON pages. No alternate model,
installed operations, writes, auth, browser rendering, historical reads,
general predicates, native client fallback, or release claim is included.

For a boundary check, add `--test_env=BDP_TEST_ROWS=1002` to the test
command above. Omitted and zero limits allow a paged walk past 1,000 rows.
A single unpaged response that would exceed 1,000 rows fails with 422.
An explicit limit above 1,000 fails with 400.

## Separate writable workspace rehearsal

Only a **leading** `--rc811-workspace` selects the dedicated
[RC8.1.3 profile](https://github.com/gastownhall/bdp/blob/55ee8243499dbd1008488333eda929a7bad5044d/specs/src/protocol.lumen.md).
It uses a fresh anonymous loopback Dolt server, a fresh private working
directory and an independently verified installation. Never point it at
a native store, a shared database server or an existing workspace.

Supply the complete installation as a regular local JSON file in
`BD_RC811_CATALOG` and its independently approved lowercase SHA-256 in
`BD_RC811_CATALOG_SHA256`. The embedded Model and Core records are the
fixed subset. A separate validated record extension supplies the writable
type. Never trust a file or digest supplied by the peer. From the dedicated
directory, initialize once and serve using the same installation on reopen.

```sh
"$TEST_BIN" --rc811-workspace init "$DOLT_PORT" --confirm
"$TEST_BIN" --rc811-workspace serve "$DOLT_PORT" /v-bdp/ --confirm
```

Use the printed loopback URL including its trailing slash in another shell.
The root mount is also supported. For example, inspect both discovery
documents and compare the intrinsic and verified installed List routes.

```sh
"$TEST_BIN" --rc811-workspace --scope "$BASE" scope
"$TEST_BIN" --rc811-workspace --scope "$BASE" list --limit 2
"$TEST_BIN" --rc811-workspace --scope "$BASE" core list --get --limit 2
```

This client consumes bounded JSON documents and finite JSON Lines files.
Create, Update and direct Invoke require explicit confirmation. Delete
defaults to preview. Execution needs both `--dry-run=false` and `--confirm`.
Import requires `--dry-run` or `--commit` and reads a current backup from
standard input. After an unknown outcome inspect durable state before
deciding on another request. Stop the listener before stopping its dedicated
Dolt process. Clean up only the disposable directories you created.

### Independently approved installed Core

For an alternate installation put `--core-map FILE --core-map-sha256 SHA256`
after `--scope BASE` and before `core`. Verify the complete JSON file and
digest independently of the listener. The file binds the exact `scope`,
the pinned combined `manifest` digest and an `installation` array with
both Packages, their pinned definitions and all member records.

Alongside bound documents the client accepts the exact paired Model and
Core source files at BDP 55ee8243. Concatenate each package in manifest
order with original front matter and one additional LF between files.
The approved map supplies the authorities, pinned Model import, member
addresses and all descriptors. Source text alone grants no authority.
The client compares both inventories, current points and available pins
before sending a Call. A computed member without a revision gets only
the current point check. Keep test receipts separate from live inputs.

If the operator map includes anonymous creation provenance on a Package
or PackageDefinition, the entire point must match, including whether
`createdAt` is present. Both creation and commit times must agree. A local
template without provenance still requires the service to supply both
`createdAt` and the anonymous creation evidence.

Before Create, Update or Delete, including a literal Invoke of one of
those members, the client requires the addressed Operation to declare
`atomic: true`. It refuses `safe: true` and malformed safety declarations.
Omitted safety means unknown. These writes always use POST. An operator
map that explicitly pins `safe: false` still requires that exact field.

### Clearing an automatically detected BDP connection

Run `bd connect --clear` in the connected workspace while no other process
edits its settings. For a current anonymous target this restores only the
previous backend value in `.beads/metadata.json` before removing
`.beads/http_target.json`. A failed save leaves the target in place.
If removal fails, the client attempts to restore the previous HTTP metadata
only while the workspace, target and staged metadata still match.
A partial-clear error means the two files require inspection before retry.
Preserve any concurrent edits. These checks do not make two file replacements
a single crash-safe transaction.

### Ordinary saved applications

In a fresh disposable client directory use `bd connect URL` with the exact
mounted service URL. Automatic current BDP selection enables whole JSON
reads and the following Core writes in that workspace. Never use a
credential or a project pin for this anonymous profile. Use synthetic data
only. Select an installed type and its exact URI from independent operator
documentation.

```sh
bd --output-format json list
bd --output-format json create --type "$TYPE" --authority "$AUTHORITY" --id demo --properties '{"title":"first"}'
bd --output-format json show demo
rev=$(bd --output-format json show demo | jq -er .id.rev)
bd --output-format json update demo --if-revision "$rev" --properties '{"title":"second"}'
bd --output-format json show "demo@$rev"
```

Here Create requests the exact ID. To request a service-allocated suffix,
replace `--id demo` with `--id-prefix notes/`. The slash is literal.
Omit both options to delegate allocation.

Use `bd list --where 'title = "second"'` to match whole resources. Repeat
`--where` or join comparisons with lowercase `and`. Each value must be JSON.
Check List limits with `bd operations`. An installed List with empty
conditions refuses predicates. Without installed List, only direct scalar
body equality on distinct keys can use intrinsic List. No local filtering
or retry without the predicate occurs.

Update merges the object and sends the revision guard once.
A stale guard is a fault with status 412 and exit 4.
Installed List and writes return the correlated Reply. Show reads a
resource directly. Never retry a write after an unknown settlement.

Use `bd list --scan --limit 2 --json` to request ascending ID order. For
the next window, pass the last decoded ID with `--after-id`, for example
`bd list --scan --after-id notes/2 --limit 2 --json`. The boundary need
not exist. Each window reads the current state. A Page continuation stays
within the original window. The installed List must support sorting and,
for a boundary, comparison. A refusal never switches to a different route.

The local RC8.1.3 provider limits logical results to 1,000 rows and each
Page to 100. Requesting more than 1,000 returns 400. A request for all
matches returns 422 when it would exceed the result ceiling, even when
paged. The CLI rejects a known excessive positive limit before dispatch.

The resolver checks current and pinned points against the embedded Model
and Core templates. A peer may omit optional help text. Its declarations
still need to match the installed signatures, identities and binding
evidence. Incomplete or inconsistent proof stops dispatch. Without a
visible member, only an available direct read is eligible. Reflected
help follows paged Operations and Package inventories before resolving
command collisions. An ambiguous binding cannot execute.

## Change log on a saved anonymous connection

Use `bd changes` for finite JSONL. Use `bd changes --output-format sse`
to follow an advertised live stream. Both commands take `--limit N` for a
positive event count. Omit the position to start at the earliest retained
event, or use `--after 0` to require complete history. To resume, supply
`--epoch E --after N` for the same authorized scope. A positive ordinal
requires its epoch. Gaps between ordinals are allowed.

The client publishes a complete JSONL window or one validated SSE frame at
a time. On interruption the client exits without retrying. Previously
written frames remain on stdout. Persist the epoch and ordinal only after
applying the associated transaction. A limit can split a transaction. If
you lose a pending prefix, resume from the last applied boundary. A lost
cursor requires a new baseline.

## Import admission

The service supports single-file current Import only with the installed
catalog. Do not send a BDP-Import-Key for this operation. That header is
reserved for the initial segmented upload, which this profile does not
offer. Invalid or misplaced keys return a bare 400 Problem. An otherwise
valid segmented upload or continuation returns 501 without allocating an
upload position or writing to the journal.

## Saved BDP deletion and retained history

On an anonymous current connection, preview a single installed Core
Delete with `bd delete ID --if-revision REV`. Only `--dry-run=false`
commits the deletion. Pass the same current revision to guard that
commit. A stale guard returns a 412 fault. Native force, batch and
cascade options are not supported by this binding. Neither verified profile
offers membership protection. The client refuses `--if-affected` locally.

Use `bd revisions ID --limit 1` for whole JSON history, oldest first.
The limit is the window size. The client follows matching history links
and validates the entire traversal before printing. Use `--after CURSOR`
for a supplied history position. Delete and Revisions also accept
`--target ID` instead of a positional ID. Use `bd show ID@REV` to read
an individual historical state, including a pinned tombstone.

## Current backups on a saved anonymous connection

In the source workspace run `bd export --output-format jsonl > current.jsonl`.
Use the file only after a successful exit. The client checks the source
scope, cut, resource identities, closing count and complete response before
writing the original JSONL. Omit `--history` or specify `--history=false`.
Omitting `--data-only` and passing `--data-only=false` both keep whole
backups. Use `--data-only` only with a service offering partial export.
The client accepts a current data-only file with an empty requirements
array and no installed resources. It refuses history and files requiring
package resolution. The same transfer flags work under `bd core export`
and `bd core import`.

In the destination workspace preview the file before committing it.

```sh
bd import --file current.jsonl --conflict=fail --dry-run=true
bd import --file current.jsonl --conflict=fail --dry-run=false
```

Import **commits by default**. With no path it reads stdin. Supply at most one path, either positional,
by `--file` or by `--input`. Use `-` for stdin. The client checks the
complete backup before sending its original bytes to the saved destination.
It never connects to a URL from the file. The destination must advertise
atomic Import. An empty kernel offers Export only.

Check the JSON report even on exit zero. The default `fail` policy stops
at the first conflict and rolls back the file. `skip` leaves conflicting
records alone. `replace` requests updates or revivals subject to service
policy. Conflict positions count resource records from one, excluding the
opening record. A preview reserves nothing. Reconcile uncertain results
at the destination before attempting another import.

Only single-file current backups are supported. The local bounds are
16 MiB for Export and 8 MiB for Import, also subject to advertised upload
limits. There is no automatic retry or history, page or segment traversal.

### Saved command reflection

On an anonymous current connection, use `bd --help` and each branch's
`--help` to inspect installed commands. The client uses the published
`bdp.cli.paths` and checks each listed operation against its current
resource. Missing and conflicting paths do not select an operation.
Saved root help lists the Core group after verifying an installed Show or
List binding. This check uses GET requests only.
Successful current root discovery omits the native dependency group from
the help listing. Direct native commands retain precedence.

On services without request or reply metadata declarations, reflected JSON
Calls support scalar arguments and results. An explicitly safe operation
can also return a supported record, array, union or reference. You can omit
optional arguments whose types the client cannot encode. Supplying one
stops the command before dispatch. Required arguments still need supported
types. Discovery and help never issue a Call.

A reflected string parameter may declare a positional argument at index
zero, an alias, a short flag or an explicit file flag. Supply one form
per scalar parameter. File input must be UTF-8 and at most 8 MiB. A file
flag reads the named path only during invocation.

For versioned durable Core Show and List, the client verifies the visible
Model and Core packages, exact document assemblies, local member IDs,
signatures, limits and current and pinned representations. Both packages
must use the same assembly. The alternate assembly concatenates the
complete manifest-checked source sections after the combined YAML header.
This read path checks command placement before and after the point
reads. An unrelated operation can coexist if its published paths or its
visible package binding establish a distinct spelling. An ambiguous alias
or unresolved mode prevents dispatch. It does not authorize writes. For unversioned scopes without
provenance the private Show/List experiment checks the exact current
records, definitions and repeated binding inventories. It rejects revision
keys, including null. This cannot establish immutable identity over time.
Issue #1451 placement interpretation is separate from conformance scores.

The separate disposable survey profile takes an operator-pinned JSON object
with two string fields. `installation` contains the original verified leaf
catalog text and `survey` contains the exact approved survey document
(SHA-256 `0612b89953e99a30738f8be99f81cecdc6242af03256d8e00375c126942fde63`).
Provision a fresh directory and use the envelope digest at startup and reopen.
This profile adds two protected resources and an intrinsic Operation.
Its sole additional handler echoes the supplied string without journal writes.

    bd survey notes audit as-of --sample-name quartz

Original array catalogs and empty kernels use their existing provisioning inputs.

### Discovering installed commands

On a saved anonymous BDP connection, use `bd --help` and then
`bd <binding> --help`. Explicit operation paths work even when the Package is
hidden. If paths are absent, the client reads the visible Package list and
matches each member by its installed address, authority and pinned definition.
For example, a binding named `survey` with member `notes/audit/asOf` exposes
`bd survey notes audit as-of` unless CLI hints change the spelling. Commands
with unsupported signatures remain visible in help.

An operation marked `modeOf` uses a flag on its verified host in the same
binding. Supply the parameters for the selected mode only. Duplicate mode
flags and flags from another mode are refused before dispatch.
