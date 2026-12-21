# Issue cutover for the dedicated RC7 store

The contract is the built-in manifest in [rc7](../httpapi/rc7/manifest.json).
Only verified installed members are callable. Unavailable operations must
fail without attempting a local or proposed write. This is an engineering
profile, not a migration of existing workspaces.

## Issue operations and related package bindings

| Members | Evidence | Boundary |
| --- | --- | --- |
| addDependency, removeDependency, listDependencies, countDependencyEdges | TestEmbeddedRC7Dependencies and TestGraphServerDependencies check 19 tags, pair removal and immediate GET | Native dependency rows own the edges. The temporary index reads them. |
| listRelatedIssues, getDependencyTree, listDependencyCycles | Same two suites, graph and cycle cases | Local floating endpoints |
| listReadyWork, countReadyWork, listBlockedIssues, listBlockingDependencies | work-queue in both suites, TestRC7DomainProjection | Named remote and projected commands are distinct from hand-written command handlers |
| compareAndSetMetadata | issue-fields in both suites, TestRC7DomainProjection | Missing versus null, reserved key refusal, large integer and stale value |
| closeIssue, reopenIssue | lifecycle and special-issues in both suites | Native transition policy and typed failures. No authorized force override. |
| claimIssue, claimNextIssue, releaseIssue, heartbeatIssue, deferIssue | claim-workflow in both suites | Caller provenance, native leases and transaction-scoped selection. No automatic reclaim. |
| reclaimIssues | reclaim in both suites, expired and foreign leases on Dolt server | Native expiry and replica checks after typed filtering |
| getContext, getStats | work-queue in both suites | Ephemeral summaries of the visible Issue graph |
| annotation/addComment | annotation-timeline in both suites, Annotation listComments and whole GET | Dedicated store only, no caller impersonation |
| Core create and update on Issue types | issue-fields, native-epic, title-width and TestIssueNativeVocabulary | The enum test checks 13 mappings. It does not establish every subtype's creation rules. |

The draft moves comment creation and the timeline to Annotation.
Use `bd package annotation comment ID TEXT` to write to a live local bead.
An older verified Issue writer still takes an Issue argument. Neither writer
retries a refusal against the other package.

The two unmounted Issue declarations are advanceMolecule and sweepIssues.
They and compareAndSetMetadata are intended for beads-common. Keep the
verified Issue metadata operation available until that replacement is installed.
Retirement on this unversioned profile permits ID reuse.

## Disposition of the 43 legacy Issue names

Names below omit the old issue/ prefix. A replacement indicates the intended
contract. It does not imply every old flag or output shape has parity.

| Count | Legacy names | Destination or gap |
| ---: | --- | --- |
| 6 | dep/add, dep/remove, dep/count, dep/list, dep/tree, dep/cycles | Installed Issue dependency operations above |
| 3 | ready, readyCount, blocked | Installed Issue queue reads |
| 2 | create, update | Core writes with the installed Issue TypeRef and native columns |
| 4 | assign, priority, edit, undefer | Core update where semantics match. Editor and guarded workflow parity pending |
| 2 | close, reopen | Installed Issue lifecycle operations |
| 3 | defer, heartbeat, unclaim | Installed Issue lease operations |
| 1 | reclaim | Installed Issue lease recovery |
| 2 | mol/advance, note | Pending Issue operations and Annotation integration |
| 2 | duplicates, findDuplicates | Beads Common reports, unavailable here |
| 4 | gate/addWaiter, gate/check, gate/create, gate/list | Product workflow disposition pending |
| 5 | mol/burn, mol/current, mol/distill, mol/progress, mol/squash | Product workflow disposition pending |
| 9 | epic/status, orphans, promote, purge, q, recomputeBlocked, setState, state, status | Client or product disposition pending. Epic rollups alone do not establish command parity. |

The legacy catalog and its separate test lane still exist. The dedicated
profile skips construction of that command inventory. The primary projection
test checks both qualified and flat trees, and rejects descriptor tampering.

## Public IDs

On Core create, omit `requestedId` to mint an ID under the workspace prefix.
Use `{"kind":"prefix","value":"demo-lane-"}` in a `demo` workspace to request
a narrower prefix. Native Issues must retain their workspace prefix. An exact
name collision fails without replacing the original. The allocated-identity
cases check the returned IDs against independent reads in both storage modes.

## Connected CLI

For a dedicated BDP workspace select the built-in snapshot on the client
with `BD_EXPERIMENTAL_GENERIC_SNAPSHOT=builtin:rc7`. After `bd connect`,
the following commands use the verified Issue projection at the root.

* `bd ready --type Task`, `bd ready-count`, `bd blocked`, `bd blocking-annotations`
* `bd dep add`, `remove`, `edges`, `list`, `count`, `tree`, `cycles`
* `bd metadata compare-and-set`
* `bd claim ID`, `bd heartbeat ID`, `bd unclaim ID`, `bd claim-next --type Task`
* `bd defer ID 2035-01-01T00:00:00Z` (the installed parameter is positional)
* `bd close ID --reason done`, `bd reopen ID --reason regression`

Put the command first. Named selectors use the existing remote tree. The
explicit form `bd package issue dep count` is useful to check the binding.
These are package commands with their declared parameters. They do not
emulate arbitrary native options. Local stores and v0 keep native commands.

Native Core list uses the installed Issue authority only when discovery
verifies both the Core binding and Issue queue descriptor. Legacy providers
keep their prior type names. The server loads native rows, labels, comment
counts and dependencies in batches on the same Dolt transaction. The
embedded implementation still reads one row at a time for comparison.

The special-issues cases in both dependency suites exercise Message, Event,
Molecule and Gate creation, Gate edits, Milestone closeability and rollback of
two refused closes. The Milestone predicate checks all stored incoming Issue
edges, including tracks. Blocking and open-child rules still apply separately.
The issue-fields case checks sourceSystem edits. TestSourceSystemNotInGeneralUpdateFields
keeps that permission out of the general native update vocabulary.
