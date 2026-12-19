# ADR-073: HA follower→leader forward must not cut slow leader-pinned writes

- **Status:** proposed (accepted on merge)
- **Date:** 2026-12-18
- **Deciders:** dagger-kubernetes maintainers
- **Relates to:** [ADR-016](ADR-016-raft-multinode-tls.md),
  [ADR-041](ADR-041-per-pod-leader-forward-proxy.md),
  [ADR-051](ADR-051-supervisor-raft-stability-hardening.md),
  [ADR-072](ADR-072-raft-production-hardening.md)

## Context

A production 3-pod HA cluster with a stable Raft leader returned
`502 "leader unreachable"` for slow `POST /v1/engines` provisioning requests.
In one incident trace (`b1fded3c1054422e4f940e97c246ea52`), the request reached
a follower at 17:38:52, was forwarded to the healthy leader, and the follower
logged `leader forward failed: ... context canceled` at 17:38:54 — exactly the
2s default `server.forward_retry.per_attempt_timeout`. The leader completed the
provisioning and logged `POST /v1/engines 201` 32s after the request arrived.
There were no Raft errors and the leader never changed.

The root cause was that `forwardWithRetry` armed `per_attempt_timeout` (2s) on
every forward attempt. `httpext.Forwarder.Forward` returns only when the
leader's **response headers** arrive, and `POST /v1/engines` sends headers only
after provisioning finishes. Cutting the attempt canceled the request, and
because `POST` is not replay-safe (ADR-072) it was not retried. The middleware
mapped every non-`ErrNoLeader` failure to `502 "leader unreachable"`, hiding a
healthy but slow leader.

Two secondary problems compounded it:

1. The forward transport hardcoded `ResponseHeaderTimeout: 2m`, shorter than a
   legitimate cold image pull that may take minutes.
2. Leader-side `WaitForReady` ignored the request context and used a hardcoded
   5m timeout; when the follower hop was canceled, the leader's handler did not
   finish lease registration through Raft and fell back to local-only state.
   `handleEngines` also mapped every provisioning failure to
   `429 "no engine capacity"`, including timeouts and image-pull errors.

## Decision

### D1 — Arm the per-attempt timeout only when a retry can follow

In `forwardWithRetry`, `per_attempt_timeout` is armed only when
`policy.Enabled && replayable && attempt < policy.MaxAttempts && replaySafeMethod(method)`.
Otherwise the attempt has no per-attempt cancel timer and is bounded by the
transport `response_header_timeout` and the parent request context.

This keeps fast leader-change failover for replay-safe routes, while a slow
non-idempotent write (or the final attempt of any route) is never cut merely
for exceeding the 2s retry ceiling. Raising `per_attempt_timeout` to minutes
was rejected because it defeats fast failover during elections; replaying
`POST` on timeout was rejected because it violates ADR-072 and can duplicate
provisioning; per-route overrides were rejected as unnecessary complexity.

An `ErrNoLeader` attempt is different: it returns before sending the request,
so every method may retry it. These attempts are spaced across the remaining
`total_budget`, with a context-aware wait, rather than tight-looping through
`max_attempts` before an election can finish. This spacing does not make any
transport error replayable for a non-idempotent write.

### D2 — Configurable forward response-header timeout

New `server.forward_retry.response_header_timeout` (default `15m`, validated
`> 0`, `<= 1h`, and `>= fleet.engine_wait_ready_timeout`) is passed to
`httpext.LeaderForwardConfig.ResponseHeaderTimeout`. `DialTimeout` remains 2s
to catch dead pods quickly. The chart templates the value through
`supervisor.config.server.forwardRetry.responseHeaderTimeout`.

### D3 — Honest forward error mapping

The forward middleware error branch calls `mapForwardError(ctx, c, err)`:

| Condition | Status | Message | Retry-After |
|---|---|---|---|
| Clean-state wait timeout | 503 | `raft state is catching up` | yes |
| `httpext.ErrNoLeader` | 503 | `no raft leader available` | yes |
| Parent request ctx done (client disconnect) | none written | — | — |
| Timeout class (`context.DeadlineExceeded`, `context.Canceled` with a live parent, or `*url.Error` with `Timeout()`) | 504 | `leader forward timed out; the request may have been applied on the leader` | yes |
| `httpext.ErrInvalidLeaderAddr` | 502 | `leader address unavailable` | no |
| Other transport/dial/TLS error | 502 | `leader unreachable` | no |

Browser OAuth GETs keep the existing redirect error screen via
`leaderForwardFailure` for every branch. Every outcome increments
`dagger_kubernetes_leader_forward_total{method,outcome}` (`success`,
`no_leader`, `catching_up`, `timeout`, `unreachable`, `client_canceled`).

