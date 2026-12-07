# bd serve speaks BDP `call`: move the v0 bridge into bd

**Goal.** Make `bd serve` answer BDP `call v0/<operationId>` itself, in Go, doing what the Rust
bridge (`bdp serve --scope rust:v0:…`, donnabox/bdp-rs) does today. Then `bd connect --protocol bdp`
reaches a plain `bd serve` with no second process, and every beads test tier can run over BDP
inside beads' own Bazel and CI flow.

**Why move it.** The Rust bridge proved the design: beads' served corpus (tier D) and the
`bd serve` + `bd connect` parity tests (tier E) pass over BDP exactly as they pass over v0
(donnabox/bdp-rs#38). But it proved it from outside. beads' lanes are hermetic and run on remote
workers, so they can't reach a bdp-rs binary, and the test hook (`BEADS_TEST_BDP_FRONT=<bdp>`)
runs only on a machine that has one. With the bridge inside `bd serve`, the hook shrinks to
`--protocol bdp`, and CI can run it.

**It is the bring-up beads already planned.** `engdocs/design/bdp.md` says `bd serve` and
`bd connect` gain BDP as an opt-in second protocol behind `--protocol bdp|both`, at a `/bdp`
mount, with Callables "tak[ing] their parameters from `openapi.v0.yaml`". Upstream tracks it as
gastownhall/beads#8319, whose last slice is "`--protocol` on `bd serve` / `bd connect`, default
v0". The served-tier harness waits for it too: `servedProtocolForbids`
(`internal/httpclient/served_protocol_seam_test.go:179`) says the BDP slice's rule is "only POST
/bdp/call/* and the declared plain ops".

## Prior art: #373 and #374, not a foundation

donnabox/beads#373 and #374 (drafts, Trish, 2026-11-05..08) already put a BDP surface inside
`bd serve`. **This plan does not build on them.** They come from the earlier bring-up, which
served Core discovery and bead/link reads (`/bdp/beads`, `/bdp/links`, `GET /<id>`) next to
curated Callables (`POST /bdp/call/NAME`). That line of work was found unsound: upstream has since
removed the BDP bead-graph design docs (#8228) and the graph-preview workspace fence (#8230). Their
base is also an old upstream (`ac3416ced`) with the fork's Preview line.

So no code, table, addressing or envelope comes from them. The slices start from
`bridge/integration` (upstream `c9d5848a9`) and from #378's client, which is what fixes the surface.
If one idea from #374 turns out useful in slice 2 (for example, running a call under its v0 row's
own posture rather than as a second request), it is re-derived and reviewed on its own merits
here, not carried over.

## What bd serve must answer

bd's BDP client (donnabox/beads#378, `internal/httpclient/wire/bdp_dispatch.go`,
`bdp_reply.go`) fixes the surface. Relative to the BDP base URL:

| Request | Answer |
|---|---|
| `GET {base}/` | discovery signpost; must name `version` |
| `GET {base}/sys/capabilities` | advertises `call` |
| `POST {base}/v0/<operationId>/-/call`, body `{"arguments":[{"name","value"}…],"idempotencyKey"}` | 2xx with `{"outcome":{"kind":"success","value":<v0 body>}}`; on a v0 error, `fault` carrying v0's problem in the `v0` extension; the v0 status is preserved (201 stays 201) |
| `watchEvents` | not a call (it streams). Its BDP form is the changefeed: `pull` on `{base}/sys/changes` (slice 4) |

The golden request bodies are `internal/httpclient/testdata/bdp_call/*.golden` (#378). rust:v0 is
the behavioural reference for everything else: how an argument lands as a path parameter, query
parameter or body member, how a v0 problem becomes a fault, and the per-op status.

## Design

- **The table is generated, not written.** At first use (`sync.OnceValue`, because
  `TestServePackagesInitStaysUnderBudget` caps init), read the embedded `openapi.v0.yaml`
  (`internal/httpapi/spec`) and build, per `operationId`: the `routeTable` row, and where each
  parameter goes (path / query / body). A test holds the generated table to `routeTable`: every
  row but `watchEvents` has a call, and nothing else does. A new v0 operation is carried
  automatically, as on the client (ruled 2026-12-07). bdp.md's "not exposed until someone names
  it" changes in the same slice.
- **Run under the row's own posture.** The call mount resolves the row, then runs the row's own
  pipeline (credential, `Bd-Project-Id`, wire-revision floor, database slot, request
  log op) on a rebuilt `*http.Request`, captures the response, and wraps it. One slot and one
  log line per call, booked under the v0 op.
- **Mounts go through `s.mounts()`.** It is the only registration
  (`TestNothingIsMountedOutsideTheMountTable`), and the BDP mounts appear only when
  `--protocol` is `bdp` or `both`. The default surface stays byte-identical
  (`TestDefaultSurfaceAnswersV0sUnrouted404`).
- **No new semantics.** No defaults, no argument renames, no actor rewriting. The client sends
  v0's own parameter names, and the server puts them back where v0 expects them.

## Slices (each its own PR, stacked, on donnabox/beads)

1. **`bd serve --protocol v0|bdp|both`, default v0.** It adds the `/bdp` mount with the discovery
   signpost and `/sys/capabilities` (advertising `call`); calls answer `not_offered`. It updates
   the mount census, the command-tree goldens and the SERVE_RUNBOOK.
2. **The call layer.** The generated table, dispatch under the row's posture, the Reply envelope,
   and faults with the `v0` extension. Unit tests per op family, plus a round trip of #378's
   goldens against a live `httpapi` server.
3. **The test hook moves in-tree.** The served tiers take `BEADS_TEST_PROTOCOL=bdp`: the server
   listens with `--protocol both`, and the client connects with `--protocol bdp` to `{addr}/bdp`.
   `BEADS_TEST_BDP_FRONT` stays as the opt-in outside check. Rerun D and E, with the Rust-front
   results (#38) as the baseline.
4. **Change events.** `bd serve` offers 0.2.3's changefeed: `/sys/changes`, read with `pull`
   (bdp.md §9), fed from the same events journal v0's `watchEvents` streams. bd's client maps
   `WatchEvents` onto it instead of refusing. It needs a served test that reads the feed over BDP
   through bd's client. Today nothing does, which is why no tier noticed the gap (see below).
5. **Tiers A, B, C.** A is the e2e request lines. For B and C, `servedWireOptions` sets
   `Protocol: ProtocolBDP`, and `servedProtocolForbids` takes the BDP rule.

**Not upstream yet** (Donna, 2026-12-07). Everything stays on donnabox/beads. Proposing it as
#8319's `--protocol` slice comes later, at the earliest once change events work.

## Testing over BDP once the bridge is in-process

- **D's request transcripts change meaning.** Today the translator sits on the client side of
  the reference proxy, so the proxy records v0 requests and the transcript check proves "bdp sends
  the same v0 requests bd would". In-process, the proxy sees `/bdp/…/-/call` instead. Proposal:
  in BDP mode D checks served output vs embedded (unchanged) and the sequence of `v0/<op>` calls
  against the ops in each transcript. The byte-level v0 check stays with v0 mode and with the
  Rust-front lane.
- **Keep an independent peer.** With bd's client and server both in Go in one repo, the two can
  agree on a shape the spec doesn't say, and nothing in-repo would notice. The rust:v0 front stays
  as a cross-check: a lane, or the bdp-rs nightly, that runs bd's client against
  `bdp serve --scope rust:v0` and bd's server through bdp's client.
- **Why no tier caught the missing change events.** No bd command consumes the v0 event stream:
  `wire.Client.WatchEvents` has no caller outside tests. The events tests in `cmd/bd`
  (`events_watch_http_e2e_test.go`, `events_http_e2e_test.go`) dial `GET /v0/beads/events:watch`
  with raw HTTP against `bd serve`, not through `bd connect`. The served corpus has no streaming
  shape. So every connect-mode tier passes whether events work over BDP or not, and the
  scoping (bdp-rs#38) set events aside as "no served test streams". The consumers of the stream
  are outside beads. Slice 4's test closes this, and "a tier passes" is not "the surface is
  complete": the plan lists v0 operations with no connect-mode test separately.
- **Count discipline as before.** Report pass/fail/skip per tier for v0 and BDP, and run a
  sabotage check per tier so a green can't be a pass by omission.

## Decisions

1. **The base path. OPEN.** Mounting at `/bdp` stutters: BDP reserves its own first segments
   `bdp` and `sys` (core.lumen), so the paths become `/bdp/bdp/openapi` and `/bdp/sys/changes`.
   Donna: confusing but acceptable; `v-bdp` or `v2.3` floated. Recommendation: not a version
   number, since `v2.3` would move with every BDP release (the version is in the discovery
   document already). Either `/bdp` as-is, or a name for what the mount is: a bd serve process is
   one BDP Scope, so `/scope` gives `/scope/sys/changes` and `/scope/v0/getIssue/-/call`.
2. **Carry every v0 op automatically. RULED (Donna, 2026-12-07):** yes, as the client does.
3. **#373/#374. OPEN.** Not a base (see Prior art). Recommendation: close both with a comment
   pointing here.
4. **The spec pin. DONE:** donnabox/beads#383 moves it to `bdp-core-0.2.3-rc3.1` (specRevision
   `5be1b20f`), with the vendor script and pin test taught 0.2.3's tags and rule. Open bdpbridge
   issues touching the wire: envelope `value` vs `reply` (gastownhall/bdp#678), call addressing
   (#697).
5. **Upstream. RULED (Donna, 2026-12-07):** not yet; change events come first.

## Done when

- Change events reach a `bd connect --protocol bdp` client through `/sys/changes`, under a served
  test.
- `bd serve --protocol both` + `bd connect --protocol bdp` passes D and E in CI with no bdp binary,
  with v0 and BDP pass counts recorded and a sabotage run for each.
- A, B and C have v0/BDP counts recorded, and each BDP-only failure is fixed or filed as a
  gastownhall/bdp `bdpbridge` issue.
- The rust:v0 cross-check runs somewhere on a schedule.
