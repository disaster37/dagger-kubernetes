# Upgrade guide — from `0.0.10` to `0.1.0`

> **Audience:** operators of a self-hosted **dagger-kubernetes** deployment running release `0.0.10`.
> **Scope:** everything that changed since `0.0.10`, with a focus on the Helm chart and the supervisor's persistent storage; the compatibility verdict; the Helm values to update; and two upgrade paths — **in place** (preserves data) and **clean recreation** (fresh start).
>
> This guide covers the **`0.1.0`** release.

## TL;DR

- **The upgrade is supported in place.** The supervisor's Raft data (users, groups, projects, tokens, trace metadata) and PVC layout are preserved; no migration script is required. Legacy rows are normalized into a bootstrap organization automatically on first boot.
- **But this is a large release with breaking changes outside the storage layer** (org-scoped API routes, renamed Service ports, renamed engine fleets) and one operational hazard (Raft TLS keyring rotation during rollout). See §5.
- **If you can afford a fresh start** — dev/test environments, or a cluster with an unhealthy Raft state — the **clean recreation** path (§8) is simpler and more predictable.
- **Values you must review:** `supervisor.config.version.allowlist` (add `"1.0"`), `dataIngress.passthroughVia` (F5 NGINX), plus the new opt-in keys. Full table in §6.

## 1. Compatibility verdict

| Area | Verdict |
|---|---|
| Supervisor Raft data | ✅ Compatible in place — snapshots are additive, no migration |
| Supervisor PVC layout | ✅ Unchanged (`/var/lib/dagger-kubernetes`: `raft.db`, `snapshots/`, `node-id`, `tls/`, `ca/`) |
| Helm values | ✅ Additive — all `0.0.10` keys still exist; a few values should be updated (§6) |
| Kubernetes Secrets / S3 data | ✅ Preserved (`<release>-minting-ca`, `<release>-raft-ca`, `<release>-jwt`, `engine-s3-auth`, `engine-image-auth`, MinIO buckets) |
| API routes | ⚠️ Breaking: unscoped `/api/v1/groups` and `/api/v1/projects` are removed → use `/api/v1/orgs/<org>/...` |
| Service port names | ⚠️ Breaking for custom manifests: `http` → `control`, `tls` → `data` |
| Engine fleets | ⚠️ Renamed (`dagger-engine-org-<16hex>-<vslug>`); old shared fleets are orphaned (disposable warm caches) |
| Rollback to `0.0.10` | ❌ Not supported once `0.1.0` has written data (new Raft command kinds/fields) |

**Recommendation**

- **Production, must keep RBAC/history:** upgrade in place (§7).
- **Dev/test, or you want a guaranteed clean state:** recreate from scratch (§8). This is also the fastest fix if the Raft cluster is unhealthy (quorum loss, repeated elections, TLS keyring split).
- **Pre-Raft (SQLite-era) releases:** recreate from scratch — there is no migration path. (Not applicable to `0.0.10`, which is already Raft-based.)

## 2. What's new since `0.0.10`

13 commits, ~427 files changed. Highlights:

**Platform**

- **Organizations as root namespace** — `Org → Group → Project`, org-scoped API (`/api/v1/orgs/<org>/...`) and UI, per-org quotas, per-org engine fleets, per-org S3 prefixes (`orgs/<orgID>/...`).
- **Dagger Cloud 1.0 parity** — Cloud GraphQL, device flow, CI OIDC, checks, workflows, artifacts, integrations.
- **Read-through remote cache** — shared S3 cache for engines ≥ `v1.0.0-beta.28` (bbolt index + per-org objects).
- **Cloud Checks** — webhook-driven check runs executed as Kubernetes Jobs.
- **Dagger-native workflows** — CD workflows with artifacts, approvals, and `needs` dependencies.
- **GitHub integration** — OAuth credential linking (device flow + redirect), webhook bridge, repo claims.
- **Gateway API exposition** — opt-in, NGINX Gateway Fabric.
- **F5 NGINX Ingress Controller support** — `TransportServer` passthrough mode.

**Engine**

- **`engine.json` config channel** replaces `engine.toml` (registry mirrors + remote cache delivered per engine version).
- **Dagger version support** — the default allowlist now includes `1.0` (Dagger `v1.0.0-beta` engines).
- The supervisor image now bundles `git` and the `dagger-kubernetes-ci` wrapper so check/workflow Jobs work out of the box (a dedicated smaller runner stage exists in the Dockerfile).

**Supervisor / Raft**

