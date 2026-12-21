# Authentication design proposal

**For review · 21 December 2026.** This proposes a successor to the [account experiment](https://github.com/donnabox/beads/blob/b4291cad89a947d21d0fbf1e69f27dcc36ae7723/engdocs/design/remote-auth.md). The prototype implements manually supplied Bearer credentials, local account selection and keyring storage. The proposal below does not change the [RC7 Candidate 0 contract](https://github.com/gastownhall/bdp/blob/674abd7983e4d7d422cd6ab0d672c7c174ae4ec3/specs/src/protocol.lumen.md#login-discovery). Changes to that contract require separate protocol review.

## A client starts with a service URL

A developer can run an anonymous local service with no identity dependencies. A team can use a static token or its own identity provider. A hosted deployment can terminate authentication at a gateway. The same client can address all three.

1. Resolve the destination before looking up credentials. An alias selects a URL and optionally a personal account. Keep remote management local. Connecting a directory never signs anyone in or changes the selected account. Never send the user's alias to the service.
2. For explicit login, read the anonymous JSON descriptor at the selected mount. A user can start login without reading capabilities, listing operations or attempting a write. Never start interactive login during normal commands.
3. For OAuth, discover the protected resource using [RFC 9728](https://www.rfc-editor.org/rfc/rfc9728.html#section-3). Resolve trusted issuers through [RFC 8414](https://www.rfc-editor.org/rfc/rfc8414.html). Choose an acquisition method supported by the client, deployment and local policy. An advertisement does not establish issuer trust, register a client or authorize a helper.
4. On success, save the account selection separately from the secret. Report whether the credential was stored, accepted by a protected operation, or associated with a verified principal. An anonymous 200 proves none of these. A caller may still lack permission to write.

For example, the configured OAuth resource identifier is `https://api.example.org/tasks`. Treat it as the exact identifier, independent of trailing-slash normalization for local aliases.

```http
GET /tasks/ HTTP/1.1
Host: api.example.org
Accept: application/json

GET /.well-known/oauth-protected-resource/tasks HTTP/1.1
Host: api.example.org
Accept: application/json
```

An example metadata response follows.

```json
{
  "resource": "https://api.example.org/tasks",
  "authorization_servers": ["https://id.example.org"],
  "scopes_supported": ["tasks.read", "tasks.write"]
}
```

Use the well-known URL for the trusted mount. A 401 can also carry a standard challenge with a resource_metadata parameter. Apply [the exact match rule for the discovery route used](https://www.rfc-editor.org/rfc/rfc9728.html#section-3.3). For a challenge, compare the resource to the URL actually requested. A challenge at /tasks/123 cannot silently confer authority over /tasks. Never send a service token to a metadata URL, instructions link or different issuer. Reject contradictory identifiers and untrusted redirects. If OAuth was selected, an unavailable document cannot trigger a fallback to another credential.

## Proposed requirements for the next profile

| Subject | Recommendation | Reason |
|---|---|---|
| Anonymous service | MAY omit authentication entirely | No login infrastructure for local use. |
| BDP root | MUST retain anonymous discovery and a same-mount capabilities link | Bootstrap without exposing the private inventory. |
| Capabilities | MAY be protected. Private deployments SHOULD protect them | Public catalogs are useful. Tenant inventories can disclose private operations. |
| Protected routes | MUST challenge missing credentials and enforce authorization independently | Return 401 with a challenge, 403 for denied access or 404 where concealment is appropriate. Keep personalized discovery private and out of shared caches. |
| Static tokens | MAY use manual Bearer alone. SHOULD provide safe provisioning guidance when useful | Human provisioning needs no OAuth server. A private installation may have no public instructions page. |
| OAuth service | SHOULD publish RFC 9728 metadata. MUST do so if claiming automatic OAuth discovery | Preconfigured clients remain possible. Discovery needs an interoperable document. |
| Interactive CLI | SHOULD support manual and device login. A deployment MAY offer browser authorization code with PKCE | Headless terminals and browser-based environments differ. Use PKCE for public browser clients. |
| Automation | MAY use client credentials or a trusted helper | A service account should not need a human session. |
| Proof of possession and mTLS | MAY be required by a deployment. Participants MUST enforce the selected mechanism | Key management and certificate infrastructure are unnecessary for many installations. |
| Credential boundaries | MUST refuse mismatches, ambiguous caller credentials and silent downgrade | One caller per request. Never infer identity from an actor string. |

**Compatibility.** Today RC7 requires authenticating services to advertise manual Bearer, device Bearer or both, and generic clients to support both. Keep reading and emitting those methods for that profile. In a successor, use RFC 9728 for OAuth resource policy, issuer metadata for grants, and retain manual provisioning guidance. Avoid parallel lists of issuers and grants. Do not remove the old fields until readers have a versioned transition. A DPoP-only service cannot truthfully advertise Bearer as a fallback. Unsupported clients should explain the requirement and stop.

## Client responsibilities

Build on the proposed [credential helper protocol](https://github.com/gastownhall/beads/pull/8839), [machine credential provider](https://github.com/gastownhall/beads/pull/8840), [helper implementation](https://github.com/gastownhall/beads/pull/8862) and [login/logout commands](https://github.com/gastownhall/beads/pull/8875). These are dependencies under review. Avoid a second helper protocol or command family. Proposed interactions follow.

```sh
bd auth login work --account office
bd auth login https://api.example.org/tasks --account personal
bd auth status work
bd auth switch work --account office
bd auth logout work
```

- A name-specific selection precedes the URL default. Bind credentials to scheme, host, port, full mount path and account. Also partition OAuth state by issuer, client, resource, scopes and proof key as applicable. Renaming an alias preserves the login. Repointing cannot carry a grant to a different resource. Logout leaves an explicit missing selection until the user switches or logs in again. Distinguish local removal from issuer revocation.
- Keep existing host-level credentials for explicitly configured legacy use. They cannot establish path isolation. For BDP, require explicit trusted mapping to a mount before reuse. A host environment token must never silently replace an account selected for a mount. Reconcile this rule with the existing environment-first ladder before rollout. Keep v0 compatibility separate.
- Use the OS keychain for persistent user secrets and proof keys where supported. Store only labels, provider references and expiration metadata in private state. Never store secrets in project files or pass them as command arguments. Refuse secret persistence if protected storage is unavailable. Keep any machine token cache a separate explicit policy.
- For [device login](https://www.rfc-editor.org/rfc/rfc8628.html), require a trusted client registration and issuer/resource binding before initiation. Respect expiry, cancellation and polling delays. For a browser flow use the system browser and [native app guidance](https://www.rfc-editor.org/rfc/rfc8252.html). An access token may be opaque. Do not infer the caller's identity from an unverified token.
- Only trusted local configuration can select an executable. Keep the helper's current token contract intact. A token-returning helper can supply Bearer credentials. Supporting keys held by another process requires a separately reviewed signing interface.

## Proof-bound requests

[DPoP](https://www.rfc-editor.org/rfc/rfc9449.html) ties the token to a client key. The issuer binds the access token at issuance. The client presents Authorization with the DPoP scheme and a fresh DPoP proof for the request. The resource server validates the token, binding, method, public target URI, token hash, time, replay policy and any nonce. TLS remains required. No Bead, Call or Reply schema changes are needed.

Use RFC 9728 for supported proof algorithms and the always-required indicator. A policy that applies only to a subset of callers needs a separate policy decision. Do not advertise an unconditional requirement when it is conditional.

Separate credential acquisition from request authorization. Sign each attempt after resolving its destination. Supply the provider with sanitized challenge and nonce information, including nonces on successful responses. Keep issuer and resource nonces separate. A bounded retry preserves the logical operation and its idempotency key while renewing the proof. Never introduce an unsafe write replay. Reject redirects that change the trust boundary. Browser deployments need to permit the proof header and expose the nonce header to allowed origins.

## Service and deployment responsibilities

Build on the [server authenticator chain](https://github.com/gastownhall/beads/pull/8843). An authenticator can decline an unfamiliar mechanism, reject a recognized invalid credential, or produce verified principal evidence. A rejection stops the chain. Resolve ambiguity before accepting a caller. A transport certificate authenticating a proxy and an assertion identifying its end user have different roles.

The authorizer maps verified evidence to resource and operation permissions. Recheck permissions on continuations. Treat actor, role labels in user metadata and imported provenance as untrusted claims. Keep identity mapping deployment-specific. For JWTs validate the configured issuer, intended audience, signature and lifetime. For a gateway, strip untrusted identity headers and accept assertions only over an authenticated, explicitly trusted path. Prevent direct access that bypasses the gateway. Keep service-to-store credentials and tracker credentials separate from the caller.

The open client and server own generic mechanisms and interfaces. The deployment owns identity administration, signup, federation, organization policy, token issuance, assertion exchange, private plugins and operational secrets. A standalone build does not depend on a vendor SDK or hosted service.

## Acceptance criteria

1. Anonymous and manual-only servers work without an OAuth issuer. With capabilities protected, login starts from the anonymous root. An anonymous response never becomes an identity assertion.
2. Verify exact resource matching for mounted paths, challenge URLs, issuer mismatch, sibling paths, redirects, stale metadata and incompatible methods. Record that no credentials reach discovery endpoints.
3. Read as two accounts on the same URL and through two mounts on one host. Test rename, retarget, logout, expired state, ambient environment overrides, helper failure and concurrent refresh. Verify no fallback or cross-account cache reuse.
4. Exercise device approval, denial, cancellation and expiry, then machine acquisition without a browser. Check that project configuration cannot invoke a new helper.
5. Verify fresh proofs on retries, nonce rotation, refused replay, wrong keys, unsupported proof-only endpoints and no duplicate writes. Verify a gateway cannot confuse an actor hint with a verified user.
6. Qualify the unchanged v0 path independently. Report each optional profile as passed, failed or untested. Keep routing and authentication independently reviewable.
