# ADR-065: StatefulSet lifecycle rollout for the shared go-raft library

- **Status:** accepted (implementation; live shared-cluster rollout pending release approval)
- **Date:** 2026-12-04
- **Updated by:** [ADR-071](ADR-071-go-raft-v1-1-2-lifecycle-integration.md) (go-raft
  v1.1.2 pin) and [ADR-072](ADR-072-raft-production-hardening.md) (verified
  handoff, forward retries, `/livez` watchdog, quorum guard/PDB, topology
  spread, admission break-glass)

## Context

The supervisor runs its metadata in a Hashicorp Raft cluster provided by
`github.com/disaster37/go-raft`, deployed as a Kubernetes StatefulSet. The
previous wiring had four lifecycle defects:

1. every `SIGINT`/`SIGTERM` called `LeaveCluster`, so ordinary restarts shrank
   the voter set;
2. membership was derived from the rendered ConfigMap/static replica count, so
   replicas-only StatefulSet changes were invisible to surviving pods;
3. a downstream 30-second loop wrote the Raft CA Secret independently of the
   replicated keyring, racing the three-phase rotation publisher; and
4. `preStop` slept for two seconds and the kubelet/application termination
   grace values could diverge.

The upstream library now owns live desired peers, bounded drain, versioned
keyring storage, tombstones, generation fencing, and membership-aware
readiness. Downstream must wire those contracts, not reimplement them.

## Decision

- Pin `github.com/disaster37/go-raft` with no `replace`: `v1.0.1` originally
  (the plan's `v1.1.0` tag did not exist), superseded by **`v1.1.2`** — see
  [ADR-071](ADR-071-go-raft-v1-1-2-lifecycle-integration.md), which also records
  the mandatory-TLS rule, the 10s drain reserve, the `desired_peer_reap_after`
  contract, and the bootstrap-Secret admission guard.
- Construct exactly one `SecretBootstrapProvider` per node and reuse it for
  `pki.BootstrapProvider`, `keyring.Store`, `keyring.RotationPublisher`,
  bootstrap claims, and generation fencing. It is the only writer of the Raft
  keyring Secret.
- Pass a live `k8s.DesiredPeerResolver` built from the same clientset,
  StatefulSet name, headless Service, namespace, cluster domain, and Raft port
  as `NodeOptions.DesiredPeers`. The static resolver remains the non-K8s
  fallback. Kubernetes API errors return errors, never zero replicas.
- On termination, call `DrainForShutdown` with a context shorter than
  `raft.termination_grace_period` (**10s** reserved for HTTP/process cleanup as
  of ADR-071; the chart requires grace ≥ 15s). Never call `LeaveCluster` from
  the signal path and never transfer leadership before a scale-down
  self-removal.
- Default new installations to `pki_mode: self-signed`; keep `shared-ca` for
  upgrades and for explicit manual-PEM deployments. Manual PEM mode disables
  in-band rotation.
- Render every advertised Raft field semantically in the chart. `preStop`
  waits `supervisor.preStopDelaySeconds` (default `5s`, added by ADR-072 to
  keep kube-proxy/ingress from routing to a terminating pod) and then sends
  only `SIGTERM`. Keep `Parallel` bootstrap, ordered `RollingUpdate`,
  headless `publishNotReadyAddresses: true`, per-pod RWO PVCs, and no HPA.
- Expose read-only lifecycle diagnostics through the authenticated
  `GET /api/v1/status` response and project lifecycle health into Prometheus.

## Consequences

- Ordinary restarts and crash recreation no longer change membership; only a
  live desired-replica reduction removes voters.
- A scale-down returns only after a committed removal and tombstone, or a
  bounded timeout that performs no second membership operation.
- Existing clusters must opt into `shared-ca` for the first upgraded rollout;
  migration to self-signed happens through a controlled rotation, never by
  rolling back mid-rotation.
- Scale-to-zero, quorum loss, arbitrary simultaneous deletion, and HPA-driven
  scaling remain explicit recovery operations, not supported lifecycle paths.

## Validation

Unit tests cover configuration pass-through and validation, live desired
peers, API-failure no-shrink, provider interface identity, drain restart and
scale-down timeout, single-writer Secret behavior, and chart semantics. The
real-kind E2E matrix (`tests/e2e`) was executed end-to-end on the pinned CI
toolchain (kind v0.26.0, kubectl v1.31.0, Helm v3.16.2, real supervisor
image, real chart, persistence + RBAC + headless DNS + probes + preStop):
E2E-1 fresh install, E2E-2 rolling restart, E2E-3 empty follower/ordinal-0 PVC
replacement, E2E-4 replicas-only 1→3→5→1→3 with retained PVCs, E2E-5 rotation
and keyring convergence, and E2E-6 SharedCA mode all pass; the job is a
required GitHub Actions merge gate. E2E-7 (v1.0.0 upgrade fixture) and the
live shared-cluster rollout remain gated on the release-approval step in
`.opencode/plans/complete-raft-statefulset-rollout.md` §5: the upgrade fixture
requires the tagged previous chart (`E2E_PREVIOUS_CHART_DIR`), and the
remaining forced-leadership/SIGKILL/phase-timed restart scenarios and the
shared-cluster GitOps rollout run under that approval. They are recorded as
pending in the implementation PR.
