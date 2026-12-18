# Beads 1.5 and 2.0 storage models

**Design draft for Beads OSS.** The 1.5 model targets RC7 on the existing store. The 2.0 model adds indexes and integrity mechanisms in independently reversible steps. Both expose the same logical bead. This document proposes provider behavior and acceptance tests. It does not change a release, migration or published package.

1. [Beads 1.5 Storage Model](#beads-15-storage-model)
2. [Beads 2.0 Storage Model](#beads-20-storage-model)
3. [Issue and its projection](#issue-and-its-projection)
4. [Memory and its projection](#memory-and-its-projection)
5. [Appendix — PostgreSQL](#appendix--postgresql)

## Beads 1.5 Storage Model

### Scope and source of truth

Use the existing durable Issue, dependency, label, comment and history stores. No DDL, new storage interface or engine change is a prerequisite. The adapter can change provider code, configuration, operation handlers and client projection. Never route a generic bead to wisps or the no-history plane. Use native Issue operations for existing Issues. Enable only the mappings that pass the checks below. Unsupported writes fail before mutation. Expose actual support in discovery, including limits, rather than discarding unsupported filters or fields.

Four facts are authoritative across both models.

- A verified immutable package closure defines the meaning of a type. Installed bindings make members visible in a particular scope.
- The stored TypeRef of a generic bead identifies the definition used for that revision.
- The owning row, its associated native data and its revision snapshots carry the values. A reference stays in the authored body even when indexed.
- Names and provenance are durable facts when present. Reference indexes, type lookup tables and hierarchy closure can be rebuilt.

### Resolving a type parameter

Adopt the [RC7 authority proposal](https://github.com/gastownhall/bdp/issues/991). A qualified TypeRef is an absolute authority URI and an exact package-relative member path. Use the verified spelling of the URI as an opaque key. Do not fetch a URL to decide type equality. Reject a different definition, include or resolved import closure under the same URI. Require an explicit verified mapping for old authority objects. Dropping the old scope or pin is unsafe.

At installation, index all bindings after imports, member kinds, visibility and inheritance have been validated. Publish one immutable generation at a time. Retain the immutable definitions and import locks required for historical reads, even after removing the last active mount. Reject an install that would leave a retained binding unresolved. A cache of current package files alone is insufficient for historical replay.

For example, install authority `https://example.org/work/1.0.0` twice. Its relative member is `review/Foo`.

| Visible type argument | Candidate |
| --- | --- |
| `/sys/packages/acme/review/Foo` | Exact installed member under binding acme |
| `/sys/packages/team/review/Foo` | Same definition through a second binding |
| `review/Foo` or `Foo` | Unique suffix if all visible matches identify that same TypeRef |
| `oo` | No match |

1. Resolve explicit TypeRefs exactly. An explicit authority never falls back to suffix matching. Preserve Protocol's omitted versus explicitly cleared authority on edits. A missing type edit keeps the stored TypeRef.
2. Resolve an absolute installed path exactly using the binding map in the addressed scope. Require an accessible type declaration. Reject unknown absolute paths without shortening them. Resolve actual resource and operation addresses by installed ID. Never synthesize one by concatenating a binding and a name.
3. For a type parameter accepting shorthand, match complete, case-sensitive trailing segments of visible binding-relative paths (binding plus member path). Do this only for type arguments. Do not apply it to stored names, ordinary references, package import resolution, operation dispatch or the ancestry test. Build a suffix map at installation or use a reversed segment trie. Apply visibility before disambiguation.
4. Deduplicate equal (authority, relative member path) pairs when choosing a type. Return the only candidate, fail unknown on zero and fail ambiguous on more than one. Suggest only visible qualifying paths. A binding-specific request such as descriptor GET still identifies one installation. Reject ambiguous short names even when one candidate would give an empty query.
5. Resolve once per request against a consistent generation. Carry the resulting identity through guards, lookup, validation, history and idempotent replay. Reject or revalidate a stale generation before commit. Never reinterpret a retry under a new binding. Resolve each scope independently in a multi-scope client.

For the example, persist `{"type":"review/Foo","authority":"https://example.org/work/1.0.0"}`. Installing work 2.0 under team makes the suffix ambiguous. Old rows remain work 1.0. A binding rename changes no body, revision or type key. An old descriptor's installation address and its defining authority answer different questions.

Build an in-memory table of exact types, their declared parent and inclusive ancestry from the verified definitions. One parent per type. Reject cycles and unresolved parents. Treat informal types as unqualified exact identities and media types through explicit media rules. Neither needs a descriptor bead. Never infer ancestry from path prefixes. Bind native Issue kinds explicitly. Share the same predicate across reads, counts, guards, previews and commits. Evaluate against the locked current version before any write and before paging for queries.

### Row codec

Reserve a single durable custom `issue_type` value, provisionally `bead`. Check for existing use, including imported rows and conflicting configuration, before activation. Exclude it from [infrastructure routing](../../internal/storage/issueops/execution.go). A row with this discriminator and a missing or malformed private envelope is a data error. Never silently treat it as an ordinary Issue. Other rows retain their native interpretation.

| Physical field | Write rule | Read rule |
| --- | --- | --- |
| `issues.id` | Native durable allocator or supported exact ID | Public ID in 1.5. Reject unsupported exact IDs without substitution. |
| `issue_type` | Reserved discriminator for every generic type | Select the codec before evaluating Issue membership. |
| `title` | Designated string, or the native ID for an absent or unrepresentable title | Consult the presence state first. Never invent a logical title from a fallback. |
| `description` | Designated Markdown body string, otherwise empty string | Consult the presence state. Preserve an authored empty string. |
| `status`, `priority` | Valid workflow-neutral defaults for this workspace, for example open and 2 | Private filler on generic rows. Never derive generic lifecycle from it. |
| `metadata.$bdp` | Private envelope below | Hide from public metadata, including patches and selectors. |
| Other metadata keys | Public metadata | Preserve independently of body edits. |
| Labels, comments | Native tables and native mutation paths | Preserve native annotation semantics and lifecycle. |
| History | Native source revision and durable snapshot | Read the matching historical data and type definition. |

Proposed private envelope version 1 for a generic row:

```json
{
  "v": 1,
  "authority": "https://example.org/work/1.0.0",
  "type": "review/Foo",
  "titleState": "missing",
  "bodyState": "column",
  "properties": {"bar": {"id": "bd-456"}}
}
```

Require a supported version, a relative type name and a properties object. Require authority for installed types. Omit it for an explicitly supported informal type. An unrecognized type cannot supply a projection by guessing from property names. Retain the full raw envelope for repair if its package is unavailable. Refuse typed reads and writes requiring that missing definition.

Each type has at most one effective title field and one effective Markdown body field after inheritance. Resolve their distinct stored string fields from that revision's package. Reject incompatible designations. The annotation spellings below are illustrative. No designation means the field stays in properties. For each designated slot:

| State | Physical value and reconstruction |
| --- | --- |
| `missing` | Use filler and omit the property. Also used when the slot is undesignated. |
| `null` | Use filler and return JSON null only if allowed. |
| `column` | Return the column verbatim. Do not duplicate it in properties. |
| `overflow` | Use filler and read the actual value from properties under the designated name. |

Reject contradictory encodings. Use overflow if the native title is empty, exceeds 500 bytes or would be transformed. Validate the domain schema first. Use overflow only when the alternate encoding is lossless. Reject any unsupported value before mutation, including numbers that cannot round-trip through the live JSON column, Go codec and durable history. Preserve missing versus null recursively. For public metadata reject attempts to author the reserved key and preserve the private object on public replacement. A metadata-only edit must not re-encode a body against a newer package. Keep this reservation local to generic rows.

### Transaction and read paths

1. Resolve the scope, current binding, authorization and idempotency context. Read and lock the owner and any affected rows in deterministic order through the existing transaction path. Check revision, type and other guards on that state. Repeat on retry.
2. Decode one logical representation. Apply the requested create, body edit, metadata edit or deletion. Preserve fields outside the edit. Validate the complete resulting value, native restrictions and declared constraints. Reject unsupported guarantees. Preview uses the same checks and writes nothing.
3. Encode the authoritative row and associated data atomically. A changed durable owner gets one revision and one logical change for the transaction. A no-op, rejection or rolled-back write gets none. Retain previous revision, birth and available actor, agent, message and commit facts. Never claim an assertion was authenticated. Disclose missing evidence capabilities.
4. Maintain enabled projections in that transaction. If the available store cannot do so, disable the shortcut. Run hooks and publish results only after success. Replaying a committed request must return its recorded result without repeating the mutation.
5. Decode GET, list, search, query, count and history with the same mapping. Apply visibility, lifecycle, type and predicates before global ordering, limits and projection. Use a complete bounded scan when no index is suitable. Exceeding a bound produces an explicit limit failure. Pinned GET uses the historical snapshot, never the current body. A missing historical capability must be reported.

Prevent generic rows from entering native queues, counts, Issue guards, compaction, automated transitions and ordinary Issue exports. Require round-trip tests for authorized backup, restore, merge and sync. Block native edits that could damage the private envelope or bypass constraints. If the existing product cannot isolate a workspace, keep generic writes disabled there. A dedicated test workspace is appropriate for initial qualification.

### Generic reference navigation

Walk only declared reference fields of the selected schema, including nested records and the selected union arm. Preserve the exact authored reference. Omitted or null scope resolves relative to the owner. An explicit foreign scope or `uri` remains distinct. A pin selects a revision for resolution. Stop expansion at unsupported boundaries. Never substitute a local namesake. Ordinary JSON with an id field contributes no reference.

Use escaped JSON Pointers into the body, with zero-based array indices. For sets, project a deterministic array ordered by canonical element encoding before deriving positions. Repeated list entries produce separate occurrences. Inverse sets deduplicate owners. Bag traversal retains multiplicity. For an exact pinned lookup compare the pin too. Distinguish an identity-wide inverse from an exact reference lookup. The default for unconstrained generic references is to preserve dangling values. Deleting an owner removes only that owner's derived occurrences.

The baseline reads forward from the body and scans visible owners for inverse lookup. The following shortcut is optional and **off until proven**:

- Reserve type `bdp-ref` and synthetic external namespace `external:bdp-ref:`. Refuse activation on collision. For each owner and resolved target scope and ID, use the prefix plus lowercase hex SHA-256 of a canonical JSON array of scope and ID. Use a stable scope identity, never a transient mount. Store scope, ID and every pointer and optional pin in the dependency metadata. Verify the full key on lookup. A digest collision disables the shortcut.
- A list with B at r1 and r2 yields one synthetic row with two occurrences. A real dependency from the same source to B can coexist. Use the [external target index](../../internal/storage/schema/migrations/0043_drop_dependencies_generated_column.up.sql) for reverse lookup. Read real dependencies separately and combine results once.
- Replace by owner even when the new list is empty. Prove no leakage into native dependency queries, versions, events, sync or readiness. Require exact post-rollback state, no extra revisions and history-neutral rebuild. Existing dependency writes can version the source. If those controls fail, stay with scans or explicitly decline unsupported traversal.

### Known 1.5 limits

Native public IDs, restricted exact allocation, reserved metadata, finite JSON fidelity, bounded scans, retained package requirements, partial provenance and native annotation lifecycles remain visible limitations. Do not advertise arbitrary installations, historical inverse search, independent annotation revisions, arbitrary external resolution or cross-writer graph guarantees without qualification. RC7 requires no generic body column, dependency bead migration or dedicated index.

## Beads 2.0 Storage Model

Keep the 1.5 canonical encoding including the full TypeRef in private metadata, the actual title and body columns and native dependency rows. The following changes are ranked by implementation priority. Apply each behind a separate capability gate. Column and index names here specify logical keys. Use the dialect's bounded index types with exact comparisons and full-value verification for hashed keys.

| Rank | Change | Limitation relieved |
| --- | --- | --- |
| 0 | Serialize competing invariant checks | Concurrent writers can jointly close a forbidden cycle. |
| 1 | One nullable type key plus a derived registry | Repeated metadata reads and inconsistent ancestry tests. |
| 2 | Rebuildable reference index | Scans and synthetic dependency leakage. |
| 3 | Extended revision provenance | Incomplete or ambiguous attribution. |
| 4 | Sparse canonical names and aliases | Native public ID restrictions. |
| 5 | Enforce general declared graph constraints | Unsupported uniqueness, cardinality, endpoint and deletion promises. |

### 0. Coordinate writers

Use a shared conflict row per scope for the first implementation. Every writer affecting an invariant, including native dependency mutations, must update the same row with a fresh token in its transaction. Serialize or detect concurrent writes to that key. On a conflict discard the transaction completely, reread the graph and repeat all guards and checks on a fresh snapshot. Bound retries and report conflict on exhaustion. A process mutex alone cannot coordinate independent clients. Do not reset an entire shared working set on rejection.

Prove the mechanism separately on server and embedded Dolt. Seed J→K and concurrently propose K→L and L→J from two independent connections. Exactly one proposal may commit. Repeat for a cycle spanning three constrained kinds and for a competing unique key. Include disjoint writers and allowed soft cycles. A branch merge requires separate revalidation before exposing the merged graph. Never infer merge safety from transaction tests.

### 1. Type identity and membership

Add one nullable indexed `issues.bead_type_id`. Proposed representation is a signed BIGINT holding the first 64 bits of SHA-256 of the UTF-8 canonical JSON array `["bdp-type-v1",authority-or-null,type]`, interpreted big-endian in two's complement. Apply RFC 8785 for canonical JSON in this draft. Keep native Issue keys NULL and dispatch them by their explicit Issue mapping. A NULL key on a marked legacy row means decode its canonical TypeRef. Keep shared projections and wisp column lists compatible.

| Derived structure | Key | Contents |
| --- | --- | --- |
| `bead_types` | type ID, exact TypeRef unique | authority, relative type, source kind, parent ID, projection and extraction rules |
| `bead_type_closure` | (ancestor ID, descendant ID) | depth, reverse index (descendant ID, ancestor ID) |
| Visible member lookup | scope, generation, visible segments | exact installed ID and resolved TypeRef, including suffix candidates |

These can be in memory, temporary or persisted as disposable indexes. Build from retained packages and stored identities. Include abstract types and self rows at depth zero. Copy each parent's ancestors with depth incremented. Informal and media identities have self membership unless a rule declares otherwise. Look up inclusive membership by joining the selected ancestor's descendants to indexed owners or by an equivalent key-set lookup. Apply the identical relation to a locked write candidate.

The hash is an accelerator. Compare full keys on registry insert and rebuild. If different identities collide, disable the affected optimization and fall back to exact TypeRefs, including for guards. Never equate collided IDs or allocate a clone-local replacement. Store no binding names or suffixes in this key. A missing, stale or unverifiable derived generation must fall back to the authoritative path or refuse. A registry rebuild cannot recover lost package files.

### 2. Current reference occurrences

Use a separate `bead_refs` projection for generic references. Do not duplicate native dependency rows. The logical row is:

| Field | Meaning |
| --- | --- |
| `owner_id`, `pointer` | Primary key, internal owner ID plus escaped body pointer |
| `owner_revision` | Snapshot from which the occurrence was derived |
| `target_scope`, `target_id`, `target_rev` | Resolved scope identity, public ID and optional pin. Preserve the authored spelling in the body. |
| `local_target_id` | Nullable internal key only for a verified local binding |

Index (target_scope, target_id, target_rev, owner_id) and (local_target_id, owner_id). Include owner scope in all keys if a database hosts multiple scopes. Avoid a foreign key requiring the target to exist. Preserve unresolved, retired, pinned, foreign and URI references. Never cascade target deletion through the projection. Keep validated local identity across a retirement. An unresolved name must not silently retarget a bound historical reference.

Replace every occurrence owned by a changed row inside the write transaction. Never delete unrelated rows merely because they point to that owner. For reverse lookup verify the owner revision, visibility and reference identity. Combine generic rows and native dependencies through their respective schemas. Forward reads use the canonical values. History reads use the requested snapshots. Current reverse rows cannot answer a historical graph query.

Rebuild into a fresh generation from a consistent snapshot. Catch up later changes or restart under a writer barrier. Compare sorted full tuples and native graph results, then publish atomically. Remove any experimental synthetic rows only after proving history neutrality. A failed comparison keeps the old reader or scan path.

### 3. Revision evidence

Keep the existing (issue_id, revision) lookup. Add nullable actor and agent basis fields, inception and an extension object for the complete principals, roles, message and evidence metadata. Use the protocol vocabulary at the negotiated revision. Preserve distinctions among writer assertions, authenticated identities and unavailable evidence. Only the service sets commit time, previous revision and authentication facts. Preserve inception across edits in the same lifetime. Start a new lifetime only under an explicit revive policy.

Capture facts in the same transaction as the snapshot. Reject forged service facts. Keep older evidence unknown when absent. Round-trip receipt, current GET, pinned GET, change feed and retirement wherever offered. Retain lossless encoding for all supported values. If a database JSON conversion would lose fidelity, use canonical UTF-8 JSON bytes for the affected payload or refuse before mutation.

### 4. Public names

Add `bead_names(scope, name, issue_id, canonical)` with unique (scope, name) and an index on (scope, issue_id, canonical). Use exact, case-sensitive names. Enforce at most one canonical name per owner under the writer barrier. Bind aliases directly to the internal ID. Enforce one public collision domain across canonical names, aliases, legacy fallback IDs and retired names. Keep installed system addresses reserved.

A legacy row with no canonical override uses its native ID. Once overridden, expose the canonical name on reads. Accept the old spelling only if intentionally retained as an alias. Never expose a private key as a fallback for an overridden row. Reserve names on retirement, even when the issue disappears. No cascading deletion of name history. Keep name changes and tombstones in durable versioned data sufficient to resolve earlier pins. Never recycle an alias onto another identity. The first slice supports immutable canonical overrides and additive aliases. Refuse renames until a historical binding record is available.

Resolve bindings before local graph joins. Preserve authored references, including aliases and pins. Do not apply member suffix matching to these names. An opaque revision token may carry an internal identifier.

### 5. Declared constraints

Validate only declared reference paths. Enforce endpoint assignability using the same type relation as queries. Define uniqueness keys, direction, family membership, reflexivity and deletion behavior per declaration. Compare normalized identities across aliases. For local scheduling edges use unpinned local endpoint identities. When the declaration does not specify whether pins participate in a constraint, decline constrained pinned writes. Never drop a pin to make validation succeed.

Evaluate the proposed final graph including removals and all changes in a batch. Traverse the union of declared acyclic kinds. Reject a path back to its start. Enforce singleton and composite keys independently. Resolve delete actions before mutation, check permissions and revisions of all affected owners and deduplicate them. Reject a partial cascade. A failed check leaves rows, names, revisions, change feed and indexes unchanged. Validate imports and merges against the same rules.

### Migration and recovery

Use additive, replay-safe schema changes following the [migration guide](../../internal/storage/schema/migrations/README.md). Test empty creation, interrupted migration after each DDL statement, restart, clone, merge and replay. Start readers on the old path. Backfill derived data without logical revisions, compare against a clean rebuild and enable indexed reads only after parity. Disable derived reads on drift. Preserve canonical facts and use compatible readers for new name and evidence data. Do not roll back by dropping authoritative columns. Block incompatible older writers after a new invariant becomes mandatory.

## Issue and its projection

This is a proposed revision of the [Issue package](https://github.com/gastownhall/bdp/blob/f08e13b474abb4eeb5da9989e4cec24809aa7ae3/specs/src/packages/issue/issue.lumen.md). Preserve the source's field constraints, documentation, CLI hints and lifecycle rules. The examples elide existing attributes. Two decisions remain open for review. Should a child author its own parent, reversing the native history owner? Which non-Issue targets should move to named reference fields? This draft retains all existing kinds so an adapter can handle existing rows during review.

```lumen
type Issue is Bead {
  ---extern.bdp.title: true
  title:    string,
  status:   string,
  priority: integer { 0..4 },
  ---extern.bdp.body: true
  description?:        text,
  acceptanceCriteria?: text,
  design?:             text,
  notes?:              text,
  owner?:              string,
  assignee?:           string,
  estimatedMinutes?:   integer { min: 0 },
  specId?:             text,
  externalRef?:        string,
  sourceSystem?:       text,
  startedAt?:   Timestamp,
  closedAt?:    Timestamp,
  closeReason?: text,
  deferUntil?:  Timestamp,
  dueAt?:       Timestamp,
  pinned?: bool,

  readonly dependencies: set<Dependency>,
  computed blocks: set<ref<Issue>>,
  computed blockedBy: set<ref<Issue>>,
  computed children: set<ref<Issue>>,
  computed parent?: ref<Issue>,
  computed related: set<ref<Issue>>,

  computed isBlocked:      bool,
  computed blockedByCount: integer,
  computed labels:       set<ref<Label>>,
  computed comments:     [ ref<Comment> ],
  computed createdBy: text,
  computed updatedAt: Timestamp,
  readonly closedBySession:  text,
  readonly arrivalSeq:       integer,
  readonly leaseExpiresAt:   Timestamp,
  readonly heartbeatAt:      Timestamp,
  readonly leaseGrantedNode: text,
  readonly compactionLevel:  integer,
  readonly compactedAt:      Timestamp,
}

type Dependency {
  kind: DependencyKind,
  target: ref<resource>,
  threadId?: text,
  readonly createdBy: text,
  readonly createdAt: Timestamp,
  details?: Metadata
}

type HardBlocking is "Blocks" | "ConditionalBlocks" | "WaitsFor"
type ReadyAffecting is HardBlocking | "ParentChild"

type DependencyKind is ReadyAffecting
  | "Related" | "DiscoveredFrom"
  | "RepliesTo" | "RelatesTo" | "Duplicates"
  | "Supersedes" | "AuthoredBy" | "AssignedTo"
  | "ApprovedBy" | "Attests" | "Tracks"
  | "Until" | "CausedBy" | "Validates"
  | "DelegatedFrom"

type DependencyEntry {
  source: ref<Issue>,
  dependency: Dependency
}
```

### Native mapping

Use the existing Issue codec and native kind mapping. Map title, description, status and priority directly. Map remaining stored fields through the existing Issue field codecs, including snake-case equivalents for lifecycle, ownership and lease fields. Keep owner and assignee as strings. Preserve the closedAt distinction and service-only lease and compaction state. Derive createdBy and updatedAt from the available creation and revision facts. Keep labels and comments on native paths. Never create synthetic dependency rows for these native projections. Missing required evidence must be reported as a capability gap.

The [current package](https://github.com/gastownhall/bdp/blob/f08e13b474abb4eeb5da9989e4cec24809aa7ae3/specs/src/packages/issue/issue.lumen.md#L493-L530) requires independent dependency identity and tombstones. This proposal replaces those rules and the ban on stored dependency fields. Deployment requires a coordinated package and consumer change.

- The source Issue owns an unordered set of Dependency values. Use `readonly` initially so add/remove operations control validation. A dependency is a stored value. Its internal [row ID](../../internal/storage/schema/migrations/0050_dependencies_deterministic_id.up.sql) stays private. No sibling bead, descriptor or independent tombstone is created.
- Map native issue_id to the owner and the active target column to the target reference. Translate the listed kinds to their native kebab-case spellings. Map created_by, created_at, thread_id and type-specific metadata to createdBy, createdAt, threadId and details. Preserve WaitsFor gate, spawner and alsoBlocks. Preserve unknown native kinds through native operations. Refuse a projection that would omit or misclassify one until an extension mapping is agreed.
- One ordered endpoint pair may carry only one native dependency across all kinds. Check target identity explicitly because set equality alone would permit two kinds. Refuse a duplicate add. Change kind by remove and re-add. A metadata-only change versions the source. Do not invent a stable set position. Emit a deterministic order for serialization only.
- Require Issue targets for ReadyAffecting. Keep the broader resource target for attribution and other supported links. Refuse unsupported targets or pins rather than losing their meaning. Check Blocks, ConditionalBlocks and ParentChild together for cycles. Permit legitimate mutual WaitsFor gates and soft cycles.
- The [writer](../../internal/storage/issueops/dependencies.go) versions the source. The [history writer](../../internal/storage/issueops/version_history.go) snapshots its dependency values. An edit changes each affected owner once. Reading a computed inverse never writes a revision. A target retirement removes incoming ready-affecting links if the full cascade can be authorized and committed. Other links may dangle. Reject an unrepresentable delete policy before mutation.

### Direction and operations

| Stored value on A targeting B | Visible projections |
| --- | --- |
| Blocks, ConditionalBlocks or WaitsFor | B belongs to A.blockedBy and A belongs to B.blocks. These are structural sets. Evaluate native gate and lifecycle rules for isBlocked and blockedByCount. |
| ParentChild | B belongs to A.children. B.parent is A. Retain native parent ownership for this draft. Enforce at most one incoming parent before advertising a singleton. Reject inconsistent data instead of selecting an arbitrary parent. |
| Related | Union both directions for the symmetric visible set. Deduplicate reciprocal declarations. Each stored declaration belongs to its own source. |
| Other | Retain the exact kind, target and data. Never infer scheduling semantics from a path prefix. |

Example after adding a blocker to A:

```yaml
issue_id: A
depends_on_issue_id: B
type: blocks
created_by: alice
created_at: "2026-12-18T12:00:00Z"
metadata: {}
```

A's stored dependencies now contain one Blocks value targeting B. No extra resource is allocated. A's previous revision still has an empty collection. B's inverse includes A. B receives no dependency edit. Removing the value advances A again. The inverse disappears.

Return a DependencyEntry with a revision-qualified source when a result must stand alone, including addDependency, listDependencies and listBlockingAnnotations. Return the resulting source revision for removeDependency. Retain graph navigation by kind and endpoints. A generic graph result must allow an owner and occurrence instead of requiring an independent edge resource. Use owner revision, kind and target identity for a native dependency. Coordinate this wire change with the graph and sync consumers before claiming compatibility.

## Memory and its projection

The [Memory package](https://github.com/gastownhall/bdp/blob/f08e13b474abb4eeb5da9989e4cec24809aa7ae3/specs/src/packages/memory/memory.lumen.md) is the first generic example. Preserve its optional nonempty title, required Markdown string (possibly empty) and optional nonempty descriptive status. The long-term choice between an owned successor reference and a separate successor resource remains open. Keep the existing successor projection separate from the stored fields pending the package's graph redesign. A missing successor yields absence. Do not fabricate a relationship identity.

```lumen
type Memory is Bead {
  ---extern.bdp.title: true
  title?: string,
  ---extern.bdp.body: true
  body: markdown,
  status?: string,
  computed supersededBy?: ref<SupersededBy>
}
```

The projection applies to the concrete Memory refinements Policy, Requirement, Scenario and Specification. Reject direct creation of abstract Constraint. Under the existing Memory package, References, SupersededBy, Requires, Subrequirement and SubjectTo have separate contracts. Keep unsupported operations unavailable until implemented. In particular, never emulate a unique successor or single parent without enforcing it under concurrency. Allow Requires cycles with terminating traversal. A future change to owned references needs its own package ruling.

### Worked round trip

For illustration the visible descriptor is `/sys/packages/notes/Memory`. Resolve `Memory` when unique, or use that exact installed ID. Both select the same TypeRef. Here is the logical representation with revision and service facts elided:

```yaml
id: {id: bd-123}
type: Memory
authority: https://example.org/packages/memory/1.0.0
body:
  title: Migration policy
  body: "All migrations must be additive.\n"
  status: ratified
metadata:
  importance: high
```

The durable row in 1.5 is:

```yaml
id: bd-123
issue_type: bead
title: Migration policy
description: "All migrations must be additive.\n"
status: open
priority: 2
metadata:
  importance: high
  $bdp:
    v: 1
    authority: https://example.org/packages/memory/1.0.0
    type: Memory
    titleState: column
    bodyState: column
    properties:
      status: ratified
```

The 2.0 row adds only the derived type key. With the proposed hash, the UTF-8 input `["bdp-type-v1","https://example.org/packages/memory/1.0.0","Memory"]` yields `bead_type_id = -1472762389087430531`. Both reads reconstruct the logical representation above. No relationship row is implied by these fields. A title-free Memory stores the physical ID as title, records missing and omits title on read. An empty body returns the empty string. A metadata replacement cannot erase the type or status. Native search can accelerate ordinary title and description searches. Recheck the logical values and include overflow cases so searchable content is complete and filler never matches.

Use the package's remember operation to allocate a new ID or upsert the requested Memory key. Reject an existing non-Memory key. Validate the operation's required title separately from the type's optional title. For this draft, default an omitted body to empty on creation and preserve an existing body on edit. Recall returns the content view. Memories returns matching summaries across visible Memory descendants. Forget deletes through the normal guard and tombstone path. Keep [native key/value memories](../../internal/storage/memoryops/memories.go) independent. No implicit import, dual write or CLI takeover.

### Shared acceptance matrix

| Fixture | Pass condition |
| --- | --- |
| Two aliases of one package, then two versions with the same member name | First resolves uniquely by type identity. Second rejects shorthand. An exact mount resolves each version. Reads of old beads retain the old definition after rebinding. |
| Hidden type and nested module | No disclosure through ambiguity errors. Suffixes match segments only. Cross-scope requests resolve separately. |
| Two types named Foo with different authorities | Exact qualification distinguishes them in list, query, count, update, preview and delete. Unrelated path prefixes fail guards with unchanged GET. |
| Memory plus ordinary Issue | CRUD, native isolation, CLI output, independent edits, search, history, restore and guarded delete all use the same mapping. Test absent, null where permitted, Unicode, empty strings, overflow and large integers. |
| Repeated refs, two pins, a URI, a foreign namesake, an ordinary object with id | Preserve occurrences and identity. No false cycle or local expansion. Replace with zero references, roll back a failed edit and compare the index with a rebuild. |
| Native dependency and a generic ref to the same target | One native dependency, one generic occurrence, no duplication in either view. Compare inverse visibility, source snapshots and target retirement. |
| Untrusted migration or mixed-version client | Refuse lossy writes and unsupported constraints before mutation. Demonstrate safe fallback or disable the feature. |

## Appendix — PostgreSQL

The Rust PostgreSQL reference provider at `0a5c0eaa` is a useful comparison point. It uses an append-only resources table with (scope, id, rev) lookup and ordinal indexes for current state and feed reads. Bead properties and metadata use JSONB. A scope-wide transaction advisory lock coordinates writes. The reference store can materialize type and reference indexes differently from Dolt. The provider derives an edge index. The HTTP graph path separately evaluates visible relationship documents. A separate Issue sync example has a mutable Issue table and dedicated links. Its behavior does not establish generic storage conformance.

### What the candidate demonstrated

Against the frozen BDP spec at `57f0fbef`, the supplemental HTTP identity exercise passed 82 of 82 checks on each fresh PostgreSQL and in-memory service. This covered the earlier false type guards, missing declared ancestry and two spurious cycle failures. Four additional cases per store checked create, GET, keyed replay and GET across those two providers and the unversioned filesystem provider. Filesystem received only those four cases. The results cover in-process HTTP behavior. Direct SQL, restart safety and the proposed RC7 model require separate qualification.

| Area | Installed HTTP path | Direct PostgreSQL path |
| --- | --- | --- |
| Type membership | Uses reflected ancestry, including guard evaluation on the locked head. Automatic lookup remains incomplete for reserved package names. | Still infers ancestry from a path prefix. |
| Authority | Omitting a type edit keeps the existing type. Pinned write authorities are explicitly refused. | Legacy scope and ID columns cannot represent a separate authority revision. A direct write can lose that pin. |
| References | Installed writes recognize local relationship shapes. HTTP graph scans visible documents independently. | Native writes also infer top-level references from JSON. The index holds local adjacency. A walk stops at a foreign target. |

The candidate replaces an owner's rows across shape changes. Neither path records every declared reference occurrence. Retiring an endpoint can remove adjacency while leaving a visible relationship document. Compare the same visible subset on both paths before drawing conclusions about consistency. Pinned graph views, dangling endpoint display and caller evidence retention remain policy questions.

### First isolated experiments, in order

1. Resolve explicit TypeRefs, exact installed IDs and visible type shorthand against one catalog generation. Test two mounts of one definition, a hidden candidate, conflicting imported closures, a rebind and a retry. Use complete case-sensitive segments and deduplicate by immutable authority URI and relative member path.
2. Share declared ancestry across direct predicates, HTTP reads and locked write guards. Reject unrepresentable authority pins before mutation. Check a false prefix, an unrelated spelling with a declared parent and a different authority revision.
3. Compare schema-directed scans, owner-replaced occurrence tuples and a clean rebuild. Exercise repeated positions, URI and foreign targets, pins, ordinary JSON, both traversal directions, edits, retirement and rollback. Compare the corresponding visible HTTP relationships.

### Subsequent design work

Keep the full logical JSON body authoritative for the reference store and project search fields as useful. Compare representations with Beads, including metadata-only edits, caller evidence, basis and inception. Once the Issue and Memory designs are settled, test source-owned dependencies, old and current revisions and mixed-family constraints with two independent writers. Preserve scope serialization until an alternative proves equivalent.

Reuse one behavioral corpus across PostgreSQL, an isolated Dolt reference store and Beads OSS. Report unsupported capabilities, open semantic questions and measured passes separately. Keep experimental results separate from release scoring.
