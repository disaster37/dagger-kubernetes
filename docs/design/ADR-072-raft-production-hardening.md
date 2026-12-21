# ADR-072: Raft production hardening (verified handoff, forward idempotency, liveness watchdog, quorum guard)

- **Status:** accepted
- **Date:** 2026-12-16
- **Deciders:** dagger-kubernetes maintainers
- **Relates to:** [ADR-016](ADR-016-raft-multinode-tls.md),
  [ADR-041](ADR-041-per-pod-leader-forward-proxy.md),
  [ADR-051](ADR-051-supervisor-raft-stability-hardening.md),
  [ADR-065](ADR-065-raft-statefulset-lifecycle-rollout.md),
  [ADR-071](ADR-071-go-raft-v1-1-2-lifecycle-integration.md)

## Context

ADR-065/ADR-071 wired the StatefulSet lifecycle contracts against go-raft
`v1.1.2`. Production review of that wiring found twelve defects that survive a
healthy test cluster: they only appear on a slow disk, during a leader change,
or the day a monitoring rule stops mattering because the process is wedged.
They split into three groups.

1. **Unverified success.** v1.1.2's `transferLeadershipToTarget` logs and
   returns; `DrainForShutdown` therefore reports `restart` even when leadership
   never moved, and the supervisor logged "leadership transferred" from a
   fire-and-forget call. The follower→leader forward hop had no retry and no
   idempotency rule at all: a leader change mid-hop returned a bare 502 to the
   client, and there was no explicit contract saying a `POST` is never replayed.
2. **Silent capacity failures.** The default `performance_multiplier` of `5.0`
   multiplied every election/heartbeat timeout by five, so a dead leader was
   detected late and every failover was slow. The chart had no topology spread,
   no PodDisruptionBudget, and accepted an even or sub-quorum voter count —
   `replicaCount: 2` renders happily and loses quorum on the first eviction. The
   bootstrap-Secret admission policy guarded only `CREATE`/`UPDATE`, so a
   `DELETE` followed by a forged re-create was still a path to a second cluster,
   with no break-glass escape hatch.
3. **Dishonest health.** `/livez` was hardcoded 200 with a comment claiming
   liveness must never be membership-gated — true, but it also never detected a
   wedged Raft goroutine, so the kubelet could not restart the one failure mode
   liveness exists for. Chart duration values were parsed permissively, so a
   typo like `termination_grace_period: "300"` silently rendered `300` seconds of
   nothing.

## Decision

### Verified leadership handoff (P1-1)

The supervisor no longer trusts the drain's transfer. After
`DrainForShutdown` returns a leader-mode drain, `retryLeadershipTransfer` re-runs
`TransferLeadership` every `1s` (per attempt `10s`) until `IsLeader()` is false
or the drain budget expires. If leadership is still local at the deadline, the
shutdown increments `dagger_kubernetes_raft_leadership_transfer_failures_total`
and logs an error, then **continues** shutdown: an unplanned election is worse
than a slow one, but it is recoverable; blocking termination guarantees a
SIGKILL. The remaining time for the HTTP shutdown is recomputed from the real
elapsed time (`shutdownBudgetForGrace`), capped at 30s with a 5s floor, so the
handoff can never eat the server's own cleanup budget.

### Follower→leader forward retries and the idempotency contract (P2-7)

`server.forward_retry` (enabled, `3` attempts, `2s` per attempt, `5s` total,
`Retry-After: 1`) bounds the forward hop. The replay rule is the decision this
ADR records:

- `httpext.ErrNoLeader` is retried for **every** method: it is returned before
  the request is sent, so the request provably never reached a leader. These
  attempts are spaced across the remaining `total_budget` (and the wait honors
  the request context); without spacing, an immediate `ErrNoLeader` exhausted
  `max_attempts` in microseconds instead of covering a leader election.
- Every other failure (transport error, dead connection, malformed leader
  address) may have been applied by the leader, so it is retried only when the
  method is replay-safe: `GET`, `HEAD`, `OPTIONS` and `DELETE` (idempotent by
  contract).
- `POST`/`PUT`/`PATCH` are never replayed on a transport error. The client gets
  `502`/`503` plus `Retry-After` and reconciles by re-reading state. This is
  at-least-once, never silently double-applied — the alternative (blind replay)
  turns a network blip into a duplicate pipeline, org, or token.
- Request bodies are buffered for replay only up to 1 MiB; larger bodies (OTLP
  batches, engine payloads) are streamed once and never retried.

2026-12-18 addendum: see [ADR-073](ADR-073-ha-forward-slow-leader-writes.md) —
the per-attempt timeout now applies only when a retry can follow; slow
leader-pinned writes are bounded by `response_header_timeout`, not
`per_attempt_timeout`.

Loop prevention stays a header contract: the forwarder sets
`X-Dagger-Kubernetes-Leader-Forwarded` and `X-Dagger-Kubernetes-Forwarded-Host`,
and the **public listener strips both before routing** (`stripForwardMarkers`).
A client can therefore never smuggle the marker in to pin a request to a
follower; the internal listener still honors it to break a real loop. This
replaces the previous behaviour where a public request carrying the marker was
served locally.

