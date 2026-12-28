# Provision a local BDP journal

Use this example for a disposable, anonymous Dolt server on loopback.
Anyone with access to the listener can see its data and use the offered
operations. Use synthetic data, a dedicated server and a private directory
owned by one operator. Keep paths stable. The helper does no network discovery
and starts no listener. Only the operator supplies the catalog and digest.

## Build and isolate

Run these commands in Bash from the repository root with Bazel, Dolt, jq and
an unused loopback port assigned to `DOLT_PORT`. Keep this shell open.
The working directory, database files and operator inputs are separate.

```bash
set -eu
: "${DOLT_PORT:?set an unused private Dolt port}"
bazel build //examples/bdp-provision //cmd/bd:bd
PROVISION="$PWD/bazel-bin/examples/bdp-provision/bdp-provision_/bdp-provision"
BD="$PWD/bazel-bin/cmd/bd/bd_/bd"
umask 077
ROOT=$(mktemp -d)
ROOT=$(cd "$ROOT" && pwd -P)
mkdir "$ROOT/home" "$ROOT/sql" "$ROOT/service"
cd "$ROOT"
env -i HOME="$ROOT/home" PATH="$PATH" dolt sql-server -H 127.0.0.1 \
    -P "$DOLT_PORT" --data-dir "$ROOT/sql" >dolt.log 2>&1 &
DOLT_PID=$!
```

Check `dolt.log` for successful startup on the assigned address before
continuing. Stop if the process failed to bind. Never point the helper at
another operator's database or a native Beads workspace.

## Create once

For the empty kernel the catalog is exactly the two bytes `[]` without a
newline. This profile has empty inventories and offers neither Call nor Import.
For an installed scope use a separate fresh directory and server. Replace the
first three lines below with the absolute path and independently approved
SHA-256 of the complete validated Model, Core and supported extension catalog.
An export or a response from the peer cannot authorize an installation.

```bash
CATALOG="$ROOT/kernel.json"
printf '[]' >"$CATALOG"
DIGEST=4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945
cd "$ROOT/service"
EPOCH=$(env -i HOME="$ROOT/home" "$PROVISION" "$PWD" "$DOLT_PORT" "$CATALOG" "$DIGEST")
test -n "$EPOCH"
jq -n --arg directory "$PWD" --arg epoch "$EPOCH" --arg catalog "$CATALOG" \
    --arg sha256 "$DIGEST" --argjson doltPort "$DOLT_PORT" \
    '{directory:$directory,epoch:$epoch,catalog:$catalog,sha256:$sha256,doltPort:$doltPort}' \
    >"$ROOT/mounted.json"
jq '.mount="/"' "$ROOT/mounted.json" >"$ROOT/root.json"
```

The helper writes only the epoch to stdout after commit and close. A failed
attempt can leave a reservation, database tables or even a committed database.
Keep the directory and server isolated for diagnosis. Start over with a new
empty directory and disposable server. Never remove an attempt record, recreate
an owner marker or adopt an existing database. This example provides no
power-loss recovery.

## Serve and reopen

Run one command at a time. The first prints a loopback URL ending in
`/v-bdp/`. Stop it with Ctrl-C, wait for exit, then use the second to reopen
the same epoch at `/`. Repeat either command to reopen at the same mount.
Port zero selects a fresh HTTP port each time. Neither command provisions or
repairs storage.

```bash
env -i HOME="$ROOT/home" BEADS_BDP_SERVICE="$ROOT/mounted.json" \
    "$BD" serve --protocol bdp --addr 127.0.0.1:0
env -i HOME="$ROOT/home" BEADS_BDP_SERVICE="$ROOT/root.json" \
    "$BD" serve --protocol bdp --addr 127.0.0.1:0
```

After the last listener exits, stop the Dolt child in the original shell
with `kill -TERM "$DOLT_PID"` and `wait "$DOLT_PID"`. Check that all listeners
have closed before discarding the disposable directory.
