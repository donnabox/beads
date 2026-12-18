# Storing BDP beads in Beads OSS

Beads was built to track work. A BDP package can define other kinds of data, such as a Memory with no title and a status of `ratified`. We want to search it, label it and read old revisions without putting it in `bd ready`.

Our first attempt, `--graph-mode link`, kept a parallel graph. Keeping native Issues in sync with that graph proved too expensive and fragile. This time we will:

- Leave native Issues and dependencies where they are.
- Store each generic bead in a durable Issue row marked `issue_type = 'bdp'`. Keep its stable public ID, type and extra properties in `metadata.$bdp`.
- Build the graph from existing dependencies and references in stored values. Index them only where needed.

**Beads 1.5 / RC7** leaves the store unchanged. **Beads 2.0** adds three columns to make type checks, public ID lookups and body reads cheap.

## RC7 implementation order

Prove each step on PostgreSQL, then exercise the same cases through the Beads 1.5 adapter.

1. Build the type hierarchy from package declarations. Share it across reads and guarded writes.
2. Resolve the bead's TypeRef against that hierarchy. Round-trip the public ID, authority URI, relative type name and extra properties through `$bdp`.
3. Use the package's title and body designations to project a bead to Markdown. CLI clients can reuse those hints.

Defer reference indexing and dependency changes until those three work. At the end of RC7, compare both stores on fidelity, native client isolation, query cost and concurrent writes. Decide then which 2.0 changes to take.

## Where the current store falls short

| Problem | Beads 2.0 target | Beads 1.5 approach |
| --- | --- | --- |
| Issue types are flat. Packages add types and subtypes. | Derive the hierarchy from package files. Index ancestor membership if needed. | Build the hierarchy in memory. |
| An Issue type string cannot identify a particular package definition. | Add an indexed type key derived from the full TypeRef. | Keep the authority URI and type name in `$bdp`. |
| Native IDs cannot express `policy/build`. | Index the public path in `issues.bdp_id`. | Scan `metadata.$bdp.id`. |
| A resource can have several public names. | Resolve alternate names through `bead_aliases`. | Decline aliases. |
| A reference can pin an older revision of B. | Keep the pin in the body and index it separately. | Preserve the pin. Refuse resolution if that revision is unavailable. |
| Two different fields can point to B. A dependency row allows one link per pair. | Index each reference occurrence in `bead_refs`. | Scan the stored fields. |
| Two concurrent writes can jointly create a cycle. | Coordinate writers and recheck on retry. | Decline guarantees the store cannot enforce. |
| History has limited evidence about who made a change. | Extend `issue_versions`. | Return only the evidence we have. |
| Native columns assume a title and workflow status. | Map generic fields separately from workflow state. | Same. Keep generic rows out of Issue workflows. |

## Beads 2.0 Storage Model

### What changes in `issues`

| Field | Change | Purpose |
| --- | --- | --- |
| `issue_type` | Existing column, reserved value `bdp` | Select the generic adapter. Native Issues keep their existing types. |
| `bdp_type_id` | New indexed BIGINT | Filter by type. Verify against the complete TypeRef before a write. |
| `bdp_id` | New unique, case-sensitive path within the scope | Read the stable public ID directly from the row. |
| `bdp_body` | New JSON column | Store the complete logical body, including designated title and text. |

All three columns are nullable for existing native Issues. A generic row requires all three. Keep the full TypeRef in private metadata so the type key is rebuildable. Derive native title and description from `bdp_body` in the same write. Only the JSON body is authoritative in 2.0.

### Names and aliases

For a generic row, return `bdp_id` even when the caller used an alias. For a native Issue with no override, return `issues.id`. Never expose a generic row's internal key as a fallback. Keep the public name stable across updates, moves between package bindings and type changes.

Look up an alternate spelling in `bead_aliases(scope, name, issue_id)`. Point directly to the native key. No canonical row, alias chain or join on a normal read. Enforce one collision domain across public IDs, legacy Issue names, aliases and reserved system paths. Serialize claims in the scope and check all sources before commit. Reserve retired names against reuse.

Use the existing label, comment and history paths. A body edit preserves user metadata. A metadata edit preserves the body. A changed owner gets one revision per transaction. A no-op, preview or refused write gets none.

### How to find a type

