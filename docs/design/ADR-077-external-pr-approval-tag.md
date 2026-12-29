# ADR-077: External PR approval tag and webhook rate limiting

> **Revision (2026-12-28, ADR-080 / SEC-003):** the approval roles below are
> narrowed to `{admin, write}`. **`maintain` is EXCLUDED**: a forge maintainer
> cannot start an untrusted fork pipeline (this ADR previously documented
> `{admin, maintain, write}`). The tag is additionally bound to the **pull
> request number and the head SHA** (a tag on another PR, or on a superseded
> SHA, approves nothing), and **REST approve/rerun are disabled for fork runs**
> (`403 fork runs require a verified PR comment tag`). Fork pods receive no
> forge or org clone token, and fork fleets are credential-free.


## Status
Accepted

## Context
Issue #91: external/fork PRs must not auto-run CI, obtain secrets, or DDoS via
commit floods. The existing mitigation holds fork PRs in `waiting_approval`
(ADR-056) but approval is UI/REST-only — no git-native approval flow.

## Decision

### Approval tag (D6/D7)
- New webhook event `issue_comment` registered in `GitHubForge.RegisterWebhook`
  (events: `["push","pull_request","release","issue_comment"]`). The classifier
  only accepts `action == "created"` on a PR (`issue.pull_request != nil`).
- Magic comment `/dagger-approve` (configurable via
  `forge.github.approval_tag`, default `/dagger-approve`, validated against
  `^/[a-z0-9-]{1,64}$`). `domain.ParseApprovalTag` does exact-match after
  `TrimSpace`, case-sensitive, no substring matching (prevents
  `/dagger-approve-evil` bypass). Optional `include-secrets` argument.
- Authorization (never trust the payload):
  1. HMAC verification (before classification).
  2. GitHub API `GET /repos/{o}/{r}/collaborators/{user}/permission` →
     require `permission in {admin, maintain, write}`.
  3. Cross-check: payload `comment.author_association` must ALSO be in
     `{OWNER, MEMBER, COLLABORATOR}` (defense in depth).
  4. `include-secrets` requires BOTH GitHub `admin` permission on the repo AND
   the dagger org-admin role (mirrors `ApproveForkRun`, which rejects rather
   than downgrades). The commenter is a GitHub login, not an authenticated
   dagger identity, so the org-admin role is verified by mapping the login to
   a local user: GitHub OAuth identities are keyed by numeric user ID
   (`service/oauth_github.go`), resolved via `GET /users/{login}` over the
   forge token (never trusting the payload), then
   `UserRepository.GetByOAuth("github", numericID)` →
   `OrgService.IsOrgAdmin(orgID, userID)`. Every failure mode — API error,
   unknown login, no local user, missing membership, users repository not
   wired — denies the WHOLE approval tag (fail closed, never a silent
   downgrade to a secrets-less approval the approver believes exposed
   secrets). Rejection reasons: `approval_unauthorized` (GitHub permission
   insufficient) and `approval_include_secrets_unverified` (org-admin mapping
   failed).
- SHA binding: approval applies to the PR head SHA at comment time. Stored on
  `CheckRunRecord.ApprovalTagSHA/By/At` (additive `omitempty`, rides
  `kindUpsertCheckRun`). A `synchronize` event (new commits) creates a new
  record ID → back to `waiting_approval`.
- Out-of-order delivery: if `issue_comment` arrives before `pull_request`,
  the approval is stored in a bounded in-memory pending map (TTL 1h, max 1024
  entries, leader-local) keyed by `(orgID, repo, prNumber, sha)`; consumed when
  the `pull_request` event arrives.
- `ApprovedBy` prefix `tag:` distinguishes tag approvals from UI approvals.
- Failure modes: GitHub API unavailable → fail closed (ignore, log warning);
  token lacks scope → 403 → fail closed. UI/REST approval path unchanged.

### Rate limiting (D10)
- `WebhookRateLimiter` (in-memory, leader-local): per-source + per-org
  fixed-window counters (1-minute window). Config:
  `forge.webhook_rate_limit.{enabled,per_source_per_minute,per_org_per_minute,burst}`
  (defaults: true, 60, 300, 10). Bounded maps (max 4096 entries, oldest
  evicted). Exceeding → `429` with `Retry-After: 60`.
- Checked after HMAC verify, before classification. The existing go-secguard
  guard provides IP-level protection on top.
- Followers have their own counters; acceptable because the dispatch path
  dedups via `CheckRunRecord` idempotency (same SHA → no-op).

### Threat model
- External user posts `/dagger-approve` → collaborator API check fails →
  ignored (payload `author_association` alone is never sufficient).
- Repo admin (GitHub) who is NOT a dagger org admin posts
  `/dagger-approve include-secrets` → org-admin mapping fails → whole tag
  rejected (`approval_include_secrets_unverified`). GitHub repo admin alone
  never grants secret exposure; the dagger org-admin role is also required.
- Owner approves, then external user pushes new commit → new SHA → new record
  ID → `waiting_approval` again.
- 100 rapid commits → rate limiter returns 429 after threshold.
- Fork PR run → no org/project secrets in the Job env (existing guard in
  `dispatchCheckJob` + `executeJob`).

## Consequences
Approval is bound to the head SHA at comment time; the UI/REST approval path
remains available as a fallback when the GitHub API is unavailable.
