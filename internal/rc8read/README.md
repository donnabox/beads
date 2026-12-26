# Disposable indexed HTTP read rehearsal

This package exercises the first read-only prerequisite in
[BDP #1314](https://github.com/gastownhall/bdp/issues/1314#issuecomment-8075952731).
It uses the [RC8 wire contract](https://github.com/gastownhall/bdp/blob/1c7028fbfde50e91fbf6fc229211ce3976f7cb80/specs/src/protocol.lumen.md)
for a bounded JSON exercise. Only the test opens listeners. Existing commands,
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

Use a trusted local build of [the Rust read client](https://github.com/donnabox/bdp-rs/pull/70)
at 023bdbb07c582709622643028f4b5c4c655483f6. Set PEER_BIN to the absolute
directory containing that bdp executable. The test gives each peer a temporary
home and passes an explicit scope for discovery, Show, List and page retrieval.

```sh
for rows in 105 10000; do
  bazel test //internal/rc8read:rc8read_test --config=doltserver \
    --test_env=PATH="$PEER_BIN:$PATH" --test_env=BDP_TEST_RC8_PEER=1 \
    --test_env=BDP_TEST_ROWS="$rows" --test_output=all || exit 1
done
```

The log includes method, path, version, requested format and peer responses.
Expect eight bdp invocations per run. Check the two warm samples for eight
hydrations and zero inventory scans each. This counts adapter calls, not
physical SQL rows examined. The cold build reads the complete inventory.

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
