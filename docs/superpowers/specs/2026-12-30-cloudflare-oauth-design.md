# Connecting Cloudflare with OAuth

Adds "Connect with Cloudflare" beside the API token of
`2026-12-23-cloudflare-publishing-design.md`. Publishing, claims, reports and
the worker stay as they are: only where a call's bearer token comes from
changes.

## Goal and scope

- An installation whose operator registered a Cloudflare OAuth client offers
  the button. It is meant for a hosted installation, whose address is fixed;
  without the client's variables only the token form shows, as today.
- API tokens keep working everywhere, also beside OAuth.
- Not in scope: a relay on another site for self-hosted servers, MCP tools,
  signing in to Winterflow with Cloudflare.

## Approaches

1. **Operator's client, server-side code flow (chosen).** Client secret and
   tokens stay in the API.
2. A public client with a relay page that forwards to any self-hosted server.
   Works everywhere, but a relay that forwards codes invites phishing; later,
   if wanted.
3. Overwriting `cloudflare_connections.token_encrypted` at each renewal.
   Rejected: that column is the connection's identity in every fence
   (`Lease.ConnToken`, `SetConnectionState`, `SetZones`), so a renewal would
   read as "the connection was replaced" in the middle of a pass.

## Facts about Cloudflare (docs and its own CLI's source, not tried)

- Authorize `https://dash.cloudflare.com/oauth2/auth`, token `/oauth2/token`,
  revoke `/oauth2/revoke`. Code flow; PKCE S256 allowed for a client with a
  secret. Redirect URIs match exactly.
- Scopes: `argotunnel.read argotunnel.write dns.read dns.write zone.read
  offline_access`. The last one gives a refresh token, and only to a client
  registered with the refresh token grant.
- The person chooses the accounts on the consent page; several are possible.
- Not documented: lifetimes, and whether a refresh token is single use. We
  assume it is (the strict case), and use `expires_in` as answered.

## Configuration

`CLOUDFLARE_OAUTH_CLIENT_ID` and `CLOUDFLARE_OAUTH_CLIENT_SECRET`, both or
neither; the client is registered with `client_secret_basic`, the grants
authorization code and refresh token, the scopes above, and the redirect URI
`<WEB_URL>/auth/cloudflare/callback`. Needs a public origin
(`GetPublicOrigin`) and `ENCRYPTION_KEY`; otherwise an error in the log and no
button. `CLOUDFLARE_OAUTH_URL` (default `https://dash.cloudflare.com`; https,
http only on loopback) exists for a fake.

## Data (migration 0031)

- `cloudflare_oauth_flows`: `state_hash` (key), `flow_hash`, `org_id`,
  `user_id`, `verifier`, `expires_at`. Single use, 10 minutes.
- `cloudflare_grants`: `grant_id` (key, random), `org_id`, `user_id`,
  `access_encrypted`, `refresh_encrypted`, `expires_at`, `gen` (raised by each
  renewal), `created_at`, `linked_at` (set once, never cleared), `renew_owner`,
  `renew_until`, `revoking_at`. No cascade from organizations'
  users: a grant outlives the person who made it.
- `cloudflare_connections.grant_id` (`''` for an API token). For a grant,
  `token_encrypted` is the sealed grant id: it never changes while the
  connection lives, so every fence keeps its meaning.

## Flow

1. `POST /api/v1/cloudflare/start-oauth` (user, `AuthLimit`) stores a flow and
   answers `{url}`; it sets the HttpOnly, SameSite=Lax cookie
   `wf_cloudflare_flow` scoped to the callback.
2. `GET /auth/cloudflare/callback` (public, `AuthLimit`) consumes the state
   and requires the flow cookie, a session of the user who started it and that
   user's organization still being the flow's. It exchanges the code, stores
   the grant (not connected yet) and redirects to
   `/settings/cloudflare?grant=<id>`; a failure redirects with
   `?cloudflare_error=<code>` (`denied`, `expired`, `failed`, `no_refresh`).
   Redirect targets are fixed. The answer is `no-store`, `no-referrer`.
3. The page calls `POST /api/v1/cloudflare/connect-oauth`
   `{grant_id, account_id?}`, which runs the checks of `connect` (zones,
   account choice, permissions, `checkStrands`) with the grant's token and the
   same answers. A grant is usable only by its user and organization, only
   while it was never linked, for 15 minutes: a repeated or late request can
   not bring a disconnected or replaced one back. Linking it and saving the
   connection are one transaction.

## Renewal

`bearer(ctx, conn)` replaces `openToken` for calls: the API token, or the
grant's access token with at least 10 minutes left, renewed otherwise.

- One renewal at a time per grant over all API processes: a 1-minute lease
  (`renew_owner`, `renew_until`) taken in one statement, never on a grant that
  is `revoking`; others wait for `gen` to change, at most 20 s. No transaction
  is held during the request (15 s limit).
- The answer is stored under a context of its own (not cancelled with the
  pass) while `gen` is still the one it was asked with, whoever has the lease
  by then: losing a new refresh token loses the connection. An answer without
  a refresh token keeps the old one.
- `invalid_grant`: if `gen` moved meanwhile, the newer tokens are used; else
  the connection becomes `unauthorized`, as with a refused token. Every other
  failure (network, 5xx, 429, `invalid_client`) is retried with the usual
  backoff and changes no state.
- A call refused as unauthorized is tried once more with newer tokens: those
  of a newer `gen`, or a forced renewal while `gen` is the one it used. Only a
  second refusal counts. This holds for a pass, whose cached domains are read
  anew then, and for refreshing the domains.
- `Disconnect` never renews: whether a forced one is allowed depends on the
  connection's state and on the key, not on Cloudflare being reachable. One
  under way whose access is refused shows the error, as with a token, and can
  be forced or connected again.
- An answer that is lost after Cloudflare used the refresh token up ends the
  connection at the next renewal. Live addresses stay live; the person
  connects again. Accepted.

## Ending a grant

The worker's sweep marks a grant `revoking` when it was never linked within 15
minutes, or was linked over 15 minutes ago and no connection has it (replaced,
disconnected), and no renewal is under way. From then on nobody links or renews
it. It is revoked at Cloudflare with its latest refresh token and deleted while
`gen` is still the one revoked (a late renewal's tokens are revoked next). A
failed revocation is retried at each tick for a day, then dropped with a log
line. The same sweep deletes expired flows.

## Pages

- Not connected, OAuth offered: "Connect with Cloudflare" is the main button,
  "Use an API token instead" opens the token form. Not offered: the form.
- Back from Cloudflare the page finishes by itself ("Checking the account…"),
  asks "Which account?" when there are several, and removes `grant` from the
  address at once.
- `get-connection` adds `auth` (`""`, `token`, `oauth`) and `can_oauth`. For an
  OAuth connection the texts say "Connect again" instead of "Replace the
  token".

## Security

Tokens and the client secret are in no answer, error or log line; tokens are
sealed with the same key as the API tokens. The state, cookie and session checks stop an
attacker from attaching their Cloudflare account to somebody's organization or
the reverse. The API client is unchanged, so requests still go only to the
configured API address.

## Tests

Fake: `cftest` gets authorize, token (rotating, with reuse refused), and revoke
endpoints. Covered: the whole flow, each refused callback, account choice, two
processes renewing at once, a renewal cancelled midway, `invalid_grant`
against a 500, a fence surviving a renewal, replaced and abandoned grants being
revoked, another organization's grant, and no secret in any answer.
