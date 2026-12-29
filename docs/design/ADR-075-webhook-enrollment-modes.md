# ADR-075: Webhook enrollment modes

> **Revision (2026-12-28, ADR-080 / SEC-001):** the `telemetry` mode no longer
> implies an auto-provisioned credential. A telemetry-mode repository authenticates
> with a manually placed telemetry service-account token (see ADR-076 revision).
> That credential is deny-default: OTLP ingest only, bound to its repository
> allowlist and to a per-account/per-repository rate limit. It is denied GraphQL,
> cache (including OTLP cache events), engine provisioning, artifacts, callbacks
> and approvals.


## Status
Accepted

## Context
Issue #91 introduces three CI use cases per enrolled repository: checks-only
(current default), Dagger-native workflows with embedded checks, and
remote-CI telemetry-only. The supervisor must decide, per repo, what a
webhook delivery triggers.

## Decision
- `RepoSetting.EnrollmentMode` (rides `kindBatchUpsertRepoSettings`, kind 51)
  selects the mode: `"checks"` (default, legacy rows), `"workflows"`,
  `"telemetry"`. `RepoSetting.Mode()` defaults empty to `"checks"`.
- Webhook orchestration order in `ChecksService.HandleWebhook` (D3):
  1. Load source, verify HMAC (constant-time).
  2. Rate limit check (per-source + per-org fixed 1-minute window, ADR-077).
  3. Classify event.
  4. Resolve `RepoSetting`, gate on `AllowsWebhookEvent` (dispatch events only;
     `issue_comment` is not gated by the trigger flags).
  5. Mode `telemetry` → return `ignored{telemetry_only}` (nothing runs locally,
     including approval-tag comments: a stale `waiting_approval` record in a
     telemetry-mode repo is not dispatchable). `issue_comment` is routed to the
     approval-tag handler only after this gate (ADR-077).
  6. Mode `workflows` → resolve applicable workflows (catalog first, forge API
     fetch fallback, bounded: 20 files, 64 KiB each, 5s timeout).
  7. Checks-inclusive workflow (D2: root `checks: true` or any job `call:`
     matching `(?i)^(checks?|test)([.:/_-]|$)`) matching the event → start ONLY
     the workflow, skip `CheckRunRecord` creation. Fork PRs still hold for
     approval.
  8. Non-checks-inclusive workflows start alongside checks (complementary).
  9. Otherwise dispatch checks as before.
- Error behavior: mode `checks` logs a warning and proceeds on workflow lookup
  failure (backward compatible); mode `workflows` fails closed (500, forge
  retries); mode `telemetry` never looks up workflows.
- Workflow run idempotency: `FindRunsBySHA` skips workflows with a non-terminal
  run for the same SHA (duplicate delivery guard).
- No new Raft command kinds; all new fields are additive `omitempty` on
  existing payloads (ADR-059/ADR-064 rolling-upgrade pattern).

## Consequences
Existing checks-only repos never touch the new code path (mode gate). The
fail-closed vs fail-open decision for workflow lookup errors is isolated to
workflows-mode repos, which explicitly opted in.
