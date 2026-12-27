# Disposable indexed HTTP read rehearsal

This package exercises the first read-only prerequisite in
[BDP #1314](https://github.com/gastownhall/bdp/issues/1314#issuecomment-8075952731).
It uses the [RC8.1 wire contract](https://github.com/gastownhall/bdp/blob/4ea876c2472d4c4d97ec3431a1917428a999af41/specs/src/protocol.lumen.md)
for a bounded JSON exercise. A leading `--rc8-read` opts into the rehearsal. Existing commands,
including default `bd serve` and `bd connect`, keep their existing behavior.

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
a disposable server-mode Dolt database, starts the built bd once for each
mount, and runs both clients against it. It checks the database hash after
shutdown. To run with only bd, omit BDP_TEST_RC8_PEER and the PEER_BIN path.

```sh
bazel build //cmd/bd:bd
bazel test //internal/rc8read:rc8read_test --config=doltserver \
  --test_env=PATH="$PWD/bazel-bin/cmd/bd/bd_:$PEER_BIN:$PATH" \
  --test_env=BDP_TEST_BD=1 --test_env=BDP_TEST_RC8_PEER=1 --test_output=all
```

The explicit server invocation is `bd --rc8-read serve --mount /v-bdp/`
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
bd --rc8-read --scope "$BASE" scope
bd --rc8-read --scope "$BASE" types
bd --rc8-read --scope "$BASE" operations
bd --rc8-read --scope "$BASE" show nodes/2
bd --rc8-read --scope "$BASE" list --include-system
bd --rc8-read --scope "$BASE" list --limit 2 --page-size 1
bd --rc8-read --scope "$BASE" page "$NEXT"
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
[RC8.1.1 profile](https://github.com/gastownhall/bdp/blob/f9dc15d225461f46b4ef4541e45037a500ef97cb/specs/src/protocol.lumen.md).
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
"$BD" --rc811-workspace init "$DOLT_PORT" --confirm
"$BD" --rc811-workspace serve "$DOLT_PORT" /v-bdp/ --confirm
```

Use the printed loopback URL including its trailing slash in another shell.
The root mount is also supported. For example, inspect both discovery
documents and compare the intrinsic and verified installed List routes.

```sh
"$BD" --rc811-workspace --scope "$BASE" scope
"$BD" --rc811-workspace --scope "$BASE" list --limit 2
"$BD" --rc811-workspace --scope "$BASE" core list --get --limit 2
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
Core source files at BDP f9dc15d2. Concatenate each package in manifest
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

### Follow Changes

Use `changes` for finite JSON Lines. For live server-sent events use
`changes --follow` or `changes --output-format sse`. The installed
`core changes` spelling verifies the installation first. For example,

```sh
"$BD" --rc811-workspace --scope "$BASE" changes --follow --limit 2
"$BD" --rc811-workspace --scope "$BASE" core changes --follow --resume "$CHECKPOINT"
```

Set CHECKPOINT to the last durably applied event ID, such as `e1:57`.
Resume sends Last-Event-ID on the Changes request only. Alternatively
use `--epoch e1 --after 57`. Omit the position for earliest retained,
or request `--after 0` explicitly for complete history. A stale checkpoint
requires a fresh baseline. Each complete event is checked before output.
An interrupted stream exits with an error and leaves prior output intact.
There is no automatic retry or saved checkpoint. A limit counts events,
which can split a transaction. Without a limit the reader waits for new
commits until interrupted.

### Select fields on workspace reads

Pass repeated `--include` and `--omit` JSON Pointers and `--expand`
property names, or one `--select` JSON object. For example,

```sh
"$BD" --rc811-workspace --scope "$BASE" show a b --select '{"include":[]}'
"$BD" --rc811-workspace --scope "$BASE" core show "a@$PIN" --include /body/title
"$BD" --rc811-workspace --scope "$BASE" core list --omit /metadata
```

Direct Show sends one resource GET per operand. Expansion needs an
explicit intrinsic offer. With selection, installed Core Show sends one
verified POST Call per operand and returns its Reply. Without selection
it keeps the existing direct read. Explicit Call GET rejects structured
selection. Intrinsic List rejects projection. No read retries without
selection or fetches extra fields to fill a projection.

### Read Markdown

Use `--output-format markdown` before or after Show, List, Types,
Operations or a page read. The leading workspace selector stays first.
For example,

```sh
"$BD" --rc811-workspace --scope "$BASE" show a --output-format markdown
"$BD" --rc811-workspace --output-format markdown --scope "$BASE" core list
```

Only the requested read negotiates Markdown. Discovery and binding checks
continue to use JSON. This client accepts JSON-compatible front matter
from the rehearsal server. Intrinsic List returns a Markdown Page.
Installed List returns an array unless page size is requested. The reader
checks the structured data before writing a document. Redirecting a
single result preserves its bytes. On a terminal, control characters
other than tabs and line feeds and directional overrides are replaced.
A refusal never triggers an alternative request. Keep writes in JSON.

### Use an optional graph catalog

For a separate fresh disposable installation, put `--graph` immediately
before `--confirm` on both `init` and `serve`. Use the same independently
approved catalog file and SHA-256 on both commands. A workspace created
with the single-record profile cannot be opened with this catalog.

The graph profile checks one closed record and one restricting,
non-reflexive relationship against the pinned Model and Core imports.
The Types index includes both descriptors. On this profile
Create and revival assign the stored read-only string from the local ID
with a `seed-` prefix. Live replacement preserves it. The ordinary typed
reference may target an exact live revision. Managed targets must be
local, live, unpinned and distinct from the owner. Both link forms
restrict deletion while attached. Reads compute a sorted, distinct list
of referring owners, including on historical reads. Changes retain the
image at commit time.

Direct graph edits support merge, replacement and add, replace or remove
on direct writable body properties in an ordered JSON Patch. Other
patch operations and nested paths are unavailable. For current graph restore, supply
the stored read-only value assigned by this profile. The importer
ignores the supplied computed inverse and derives it again after all
conflict decisions, including when the owner precedes its target.
Ordinary pinned references must resolve at the destination. Restore
cannot revive a retired target in this profile.