- Shared `go-raft` / `go-auth` / `go-secguard` libraries; in-band Raft TLS keyring rotation; stale-PVC generation fencing.
- Dedicated `cache-scratch` emptyDir for the rebuildable remote-cache index (the Raft PVC now holds only `raft.db` + snapshots).
- Minting CA phased rotation (replicated keyring) + public CA bundle ConfigMap for Gateway API.
- OTLP ingest hardening (`otel.maxInflightBytes`), `GOMEMLIMIT` support, `server.max_data_conns`.

## 3. Helm chart changes

**Published chart version:** `0.0.10` → `0.1.0` (the release tag; `appVersion` follows it).

### 3.1 New values (all optional; defaults are safe)

| Value | Default | Purpose |
|---|---|---|
| `gateway.*` (new section) | disabled | Gateway API exposition (NGINX Gateway Fabric). |
| `supervisor.cacheScratch.sizeLimit` | `8Gi` | Size limit of the remote-cache index emptyDir. |
| `supervisor.gomemlimit` | `""` | Optional `GOMEMLIMIT` env in a unit Go accepts — an integer with a `B`/`KiB`/`MiB`/`GiB`/`TiB` suffix (e.g. `"3GiB"`), plain bytes, or the lowercase keyword `off` (disable); `"3Gi"`/`"900Mi"` are rejected by the Go runtime and fail the chart render. |
| `supervisor.config.cache.remote.*` | disabled | Read-through remote cache. |
| `supervisor.config.checks.*` | disabled | Cloud Checks. |
| `supervisor.config.workflows.*` | disabled | Dagger-native workflows. |
| `supervisor.config.forge.*` | defaults | GitHub/GitLab/Gitea integration + webhook bridge. |
| `supervisor.config.graphql.*` | safe defaults | GraphQL hardening. |
| `supervisor.config.org.*` | `Default`, unlimited | Bootstrap org display name + quotas. |
| `supervisor.config.cli.includePrereleases` | `false` | Include beta CLI versions in `latest`. |
| `supervisor.config.otel.maxInflightBytes` | `268435456` (256 MiB) | OTLP ingest memory gate. |
| `dataIngress.passthroughVia` | `annotation` | `transportServer` for F5 NGINX Ingress Controller. |
| `dataIngress.sessionTimeout` | `24h` | Stream idle timeout (only used in `transportServer` mode). |
| `supervisor.config.fleet.isolation` | `per_org` | Fleet/cache namespace isolation. |
| `auth.oauth.groupMappings[].org` | — | Optional target org for mapped groups. |
| `supervisor.config.attribution.projectMappings[].org` | — | Optional org restriction for attribution rules. |

### 3.2 Changed defaults

- `supervisor.config.version.allowlist`: `["0.19","0.20","0.21"]` → `["0.19","0.20","0.21","1.0"]`.

### 3.3 Template-level changes that can affect you

- **Service port names:** `http` → `control`, `tls` → `data` (control and data Services). Update any custom Ingress, NetworkPolicy, or ServiceMonitor that references the old port names.
- **Labels:** supervisor resources now carry `app.kubernetes.io/component: supervisor`; supervisor Services/PDB/ServiceMonitor no longer match image-cache mirror pods.
- **RBAC:** the supervisor Role gains `secrets: delete` and `batch/jobs` verbs (applied automatically by `helm upgrade`).
- **Ingress:** adds F5 (`nginx.org/*`) and community (`nginx.ingress.kubernetes.io/*`) annotations, including 3600 s proxy read/send timeouts.
- **New resources:** Gateway/HTTPRoute/TLSRoute/BackendTLSPolicy templates (only when `gateway.enabled`), a `TransportServer` template (only with `dataIngress.passthroughVia: transportServer`), the `<release>-minting-ca-bundle` ConfigMap, and the `<release>-github-integration-oauth` Secret (only when configured).
- **StatefulSet:** new `cache-scratch` emptyDir mount, optional `GOMEMLIMIT`, optional forge OAuth secret env. This changes the pod template → the supervisor pods roll once.

## 4. Persistent storage — what changes

### 4.1 Preserved (your data lives here)

| Item | Details |
|---|---|
| Supervisor PVC | `db-<release>-dagger-kubernetes-<ordinal>`, RWO, `supervisor.persistence.size` (default `2Gi`), `supervisor.persistence.storageClass`. |
| Raft data | `/var/lib/dagger-kubernetes`: `raft.db`, `snapshots/`, `node-id`, `generation`, `tls/`, `ca/`, `bootstrap-admin-password`. |
| Secrets | `<release>-minting-ca`, `<release>-raft-ca`, `<release>-jwt`, `engine-s3-auth`, `engine-image-auth`. |
| S3 | CLI cache and image cache (unchanged prefixes). |
| Subchart PVCs | MinIO `50Gi`, Tempo/Loki/VictoriaMetrics `20Gi`. |

