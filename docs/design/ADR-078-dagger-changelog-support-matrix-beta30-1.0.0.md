# ADR-078: Dagger v1.0.0 compatibility — changelog support matrix (beta.30 → v1.0.0)

## Status
Accepted

## Context
Upstream Dagger shipped v1.0.0 stable (2026-12-21), ending the v1.0.0-beta
line. This ADR records the support matrix for every upstream change from
v1.0.0-beta.30 (2026-11-25, the baseline already adopted per ADR-061) through
v1.0.0 stable inclusive — 61 changelog entries plus the release event — and
the platform work they motivating (workstreams WS-1 through WS-6).

The authoritative source is the Changie entry set in `.changes/unreleased/*.yaml`
in `dagger/dagger`, diffed across tags (beta.30 → beta.31 → beta.32 → beta.33 →
beta.34 → v1.0.0). No release candidates exist. beta.34 → v1.0.0 added no new
entries; the v1.0.0 release notes are an announcement only.

**Range gap:** ADR-061 ends at beta.20; this ADR starts at beta.30.
v0.21.11, v0.21.12, and beta.21–beta.29 are covered by neither. A follow-up
matrix is recommended.

## Decision

### Support contract (unchanged from ADR-061)

| Class | Meaning |
|---|---|
| **A — engine-internal** | Implemented inside the engine/CLI/SDK we provision. Obligation: prove the platform does not block it. |
| **B — passthrough/plumbing** | Our CLI wrapper, K8s Job env, engine StatefulSet env, or cache protocol would strip/override/omit the capability. We must fix the plumbing. |
| **C — platform feature** | Our control plane must expose something (config key, API/DTO field, UI surface, or a documented decision not to). |
| **D — docs/ADR only** | No code, no executable proof; documented as such. |

Verdicts: **SUPPORTED** (works today), **GAP** (real work required, mapped to a
workstream), **NO-OP-BY-DESIGN** (deliberately not implemented; documented reason).

### Master matrix — 62 rows

The full 62-row matrix is maintained in the plan document
(`.opencode/plans/2026-12-22-dagger-1.0.0-compatibility.md` §2). Summary counts:

- **45 SUPPORTED** (class A/D — engine/CLI/SDK-side, no platform dependency)
- **6 GAP** → workstreams WS-1 through WS-6 (rows 1, 13, 18, 37, 47, 62)
- **11 NO-OP-BY-DESIGN** (rows 3–7, 12, 15, 19, 36, 54, 55 — SDK publishing,
  alternative engine drivers, Doppler secrets, catwalk model catalog, CLI UX)

### Gap register and workstream outcomes

| WS | Row | Sev | Gap | Outcome |
|---|---|---|---|---|
| WS-1 | 47 | S2 | Engine pod grace (120s) < engine stop budget (300s) → cache save cut on scale-down | **Implemented.** Default raised to 420s; startup warning when grace < 360 and the version gate admits >= beta.33. |
| WS-2 | 1 | S2 | Runner cancellation sends SIGKILL, never SIGTERM → CLI graceful interrupt never runs | **Implemented.** `cancelGraceful` sends SIGTERM first, escalates to SIGKILL after 15s. |
| WS-3 | 13 | S2 | Smart checks (`--since`) unreachable from the platform | **Implemented.** `checks.affected_only` (default false); `WebhookEvent.BeforeSHA` + `CheckRunRecord.BeforeSHA`; forge parsers populate before-SHA; dispatch appends `since=<sha>` filter; runner passes filters to both `check -l` and `check <name>`. |
| WS-4 | 18 | S2 | Cache-volume carry-over protocol unknown until captured | **Partially implemented.** Unknown-type robustness test added (conn already tolerates unknown types via error-reply). Protocol capture (step 0) requires a live v1.0.0 engine pair — pending. |
| WS-5 | 37 | S3 | New `dag://#Provider.marker` link form rejected by descriptor parsing | **No code change needed.** `artifactFromFilters` already accepts any `dag://` prefix. Tests added proving both forms pass through verbatim. |
| WS-6 | 62 | S1 | Adopting v1.0.0 without verification risks silent connect-path break | **Local CLI inspection only** (2026-12-22, v1.0.0 binary fdc58037): commands/flags confirmed present. Live env-continuity capture NOT performed — no valid `DAGGER_CLOUD_TOKEN` was available at implementation time. Pin bump not executed. |

### WS-1 — Engine pod termination grace (row 47)

`fleet.engine_termination_grace_seconds` default raised **120 → 420**
(300s engine `--graceful-stop-timeout` + 120s margin). Startup warning
(`config.FleetGraceWarning`) logged when grace < 360 AND the version gate
admits an engine >= v1.0.0-beta.33. Operators wanting fast scale-down set
`fleet.engine_extra_args: ["--graceful-stop-timeout=60s"]` and accept cold
starts. The warning never fails startup.

### WS-2 — SIGTERM-first runner cancellation (row 1)

`cancelGraceful(cmd, 15*time.Second)` set as `cmd.Cancel` on all dagger exec
paths (check runner, workflow runner, list, main wrapper). SIGTERM sent first;
`time.AfterFunc(grace)` escalates to SIGKILL. `cmd.WaitDelay = grace + 5s`
bounds the wait. `os.ErrProcessDone` treated as success; nil process is a
no-op; double-cancel guarded by `sync.Once`. 15s > the CLI's default 10s
`--stop-timeout`.

### WS-3 — Smart checks affected-only dispatch (row 13)

Config-gated behind `checks.affected_only` (default **false** — full dispatch
preserved). When enabled and a push webhook carries a before-SHA:

