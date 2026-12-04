# ADR-065: StatefulSet lifecycle rollout for the shared go-raft library

- **Status:** accepted (implementation; live shared-cluster rollout pending release approval)
- **Date:** 2026-12-04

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

- Pin `github.com/disaster37/go-raft v1.0.1` (the released lifecycle
  candidate; the plan's `v1.1.0` tag does not exist) with no `replace`.
- Construct exactly one `SecretBootstrapProvider` per node and reuse it for
  `pki.BootstrapProvider`, `keyring.Store`, `keyring.RotationPublisher`,
  bootstrap claims, and generation fencing. It is the only writer of the Raft
  keyring Secret.
- Pass a live `k8s.DesiredPeerResolver` built from the same clientset,
  StatefulSet name, headless Service, namespace, cluster domain, and Raft port
  as `NodeOptions.DesiredPeers`. The static resolver remains the non-K8s
  fallback. Kubernetes API errors return errors, never zero replicas.
- On termination, call `DrainForShutdown` with a context shorter than
  `raft.termination_grace_period` (≥5s reserved for HTTP cleanup). Never call
  `LeaveCluster` from the signal path and never transfer leadership before a
  scale-down self-removal.
- Default new installations to `pki_mode: self-signed`; keep `shared-ca` for
  upgrades and for explicit manual-PEM deployments. Manual PEM mode disables
  in-band rotation.
- Render every advertised Raft field semantically in the chart. `preStop` only
  sends `SIGTERM`. Keep `Parallel` bootstrap, ordered `RollingUpdate`,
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
real-kind E2E matrix (`tests/e2e`) and live shared-cluster rollout require the
release-approval step in
`.opencode/plans/complete-raft-statefulset-rollout.md` §5; they are recorded as
pending in the implementation PR.