A leader-pinned request is served locally only after `IsCleanState()` is true.
This barrier covers both the current leader and a trusted internal marker: a
forward sent to a stale leader address must not read a catching-up FSM and
return a false 404. While the node is unclean, the middleware waits with the
request context up to `forward_retry.total_budget`, re-evaluating leadership so
a node that became a follower falls through to the forwarder. This correctness
barrier remains active when `forward_retry.enabled` is false; only a non-positive
budget fails fast. Timeout returns a distinct clean-state error (503 `raft state
is catching up` + `Retry-After`, outcome `catching_up`) rather than conflating it
with a real absence of leader. Follower-safe reads never wait, and the
replay/idempotency rules above are unchanged. The clean-state wait and a
subsequent forward retry have separate budget deadlines, so their composition
can take up to twice `total_budget`; neither bounds the final response-header
wait. `/readyz` checks `IsCleanState()` directly before the aggregate status
cache so an unclean pod leaves the Service endpoints without waiting for the
cache TTL.

### `/livez` progress watchdog (P3-9)

`/livez` now reports a wedged process. A local, 5s-bounded `ProgressProbe`
(a Raft `Stats()` read that a wedged mutex can never satisfy) runs every
`raft.livez_watchdog_interval` (default `10s`); when no probe has succeeded for
`raft.livez_watchdog_threshold` (default `5m`, `0` disables), `/livez` returns
`503 {"status":"wedged"}`. Membership state keeps belonging to `/readyz` — a
draining, removed or not-yet-caught-up pod is still making progress and must not
be killed mid-transition. The bounds are validated (interval `> 0`; threshold
`0` or `>= 3 x` interval) so a threshold below the probe cadence cannot flap.

Snapshot position for diagnostics comes from `node.Stats()` on v1.1.2
(`parseStatUint`) and becomes `SnapshotNow` in v1.1.3; the fallback keeps the
status API honest on the pinned version without a `replace` directive.

### Quorum guard, spread and PDB (P1-4, P1-3)

- The chart fails to render an even or sub-quorum voter count when the
  StatefulSet lifecycle is on (`supervisor.replicaCount` odd and `>= 3`). The
  supervisor applies the same rule at startup for non-chart deployments;
  `supervisor.config.raft.allowUnsafeVoterCount: true` (Go key
  `raft.allow_unsafe_replicas`) is the explicit escape hatch and renders a
  `NOTES.txt` warning.
- `templates/pdb.yaml` renders an explicit `minAvailable`/`maxUnavailable`
  (never both), defaulting `minAvailable` to `replicas/2 + 1` — exactly quorum.
  Requesting a `minAvailable` below quorum fails the render, because such a PDB
  permits a voluntary quorum loss.
- `supervisor.topologySpread` renders a `topologySpreadConstraints` block
  (default `kubernetes.io/hostname`, `maxSkew: 1`,
  `whenUnsatisfiable: ScheduleAnyway`). `ScheduleAnyway` is deliberate:
  `DoNotSchedule` would make the second voter unschedulable on a two-AZ cluster
  and would block scale-up. No `minDomains` is rendered — it requires
  Kubernetes ≥ 1.28 and makes single-node clusters unschedulable.

### Performance multiplier (P1-2)

Default lowered `5.0` → `2.0`, validated to `0 < m <= 10` at startup and at
chart render. `5.0` delayed failure detection and lengthened every failover for
no benefit on ordinary volumes; raise it only for genuinely slow disks/CPU, and
raise `termination_grace_period` with it.

### Admission guard break-glass and `DELETE` (P2-8)

The bootstrap-Secret `ValidatingAdmissionPolicy` now covers
`CREATE`, `UPDATE` and `DELETE`. Deleting the `<release>-raft-ca` Secret is what
authorizes a fresh cluster bootstrap, so an unguarded `DELETE` was a full bypass.
`secretCreateGuard.deleteBreakGlassUsers` lists usernames allowed to delete it,
so a corrupted Secret can still be replaced without disabling the policy;
everyone else's delete is denied and audited.

DELETE admission requests carry the existing Secret in `oldObject` and leave
`object` unset, so the match condition reads
`oldObject.metadata.name` for DELETE and `object.metadata.name` otherwise.
Reading `object.metadata.name` unconditionally makes the CEL expression error,
and with `failurePolicy: Fail` that denies **every** Secret DELETE in the
namespace — including Helm's own release-secret cleanup and the break-glass
path — rather than only the managed Secret. The chart test asserts the
DELETE-aware expression so a render-only change cannot reintroduce it.

### Strict chart duration grammar (P2-6)

The `dagger-kubernetes.durationSeconds` helper now parses an explicit grammar
(required unit, non-negative value, `ns`/`us`/`µs`/`ms`/`s`/`m`/`h`/`d`/`w`,
fractional allowed) and **fails the render** on a unitless number, a negative
value, or garbage. The Go binary keeps Viper/`mapstructure` semantics; the chart
is where a typo silently becomes a nonsense timeout.

