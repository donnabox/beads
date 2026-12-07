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

## Prior art: #373 and #374

donnabox/beads#373 and #374 (drafts, Trish, 2026-11-05..08) already put BDP inside `bd serve`.
Their server layer is the technique this plan keeps (`internal/httpapi/callables.go` on
`bringup/bdp-callables`):

> An invocation runs under its v0 row's own route: the credential, the project and wire checks,
> and the database slot are that row's, once, with the row's own exemptions. Inside the slot it
> decodes the envelope, rebuilds the request v0 would have received, hands it to the row's
> handler, and puts the answer under the envelope.

So validation and every refusal stay v0's, and the layer holds no business logic.

They predate the 2026-12-06 decision to tunnel bd's v0 operations mechanically through Core
`call`, so three things change:

| | #373 / #374 (Callables profile draft) | This plan (Core `call`, 0.2.3) |
|---|---|---|
| Addressing | `POST /bdp/call/NAME`, 45 curated names (`issue/delete`, …) | `POST {base}/v0/<operationId>/-/call`, one per v0 operation |
| Table | hand-curated, with service defaults and an actor rewrite | generated from `openapi.v0.yaml`; no defaults, no renames |
| Answer | Callables envelope | Core Reply: `outcome.kind` = `success` (`value`) / `fault` (Problem with the v0 body in its `v0` extension) |
| Surface | Core discovery + reads + Callables (~15k lines) | discovery, `/sys/capabilities`, `call`: what bd's client uses |

The plan takes #374's skeleton (the `--protocol` flag on `bd serve`, the capture-and-wrap layer
under the row's posture) and swaps the table, the addressing and the envelope. #373/#374 stay as
drafts with a comment pointing here, and the slices credit them (`Co-authored-by`).

## What bd serve must answer

bd's BDP client (donnabox/beads#378, `internal/httpclient/wire/bdp_dispatch.go`,
`bdp_reply.go`) fixes the surface. Relative to the BDP base URL:

| Request | Answer |
|---|---|
| `GET {base}/` | discovery signpost; must name `version` |
| `GET {base}/sys/capabilities` | advertises `call` |
| `POST {base}/v0/<operationId>/-/call`, body `{"arguments":[{"name","value"}…],"idempotencyKey"}` | 2xx with `{"outcome":{"kind":"success","value":<v0 body>}}`; on a v0 error, `fault` carrying v0's problem in the `v0` extension; the v0 status is preserved (201 stays 201) |
| `watchEvents` | not carried (`ErrUnsupportedOverBDP` on the client); the call answers `not_offered` |

The golden request bodies are `internal/httpclient/testdata/bdp_call/*.golden` (#378). rust:v0 is
the behavioural reference for everything else: how an argument lands as a path parameter, query
parameter or body member, how a v0 problem becomes a fault, and the per-op status.

## Design

- **The table is generated, not written.** At first use (`sync.OnceValue`, because
  `TestServePackagesInitStaysUnderBudget` caps init), read the embedded `openapi.v0.yaml`
  (`internal/httpapi/spec`) and build, per `operationId`: the `routeTable` row, and where each
  parameter goes (path / query / body). A test holds the generated table to `routeTable`: every
  row but `watchEvents` has a call, and nothing else does. A new v0 operation is then carried
  automatically. That differs from bdp.md's "not exposed until someone names it", and Donna rules
  on it (see Decisions).
- **Run under the row's own posture.** As in #374: the call mount resolves the row, then runs the
  row's own pipeline (credential, `Bd-Project-Id`, wire-revision floor, database slot, request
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
   faults with the `v0` extension, and `watchEvents` refused. Unit tests per op family, plus a
   round trip of #378's goldens against a live `httpapi` server.
3. **The test hook moves in-tree.** The served tiers take `BEADS_TEST_PROTOCOL=bdp`: the server
   listens with `--protocol both`, and the client connects with `--protocol bdp` to `{addr}/bdp`.
   `BEADS_TEST_BDP_FRONT` stays as the opt-in outside check. Rerun D and E, with the Rust-front
   results (#38) as the baseline.
4. **Tiers A, B, C.** A is the e2e request lines. For B and C, `servedWireOptions` sets
   `Protocol: ProtocolBDP`, and `servedProtocolForbids` takes the BDP rule.
5. **Upstream.** Propose the result as #8319's `--protocol` slice. That needs the spec pin to
   cover what bd serve advertises (see Decisions).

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
- **Count discipline as before.** Report pass/fail/skip per tier for v0 and BDP, and run a
  sabotage check per tier so a green can't be a pass by omission.

## Decisions for Donna

1. **The base path.** Either `/bdp` (bdp.md, #374; the client connects to `http://host/bdp`) or
   the server root (calls at `/v0/<op>/-/call`, inside v0's namespace). Recommendation: `/bdp`.
2. **Carry every v0 op automatically, or only named ones?** bdp.md says a new v0 op "is simply not
   exposed over BDP until someone names it". Recommendation: automatic for the `v0/` family,
   because the tunnel is mechanical by design; the table test makes any new op visible in review.
3. **Supersede #373/#374.** Recommendation: build on #374's skeleton, leave both as drafts with a
   pointer here, and credit them.
4. **The spec pin.** beads pins `spec/sprint1-20261109`; this surface is 0.2.3 Core `call`
   (RC3). Upstream needs a pin bump (Julian approves) before slice 5, and bdp.md's
   "specRevision `bd serve` advertises equals the pin's" test lands with it. Open bdpbridge
   issues touch the wire: envelope `value` vs `reply` (gastownhall/bdp#678), call addressing
   (#697).

## Done when

- `bd serve --protocol both` + `bd connect --protocol bdp` passes D and E in CI with no bdp binary,
  with v0 and BDP pass counts recorded and a sabotage run for each.
- A, B and C have v0/BDP counts recorded, and each BDP-only failure is fixed or filed as a
  gastownhall/bdp `bdpbridge` issue.
- The rust:v0 cross-check runs somewhere on a schedule.
