# dagger-kubernetes Helm Chart

Self-hosted, Dagger-Cloud-compatible platform: S3-backed cache with
warm-starting engine PVCs, auto-scaling engine fleets, live pipeline UI, and
drop-in CI integration.
<!-- version-marker -->
[^1]: Latest released version: `0.1.0`


The chart deploys the Supervisor control plane and all required infrastructure
as Helm subchart dependencies, each toggleable independently.
<!-- version-marker: Latest released version `0.1.0` -->

## Install from the GHCR OCI repository

Published images and the chart are pushed to GHCR on release tags.
This is the recommended way to install for production. The minting CA and the
Raft transport CA are **auto-bootstrapped** on first boot — no manual
certificate generation is required (see
[TLS & certificates](#tls--certificates)).

```bash
# Create a values override for your environment: the UI and data-plane URLs
# are computed automatically from the exposition (see "Exposition & URLs").
cat > my-values.yaml <<'EOF'
ingress:
  hosts:
    - supv.example.com
  tls:
    - hosts: [supv.example.com]
      secretName: my-tls-secret

dataIngress:
  enabled: true
  host: data.supv.example.com
EOF

# Install directly from GHCR (no local clone needed). The embedded TLS provider
# auto-issues the minting CA + a self-signed server cert on first boot.
helm install dagger-kubernetes oci://ghcr.io/disaster37/charts/dagger-kubernetes \
  --version 0.1.0 -f my-values.yaml \
  --namespace dagger-stack --create-namespace

# Optionally pre-seed credentials (or create API tokens from the UI):
helm upgrade dagger-kubernetes oci://ghcr.io/disaster37/charts/dagger-kubernetes \
  --version 0.1.0 -f my-values.yaml --namespace dagger-stack \
  --set auth.bootstrapAdmin.password="change-me"
```

List available versions:

```bash
helm show chart oci://ghcr.io/disaster37/charts/dagger-kubernetes | grep version
```

> For a publicly trusted server certificate (Let's Encrypt), enable `dataCert`
> or set `dataIngress.tls.secretName` — the chart auto-switches
> `supervisor.dataplane.tls.provider` and auto-wires cert paths. See [TLS &
> certificates](#tls--certificates). The minting CA is still auto-bootstrapped.

## Exposition & URLs

The chart never asks for URLs — `server.public_url` (UI + API) and
`server.data_hostname` (engine data plane) are computed from the exposition:

| Exposition | `public_url` | `data_hostname` |
|---|---|---|
| `gateway.enabled` + `gateway.control.enabled` | `https://<gateway.control.host>` with `gateway.control.tls.enabled`, `http://…` without | — |
| `gateway.enabled` + `gateway.data.enabled` | — | `<gateway.data.host>` (TLS passthrough, port 443) |
| `ingress.enabled` | `https://<host>` with `ingress.tls`, `http://<host>` without | — |
| `dataIngress.enabled` | — | `<dataIngress.host>` (TLS passthrough, port 443) |
| `service.*.type: LoadBalancer` | `https://<service.control.host>[:<port>]` | `<service.data.host>[:<port>]` |
| `service.*.type: NodePort` | `https://<service.control.host>[:<port>]` | `<service.data.host>:<service.data.nodePort>` |
| `ClusterIP` only | internal `https://<release>-control.<ns>.svc:<port>` | internal `<release>-data.<ns>.svc:<port>` |

**Precedence.** Gateway API exposition wins over Ingress when both are enabled
(useful during a migration): `public_url` follows `gateway.control` before
`ingress`, and `data_hostname` follows `gateway.data` before `dataIngress`.
`image_cache.mirrors[].external_addr` follows `gateway.registryMirror.host`
when `gateway.enabled` + `gateway.registryMirror.enabled`, else
`imageCache.registryIngress.host`. The `dataCert` `dnsNames[0]` follows
`gateway.data.host` when `gateway.enabled` + `gateway.data.enabled`, else
`dataIngress.host`.

`service.control.host` / `service.data.host` are required when the respective
Service is exposed via LoadBalancer/NodePort without an ingress (the chart
cannot know the LB hostname or the auto-assigned nodePort).

Container paths and ports are fixed (control `:8080`, data `:8443`, raft
`:8081`, the internal pod-to-pod control listener `:8082`, and the internal
pod-to-pod leader relay `:8444`, data dir
`/var/lib/dagger-kubernetes`) — only the Service ports are
configurable (`service.control.port`, `service.data.port`).

## Traefik ingress

The chart supports [Traefik](https://traefik.io) v3 as an alternative ingress
controller flavor, selected per block (ADR-081):

- `ingress.controller: "traefik"` — the control-plane Ingress carries the
  `traefik.ingress.kubernetes.io/*` router annotations instead of the NGINX
  set. The `<fullname>-control` Service automatically gets
  `service.serversscheme: "https"` (the backend is HTTPS; port 80 named
  `control` would otherwise default to http) and, by default, a
  `service.serverstransport` ref to a rendered `ServersTransport` CRD that
  trusts the `<fullname>-minting-ca-bundle` ConfigMap — without it Traefik
  verifies the backend against system roots and 502s against the minting-CA
  internal leaf. `ingress.traefik.serversTransport.insecureSkipVerify: true`
  is an explicit opt-in (NOTES.txt warning).
- `dataIngress.passthroughVia: "ingressRouteTCP"` — the data-plane mTLS
  passthrough renders as a `traefik.io/v1alpha1` `IngressRouteTCP` with
  `tls.passthrough: true` and an exact ``HostSNI(`<dataIngress.host>)`` match
  (Traefik's standard-Ingress provider has no passthrough annotation). The
  host must differ from every HTTP host and must not be a wildcard: Traefik
  evaluates TCP routers before HTTP routers on the same entrypoint, so a
  colliding or wildcard SNI would hijack control-plane traffic (the chart fails
  the render on a collision or on `*`/backticks in the host).
- `imageCache.registryIngress.controller: "traefik"` — the mirror Ingress
  carries the Traefik router annotations and only the targeted mirror Service
  gets `service.serversscheme` (`https` when `imageCache.tls.enabled`).

Prerequisites and version minimums (verified against the Traefik source):

| Feature | Requires |
|---|---|
| Any Traefik mode | Traefik v3, `kubernetesIngress` + `kubernetesCRD` providers, `traefik.io/v1alpha1` CRDs installed |
| `ServersTransport` `rootCAs` refs (default on for control) | Traefik **>= v3.4** (v3.3 and earlier only support the deprecated Secret-only `rootCAsSecrets`; the unknown field is silently pruned) |
| `IngressRouteTCP` `ingressClassName` | Traefik **>= v3.7** (older versions silently prune the field) |
| Per-router `router.respondingtimeouts.*` annotations | Traefik **>= v3.8** — opt-in via `ingress.traefik.routerTimeouts: true` (default false): on v3.4–v3.7 the unknown annotation makes the provider **skip the entire Ingress** |

Timeouts: Traefik has no per-Ingress idle timeout — the entrypoint
`transport.respondingTimeouts.idleTimeout` (static config, default 180s) must
be raised (or set to `0s`) controller-wide for long-lived `/v1/engine`
WebSockets; the entrypoint `readTimeout` (default 60s) bounds large OTLP
batches unless `ingress.traefik.routerTimeouts` is enabled (then
`ingress.traefik.readTimeout`/`writeTimeout` apply per router; keep
`writeTimeout: "0s"` so SSE/live streams are never cut — a finite writeTimeout
is a total cap). `ingress.proxyBodySize` is inert in Traefik mode (Traefik
streams bodies; the supervisor's `otel.ingestMaxBodySize` remains the cap).
Duration values accept Go units (`ns|us|µs|ms|s|m|h`) or the literal `"0"`
(no timeout) — `d`/`w` and unitless values fail the render because Traefik
rejects them. Middleware/ServersTransport refs use the
`<ns>-<name>@kubernetescrd` format (`<ns>_<name>@kubernetescrd` when the CRD
provider's `safeNaming` is enabled). If `networkPolicy.controlFrom`/
`dataFrom` are tightened, add the Traefik controller's namespace/pod selector.
In `ingressRouteTCP` mode no data Ingress renders, so cert-manager renewal for
the data host needs `dataCert.enabled: true` with a solver independent of the
chart's data Ingress (e.g. DNS-01) — same caveat as `transportServer` mode.

```yaml
# generic example — no environment-specific values
ingress:
  className: traefik
  controller: traefik
  hosts:
    - host: supv.example.com
      paths:
        - path: /
          pathType: Prefix
  tls:
    - hosts: [supv.example.com]
      secretName: supv-tls

dataIngress:
  enabled: true
  host: data.supv.example.com
  className: traefik
  passthroughVia: ingressRouteTCP

dataCert:
  enabled: true
  issuerName: letsencrypt-prod
  issuerKind: ClusterIssuer
```

## Required tools (chart dependencies)

| Dependency | Chart | Default | Purpose |
|---|---|---|---|
| OpenTelemetry Collector | `opentelemetry-collector` ([repo](https://open-telemetry.github.io/opentelemetry-helm-charts)) | enabled | OTLP ingest from Dagger CLI & supervisor; fans out to Tempo / Loki / VictoriaMetrics |
| MinIO | `minio` ([charts.min.io](https://charts.min.io/)) | enabled | S3-compatible object store backing the local image cache and the CLI cache; creates the `dagger-cache` and `image-cache` buckets on install |
| Grafana Tempo | `tempo` ([grafana](https://grafana.github.io/helm-charts)) | enabled | Distributed tracing backend, stores OTLP traces |
| Grafana Loki | `loki` ([grafana](https://grafana.github.io/helm-charts)) | enabled | Log aggregation backend, stores OTLP logs |
| VictoriaMetrics | `victoria-metrics-single` ([victoriametrics](https://victoriametrics.github.io/helm-charts/)) | enabled | PromQL-compatible metrics backend |
| Grafana | `grafana` ([grafana](https://grafana.github.io/helm-charts)) | enabled | Unified dashboards with auto-provisioned datasources |
| Dex (OIDC IdP) | `dex` ([charts.dexidp.io](https://charts.dexidp.io)) | disabled | Optional OIDC identity provider for the test environment (ADR-042); pair with `openldap` — the Dex `local`/passwordDB connector has no groups |
| OpenLDAP | `openldap` ([jp-gouin](https://jp-gouin.github.io/helm-openldap/)) | disabled | Optional LDAP backend for the Dex connector (groups + refresh tokens); community chart, archived upstream (read-only since 2026-01-31), pinned 2.0.4 — bitnami/openldap was removed from the bitnami repo |

Dex and OpenLDAP ship **disabled** by default (they exist for the OIDC test
environment); enable both together with `dex.enabled: true` +
`openldap.enabled: true` (see ADR-042 and the Dex recipe in `docs/README.md`).

Disable any tool (and point the supervisor elsewhere) via its own `enabled`
flag:

```yaml
opentelemetry-collector:
  enabled: false
minio:
  enabled: false
tempo:
  enabled: false
loki:
  enabled: false
victoria:
  enabled: false
grafana:
  enabled: false

supervisor:
  config:
    telemetry:
      collectorUrl: "http://my-collector.telemetry.svc:4318"
      tempoUrl: "http://my-tempo.telemetry.svc:3200"
      lokiUrl: "http://my-loki.telemetry.svc:3100"
      victoriaUrl: "http://my-victoria.telemetry.svc:8428"
    cache:
      sync:
        s3Endpoint: "my-minio.cache.svc:9000"
```

In-cluster endpoints must use the `<service>.<namespace>.svc` form (never bare
service names or `.svc.<cluster-domain>` FQDNs) so a single `.svc` entry in
`NO_PROXY` covers every in-cluster component when `HTTP_PROXY` is set (see
`CONTRIBUTING.md`).

## Install from source (local development)

Use this approach when customizing the chart or developing locally:

```bash
# 0. Clone the repository
git clone https://github.com/disaster37/dagger-kubernetes.git
cd dagger-kubernetes

# 1. Fetch dependencies (downloads subcharts to charts/)
helm dependency build deploy/helm/dagger-kubernetes

# 2. Copy and edit the values file
cp deploy/helm/dagger-kubernetes/values.yaml my-values.yaml
#   ... set ingress.hosts to your domain (URLs are computed automatically) ...
#   ... (grafana.adminPassword is auto-generated by default; set it only with a rotation workflow) ...

# 3. Install. No certificate generation needed: the minting CA + Raft CA are
#    auto-bootstrapped and the embedded provider issues the server cert.
helm install dagger-kubernetes deploy/helm/dagger-kubernetes \
  -f my-values.yaml \
  --namespace dagger-stack --create-namespace \
  --set auth.bootstrapAdmin.password="change-me"
```

## TLS & certificates

There are three certificate authorities/keypairs in play, and **none of them
require manual generation** in a standard Helm install:

| Certificate | Auto-bootstrapped | Notes |
|---|---|---|
| **Minting CA** (`<release>-minting-ca`) | Yes | Signer of short-lived engine client certs. Ordinal 0 generates a goca CA on first boot and writes it to the Secret; other pods poll it. Its **public** trust bundle is mirrored into the `<release>-minting-ca-bundle` ConfigMap (`ca.minting_ca_configmap`, key `ca.crt`, certificates only) for Gateway API `BackendTLSPolicy`. Set `supervisor.dataplane.tls.caCrt`/`caKey` only to bring an existing CA. |
| **Raft transport CA** (`<release>-raft-ca`) | Yes | Internal mTLS for the Raft transport. Same bootstrap pattern (see [Raft](#raft-distributed-store)). |
| **Server certificate** (control + data plane) | `embedded` (default) | Issued by the minting CA, self-signed. SANs cover the data host, cache vhost, pod names, and each pod's own exact FQDN SANs automatically (the leader-forward hop needs them — ADR-041). The minting CA additionally issues a dedicated leaf for the internal-only control listener (port 8082) in every provider mode. |

### TLS providers

`supervisor.dataplane.tls.provider` selects where the server certificate comes
from. The minting CA is auto-bootstrapped for **every** provider. The Helm chart
auto-switches this value when you enable `dataCert.enabled` (→ `"cert-manager"`)
or set a data TLS secret — `dataIngress.tls.secretName` or
`gateway.data.tls.secretName` (→ `"external"`) — so you rarely need to set it
manually.

- **`embedded` (default)** — the minting CA issues a self-signed server
  certificate. Zero config; no public trust, but mTLS authentication is
  unaffected.
- **`cert-manager`** — cert-manager issues a publicly trusted certificate
  (e.g. Let's Encrypt). Requires cert-manager installed + a `ClusterIssuer`.
  Enable `dataCert` (chart-rendered `Certificate`). The chart auto-wires
  `certPath`/`keyPath` to the mounted Secret
  (`/etc/dagger-kubernetes/data-tls/tls.crt` + `.key`).
- **`external`** — bring your own PEM files via
  `supervisor.dataplane.tls.certPath`/`keyPath` (paths inside the supervisor
  container), or provide `crt`/`key` values that the chart renders into the
  `<fullname>-tls` Secret and mounts at `/etc/dagger-kubernetes/tls`. When
  `dataIngress.tls.secretName` (or `gateway.data.tls.secretName` with Gateway
  API exposition) is set, the chart auto-switches to `"external"` and
  auto-wires paths to the mounted secret.

> **`dataIngress.passthroughVia: transportServer` (F5 NGINX Ingress
> Controller).** In this mode the chart renders a `TransportServer`
> (`k8s.nginx.org/v1`) instead of a data-plane `Ingress`, so the
> `dataIngress.annotations` cert-manager annotations are inert (no Ingress
> exists for the data host). Set `dataCert.enabled: true` with
> `dataIngress.tls.secretName` empty so cert-manager still renews the
> data-plane certificate.

**Leader-forward hop trust (ADR-041).** A follower forwards leader-pinned
requests to the leader's pod FQDN over HTTPS with **full certificate
verification** — no `InsecureSkipVerify`. The hop targets an **internal-only
control listener** (`server.control_addr` port + 2 = **8082**, pod-to-pod only
— no Service, no ingress) that serves a dedicated leaf minted by the shared
goca minting CA (`<release>-minting-ca`) carrying each pod's **own exact** FQDN
SANs (`<pod>.<release>-headless.<ns>.svc.<clusterDomain>` and the `.svc` form).
This works identically in **every** provider (`embedded`, `cert-manager`,
`external`): the public server certificate is never presented on the internal
listener and cert-manager remains public-facing only. **No operator action is
required** — no wildcard SAN, no DNS-01 solver. Followers verify with the
minting-CA pool unconditionally. A cached `server-internal.crt`/`.key` whose
SANs no longer match (e.g. a `clusterDomain` change) is re-issued in place
under the same CA on the next boot.

### cert-manager example

```bash
# 1. Create a ClusterIssuer once (cluster-wide)
kubectl apply -f - <<'EOF'
apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata:
  name: letsencrypt-prod
spec:
  acme:
    server: https://acme-v02.api.letsencrypt.org/directory
    email: you@example.com
    privateKeySecretRef:
      name: letsencrypt-prod-key
    solvers:
      - http01:
          ingress:
            class: nginx
EOF

# 2. Install with dataCert enabled — the chart auto-switches provider to "cert-manager"
helm install dagger-kubernetes oci://ghcr.io/disaster37/charts/dagger-kubernetes \
  --version 0.1.0 -f my-values.yaml --namespace dagger-stack \
  --set dataCert.enabled=true \
  --set dataCert.issuerName=letsencrypt-prod \
  --set dataIngress.enabled=true \
  --set dataIngress.host=data.your-domain.com
```

### Gateway API (NGINX Gateway Fabric)

Instead of `Ingress` / `TransportServer`, the chart can expose the platform
through Kubernetes **Gateway API v1** resources (`Gateway`, `HTTPRoute`,
`TLSRoute`, `BackendTLSPolicy`) — see
[ADR-060](../../../docs/design/ADR-060-gateway-api-exposition.md). The default
target is **NGINX Gateway Fabric** (NGF ≥ 2.9, `gatewayClassName: nginx`); the
NGF-specific `gateway.nginxPolicies.*` attachments are toggleable for
portability to other Gateway API implementations.

**Cluster prerequisites (user-managed):**

1. Install the Gateway API CRDs **before** cert-manager starts, with Gateway
   support enabled. cert-manager v1.15–1.20 use `config.enableGatewayAPI: true`;
   v1.21+ use `config.gatewayAPI.enabled: true`.
2. Install NGF ≥ 2.9. To use the stream `SnippetsPolicy` (data-plane
   `proxy_timeout`), install with snippets enabled:

   ```bash
   helm install ngf oci://ghcr.io/nginx/charts/nginx-gateway-fabric \
     --namespace nginx-gateway --create-namespace \
     --set nginxGateway.snippets.enable=true
   ```
3. Point the ClusterIssuer's HTTP-01 solver at the Gateway:

   ```yaml
   solvers:
     - http01:
         gatewayHTTPRoute:
           parentRefs:
             - name: <release>
               namespace: <namespace>
               sectionName: http
   ```

**Chart configuration:**

```yaml
ingress:
  enabled: false            # switch off Ingress when moving to Gateway API only
dataIngress:
  enabled: false
imageCache:
  registryIngress:
    enabled: false
  enabled: true
  presets:
    registry.dagger.io:
      enabled: true
gateway:
  enabled: true
  annotations:
    cert-manager.io/cluster-issuer: letsencrypt-prod   # gateway-shim issues the HTTPS listener certs
  control:
    host: supv.example.com
  data:
    enabled: true
    host: data.supv.example.com
  registryMirror:
    enabled: true
    host: mirror-registry.example.com
dataCert:
  enabled: true             # issues the data-plane Certificate for gateway.data.host
```

The rendered Gateway mixes a wildcard `:80` HTTP listener (no `hostname`, so
ACME `gatewayHTTPRoute` challenges work for every host), `:443` HTTPS
`Terminate` listeners for the control / mirror / Dex hosts, and a `:443` TLS
`Passthrough` listener for the data plane. The control route carries a
`BackendTLSPolicy` that verifies the supervisor's HTTPS `:8080` listener against
the Core `ConfigMap` `<fullname>-minting-ca-bundle` (key `ca.crt`), which the
leader supervisor keeps in sync with the full public Minting CA trust bundle on
bootstrap **and** through phased rotation (dual-trust `[M0, M1]` during the
overlap). The mirror route carries one when `imageCache.tls.enabled`: for a
private mirror CA, provide a `ConfigMap` (key `ca.crt`) in the release namespace
— naming it equal to `imageCache.tls.caSecretName` works with zero extra
overrides, or set `gateway.registryMirror.backendTLS.caCertificateRef.name`
explicitly. The data plane uses an NGF `SnippetsPolicy`
(`context: stream.server`, `proxy_timeout 24h;`) so NGINX's 10m default does not
cut long idle CI sessions. An HTTP→HTTPS 301 redirect `HTTPRoute` is rendered
for every TLS-terminated host (cert-manager's `Exact` ACME challenge routes take
precedence over `PathPrefix: /`).

> **Why `ConfigMap` and not `Secret`:** `ConfigMap` (key `ca.crt`) is the only
> Core `caCertificateRefs` kind in Gateway API. NGF `2.9.1` rejects `Opaque`
> Secrets (`unsupported secret type`) and, for `kubernetes.io/tls` Secrets,
> still reads `ca.crt` (and requires valid `tls.crt` + `tls.key`, exposing the
> CA key). A `ConfigMap` is also natively multi-certificate, so phased-rotation
> bundles work without exposing private keys.

**Shared Gateway mode.** To attach the routes to an existing Gateway instead of
rendering one, set `gateway.create: false` and `gateway.parentRef.name` /
`gateway.parentRef.namespace`. Disable the NGF-specific policies on non-NGF
controllers with `gateway.nginxPolicies.enabled: false`.

> Grafana, MinIO, and the other subchart consoles are **not** exposed through
> the Gateway — reach them via `kubectl port-forward` or their own exposition.

## Production recommendations

### Storage

Every stateful component uses PVCs. Ensure your cluster has a default StorageClass
or override `storageClassName` per subchart:

```yaml
tempo:
  persistence:
    enabled: true
    size: 100Gi
    storageClassName: "fast-ssd"

loki:
  singleBinary:
    persistence:
      enabled: true
      size: 100Gi
      storageClass: "fast-ssd"

victoria:
  server:
    persistentVolume:
      enabled: true
      size: 100Gi
      storageClassName: "fast-ssd"

registry:
  persistence:
    enabled: true
    size: 200Gi
    storageClass: "fast-ssd"

supervisor:
  persistence:
    enabled: true
    storageClass: "fast-ssd"
    size: 10Gi
```

> **Note**: Supervisor persistence uses `storageClass` (rendered as Kubernetes
> `storageClassName`) under `supervisor.persistence`. Subchart persistence keys
> match each subchart's native API: `storageClassName` for Tempo and
> VictoriaMetrics; `storageClass` for MinIO and Loki. All accept an
> empty string for the cluster default.

### Resource sizing

Minimum recommended resources for a production cluster handling ~50 CI pipelines/hour:

```yaml
supervisor:
  config:
    fleet:
      maxReplicasPerVersion: 5
      maxSessionsPerReplica: 8
      engineStorageSize: "100Gi"
      engineCPULimit: "4000m"
      engineMemoryLimit: "16Gi"

opentelemetry-collector:
  resources:
    requests: { cpu: 200m, memory: 256Mi }
    limits: { cpu: 1000m, memory: 512Mi }

tempo:
  tempo:
    retention: 720h   # 30 days
    resources:
      requests: { cpu: 500m, memory: 1Gi }
      limits: { cpu: 2000m, memory: 2Gi }

loki:
  singleBinary:
    replicas: 1
    resources:
      requests: { cpu: 500m, memory: 1Gi }
      limits: { cpu: 2000m, memory: 2Gi }

victoria:
  server:
    resources:
      requests: { cpu: 500m, memory: 512Mi }
      limits: { cpu: 2000m, memory: 2Gi }

grafana:
  resources:
    requests: { cpu: 100m, memory: 128Mi }
    limits: { cpu: 200m, memory: 256Mi }
```

### High availability

- **Supervisor**: the RBAC/trace/cache-routing state lives in a Raft cluster
  (`supervisor.config.raft.*`). The chart ships a **StatefulSet** (default
  `replicaCount: 3`) with a **headless Service** for stable pod DNS; peers are
  discovered by DNS arithmetic and the Raft transport is **mTLS** (internal
  goca CA shared via the `<release>-raft-ca` Secret). See
  [Raft (distributed store)](#raft-distributed-store) below. **Session leases
  are Raft-replicated** (ADR-026) and every pod serves the `-control`/`-data`
  Services. A follower forwards leader-pinned control-plane requests (writes
  and the SSE `/live` route) to the current Raft leader over the internal-only
  control listener (port 8082, pod-to-pod only) and relays the raw
  mTLS data-plane tunnel to the leader's internal relay-in port (8444), so the
  tunnel and its lease-touch heartbeats always run where Raft writes can be
  applied (ADR-041, which supersedes the old leader-label Service selector).
  Reads are served locally by any pod, and there is **no zero-endpoint window**
  during an election: writes 503 briefly and clients retry.
  There is **no HPA**: the supervisor is a quorum-based Raft store, so the
  voter count must follow `supervisor.replicaCount` exactly and cannot track
  an autoscaler.
  **Quorum guard:** the render fails on an even or sub-quorum
  `supervisor.replicaCount` (2, 4, …) unless
  `supervisor.config.raft.allowUnsafeVoterCount: true` is set explicitly (a
  2-voter cluster loses quorum on any single pod failure; the release notes warn).
  `podDisruptionBudget.enabled` (default `true`) renders a PDB whose
  `minAvailable` is the computed quorum (`replicaCount/2 + 1`); an explicit
  integer value that would allow quorum loss fails the render, so a node drain
  or eviction can never take the cluster below a majority. Percentage values
  (e.g. `"50%"`) are rejected for both `minAvailable` and `maxUnavailable`:
  they cannot be validated against the Raft quorum.
  `supervisor.topologySpread` (default on, `kubernetes.io/hostname`,
  `ScheduleAnyway`) spreads voters across nodes instead of letting them pile onto
  one; switch `topologyKey` to `topology.kubernetes.io/zone` to spread across
  zones.
- **Loki**: use `deploymentMode: SimpleScalable` with S3/GCS object storage for
  multi-replica setups. SingleBinary is sufficient for up to ~20 GB/day.
- **Tempo**: use object storage (S3/GCS) for persistence beyond pod lifetime.
  Local filesystem is acceptable for dev/staging.
- **VictoriaMetrics**: single replica is sufficient for most workloads. Add
  `vmalert` and `vmagent` for HA and alerting.

### Security

- `grafana.adminPassword` defaults to `""` — the Grafana subchart auto-generates
  a random 40-char password stored in the `<release>-grafana` Secret. Retrieve it
  with `kubectl get secret <release>-grafana -o jsonpath="{.data.admin-password}" -n <ns> | base64 -d`. Set an explicit value only with a rotation workflow.
- The supervisor ServiceAccount uses a **namespaced** Role/RoleBinding by default
  (`supervisor.serviceAccount.clusterScope: false`), limited to the release
  namespace. Set `clusterScope: true` only if engine fleets span multiple
  namespaces — this grants cluster-wide access and is security-sensitive.
- The `<release>-raft-ca` and `<release>-minting-ca` Secrets contain the
  internal raft CA **private key** and the engine-client minting CA **private
  key** respectively (any pod may issue certificates from them). The chart's
  RBAC already restricts `secrets` verbs to the supervisor ServiceAccount
  within the release namespace — do **not** broaden it or share these Secrets
  with other workloads.
- Restrict network policies so only the collector can reach Tempo/Loki/Victoria.
- Use Kubernetes Secrets for all credentials (tokens, TLS keys).
- Enable `supervisor.podSecurityContext` and `supervisor.securityContext` (enabled by default).
- The minting CA and Raft CA are auto-bootstrapped on first boot (see
  [TLS & certificates](#tls--certificates)); back up the resulting
  `<release>-minting-ca` and `<release>-raft-ca` Secrets, or set
  `supervisor.dataplane.tls.caCrt`/`caKey` explicitly to reuse a known CA.
- Configure `ingress.tls` for the control-plane Ingress; the default ships
  with no TLS (`tls: []`) to avoid binding a placeholder secret.

### Pipeline history retention

- Tempo spans are **not** deleted by the supervisor's history purge — set
  `tempo.tempo.retention` to match (or exceed) `supervisor.config.history.gc.maxAge`
  so spans age out alongside the purge.
- Loki log deletion is enabled by default: the chart runs the Loki compactor
  with `limits_config.deletion_mode: filter-and-delete`,
  `compactor.retention_enabled: true`, and a `delete_request_store`
  (`filesystem` by default). For object-storage deployments, set
  `loki.loki.compactor.delete_request_store` to the S3/GCS bucket used for
  delete requests. The chart also raises
  `loki.loki.limits_config.max_global_streams_per_user` from Loki's 5000
  default to 100000 — busy deployments cross 5000 active streams within the
  stream-retention window and Loki then rejects the OTel collector with
  HTTP 429, dropping every log line; set it to 0 to disable the limit.
- VictoriaMetrics `delete_series` is admin-only — ensure no `-deleteAuthKey`
  is set on the VictoriaMetrics server (or provide the matching key to the
  supervisor) so series deletion is not rejected.

## Configuration reference

### Top-level values

| Key | Description | Default |
|---|---|---|
| `supervisor.enabled` | Enable the supervisor (control plane + data plane) and its resources | `true` |
| `supervisor.image.repository` | Supervisor image | `ghcr.io/disaster37/dagger-kubernetes` |
| `supervisor.image.tag` | Image tag (defaults to `Chart.appVersion`) | `""` |
| `supervisor.replicaCount` | Supervisor pods = Raft voters (single source of truth) | `3` |
| `supervisor.persistence.enabled` | Enable per-pod PVC for the Raft data directory (StatefulSet volumeClaimTemplate) | `true` |
| `supervisor.persistence.labels` | Extra labels on the Raft PVC template — install-time only (`volumeClaimTemplates` is immutable, so enabling/changing this on an existing StatefulSet is rejected); new PVCs only, existing PVCs need `kubectl label pvc` | `{}` |
| `supervisor.resources` | Supervisor container resources | see `values.yaml` |
| `supervisor.serviceAccount.annotations` | ServiceAccount annotations | `{}` |
| `supervisor.serviceAccount.clusterScope` | Use ClusterRole instead of namespaced Role | `false` |
| `supervisor.podSecurityContext` | Pod-level security context | see `values.yaml` |
| `supervisor.securityContext` | Container-level security context | see `values.yaml` |
| `namespace` | Target namespace (empty = release namespace) | `""` |
| `supervisor.config.*` | Supervisor runtime config (see `values.yaml`; URLs are computed, see [Exposition & URLs](#exposition--urls)) | see `values.yaml` |
| `auth.bootstrapAdmin.username` / `.password` | Bootstrap admin credentials (password empty = random, logged once) | `admin` / `""` |
| `auth.bootstrapAdmin.secretRef.name` / `.key` | Reference an existing Secret instead of plaintext `password` (takes precedence; key empty = `password`) | `""` / `"password"` |
| `auth.jwt.secret` | JWT signing secret (empty = auto-generated, persisted in DB) | `""` |
| `auth.jwt.secretRef.name` / `.key` | Reference an existing Secret instead of plaintext `secret` (takes precedence; key empty = `secret`) | `""` / `"secret"` |
| `auth.jwt.*` | JWT access/refresh TTLs | `15m` / `168h` |
| `auth.oauth.*` | OAuth2 provider config (github/oidc) | see `values.yaml` |
| `auth.oauth.clientSecretRef.name` / `.key` | Reference an existing Secret instead of plaintext `clientSecret` (takes precedence; key empty = `client_secret`) | `""` / `"client_secret"` |
| `auth.cookie.*` | Session cookie names + Secure flag | see `values.yaml` |
| `auth.cors.allowedOrigins` | Cross-origin Origin allowlist | `[]` |
| `supervisor.dataplane.tls.provider` | Server cert source: `embedded` \| `cert-manager` \| `external`. Chart auto-switches when `dataCert.enabled` or `dataIngress.tls.secretName` is set. | `embedded` |
| `supervisor.dataplane.tls.certPath` / `.keyPath` | PEM paths for `external` provider (chart auto-wires). | `""` |
| `supervisor.dataplane.tls.clientCertTtl` | Engine client cert TTL | `2h` |
| `supervisor.dataplane.tls.caCrt` / `.caKey` | Minting CA (PEM). Empty = **auto-bootstrap** on first boot | `""` |
| `supervisor.dataplane.tls.crt` / `.key` | Server cert/key PEM (only `external` provider, rendered into `<fullname>-tls` Secret). | `""` |
| `dataCert.enabled` | Render a cert-manager `Certificate` for the data plane | `false` |
| `dataIngress.passthroughVia` | Data-plane TLS passthrough mode: `annotation` (community ingress-nginx `ssl-passthrough` Ingress) \| `transportServer` (F5 NGINX Ingress Controller `TransportServer`) | `annotation` |
| `dataIngress.sessionTimeout` | Idle timeout between successive read/write operations on the passthrough stream (`transportServer` only). The controller default is 10m, which cuts long-lived idle engine sessions. | `24h` |
| `dataIngress.tls.secretName` | cert-manager (Let's Encrypt) secret for the data plane | `""` |
| `ingress.enabled` | Enable control-plane Ingress | `true` |
| `service.control.host` / `service.data.host` | Routable hostname when exposed via LoadBalancer/NodePort (no ingress) | `""` |
| `podDisruptionBudget.enabled` | Render a supervisor PodDisruptionBudget so a voluntary eviction can never take the cluster below quorum | `true` |
| `podDisruptionBudget.minAvailable` | Explicit minimum available pods as an integer; empty renders the computed quorum (`replicaCount/2 + 1`). An integer below quorum fails the render; percentage values are rejected (cannot be validated against the quorum) | `""` |
| `podDisruptionBudget.maxUnavailable` | Explicit maximum unavailable pods as an integer; empty (recommended) uses the computed quorum. A value that would allow quorum loss fails the render; percentage values are rejected (cannot be validated against the quorum) | `""` |
| `serviceMonitor.enabled` | Enable Prometheus ServiceMonitor | `false` |

### Tool toggles

Each dependency is toggled with its own `enabled` flag:

| Key | Default | Description |
|---|---|---|
| `opentelemetry-collector.enabled` | `true` | OTel Collector for OTLP ingest |
| `minio.enabled` | `true` | MinIO S3-compatible cache storage |
| `tempo.enabled` | `true` | Grafana Tempo for traces |
| `loki.enabled` | `true` | Grafana Loki for logs |
| `victoria.enabled` | `true` | VictoriaMetrics for metrics |
| `grafana.enabled` | `true` | Grafana dashboards |

### Auto-wiring

When a tool is enabled, the supervisor configuration is automatically wired to the
dependency's in-cluster Service using Go template expressions. The mapping is:

| Config key | Template helper | Target service |
|---|---|---|
| `telemetry.collectorUrl` | `dagger-kubernetes.collectorUrl` | `<release>-opentelemetry-collector.<namespace>.svc:4318` |
| `telemetry.tempoUrl` | `dagger-kubernetes.tempoUrl` | `<release>-tempo.<namespace>.svc:3200` |
| `telemetry.lokiUrl` | `dagger-kubernetes.lokiUrl` | `<release>-loki.<namespace>.svc:3100` |
| `telemetry.victoriaUrl` | `dagger-kubernetes.victoriaUrl` | `<release>-victoria-server.<namespace>.svc:8428` |
| `server.public_url` | `dagger-kubernetes.publicUrl` | computed from ingress / service exposition |
| `server.data_hostname` | `dagger-kubernetes.dataHostname` | computed from dataIngress / service exposition |
| `cache.s3.endpoint` | `dagger-kubernetes.s3Endpoint` | `supervisor.config.cache.s3.endpoint`, else `<release>-minio.<namespace>.svc:9000` (when `minio.enabled`) |
| `cache.s3.bucket` | `dagger-kubernetes.s3Bucket` | `cache.s3.bucket`, else first `minio.buckets[].name`, else `dagger-cache` |
| `fleet.engine_registry_mirrors` | `dagger-kubernetes.engineRegistryMirrors` | user map merged with one generated image-cache mirror address per enabled upstream (when `imageCache.enabled`) |
| `fleet.engine_registry_mirrors_http` | `dagger-kubernetes.imageCacheMirrorHosts` | `<release>-<slug>-mirror.<namespace>.svc:5000` per enabled upstream |

All auto-wired endpoints use the `<service>.<namespace>.svc` form — never bare
service names or `.svc.<cluster-domain>` FQDNs — so a single `.svc` entry in
`NO_PROXY` covers every in-cluster component when `HTTP_PROXY` is set on the
supervisor (e.g. to download the Dagger CLI). See `CONTRIBUTING.md`.

The `<release>-<svc>` names in the table are defaults: every dependency
Service name is derived from that subchart's own fullname rules, so setting
`fullnameOverride` or `nameOverride` on a subchart is honored automatically —
including the collector's exporter endpoints, which are rendered by this chart
into the `otel-collector-config` ConfigMap (the collector's own ConfigMap is
disabled; see [Cross-subchart service names](#cross-subchart-service-names-collector-exporters)
for the explicit-override escape hatch).

### Raft (distributed store)

The supervisor persists RBAC state, trace metadata, and the cache routing tables
in a **Hashicorp Raft** replicated state machine (ADR-015/ADR-016). Raft always
runs — a single-node deployment is a one-voter cluster. The chart ships a
**StatefulSet** (with `volumeClaimTemplates` per-pod PVCs, `podManagementPolicy:
Parallel`) and a **headless Service** (`clusterIP: None`,
`publishNotReadyAddresses: true` — pods get DNS A records even before Ready,
so raft peer dialing cannot deadlock on readiness) whose DNS A records
give each pod a stable identity for peer discovery.

| Value | Default | Description |
|---|---|---|
| `supervisor.replicaCount` | `3` | Supervisor pod count = Raft voter count (derived, single source of truth). Use an odd number ≥ 3 for fault tolerance. |
| `supervisor.config.raft.tls.enabled` | `true` | mTLS for the Raft transport. |
| `supervisor.config.raft.tls.clientAuth` | `true` | Require + verify peer client certs (mTLS). |
| `supervisor.config.raft.clusterDomain` | `"cluster.local"` | Cluster DNS suffix appended to peer addresses (`<pod>.<headless>.<ns>.svc.<clusterDomain>`). Default `"cluster.local"` produces fully-qualified names that bypass CoreDNS negative-cache poisoning (short `.svc` names go through the cache plugin which can serve stale NXDOMAIN for up to 30 s during bootstrap). Set to `""` only when your cluster DNS does not serve the `cluster.local` suffix. |
| `supervisor.dns.enabled` | `true` | Bypass NodeLocal DNSCache for the Raft pods: render `dnsPolicy: None` + `dnsConfig` pointing directly at the cluster's kube-dns (CoreDNS) service, avoiding the ~30 s stale positive-A-record window after a pod is recreated. `false` restores the cluster's default DNS (NodeLocal DNSCache when installed). |
| `supervisor.dns.nameserver` | `"10.43.0.10"` | kube-dns (CoreDNS) service ClusterIP. Helm cannot query the cluster, so set this to your cluster's value (`kubectl -n kube-system get svc kube-dns -o jsonpath='{.spec.clusterIP}'`): k3s `10.43.0.10`, kubeadm/standard `10.96.0.10`. Required (fail-closed) when `supervisor.dns.enabled` is true. |
| `supervisor.dns.ndots` | `1` | `resolv.conf` `ndots` for the supervisor pod (FQDN Raft peers). |

Everything else is **fixed or derived by the chart**: the data dir is
`/var/lib/dagger-kubernetes` (per-pod PVC), the Raft transport binds `:8081`
and advertises `<pod>.<headless>.<ns>.svc.<clusterDomain>` (stable pod FQDN —
pod IPs are deliberately NOT advertised, they change on every pod
recreation), node IDs are the
StatefulSet pod names (downward-API), peers are discovered via DNS from the
headless Service (which sets `publishNotReadyAddresses: true` so pods resolve
and can elect a leader before they are Ready), and the internal CA lives in
the `<release>-raft-ca` Secret. During startup the supervisor retries
advertise-address resolution in-process for up to 2 minutes instead of
exiting: on a fresh cluster the DNS service may not be serving yet, and an
immediate exit would put every pod into a `CrashLoopBackOff` that delays the
whole bootstrap.

**NodeLocal DNSCache bypass (default ON):** when the cluster runs the
NodeLocal DNSCache add-on, its `cache 30` can serve a stale positive A record
for up to 30 s after a pod is recreated — long enough to disturb raft
re-election. With `supervisor.dns.enabled: true` (default) the StatefulSet
renders `dnsPolicy: None` + `dnsConfig` so Raft pods query the cluster's
kube-dns (CoreDNS) service directly (`supervisor.dns.nameserver`,
`ndots: 1`). `supervisor.dns.nameserver` is **fail-closed**: rendering fails
when it is empty, with the `kubectl -n kube-system get svc kube-dns` command
and the k3s (`10.43.0.10`) / kubeadm (`10.96.0.10`) values in the message.
Set `supervisor.dns.enabled: false` to escape-hatch back to the cluster
default DNS; the complementary add-on change (reduce the `nodelocaldns`
Corefile's `cache 30` → `cache 5` for the `cluster.local` zone) then remains
the way to shorten the stale window on a cluster that keeps NodeLocal DNSCache
for other workloads. Note the bypass affects every supervisor DNS lookup:
in-cluster `<service>.<ns>.svc` short names still resolve via the search
suffix (one extra NXDOMAIN round-trip), and external names forward through
CoreDNS as usual.

**TLS auto-CA:** pod-0 generates the internal CA with `goca`, writes it to the
`<release>-raft-ca` Secret, and issues itself a leaf; pods 1..N-1 poll the
Secret (bounded by `leader_wait_timeout`) before issuing their own leaves.
Leaves are reused across restarts only while they remain valid for the
current trust setup — not within the 7-day expiry margin, not yet valid,
signed by the current CA (a re-created Secret re-issues every leaf instead of
splitting the trust chain), and covering the exact CN + DNS/IP SAN set being
advertised (a URI-form change such as `.svc` → `.svc.<clusterDomain>` re-issues
the leaf).
The engine-client **minting CA** is likewise auto-bootstrapped and shared
across pods via the `<release>-minting-ca` Secret (ordinal 0 generates it, the
rest poll) so engine mTLS client certs minted by any pod are trusted by every
pod's data-plane listener. Both Secrets hold CA **private keys** — keep them
RBAC-restricted to the supervisor ServiceAccount (see [Security](#security)).

**Follower reads:** every pod waits until *a* leader exists, then serves stale
local reads; writes on a follower return `ErrNotLeader` (503) and clients retry.

**Forward retries:** the follower→leader hop is retried across a leader change
(`server.forward_retry`: 3 attempts, 2s each, 5s total). `ErrNoLeader` attempts
are spaced across the remaining budget with a context-aware wait, so a write
can wait up to `total_budget` before its final 503 instead of exhausting all
attempts before an election finishes. Leader-pinned local serves also wait for
`IsCleanState()` up to that budget even when retries are disabled; timeout returns
`503 raft state is catching up` with outcome `catching_up`. `/readyz` checks Raft
cleanliness before the aggregate status cache. A request is only
replayed when it provably never left the pod (`ErrNoLeader`) or when the method
is replay-safe (`GET`/`HEAD`/`OPTIONS`/`DELETE`): a `POST`/`PUT`/`PATCH` is never
blind-replayed on a transport error — the client gets `502`/`503` with
`Retry-After` and reconciles by re-reading state. The forward markers
(`X-Dagger-Kubernetes-Leader-Forwarded`, `X-Dagger-Kubernetes-Forwarded-Host`) are
stripped on the public listener, so a client cannot pin a request to a follower.

**Leader forwarding / relay (ADR-041):** the `-control` and `-data` Services
select **all** pods. A follower serves reads locally, forwards leader-pinned
control-plane requests (writes and the SSE `/live` route) to the current leader
over an HTTPS hop with full certificate verification against the shared
minting CA — dialing the leader's **internal-only control listener**
(`server.control_addr` port + 2 = **8082**, pod-to-pod only — no Service, no
ingress), which serves a minting-CA leaf with each pod's own exact FQDN SANs
in every TLS-provider mode (cert-manager stays public-only) — and relays the
raw mTLS data-plane tunnel to the leader's dedicated relay-in port
(`server.data_addr` port + 1 = **8444**, pod-to-pod only — no Service, no
ingress). A pod that has stepped down rejects relay-in connections, so a stale
follower only causes a dial failure the Dagger CLI already retries. There is no
leader label to reconcile and no `pods patch` RBAC.

**Scale-up / scale-down:** the leader reconciles membership (`raft.AddVoter` /
`raft.RemoveServer`) automatically. To scale up, bump `supervisor.replicaCount`
(the voter count follows it) and rolling-restart. To scale down, shrink it,
rolling-restart, then delete the removed pod.

> **Fresh start:** the Raft store starts empty on first boot. There is **no
> migration** from any prior SQLite-backed release — existing SQLite data is
> intentionally not carried over. The bootstrap-admin flow provisions a fresh
> admin when the user count is 0.

### CLI cache (S3)

The on-the-fly Dagger CLI provisioning addon (`supervisor.config.cli.enabled`)
stores verified CLI tarballs in S3 so every supervisor pod can serve them.
Configure the shared S3 client under `supervisor.config.cache.s3`:

| Value | Default | Description |
|---|---|---|
| `supervisor.config.cache.s3.bucket` | `""` | Default bucket for the CLI cache. Empty ⇒ the auto-created MinIO bucket (`dagger-cache`). |
| `supervisor.config.cache.s3.region` | `"us-east-1"` | S3 region (ignored by MinIO). |
| `supervisor.config.cache.s3.endpoint` | `""` | S3-compatible endpoint (e.g. `minio.dagger-kubernetes.svc:9000`; auto-wired to the MinIO subchart Service when `minio.enabled`). Empty = the supervisor logs a WARN and disables the S3-backed features. |
| `supervisor.config.cache.s3.useSSL` | `false` | Use HTTPS for the S3 endpoint. |
| `supervisor.config.cli.s3Bucket` / `supervisor.config.cli.s3Prefix` | `""` / `cli-cache` | CLI-tarball bucket + key prefix. |

**Credentials:** the chart never renders S3 credentials into the ConfigMap.
Bundled MinIO supports two modes:

- **Explicit root values (default):** set `minio.rootUser` and
  `minio.rootPassword`. The chart renders `engine-s3-auth` with keys
  `accessKey`/`secretKey`; the supervisor and image-cache mirrors read that
  Secret through optional env injection. Change the public `minioadmin`
  defaults in production.
- **Existing Secret:** set `minio.existingSecret` to a Secret containing the
  keys `rootUser` and `rootPassword`. This takes precedence over
  `minio.rootUser/rootPassword`, even when those values are still present. The
  chart does **not** render `engine-s3-auth`; MinIO, the supervisor and the
  image-cache mirrors all reference the existing Secret directly, with required
  (non-optional) `secretKeyRef`s.

```bash
kubectl -n <namespace> create secret generic minio-root \
  --from-literal=rootUser=... --from-literal=rootPassword=...
```

```yaml
minio:
  existingSecret: minio-root
```

When migrating an existing release, create the external Secret with the current
credentials **before** `helm upgrade`: the chart stops managing
`engine-s3-auth` and the subchart stops managing `<release>-minio`, so Helm
removes both resources. To switch back to explicit values, set strong
`minio.rootUser/rootPassword` values before upgrading.

Rotating explicit root values updates the chart-managed Secrets and rolls the
supervisor, MinIO and Zot mirrors through their checksum annotations. An
existing Secret's data is not hashed: after rotating its values, roll out the
MinIO, supervisor and image-cache workloads so they read the new credentials.
`minio.existingSecret` requires `minio.enabled=true`; the render fails rather
than silently ignoring it when the subchart is disabled. For an external S3
provider (`minio.enabled=false`), provide `engine-s3-auth` yourself with keys
`accessKey`/`secretKey`:

```bash
kubectl -n <namespace> create secret generic engine-s3-auth \
  --from-literal=accessKey=... --from-literal=secretKey=...
```

### Local image cache (Zot mirror)

`imageCache.enabled: true` deploys one Zot OCI registry per enabled upstream (a
`Deployment` + `<name>-zot-config` ConfigMap + `Service`, backed by the shared
MinIO/S3 `image-cache` bucket by default). Zot's `extensions.sync` fetches an
image from upstream on first request (`onDemand: true`) and serves it from cache
afterwards; there is no TTL — invalidate with the admin image-cache prune. With
`imageCache.sync.stream: true` (default) a cold pull gets the upstream manifest
immediately and streams blobs while Zot syncs them in the background, so the
first pull of a large image no longer exceeds the kubelet's 30 s
manifest-response timeout. Streaming requires `onDemand` and HTTPS upstreams
with `tlsVerify`; while it is enabled `maxRetries`/`retryDelay` are not rendered
(Zot rejects that combination), and `imageCache.sync.writeTimeout` (default
`30m`) must cover the slowest blob pull. Set `imageCache.sync.stream: false` for
plaintext upstreams. `imageCache.sync.manifestCheckInterval` defaults to `-1s`,
so already cached tags are served without contacting upstream (prune to refresh
a repushed tag); `manifestCheckTimeout` (`10s`) bounds an upstream check. Zot's
online GC reclaims unreferenced blob bytes after `imageCache.gc.delay` on the
next `imageCache.gc.interval`. `imageCache.sync.downloadDir` (default
`/var/lib/registry/sync`, on the mounted data volume for both storage backends)
is always rendered because Zot requires it when sync is enabled with S3 storage;
`imageCache.dedupe` defaults to `false` (Zot rejects dedupe with the S3 driver
unless a remote DB is configured). The generated mirror addresses are merged
into the engine's `engine.json` `registries` with `http: true` for the plaintext in-cluster
mirrors (the default). With `imageCache.tls.enabled: true` the mirrors serve
HTTPS instead — `http = true` is dropped (BuildKit dials TLS), the kubelet
needs the mirror CA in its trust store, and when the `registry.dagger.io`
preset is enabled the fleet engine StatefulSet pulls the engine image through
the mirror too. `imageCache.registryIngress` exposes that `registry.dagger.io`
mirror through a dedicated, TLS-terminated ingress
(`imageCache.registryIngress.host`, a node-reachable hostname) so the kubelet
pulls the engine image through the local cache automatically — no node-level
`/etc/hosts` pin or CA trust required. See docs/README.md, "Local image cache
(Zot mirror)", and
[ADR-033](../../../docs/design/ADR-033-local-image-mirror.md) /
[ADR-043](../../../docs/design/ADR-043-engine-image-via-cache.md) /
[ADR-046](../../../docs/design/ADR-046-engine-image-via-mirror-ingress.md).

Grafana datasources (Tempo, Loki, VictoriaMetrics) are auto-provisioned via a
ConfigMap with label `grafana_datasource: "1"`, picked up by the `k8s-sidecar`.

### Pipeline history retention

The supervisor auto-purges pipeline history (trace metadata + Loki logs +
VictoriaMetrics series) for traces whose last update is older than `maxAge`.
Configure it under `supervisor.config.history`:

| Value | Default | Description |
|---|---|---|
| `supervisor.config.history.gc.enabled` | `false` | Master switch for history auto-purge. |
| `supervisor.config.history.gc.maxAge` | `720h` | Purge traces older than this (30d). |
| `supervisor.config.history.gc.schedule` | `1h` | Sweeper ticker interval. |

## Parameters

### Chart metadata

| Name | Type | Default | Description |
|---|---|---|---|
| `nameOverride` | string | `""` | Override the chart name used in resource labels. |
| `fullnameOverride` | string | `""` | Override the full name of the release. |
| `namespace` | string | `""` | Namespace for the supervisor and subchart dependencies. Defaults to the release namespace when empty. |

### Cross-subchart service names (collector exporters)

The OTel collector config is rendered by this chart into the
`<release>-otel-collector-config` ConfigMap (`templates/otel-collector-configmap.yaml`)
and mounted at `/conf/relay.yaml` (the collector's built-in ConfigMap is
disabled). The parent's `extraVolumes` projects the ConfigMap `relay` key to
`relay.yaml` via an `items:` mapping (mirroring the collector subchart's own
volume), so the mount matches `--config=/conf/relay.yaml`. Because it renders
in the parent scope, the tempo/loki/victoria
exporter endpoints follow each subchart's own fullname rules automatically — a
subchart `fullnameOverride`/`nameOverride` is honored without extra config.
The overrides below exist only for backends the subcharts do not own (renamed
Services, an external observability stack). Empty = auto-derive from the
subchart values.

| Name | Type | Default | Description |
|---|---|---|---|
| `global.daggerKubernetes.serviceNames.tempo` | string | `""` | Tempo Service name override for the collector's `otlphttp/tempo` exporter (empty = derived from the tempo subchart's fullname rules). |
| `global.daggerKubernetes.serviceNames.loki` | string | `""` | Loki Service name override for the collector's `loki` exporter (empty = derived from the loki subchart's fullname rules). |
| `global.daggerKubernetes.serviceNames.victoria` | string | `""` | VictoriaMetrics Service name override for the collector's `prometheusremotewrite` exporter (empty = derived from the victoria subchart's fullname rules). |

### Supervisor

| Name | Type | Default | Description |
|---|---|---|---|
| `supervisor.enabled` | bool | `true` | Enable the supervisor (control plane + data plane) and its resources. |
| `supervisor.image.repository` | string | `ghcr.io/disaster37/dagger-kubernetes` | Supervisor container image repository. |
| `supervisor.image.tag` | string | `""` | Image tag (empty defaults to Chart.appVersion). |
| `supervisor.image.pullPolicy` | string | `IfNotPresent` | Image pull policy. |
| `supervisor.image.pullSecrets` | array | `[]` | Image pull secrets for private registries. |
| `supervisor.replicaCount` | int | `3` | Number of supervisor pods. Single source of truth for the Raft cluster size: each supervisor pod is one Raft voter, so the voter count is derived from this value (never asked separately). Use an odd number >= 3 for quorum fault tolerance (a 2-node cluster has no failure tolerance). |
| `supervisor.preStopDelaySeconds` | int | `5` | Seconds the preStop hook waits before sending SIGTERM to PID 1. Gives kube-proxy and the ingress time to drop the terminating pod from Service endpoints before the server stops accepting connections, which prevents brief 502s during rolling updates. The pod's terminationGracePeriodSeconds is the Raft grace period plus this delay. |
| `supervisor.probes.scheme` | string | `HTTPS` | Scheme for the startup/readiness/liveness probes (HTTP or HTTPS). The control plane serves HTTPS: the dataplane keypair is fail-closed-mandatory and reused for the control plane, so probes must reach it over TLS. The knob exists for a future plain-HTTP control plane. |
| `supervisor.resources.requests.cpu` | string | `250m` | Supervisor CPU request. |
| `supervisor.resources.requests.memory` | string | `256Mi` | Supervisor memory request. |
| `supervisor.resources.limits.cpu` | string | `1000m` | Supervisor CPU limit. |
| `supervisor.resources.limits.memory` | string | `1Gi` | Supervisor memory limit. |
| `supervisor.gomemlimit` | string | `"900MiB"` | `GOMEMLIMIT` env on the supervisor container: the Go runtime's soft memory limit, in a unit the runtime accepts — an integer with a `B`/`KiB`/`MiB`/`GiB`/`TiB` suffix (e.g. `900MiB`), plain bytes, or the lowercase keyword `off` (disable). `900Mi`/`3Gi` (and fractions such as `1.5GiB`) make the Go runtime abort at startup with `fatal error: malformed GOMEMLIMIT`, so the chart fails the render instead of shipping them. The default sits just under the default 1Gi pod limit and turns transient allocation spikes (large-trace views, OTLP ingest bursts) into GC pressure instead of OOMKills — the handler's view semaphore and the repository's read caps/budget remain the primary bounds. Raise it (e.g. `3GiB`) when the pod memory limit is raised; set `""` to disable. |
| `supervisor.persistence.enabled` | bool | `true` | Enable a per-pod PVC for the Raft data directory (StatefulSet volumeClaimTemplate). disabled = emptyDir (dev only). |
| `supervisor.persistence.storageClass` | string | `""` | StorageClass for the supervisor PVC (empty = cluster default). |
| `supervisor.persistence.size` | string | `2Gi` | PVC size for each supervisor pod's Raft data directory. |
| `supervisor.persistence.labels` | object | `{}` | Extra labels added to the per-pod `db` volumeClaimTemplate, and therefore to every Raft PVC created from it (the chart selector labels are reserved; a collision fails the render). Keys may contain dots (e.g. `recurring-job-group.longhorn.io/nobackup`) and are preserved verbatim. This is an install-time setting: changing it on an existing release rewrites `volumeClaimTemplates`, which Kubernetes forbids patching on a live StatefulSet (the upgrade is rejected with `updates to statefulset spec for fields other than 'replicas','ordinals','template',... are forbidden`). Existing PVCs are NOT relabeled either: apply the same labels out-of-band with `kubectl label pvc`. Enabling it later requires recreating the StatefulSet (`kubectl delete sts <name> --cascade=orphan`, then `helm upgrade`) or a fresh install. |
| `supervisor.podAnnotations` | object | `{}` | Annotations added to the supervisor pod. |
| `supervisor.podSecurityContext.runAsNonRoot` | bool | `true` | Run supervisor container as non-root. |
| `supervisor.podSecurityContext.runAsUser` | int | `10001` | User ID for the supervisor container. |
| `supervisor.podSecurityContext.runAsGroup` | int | `10001` | Group ID for the supervisor container. |
| `supervisor.podSecurityContext.fsGroup` | int | `10001` | Filesystem group for mounted volumes. |
| `supervisor.securityContext.allowPrivilegeEscalation` | bool | `false` | Allow privilege escalation. |
| `supervisor.securityContext.readOnlyRootFilesystem` | bool | `true` | Mount root filesystem as read-only. |
| `supervisor.securityContext.capabilities.drop` | array | `["ALL"]` | Linux capabilities to drop. |
| `supervisor.nodeSelector` | object | `{}` | Node selector for supervisor pod scheduling. |
| `supervisor.tolerations` | array | `[]` | Tolerations for supervisor pod scheduling. |
| `supervisor.affinity` | object | `{}` | Affinity rules for supervisor pod scheduling. |
| `supervisor.serviceAccount.annotations` | object | `{}` | Annotations for the supervisor ServiceAccount. |
| `supervisor.serviceAccount.clusterScope` | bool | `false` | Use ClusterRole instead of namespaced Role/RoleBinding (cluster-wide access - security-sensitive). |
| `supervisor.extraEnv` | array | `[]` | Extra environment variables for the supervisor container. |
| `supervisor.dns.enabled` | bool | `true` | Bypass NodeLocal DNSCache for the supervisor pod: render `dnsPolicy: None` + `dnsConfig` pointing at kube-dns (CoreDNS) directly. `false` renders neither key (cluster default DNS). |
| `supervisor.dns.nameserver` | string | `"10.43.0.10"` | kube-dns (CoreDNS) service ClusterIP used by the bypass (k3s `10.43.0.10`, kubeadm `10.96.0.10`). Fail-closed: required when `supervisor.dns.enabled` is true. |
| `supervisor.dns.ndots` | int | `1` | `resolv.conf` `ndots` for the supervisor pod. |
| `supervisor.topologySpread.enabled` | bool | `true` | Render a `topologySpreadConstraints` block so Raft voters spread across nodes instead of piling onto one. |
| `supervisor.topologySpread.topologyKey` | string | `kubernetes.io/hostname` | Node label the constraint spreads across (`topology.kubernetes.io/zone` for zone spreading). |
| `supervisor.topologySpread.maxSkew` | int | `1` | Maximum allowed difference in voter count between topology domains. |
| `supervisor.topologySpread.whenUnsatisfiable` | string | `ScheduleAnyway` | `ScheduleAnyway` (default) prefers spreading but always schedules — required on single-node and two-AZ clusters; `DoNotSchedule` is strict and leaves voters Pending while the skew cannot be met. |

### Supervisor configuration

| Name | Type | Default | Description |
|---|---|---|---|
| `supervisor.config.server.forwardRetry.enabled` | bool | `true` | Retry the follower->leader forward hop across a leader change. `false` restores a single attempt; the local Raft catch-up barrier still uses totalBudget. Default: true. |
| `supervisor.config.server.forwardRetry.maxAttempts` | int | `3` | Attempt ceiling per forwarded request. Default: 3. |
| `supervisor.config.server.forwardRetry.perAttemptTimeout` | string | `"2s"` | Per-attempt ceiling, armed only when a retry can follow (ADR-073). Must be `> 0`. Default: "2s". |
| `supervisor.config.server.forwardRetry.totalBudget` | string | `"5s"` | Retry and local Raft catch-up budget; never bounds the final wait for response headers. Must be `<= 30s`. Default: "5s". |
| `supervisor.config.server.forwardRetry.retryAfterSeconds` | int | `1` | Retry-After hint (seconds) sent with 503/504 responses. Default: 1. |
| `supervisor.config.server.forwardRetry.responseHeaderTimeout` | string | `"15m"` | Bound on the follower->leader wait for response headers (transport-level, all attempts). Must be `> 0`, `<= 1h`, and `>= supervisor.config.fleet.engineWaitReadyTimeout`. Default: "15m". |
| `supervisor.config.raft.tls.enabled` | bool | `true` | Enable mTLS for the Raft transport. **Must stay true**: plaintext Raft is rejected for the StatefulSet lifecycle (the render fails and the supervisor refuses to start with a `statefulset_name`, `replicas > 1`, or more than one static peer). |
| `supervisor.config.raft.tls.clientAuth` | bool | `true` | Require and verify peer client certs (mTLS). |
| `supervisor.config.raft.terminationGracePeriodSeconds` | int | `60` | Application Raft drain grace period. The Raft drain budget is this value minus 10s (reserved for HTTP/process cleanup), so the chart requires at least 15s. The pod kubelet terminationGracePeriodSeconds is this value plus supervisor.preStopDelaySeconds. |
| `supervisor.config.raft.autopilot.desiredPeerReapAfter` | string | `"0s"` | Minimum no-contact age before autopilot may reap a committed server absent from the live desired peer set. `0s` derives 2x the termination grace (120s at the default 60s); a positive value below 2x fails the render. |
| `supervisor.config.raft.secretCreateGuard.enabled` | bool | `true` | Render the `ValidatingAdmissionPolicy` + binding that restricts `CREATE`/`UPDATE` of the `<release>-raft-ca` bootstrap Secret to the supervisor ServiceAccount (release namespace, absent-or-exact Helm labels). Requires `admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy`; disabling is non-production only. |
| `supervisor.config.raft.secretCreateGuard.deleteBreakGlassUsers` | array | `[]` | Kubernetes identities allowed to `DELETE` the managed Raft bootstrap Secret (guarded by the same policy) during a documented quorum-loss recovery. Empty denies `DELETE` for everyone, which is the fail-closed setting: set it only for the recovery, then unset it. |
| `supervisor.config.raft.performanceMultiplier` | float | `2.0` | Scales Raft election/heartbeat/lease defaults (1s/1s/500ms): `2.0` → election 2s / heartbeat 2s / lease 1s, detecting a dead leader in ~2s. Must be `> 0` and `<= 10`; the render fails otherwise. Raise only for slow disks/CPU (and raise the grace period with it). |
| `supervisor.config.raft.livezWatchdogInterval` | string | `"10s"` | Cadence of the local Raft progress probe behind `/livez`. Must be a duration `> 0`. |
| `supervisor.config.raft.livezWatchdogThreshold` | string | `"5m"` | How stale the last successful probe may be before `/livez` answers `503 {"status":"wedged"}` (restart the pod). `0s` disables; otherwise it must be at least `3x` the interval. |
| `supervisor.config.raft.allowUnsafeVoterCount` | bool | `false` | Allow an even or sub-quorum `supervisor.replicaCount` (2, 4, …). The render fails by default: an even voter count adds no failure tolerance and a 2-voter cluster loses quorum on any single pod failure. Explicit non-production exception (renders a `NOTES.txt` warning). |
| `supervisor.config.raft.clusterDomain` | string | `"cluster.local"` | Cluster DNS suffix appended to peer addresses (`<pod>.<headless>.<ns>.svc.<clusterDomain>`). Default `"cluster.local"` produces fully-qualified names that bypass CoreDNS negative-cache poisoning (short `.svc` names go through the cache plugin which can serve stale NXDOMAIN for up to 30 s during bootstrap). Set to `""` only when your cluster DNS does not serve the `cluster.local` suffix. |
| `supervisor.config.telemetry.collectorUrl` | string | `""` | OTel collector URL (auto-wired to `<release>-opentelemetry-collector.<namespace>.svc:4318` when the opentelemetry-collector subchart is enabled; the Service name follows the subchart's own fullname rules and honors its `fullnameOverride`/`nameOverride`). |
| `supervisor.config.telemetry.tempoUrl` | string | `""` | Tempo URL for trace queries (auto-wired to `<release>-tempo.<namespace>.svc:3200` when the tempo subchart is enabled; the Service name follows the subchart's own fullname rules and honors its `fullnameOverride`/`nameOverride`). |
| `supervisor.config.telemetry.lokiUrl` | string | `""` | Loki URL for log queries (auto-wired to `<release>-loki.<namespace>.svc:3100` when the loki subchart is enabled; the Service name follows the subchart's own fullname rules and honors its `fullnameOverride`/`nameOverride`). |
| `supervisor.config.telemetry.victoriaUrl` | string | `""` | VictoriaMetrics URL for metric queries (auto-wired to `<release>-victoria-server.<namespace>.svc:8428` when the victoria subchart is enabled; the Service name follows the subchart's own fullname rules and honors its `server.fullnameOverride`). |
| `supervisor.config.cache.s3.bucket` | string | `""` | S3 bucket name (empty = auto-created MinIO bucket, `dagger-cache`). |
| `supervisor.config.cache.s3.region` | string | `"us-east-1"` | S3 region (ignored by MinIO). |
| `supervisor.config.cache.s3.endpoint` | string | `""` | S3-compatible endpoint for the supervisor's shared S3 client (CLI tarball cache, OTLP archive, workflow artifacts and remote-cache storage). Auto-wired to `<release>-minio.<namespace>.svc:9000` when the minio subchart is enabled; the Service name follows the subchart's own fullname rules and honors its `fullnameOverride`/`nameOverride`. Also the default host engines dial for the remote cache. |
| `supervisor.config.cache.s3.useSSL` | bool | `false` | Use HTTPS for the S3 endpoint. |
| `supervisor.config.cache.remote.enabled` | bool | `false` | Enable the read-through remote cache. Served to engines >= v1.0.0-beta.28 only (earlier releases never dial /v1/engine and never get remoteCache in engine.json). |
| `supervisor.config.cache.remote.bucket` | string | `""` | Remote-cache S3 bucket (empty = cache.s3.bucket). |
| `supervisor.config.cache.remote.prefix` | string | `"remote-cache"` | Object prefix under orgs/<orgID>/. |
| `supervisor.config.cache.remote.engineEndpoint` | string | `""` | Host[:port] engines dial for presigned remote-cache URLs. Empty (default) resolves to `cache.s3.endpoint`, or the bundled MinIO Service when `minio.enabled`; rendering fails when the remote cache is enabled and no endpoint resolves. Supersedes the deprecated `s3EngineEndpoint`. |
| `supervisor.config.cache.remote.s3EngineEndpoint` | string | `""` | **Deprecated** (use `cache.remote.engineEndpoint`). Still honored, and wins when both keys are set (`NOTES.txt` warns). |
| `supervisor.config.cache.remote.indexPath` | string | `"/var/cache/dagger-kubernetes/remotecache.db"` | Rebuildable bbolt lookup index path. |
| `supervisor.config.cache.remote.ttl` | string | `"720h"` | Cache entry TTL. |
| `supervisor.config.cache.remote.maxBytes` | int | `107374182400` | Global cache byte ceiling (per-org quotas may be lower). |
| `supervisor.config.cache.remote.workers` | int | `16` | Bounded concurrent export->upload chains. |
| `supervisor.config.cache.remote.packMaxMemberBytes` | int | `4194304` | Largest blob packed into a dagger-pack v1 object. |
| `supervisor.config.cache.remote.gcInterval` | string | `"5m"` | GC + S3 index checkpoint cadence. |
| `supervisor.config.history.gc.enabled` | bool | `false` | Master switch for the history auto-purge sweeper. |
| `supervisor.config.history.gc.maxAge` | string | `"720h"` | Purge traces older than this (30d default). Duration strings accept Go units plus `d` (day) and `w` (week), e.g. `7d`, `1w`. |
| `supervisor.config.history.gc.schedule` | string | `"1h"` | History sweeper ticker interval. |
| `supervisor.config.fleet.maxReplicasPerVersion` | int | `3` | Maximum engine replicas per Dagger version. |
| `supervisor.config.fleet.maxSessionsPerReplica` | int | `8` | Maximum concurrent sessions per engine replica. |
| `supervisor.config.fleet.replicaIdleTtl` | string | `"5m"` | Idle TTL before scaling down an engine replica. |
| `supervisor.config.fleet.versionRetention` | string | `"24h"` | Idle version GC: delete a version's StatefulSet + Service after this long with zero replicas and no pinned sessions (`<= 0` disables; positive values `< 1m` rejected). |
| `supervisor.config.fleet.engineWaitReadyTimeout` | string | `"10m"` | Bound on waiting for a newly scaled or pending engine pod to become Ready on the leader. Must be `> 0` and `<= 1h`, and must not exceed `server.forwardRetry.responseHeaderTimeout`. Default: "10m". |
| `supervisor.config.fleet.engineImageRegistry` | string | `"registry.dagger.io/engine"` | Engine container image registry. |
| `supervisor.config.fleet.engineStorageClass` | string | `""` | StorageClass for engine PVCs (empty = cluster default). |
| `supervisor.config.fleet.engineStorageSize` | string | `"50Gi"` | PVC size for each engine. |
| `supervisor.config.fleet.enginePvcLabels` | object | `{}` | Extra labels added to engine PVCs (merged with managed labels app/version, which take precedence). Keys may contain dots (e.g. `recurring-job-group.longhorn.io/nobackup`) and are preserved verbatim. |
| `supervisor.config.fleet.engineCPURequest` | string | `"500m"` | Engine CPU request. |
| `supervisor.config.fleet.engineCPULimit` | string | `"2000m"` | Engine CPU limit. |
| `supervisor.config.fleet.engineMemoryRequest` | string | `"1Gi"` | Engine memory request. |
| `supervisor.config.fleet.engineMemoryLimit` | string | `"8Gi"` | Engine memory limit. |
| `supervisor.config.fleet.engineTerminationGraceSeconds` | int | `420` | Engine pod termination grace period (seconds). Must exceed the engine's `--graceful-stop-timeout` (300s default on >= v1.0.0-beta.33) plus margin, or cache saves on stop are cut. |
| `supervisor.config.fleet.enginePullPolicy` | string | `"IfNotPresent"` | Engine image pull policy. |
| `supervisor.config.fleet.enginePrivileged` | bool | `true` | Run engine container in privileged mode (required by BuildKit/Dagger engine). |
| `supervisor.config.fleet.engineNodeSelector` | object | `{}` | Node selector for engine pods. |
| `supervisor.config.fleet.engineTolerations` | array | `[]` | Tolerations for engine pods. |
| `supervisor.config.fleet.engineExtraArgs` | array | `[]` | Additional CLI args passed to the engine. |
| `supervisor.config.fleet.engineExtraEnv` | object | `{}` | Extra env vars on engine pods. |
| `supervisor.config.fleet.engineExtraEnvFrom` | object | `{}` | Extra env vars sourced from Secret keys on engine pods: map of env name -> {secretName, key}. |
| `supervisor.config.fleet.engineCaSecret` | string | `""` | Secret with custom CA PEM bundle for engines (empty = disabled). |
| `supervisor.config.fleet.engineCaSecretKey` | string | `"ca.crt"` | Key inside engineCaSecret containing the CA cert. |
| `supervisor.config.fleet.engineDockerConfig` | string | `""` | Base64-encoded Docker config.json (auths for private registries). Stored verbatim in the `engine-image-auth` Secret `data` key `.dockerconfigjson` and base64-decoded exactly once on mount, so engine pods read raw JSON at `/etc/dagger/.dockerconfigjson`. Empty = `e30K` (`{}`). NOT an imagePullSecret. |
| `supervisor.config.fleet.engineDebug` | bool | `false` | Enable engine.json logLevel=debug (verbose engine logging). |
| `supervisor.config.fleet.engineLogFormat` | string | `"json"` | Supervisor-only; the engine hardcodes its text log formatter, so this is NOT rendered into engine.json. |
| `supervisor.config.fleet.engineRegistryMirrors` | object | `{}` | Engine registry mirrors (e.g. {"docker.io": ["mirror.gcr.io"]}). Dotted keys such as `docker.io`, `ghcr.io`, `public.ecr.aws` are preserved verbatim. When `imageCache.enabled`, the generated in-cluster mirror addresses are merged into this map. |
| `supervisor.config.fleet.engineRegistryMirrorsHttp` | array | `[]` | Mirror host[:port] values dialed over plaintext HTTP; engine.json emits `registries["<mirror>"].http = true` per entry. Auto-populated with the image-cache mirrors when `imageCache.enabled`. |
| `supervisor.config.leaseTtl` | string | `"2m"` | Engine session lease TTL. |
| `supervisor.config.version.floor` | string | `"v0.19.0"` | Minimum supported Dagger engine version. |
| `supervisor.config.version.allowlist` | array | `["0.19", "0.20", "0.21", "1.0"]` | Allowed Dagger versions. A `MAJOR.MINOR` entry admits the whole minor series (including pre-releases); a full `MAJOR.MINOR.PATCH` admits that exact version; a dotted-pre-release-less full version such as `1.0.0-beta` admits only that pre-release track. Empty = admit all versions >= floor. |
| `supervisor.config.cli.enabled` | bool | `true` | Enable on-the-fly Dagger CLI provisioning addon. |
| `supervisor.config.cli.releaseListTtl` | string | `"1h"` | Upstream release-list cache TTL. |
| `supervisor.config.cli.downloadTimeout` | string | `"5m"` | Outbound upstream fetch timeout. |
| `supervisor.config.cli.upstream.releasesUrl` | string | `"https://api.github.com/repos/dagger/dagger/releases"` | Release discovery URL (mirror-able). |
| `supervisor.config.cli.upstream.downloadBase` | string | `"https://github.com/dagger/dagger/releases/download"` | Tarball + checksums.txt base URL (mirror-able). |
| `supervisor.config.org.default.displayName` | string | `"Default"` | Display name of the bootstrap organization (slug is always `default`; storage UID is generated). |
| `supervisor.config.org.defaultQuotas.maxGroups.{soft,hard}` | int | `0` | Group-count soft warning / hard cap (0 = unlimited; hard binds admins). |
| `supervisor.config.org.defaultQuotas.maxProjects.{soft,hard}` | int | `0` | Project-count soft warning / hard cap. |
| `supervisor.config.org.defaultQuotas.maxMembers.{soft,hard}` | int | `0` | Distinct-member soft warning / hard cap. |
| `supervisor.config.org.defaultQuotas.maxConcurrentSessions.{soft,hard}` | int | `0` | Concurrent engine-session soft warning / hard cap. |
| `supervisor.config.org.defaultQuotas.maxEngines.{soft,hard}` | int | `0` | Engine-pod soft warning / hard cap across all versions. |
| `supervisor.config.org.defaultQuotas.maxCacheBytes.{soft,hard}` | int | `0` | Remote-cache byte soft warning / hard cap. |
| `supervisor.config.org.defaultQuotas.maxPipelineRetention` | duration | `"0s"` | Per-org trace retention (0s inherits history.gc.maxAge). |
| `supervisor.config.attribution.projectMappings` | array | `[]` | Ordered list of `{pattern, group, org}` mapping a project name (CI repo slug; Go regexp, case-sensitive) to a supervisor group name. First-match-wins; no match falls through to per-group `auto_assign_pattern`; empty = disabled. Target groups must already exist. `org` optionally restricts the rule to one org slug/ID (empty = the trace's resolved org). |
| `supervisor.config.logLevel` | string | `"info"` | Supervisor log level. |
| `supervisor.config.logFormat` | string | `"json"` | Supervisor log format (json, text). |
| `supervisor.config.otel.otlpEndpoint` | string | `""` | Supervisor OTLP export endpoint (empty disables). |
| `supervisor.config.otel.ingestMaxBodySize` | int | `67108864` | OTLP ingest request-body cap in bytes (0 = supervisor default 64 MiB). Keep the ingress `proxyBodySize` and the collector `max_request_body_size` at least this large. |
| `supervisor.config.checks.enabled` | bool | `true` | Enable Cloud Checks (ADR-056). Enabled by default: forge webhooks dispatch `dagger check` runs as K8s Jobs. Set to false to keep webhook signature verification but never dispatch (reads stay available); safe to run with `workflows.enabled=false` because the post-checks workflow bridge no-ops while workflows are disabled. |
| `supervisor.config.checks.namespace` | string | `""` | Namespace for check-run Jobs (empty = release namespace). Must equal the release namespace while `supervisor.serviceAccount.clusterScope=false`: a namespaced Role cannot create Jobs (or their per-run Secrets) elsewhere, so a foreign namespace fails the render. |
| `supervisor.config.checks.jobImage` | string | `""` | Runner image for check Jobs (empty = supervisor image `<repo>:<tag>`). |
| `supervisor.config.checks.jobImagePullSecrets` | array | `[]` | Image pull secrets for check-runner Job pods (empty = `supervisor.image.pullSecrets`). |
| `supervisor.config.checks.timeout` | string | `"30m"` | Per-check-run Job timeout. |
| `supervisor.config.checks.githubOidcIssuer` | string | `"https://token.actions.githubusercontent.com"` | GitHub Actions OIDC issuer URL. |
| `supervisor.config.checks.gitlabOidcIssuer` | string | `"https://gitlab.com"` | Default GitLab CI OIDC issuer URL. |
| `supervisor.config.checks.oidcAudience` | string | `"dagger-kubernetes"` | Expected audience of CI OIDC ID tokens. |
| `supervisor.config.checks.silent` | bool | `false` | Run check-runner CLI calls with `--silent` (0.21.8+ skips the per-session frontend telemetry DB, lowering memory for concurrent runs). |
| `supervisor.config.checks.affectedOnly` | bool | `false` | Enable smart-checks affected-only dispatch (`dagger check --since=<before>`, beta.33+): only checks the push affects are dispatched. Default false (full dispatch). |
| `supervisor.config.workflows.enabled` | bool | `true` | Enable Dagger-native CD workflows (ADR-057). Enabled by default: `.dagger/workflows/*.y{a,}ml` dispatch on webhook events, schedules, artifacts and manual dispatch. Set to false to gate run creation (`Start`/`Dispatch`/`OnChecksSucceeded`); reads stay available. |
| `supervisor.config.workflows.namespace` | string | `""` | Namespace for workflow Jobs (empty = release namespace). Must equal the release namespace while `supervisor.serviceAccount.clusterScope=false` (same namespaced-Role constraint as `checks.namespace`). |
| `supervisor.config.workflows.jobImage` | string | `""` | Runner image for workflow Jobs (empty = supervisor image `<repo>:<tag>`). |
| `supervisor.config.workflows.jobImagePullSecrets` | array | `[]` | Image pull secrets for workflow Job pods (empty = `supervisor.image.pullSecrets`). |
| `supervisor.config.workflows.defaultTimeout` | string | `"30m"` | Default workflow job timeout when a job declares none. |
| `supervisor.config.workflows.maxParallel` | int | `8` | Max concurrently running jobs in one workflow run. |
| `supervisor.config.workflows.silent` | bool | `false` | Run workflow-runner CLI calls with `--silent` (same semantics as `checks.silent`). |
| `supervisor.config.workflows.discoveryPaths` | array | `[]` | Workdir-relative directories scanned for workflow files. Empty = the supervisor default (`.dagger/workflows`); the chart omits the key so future defaults apply. |
| `supervisor.config.forge.github.approvalTag` | string | `"/dagger-approve"` | PR comment tag that approves fork-PR runs (issue #91). Must match ^/[a-z0-9-]{1,64}$. |
| `supervisor.config.forge.github.telemetryProvisioningEnabled` | bool | `false` | Kill switch for issue #91 use case 3 (GitHub Actions secrets/variables provisioning on telemetry-mode repos). |
| `supervisor.config.forge.webhookRateLimit.enabled` | bool | `true` | Enable application-level webhook rate limiting (issue #91, in-memory leader-local fixed 1-minute window). |
| `supervisor.config.forge.webhookRateLimit.perSourcePerMinute` | int | `60` | Max webhooks per repo source per minute. |
| `supervisor.config.forge.webhookRateLimit.perOrgPerMinute` | int | `300` | Max webhooks per org per minute. |
| `supervisor.config.forge.webhookRateLimit.burst` | int | `10` | Burst allowance above the per-minute rate. |
| `supervisor.config.forge.github.oauth.enabled` | bool | `false` | Enable the GitHub OAuth App redirect flow for credential linking (independent of `auth.oauth`). Requires `clientId` and `clientSecret` (or `clientSecretRef`). Leave false for a device-flow-only or PAT-only setup. |
| `supervisor.config.forge.github.oauth.clientId` | string | `""` | GitHub OAuth App client ID (public; safe in the ConfigMap). With `deviceFlowEnabled=true` it enables device-flow-only linking without a secret or callback URL; required when `enabled=true`. |
| `supervisor.config.forge.github.oauth.clientSecret` | string | `""` | GitHub OAuth App client secret (rendered into the `<release>-github-integration-oauth` Secret). Required only for the redirect flow (`enabled=true`); leave empty for device-flow-only. |
| `supervisor.config.forge.github.oauth.clientSecretRef.name` | string | `""` | K8s Secret holding the client secret (takes precedence over `clientSecret`; the chart-managed Secret is not rendered). |
| `supervisor.config.forge.github.oauth.clientSecretRef.key` | string | `"client_secret"` | Key inside the client secret Secret. |
| `supervisor.config.forge.github.oauth.oauthBaseUrl` | string | `"https://github.com"` | GitHub base URL (set for GitHub Enterprise Server). |
| `supervisor.config.forge.github.oauth.scopes` | array | `["repo", "read:org", "admin:repo_hook"]` | OAuth scopes requested by the redirect and device flows. |
| `supervisor.config.forge.github.oauth.stateTtl` | string | `"10m"` | Redirect-flow OAuth state lifetime (Go duration; 1m..1h; only validated when `enabled=true`). |
| `supervisor.config.forge.github.oauth.deviceFlowEnabled` | bool | `true` | Enable the RFC 8628 device-flow fallback. Needs `clientId` (and "Enable Device Flow" ticked on a GitHub OAuth App); `enabled` is not required. |
| `supervisor.config.forge.github.oauth.refreshEnabled` | bool | `true` | Rotate expiring GitHub OAuth App tokens (device flow refreshes without a client secret; redirect flow needs `clientSecret`). Disable to fall back to token-expiry-then-reconnect. |
| `supervisor.config.forge.github.oauth.refreshSkew` | string | `"5m"` | Proactive-rotation window before access-token expiry (Go duration; 0..1h). |
| `supervisor.config.forge.github.oauth.allowedRedirectUris` | array | `[]` | Extra exact callback URLs (path must be `/github/callback`) allowed for the redirect flow. |
| `supervisor.config.pipeline.metrics.enabled` | bool | `true` | Enable the trace-scoped engine resource metrics endpoint (`GET /api/v1/traces/:id/metrics`). |
| `supervisor.config.pipeline.metrics.step` | string | `"15s"` | `query_range` resolution for engine metrics (must be > 0 when enabled). |
| `supervisor.config.pipeline.metrics.rateWindow` | string | `"1m"` | `rate()` lookback for cpu/disk/net engine series (must be > 0 when enabled). |
| `supervisor.config.pipeline.metrics.recordInterval` | string | `"15s"` | Leader-only recorder sampling tick that persists running-trace samples tagged with `trace_id` (must be > 0 when enabled). |
| `supervisor.config.pipeline.metrics.maxRecordWindow` | string | `"24h"` | Per-trace recording cap; traces older than this are no longer sampled (must be > 0 when enabled). |

### Local image cache (Zot mirror)

| Name | Type | Default | Description |
|---|---|---|---|
| `imageCache.enabled` | bool | `false` | Enable the local image cache (Zot mirrors). |
| `imageCache.image.repository` | string | `"ghcr.io/project-zot/zot"` | Zot image repository. |
| `imageCache.image.tag` | string | `"v2.1.24"` | Zot image tag (pinned; v2.x serves the OCI Distribution v2 API + online GC; v2.1.23+ supports streaming on-demand sync, v2.1.24 adds negative manifest-check intervals). |
| `imageCache.image.pullPolicy` | string | `"IfNotPresent"` | Image pull policy. |
| `imageCache.logLevel` | string | `"warn"` | Zot log level (`config.json` `log.level`). |
| `imageCache.storage.backend` | string | `"s3"` | Mirror storage backend: `s3` (shared MinIO) or `pvc` (per-mirror PVC). |
| `imageCache.storage.s3.bucket` | string | `"image-cache"` | S3 bucket for cached blobs (auto-created when `minio.enabled`). |
| `imageCache.storage.s3.region` | string | `"us-east-1"` | S3 region (ignored by MinIO). |
| `imageCache.storage.s3.endpoint` | string | `""` | S3 endpoint; auto-wired to `<release>-minio.<namespace>.svc:9000` when `minio.enabled` (the Service name follows the subchart's own fullname rules and honors its `fullnameOverride`/`nameOverride`). |
| `imageCache.storage.s3.forcePathStyle` | bool | `true` | Use path-style S3 addressing (required by MinIO). |
| `imageCache.storage.s3.secure` | bool | `false` | Use HTTPS for the S3 endpoint. |
| `imageCache.storage.pvc.storageClass` | string | `""` | StorageClass for per-mirror PVCs (empty = cluster default). |
| `imageCache.storage.pvc.size` | string | `"20Gi"` | PVC size per mirror. |
| `imageCache.gc.enabled` | bool | `true` | Enable Zot online garbage collection (`storage.gc`). |
| `imageCache.gc.delay` | string | `"2h"` | Minimum age of an unreferenced blob before Zot GC reclaims it (`storage.gcDelay`). |
| `imageCache.gc.interval` | string | `"1h"` | How often Zot runs GC (`storage.gcInterval`). |
| `imageCache.gc.timeWindow` | string | `""` | Optional daily off-peak GC window `"HH:MM-HH:MM"` (`storage.gcTimeWindow`; empty = unrestricted). |
| `imageCache.ttlGc.enabled` | bool | `false` | Master switch for the image-cache TTL garbage collector (ADR-079), which prunes cached *tags* (not Zot blobs — see `imageCache.gc`). Rendered into the supervisor's `image_cache.gc` only when `imageCache.enabled`; requires at least one mirror. Activity = first sighting, digest change (re-push), or a resolved `created` timestamp within `maxAge` (multi-arch tags resolve it through the index annotation or a representative child manifest); every observed tag is tracked, and tags with an unresolvable age are counted as `skipped_unknown` for that run instead of being skipped forever. Usage records persist in the Raft FSM and the sweeper runs only on the Raft leader. Without Zot metrics, pull-based activity is not observable — an old image pulled frequently but never re-pushed will eventually be pruned (Zot re-syncs it from upstream on the next pull). |
| `imageCache.ttlGc.maxAge` | string | `"168h"` | Prune cached tags with no activity for this long (7d default; minimum 1h). Duration strings accept Go units plus `d` (day) and `w` (week). |
| `imageCache.ttlGc.schedule` | string | `"1h"` | Image-cache TTL GC sweeper ticker interval (leader-only). |
| `imageCache.ttlGc.dryRun` | bool | `false` | Report prune candidates without deleting manifests. Enable first to validate candidates before allowing deletion. |
| `imageCache.dedupe` | bool | `false` | Deduplicate identical blobs across manifests (`storage.dedupe`). Off by default: Zot rejects dedupe with the S3 driver (`no remote database configured`) unless a remote cache/DB is configured, which this chart does not render. |
| `imageCache.sync.onDemand` | bool | `true` | Fetch an upstream image on first request (`extensions.sync.registry.onDemand`). |
| `imageCache.sync.stream` | bool | `true` | Serve an on-demand image while it downloads instead of waiting for the full sync (`extensions.sync.registry.stream`). Requires `onDemand` and an HTTPS upstream with `tlsVerify`; `maxRetries`/`retryDelay` are not rendered while enabled. This keeps a cold pull of a large image under the kubelet's 30 s manifest-response timeout. |
| `imageCache.sync.maxConcurrentStreams` | int | `512` | Max distinct blobs streamed concurrently (`extensions.sync.registry.maxConcurrentStreams`; only rendered when `stream` is enabled). This counts blobs, not images: the cap must exceed the layer count of the largest mirrored image, because one blob past it aborts the whole stream and falls back to a blocking on-demand sync. Current Dagger engine images have ~125 layers; 512 leaves headroom for several concurrent cold pulls. |
| `imageCache.sync.writeTimeout` | string | `"30m"` | Absolute deadline for writing one streamed blob response (`http.writeTimeout`; only rendered when `stream` is enabled). Must cover the slowest expected blob pull. |
| `imageCache.sync.manifestCheckInterval` | string | `"-1s"` | Minimum interval between upstream manifest checks for an already stored tag (`extensions.sync.registry.manifestCheckInterval`; empty = every request, negative = never). Cached tags are authoritative by default; prune to refresh a repushed tag. |
| `imageCache.sync.manifestCheckTimeout` | string | `"10s"` | Max time for the upstream manifest request of an on-demand sync (`extensions.sync.registry.manifestCheckTimeout`; empty = bounded by `syncTimeout` only). Past it a locally stored manifest is served. |
| `imageCache.sync.preserveDigest` | bool | `true` | Keep upstream manifest digests (`extensions.sync.registry.preserveDigest`; deprecated and ignored by Zot when streaming, where a manifest is never converted). |
| `imageCache.sync.tlsVerify` | bool | `true` | Verify upstream TLS certificates. |
| `imageCache.sync.downloadDir` | string | `"/var/lib/registry/sync"` | Local scratch directory for sync downloads (`extensions.sync.downloadDir`). Required by Zot when sync is enabled with S3 storage. Must live under the mounted data volume (`/var/lib/registry`: emptyDir for `s3`, the PVC for `pvc`). |
| `imageCache.sync.pollInterval` | string | `""` | Periodic upstream refresh interval (empty = on-demand only; do not use for Docker Hub). |
| `imageCache.sync.maxRetries` | int | `3` | Upstream fetch retry count (not rendered when `stream` is enabled). |
| `imageCache.sync.retryDelay` | string | `"15m"` | Delay between upstream fetch retries (not rendered when `stream` is enabled). |
| `imageCache.tls.enabled` | bool | `false` | Serve the Zot mirrors over HTTPS (requires `imageCache.tls.secretName`). |
| `imageCache.tls.secretName` | string | `""` | Secret with `tls.crt` + `tls.key` valid for every mirror hostname (a wildcard `*.<namespace>.svc` cert covers all mirrors). Required when enabled. |
| `imageCache.tls.caSecretName` | string | `""` | Optional Secret (key `imageCache.tls.caSecretKey`) with the CA that signed the mirror cert; mounted into the supervisor so `image_cache.tls_ca_path` can verify HTTPS mirrors. |
| `imageCache.tls.caSecretKey` | string | `"ca.crt"` | Key inside `imageCache.tls.caSecretName` (default "ca.crt"). |
| `imageCache.registryIngress.enabled` | bool | `false` | Expose the `registry.dagger.io` mirror via a dedicated TLS-terminated ingress so the node kubelet can pull the engine image through it (no node-level `/etc/hosts` pin or CA trust). Requires the `registry.dagger.io` preset enabled. |
| `imageCache.registryIngress.host` | string | `"mirror-registry.example.com"` | Node-reachable hostname for the mirror ingress (must resolve from the engine nodes). Used as `image_cache.mirrors[].external_addr`. |
| `imageCache.registryIngress.className` | string | `""` | Ingress class name. |
| `imageCache.registryIngress.controller` | string | `"nginx"` | Ingress controller flavor: `"nginx"` (default) or `"traefik"`. |
| `imageCache.registryIngress.serviceAnnotations` | object | `{}` | Extra annotations on the targeted mirror Service only. |
| `imageCache.registryIngress.traefik.entryPoints` | array | `["websecure"]` | Traefik entrypoint names for the mirror router. |
| `imageCache.registryIngress.traefik.readTimeout` | string | `"300s"` | Mirror per-router read timeout (only when `routerTimeouts` is true, Traefik >= v3.8). |
| `imageCache.registryIngress.traefik.writeTimeout` | string | `"0s"` | Mirror per-router write timeout (only when `routerTimeouts` is true). |
| `imageCache.registryIngress.traefik.routerTimeouts` | bool | `false` | Render the mirror per-router timeout annotations (Traefik >= v3.8). |
| `imageCache.registryIngress.traefik.middlewares` | array | `[]` | Mirror router middlewares. |
| `imageCache.registryIngress.traefik.priority` | string | `""` | Mirror router priority (empty = omitted). |
| `imageCache.registryIngress.traefik.tlsOptions` | string | `""` | Mirror router TLS options ref. |
| `imageCache.registryIngress.traefik.certResolver` | string | `""` | Mirror router certificate resolver. |
| `imageCache.registryIngress.traefik.serversTransport.enabled` | bool | `false` | Render a `ServersTransport` for the mirror backend (opt-in; `rootCAName` required — no default CA). |
| `imageCache.registryIngress.traefik.serversTransport.serverName` | string | `""` | Mirror backend TLS server name (default `<release>-registry-dagger-io-mirror.<ns>.svc`). |
| `imageCache.registryIngress.traefik.serversTransport.insecureSkipVerify` | bool | `false` | Disable mirror backend cert verification (opt-in; NOTES.txt warning). |
| `imageCache.registryIngress.traefik.serversTransport.rootCAKind` | string | `"ConfigMap"` | Mirror root CA ref kind. |
| `imageCache.registryIngress.traefik.serversTransport.rootCAName` | string | `""` | Mirror root CA object name (required when enabled). |
| `imageCache.registryIngress.traefik.serversTransport.dialTimeout` | string | `"30s"` | Mirror backend dial timeout. |
| `imageCache.registryIngress.traefik.serversTransport.responseHeaderTimeout` | string | `"0s"` | Mirror backend response-header timeout. |
| `imageCache.registryIngress.traefik.serversTransport.idleConnTimeout` | string | `"90s"` | Mirror backend idle keep-alive timeout. |
| `imageCache.registryIngress.traefik.serversTransport.maxIdleConnsPerHost` | int | `0` | Mirror max idle conns per host (0 = Traefik default). |
| `imageCache.registryIngress.traefik.annotations` | object | `{}` | Extra annotations merged after the chart-rendered Traefik set. |
| `imageCache.registryIngress.annotations` | object | `{}` | Ingress annotations (e.g. `cert-manager.io/cluster-issuer` for a public cert). |
| `imageCache.registryIngress.tls.secretName` | string | `""` | TLS cert Secret name for the ingress host (e.g. a cert-manager Let's Encrypt cert). Required in practice so the kubelet trusts the pull; the ingress terminates TLS, so this does NOT require `imageCache.tls.enabled`. |
| `imageCache.resources.requests.cpu` | string | `"100m"` | Mirror CPU request. |
| `imageCache.resources.requests.memory` | string | `"128Mi"` | Mirror memory request. |
| `imageCache.resources.limits.cpu` | string | `"500m"` | Mirror CPU limit. |
| `imageCache.resources.limits.memory` | string | `"512Mi"` | Mirror memory limit. |
| `imageCache.nodeSelector` | object | `{}` | Node selector for mirror pods. |
| `imageCache.tolerations` | array | `[]` | Tolerations for mirror pods. |
| `imageCache.securityContext` | object | `{runAsNonRoot: true, runAsUser: 65532, fsGroup: 65532}` | Pod securityContext for mirror pods. |
| `imageCache.presets` | object | `docker.io`/`ghcr.io`/`public.ecr.aws`/`quay.io` enabled; `gcr.io`/`registry.dagger.io` disabled | Built-in upstream presets. Each entry: `{enabled, username, passwordSecretRef}`. |
| `imageCache.registries` | array | `[]` | Extra/custom upstreams (private ECR/GAR/Harbor/…): `{host, remoteUrl, username, passwordSecretRef}`. Private credentials are a documented follow-up (Zot `credentialsFile`). |

### Authentication

| Name | Type | Default | Description |
|---|---|---|---|
| `auth.bootstrapAdmin.username` | string | `"admin"` | Bootstrap admin username. |
| `auth.bootstrapAdmin.password` | string | `""` | Bootstrap admin password. When empty, a random password is generated and logged once at first boot. |
| `auth.bootstrapAdmin.secretRef.name` | string | `""` | K8s Secret name holding the bootstrap admin password (takes precedence over `auth.bootstrapAdmin.password`; the chart-managed `<release>-admin-password` Secret is not rendered). |
| `auth.bootstrapAdmin.secretRef.key` | string | `"password"` | Key inside the Secret holding the password. |
| `auth.jwt.secret` | string | `""` | JWT signing secret (HS256). Empty = auto-generated and persisted in DB. |
| `auth.jwt.secretRef.name` | string | `""` | K8s Secret name holding the JWT secret (takes precedence over `auth.jwt.secret`; the chart-managed `<release>-jwt` Secret is not rendered). |
| `auth.jwt.secretRef.key` | string | `"secret"` | Key inside the Secret holding the JWT secret. |
| `auth.jwt.accessTtl` | string | `"15m"` | JWT access token TTL. |
| `auth.jwt.refreshTtl` | string | `"168h"` | JWT refresh token TTL. Duration strings accept Go units plus `d` (day) and `w` (week), e.g. `7d`. |
| `auth.oauth.enabled` | bool | `false` | Enable OAuth2 authentication. |
| `auth.oauth.provider` | string | `"github"` | OAuth2 provider: "github" or "oidc". |
| `auth.oauth.clientId` | string | `""` | OAuth2 client ID. |
| `auth.oauth.clientSecret` | string | `""` | OAuth2 client secret (rendered into the `<release>-oauth` Secret). |
| `auth.oauth.clientSecretRef.name` | string | `""` | K8s Secret name holding the OAuth2 client secret (takes precedence over `auth.oauth.clientSecret`; the chart-managed `<release>-oauth` Secret is not rendered). |
| `auth.oauth.clientSecretRef.key` | string | `"client_secret"` | Key inside the Secret holding the client secret. |
| `auth.oauth.redirectUrl` | string | `""` | OAuth2 redirect URL (empty = computed). |
| `auth.oauth.allowedOrgs` | array | `[]` | Allowed OAuth organizations (github: org membership; oidc: deprecated alias for allowedGroups). |
| `auth.oauth.allowedTeams` | array | `[]` | (github) Allowed "org/team" slugs; when set with allowedOrgs, both must be satisfied. |
| `auth.oauth.allowedGroups` | array | `[]` | (oidc) Allowed provider group names (groups-claim allowlist; union with allowedOrgs). |
| `auth.oauth.groupMappings` | array | `[]` | Regex group mapping: list of `{pattern, replacement, org}` mapping provider groups to supervisor group names (first-match-wins; no match drops the group). `org` is an optional target organization slug or `org-<16hex>` ID (empty = bootstrap organization); auto-created groups land in that org, and an unknown org fails closed. |
| `auth.oauth.defaultGroup` | string | `""` | Default group for OAuth users. |
| `auth.oauth.mappedGroupMaxRunnerSessions` | int | `0` | Default `max_runner_sessions` (0 = unlimited) for supervisor groups auto-created by `groupMappings`; applied only at creation time. |
| `auth.oauth.adminGroups` | array | `[]` | Upstream IdP group names granting the admin role on login/revalidation (exact, case-sensitive, checked pre-mapping); empty = disabled. |
| `auth.oauth.cookieSecure` | bool | `false` | Force the Secure flag on the oauth_state cookie (set true when TLS terminates in front of the supervisor). |
| `auth.oauth.issuerUrl` | string | `""` | (oidc) OIDC issuer URL (e.g. https://dex.example.com). |
| `auth.oauth.scopes` | array | `["openid", "profile", "email", "groups", "offline_access"]` | (oidc) OIDC scopes; "groups" requests the groups claim and "offline_access" requests a refresh token; "openid" and "offline_access" are auto-appended when omitted. |
| `auth.oauth.usernameClaim` | string | `"preferred_username"` | (oidc) OIDC username claim (fallback: email). |
| `auth.oauth.groupsClaim` | string | `"groups"` | (oidc) OIDC groups claim (array or single string). |
| `auth.cookie.accessName` | string | `"dagger_kubernetes_access"` | Access-JWT session cookie name (httpOnly). |
| `auth.cookie.refreshName` | string | `"dagger_kubernetes_refresh"` | Refresh-JWT session cookie name (httpOnly). |
| `auth.cookie.secure` | bool | `false` | Force the Secure flag on session cookies. |
| `auth.cors.allowedOrigins` | array | `[]` | Exact-match Origin allowlist for cross-origin API access (empty = same-origin only). |

### TLS and certificates

| Name | Type | Default | Description |
|---|---|---|---|
| `supervisor.dataplane.tls.provider` | string | `"embedded"` | TLS provider for the server certificate: "embedded", "cert-manager", or "external". The chart auto-switches to "cert-manager" when `dataCert.enabled` is set, and to "external" when `dataIngress.tls.secretName` is set. |
| `supervisor.dataplane.tls.certPath` | string | `""` | Server certificate path (only "external"). cert-manager/dataIngress auto-wire the mounted data-tls secret. |
| `supervisor.dataplane.tls.keyPath` | string | `""` | Server key path (only "external"). |
| `supervisor.dataplane.tls.clientCertTtl` | string | `"2h"` | Client certificate TTL (engine session certs minted from the CA). |
| `supervisor.dataplane.tls.caCrt` | string | `""` | PEM-encoded minting CA certificate. Leave empty to AUTO-BOOTSTRAP on first boot. |
| `supervisor.dataplane.tls.caKey` | string | `""` | PEM-encoded minting CA private key. Leave empty to AUTO-BOOTSTRAP on first boot. |
| `supervisor.dataplane.tls.crt` | string | `""` | PEM-encoded server certificate (only needed for provider "external", rendered into `<fullname>-tls` Secret). |
| `supervisor.dataplane.tls.key` | string | `""` | PEM-encoded server private key (only needed for provider "external"). |

### Services

| Name | Type | Default | Description |
|---|---|---|---|
| `service.control.type` | string | `ClusterIP` | Control-plane service type. |
| `service.control.port` | int | `80` | Control-plane service port (maps to the fixed supervisor :8080). |
| `service.control.nodePort` | string | `""` | Control-plane service node port (when type=NodePort). |
| `service.control.host` | string | `""` | Routable hostname/IP for the control plane when exposed via LoadBalancer/NodePort. |
| `service.data.type` | string | `ClusterIP` | Data-plane service type. ClusterIP when using ingress. |
| `service.data.port` | int | `443` | Data-plane service port (maps to the fixed supervisor :8443). |
| `service.data.nodePort` | string | `""` | Data-plane node port (when type=NodePort and no ingress). |
| `service.data.host` | string | `""` | Routable hostname/IP for the data plane when exposed via LoadBalancer/NodePort. |
| `service.control.annotations` | object | `{}` | Extra annotations on the `<fullname>-control` Service (merged after the chart-rendered Traefik service annotations). |
| `service.data.annotations` | object | `{}` | Extra annotations on the `<fullname>-data` Service. |

### Ingress

| Name | Type | Default | Description |
|---|---|---|---|
| `ingress.enabled` | bool | `true` | Enable control-plane Ingress (web UI + API). |
| `ingress.className` | string | `""` | Ingress class name (empty = default ingress controller). |
| `ingress.controller` | string | `"nginx"` | Ingress controller flavor: `"nginx"` (default, NGINX annotation set) or `"traefik"` (Traefik annotation set). See [Traefik ingress](#traefik-ingress). |
| `ingress.traefik.entryPoints` | array | `"websecure"` | Traefik entrypoint names for the router. |
| `ingress.traefik.readTimeout` | string | `"3600s"` | Per-router read timeout — only rendered when `ingress.traefik.routerTimeouts` is true (Traefik >= v3.8). |
| `ingress.traefik.writeTimeout` | string | `"0s"` | Per-router write timeout (total cap; keep `0s` for SSE) — only rendered when `routerTimeouts` is true. |
| `ingress.traefik.routerTimeouts` | bool | `false` | Render the per-router timeout annotations. Requires Traefik >= v3.8; on older versions they make the provider skip the entire Ingress. |
| `ingress.traefik.middlewares` | array | `[]` | Router middlewares (`<ns>-<name>@kubernetescrd`). |
| `ingress.traefik.priority` | string | `""` | Router priority (empty = omitted). |
| `ingress.traefik.tlsOptions` | string | `""` | Router TLS options ref. |
| `ingress.traefik.certResolver` | string | `""` | Router certificate resolver (alternative to `ingress.tls[].secretName`). |
| `ingress.traefik.backendScheme` | string | `"https"` | `service.serversscheme` annotation on the control Service. |
| `ingress.traefik.serversTransport.enabled` | bool | `true` | Render the `ServersTransport` CRD trusting the minting-CA bundle (requires Traefik >= v3.4 + CRDs). |
| `ingress.traefik.serversTransport.serverName` | string | `""` | Backend TLS server name (default `<fullname>-control.<ns>.svc`). |
| `ingress.traefik.serversTransport.insecureSkipVerify` | bool | `false` | Disable backend cert verification (explicit opt-in; NOTES.txt warning). |
| `ingress.traefik.serversTransport.rootCAKind` | string | `"ConfigMap"` | Root CA ref kind: `ConfigMap` or `Secret`. |
| `ingress.traefik.serversTransport.rootCAName` | string | `""` | Root CA object name (default `<fullname>-minting-ca-bundle`; required when `rootCAKind=Secret`). |
| `ingress.traefik.serversTransport.dialTimeout` | string | `"30s"` | Backend dial timeout. |
| `ingress.traefik.serversTransport.responseHeaderTimeout` | string | `"0s"` | Backend response-header timeout (0s = none). |
| `ingress.traefik.serversTransport.idleConnTimeout` | string | `"90s"` | Backend idle keep-alive timeout. |
| `ingress.traefik.serversTransport.maxIdleConnsPerHost` | int | `0` | Max idle conns per host (0 = Traefik default 2). |
| `ingress.traefik.annotations` | object | `{}` | Extra annotations merged after the chart-rendered Traefik set. |
| `ingress.proxyBodySize` | string | `"64m"` | nginx `proxy-body-size` annotation value. Must be >= the supervisor's `otel.ingestMaxBodySize` so large OTLP log batches are not rejected with 413 at the ingress. |
| `ingress.annotations` | object | `{}` | Ingress annotations. |
| `ingress.hosts` | array | see `values.yaml` | Ingress host rules. |
| `ingress.hosts[].host` | string | `supv.example.com` | Hostname for the ingress rule. |
| `ingress.hosts[].paths[].path` | string | `/` | URL path for the ingress rule. |
| `ingress.hosts[].paths[].pathType` | string | `Prefix` | Path matching type (Prefix, Exact, ImplementationSpecific). |
| `ingress.tls` | array | `[]` | Ingress TLS configuration. |

### Data-plane Ingress (mTLS passthrough)

| Name | Type | Default | Description |
|---|---|---|---|
| `dataIngress.enabled` | bool | `false` | Expose data plane via TLS passthrough on a dedicated host. |
| `dataIngress.host` | string | `"data.supv.example.com"` | Hostname for the data plane (e.g. data.supv.example.com). Must resolve to the same IP as the control plane ingress. In ingressRouteTCP mode it must be an exact hostname — no wildcards or backticks (the render fails otherwise). |
| `dataIngress.className` | string | `""` | Ingress class name. |
| `dataIngress.annotations` | object | `{}` | Additional ingress annotations. |
| `dataIngress.passthroughVia` | string | `"annotation"` | How the TLS passthrough is implemented: `"annotation"` (community ingress-nginx `ssl-passthrough` Ingress), `"transportServer"` (F5 NGINX Ingress Controller `TransportServer`), or `"ingressRouteTCP"` (Traefik v3 `IngressRouteTCP` with `tls.passthrough` + exact `HostSNI` match; requires the Traefik CRDs + `kubernetesCRD` provider; host must differ from every HTTP host — TCP routers win over HTTP routers). In `transportServer`/`ingressRouteTCP` modes no data Ingress renders, so use `dataCert.enabled: true` (DNS-01 solver) for cert-manager renewal. |
| `dataIngress.sessionTimeout` | string | `"24h"` | Idle timeout between successive read/write operations on the passthrough stream (`transportServer` only; F5 `sessionParameters.timeout`). The controller default is 10m, which cuts long-lived idle engine sessions. |
| `dataIngress.traefik.entryPoints` | array | `["websecure"]` | Entrypoint names for the `IngressRouteTCP` (`ingressRouteTCP` mode only). |
| `dataIngress.traefik.priority` | int | `0` | `IngressRouteTCP` route priority (0 = omitted; `ingressRouteTCP` mode only). |
| `dataIngress.tls.secretName` | string | `""` | Secret name for the data-plane TLS cert. |

### Data-plane certificate (cert-manager)

| Name | Type | Default | Description |
|---|---|---|---|
| `dataCert.enabled` | bool | `false` | Provision a certificate for the data plane via cert-manager. |
| `dataCert.issuerName` | string | `"letsencrypt-prod"` | cert-manager ClusterIssuer name. |
| `dataCert.issuerKind` | string | `"ClusterIssuer"` | cert-manager issuer kind: ClusterIssuer or Issuer. |
| `dataCert.secretName` | string | `""` | Secret name where cert-manager stores the certificate. |

### Gateway API

| Name | Type | Default | Description |
|---|---|---|---|
| `gateway.enabled` | bool | `false` | Enable Gateway API exposition (`HTTPRoute` / `TLSRoute` / `BackendTLSPolicy`, plus `Gateway` when `gateway.create=true`). |
| `gateway.create` | bool | `true` | Render a dedicated `Gateway` resource in the release namespace. Set `false` to attach routes to an existing shared Gateway via `gateway.parentRef`. |
| `gateway.name` | string | `""` | Override the rendered `Gateway` name (empty = `<fullname>`). Ignored when `gateway.create=false`. |
| `gateway.className` | string | `"nginx"` | `GatewayClass` name for the rendered `Gateway` (`nginx` for NGINX Gateway Fabric). |
| `gateway.annotations` | object | `{}` | Annotations on the rendered `Gateway` (e.g. `cert-manager.io/cluster-issuer` so cert-manager issues/renews TLS certs for all HTTPS Terminate listeners). |
| `gateway.labels` | object | `{}` | Extra labels on the rendered `Gateway`. |
| `gateway.addresses` | array | `[]` | Optional static `spec.addresses` entries on the rendered `Gateway`. |
| `gateway.infrastructure` | object | `{}` | Optional `spec.infrastructure` (`annotations`, `labels`, `parametersRef`). |
| `gateway.ports.http` | int | `80` | HTTP listener port on the rendered `Gateway` (listener `http` omits `hostname` so ACME `gatewayHTTPRoute` challenges work for every host). |
| `gateway.ports.https` | int | `443` | HTTPS Terminate listener port on the rendered `Gateway`. |
| `gateway.ports.tls` | int | `443` | TLS Passthrough listener port on the rendered `Gateway`. |
| `gateway.allowedRoutes.namespaces.from` | string | `"Same"` | Namespace policy on rendered `Gateway` listeners (`Same` \| `All` \| `Selector`). |
| `gateway.allowedRoutes.namespaces.selector` | object | `{}` | Label selector when `allowedRoutes.namespaces.from=Selector`. |
| `gateway.allowedListeners` | object | `{}` | Optional `spec.allowedListeners` on the rendered `Gateway`. |
| `gateway.extraListeners` | array | `[]` | Additional raw listener entries appended to `Gateway.spec.listeners`. |
| `gateway.parentRef.name` | string | `""` | Existing `Gateway` name when `gateway.create=false`. |
| `gateway.parentRef.namespace` | string | `""` | Existing `Gateway` namespace when `gateway.create=false` (empty = release namespace). |
| `gateway.httpSectionName` | string | `"http"` | Listener `sectionName` for HTTP (`:80`) routes and HTTP->HTTPS redirects. |
| `gateway.tlsRedirect` | bool | `true` | Render an `HTTPRoute` (301 HTTP->HTTPS) on `httpSectionName` for all TLS-terminated Gateway hosts. |
| `gateway.control.enabled` | bool | `true` | Expose the supervisor control plane via `HTTPRoute` + `BackendTLSPolicy`. |
| `gateway.control.host` | string | `"supv.example.com"` | Hostname for the control plane. Drives `server.public_url`. |
| `gateway.control.sectionName` | string | `"https"` | Listener `sectionName` for the control `HTTPRoute` when TLS is enabled. |
| `gateway.control.annotations` | object | `{}` | Extra annotations on the control `HTTPRoute`. |
| `gateway.control.maxBodySize` | string | `"64m"` | Max request body size (`ClientSettingsPolicy` `body.maxSize`). Keep >= `supervisor.config.otel.ingestMaxBodySize`. |
| `gateway.control.readTimeout` | string | `"3600s"` | Upstream proxy read timeout (`ProxySettingsPolicy`) for long-lived `/v1/engine` WebSockets and SSE streams. |
| `gateway.control.sendTimeout` | string | `"3600s"` | Upstream proxy send timeout (`ProxySettingsPolicy`). |
| `gateway.control.tls.enabled` | bool | `true` | Terminate HTTPS on the Gateway for the control host. |
| `gateway.control.tls.secretName` | string | `""` | TLS Secret name referenced by the control `https` listener (empty = `<fullname>-gateway-tls`). |
| `gateway.control.backendTLS.enabled` | bool | `true` | Render a `BackendTLSPolicy` for `<fullname>-control` (the supervisor `:8080` listener serves HTTPS). |
| `gateway.control.backendTLS.hostname` | string | `""` | SNI/SAN verified on `<fullname>-control` (empty = `<fullname>-control.<namespace>.svc`). |
| `gateway.control.backendTLS.wellKnownCACertificates` | string | `""` | Set to `"System"` to verify against system roots instead of `caCertificateRef`. |
| `gateway.control.backendTLS.caCertificateRef.group` | string | `""` | API group of the CA object (`""` for the Core `ConfigMap`). |
| `gateway.control.backendTLS.caCertificateRef.kind` | string | `"ConfigMap"` | Kind of the CA object (`ConfigMap` is the Gateway API Core kind; NGF `2.9.1` rejects `Secret` refs). |
| `gateway.control.backendTLS.caCertificateRef.name` | string | `""` | Name of the CA object holding `ca.crt` (empty = `<fullname>-minting-ca-bundle`, auto-populated and rotated by the supervisor). |
| `gateway.data.enabled` | bool | `false` | Expose the supervisor mTLS data plane via TLS passthrough (`TLSRoute` -> `<fullname>-data`). |
| `gateway.data.host` | string | `"data.supv.example.com"` | Hostname for the mTLS data plane (must differ from `gateway.control.host`). Drives `server.data_hostname` and `dataCert` `dnsNames`. |
| `gateway.data.sectionName` | string | `"tls-data"` | Listener `sectionName` for the data `TLSRoute` (set `""` to omit `sectionName`). |
| `gateway.data.annotations` | object | `{}` | Extra annotations on the data `TLSRoute`. |
| `gateway.data.sessionTimeout` | string | `"24h"` | Stream idle timeout (`proxy_timeout`) injected via `SnippetsPolicy` (`stream.server`) when `gateway.nginxPolicies.snippets.enabled=true`. |
| `gateway.data.tls.secretName` | string | `""` | Optional pre-existing `kubernetes.io/tls` Secret mounted into the supervisor for the data plane (auto-switches `supervisor.dataplane.tls.provider` to `"external"`). |
| `gateway.registryMirror.enabled` | bool | `false` | Expose the `registry.dagger.io` Zot mirror via `HTTPRoute`. Requires `imageCache.enabled` and `imageCache.presets."registry.dagger.io".enabled`. |
| `gateway.registryMirror.host` | string | `"mirror-registry.example.com"` | Node-reachable hostname for the mirror route. |
| `gateway.registryMirror.sectionName` | string | `"https-mirror"` | Listener `sectionName` for the mirror `HTTPRoute`. |
| `gateway.registryMirror.annotations` | object | `{}` | Extra annotations on the mirror `HTTPRoute`. |
| `gateway.registryMirror.readTimeout` | string | `"300s"` | Upstream proxy read timeout (`ProxySettingsPolicy`) for cold Zot upstream layer pulls. |
| `gateway.registryMirror.sendTimeout` | string | `"300s"` | Upstream proxy send timeout (`ProxySettingsPolicy`). |
| `gateway.registryMirror.tls.enabled` | bool | `true` | Terminate HTTPS on the Gateway for the mirror host. |
| `gateway.registryMirror.tls.secretName` | string | `""` | TLS Secret name referenced by the `https-mirror` listener (empty = `<fullname>-mirror-tls`). |
| `gateway.registryMirror.backendTLS.hostname` | string | `""` | Override SNI/SAN verified on the mirror Service when `imageCache.tls.enabled=true`. |
| `gateway.registryMirror.backendTLS.wellKnownCACertificates` | string | `""` | Set to `"System"` when `imageCache.tls.enabled=true` uses a publicly trusted cert without `imageCache.tls.caSecretName`. |
| `gateway.registryMirror.backendTLS.caCertificateRef.group` | string | `""` | API group of the CA object for the mirror `BackendTLSPolicy`. |
| `gateway.registryMirror.backendTLS.caCertificateRef.kind` | string | `"ConfigMap"` | Kind of the CA object for a private mirror CA (`ConfigMap` with key `ca.crt` is the Gateway API Core kind; `Secret` is Implementation-specific on NGF `2.9.1` and requires a `kubernetes.io/tls` Secret with valid `tls.crt` + `tls.key` *and* `ca.crt`). |
| `gateway.registryMirror.backendTLS.caCertificateRef.name` | string | `""` | Name of the CA object (empty = `imageCache.tls.caSecretName`). With a private mirror CA, provide a `ConfigMap` with key `ca.crt` in the release namespace, or set this explicitly. |
| `gateway.dex.enabled` | bool | `false` | Expose the optional `dex` subchart via `HTTPRoute` + `https-dex` listener. Requires `dex.enabled: true`. |
| `gateway.dex.host` | string | `"dex.example.com"` | Hostname for Dex (must match `dex.config.issuer` host). |
| `gateway.dex.sectionName` | string | `"https-dex"` | Listener `sectionName` for the Dex `HTTPRoute`. |
| `gateway.dex.annotations` | object | `{}` | Extra annotations on the Dex `HTTPRoute`. |
| `gateway.dex.tls.enabled` | bool | `true` | Terminate HTTPS on the Gateway for the Dex host. |
| `gateway.dex.tls.secretName` | string | `""` | TLS Secret name referenced by the `https-dex` listener (empty = `<fullname>-dex-tls`). |
| `gateway.nginxPolicies.enabled` | bool | `true` | Render NGF `gateway.nginx.org/v1alpha1` policies (`ClientSettingsPolicy`, `ProxySettingsPolicy`). Disable on non-NGF controllers. |
| `gateway.nginxPolicies.snippets.enabled` | bool | `true` | Render an NGF `SnippetsPolicy` (`stream.server` `proxy_timeout`) when `gateway.data.enabled=true`. Requires NGF >= 2.9 with `nginxGateway.snippets.enable=true`. |

### Prometheus ServiceMonitor

| Name | Type | Default | Description |
|---|---|---|---|
| `serviceMonitor.enabled` | bool | `false` | Enable Prometheus ServiceMonitor. |
| `serviceMonitor.labels` | object | `{}` | Labels applied to the ServiceMonitor. |
| `serviceMonitor.interval` | string | `30s` | Scrape interval. |
| `serviceMonitor.scrapeTimeout` | string | `10s` | Scrape timeout. |

### NetworkPolicy

| Name | Type | Default | Description |
|---|---|---|---|
| `networkPolicy.controlPort` | int | `8080` | Supervisor control-plane port (ingress, CI job callbacks, kubelet probes). |
| `networkPolicy.raftPort` | int | `8081` | Raft peer port (supervisor pods only). |
| `networkPolicy.internalControlPort` | int | `8082` | Internal control listener port (control port + 2; supervisor pods only, mTLS required regardless). |
| `networkPolicy.relayPort` | int | `8444` | Data relay port (control port + 4; supervisor pods only). |
| `networkPolicy.dataPort` | int | `8443` | Data-plane port (mTLS; exposure-specific ingress). |
| `networkPolicy.controlFrom` | array | `[{"podSelector":{}},{"ipBlock":{"cidr":"0.0.0.0/0"}}]` | Raw NetworkPolicy peers allowed to reach the control port: same-namespace pods (Gateway API allowedRoutes "Same", CI job pods) plus every IP for the kubelet's node-originated liveness/readiness/startup probes. Tighten on existing clusters (add your ingress controller's namespace; scope the `ipBlock` to node CIDRs). |
| `networkPolicy.dataFrom` | array | `[{"ipBlock":{"cidr":"0.0.0.0/0"}}]` | Raw NetworkPolicy peers allowed to reach the data plane (`8443`). Default: anywhere (the data plane is exposed per deployment and enforces mTLS client certificates). Narrow for cluster-internal data planes. |
| `networkPolicy.extraInternalControlFrom` | array | `[]` | Extra raw NetworkPolicy peers allowed to reach the internal control port (supervisor pods are always allowed; mTLS remains mandatory). |
| `networkPolicy.apiServer.servicePort` | int | `443` | Kubernetes API Service port (the cluster Service VIP). |
| `networkPolicy.apiServer.nodePort` | int | `6443` | Kubernetes API endpoint port as seen AFTER DNAT by CNIs that evaluate egress post-DNAT (kube-router and others): the VIP `<serviceCIDR>.1:443` becomes `<node-or-endpoint-IP>:6443`. A wrong value here does not affect pre-DNAT CNIs; on post-DNAT CNIs a wrong value rejects every NEW kube-API connection once established connections age out, causing bootstrap CrashLoops. |
| `networkPolicy.apiServer.cidrs` | array | `["0.0.0.0/0"]` | Destination CIDRs for the kube-API egress rule. Default `0.0.0.0/0` (the Service VIP CIDR and the node CIDR are cluster-specific and cannot be hardcoded). Narrow on real clusters to the service CIDR plus the node CIDR. Must be non-empty: an empty list fails the render. |
| `networkPolicy.egressCIDRs` | array | `["0.0.0.0/0"]` | CIDRs the supervisor may reach over TCP 443 (forge API, external registries, OIDC providers). Default: anywhere HTTPS; tighten on existing clusters. On post-DNAT CNIs this list alone does NOT cover the Kubernetes API Service (see `networkPolicy.apiServer`). |
| `networkPolicy.extraIngress` | array | `[]` | Extra raw NetworkPolicy ingress rules appended to the allowlist. |
| `networkPolicy.extraEgress` | array | `[]` | Extra raw NetworkPolicy egress rules appended to the allowlist. |

### Subchart overrides

| Name | Type | Default | Description |
|---|---|---|---|
| `opentelemetry-collector.enabled` | bool | `true` | Install OpenTelemetry Collector subchart. |
| `opentelemetry-collector.config.filtering.spanAttributeDenylist` | array | `[]` | Span attributes to delete from the copy sent to Tempo (attributes only, never spans, never events, and never on an errored span: status Error, an exit-code attribute, or any event at all protects the span — see ADR-074 §3). Empty (default) renders **no** processor at all. When non-empty the chart renders `transform/traces_filter` after `memory_limiter` and before `batch`. `helm template` **fails** if an entry names something the read path consumes (`dagger.io/dag.call`, `dagger.io/exec.*`, `process.environment_variable.*`, `process.command_args`, `wcprof.op.kind`, `wcprof.exec.argv`, `dagger.io/ui.*`, `dagger.io/module.*`, `dagger.io/check.*`, `dagger.io/telemetry.*`, `dagger.io/dag.digest`, `dagger.io/cache.outcome`, `dagger.io/cache.type`, `dagger.io/cache.hit.route`, `dagger.io/cache.hit.remote`, `dagger.io/cache.retained`, `dagger.io/cache.contract`) or is not a string. Trailing-dot entries are prefixes (every regex metacharacter of an entry is escaped). See [ADR-074](../../../docs/design/ADR-074-telemetry-filtering-and-bounded-read-path.md). |
| `opentelemetry-collector.config.filtering.dropEmptyEofLogs` | bool | `false` | Drop log records whose body is only whitespace **and** that carry `stdio.eof=true`. Renders `filter/empty_eof_logs` in the `logs` pipeline. Zero-information by construction; left off until a filtered re-run keeps every user-signal invariant. |
| `opentelemetry-collector.config.processors.memory_limiter.limit_mib` / `spike_limit_mib` | int | `400` / `64` | Explicit (not percentage) collector memory bound, sized under the 512 Mi collector container limit so the collector GCs instead of being OOMKilled. Validated with `otel/opentelemetry-collector-contrib:0.108.0 validate`. |
| `opentelemetry-collector.config.processors.batch.send_batch_size` / `send_batch_max_size` | int | `512` / `512` | Batch items cap bounding the loki exporter's push at ~32 MiB with the largest record the engine emits (65 586 B stdout chunks, measured on the filtered and baseline OTLP archives). Collector 0.108 cannot bound batches in bytes (no byte key passes schema validation), and batching cannot split a single oversized record, so this cap plus Loki's 64 MiB recv limit form the ingest ladder that ended the large-batch incident (3 581 records / 5.1 MB batch dropped against the 4 MiB default). See ADR-074. |

| `minio.enabled` | bool | `true` | Install MinIO subchart (S3-compatible object store for the local image cache and the CLI cache). |
| `minio.existingSecret` | string | `""` | Existing Secret with `rootUser`/`rootPassword` keys. Takes precedence over the explicit root values; MinIO, the supervisor and Zot mirrors reference it directly and `engine-s3-auth` is not rendered. |
| `minio.rootUser` / `minio.rootPassword` | string | `"minioadmin"` | MinIO root credentials used when `minio.existingSecret` is empty (dev defaults; change in production). Rendered into `engine-s3-auth` as `accessKey`/`secretKey`. |
| `minio.users` | array | `[]` | Extra MinIO users to create; empty (default) disables the subchart's built-in `console` user. |
| `minio.buckets` | array | `[{name: dagger-cache}, {name: image-cache}]` | Buckets created on install by the MinIO chart's post-install hook (`image-cache` backs the local image mirror). |
| `tempo.enabled` | bool | `true` | Install Grafana Tempo subchart (traces). |
| `tempo.tempo.retention` | string | `720h` | Trace retention duration. Set to match (or exceed) `supervisor.config.history.gc.maxAge`. |
| `tempo.tempo.overrides.defaults.global.max_bytes_per_trace` | int | `32000000` | Maximum size of a single trace in bytes. Memory-protection bound, not a size target: Tempo refuses larger traces at ingest, skips them in search, and partially drops them at compaction. The 5 MB Tempo default can truncate very large Dagger runs and lose their root finish record. |
| `tempo.tempo.server.grpc_server_max_recv_msg_size` / `grpc_server_max_send_msg_size` | int | `67108864` | Tempo server gRPC message size limit (64 MiB). Large Dagger runs serialize to trace-by-ID responses far above the 16 MiB gRPC default; without this the query-frontend answers `response larger than the max` (500) and the pipeline view renders no steps. Sized to cover `max_bytes_per_trace` with JSON-expansion headroom. |
| `tempo.tempo.querier.frontend_worker.grpc_client_config.max_recv_msg_size` / `max_send_msg_size` | int | `67108864` | Querier → query-frontend gRPC client message limit (64 MiB). The hop runs over gRPC even in single-binary mode; the client limits must match the server limits or the same `response larger than the max` error persists. |
| `tempo.tempo.resources.limits.memory` | string | `"4Gi"` | Tempo memory limit. Assembling a trace-by-ID response loads the whole trace into memory (one ~18 MB Dagger run spiked the heap past 2.7 GB), so the limit must scale with `max_bytes_per_trace`, not stay at the 2 Gi default. |
| `loki.enabled` | bool | `true` | Install Grafana Loki subchart (logs). |
| `loki.loki.server.grpc_server_max_recv_msg_size` | int | `67108864` | Loki gRPC message size limit (64 MiB) guarding the collector's log push path. Loki's 4 MiB default rejects any batch above it with a permanent 500 (`grpc: received message larger than max`) — the large-batch incident dropped 3 581 records this way; 64 MiB aligns with the supervisor's 64 MiB OTLP body cap so any single record and realistic batch passes. Receive limit, not an allocation: Loki only buffers what arrives (~5 MB observed). |
| `loki.limits_config.ingestion_rate_mb` / `ingestion_burst_size_mb` | int | `16` / `64` | Per-tenant ingestion rate (MiB/s) and burst bucket (MiB). The burst is a hard cap on the tokens one push can bank, so with the 4/6 defaults a push above 6 MiB is 429-rejected forever and dropped after the collector's retry budget — the incident's batch was within 20% of that cliff. 16/64 makes the 64 MiB gRPC limit the single real ceiling. Token counters, no allocation; multi-tenant SaaS deployments should revisit. |
| `loki.limits_config.per_stream_rate_limit` / `per_stream_rate_limit_burst` | string | `"16MB"` / `"64MB"` | Per-stream ingestion rate and burst bucket (one stream per trace_id x level). The 3MB/15MB defaults reject forever any push adding more than 15 MiB to a single chatty trace — same permanent-loss class one threshold down. Matches the tenant-level settings so the ladder has one ceiling. |
| `loki.limits_config.max_line_size` | int | `67108864` | Maximum size of a single log line. Loki's 256KB default fails the whole push when one line exceeds it; 64 MiB aligns with the gRPC recv limit and the supervisor's 64 MiB OTLP body cap so the ladder has one ceiling (any record the supervisor can relay is ingestible). A >4 MiB record is preserved but cannot be returned by a single query — the read path keeps its own bounded-response design (ADR-069/074). |
| `victoria.enabled` | bool | `true` | Install VictoriaMetrics subchart (metrics). |
| `victoria.server.scrape.enabled` | bool | `true` | Enable VictoriaMetrics' built-in Prometheus scraper. The subchart's default scrape config already includes the `kubernetes-nodes-cadvisor` job (kubelet `/metrics/cadvisor`), which supplies the `container_*` series the pipeline-view engine-metrics card queries; the subchart's ClusterRole grants `nodes/metrics` when scraping is enabled. Do not add a second cAdvisor job — duplicate jobs double every summed series. |
| `victoria.server.extraArgs.maxLabelsPerTimeseries` | string | `"300"` | VictoriaMetrics `-maxLabelsPerTimeseries` limit. The subchart's `kubernetes-nodes-cadvisor` job copies all node labels onto each series (target ≈120 labels); VictoriaMetrics' default limit of 40 rejects every cAdvisor series with `reason="too_many_labels"`, silently emptying the runner and pipeline metrics views. 300 covers the target with headroom. |
| `victoria.server.resources.limits.memory` | string | `"4Gi"` | VictoriaMetrics memory limit. Once the cAdvisor job's node-label fan-out is admitted by `maxLabelsPerTimeseries`, the process sits at ~0.9 GiB idle; a 1Gi limit leaves no headroom and PromQL queries are OOMKilled. Raise alongside `maxLabelsPerTimeseries` when the node carries many labels. |
| `grafana.enabled` | bool | `true` | Install Grafana subchart (dashboards with auto-provisioned datasources). |

## Log ingest size ladder: post-deploy validation (mandatory after enabling)

The large-batch incident lost 3 581 user log records: the collector assembled a 5 127 162-byte
batch of small log records, and Loki's default 4 MiB gRPC recv limit rejected it with
`grpc: received message larger than max` until the exporter's retry budget expired
(`Exporting failed. Dropping data. dropped_items: 3581`). The chart now ships one
documented ladder — every bound aligned so the 64 MiB gRPC limit is the single real
ceiling (see ADR-074 and the `loki.*` / `opentelemetry-collector.config.processors.batch`
rows above): collector batch cap 512 items (→ pushes ≤ ~32 MiB), Loki gRPC recv 64 MiB,
tenant + per-stream burst buckets 64 MiB, `max_line_size` 64 MiB.

After deploying the ladder (or any change to it), run BOTH canary shapes from
`tests/canary/loki_ingest_canary_test.go` — they are env-gated and skip in CI:

```sh
kubectl -n <ns> port-forward svc/<release>-opentelemetry-collector 4318:4318 &
kubectl -n <ns> port-forward svc/<release>-loki 3100:3100 &

# 1. Batch shape — replays the incident (3 600 records x 1.4 KiB ≈ 5.1 MiB in ONE OTLP request).
CANARY_OTLP_URL=http://localhost:4318/v1/logs CANARY_LOKI_URL=http://localhost:3100 \
  go test ./tests/canary/ -run TestLokiIngestSizeCanary -v

# 2. Single-record shape — one 5 MiB record: the case no batch setting can split.
CANARY_RECORDS=1 CANARY_RECORD_BYTES=5242880 \
  CANARY_OTLP_URL=http://localhost:4318/v1/logs CANARY_LOKI_URL=http://localhost:3100 \
  go test ./tests/canary/ -run TestLokiIngestSizeCanary -v
```

The canary fails if any record is dropped. The single >4 MiB record is verified through
the distributor counter only: it is INGESTIBLE under the ladder but cannot be returned by
a single bounded query — Loki's read path keeps its own internal response limits by
design (ADR-069/074), so a UI window containing it fails loudly instead of unbounding
read memory.

Also verify by hand once after deploy: no `Dropping data` in the collector logs during a
chatty run, and no `received message larger than max` / `Per stream rate limit exceeded` /
`ingestion rate limit exceeded` in either the collector's or Loki's logs.

## Upgrading

### Breaking: HPA removed, raft voter count derived from `supervisor.replicaCount`

- `supervisor.autoscaling` (HPA) has been **removed**. The supervisor is a
  quorum-based Raft store: its voter count must equal the pod count exactly
  and cannot track an HPA (scaling down disturbs quorum, scaling up would
  spawn independent single-voter clusters). The chart fails-closed and
  refuses to render if your values still carry `supervisor.autoscaling.enabled:
  true` — delete the `supervisor.autoscaling` block.
- `supervisor.config.raft.replicas` has been **removed**. The Raft voter
  count is now derived from `supervisor.replicaCount` (each supervisor pod is
  one voter) and injected as `DAGGER_KUBERNETES_RAFT_REPLICAS`. The chart
  fails-closed if your values still set `supervisor.config.raft.replicas` —
  delete the key; to change the cluster size, change
  `supervisor.replicaCount` (odd number ≥ 3 for fault tolerance) and
  rolling-restart.

### Breaking: supervisor pod values moved under `supervisor:` (v0.2.0)

The following top-level keys have been moved under the `supervisor:` block:
`image`, `replicaCount`, `resources`, `persistence`, `podAnnotations`,
`podSecurityContext`, `securityContext`, `nodeSelector`, `tolerations`,
`affinity`, `serviceAccount` (`autoscaling` was moved too but has since been
removed entirely — see above).

**You must prefix these keys with `supervisor:` in your values override files.**
Helm will **silently ignore** old top-level keys, causing the supervisor to fall
back to chart defaults. Example migration:

```yaml
# BEFORE (old — will be silently ignored)
image:
  tag: "0.2.0"
replicaCount: 3
persistence:
  enabled: true
  size: 5Gi

# AFTER (new)
supervisor:
  image:
    tag: "0.2.0"
  replicaCount: 3
  persistence:
    enabled: true
    size: 5Gi
```

Loki now enables PVC persistence by default (`loki.singleBinary.persistence.enabled: true`,
`size: 20Gi`). To keep the old ephemeral (emptyDir) behavior, set
`loki.singleBinary.persistence.enabled: false`.

From the OCI repository (recommended):

```bash
helm upgrade dagger-kubernetes oci://ghcr.io/disaster37/charts/dagger-kubernetes \
  --version 0.1.0 -f my-values.yaml --namespace dagger-stack
```

From source:

```bash
helm dependency update deploy/helm/dagger-kubernetes
helm upgrade dagger-kubernetes deploy/helm/dagger-kubernetes \
  -f my-values.yaml --namespace dagger-stack
```

## Uninstalling

```bash
helm uninstall dagger-kubernetes -n dagger-stack

# PVCs and PVs are NOT deleted by default. Clean up manually if needed:
kubectl delete pvc -n dagger-stack -l app.kubernetes.io/instance=dagger-kubernetes
```

### Cloud parity residual-risk values

| Name | Type | Default | Description |
|---|---|---|---|
| `supervisor.config.cache.remote.packMaxMemberBytes` | int | `4194304` | Largest blob packed into a `dagger-pack v1` object (4 MiB). |
| `supervisor.config.cache.remote.gcInterval` | string | `"5m"` | Remote-cache GC + S3 index checkpoint cadence. |
| `supervisor.config.graphql.introspectionEnabled` | bool | `false` | Enable GraphQL introspection (disabled by default). |
| `supervisor.config.graphql.maxDepth` | int | `15` | Maximum GraphQL query depth. |
| `supervisor.config.graphql.maxSelections` | int | `250` | Maximum expanded selection count. |
| `supervisor.config.graphql.maxQueryBytes` | int | `65536` | Maximum query length in bytes. |
| `supervisor.config.graphql.maxParallelism` | int | `10` | Maximum resolver parallelism. |
| `supervisor.config.graphql.logQueries` | bool | `false` | Log one debug line per `/query` (operation name, byte length, SHA-256, duration, error flag; never the query text). |
| `supervisor.config.fleet.isolation` | string | `"per_org"` | Engine/cache namespace isolation (`per_org` or `shared`). |
| `supervisor.config.cli.includePrereleases` | bool | `false` | Include `vX.Y.Z-beta.*` in `latest` CLI resolution. |
