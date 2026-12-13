# Stage 2: drive asbuilt to zero, one operation at a time

Plan of record for Stage 2 of the BDP bridge. Agreed with Donna on 2026-12-11. Owner: Brianna.

## The idea

In Stage 1, `bd serve --protocol bdp` serves **asbuilt**: bd's 45 v0 operations, each tunnelled as a BDP `call` (`sys/packages/asbuilt/<op>`). That is what Stage 1 merges upstream (gastownhall/beads#8731).

In Stage 2 the packages are the canonical surface: `issue`, `stdlib`, `memory` and `ops`. We move bd onto them **one operation at a time**:

1. Once a package operation is ready to replace an asbuilt operation, bd serve implements it.
2. bd's client sends the package operation instead of the asbuilt one.
3. The asbuilt operation stops being offered.
4. CI passes at every step.

The goal is to drive asbuilt's count to zero.

**Scope: operations only, stdlib first, then issue.**
- An asbuilt operation whose successor is a Core primitive (`show`, `create`, `patch`, `pull`) stays as it is for now. Primitives are a later decision.
- Some package operations are not implementable on bd: the `memory` package's relationship operations, for one. None of them is an asbuilt operation, so none blocks the count.

The ledger below says which operation falls where.

## Step 0: CI must run bd over BDP

Today nothing in CI runs bd over BDP. Stage 1 left the e2e tier able to run over BDP (`backend/http/e2e_bdp_test.go`, switched on by `BEADS_TEST_PROTOCOL=bdp`): every e2e workspace connects with `bd connect <addr>/v-bdp --protocol bdp`. But no `.bazelrc` config or workflow sets that variable. So "CI passes" says nothing about BDP yet.

Step 0 is a CI lane that runs the e2e tier with `BEADS_TEST_PROTOCOL=bdp`, required like the other served tiers. Nothing below starts before it is green.

## The ledger

One table in bd holds every asbuilt operation and its state:

- **asbuilt**: still served and sent as `sys/packages/asbuilt/<op>`.
- **replaced by `<package>/<op>`**: bd serve serves the package operation, the client sends it, and asbuilt no longer offers the old one.

Both sides read the same table:

- **bd serve** reflects only the asbuilt operations still in state asbuilt. A call to a replaced one answers `resource-not-found`: the operation is gone, not refused. Each replaced operation's successor is reflected as an Operation bead, carrying its CLI hints in `metadata.extern.cli` (gastownhall/bdp#699, #841).
- **bd's client** decides per operation in its BDP dispatcher (`internal/httpclient/wire/bdp_dispatch.go`), which already sends every v0 request as one call. For a replaced operation, it sends the successor and maps the answer back to the v0 response. Nothing above the dispatcher changes: no command, flag or output.

**The guard test** holds four checks:
- every one of the 45 is in exactly one state;
- every successor is served and reflected by bd serve;
- no replaced operation is reflected or callable as asbuilt;
- the test prints the asbuilt count, so its fall is visible in every CI run.

## One operation, one PR

Each PR moves one operation, or a small family that shares one successor:

1. **bd serve implements the successor** in its call layer, over the same `issueops` call the asbuilt handler makes today. That keeps the behavior identical.
2. **The client maps** the v0 request to the successor's arguments, and its outcome back to the v0 response.
3. **The ledger entry flips.**
4. **The e2e expectations move.** The BDP run pins each call as the v0 request it carries (`httpapi.BDPCallTarget`). For a replaced operation, it pins the package call instead.
5. **CI is green**, including the step 0 lane.

**Ready to replace** means three things:
- the package text for the successor is settled, with no open ruling;
- the conformance kit has cases for it;
- the e2e tier passes over the new path.

## The ledger at the start

The 45 operations are as bd serve reflects them today, from `internal/httpapi/spec/openapi.v0.yaml`. The successors are taken from the package catalogs on gastownhall/bdp main.

**Order: stdlib first, then issue** (Donna, 2026-12-11). Then the four `memory` operations bd has, then `ops`.

### Wave 1: stdlib (8, and 1 waiting)

