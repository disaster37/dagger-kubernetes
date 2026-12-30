# ADR-084: Automatic `shared-ca` → `self-signed` transport PKI migration (legacy CA injected as a trust-only anchor)

- **Status:** Accepted
- **Date:** 2026-12-29
- **Builds on:** ADR-016 (multi-node Raft TLS), ADR-050 (in-band phased CA/leaf rotation), ADR-065 (StatefulSet lifecycle rollout), ADR-071 (go-raft v1.1.2 lifecycle integration)
- **Related:** ADR-072 (Raft production hardening)

## Context

`raft.tls.pki_mode` selects how the Raft **transport** keyring is built:

| Mode | Keyring material | Verification |
|---|---|---|
| `shared-ca` | one goca CA per active key; each pod derives a per-pod FQDN leaf | chain to `CAPool` + hostname check |
| `self-signed` | each replicated key **is** the presented cert | exact certificate pin (`SelfSignedCerts`) |

New installations default to `self-signed`; installations that were created on
an earlier release are on `shared-ca`. Flipping the Helm value alone used to be
an incomplete operation:

- the newly rolled pods run with `PKIModeSelfSigned` while the replicated
  keyring (FSM `SysKindSetKeyring` entries, every FSM snapshot header, and the
  `<release>-raft-ca` Secret) still held the shared-ca key, so the mixed-mode
  trust view kept serving shared-ca leaves;
- the upstream `keyring.PhasedRotator` only stages a new key when
  `rotation_period` elapses (default 24h), so the transition was neither
  immediate nor explicit;
- nothing injected the legacy CA as a trust anchor, so an operator had to
  sequence the switch by hand (keep `shared-ca` for the first rollout, then
  rotate).

ADR-071 explicitly forbids this repository from reimplementing the phases
(`STAGED` → `ACTIVE_DUAL` → prune), the installation gates, the recovery-source
selection, or Secret publication. It also records that importing an **external**
external legacy CA (`ImportGeneratedBootstrap`, `AdditionalTrustAnchorPEM`) is runbook-only.

## Decision

Add one downstream component: a leader-only, idempotent
`repository.PKIModeMigrator` whose **only write** is the CA injection.

### Trigger

The Helm parameter change itself. `PKIModeMigrator` runs only when

- `raft.tls.pki_mode == self-signed` (the chart default),
- `raft.tls.keyring_rotation_enabled == true`,
- no manual PEM path is configured (`raft.tls.ca_cert`/`cert`/`key` empty — external
  tooling owns that identity and in-band rotation is disabled there),
- a Kubernetes clientset and `raft.tls.ca_secret` are configured (the Secret is
  the recovery bundle the upstream rotator publishes to).

No new Helm value and no new config key exist. When the conditions do not hold
the supervisor logs one warning and keeps serving the existing keyring.

### The single write

Every decision is derived from the replicated keyring, read from the local FSM:

1. no keyring yet → nothing to do (the upstream rotator seeds `Term=1`);
2. no `shared-ca` key → migration complete (logged once);
3. anything other than a **stable single** shared-ca key (staged / active-dual)
   → nothing to do; the upstream rotator is mid-flight and the next tick
   re-evaluates the settled shape;
4. otherwise the leader assembles and `Validate`s

   ```
   { Keys: [ trustOnlyAnchor(legacyCA, legacyActive.ID), newSelfSignedKey ],
     ActiveKeyID: legacyActive.ID, Term: current.Term + 1 }   // phase = STAGED
   ```

   and commits it through `Node.ApplyKeyring` (a Raft log entry, quorum + FSM
   replicated). The anchor is constructed with
   `keyring.NewTrustOnlyKeyFromCAPEM(active.CertPEM)` and carries
   `TrustOnly: true`, **no private key**, and `pki_mode: shared-ca`. Its
   constructor-derived ID is deliberately replaced with the legacy active key
   ID: an `ActiveKeyID` change makes the keyring manager disconnect every
   tracked transport connection, while lagging followers still need their
   existing streams to receive the dual-trust entry. The upstream rotator
   performs the real active-key swap only after its installation gate.

After that one entry the upstream `keyring.PhasedRotator` completes the
migration by itself: `STAGED` (anchor active, self-signed pending **presents**,
both trusted) → activate (`ACTIVE_DUAL`: self-signed active, anchor still
trusted) → prune (anchor dropped once every voter — absent voters included —
installed the dual-trust keyring). The settled `<release>-raft-ca` Secret then
carries only the self-signed cert + key, so the legacy CA private key leaves the
live Secret.

### Ordering guarantees

1. **CA first, in the FSM.** The injection is a Raft log entry: it is committed
   on quorum, applied on every FSM, carried in every FSM snapshot header, and
   published to the Secret by the rotator's staged publication. No pod can
   observe a self-signed-only keyring before the anchor exists in the FSM.
2. **Dual trust during the rollout.** After installation `CAPool` = {legacy CA}
   and `SelfSignedCerts` = {new key}, so `verifyPresentedCert` accepts CA-signed
   leaves (pods still presenting a per-pod leaf) **and** the pinned self-signed
   cert (pods past `STAGED`). The injection preserves the legacy `ActiveKeyID`,
   so installing `STAGED` does not disconnect replication streams; the gated
   activate commit performs the connection swap only after every voter trusts
   both keys.