## Consequences

- A leader that fails to hand off leadership at shutdown no longer blocks
  termination; it emits
  `dagger_kubernetes_raft_leadership_transfer_failures_total` and the surviving
  peers elect. Alert on
  `increase(dagger_kubernetes_raft_leadership_transfer_failures_total[30m]) > 0`.
- Clients see fewer 502s during leader changes, and no new duplicate-write risk:
  non-idempotent methods are still exactly-once-or-error.
- `/livez` can now restart a pod. That is intended, and it is bounded to a total
  lack of progress; a busy or transitioning pod is unaffected.
- `helm upgrade` fails on configurations that were previously accepted silently:
  even/sub-quorum `replicaCount`, a PDB below quorum, a unitless duration, a
  multiplier outside `(0, 10]`, and `topologySpread` values the API server would
  reject. Those are exactly the configurations that lose data.
- `supervisor.replicaCount: 2` deployments must set
  `supervisor.config.raft.allowUnsafeVoterCount: true` (and accept the loss of quorum on a single
  failure) or scale to 3.
- No `replace` directive and no dependency bump: everything here works on the
  pinned go-raft `v1.1.2`. The two upstream improvements (`SnapshotNow`,
  verified-handoff sentinel + metric) are prepared upstream and consumed
  automatically when a `v1.1.3` tag exists.

## Deferred verification (recorded, not silent)

The hardening plan (§6) lists two kind e2e scenarios plus the live rollout
write-loop. The two automated scenarios are now **implemented** in
`tests/e2e/raft_statefulset_kind_test.go` (`TestRaftStatefulSetLifecycle`) with
the harness in `tests/e2e/rafthelpers/writeaccess.go`; the live validation
remains pending:

- **E2E-10 zero-outage write loop (implemented)**: a continuous 250 ms group
  create+delete through the control Service during `kubectl rollout restart`,
  asserting 0 failed writes and no leftover `e2e-write-*` groups (orphan
  commits) after quiesce. The loop runs from the test host and reaches the
  Service through a temporary NodePort patch — the host cannot route the
  ClusterIP, and `kubectl port-forward` would pin a single backend pod and mask
  endpoint-propagation failures; NodePort traffic is DNAT'd by the same
  kube-proxy endpoint rules. Every attempt is recorded with timestamp, status
  and body; failures are never retried away.
- **E2E-11 leader-kill failover (implemented)**: the leader is identified via
  the real status API (`GET /api/v1/status` → `raft.leader_id`, the StatefulSet
  pod name — the `dagger-kubernetes.io/raft-leader` label is intentionally
  absent), a write loop runs, and the leader pod is **force-killed**
  (`--grace-period=0`) so the election path is measured rather than the drain
  handoff (which E2E-10's rollout restart already recycles every pod through).
  A new leader must be observed within ~3× election timeout (≈6 s at
  `performanceMultiplier: 2.0`). Write failures are classified by overlap with
  the explicitly defined election window `[kill, first observation of a new
  leader]` — a write in flight when the window opens counts as inside — with
  0 failures allowed outside it and inside-window failures reported
  separately; writes must resume after the window.
- **Live validation (plan §6)**: the ingress write loop on the live test
  cluster during a rollout, recorded in `AGENTS.local.md` (rev 201+). Pending
  live maintenance by the operator.

The multiplier change is therefore covered by unit/render validation, go-raft's
own election tests, and the E2E-11 kind gate; raise `performanceMultiplier`
via values if live flapping appears (plan §8a).

## Upstream (prepared in the local go-raft checkout, not released)

- Patch A — verified handoff: `ErrNoHealthyTransferTarget` and
  `ErrLeadershipTransferIncomplete` sentinels, `transferLeadershipToTarget`
  returning an error only when leadership did not move, a bounded drain retry that
  reports `ErrLeadershipTransferIncomplete`, the `transfer-incomplete` drain-mode
  label, and `raft_leadership_transfer_failures_total{reason}`.
- Patch B — `Node.SnapshotNow(ctx)`: force a snapshot on any node (leader or
  follower) to persist a settled keyring rotation immediately instead of waiting
  for `snapshot_interval`.

The downstream fallbacks above are what keep the pinned version safe; they are
also idempotent once the upstream patches ship.

## References

- Implementation plan: the local raft production-hardening working notes (not
  part of the repository).
- Code: `cmd/api/main.go` (handoff retry, watchdog, budgets),
  `internal/handler/leader_forward.go` (retry policy, replay-safety),
  `internal/handler/server.go` (marker stripping),
  `internal/handler/status.go` (`/livez` watchdog),
  `internal/repository/raft_store.go` (`ProgressProbe`),
  `config/loader.go` (validation), `deploy/helm/dagger-kubernetes/templates/`
  (`_helpers.tpl`, `pdb.yaml`, `statefulset.yaml`, `configmap.yaml`,
  `raft-secret-admission.yaml`, `NOTES.txt`).
- Upstream: `github.com/disaster37/go-raft` `node_shutdown.go`, `node.go`,
  `observ/metrics.go`, `errors.go`.
