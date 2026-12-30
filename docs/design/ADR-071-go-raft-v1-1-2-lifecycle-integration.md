# ADR-071: go-raft v1.1.2 lifecycle integration (bootstrap, rolling update, self-managed TLS rotation)

- **Status:** accepted
- **Date:** 2026-12-14
- **Deciders:** dagger-kubernetes maintainers
- **Supersedes:** the dependency pin and lifecycle details of
  [ADR-065](ADR-065-raft-statefulset-lifecycle-rollout.md) (ADR-065 remains the
  architectural decision record for the StatefulSet rollout itself)
- **Hardened by:** [ADR-072](ADR-072-raft-production-hardening.md) (verified
  leadership handoff, forward-retry idempotency contract, `/livez` progress
  watchdog, quorum guard + pod disruption budget, topology spread, strict chart
  duration grammar, admission break-glass).

> **Revision (2026-12-29, ADR-084):** the "no migration in code" statement below
> is narrowed to **external** CAs. The `shared-ca` → `self-signed` transport PKI
> migration is now automatic: `repository.PKIModeMigrator` commits exactly one
> `STAGED` keyring carrying the cluster's own legacy CA as a keyless trust-only
> anchor, and every later phase stays upstream. See ADR-084.

## Context

The supervisor's metadata store is a Hashicorp Raft cluster provided by
`github.com/disaster37/go-raft`. ADR-065 wired the StatefulSet lifecycle
contracts (live desired peers, bounded drain, single keyring writer, versioned
Secret storage) against `v1.0.1`.

Upstream `v1.1.1`/`v1.1.2` completed that contract and changed two behaviours
that downstream must absorb:

1. **Desired-aware reaping is now wired.** Dead-server reaping consults the live
   desired peer set and refuses to reap anything that is not provably a
   non-desired committed server older than a threshold. That threshold is
   `autopilot.desired_peer_reap_after` when positive, else
   `2 × termination_grace_period`.
2. **Drain is observation-only for scale-down.** The drainee never removes
   itself: a survivor leader commits the removal, and the drainee exits only
   after its own retained log proves committed absence plus a tombstone.

`v1.1.2` also added committed-membership introspection
(`CommittedConfiguration`), index-guarded removal (`RemoveServerAt`),
targeted leadership transfer (`TransferLeadershipTo`), a bounded final
catch-up for live removal targets, seven new lifecycle metrics, and a
trust-only keyring format used by external-CA migration (and, since ADR-084,
by the built-in `shared-ca` → `self-signed` transport PKI migration).

## Decision

### Version

Pin `github.com/disaster37/go-raft v1.1.2` with no `replace`. Its `go.mod` is
unchanged from `v1.0.1`, so no transitive dependency moves.

### Downstream must not reimplement

Live membership reconciliation, ordinal removal safety, drain, tombstones,
clean-rejoin wipes, bootstrap claims, cluster-ID generation, keyring
seeding/versioning/digests, exact installation gates,
STAGED → ACTIVE_DUAL → prune transitions, recovery-source selection, Secret
conflict/non-regression logic, certificate pinning, keyring-cache/leaf
algorithms, prospective Secret publication, and any retry path around the
fail-closed FSM restore all live upstream. Downstream only wires them and
observes them.

Concretely, this repository adds **no**:

