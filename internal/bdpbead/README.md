# RC7 generic bead adapter

This package is for isolated workspaces. Neither HTTP nor the native CLI
enables it by default. See [BDP Model](https://github.com/gastownhall/bdp/pull/996)
and the [storage plan](https://github.com/donnabox/beads/pull/405).

1. Compile trusted definitions from one verified package snapshot. Supply
   a complete validator for every concrete type. Retain the immutable registry
   and the corresponding package files for each historical version.
2. Use `Open(ctx, store, registry, true)` once on an empty, exclusively owned
   store. It reserves the custom type and records ownership together. Reopen
   with the final argument set to false. An existing type alone proves nothing.
3. Share one Workspace per store. Its gate spans the transaction and commit.
   Insert allocates a private key for an exact public name. Replace compares
   the full prior value inside the transaction. This is a value check, so an
   intervening edit that restored the identical value cannot be detected.
4. For isolated HTTP tests, pass the Workspace to `httpapi.Config.GenericReads`
   on a BDP-only Core server with the journal off. GET and Core list use the
   generic inventory plus intrinsic resources. The combined RC7 profile also projects supported native Issues.
   Only enable `GenericWrites` on a disposable store. It allows exact creates,
   replacement, top-level merge and JSON Patch of body and metadata. The server
   applies both edits and a type change together. A failing test leaves all
   three unchanged. Computed properties cannot be stored. Delete checks the
   full prior value and refuses linked rows. Upsert and explicit revision
   guards are unavailable.

## Type identity

The generic Core profile has a separate local revision for URI authorities.
The frozen profile retains its original signature. For example, a client can
supply `type` as `stdlib/KvEntry`, or pass `KvEntry` with the exact authority
URI from its trusted Stdlib installation. The adapter stores the relative
name and URI in `metadata.$bdp.type` and `metadata.$bdp.authority`. The public
resource ID remains `metadata.$bdp.id`.

An exact installed address wins over a package prefix. Otherwise a shorthand
must match one visible type by whole trailing segments. A supplied authority
requires the exact relative name, including case. A live update that repeats
the stored name keeps its authority unless explicitly changed. Filters and
guards use the same snapshot and declared parents. This workspace requires
declared types and refuses informal writes. The binding table is local and
does not publish a type inventory.

Run the real round trip with

```sh
bazel test //internal/bdpbead:bdpbead_test --config=ci \
  --test_arg=-test.skip= --test_arg=-test.short=false --test_output=all
```

Native CLI access to a reserved local workspace is refused. Transactional
create, import, update and delete paths check the marker. This does not
cover all direct writers. A dedicated workspace excludes these rows from
native search, issue counts and ready queues. Older tools can expose or
overwrite the private metadata. There is no cross-process write fence. Keep a single server per store.

On reopen the adapter scans the inventory and checks each private envelope.
A damaged row stops startup and identifies the physical key for repair.
Restore from a verified backup. Never infer an ID from a title.

## Names and history

Give the generic bead its stable public name, for example `policy/build`,
in `Bead.ID`. The adapter stores it in `metadata.$bdp.id`. A native key such
as `bd-def` locates the physical row only. Read and update by public name.
The 1.5 writer scans the workspace and serializes name allocation.
It refuses collisions with other public names, including native Issue IDs.
There is no alias lookup. Existing marked rows without a public ID need
explicit repair.

The native AsOf reader omits metadata on this base. Decline pinned generic
reads unless a complete snapshot is available. Never borrow the current
identity or properties for an earlier revision.


## Isolated server check

Use a new, empty, dedicated Dolt server workspace with no other writers,
the events journal off, and a trusted RC7 Model compiler snapshot. Keep the
Stdlib, proposed and OSS pilot switches unset. Set the manifest digest from
the trusted build record independently of the local snapshot directory.

```sh
export BD_EXPERIMENTAL_CORE_WRITES=1
export BD_EXPERIMENTAL_GENERIC_SNAPSHOT=/path/to/compiler/output
export BD_EXPERIMENTAL_GENERIC_SHA256="$TRUSTED_MANIFEST_SHA256"
BD_EXPERIMENTAL_GENERIC_MODE=provision bd serve --protocol bdp --addr 127.0.0.1:18427
```

Provision reserves the empty workspace and starts a writable server. On
restart use mode `read` or `write` with the same digest. Native issue
commands opening the local Dolt store refuse access to that workspace.
A second, unmarked directory can connect to the loopback URL for projected
commands. With the experimental KvEntry definition installed, try

```sh
bd connect http://127.0.0.1:18427 --protocol bdp
bd package core create KvEntry --requestedId '{"kind":"exact","value":"policy/build"}' --body '{"value":"hello"}'
bd reflected show policy/build
bd reflected delete policy/build --dryRun=true
```

For an explicit authority, copy the exact URI from the trusted Stdlib
snapshot into `STDLIB_URI`. The following update keeps the type and verifies
the result with an exact type filter.

```sh
bd package core update policy/build --authority "$STDLIB_URI" --body '{"kind":"replace","value":{"value":"edited"}}'
bd reflected list --where "[{\"kind\":\"is-type\",\"type\":{\"authority\":\"$STDLIB_URI\",\"type\":\"KvEntry\"},\"match\":\"exact\"}]"
```

## Beads 1.5 server graph

For the pinned, exclusive loopback profile, `bd serve` builds four temporary
tables on one dedicated Dolt SQL connection before accepting requests.
They disappear at shutdown. There is no durable schema change or boot cache.
Set `BD_EXPERIMENTAL_GENERIC_INDEX=0` to compare with the per-request scan,
or `1` to require the SQL graph. Embedded stores use the scan by default.

| Table | Content |
| --- | --- |
| `bead_types` | Stable key, defining authority and nominal bead type, including abstract types |
| `bead_type_ancestors` | Each declared ancestor and its distance, with self at zero |
| `bead_identity` | Native row key, case-sensitive public ID and concrete type key |
| `bead_refs` | One stored occurrence per owner and escaped property path, with relationship type when known, public target, scope, pin, resolved local key and native relationship payload |

The Model defines relationship semantics. The server computes the source
from the owning bead, including for nested occurrences. The occurrence path
locates the stored value. The declared relationship type determines which
graph constraints apply. A parent consumes one native row. Computed
inverses consume none. Foreign and pinned values never resolve to a local
namesake. Registry and inventory validation enforce uniqueness. The tables
use secondary indexes because temporary primary keys yielded incomplete
joins in tests with Dolt 2.6.0.

The workspace serializes use of the reader. It verifies ownership, branch
and working root in the hydration transaction. A committed service write
can refresh just the changed owners if both roots match. A changed root
from another writer forces a rebuild. Rollback or a failed refresh discards
the session. The next read rebuilds it. Only successful succession walks
can cache a terminal ID and hop count for the current generation.
Writes validate against their own transaction. The graph grants no write
authority and provides no history or revision guards.

## RC7 Memory reads

Stored references use public IDs in `metadata.$bdp.properties`. Computed
values do not create native dependency records or change target revisions.

The previous external Memory-only fixture from BDP source `6d13c422` and compiler
`54736b36` uses the pinned manifest
`b6d4645c377851429aadc8a3ada26105e86f304165af2dc92900df475e2b79b3`.
Its three succession operations are bound using verified installed IDs.
Read mode omits the writer. Use JSON with local, unpinned references.
The Core current budget is 256 nodes. Core GET and Core list compute current.
For an unfiltered, default-order Core list with a positive limit, the indexed
server validates the full snapshot and remembers up to 1,000 ordered public
IDs. Equal or smaller requests can reuse this prefix at the same generation,
Memory authority, type and traversal budget. The server reads the bodies
again inside the checked transaction and merges system resources before
applying the final limit. A changed generation, rollback or lost connection
invalidates the prefix. Filtered, explicitly sorted and unlimited requests
still scan the full inventory, as does the scan-only profile.
Core edits cannot write successor links directly. The unversioned Core delete path checks incoming managed links on preview and commit. Ordinary citations may dangle and are omitted from live traversal. This profile has no keyed replay. The previous external snapshot only installs the three succession operations.

The compiled bundle is included in the binary. For a **new disposable**
server-mode Dolt workspace, run the following once after initializing it.

```sh
BD_EXPERIMENTAL_CORE_WRITES=1 BD_EXPERIMENTAL_GENERIC_SNAPSHOT=builtin:rc7 \
BD_EXPERIMENTAL_GENERIC_MODE=provision bd serve --protocol bdp --addr 127.0.0.1:18427
```

Use `write` or `read` instead of `provision` to reopen the same workspace.
Do not use an existing native workspace. Discovery at `GET /-/operations`
returns the installed operation IDs. Use the ID as published for each Call.

## RC7 Issue and Dependency

The built-in snapshot uses the isolated Annotation and Issue draft over BDP `b5a1e27e` and Lumen `0543994f`.
The manifest SHA256 is
`af1de59d8905369f118c559f741e6db8196ded9f66a30d2fe5e16344e8ddc93b`.
Use a fresh dedicated workspace. This does not migrate an older marker.
The installed Issue authority and declared ancestry determine which native
issue enums can round-trip. Native dependency rows own parent and dependency
edges. Temporary indexes are derived and cannot authorize a second write.
The dedicated server skips the legacy proposed command inventory.

An external engineering snapshot from BDP #1025 can be supplied instead
with `BD_EXPERIMENTAL_GENERIC_SNAPSHOT` set to its directory and
`BD_EXPERIMENTAL_GENERIC_SHA256` set to
`f13a2f6927674f12f361170bb4e0834e35582eb2fb38c087ba2782cad389e151`.
The server checks its relationship descriptors before installation. Use
a fresh store. In the client shell set those same two variables to the
local copy of the bundle and its digest. Leave the server mode unset.
Both `bd package` and `bd reflected` verify the installed descriptors
against that single selection. An unknown digest or modified member file
fails projection. Unset both variables to return to the built-in bundle.

For the 19 concrete Dependency types in BDP #1025 at `f6fbcab9`, the
isolated combined fixture uses digest
`f27d1acf5151c07f20b980aaf010effaefd7ed94bd05bd03fd3f6c6f879d4d48`.
It includes a separate Annotation draft and issue key map. Use this digest
and its matching directory on both sides. This external profile is distinct from the current built-in bundle.

The adapter decodes each native tag to a concrete type under the installed
Issue authority. Only Blocks, ConditionalBlocks and ParentChild participate
in scheduling cycles. Dependency and SchedulingDependency are abstract.
The public JSON keeps `kind` as the tag. The owner supplies `source` on the
outer entry. Remove by source and target alone, including the compact parent.
Unknown tags and ambiguous pairs fail closed.

The combined RC7 profile exposes the pinned Memory, Issue and Annotation
BeadType descriptors through `GET /-/types`. Use each descriptor's
`id.id` for point GET. The same descriptors appear in the Core list.
These reads do not imply support for creating every declared type.

Core create accepts exact native names such as `bd-aaa` for `issue/Task`
in a workspace with prefix `bd`. Supply title, optional priority, description,
assignee, status and parent. Native Issue columns also carry owner, design,
acceptance criteria, notes, spec ID, external reference, pin state, estimated
minutes and timestamps. Source system can be supplied on insert. Metadata
uses the native JSON column and reserves `$bdp`. The Issue package limits titles to
255 Unicode code points on both create and update. The native Issue column
holds 500 characters. Generic Memory rows retain the v1 title overflow
representation above 500 bytes. An oversized title returns
`invalid-parameter` before writing. Use Core merge or JSON Patch for ordinary edits
and reparenting. Status changes follow native validation. Retyping, retirement, revision guards,
custom Issue fields and other Issue lifecycle operations are outside this
profile. The server rejects unsupported edits. Native IDs, parent edges and
dependencies stay in their existing tables. A reference in a Memory property
does not create a dependency. Memory reference sets normalize local nulls,
reject duplicate identities and refuse foreign or historical targets when
endpoint validation is unavailable.

The server looks up these names through the installed Issue package.
See the [Issue cutover matrix](issue-cutover.md) for evidence and gaps.

* `compareAndSetMetadata` compares and writes one public key atomically.
  Omit `--expected` to require an absent key. JSON null is a present value.
  For example, use `bd package issue metadata compare-and-set --issue bd-aaa --key seen --value true`.
  The private `$bdp` key is reserved.
* Issue creates, edits and dependency changes return the graph view inside
  the write transaction. That currently requires a scan. A native label or
  comment without a public Annotation identity prevents whole projection.
  The adapter never invents an identity for either.

* `addDependency` and `removeDependency` take local floating source and
  target references. The default kind is `blocks`. A parent uses the same
  target slot and projects as `parent` on the child. `relates-to` is symmetric.
* `listDependencies`, `countDependencyEdges` and `listRelatedIssues` read
  outgoing edges. `getDependencyTree` walks breadth first from the root.
  `listDependencyCycles` reports scheduling cycles. The indexed server joins the installed Issue ancestry to identities and reads stored dependency payloads. Tree and related reads still hydrate Issue bodies.
* `listReadyWork`, `countReadyWork` and `listBlockedIssues` evaluate the
  complete scheduling graph before applying filters and limits.
  Core GET and list compute children, dependents, direct blockers and their
  inverse, the direct blocker count, inherited blocking and readiness from
  that same graph. A blocked child may have zero direct blockers. For example,
  run `bd package issue ready --type Task --limit 5` or
  `bd reflected ready-count --type Task`. Blocking passes down parent edges.
  `listBlockingDependencies` reports only direct blocking edges. Use
  `bd package issue listBlockingDependencies --issue bd-aaa` to inspect one owner.
* Read mode omits all writers. The RC7 Annotation profile supports comment
  timelines. Use `bd package annotation comment mem/demo "Looks good"` to append to a live bead. Annotation also accepts label add, remove, literal prefix removal, rename and propagation.
  Comment and label applications have their own public identities. Issue
  reads compute references to these resources without changing the Issue row.

## Built-in Memory operations

Core GET and list project `current`, `isSuperseded` and the immediate
`supersedes` references from one snapshot. A standalone Memory points to
itself as current, with `false` and `[]` for the other two fields.
These values are computed and never written into metadata.

The writable profile binds all 19 Memory operations. The `forget` operation
uses the Core deletion receipt. It requires a local unpinned Memory target.
A preview does not mint a tombstone or grant future consent.

* `remember` creates an entry or edits an existing key. An omitted body
  defaults to empty on creation and is preserved on update. `recall` reads
  that key directly. `memories` searches the title and body.
* `supersedeMemory`, `getSuccessorChain` and `listSupersedes` implement
  forward succession, the chain and the immediate inverse.
* `createReference` stores the referent on the source Memory. If only the
  referent is a Memory it stores the source instead. `listReferences` and
  `listReferencedBy` preserve the original direction.
* `createRequires` permits mutual obligations. `createSubrequirement` rejects
  containment cycles and second parents. `listRequirements` and
  `listRequiredBy` combine these relations. `getSubrequirements` and
  `getParent` read containment alone.
* `createSubjectTo`, `listSubjects` and `listConstraints` provide direct and
  expanded governance reads for Memory subjects. A native Issue cannot
  own a governance edge in this profile.

Call depth defaults to 1,000 for depth-taking operations. Use local floating
endpoints for writes. Scoped and pinned resource values in generic metadata
are preserved. Traversals refuse unavailable targets. Calls use JSON.

The Go client projects the installed RC7 descriptors when they match this
client's selected bundle. From a separate disposable directory, connect once
and call the same server through either command tree.

```sh
bd connect http://127.0.0.1:18427 --protocol bdp
bd package memory remember "Build notes" --key notes/build --body "Ready" --json
bd reflected recall notes/build --json
bd package issue dep count --json
bd reflected dep count --json
```

Both command trees send requests to the discovered installation. Client
and server must use the same verified RC7 snapshot for this preview.

### Optional combined engineering profile

The external manifest
`af1de59d8905369f118c559f741e6db8196ded9f66a30d2fe5e16344e8ddc93b`
is a separate opt-in installation. Supply its directory and digest to both
the server and projected clients. Use a fresh, dedicated store. The built-in
snapshot has not changed. A supplied operation catalog with an unrecognized
digest is refused. Use the installed operations to write annotations.
Direct Core annotation writes remain unavailable. The dedicated store
serializes selection and mutation together. Label names match exactly.
Concurrent adds of a name to one target return the same live application.
Reapplying a retired name creates a new ID. Renaming onto an existing
application keeps the destination identity. Propagation follows only direct
parent links. Generic deletion includes attached annotations in its preview
and retires them with their target. The unversioned store keeps no historical
pin for a removed label.

The reviewed RC7 Annotation snapshot binds the five installed Core operations
to the Model and Core URIs in its manifest. Use the same snapshot and digest
for the CLI and provider. Both native routing and projection verify the
installed descriptor before selecting its handler. Core show uses GET.
Markdown keeps the visible title in front matter and repeats a nonempty
title as a heading. Omitted titles appear in neither place.

The dedicated Issue profile maps Message sender, Event kind, actor, target
and payload, Gate wait condition and waiters, and Molecule kind, work type
and template flag to native columns. This does not implement an ephemeral
plane for Message or Event. Only an adapter write scoped to the target
issue can change its source system. On Gate rows, the same scoped adapter
can update the native wait type and timeout. The duration must have a fixed
length that fits in signed 64-bit nanoseconds. `metadata.$bdp.gateV1` keeps
the original duration spelling, formula provenance and explicit empty values.
The adapter checks these against the native columns and strips the private
extension from public metadata. The Gate remains a native Issue with its
original ID. Closing a blocked issue or a parent
with open children rejects the entire edit with a failed precondition.

Memory relationship writes return the changed owner, including its computed
properties from the writer transaction. Repeating an existing set link also
returns that whole representation. A containment link updates the child.

Ready and blocked lists use the same complete Issue projection as GET.
Membership, inherited blocking and computed fields use one graph snapshot
before filters and limits. Related issues, trees and cycles also return the
full Issue representation.

On the dedicated RC7 profile, `bd close ID --reason done` and
`bd reopen ID --reason regression` use the installed Issue operations.
A Core merge of `{"status":"closed"}` stamps the closure time when omitted.
Reopening to `open` clears the closure time, close reason and assignment.
Another actor's active lease prevents closure. The experimental profile
refuses forced closes because it has no workflow override authorization.
