# ADR-063: Cloud Checks and Workflows stay separate views

**Status:** Accepted  
**Date:** 2026-11-29

## Context

The UI exposes two run histories that both look like "CI ran something":

- **Cloud Checks** (`/checks`, ADR-056): `dagger check` executed on push, pull
  request, or release. Triggered by forge webhooks, gated per repository by the
  `run_checks_on_*` flags, dispatched as a Kubernetes Job, and recorded as a
  `CheckRunRecord` with a list of `CheckItem`s (name, state, tests).
- **Workflows** (`/workflows`, ADR-057): `dagger workflow` runs dispatched after
  checks succeed, or manually from the UI. They carry approval gates, protected
  environments, per-job approvals, and are recorded as `WorkflowRun` with
  `WorkflowJob`s.

Users asked why the two pages exist and whether they could be one table. A
merged view was prototyped mentally against the data models and rejected.

Both features are now **enabled by default** (ADR-056/ADR-057 updates), which
makes the split more visible, not less necessary: the two histories still have
different lifecycles, triggers, payloads and authorization, and each has its own
kill switch (`checks.enabled` / `workflows.enabled`).

## Decision

Keep the two pages. Add explicit cross-links and clarifying subtitles instead of
merging, and record the reasoning here.

### D1 — Why not merge

- **Different lifecycles.** A check run ends when its checks report; a workflow
  run can block for hours on an environment approval and then execute several
  jobs. A shared table would need a union of both state machines and would
  flatten "waiting for approval" next to "tests failed".
- **Different trigger semantics.** Checks are webhook-driven with per-repo
  trigger flags; workflows are dispatched on success or on demand.
- **Different payloads.** `CheckRunRecord` is commit-centric (sha, ref, event,
  PR number, fork flag, checks with tests); `WorkflowRun` is definition-centric
  (workflow name, number, jobs, environments, deadlines).
- **Different authorization.** Fork check runs need approval before secrets are
  injected; workflow jobs need per-environment approver groups. Merging would
  merge two authorization models into one screen.

### D2 — What the UI does instead

- `/checks` is titled **Cloud Checks** with a subtitle stating it covers CI test
  runs and that post-check automation lives under Workflows, plus a
  **Workflows (post-check automation)** button.
- `/workflows` is titled **Workflows** with a subtitle stating it covers
  post-check automation (approval gates, protected environments, jobs), plus a
  **Checks (CI test runs)** button.
- The navigation keeps both entries under their distinct labels.

### D3 — Trigger defaults become configurable

Enabling a repository used to hard-code `default_branch: true`,
`pull_request: true`, `branch_push: false` in the UI and `true/true/true` in the
materialization path. Both now read `forge.github.default_events.*` (viper,
defaults `true/true/true`) exposed as `GET /api/v1/github/defaults`, so the UI
pre-selects exactly what the supervisor will store. Explicit flags sent by a
caller always win; the defaults only fill unset flags on first materialization.

## Consequences

- Two focused histories stay maintainable; each can evolve with its own
  lifecycle without a union schema.
- The "why are there two pages?" question is answered in-product by subtitles
  and cross-links, and here for maintainers.
- A deployment can turn branch-push checks off by default without a UI release.
