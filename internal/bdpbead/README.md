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
The 1.5 prototype scans the workspace and requires serialized name allocation.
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

## RC7 Memory reads

Each traversal builds one private index from the visible workspace in the
same transaction as hydration. The index is discarded after the request.
Stored references use public IDs in `metadata.$bdp.properties`. Computed
values do not create native dependency records or change target revisions.

The previous external Memory-only fixture from BDP source `6d13c422` and compiler
`54736b36` uses the pinned manifest
`b6d4645c377851429aadc8a3ada26105e86f304165af2dc92900df475e2b79b3`.
Its three succession operations are bound using verified installed IDs.
Read mode omits the writer. Use JSON with local, unpinned references.
The Core current budget is 256 nodes. Core GET and Core list compute current,
and list still scans the full inventory before filtering and paging.
Core edits cannot write successor links directly. This profile does not
implement Memory retirement or keyed replay. The previous external snapshot only installs the three succession operations.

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

The built-in snapshot comes from local BDP compiler revision `c96b5964`
on Issue `5264e14e` with Annotation and Memory. Regenerate with
`python3 scripts/set1/rc7.py --issue OUT`, Lumen `aa4f9a25` and PyYAML
6.0.5. Verify the manifest SHA256
`bdeadd12a3c8b5d38caab345122f57219264568e07e073a998f7d489723246e8`
and the payload hashes before refreshing `internal/httpapi/rc7`. The new
marker requires a fresh workspace. No migration is included.

Core create accepts exact native names such as `bd-aaa` for `issue/Task`
in a workspace with prefix `bd`. Supply title, optional priority, description,
assignee, status and parent. Use Core merge or JSON Patch for ordinary edits
and reparenting. Status transitions, retyping, retirement, revision guards,
custom Issue fields and other Issue lifecycle operations are outside this
profile. The server rejects unsupported edits. Native IDs, parent edges and
dependencies stay in their existing tables. A reference in a Memory property
does not create a dependency. Memory reference sets normalize local nulls,
reject duplicate identities and preserve scoped and pinned resource links.

The server looks up these names through the installed Issue package.

* `addDependency` and `removeDependency` take local floating source and
  target references. The default kind is `blocks`. A parent uses the same
  target slot and projects as `parent` on the child. `relates-to` is symmetric.
* `listDependencies`, `countDependencyEdges` and `listRelatedIssues` read
  outgoing edges. `getDependencyTree` walks breadth first from the root.
  `listDependencyCycles` reports scheduling cycles. These reads scan the
  workspace per request. The profile targets small isolated stores.
* Read mode omits all writers. Annotation definitions supply schema
  dependencies only.

## Built-in Memory operations

This profile binds 18 of 19 Memory operations. The store has no tombstone
revision to return from `forget`, so retirement stays unavailable.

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
build's verified bundle. From a separate disposable directory, connect once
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