- wrapper around `NodeOptions.ConfigureRotator` / `KeyringRotationGate`
  (no **external**-CA migration exists here — the Raft transport CA has had
  exactly one managed writer, `SecretBootstrapProvider`, since ADR-065; the
  built-in `shared-ca` → `self-signed` migration of ADR-084 only re-uses the CA
  already replicated in that cluster's own keyring);
- call to `ImportGeneratedBootstrap` and no `raft.tls.trust_anchor_ca_cert`
  field (`AdditionalTrustAnchorPEM` is only consumed when seeding a keyring
  with an external legacy anchor — runbook-only, never code);
- second writer for the `<release>-raft-ca` Secret. The Minting CA
  (`minting_rotator.go`, `<release>-minting-ca-bundle` ConfigMap) is a different
  CA and must not be confused with it.

### Configuration surface

- `raft.autopilot.desired_peer_reap_after` (default `0s`): `0` derives
  `2 × raft.termination_grace_period`. A positive value below that floor is
  rejected by the loader (upstream messages) and by the chart render.
- `raft.tls.enabled` must be `true` for the StatefulSet lifecycle: the chart
  fails to render and the supervisor refuses to start when a
  `statefulset_name` is set, `replicas > 1`, or more than one static peer is
  configured while plaintext is configured.
  Single-node non-StatefulSet development keeps plaintext.
- `supervisor.config.raft.secretCreateGuard.enabled` (default `true`): renders a
  `ValidatingAdmissionPolicy` + binding over the managed bootstrap Secret.
- The ConfigMap now renders the whole `raft.autopilot` and `raft.join` blocks;
  before this change they were silently dropped, so the live node used hardcoded
  defaults instead of the values users set.

### Termination budget

The drain context is the app-level grace minus **10s** reserved for
HTTP/process cleanup: `drainBudget = app grace − 10s`. The pod's kubelet
`terminationGracePeriodSeconds` is `app grace + preStopDelaySeconds`
(default `5`), and the preStop wait elapses **before** SIGTERM reaches PID 1,
so the app's clock starts at SIGTERM with the full app grace remaining — the
preStop wait never subtracts from the app-level budget. 60s grace → 50s
drain, 15s → 5s, 120s → 110s. The chart therefore requires grace ≥ 15s at
render time.

### Probes

`/livez` (new) is what the chart's liveness probe calls: liveness must never be
membership-gated, because a pod that is legitimately draining, removed, or
waiting for a keyring install would otherwise be killed mid-transition.
ADR-072 later added a process-progress watchdog on top: `/livez` returns
`503 {"status":"wedged"}` when no Raft progress probe has succeeded within
`raft.livez_watchdog_threshold`, so a genuinely wedged process is restarted
while a merely transitioning pod stays alive. `/startup` tracks `IsStarted`,
`/readyz` tracks `IsCleanState`.

### Admission guard for the bootstrap Secret

Bootstrap is ordinal-0-first: the pod claims the `<release>-raft-ca` Secret and
only a `NotFound` Secret authorizes creating a new cluster. A forged create
therefore *is* a second cluster. The chart ships
`templates/raft-secret-admission.yaml`: a `ValidatingAdmissionPolicy`
(`failurePolicy: Fail`) matching `CREATE`/`UPDATE` on the managed Secret only,
requiring the supervisor ServiceAccount as the request origin and, on `CREATE`,
the release namespace plus absent-or-exact Helm labels; its binding applies
`Deny` + `Audit`.

**Adaptation.** Upstream sibling project gohookbridge denies *all* Secret
creates by its server account except the bootstrap one. That is impossible here:
the same supervisor ServiceAccount must create per-org engine-token Secrets and
per-run env Secrets in the release namespace. So the broad
`secrets` create/update/patch/delete rule stays (it is pre-existing and
required), and a name-scoped `get`/`update`/`patch` rule documents the
Raft-owned Secret.

**Residual risk.** Because the broad create remains, deleting, bypassing, or
explicitly disabling the policy reopens arbitrary Secret creation in the release
namespace by that account. The guard's value is origin + namespace/label
enforcement with `Deny`+`Audit` on the bootstrap Secret, not a namespace-wide
Secret lockdown. `secretCreateGuard.enabled=false` renders a `NOTES.txt`
warning and is non-production only; the chart fails closed when the
`admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy` API is not declared
(every offline `helm template` in CI passes `--api-versions`).

## Consequences

- Production-hardening follow-ups (verified handoff, forward retries, liveness
  watchdog, quorum guard) are recorded in
  [ADR-072](ADR-072-raft-production-hardening.md); they work on the pinned
  `v1.1.2` and need no dependency bump.
- Every cluster running the StatefulSet lifecycle must run a Kubernetes release
  with `ValidatingAdmissionPolicy` v1 (or explicitly opt out, non-production).
- Reaping behaviour changes: dead servers that were reaped solely by contact age
  are now additionally gated on the desired peer set and on a ≥2× grace
  threshold. `cleanup_dead_servers: false` restores the old conservative
  behaviour for embedders that need it.
- Diagnostics and metrics grow: `GET /api/v1/status` `.raft` now carries
  `committed_available`, `committed_configuration_index` and
  `reap_after_seconds`, and Prometheus gains
  `dagger_kubernetes_raft_committed_configuration_available`,
  `..._committed_configuration_scan_errors_total`,
  `..._desired_reaper_threshold_seconds`,
  `..._desired_reaper_skipped_total{reason}`,
  `..._desired_reaper_removals_total`, `..._removal_catchup_sent_total` and
  `..._removal_target_not_caught_up_total`.
- Rollback is a chart whose binary pins `v1.0.1`; a *cluster* rollback is only
  safe from a settled single-key keyring, never mid-rotation.

## References

- Upstream: `github.com/disaster37/go-raft` `v1.1.2` (`node_configuration.go`,
  `node_membership.go`, `node_shutdown.go`, `config/validate.go`,
  `observ/metrics.go`, `k8s/secret_bootstrap.go`).
- Related: [ADR-016](ADR-016-raft-multinode-tls.md), [ADR-029](ADR-029-raft-fqdn-only-discovery.md),
  [ADR-065](ADR-065-raft-statefulset-lifecycle-rollout.md).