Resolve `/sys/packages/acme/review/Foo` through the installed member map. For a type argument, also accept `review/Foo` or `Foo` if complete, case-sensitive trailing segments select one visible type. Save only the [immutable authority](https://github.com/gastownhall/bdp/issues/991) and relative name.

```json
{"authority":"https://example.org/work/1.0.0","type":"review/Foo"}
```

Two mounts of that definition count once. A second version makes `Foo` ambiguous. Ask for a qualified name. Never shorten a resource ID or silently rebind a retry. Retain old package files and pinned imports so a historical read still works after an upgrade.

Build `bead_types` and its ancestor lookup from those files. Include each type itself and follow its declared parent. Reject missing parents and cycles. Use the same lookup for list, query, count and write guards. A slash in a name says nothing about inheritance.

For a clone-stable key, hash the canonical UTF-8 JSON array `["bdp-type-v1",authority-or-null,type]` with SHA-256. Read the first eight bytes as a signed big-endian integer. Verify full identities when building the lookup. On collision or a stale index, compare the stored pair directly. Never grant a write on the hash alone.

### What to build, in order

1. **Fix concurrent writes.** Have every writer touching a graph constraint update a shared scope row in the same transaction. On conflict, retry from a fresh snapshot and recheck guards and the final graph. Revalidate merges separately.
2. **Add the three columns.** Follow the [migration guide](../../internal/storage/schema/migrations/README.md). Decode each 1.5 row once. Backfill the canonical ID, type key and full body without changing logical revisions. Reject collisions. Compare both readers before switching. Keep the old decoder for historical snapshots.
3. **Index references.** Walk declared fields, collections and the active union arm. Ignore computed fields and ordinary JSON that happens to contain an `id`. Replace all rows for the changed owner in the same transaction, even when none remain. Keep native dependencies out of this index.
4. **Extend revision history.** Add actor and agent evidence basis, inception and JSON for additional principals, roles and metadata. Preserve inception across edits. Leave missing historical evidence unknown.
5. **Add alternate names.** Create the alias table and test collisions with canonical IDs, including concurrent claims.
6. **Enforce package constraints.** Check endpoint types, unique keys, cardinality, cycles and delete rules across the whole proposed change. Roll back everything on failure.

### Later work: what the reference index stores

Use two tables for two different jobs.

| What A stores | Where it lives | How to find A from B |
| --- | --- | --- |
| A depends on B | One authoritative row in `dependencies` | Look up B in the native target column. |
| A's reviewer is B | A reference in A's body, plus a derived row in `bead_refs` | Look up B in `bead_refs` and select the reviewer field. |

If B is both the blocker and reviewer, there are two facts. A generic walk reads both tables. It never copies the dependency into `bead_refs` or counts a computed inverse as another fact. Rebuilding `bead_refs` leaves native dependencies untouched.

Here A's list refers to two revisions of local B. Its reviewer is a different B in another scope. The three occurrences produce three index rows.

| owner | owner revision | JSON Pointer | target scope | target ID | target revision | local key |
| --- | --- | --- | --- | --- | --- | --- |
| A | 7 | /refs/0 | local | B | r1 | B |
| A | 7 | /refs/1 | local | B | r2 | B |
| A | 7 | /reviewer | https://other.example/ | B | — | NULL |

Key current rows by owner and escaped pointer. Give sets a deterministic serialization before numbering elements. Index the target triple and local key for reverse reads. Never follow a foreign or URI target into a local namesake. Deleting a target leaves ordinary references dangling unless a declared rule says otherwise. Rebuild from current bodies and compare all rows before switching readers. Use snapshots for historical reads.

## Beads 1.5 Storage Model

Ship the adapter on the existing schema. No migration is required for RC7.

1. Register `bdp` as a custom durable type. Refuse activation if already taken. Keep it out of [infrastructure routing](../../internal/storage/issueops/execution.go), which sends rows to wisps.
2. Write the stable public name once in `metadata.$bdp.id`. Keep the existing native key internal. Resolve public names by scanning current rows. Serialize name allocation, reject duplicate public names and refuse ambiguous reads. Decline aliases. A missing private ID is damage.
3. Resolve the TypeRef against packages in memory. Filter generic rows out of native work queues, counts, Issue guards and automation.
4. Test missing, null, empty, Unicode, oversized titles and `9007199254740993`. Refuse values the store would change. The current native AsOf reader omits metadata. Decline pinned reads of generic beads without a complete snapshot. Never fill in missing history from the current row.

### What stops an old CLI from deleting `$bdp`?

Nothing in the current schema. For example, `bd update bd-123 --unset-metadata '$bdp'` can remove the type and most of a Memory's body. Hiding the key in BDP responses only protects clients that use BDP.

- **Updated writers.** Check the stored row and proposed change inside the shared write transaction, after metadata edits have been applied in memory. Reject native edits to a marked row, including changing its type. Reserve creation of marked rows for the adapter. Reject caller-supplied changes to the private key on generic beads. When replacing public metadata, carry the private object forward. Apply the same checks to bulk writes and imports.
- **Older binaries and direct database writes.** They bypass that check. Enable generic writes only where every writer goes through a protected path. Otherwise use a separate store or leave the feature off. Adding the 2.0 index does not close this hole.
- **Existing damage.** If a marked row has missing or invalid private data, report its ID and refuse normal edits. Restore from a verified snapshot or backup. Never guess its type from the title. A valid-looking overwrite may be undetectable.

### How do we find every bead that references B?

Start by scanning visible owners for declared references to B. Read native dependencies separately. Apply filters before paging. If the scan would exceed a limit, report that limit instead of returning a partial list.

**Optional experiment if scans are too slow.** Borrow the [external target index](../../internal/storage/schema/migrations/0043_drop_dependencies_generated_column.up.sql) in `dependencies`. A's two references to local B from the example above share one lookup row.

| Column | Example value |
| --- | --- |
| `issue_id` | A |
| `type` | `bdp-ref` |
| `depends_on_external` | `external:bdp-ref:<digest>` |
| `metadata` | Local B, with `/refs/0` at r1 and `/refs/1` at r2 |

Compute the digest as lowercase SHA-256 hex over the canonical JSON array of resolved scope and ID. Keep both values in metadata and check them on lookup. B's two pins share a key. The foreign B gets a different key. An actual dependency on B still uses its own native row.

Leave this shortcut off by default. Native dependency writes can change the source revision. Require atomic replacement with the body, no extra history on rebuild and no leakage into counts, output or readiness. If any check fails, use scans.

## Issue and its projection

The following dependency changes are for later review. The initial adapter leaves native dependency behavior alone.

**Keep the dependency table.** An Issue owns an unordered set of values. Adding a blocker updates the source Issue. It does not allocate a bead for the link.

The [current Issue draft](https://github.com/gastownhall/bdp/blob/f08e13b474abb4eeb5da9989e4cec24809aa7ae3/specs/src/packages/issue/issue.lumen.md#L493-L530) gives each link its own revision and tombstone. Change that contract before switching clients. These are the relevant fields. Other Issue fields and validation stay as they are.

Issue already has native title and description columns. The adapter reads and writes them directly.

```lumen
type Issue is Bead {
  title: string,
  description?: text,

  readonly dependencies: set<Dependency>,
  computed parent?: ref<Issue>,
  computed children: set<ref<Issue>>,
  computed blockedBy: set<ref<Issue>>,
  computed blocks: set<ref<Issue>>,
  computed related: set<ref<Issue>>
}

type Dependency {
  kind: DependencyKind,
  target: ref<resource>,
  threadId?: text,
  readonly createdBy: text,
  readonly createdAt: Timestamp,
  details?: Metadata
}
```

### Navigating Issue dependencies

A has parent B and blocker C. Both versions of Beads use these two rows.

```yaml
- issue_id: A
  depends_on_issue_id: B
  type: parent-child
- issue_id: A
  depends_on_issue_id: C
  type: blocks
```

The [child owns the parent link](../../internal/storage/issueops/close.go). A walk from A reaches B and C in one hop each. Descending into a record costs zero hops. A computed property adds no extra edge.

| Read | Select | Result |
| --- | --- | --- |
| A.parent | Outgoing ParentChild | B |
| B.children | Incoming ParentChild | A |
| C.children | Incoming ParentChild | Empty |
| A.blockedBy | Outgoing hard blockers | C |
| C.blocks | Incoming hard blockers | A |

Match kind and target on the **same row**. A has a parent and points to C, but C is not A's parent. For Related, combine both directions and deduplicate. Use native gate rules to compute readiness.

### Editing dependencies

`readonly` prevents a generic Issue patch from replacing the set. Use the Issue operations so two clients adding different blockers never have to send back a stale copy of the entire set.

| Call | Change |
| --- | --- |
| `addDependency(source: A, target: C, type: Blocks)` | Insert the A → C row. Return the value and a reference to the new revision of A. |
| `removeDependency(source: A, target: B)` | Delete only the A → B row. Return A's new revision. |

- Keep the [row ID](../../internal/storage/schema/migrations/0050_dependencies_deterministic_id.up.sql) internal. Map native kinds to package names and preserve thread, creation facts and metadata, including WaitsFor gate settings. The enum versus hierarchy choice remains open.
- Enforce one dependency per ordered pair across kinds and one parent per child. Require Issue targets for ready-affecting kinds. Reject unsupported pins. Check cycles across Blocks, ConditionalBlocks and ParentChild together. Allow mutual WaitsFor gates.
- Removing A's parent [versions A](../../internal/storage/issueops/dependencies.go) once. B loses a computed child. C still blocks A. Neither B nor C gets a dependency edit. The [old snapshot](../../internal/storage/issueops/version_history.go) still contains both values.
- Update graph and sync consumers that expect an edge resource.

## Memory and its projection

Use the three stored fields below for the first adapter test. Each package can designate at most one stored string as its title and one as its Markdown body after inheritance. The adapter can reuse the native title and description columns. A client still sees the original property names.

```lumen
type Memory is Bead {
  ---extern.bdp.title: true
  title?: string,
  ---extern.bdp.body: true
  body: markdown,
  status?: string,
}
```

The [Memory package](https://github.com/gastownhall/bdp/blob/f08e13b474abb4eeb5da9989e4cec24809aa7ae3/specs/src/packages/memory/memory.lumen.md) uses a descriptive status. The example shows why it must stay separate from workflow state.

**BDP read**

```yaml
id: {id: policy/build}
type: Memory
authority: https://example.org/packages/memory/1.0.0
body:
  title: Migration policy
  body: "All migrations must be additive.\n"
  status: ratified
metadata:
  importance: high
```

**Beads 1.5 stored row**

```yaml
id: bd-123
issue_type: bdp
title: Migration policy
description: "All migrations must be additive.\n"
status: open
priority: 2
metadata:
  importance: high
  $bdp:
    v: 1
    id: policy/build
    authority: https://example.org/packages/memory/1.0.0
    type: Memory
    titleState: column
    bodyState: column
    properties:
      status: ratified
```

**Beads 2.0 stored row** keeps the native key `bd-123`. Set `bdp_id` to `policy/build`, `bdp_type_id` to `-1472762389087430531` and `bdp_body` to the whole body shown above. No alias row is needed. Both stores return `ratified` even though the workflow column contains `open`.

In 1.5 store a state for each field selected by [Markdown Projection](https://github.com/gastownhall/bdp/pull/996).

| Slot state | Write | Read |
| --- | --- | --- |
| column | Store the string in title or description | Return it verbatim, including an empty body |
| missing | Use the native key for title or empty description | Omit the property |
| null | Use the same filler | Return null only where allowed |
| overflow | Store the actual value in private properties and use filler | Return the original value |

Keep undesignated fields in private properties. Search logical values so fallback titles never match. Keep [native key/value memories](../../internal/storage/memoryops/memories.go) separate.

### Later work: supersession

Consider storing `supersededBy?: ref<Memory>` on the old Memory. A field edit and `supersedeMemory` would use one write routine to check the target, reject a second assignment or cycle and advance only the old Memory. This would replace the separate successor link. Leave it out of the first adapter slice.

## Before enabling writes

- Create a Memory beside a native Issue. Verify search, independent body and metadata edits, guarded delete, restore and pinned reads. Check native list, ready, counts, export and sync for leakage.
- Try to unset or replace `$bdp`, retype a generic row and import over it through native paths. Each refusal must leave the row and revision unchanged.
- Install one type twice, then install a different version. Check shorthand ambiguity and read an old bead after rebinding.

Before enabling graph changes later:

- Reject attempts to replace a successor or create a cycle. Check the original value and revision survive.
- Rebuild the reference index after removing the last reference. Verify a foreign B never reaches local B. Compare native and generic traversal after rollback.
- Seed J→K. Race K→L against L→J on both server and embedded Dolt. Exactly one may commit. Decline the constraint if the store cannot enforce it.

## Appendix — PostgreSQL

The Rust reference provider at `0a5c0eaa` appends revisions to `resources`, stores JSONB bodies and serializes writes per scope. Its HTTP identity tests passed 82/82 on fresh PostgreSQL and in-memory instances. The direct SQL path still needs work.

| Gap | Next change |
| --- | --- |
| Installed name lookup is incomplete. | Resolve visible bindings, exact TypeRefs and unique suffixes once per request. |
| SQL infers ancestry from prefixes and can lose authority pins. | Share the HTTP ancestry checks under the write lock. Preserve pins or refuse the write. |
| HTTP graph scans documents separately from the local adjacency index. | Record all declared occurrences. Compare both paths after edits, rebuild and retirement. |

Keep the full JSON body in PostgreSQL. Run the same Issue and Memory examples against both stores. The separate Issue sync prototype uses different tables and cannot establish these guarantees.