3. **Prune is gated cluster-wide.** The anchor is dropped only after the
   library's exact `(term, applied_index, digest)` installation gate passes for
   every configured server, so no live peer can be left presenting a cert that
   is no longer trusted.
4. **Leader/follower and restarts.** The migrator is leader-only and idempotent;
   a new leader resumes from the durable FSM keyring. Pods converge through the
   preloaded keyring (Secret/cache `SelectNewest`), FSM replay/snapshot, and the
   keyring refresh loop for which the FSM is the authority.
5. **Failure recovery.** Not leader, apply timeout, invalid/expired legacy CA,
   or unsealable key generation → warn and retry on the next tick; the previous
   keyring keeps serving, so a failed migration never breaks trust. Quorum loss
   pauses the migration (applies need quorum, gates block prune).
6. **Rollback.** `self-signed` → `shared-ca` is equally safe through normal
   phased rotation, and a chart/binary rollback mid-migration still interoperates
   because every key carries its own `pki_mode`, keeping the mixed keyring valid.

### Diagnostics

`GET /api/v1/status` `raft.key_modes` lists the mode of every replicated key in
keyring order, suffixed `+trust-only` for the keyless anchor, so migration
progress (`["shared-ca+trust-only","self-signed"]` → `["self-signed"]`) is
observable without exposing key material.

## Failure table

| Condition | Behaviour |
|---|---|
| `pki_mode` not `self-signed` | Migrator does nothing (no-op). |
| No rotation / manual PEM / no clientset / no CA Secret | Warning at startup; existing keyring keeps serving; no migration until the configuration allows it. |
| No keyring yet | Wait for the upstream seed. |
| Keyring mid-rotation (2 keys) | No-op this tick; upstream rotator owns the phase. |
| Legacy CA expired or not a CA | Warning; migration deferred until the upstream rotator rotates the CA. |
| Lost leadership between read and apply | Silent; the new leader resumes from the same replicated state. |
| Apply timeout / quorum loss | Warning + retry next tick; trust unchanged. |
| Key generation / sealing failure | Error + retry next tick; nothing is committed. |

## Explicitly not automatic

- **Manual PEM identity** (`raft.tls.ca_cert`/`cert`/`key`): external tooling
  owns it; the migrator refuses to run and logs why.
- **`raft.tls.keyring_rotation_enabled=false`**: the phases are the upstream
  rotator's; the supervisor warns and keeps serving the existing keyring.
- **External / legacy CA import** (`ImportGeneratedBootstrap`,
  `AdditionalTrustAnchorPEM`): still runbook-only (ADR-071). This feature is
  scoped to the `shared-ca` → `self-signed` direction and to the CA already
  replicated in the cluster's own keyring.
- **Historical key material**: the legacy CA private key remains in already
  committed Raft log entries and snapshots until compaction; the migration
  removes it from the *current* keyring and the settled Secret, not from history.
- **The Minting CA keyring** (`minting_tls_keyring`, `internal/repository/minting_rotator.go`)
  is a different CA (engine/data-plane client certs) and is untouched.

## Consequences

- **Positive**: a `shared-ca` cluster switches to `self-signed` with a Helm
  parameter change only — zero downtime, immediate (no waiting for
  `rotation_period`), explicit (CA injected first, keyless), observable via
  diagnostics, and reversible.
- **Negative**: one more leader-only goroutine and one new Raft log entry per
  migration; the code depends on the upstream trust-only keyring format
  (`KeyringFormatVersionTrustOnly`), which older library versions fail closed on
  (digest version bump) — that is intentional.
- **Neutral**: this repository still adds no rotator wrapper, no second
  `<release>-raft-ca` writer, and no phase logic of its own.

## Testing

- Unit (stdlib table-driven, 100% of the new file): nil keyring, settled
  self-signed, stable shared-ca (single apply with the exact anchor + pending
  key shape, `Term+1`, keyless anchor preserving the legacy `ActiveKeyID`),
  2-key keyring, lone
  trust-only key, expired CA, non-leader, read error, `ErrNotLeader` (silent),
  other apply errors, unsealable key generation, loop start/stop.
- Cluster (real TLS): `TestPKIModeMigrationInjectsLegacyCAAnchor` runs on a
  single-node cluster with rotation off so the `STAGED` assertion (active
  keyless anchor, pending self-signed key that presents, replication and
  diagnostics keep working, re-run is a no-op) is deterministic; the
  three-node `TestPKIModeMigrationSettlesViaUpstreamRotator` proves `STAGED`
  `ActiveKeyID` preservation, the cross-mode dials, and that the upstream
  rotator settles every store on one identical self-signed keyring (equal
  `CanonicalDigest`).
- Helm: the rendered `pki_mode` follows the value and changes `checksum/config`
  (so the StatefulSet rolls); the Dagger template matrix asserts the rendered
  value.
- E2E (kind): install `pkiMode=shared-ca`, then upgrade with the chart default
  only, and assert `key_count=1`, `rotation_phase=stable`,
  `key_modes=["self-signed"]`, keyring convergence on every pod, no persistent
  `bad certificate` / `unknown authority` logs, and one further automatic
  self-signed rotation.