### D4 — Detached, bounded leader-side provisioning context

`handleEngines` runs provisioning (`CheckEngineAccess`, `AcquireForOrg`,
session registration, attribution) under
`context.WithTimeout(context.WithoutCancel(ctx), fleet.engine_wait_ready_timeout + 2m)`.
A follower hop timeout or client disconnect therefore does not abort an
accepted scale-up and does not force the lease into the local-only fallback;
the context stays bounded so shutdown cannot hang indefinitely.

### D5 — Context-aware `WaitForReady` and image-pull fast failure

`domain.FleetProvider.WaitForReady` now takes `ctx`. The Kubernetes provider
uses `fleet.engine_wait_ready_timeout` (default `10m`, validated `(0, 1h]`),
polls every 2s (configurable internally for tests), and returns a wrapped
`domain.ErrEngineProvisionTimeout` on deadline. `enginePodFailureReason`
detects a `Failed` pod, immediate waiting reasons (`ImagePullBackOff`,
`InvalidImageName`), and after a 30s grace period (`ErrImagePull`,
`CreateContainerConfigError`, `CreateContainerError`), returning a wrapped
`domain.ErrEngineImagePull`.

### D6 — Pending-pod dedup in `AcquireForOrg`

When no ready replica exists but a not-ready replica for the version does and
the version is below `max_replicas_per_version`, the fleet manager waits for
the oldest pending pod instead of calling `ScaleUp`. At capacity it returns a
capacity error wrapping the new `domain.ErrEngineCapacity` sentinel. Because
the per-org quota lock serializes provisions, a client retry after a lost
response attaches to the in-flight pod instead of multiplying replicas.

### D7 — Honest provisioning error mapping

`writeEngineProvisionError` maps provisioning errors:

| Condition | Status | Message | Retry-After |
|---|---|---|---|
| `ErrOrgQuotaExceeded` / `ErrEngineCapacity` | 429 | `no engine capacity` | no |
| `ErrEngineProvisionTimeout` | 504 | `engine provisioning timed out; retry to attach to the starting engine` | yes |
| `ErrEngineImagePull` | 500 | `engine image pull failed: <reason>` | no |
| Other | 500 | `engine provisioning failed` | no |

`EngineAcquireTotal` outcome labels are classified as `request`, `success`,
`rejected`, `capacity`, `timeout`, `image_pull`, or `error`.

## Timeout budget

| Layer | Value | Notes |
|---|---|---|
| Follower→leader dial | 2s hardcoded | catches dead pods |
| Follower→leader per-attempt cancel | `2s`, only when a retry can follow | fast leader-change failover |
| Follower→leader response-header wait | `15m` (`response_header_timeout`) | must be `>= engine_wait_ready_timeout` |
| Retry window | `5s` (`total_budget`, `<= 30s`) | spaces provably unsent `ErrNoLeader` retries; never bounds the final response-header wait |
| Leader provisioning wait | `10m` (`engine_wait_ready_timeout`) plus 2m context slack | image pull failures fail fast where detectable |
| Ingress / gateway timeouts | 3600s | comfortably above the 15m forward header wait |

## Consequences

- Slow-but-healthy leader-pinned writes return the leader's real response (for
  example `201`) instead of a premature `502`.
- A genuinely hung leader now surfaces as `504` only after
  `response_header_timeout` (default 15m) instead of 2s. This is mitigated by
  the existing Raft liveness watchdog for wedged processes and the 2s dial
  timeout for dead pods.
- A per-org provisioning lock may be held for minutes during a slow image pull;
  pending-pod dedup prevents over-scaling while retries wait on the same pod.
- Client-visible provisioning failures are no longer all `429`: timeout is
  `504` and image-pull failure is `500`, with the pull reason included. The
  client gets only the short reason token (`ImagePullBackOff`, …); the raw
  Kubernetes waiting message — which can embed internal registry addresses
  and registry auth errors — stays in server-side logs (CWE-209).
- The forward hop is bounded by transport/response-header timeout and parent
  context, not by the retry timer for non-replayable methods. Idempotency rules
  from ADR-072 are unchanged: non-idempotent writes are never replayed on
  transport errors.

## References

- [ADR-041](ADR-041-per-pod-leader-forward-proxy.md) — per-pod leader-forward proxy
- [ADR-072](ADR-072-raft-production-hardening.md) — forward retries and idempotency contract
- `internal/handler/leader_forward.go`, `internal/handler/server.go`,
  `internal/service/fleet.go`, `internal/repository/k8s_provider.go`,
  `config/loader.go`
