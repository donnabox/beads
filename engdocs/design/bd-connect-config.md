# `bd connect` — where the server URL lives

This page states how bd decides which server a command talks to once a
workspace has been connected with `bd connect <url>`. It describes the code
as built (upstream main at c9d5848a9). It does not propose changes.

Sources of truth, in order:

- `cmd/bd/connect.go` — the connect command.
- `internal/httpclient/target.go` — the sidecar file, its fields and the
  errors when it is missing or bad.
- `internal/beads/beads.go` — workspace discovery (the ancestor walk).

Nothing here may contradict those three.

## 1. The URL is stored per workspace

1.1. The URL lives in `.beads/http_target.json`, inside the workspace's
`.beads` directory. bd writes it with mode 0600 and adds it to
`.beads/.gitignore`, so it is per user and never committed.

1.2. The file holds:

| Field | Meaning |
|---|---|
| `url` | The server's base URL (`http` or `https`). Required. |
| `expect_project_id` | The project the server must report at every handshake (the pin). |
| `api` | The API version recorded at connect (`v0`). |
| `ca_file` | Absolute path to a PEM file; the only CA trusted for this server. |
| `previous_backend` | The backend before connect (for example `dolt`), restored by `--clear`. |
| `allow_plaintext` | Allow plain `http` to a non-loopback host. |

1.3. `bd connect` also sets `"backend": "http"` in `.beads/metadata.json`,
which is committed. So **whether** a workspace uses a server is shared
through git; **which** server is per user.

1.4. A workspace whose metadata says `http` but has no `http_target.json`
does not open. Every command fails with "no http target configured for this
workspace; run `bd connect <url>`".

1.5. There is no per-user or global copy. `~/.beads` is not consulted
(§3.3), and no config file outside the workspace holds a URL.

## 2. Nothing overrides the URL

2.1. No flag and no environment variable overrides the URL. The
`BEADS_HTTP_*` variables cover only the token (`BEADS_HTTP_TOKEN`,
`BEADS_HTTP_TOKEN_COMMAND`), trust (`BEADS_HTTP_CA_FILE`,
`BEADS_HTTP_ALLOW_INSECURE`) and tuning (`BEADS_HTTP_POLICY_CACHE_TTL`,
`BEADS_HTTP_RESPONSE_HEADER_TIMEOUT`, `BEADS_HTTP_UNLIMITED_READ_CAP`).

2.2. The only override is choosing a different workspace, which brings its
own `http_target.json`:

- `BEADS_DIR=<dir>/.beads bd …`
- `bd -C <dir> …`

2.3. To change a workspace's URL, run `bd connect <new-url>` again (§4.3).
To stop using a server, run `bd connect --clear` (§4.5).

## 3. Which `.beads` a command uses

3.1. `BEADS_DIR`, when set, wins. Discovery does not run.

3.2. Otherwise bd walks up from the current directory and uses the first
`.beads` directory it finds. A `.beads/redirect` file in it is followed.

3.3. The walk has two stops:

- **The git repository root.** Inside a repository, a `.beads` above the
  root is never used. In a linked worktree, the walk continues to the main
  checkout, so the worktree shares the main checkout's `.beads`.
- **The account home directory.** The walk ignores `~/.beads` and goes no
  higher. The exception: when the home directory is itself the repository
  root (a dotfiles repository), `~/.beads` is that repository's workspace.
  `BEADS_DIR=~/.beads` and a redirect naming `~/.beads` still work, because
  they are explicit choices.

3.4. bd resolves the workspace before any command runs, so `bd connect`
from a subdirectory connects the ancestor's workspace, not a new one.

## 4. What `bd connect` does to an existing workspace

4.1. **No workspace found.** Connect creates `./.beads` in the current
directory and connects it.

4.2. **The workspace uses another backend (for example `dolt`).** Connect
refuses: "this workspace already selects backend "dolt"; pass --force to
switch it". With `--force` it switches `metadata.json` to `http` and
records `previous_backend`. The local data stays on disk, unused. Nothing is
copied, merged or synced in either direction.

4.3. **The workspace is already connected.** Connect replaces the URL and
keeps the existing pin. If the new server reports a different project,
connect refuses; `--force` drops the pin and re-pins to the new server's
project.

4.4. **The pin.** The first connect pins the project the server reports,
unless `--expect-project-id` names one. Every later command checks it at
the handshake and fails if the server reports another project.

4.5. **`bd connect --clear`.** Deletes `http_target.json` and, when
`previous_backend` is recorded, restores it in `metadata.json`.

4.6. **After connecting.** Every command whose workspace is this one (§3)
goes to the server.