### 4.2 New

- **`cache-scratch` emptyDir** at `/var/cache/dagger-kubernetes` (default `8Gi`): the rebuildable remote-cache bbolt index (`remotecache.db`). It is checkpointed to S3 (`orgs/<orgID>/<prefix>/index/checkpoint.json`) and re-imported on start — losing it is harmless.
- **Per-org tenant layout** in S3 for the new features: `orgs/<orgID>/{remote-cache,artifacts,otlp-archive}/...`.
- **Per-org engine fleets:** `dagger-engine-org-<16hex>-<vslug>` (previously `dagger-engine-<vslug>`), with per-org token Secret `dagger-engine-token-<orgID>`.
- **Minting CA keyring** (replicated in the Raft FSM) with phased rotation; public CA bundle ConfigMap `<release>-minting-ca-bundle`.

### 4.3 Rebuildable / disposable

- Remote-cache index (`cache-scratch`) — rebuilt from S3.
- Engine PVCs (`dagger-kubernetes-<engine-sts>-<ordinal>`) — warm BuildKit cache only; a fresh PVC starts cold and refills from the remote cache/registries.
- Check/workflow run Secrets and Jobs — created/deleted per run.

### 4.4 Data compatibility rules

- Snapshots are **additive**: pre-upgrade snapshots restore with the new fields empty; `org_member_since` is backfilled from the bootstrap org's `CreatedAt`.
- The org bootstrap is deterministic and idempotent: on first boot the new leader commits `kindBootstrapOrg`, which creates the bootstrap organization (`org-<16hex>`, slug `default`) and normalizes all legacy rows into it. Followers may briefly serve `503 organization bootstrap in progress` — this is expected.
- The Raft TLS CA and node leaves are reused when still valid and signed by the current CA; the new keyring is seeded from the existing bootstrap CA.
- There is **no migration from SQLite** (SQLite was removed before `0.0.10`; not applicable to `0.0.10` users).

## 5. Breaking changes & caveats

1. **API routes.** Unscoped `/api/v1/groups` and `/api/v1/projects` are removed (no aliases). Update scripts and automation to `/api/v1/orgs/<org>/groups` and `/api/v1/orgs/<org>/projects`.
2. **Service port names.** `http` → `control`, `tls` → `data`. Update custom manifests that reference the old names.
3. **Engine fleets.** New per-org naming (`dagger-engine-org-<16hex>-<vslug>`). Pre-existing shared fleets (`dagger-engine-<vslug>`) are not adopted — delete them after the upgrade (§7 note); their PVCs are disposable warm caches.
4. **`dataIngress` on F5 NGINX.** The old annotation-only TLS passthrough does not work on F5 NGINX Ingress Controller; set `dataIngress.passthroughVia: transportServer`.
5. **Rollback.** Rolling back to `0.0.10` after `0.1.0` has written data is not supported (new Raft command kinds/fields). Restore the PVC backups taken before the upgrade instead.
6. **Known hazard — Raft TLS keyring rotation during rollout.** If a CA rotation is in flight when pods restart, followers can deadlock with `x509: certificate signed by unknown authority` and lose quorum. Recovery is possible (restart the affected pods in place; temporarily add the previous CA to the `<release>-raft-ca` Secret so trust pools overlap), but for dev/test the clean recreation (§8) is faster and safer. Mitigation: upgrade during a quiet window and verify the cluster is healthy before starting.
7. **Known limitation.** `supervisor.config.raft.recoveryMode` is documented in `values.yaml` but not rendered by the chart — setting it via Helm has no effect. Use the `DAGGER_KUBERNETES_RAFT_RECOVERY_MODE` env var (or edit the ConfigMap) if you need it.

## 6. Helm values to change

Start from your captured values (`helm get values`) and apply:

| Value | In your `0.0.10` values | New value to use | Why |
|---|---|---|---|
| `supervisor.config.version.allowlist` | `["0.19","0.20","0.21"]` | `["0.19","0.20","0.21","1.0"]` | Required to provision Dagger `1.0.0-beta` engines. |
| `dataIngress.passthroughVia` | *(absent)* | `"transportServer"` on F5 NGINX; keep `"annotation"` on community ingress-nginx | The old annotation-only passthrough does not work on F5. |
| `dataIngress.sessionTimeout` | *(absent)* | `"24h"` (raise if needed) | Only used in `transportServer` mode. |
| `supervisor.config.fleet.isolation` | *(absent)* | `"per_org"` (recommended) | New default; `"shared"` is deprecated (warns, forbids a second org). |
| `supervisor.cacheScratch.sizeLimit` | *(absent)* | `"8Gi"` | Remote-cache index scratch. |
| `supervisor.gomemlimit` | *(absent)* | e.g. `"3GiB"` | Optional; set below the container memory limit. Must use a Go unit (`B`/`KiB`/`MiB`/`GiB`/`TiB`, plain bytes, or `off`). |
| `supervisor.config.cache.remote.enabled` | *(absent)* | `true` to enable | Read-through remote cache (engines ≥ `v1.0.0-beta.28`). The presign host is derived automatically from `cache.s3.endpoint` / the bundled MinIO Service; set `cache.remote.engineEndpoint` explicitly for an external S3. |
| `supervisor.config.checks.enabled` | *(absent)* | `true` to enable Cloud Checks | Job image defaults to the supervisor image (now includes git + runner). |
| `supervisor.config.workflows.enabled` | *(absent)* | `true` to enable workflows | Same runner defaults. |
| `supervisor.config.forge.github.oauth.clientId` | *(absent)* | set to enable GitHub linking | Device flow needs only `clientId`; the redirect flow also needs `clientSecret` (or `clientSecretRef`). |
| `gateway.*` | *(absent)* | enable only if you run Gateway API (NGF ≥ 2.9) | Optional exposition. |

**Also update outside Helm:**

- Custom manifests referencing Service port names `http`/`tls` → `control`/`data`.
- Automation calling `/api/v1/groups` or `/api/v1/projects` → `/api/v1/orgs/<org>/groups|projects`.

## 7. Option A — upgrade in place (preserves data)

> Prerequisites: `helm` 3.x, `kubectl`, the release namespace, and the new chart version.

```bash
# 1. Capture the live values (never upgrade without them).
helm get values <release> -n <namespace> -o yaml > values-0.0.10.yaml

# 2. (Recommended) back up each supervisor Raft PVC.
for i in 0 1 2; do
  kubectl -n <namespace> exec <release>-dagger-kubernetes-$i -- \
    tar czf - /var/lib/dagger-kubernetes > raft-pvc-$i.tgz
done

# 3. Check cluster health before upgrading: all supervisor pods Ready,
#    a stable leader, and no ongoing TLS/keyring errors.
kubectl -n <namespace> get pods -l app.kubernetes.io/name=dagger-kubernetes
kubectl -n <namespace> logs statefulset/<release>-dagger-kubernetes --tail=50 | grep -iE 'x509|leader|error' || true

# 4. Apply the value changes from §6 to values-0.0.10.yaml.

# 5. Upgrade.
helm upgrade <release> oci://ghcr.io/disaster37/charts/dagger-kubernetes \
  --version 0.1.0 -f values-0.0.10.yaml -n <namespace>

# 6. Watch the rollout (pods restart one by one; leader election can take ~60–120 s).
kubectl -n <namespace> rollout status statefulset/<release>-dagger-kubernetes --timeout=600s
```

Notes:

- The first boot after the upgrade runs the org bootstrap; followers may briefly serve `503 organization bootstrap in progress` — this is expected.
- The StatefulSet name is `<release>-dagger-kubernetes` unless you set `fullnameOverride`; adjust the commands if you overrode it.
- After the upgrade, delete the orphaned legacy engine fleets (they are not adopted by the new per-org naming):

  ```bash
  kubectl -n <namespace> get statefulsets | grep '^dagger-engine-'   # inspect
  kubectl -n <namespace> delete statefulset <old-engine-sts>         # warm caches are disposable
  ```

  Deleting an engine StatefulSet deletes its PVCs (`WhenDeleted: Delete`); the idle-version GC also reclaims them over time.

## 8. Option B — recreate from scratch (recommended for dev/test)

Use this when you do not need to preserve RBAC/history, when the Raft cluster is unhealthy, or when you want the new layout from day one.

```bash
# 1. Capture the values, then build a fresh values file with the §6 changes.
helm get values <release> -n <namespace> -o yaml > values-0.0.10.yaml

# 2. Uninstall the release.
helm uninstall <release> -n <namespace>

# 3. Delete the leftover PVCs (helm does NOT delete them).
kubectl -n <namespace> delete pvc -l app.kubernetes.io/instance=<release>

#    ...or remove the whole namespace for a guaranteed clean slate
#    (this also deletes the MinIO/S3 data and the CA Secrets):
kubectl delete namespace <namespace>
kubectl create namespace <namespace>

# 4. Install the new version.
helm install <release> oci://ghcr.io/disaster37/charts/dagger-kubernetes \
  --version 0.1.0 -f values-new.yaml -n <namespace>
```

