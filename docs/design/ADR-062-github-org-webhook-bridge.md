# ADR-062: GitHub org-channel webhook bridge (per-repo hooks)

**Status:** Superseded by this revision (org-level-hook model withdrawn)
**Date:** 2026-11-29 (org-level hooks) → 2026-11-30 (org-channel bridge)
**Supersedes:** the org-level-hook decision originally recorded here

## Context

`ADR-059`/`ADR-056` register one GitHub webhook per claimed repository. An
organization with many repositories therefore ends up with N webhooks, N
secrets, and N registration calls. Operators already run (or want to run) a
single inbound webhook endpoint in front of the supervisor — a *bridge*
(gohookbridge/ghroute-style) — and want a supported way to feed it.

### History (recorded honestly)

The first revision of this ADR adopted a **single org-level hook** per GitHub
Organization (`POST /orgs/{owner}/hooks`) pointing at the bridge URL, with one
org-global secret, and required a GitHub organization-hook administrative
permission that the per-repository path does not need.
That model is withdrawn for three verified reasons:

1. **gohookbridge routes by a single path segment.** Its ingest route is
   `/{channel}` with `channel` matching `[a-zA-Z0-9_-]{1,64}`
   (`internal/handler/webhook.go`). A per-repo destination cannot be encoded in
   the bridge URL.
2. **gohookbridge's client forwards to one static target URL.** It subscribes to
   one channel and POSTs the decoded body plus an allowlist of headers to a
   configured `targetURL` (`internal/client/client.go`), never relaying the
   ingest path.
3. **A single forwarded target is not org-scoped.** With one target for all
   orgs, the receiving supervisor cannot tell which org a delivery belongs to;
   with one target per org, a per-org client is required.

The org-level hook also added an organization-hook permission requirement
that the per-repository path does not need.

## Decision

Webhook ownership stays **per repository**. In bridge mode every per-repo hook
of an organization points at the **same org bridge channel URL**, signed with
the **single org-global secret**. Dagger gains an org-scoped receive endpoint
that verifies the signature and resolves the repository from inside that org.

### D1 — Configuration template

`forge.github.webhook_bridge.url` (viper, default `""`) is a deployment-global
**template** with only org-level placeholders:

- `{org_id}` — the canonical `org-<16hex>` ID (recommended)
- `{org}` — the immutable lowercase org slug (never the display name)

The expanded URL must be absolute, https (loopback http allowed for tests), have
no userinfo/query/fragment, and its path must be exactly one
`[a-zA-Z0-9_-]{1,64}` channel segment. Config load expands a synthetic org and
runs the existing forge URL validator, so an invalid template fails at startup.
An empty template keeps direct per-repo webhooks.

### D2 — Per-repo hooks in bridge mode

- Claiming a repository in bridge mode registers a normal per-repo hook
  (`POST /repos/{owner}/{repo}/hooks`) at the expanded channel URL with the
  org-global secret, and stores an **empty** `WebhookSecretCiphertext`.
- The org secret is revealed before the source is persisted. If it is missing,
  the claim fails closed with `409` (`ErrGitHubOrgWebhookSecretMissing`) and no
  partial source is written. The secret is never auto-generated: the UI reveals
  it only on explicit generate/rotate.
- `ForgeSource` persists `WebhookID` and `WebhookCallbackURL`. A bridge-mode
  release deletes by **hook id**; suffix-based deletion is unsafe because every
  repo of the org shares the channel URL. Direct mode keeps the suffix path.
- The withdrawn `RegisterOrgWebhook`/`DeleteOrgWebhook` client surface is
  removed. A narrow `GitHubOrgHookCleaner` remains only to delete leftover
  org-level hooks from the old model (best effort; manual fallback documented).

### D3 — Org-scoped receive endpoint

`POST /v1/webhooks/github/org/:org`:

1. Resolves `:org` (slug or ID) to the canonical org ID.
2. Reveals that org's global secret; no secret → `401` (a missing secret and a
   bad signature are indistinguishable, so the response cannot enumerate which
   orgs are bridge-configured).
3. **Verifies the HMAC before parsing anything** (constant time). A bad or
   missing signature → `401` with no store read or side effect.
4. Parses `repository.full_name`; missing → `400`.
5. Selects the single GitHub `ForgeSource` in that org with the same
   `owner/name` (case-insensitive). None or more than one → `404` (never pick
   one arbitrarily).
6. Delegates to the existing `HandleWebhook`, inheriting classification,
   trigger gates, check-run idempotency, and dispatch.

**Trust boundary.** The URL org is authoritative: it selects the verification
secret and the lookup namespace. `repository.full_name` is trusted only after
that secret verifies, and only to choose a source *inside* the org. A delivery
for a foreign org cannot match; a forged `full_name` still needs the org secret
and only yields a 404. The endpoint cannot produce a run in an org whose secret
the caller lacks. No `X-GitHub-Delivery` dedup is added; duplicate deliveries
inherit check-run idempotency.

### D4 — Rotation and reconciliation

- Rotating the org secret re-registers **every** bridge-backed repo hook of that
  org with the new secret synchronously (no batch bound, no leader gate — a
  rotation may be served by a follower, and the reconciler does not re-register
  on a secret-only change). Per-source failures are logged best-effort.
- A leader-only reconciler runs every 2 minutes plus a first pass. It converges
  each GitHub source to the desired callback: bridge channel or direct endpoint.
  It covers old-model sources with no hook id, bridge enable/disable, a changed
  template, and the one-time backfill of `WebhookID`/`WebhookCallbackURL`. It
  only re-registers a source whose persisted identity differs from the desired
  one (or whose secret shape is wrong), so steady state has no churn.
- A one-shot leader startup cleanup deletes leftover org-level hooks pointing at
  the org's resolved channel URL.

### D5 — UI

The repositories table shows the exact callback dagger registers for each
claimed repository. The Webhook bridge card shows the channel template, the
resolved channel for this org, the allowed placeholders, the secret state, and a
warning to generate the secret before enabling repositories.

## Deployment contract (gohookbridge)

gohookbridge's channel→secret fallback uses one `global.Defaults.WebhookSecret`
when a channel has no per-channel record. Use the org's dagger-side secret for
that channel (or one bridge/per-channel record per org for stronger isolation).

Because the client has one static target, run **one client per org**:

```
gohookbridge client https://<bridge>/<channel> https://<dagger>/v1/webhooks/github/org/<org>
```

The channel is the expanded template (`{org_id}` recommended). The target org
must match the org whose secret signs the deliveries. Configure and verify the
client **before** enabling the bridge template fleet-wide, otherwise per-repo
hooks land on a channel nobody forwards (deliveries fail closed until the client
is wired).

## Consequences

- One bridge channel per organization, one secret to rotate, but still one
  per-repo GitHub hook (as in the default model). No organization-hook
  permission is required.
- Deployments without a bridge are unchanged; the reconciler backfills hook ids
  once and then idles.
- The org-scoped endpoint is a second public entry point, hardened by
  verify-before-parse, org-scoped lookup, body limits, and neutralized 404/401
  differences.
- Removal of the org-hook client surface is a code change only; persisted data
  (org secret) stays valid and is reused by the new model.
