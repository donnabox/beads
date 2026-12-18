# RC7 on the existing Beads store

Draft for the Beads OSS provider. The immediate question is whether a durable Memory and an ordinary Issue can share a workspace without making a Memory schedulable work. RC7 assumes the existing schema, migrations, storage interfaces and Dolt engine. Provider, configuration and client changes are in scope for a later implementation. This note changes none of them.

## One durable generic row

Use one reserved custom `issue_type` value, provisionally `bead`, for all generic beads. Reject a conflicting workspace configuration. Keep it out of `types.infra`, which [routes creation to wisps](../../internal/storage/issueops/execution.go). Ordinary issues continue through their existing mapping. Leave native [key/value memories](../../internal/storage/memoryops/memories.go) alone. A bridge or import requires an explicit choice.

| Logical value | Existing storage |
| --- | --- |
| TypeRef | Provider-owned metadata under `$bdp` holds separate `type` and `authority` values, retaining scope, ID and optional revision. Resolve against the exact installed binding. |
| Designated title | `issues.title`. A required physical fallback never invents a logical title. |
| Designated Markdown body | `issues.description`. This is authoritative for the selected property. |
| Other authored body properties | `$bdp.properties`. Keep references in the body with their authored scope, ID and pin. |
| Writable metadata | Remaining metadata. Hide the reserved namespace and reject attempts to overwrite it, including whole-object replacements that would erase it. |
| Identity, history and attribution | Native IDs, durable Issue revisions, existing actor, agent, message and timestamps. |
| Labels and comments | Native tables and native revision and deletion behavior. |

Use the same two property designations for CLI, Markdown and storage. Each installed type may designate at most one effective string field per role after inheritance. Require distinct, stored fields for this mapping. Freeze the mapping with the binding. Do not infer it from names. Preserve missing, null and empty strings with explicit presence data. Use a lossless overflow encoding or refuse before writing. Native titles require 1–500 bytes. Test numeric fidelity through JSON storage and history, including 9007199254740993. Never round or truncate silently.

For example, `memory/Memory` maps title and body to title and description. Its descriptive status belongs in `$bdp.properties.status`. The native workflow status and priority remain legal internal values. A Decision could map question and rationale to the same two columns. No extra body column is planned if the mapping proves lossless.

## Dependencies belong to the source Issue

Store the outgoing collection in the existing dependencies table. A dependency is a value with a target reference, kind and optional data. Its source is the containing Issue. The native row key remains internal. The [writer](../../internal/storage/issueops/dependencies.go) versions the source on change and the [history writer](../../internal/storage/issueops/version_history.go) includes its outgoing dependencies. Do not create another issue row or a second copy of each dependency.

For A blocked by B, add Blocks to A with target B. A advances once. B's inverse view changes without a dependency edit to B. Reading the old revision of A shows the old collection. Removing the value advances A and creates no independently addressable edge tombstone. A change-free write mints no revision. Batch edits check the final collection atomically. Recompute readiness independently.

Preserve one dependency per ordered pair across kinds. Validate Issue targets for the readiness family. Check cycles across Blocks, ConditionalBlocks and ParentChild together. Allow legitimate mutual WaitsFor gates and soft cycles. ParentChild runs from parent to child. Target deletion removes ready-affecting links and versions affected surviving owners where supported. Other links may dangle. Reject requests whose required deletion or endpoint semantics cannot be preserved. Source deletion retires its current collection.

This requires a change to the [BDP Issue draft](https://github.com/gastownhall/bdp/blob/f08e13b474abb4eeb5da9989e4cec24809aa7ae3/specs/src/packages/issue/issue.lumen.md). It currently gives each edge its own revision. A provider cannot claim that contract by relabeling a source revision.

## Optional shortcut for other reference properties

Start with schema-directed reads and bounded scans. Refuse a query that exceeds the bound without returning a partial answer. Experiment separately with a reserved non-blocking dependency type `bdp-ref` and synthetic external target `external:bdp-ref:<digest>`. Hash the normalized scope and ID together using a stable length-delimited encoding. Verify the complete identity after lookup. Reject namespace conflicts. This avoids a collision with a genuine local dependency to the same target.

Group by owner and target identity. Store the full identity and every occurrence's escaped JSON Pointer and optional pin in row metadata. For example, two list entries for B at r1 and r2 use one row with two occurrences. An unrelated object containing an id produces none. Use the [external target index](../../internal/storage/schema/migrations/0043_drop_dependencies_generated_column.up.sql) for reverse lookups. Union the visible results with genuine dependencies exactly once. Never expand a foreign or URI target as a local namesake.

**The shortcut is unproven.** Dependency writes already affect snapshots and counts. Enable it only if existing interfaces support atomic replacement, including zero occurrences, without extra revisions, leakage into native commands, false readiness, or history changes on rebuild. Verify rollback and repair after native edits. Otherwise keep scans or decline the capability. A storage change is outside RC7.

## Release gates and limits

1. Exercise create, GET, list, search, query, edit, guarded delete and pinned read on durable Memory alongside native Issues. Match predicates before paging. Compare absence, null, empty, Unicode and overflow across restart and history. Preserve metadata on independent body edits and vice versa.
2. Check native list, ready, counts, search, export, hooks, sync and direct editing. A Memory must never become a work item. A marker must never be accepted as an Issue by an Issue guard. If isolation or lossless history fails, leave generic writes disabled by default. Test server and embedded paths separately.
3. Compare add, duplicate, metadata edit, remove and failed guards with complete before and after snapshots. Use two independent writers to try closing a mixed cycle. Require one refusal and no partial effects before advertising that invariant.
4. RC7 has restricted native IDs, a reserved metadata key, unindexed extra properties, fixed supported bindings and partial provenance. It makes no blanket claim for aliases, arbitrary installs, remote resolution, historical reverse traversal, independently versioned annotations or generic graph constraints. Decline unsupported operations explicitly. Keep the frozen RC6 profile separate.

## Ranked follow-ups

| Rank | Change | Limitation relieved |
| --- | --- | --- |
| 0 | Coordinate conflicting writers and revalidate on retry | Concurrent cycle and cardinality checks can otherwise both succeed. |
| 1 | Two nullable TypeRef columns for type and authority, plus a compact type registry with declared ancestry | Metadata-only identity and expensive or inconsistent type tests. Use one parent and the same membership logic for guards and reads. |
| 2 | Dedicated rebuildable reference occurrence index if needed | Scans, synthetic row leakage and expensive inverse traversal. Leave native dependencies in place. |
| 3 | Extend revision history with actor and agent evidence basis, inception and full provenance JSON | Incomplete attribution and evidence retention. |
| 4 | Sparse `bead_names` table with canonical flag and aliases | Restricted public IDs. Fall back to native IDs for unbound legacy rows. Protect old pins against name reuse. |
| 5 | General declarative constraints | Unverified endpoint, uniqueness, cardinality, mixed-cycle and deletion rules. |

Keep native labels and comments until a concrete requirement demands independent history. Compare behavior across PostgreSQL, standalone Dolt and Beads using the same fixtures. No generic body migration or dependency reification is required by this plan.