1. `WebhookEvent.BeforeSHA` populated by forge parsers (GitHub/Gitea `before`,
   GitLab `before`; all-zero SHA = branch creation → empty; tag pushes and PR
   events → empty).
2. `CheckRunRecord.BeforeSHA` persisted (additive `omitempty`).
3. `dispatchCheckJob` appends `--since=<BeforeSHA>` to the job's filters.
4. The runner passes filters to both `dagger check -l` (narrowed listing) and
   each `dagger check <name>` invocation.

`CheckRunFilters.Since` maps to the canonical `since=<sha>` filter via
`NormalizeCheckFilters`; `since=<40-hex-sha>` passes `checkFilterRe` unchanged.

**Local help-text finding** (v1.0.0 binary, `dagger check --help`, no engine
session): `--since REV` is a global OPTION on `dagger check`, applying to both
run and `-l`. Help text: "Only the checks affected by the changes since the
merge base of REV and HEAD, and by your uncommitted changes."

**Edge cases:** branch creation (all-zero before) → full run; force-push →
upstream plans "before and with the change" (trusted); PR events (no before) →
full run; checks without read-sets → upstream falls back to running everything
(safe direction).

### WS-4 — Cache volume carry-over (row 18, capture-first)

The remote cache conn already tolerates unknown message types (the `dispatch`
switch replies `RCTypeError` without dropping the conn). A unit test
(`TestUnknownRCTypeTolerated`) proves this. The step-0 protocol capture (two
v1.0.0 engines against a live instance, recording conn frames) requires a live
v1.0.0 engine pair with valid credentials — **pending**. If the capture reveals
new message types or fields, they will be added additively following the
existing patterns.

### WS-5 — `dag://` link format (row 37)

No code change required. `artifactFromFilters` accepts any value with the
`dag://` prefix, so both the legacy `dag://provider/marker` and the beta.33+
canonical `dag://#Provider.marker` forms pass through verbatim. Table tests
(`TestArtifactFromFiltersLinkForms`) prove both forms plus edge cases
(non-dag links ignored, missing link column).

### WS-6 — v1.0.0 adoption (row 62)

**V1 env-continuity capture: NOT performed against the live instance.** No
valid `DAGGER_CLOUD_TOKEN` was available during the implementation session
(2026-12-22), so no live session could be opened and none of the env vars
could be proven honored end-to-end against a running platform. What was
actually done, and is claimed here as such, is a **local CLI inspection** of
the v1.0.0 binary (commit fdc58037, linux/amd64, no engine session):

- `dagger version` prints a `runner-host:` line — this is a **local echo of
  the env/config value**, not evidence the live instance honors it (verified:
  the line tracks `_EXPERIMENTAL_DAGGER_RUNNER_HOST` and defaults to
  `image://registry.dagger.io/engine:v1.0.0` when unset)
- `dagger check` — **exists** with `--since REV`, `--changed PATH`,
  `--uncommitted`, `--stop-timeout DURATION` (from `--help`)
- `dagger check -l` — **exists**, same options
- `dagger call`, `dagger trace`, `dagger cloud`, `dagger shell` — **exist**
  (from `--help`)
- `DAGGER_CLOUD_URL` / `DAGGER_CLOUD_TOKEN` / `OTEL_EXPORTER_OTLP_TRACES_LIVE`
  — the CLI accepts these vars locally; acceptance is not live verification

**Live capture status: pending.** The blocking V1 capture (v1.0.0 CLI against
a live instance with a valid token: env vars honored, `check`/`check -l`/
`call`/`trace`/`shell` exercised end-to-end, recorded in `AGENTS.local.md` §3)
must run before any pin bump. **Pin bump status: not executed and still
gated on the live V1 capture.** The pin bump (`dagger/dagger.json`
engineVersion → v1.0.0, codegen regen, go directive, `.github/workflows/ci.yml`
DAGGER_VERSION, DAGGER.md) additionally requires a live engine connection for
`dagger generate` codegen regen and `disaster37/dagger-library-go` dep
resolution against the v1.0.0 schema.

### Cold-cache rollout note (rows 8/18/33)

First builds after an engine upgrade are **cold** (row 33: `withExec` leaving
a writable mount untouched returns the mount's input, changing layer count and
digest — same class as ADR-061 D9). Row 8 (cache volume GC) and row 18
(carry-over) also affect cache identity. This is expected; do not pin engine
versions back to recover a warm cache. Deploy notes must record this so
"slower first run" is not mistaken for a regression.

### Unobservable list

- Rows 2, 10, 11, 25–32, 38–46, 48–53, 56–61: engine/CLI-internal changes with
  no platform-visible surface. Commands/flags confirmed present by local v1.0.0
  CLI inspection (2026-12-22); env-var honoring against the live instance is
  NOT yet verified (live V1 capture pending); existing test coverage unchanged.
- Rows 3–7, 12, 15, 19, 36, 54, 55: NO-OP-BY-DESIGN (SDK publishing,
  alternative engine drivers, Doppler, catwalk, CLI UX).

## Consequences

- Fleet scale-down no longer cuts engine cache saves (WS-1).
- Runner cancellation allows the CLI's graceful interrupt (WS-2).
- Smart checks reduce wasted compute on no-op pushes (WS-3, opt-in).
- The v1.0.0 CLI's local surface (commands and flags our runners use) was
  inspected and matches expectations (WS-6, local inspection only). Live
  compatibility of the connect path (env vars honored end-to-end) is **not
  yet verified** — the V1 capture requires a valid token and remains pending.
- The v1.0.0 pin bump remains **blocked on the live V1 capture** plus live
  engine access for codegen; it was not executed in this changeset.
- WS-4 protocol capture and V2–V6 live proofs remain pending live-cluster
  verification with valid credentials.
