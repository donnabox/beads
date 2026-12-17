# Authentication for named remotes

Draft for the named-remotes branch. The first implementation handles bearer
tokens for HTTP(S) v0 and BDP. It requires no service changes.

## User contract

A user can read one resource as two accounts in one invocation. Selecting
the account is a local operation. A service only sees the resource ID and
the credentials for that request.

```sh
bd remote add work https://example.org/tasks
bd remote add personal https://example.org/tasks
bd login work --account office
bd login personal --account home
bd show //work/42 //personal/42 --output-mode json
bd auth status work --json
bd auth switch work --account home
bd logout personal
```

Here the last two commands deliberately share, then remove, the same login.
After logout both names still select home. Neither can silently use office.
Run `bd auth switch work --account office` to use the remaining account.
Removing a remote never deletes a credential. URL defaults also retain
their selection after logout so a host-wide token cannot silently take over.
Log in again or switch to another saved account to resume access.

An account is a user-chosen local label. It is neither proof of identity nor
a value for `--actor`. A successful handshake means the endpoint responded
with the credential presented. Public discovery may succeed anonymously.
Only the server can assert a principal or authorize a particular operation.

## Select the credential

1. Resolve each destination using the normal selection rules. Keep the name
   for local credential selection. Pass only the scope URI in a portable
   reference. A qualified read resolves credentials independently for each
   operand, preserving input order and revision pins.
2. Canonicalize the HTTP base URI. Lowercase scheme and host, make the
   effective port explicit and ignore a trailing slash. Preserve path case.
   Refuse userinfo, queries, fragments, dot segments and ambiguous escapes.
   A sibling path, port or scheme never matches a saved login. Require HTTPS
   outside loopback. Restrict authenticated discovery redirects to the
   selected base path as well as the same origin.
3. An explicit account on the personal name wins. Otherwise use the account
   selected for the exact URL, if any. `bd login URL --account LABEL` sets
   that fallback without creating a name or attaching a directory. A login
   against a name leaves the URL fallback alone.
4. With a selection, resolve only that account's credential. Missing state,
   unavailable secrets and authentication errors stop the request. Never
   retry with another account or a host-wide credential. A refresh uses
   the same source. Skip the URL-only capability cache for a saved login.
5. With no selection, retain existing host-scoped HTTP authentication
   (environment token, command, credentials file, then anonymous). Those
   legacy sources can span paths on one host. They do not acquire the
   path isolation of a saved account.

The same rules apply to a named default, `BD_REMOTE`, `-R`, reflected help,
projected calls and v0 built-ins. Direct SQL and local workspace selectors
continue using their existing backends. A workspace with an HTTP attachment
can use the URL fallback.

## Commands and state

| Command | Effect |
| --- | --- |
| `bd login NAME_OR_URL --account LABEL` | Prompt without echo. Probe the endpoint before saving a bearer in the OS keyring. |
| `bd login NAME_OR_URL --account LABEL --with-token` | Read one bearer from stdin. Never pass the bearer as a flag. |
| `bd login NAME_OR_URL --account LABEL --token-env BD_TOKEN_WORK` | Check the caller's variable during login. Persist its name only. Supply it again on every use. |
| `bd auth status NAME_OR_URL [--json]` | Report local selection and saved labels without contacting a service or reading token values. |
| `bd auth switch NAME_OR_URL --account LABEL` | Check an existing credential before selecting it for that name or URL. |
| `bd logout NAME_OR_URL` | Forget the selected local credential for the URL and account. This affects every alias using it. It does not revoke a token at its issuer or unset an environment variable. |

The personal YAML registry stores an optional `account` label on each name.
A private, versioned `auth.json` beside it holds source metadata, for example

```json
{
  "version": 1,
  "scopes": {
    "https://example.org:443/tasks": {
      "default": "office",
      "accounts": {
        "office": {},
        "home": {"token_env": "BD_TOKEN_HOME"}
      }
    }
  }
}
```

An empty source object selects the OS keyring. Its service name is
`bd.http.` followed by the SHA-256 digest of the canonical URL in lowercase
hex. Its username is the account label. Keyring failure never causes a
plaintext write. Reusing the same URL and account updates the shared secret.
The CLI serializes auth mutations and atomically replaces the metadata file
with mode 0600. Keyring, auth metadata and YAML updates cannot commit as one
transaction. If the final selection fails, inspect the URL's saved accounts
and retry the switch. No bearer goes in project files, registry or status.

## Before general availability

- Define provider discovery and trusted issuers for browser and device login.
  Bind each provider session to the issuer and stable subject. Keep separate
  refresh state for simultaneous users. Enterprise's single-session login
  cannot represent both accounts by itself.
- Define server-verified identity inspection, expiry, revocation, and the
  difference between disconnecting an alias and signing out everywhere.
- Decide how to migrate legacy host credentials and hosted profiles without
  broadening their trust boundaries. Keep gateway project pins and provider
  protections. No automatic conversion in this draft.
- Exercise keyring access on each desktop platform, interruption during
  rotation, concurrent remote edits, and authenticated redirects.