| asbuilt | successor | note |
|---|---|---|
| `queryIssues` | `stdlib/query` | |
| `countIssues` | `stdlib/count` | |
| `batchGetIssues` | `stdlib/showMany` | |
| `listRelatedIssues` | `stdlib/graph` | to confirm: one hop over the relates-to edges |
| `deleteIssues` | `stdlib/deleteMany` | |
| `applyBatch` | `stdlib/batch` | |
| `batchCloseIssues` | `stdlib/batch` | its items are `issue/close` calls, so it follows `closeIssue` in wave 2 |
| `batchCreateIssues` | `stdlib/batch` | its items are `create` calls, a primitive, so it may wait with the primitives |
| `listIssues` | `stdlib/listResources` | waits on the design on gastownhall/bdp#820 (#800's ruling) |

### Wave 2: issue (23)

Reads first:

| asbuilt | successor | command |
|---|---|---|
| `getContext` | `issue/context` | `context` |
| `getStats` | `issue/stats` | `stats` |
| `listReadyWork` | `issue/ready` | `ready` |
| `countReadyWork` | `issue/ready-count` | `ready-count` |
| `listBlockedIssues` | `issue/blocked` | `blocked` |
| `listDependencies` | `issue/dep/list` | `dep list` |
| `countDependencyEdges` | `issue/dep/count` | `dep count` |
| `getDependencyTree` | `issue/dep/tree` | `dep tree` |
| `listDependencyCycles` | `issue/dep/cycles` | `dep cycles` |
| `listBlockingAnnotations` | `issue/blocking-annotations` | `blocking-annotations` |

Then writes:

| asbuilt | successor | command |
|---|---|---|
| `claimIssue` | `issue/update` | `update --claim` (folded 2026-12-12) |
| `releaseIssue` | `issue/unclaim` | `unclaim` |
| `heartbeatIssue` | `issue/heartbeat` | `heartbeat` |
| `claimNextIssue` | `issue/claim-next` | `claim-next` |
| `reclaimIssues` | `issue/reclaim` | `reclaim` |
| `closeIssue` | `issue/close` | `close` |
| `reopenIssue` | `issue/reopen` | `reopen` |
| `advanceMolecule` | `issue/advance` | `advance` |
| `addComment` | `issue/comment` | `comment` |
| `compareAndSetMetadata` | `issue/metadata/compare-and-set` | `metadata compare-and-set` |
| `addDependencies` | `issue/dep/add` | `dep add` |
| `removeDependency` | `issue/dep/remove` | `dep remove` |
| `sweepIssues` | `issue/sweepIssues` | `purge` |

### Wave 3: memory (4)

bd's `remember`, `forget`, `memories` and `recall` fit the `memory` package's operations.

| asbuilt | successor | command |
|---|---|---|
| `rememberMemory` | `memory/remember` | `remember` |
| `forgetMemory` | `memory/forget` | `forget` |
| `listMemories` | `memory/memories` | `memories` |
| `getMemory` | `memory/recall` | `recall` |

The package's relationship operations (`reference`, `requires`, `supersede` and the reads over them) are not implementable on bd. They are not asbuilt operations either, and nothing in CI uses them, so they are out of this plan.

### Later: ops (5)

| asbuilt | successor |
|---|---|
| `health` | `ops/health` |
| `listSettings` | `ops/config/list` |
| `getSetting` | `ops/config/get` |
| `setSetting` | `ops/config/set` |
| `unsetSetting` | `ops/config/unset` |

### Not now: the successor is a Core primitive (4)

| asbuilt | primitive |
|---|---|
| `createIssue` | `create` |
| `getIssue` | `show` |
| `updateIssue` | `patch` |
| `listEvents` | `pull` on the changefeed (see gastownhall/bdp#705) |

**Totals:**
- 8 stdlib now, plus `listIssues` once `listResources` exists;
- 23 issue;
- 4 memory;
- 5 ops later;
- 4 primitives not now.

That's 45. What remains as asbuilt after this pass is the four primitives, plus `batchCreateIssues` if it has to wait for them.

## Where the work lands

- Each operation's PR is a donnabox/beads PR stacked on `stage2/bd-connect`, the branch of gastownhall/beads#8765. Upstream landing goes in batches, on Donna's word.
- The successors' package text is in gastownhall/bdp, in Brianna's pen. A package fix that an operation needs lands there first.
- **bdp-rs serves the same package operations.** Once both bd serve and bdp-rs serve them, the conformance kit can check the two against each other. That's a second, independent implementation for free.

## Not in this plan

- The Core primitives (the four above). Decided later.
- bd serve's changefeed (`/sys/changes`, gastownhall/bdp#705). It is Core `pull`, so it is a primitive too.
- New package operations. This plan moves bd onto the operations the packages already declare. A gap found on the way becomes a gastownhall/bdp issue.