**What you lose:** all users/groups/projects/tokens, trace metadata, orgs, quotas, integrations, and — if you delete the namespace — the S3 cache and the CA secrets. The bootstrap admin is re-provisioned on first boot: set `auth.bootstrapAdmin.password` or read the generated password from the pod logs.

## 9. Verify the upgrade

```bash
# Pods Ready (3/3 for a default install).
kubectl -n <namespace> get pods -l app.kubernetes.io/name=dagger-kubernetes

# Probes via a pod port-forward (the control plane serves HTTPS).
kubectl -n <namespace> port-forward pod/<release>-dagger-kubernetes-0 8080:8080 &
curl -sk https://localhost:8080/healthz   # expect 200
curl -sk https://localhost:8080/readyz    # expect 200

# Authed API smoke (mint a token from the UI first).
curl -sk https://localhost:8080/api/v1/status -H "Authorization: Bearer $TOKEN"
curl -sk https://localhost:8080/api/v1/fleet  -H "Authorization: Bearer $TOKEN"
```

Human checks:

- Log in to the UI; the org switcher shows the bootstrap organization.
- Create and delete a group under the organization (write path).
- Run a pipeline with a supported engine version; confirm the trace appears.

## 10. Enable the new features (recipes)

**Read-through remote cache** (engines ≥ `v1.0.0-beta.28`):

```yaml
supervisor:
  config:
    cache:
      remote:
        enabled: true
        # engineEndpoint: host engines dial for presigned URLs. Empty derives it
        # from cache.s3.endpoint, or the bundled MinIO Service when minio is on.
        # engineEndpoint: "<release>-minio.<namespace>.svc:9000"
        # bucket: defaults to cache.s3.bucket
```

Verify: `GET /api/v1/remote-cache` on the leader shows `enabled: true`; MinIO receives objects under `orgs/<orgID>/remote-cache/`.

**Cloud Checks:**

```yaml
supervisor:
  config:
    checks:
      enabled: true
      # namespace: defaults to the release namespace
      # jobImage: defaults to the supervisor image (includes git + runner)
```

Register a forge source (GitHub/GitLab/Gitea) and push to the repository.

**Workflows:** `supervisor.config.workflows.enabled: true` (same runner defaults).

**GitHub integration (device flow):**

```yaml
supervisor:
  config:
    forge:
      github:
        oauth:
          enabled: false          # keep false for device-flow-only
          clientId: "<OAuth App client id>"
          deviceFlowEnabled: true
```

For the redirect flow, also set `enabled: true` and `clientSecret` (or `clientSecretRef`).

**Gateway API exposition:** set `gateway.enabled: true` (requires Gateway API CRDs and NGF ≥ 2.9), then disable the Ingress exposition (`ingress.enabled: false`, and `dataIngress.enabled: false`, `imageCache.registryIngress.enabled: false`, `dex.ingress.enabled: false` if used). See the chart README.

**F5 data-plane passthrough:**

```yaml
dataIngress:
  enabled: true
  host: data.example.com
  passthroughVia: transportServer
  sessionTimeout: "24h"
```

## 11. Troubleshooting & known issues

- **`x509: certificate signed by unknown authority` / no Raft quorum after the rollout.** The Raft TLS keyring can split if a CA rotation was in flight when pods restarted. Recovery: restart the affected pods in place (`kubectl exec ... -- kill -TERM 1`), and if needed temporarily add the previous CA to the `<release>-raft-ca` Secret so trust pools overlap. If the cluster cannot recover, use Option B — it is faster and safer for dev/test.
- **`supervisor.config.raft.recoveryMode` has no effect.** The key is not a Helm value (it was removed from `values.yaml` because the chart never rendered it); set `DAGGER_KUBERNETES_RAFT_RECOVERY_MODE=true`, or in rare cases edit the ConfigMap, if you need it.
- **Old engine fleets keep running.** They are not adopted by the new per-org naming; delete them (§7 note) or let the idle-version GC reclaim them.
- **Remote cache does not connect.** Check: engine ≥ `v1.0.0-beta.28`; the rendered `cache.remote.s3_engine_endpoint` equals the S3 host engines dial (override with `cache.remote.engineEndpoint`); the ingress allows WebSocket upgrades to `/v1/engine` (on NGINX Inc add `nginx.org/websocket-services: <release>-dagger-kubernetes-control`).
- **Follower `/api/v1/remote-cache` shows 0 entries.** Stats are per-pod (local index); query the leader or S3 for totals.
- **Rollback.** Rolling back to `0.0.10` after `0.1.0` has written data is not supported. Restore the PVC backups taken in §7 step 2, or recreate.
