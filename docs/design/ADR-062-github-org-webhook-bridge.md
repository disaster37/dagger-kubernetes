# ADR-062: GitHub org-level webhook bridge

**Status:** Accepted  
**Date:** 2026-11-29

## Context

`ADR-059`/`ADR-056` register one GitHub webhook per claimed repository. An
organization with many repositories therefore ends up with N webhooks, N
secrets, and N registration calls — GitHub caps the number of webhooks per
organization and repository, and every new claim costs an admin-scoped API
round-trip.

Operators already run (or want to run) a single inbound webhook endpoint in
front of the supervisor — a *bridge* (gohookbridge/ghroute-style) that receives
GitHub's organization-level deliveries and forwards them to the right internal
endpoint. The supervisor needs a supported way to feed that bridge.

Two designs were considered:

1. **Bridge forwards the original signed payload** to the existing per-repo
   endpoints `/v1/webhooks/github/<forgeID>`. The org-global secret is shared by
   every repository, so one signature is valid everywhere. The bridge only has
   to route (event → repository).
2. **Org-level receive endpoint** `POST /v1/webhooks/github/org/:orgID` that
   verifies once and re-dispatches to the matching repository internally.

Design 2 moves repository lookup, event classification, and dispatch *into* the
supervisor behind a new unauthenticated endpoint that must then re-derive which
`ForgeSource` a payload belongs to. It duplicates the existing verification and
dispatch path and gives the supervisor a second webhook entry point to harden.

## Decision

Adopt **design 1**. The supervisor registers, per GitHub *Organization* account,
a single org-level webhook (`POST /orgs/{owner}/hooks`) pointing at the
operator-configured bridge URL, and accepts the org-global secret as a
verification fallback. No org-level receive/dispatch endpoint is added.

### D1 — Configuration

`forge.github.webhook_bridge.url` (viper, default `""`) is deployment-global. An
empty value keeps today's per-repository behaviour, so the feature is opt-in and
safe to ship before an operator configures a bridge. The URL is validated as an
absolute HTTPS URL (loopback `http://` allowed for tests) at startup, like the
other forge URLs.

### D2 — Secret storage

The org-global webhook secret is a `domain.Secret` under the new scope
`SecretScopeGitHubOrgWebhook = "github_org_webhook"` with the fixed name
`webhook` (scope id = org id). It reuses the existing `SecretService` seal
(AES-256-GCM, scope-bound AAD) and is exposed to operators only through an
explicit **generate/rotate** call that returns the plaintext exactly once; reads
report presence only (`secret_exists`). One secret per org is shared by every
repository of that org.

The scope is additive: no FSM command shape changes and no existing secret rows
are touched, so mixed-version Raft peers stay compatible.

### D3 — Registration

When `webhook_bridge.url` is set **and** the resolved account has
`OwnerType == "Organization"`:

- materializing a repository registers **no** per-repo webhook and stores an
  **empty** `WebhookSecretCiphertext` on its `ForgeSource`;
- instead the org-level hook is (re)registered with the bridge URL and the
  org-global secret. Registration is idempotent: an existing org hook with the
  same `config.url` is deleted first, which is also how a rotated secret reaches
  the live hook;
- releasing one repository (or deleting its source) **leaves the org hook in
  place** — it covers every repository of the org;
- user-owned accounts (no organization) keep per-repository webhooks, and so do
  legacy per-repo PAT sources created through `ForgeService.CreateSource`
  (their mirrored account is PAT-typed, not an organization).

### D4 — Verification fallback

`ChecksService.HandleWebhook` resolves the HMAC secret in this order:

1. the source's own sealed webhook secret (non-empty wins);
2. the org-global bridge secret (`github_org_webhook` / `webhook`);
3. the deployment-wide `forge.webhook_secret` fallback.

All three empty stays fail-closed. Bridge-mode sources store no per-source
secret, so an empty ciphertext decrypts to `""` and falls through to step 2.

### D5 — Bridge contract (operator-owned routing)

The bridge is responsible for routing. It **must**:

- keep the inbound request body **byte-identical** to what GitHub sent, and
- forward `X-Hub-Signature-256` and `X-GitHub-Event` unchanged,
- to the supervisor's per-repository endpoint
  `/v1/webhooks/github/<forgeID>` for the repository the event belongs to.

The bridge **must not re-sign** payloads with a per-receiver secret: the
supervisor only knows the single org-global secret in this mode, so a
re-signed body would fail verification. Because the secret is per-org, a
delivery is valid for any repository of that org; routing decisions (event →
repository) remain the bridge's, not the supervisor's.

### D6 — Rolling-upgrade ordering

`webhook_bridge.url` defaults to empty, so an upgrade registers no org hook
until the operator opts in. Recommended order:

1. deploy the new supervisor version (no behaviour change with an empty URL);
2. stand up the bridge and point it at the supervisor's per-repo endpoints;
3. generate the org secret in the UI and configure it on the bridge;
4. set `forge.github.webhook_bridge.url` and restart (or let the next
   repository claim register the org hook).

Rotating the org secret is a two-step operation by design: the new secret is
generated in the supervisor, then pasted into the bridge; until the bridge is
updated, deliveries signed with the old secret fail closed.

## Consequences

- One webhook per organization instead of one per repository, and one secret to
  rotate instead of N.
- The supervisor gains no new public webhook endpoint.
- The operator owns the bridge and its routing table; a misrouted delivery is
  rejected by signature/`repo` checks rather than silently mis-attributed.
- Org-level hook registration needs the GitHub credential to carry the
  `admin:org_hook` scope (add it to `forge.github.oauth.scopes`); without it
  registration fails with a clear error and the claim is rolled back.
- Per-repo webhooks remain the default, so nothing changes for deployments that
  do not run a bridge.
