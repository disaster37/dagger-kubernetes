# Dagger Kubernetes

A self-hosted, **Dagger-Cloud-compatible** platform that gives you an
S3-backed cache with warm-starting engine PVCs, auto-scaling engine fleets, a
live pipeline UI, and drop-in CI integration — without sending your builds or
telemetry to a third party.

The Supervisor (`cmd/api`) provides three functions:

1. **Control Plane** (Hertz HTTPS) — `POST /v1/engines` provisions an engine
   pod for the requested Dagger version and returns a lease + certificate.
2. **Data Plane** (mTLS L4 proxy) — pins the client's TLS connection to the
   specific engine replica pod that holds its lease.
3. **OTLP Ingest** — forwards Dagger CLI telemetry to the local stack
   (Tempo / Loki / VictoriaMetrics) and powers the pipeline UI.

The Dagger CLI talks to the Supervisor exactly as it would talk to Dagger
Cloud: same `DAGGER_CLOUD_URL` / `DAGGER_CLOUD_TOKEN` env vars and the same
`dagger-cloud://self` runner host. Cache warm start is handled server-side by
the retained per-engine PVC; Dagger 0.21.x removed the experimental
cache-config env var, so none is emitted.

---

## Table of contents

- [Quick start](#quick-start)
  - [Docker (local dev)](#docker-local-dev)
  - [Kubernetes (Helm)](#kubernetes-helm)
  - [Client setup](#client-setup)
- [Architecture](#architecture)
- [Configuration](#configuration)
  - [Files](#files)
  - [Environment variables](#environment-variables)
  - [Full reference](#full-reference)
- [Running the Supervisor](#running-the-supervisor)
- [Engine fleet](#engine-fleet)
- [Caching](#caching)
- [Local image cache (Zot on-demand mirror)](#local-image-cache-zot-on-demand-mirror)
- [Pipeline history retention](#pipeline-history-retention)
- [Authentication](#authentication)
- [Service accounts & run credentials](#service-accounts--run-credentials)
  - [CI service account runbook](#ci-service-account-runbook)
  - [Telemetry service account runbook](#telemetry-service-account-runbook)
  - [GraphQL (`/query`) policy for machine credentials](#graphql-query-policy-for-machine-credentials)
  - [Credential capability matrix](#credential-capability-matrix)
  - [Token rotation](#token-rotation)
  - [Migration and rollback warnings](#migration-and-rollback-warnings)
  - [Functional restrictions in this release](#functional-restrictions-in-this-release)
- [TLS & client certificates](#tls--client-certificates)
  - [Internal-listener mTLS cutover (maintenance window)](#internal-listener-mtls-cutover-maintenance-window)
- [Metrics endpoint authentication](#metrics-endpoint-authentication)
- [Telemetry stack](#telemetry-stack)
- [Pipeline UI](#pipeline-ui)
- [CI integrations](#ci-integrations)
  - [GitHub Actions](#github-actions)
  - [Jenkins](#jenkins)
    - [Jenkins on Kubernetes (official Helm chart)](#jenkins-on-kubernetes-official-helm-chart)
    - [Troubleshooting library loading](#troubleshooting-library-loading)
  - [Drone](#drone)
  - [CLI provisioning](#cli-provisioning)
- [Client wrapper script](#client-wrapper-script)
- [Operations](#operations)
- [Production checklist](#production-checklist)
- [Contract drift monitoring](#contract-drift-monitoring)
- [Development](#development)

---

## Quick start

### Docker (local dev)

The fastest way to get a running stack (Supervisor + OTel Collector + Tempo +
Loki + VictoriaMetrics + Grafana + MinIO S3 cache):

```bash
cd deploy/docker
docker compose up -d --build
```

Ports exposed:

| Service        | Port | Notes                                  |
|----------------|------|----------------------------------------|
| Supervisor ctl | 8080 | control API + UI                       |
| Supervisor data| 8443 | mTLS data plane                         |
| Supervisor internal ctl | 8082 | internal-only control listener (pod-to-pod leader-forward hop, ADR-041) |
| OTel collector | 4318 | OTLP/HTTP                               |
| Tempo          | 3200 | traces API                             |
| Loki           | 3101 | logs API (host port 3101→3100)         |
| VictoriaMetrics| 8428 | metrics API                            |
| Grafana        | 3000 | anonymous login enabled                |
| MinIO API      | 9000 | S3-compatible cache store              |
| MinIO console  | 9001 | MinIO web console                      |

The compose file configures the Supervisor entirely through
`DAGGER_KUBERNETES_*` environment variables, so no `config.app.yaml` is mounted
in dev mode.

### Kubernetes (Helm)

The recommended production deployment uses the Helm chart published to the
GitHub Container Registry (GHCR) as an OCI artifact on every release. The
minting CA and the Raft transport CA are **auto-bootstrapped** on first boot —
you no longer need to generate certificates by hand (see
[TLS & client certificates](#tls--client-certificates)).

```bash
# 1. Create a values override. UI and data-plane URLs are computed
#    automatically from the exposition (ingress / services).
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

# 2. Install from the GHCR OCI repository. No certificate generation needed:
#    the minting CA + data-plane server cert are auto-generated on first boot.
helm install dagger-kubernetes oci://ghcr.io/disaster37/charts/dagger-kubernetes \
  --version 0.1.0 \
  -f my-values.yaml \
  --namespace dagger-stack --create-namespace

# 3. Create an API token from the UI (Settings page), or pre-seed the
#    bootstrap admin password:
helm upgrade dagger-kubernetes oci://ghcr.io/disaster37/charts/dagger-kubernetes \
  --version 0.1.0 -f my-values.yaml --namespace dagger-stack \
  --set auth.bootstrapAdmin.password="change-me"
```

> **Public certificates via cert-manager (optional):** the default `embedded`
> TLS provider issues a self-signed server certificate from the auto-generated
> minting CA — sufficient for mTLS but not publicly trusted. To serve a
> Let's Encrypt certificate instead, install
> [cert-manager](https://cert-manager.io) and enable
> `dataCert` (see [TLS & client certificates](#tls--client-certificates)).
> The minting CA is still auto-bootstrapped either way.

To list available chart versions:

```bash
helm show chart oci://ghcr.io/disaster37/charts/dagger-kubernetes | grep version
```

For local development or customization, you can install directly from the
chart source by cloning the repository:

```bash
git clone https://github.com/disaster37/dagger-kubernetes.git
cd dagger-kubernetes
helm dependency build deploy/helm/dagger-kubernetes
helm install dagger-kubernetes deploy/helm/dagger-kubernetes -f my-values.yaml ...
```

The Helm chart deploys:
- **Supervisor** — control plane + data plane
- **OpenTelemetry Collector** — OTLP ingest, fans out to Tempo/Loki/VictoriaMetrics
- **Grafana Tempo** — distributed tracing (traces)
- **Grafana Loki** — log aggregation (logs)
- **VictoriaMetrics** — PromQL-compatible metrics
- **Grafana** — dashboards with auto-provisioned datasources
- **MinIO** — S3-compatible object store backing the remote shared cache, the local image cache, and the CLI cache

Every tool is toggleable with its own `enabled` flag (e.g.
`grafana.enabled: false`). When disabled, you provide your own endpoint in
`supervisor.config.telemetry` and/or
`supervisor.config.cache.s3.endpoint`. The supervisor itself is toggled
with `supervisor.enabled`.

The chart never asks for URLs: `server.public_url` (UI + API) and
`server.data_hostname` (engine data plane) are computed from the exposition
(ingress host + TLS presence, `dataIngress.host`, LoadBalancer/NodePort
`service.*.host`, or the internal `<release>-*.<namespace>.svc` URLs). With
Gateway API exposition (`gateway.enabled`, [ADR-060](design/ADR-060-gateway-api-exposition.md))
the URLs follow `gateway.control.host` / `gateway.data.host`, and the Gateway
takes precedence over the Ingress when both are enabled (useful during a
migration). The ingress controller flavor is selectable per block:
`ingress.controller: "traefik"` renders the Traefik annotation set on the
control-plane Ingress (with a `ServersTransport` trusting the minting-CA
bundle by default), `dataIngress.passthroughVia: "ingressRouteTCP"` renders
the data-plane mTLS passthrough as a Traefik `IngressRouteTCP`
(`tls.passthrough` + exact `HostSNI` match), and
`imageCache.registryIngress.controller: "traefik"` does the same for the
mirror ([ADR-081](design/ADR-081-traefik-ingress-support.md)). See
[Exposition & URLs](../deploy/helm/dagger-kubernetes/README.md#exposition--urls)
for the full precedence table and
[Traefik ingress](../deploy/helm/dagger-kubernetes/README.md#traefik-ingress)
for the prerequisites (Traefik v3; `ServersTransport` rootCAs need >= v3.4,
`IngressRouteTCP` ingressClassName >= v3.7, per-router timeout annotations
>= v3.8 and stay opt-in).

The chart also bundles the **S3 cache store**: MinIO is installed as an
optional subchart (`minio.enabled`, default `true`) — a standalone server
backed by a 50 GiB PVC — and the `dagger-cache` bucket is created by the
subchart's post-install hook. The server image is
`docker.io/pgsty/silo`, the maintained MinIO fork
(https://silo.pgsty.com) — MinIO itself archived the open-source projects and
no longer publishes anonymously pullable images. The supervisor's cache
endpoint, bucket, and
region are auto-wired to the in-cluster MinIO Service. Cache credentials support
two bundled-MinIO modes: the default `minio.rootUser/rootPassword` values render
the `engine-s3-auth` Secret (`accessKey`/`secretKey`), while
`minio.existingSecret` makes MinIO, the supervisor and image-cache mirrors
reference an existing Secret's `rootUser`/`rootPassword` keys directly and takes
precedence over the explicit values. To use an external S3-compatible store,
disable the subchart and set `supervisor.config.cache.s3.endpoint` (plus
bucket/region as needed).
Engine image-pull credentials live in the `engine-image-auth` Secret (key
`.dockerconfigjson`, rendered by the chart from
`supervisor.config.fleet.engineDockerConfig`; empty = `{}`), which the engine
pods mount at `/etc/dagger` for their own registry authentication. It is NOT an
`imagePullSecret`; the supervisor never injects `DAGGER_KUBERNETES_TOKEN` into
engine pods anymore.

See [`deploy/helm/dagger-kubernetes/README.md`](../deploy/helm/dagger-kubernetes/README.md)
for full Helm documentation, production sizing, and upgrade instructions.

### Client setup

Once the Supervisor is reachable, point the Dagger CLI at it:

```bash
export DAGGER_CLOUD_URL=https://supv.example.com
export DAGGER_CLOUD_TOKEN=<token you minted>
export _EXPERIMENTAL_DAGGER_RUNNER_HOST=dagger-cloud://self

# Optional: pin an engine version (recommended for cache locality).
export _EXPERIMENTAL_DAGGER_TAG=v0.21.4

dagger call github.com/your-org/ci@v1.0.0 build
```

Cache **warm start** is automatic: each engine pod keeps its BuildKit worker
cache on a per-pod PVC that survives scale-down (the PVC is deleted only when
the version's StatefulSet is deleted), so an engine re-created for the same
version reuses its warm cache. A brand-new PVC starts cold — there is no
shared snapshot sync. Dagger 0.21.x removed the experimental BuildKit
cache-config environment variable, so no client-side cache setup is needed.

Or skip the env-var juggling and use the wrapper:

```bash
./scripts/dagger-kubernetes.sh call github.com/your-org/ci@v1.0.0 build
```

### Connect your environment (UI)

Instead of hand-assembling the variables above, use the **Connect** page in
the web UI (log in, then click **Connect** in the nav):

The Connect page lists every required client variable — `DAGGER_CLOUD_URL`,
`DAGGER_CLOUD_TOKEN`, `_EXPERIMENTAL_DAGGER_RUNNER_HOST` — plus
`_EXPERIMENTAL_DAGGER_TAG` only when you explicitly pin a version. Dagger
0.21.x removed the experimental cache-config variable this platform used to
emit, so cache warm start comes from the engine's retained per-pod PVC and
needs no client-side configuration.

1. Pick an engine version from the dropdown (optional — leave "No pin" to use
   the CLI default).
2. Check **"Show token plaintext"** to include your API token in the snippets.
3. Click the copy button for your target:
   - **Bash/zsh exports** or **.bashrc snippet** for interactive shells
     (these include the token plaintext directly).
   - **GitHub Actions env** or **GitLab CI variables** for CI (these embed the
     plaintext only when "Show token plaintext" is checked; otherwise they use
     a secret reference — paste the token into your CI secret store once).
4. Source the environment and run Dagger:

```bash
# 1. On the Connect page, check "Show token plaintext", click "Copy .bashrc snippet", paste into a shell.
# 2. Reload your shell (or: source ~/.dagger-kubernetes.env).
dagger call github.com/your-org/ci@v1.0.0 build
```

Tokens created before this feature cannot be revealed by the Connect page —
regenerate them on the **Settings** page to enable full-snippet copy.

---

## Architecture

```
                ┌──────────────── DAGGER CLI ────────────────┐
                │  DAGGER_CLOUD_URL  DAGGER_CLOUD_TOKEN       │
                │  _EXPERIMENTAL_DAGGER_RUNNER_HOST=cloud://self
                └───────────────────┬───────────────────────┘
                                    │
            control API (HTTPS)     │     data plane (mTLS L4)
   POST /v1/engines ───────────────►┌────────────────────────────────────┐
   GET  /v1/leases/...               │             S U P E R V I S O R     │
   POST /v1/leases/.../renew        │  control :8080    data :8443         │
                                     │  ─ Hertz API      ─ L4 TLS proxy    │
                                     │  ─ UI (SPA)       ─ pins to pod IP   │
                                     │  ─ OTLP forward                       │
                                      │  ─ S3 client (CLI cache)              │
                                      └───┬─────────────┬─────────────┬─────┘
                                         │             │             │
                          mints client   │             │             │ forwards OTLP
                          cert + lease   │             │             │
                  ┌──────────────────────┘             │             └──► OTel Collector ─► Tempo/Loki/Victoria
                  │                                    │                        │
                  ▼                                    ▼                        ▼
   ┌─────────────────────────────┐      ┌──────────────────────────────┐  ┌───────────┐
    │  Engine fleet (K8s)         │      │  MinIO / S3-compatible store  │  │  Grafana   │
     │  per-version StatefulSet    │      │  image cache (Zot mirrors)    │  │ dashboards │
     │  dagger-engine-v0-21-4      │      │  CLI cache                    │  └───────────┘
     │  autoscaled 0..N            │      │                               │
    └─────────────────────────────┘      └──────────────────────────────┘
```

**Flow for a `dagger call`:**

1. CLI sends `POST /v1/engines` to the control plane with the requested
   version (from `_EXPERIMENTAL_DAGGER_TAG`, or the CLI's default).
2. Supervisor resolves the version against `version.floor` /
   `version.allowlist`, mints a client cert (signed by the minting CA),
   creates/updates a per-version StatefulSet, and returns a lease + the
   pod's data-plane address. The lease is persisted through Raft
   (`kindUpsertSession`) so **every** supervisor pod can resolve the cert
   fingerprint (ADR-026).
3. CLI opens a TLS connection to `data_hostname` using the minted cert.
   The Supervisor's L4 proxy inspects SNI/cert, looks up the lease, and
   pipes bytes to the live engine pod. On the Helm chart every pod serves the
   `-control` and `-data` Services; a follower **forwards** leader-pinned
   control-plane requests (writes + SSE) to the current Raft leader [over the
   internal-only control listener `8082`] and **relays** the raw mTLS tunnel
   to the leader's relay-in port, so the tunnel
   and its lease-touch heartbeats always run where Raft writes can be applied
   (ADR-041). Reads are served locally by any pod (stale reads, ADR-016 D6).
4. Engines pull container images through the in-cluster Zot mirrors
   (cached in the same S3 store), while the supervisor uses the store for the
   verified CLI cache.
5. CLI emits OTLP telemetry; the Supervisor forwards it to the local
   collector, which fans out to Tempo (traces), Loki (logs) and
   VictoriaMetrics (metrics). The pipeline UI reads those backends directly.
6. Grafana provides unified dashboards over all three telemetry backends.

---

## Configuration

### Files

| File                             | Purpose                                            |
|----------------------------------|----------------------------------------------------|
| `config/config.app.yaml`         | Live config checked into the repo (example values). |
| `config/config.app.yaml.sample`  | Fully-commented reference. Copy → edit → deploy.   |

The Supervisor's `--config` flag points at the file to load (default
`config/config.app.yaml`; in the container this is typically mounted as
`/etc/dagger-kubernetes/config.app.yaml`). The `config/config.app.yaml`
shipped here is a **minimal** example: it only lists deployment-specific
values; every other option falls back to the compiled-in defaults in
`config/loader.go`.

To start from scratch:

```bash
cp config/config.app.yaml.sample config/config.app.yaml
$EDITOR config/config.app.yaml
```

### Environment variables

All keys can be overridden by environment variables using the `DAGGER_KUBERNETES_`
prefix, with dots replaced by underscores and upper-cased. Environment
variables **take precedence** over the file. Examples:

| YAML key                         | Environment variable                               |
| -------------------------------- | -------------------------------------------------- |
| `server.public_url`              | `DAGGER_KUBERNETES_SERVER_PUBLIC_URL`              |
| `cache.s3.bucket`                | `DAGGER_KUBERNETES_CACHE_S3_BUCKET`                |
| `fleet.max_replicas_per_version` | `DAGGER_KUBERNETES_FLEET_MAX_REPLICAS_PER_VERSION` |
| `auth.jwt.secret`                | `DAGGER_KUBERNETES_AUTH_JWT_SECRET`                |
| `auth.oauth.client_secret`       | `DAGGER_KUBERNETES_AUTH_OAUTH_CLIENT_SECRET`       |
| `auth.bootstrap_admin.password`  | `DAGGER_KUBERNETES_AUTH_BOOTSTRAP_ADMIN_PASSWORD`  |
| `auth.bootstrap_admin.password_file` | `DAGGER_KUBERNETES_AUTH_BOOTSTRAP_ADMIN_PASSWORD_FILE` |
| `auth.cookie.access_name`        | `DAGGER_KUBERNETES_AUTH_COOKIE_ACCESS_NAME`        |
| `auth.cookie.refresh_name`       | `DAGGER_KUBERNETES_AUTH_COOKIE_REFRESH_NAME`       |
| `auth.cookie.secure`             | `DAGGER_KUBERNETES_AUTH_COOKIE_SECURE`             |
| `log_level`                      | `DAGGER_KUBERNETES_LOG_LEVEL`                      |
| `otel.otlp_endpoint`             | `DAGGER_KUBERNETES_OTEL_OTLP_ENDPOINT`             |

The Docker compose stack uses only environment variables — no YAML is
mounted. Secrets (`OAUTH_CLIENT_ID`, `OAUTH_CLIENT_SECRET`) should always
come from env/secrets, never the file.

> **Note:** map-valued config keys (`fleet.engine_extra_env`,
> `fleet.engine_extra_env_from`, `fleet.engine_registry_mirrors`,
> `fleet.engine_node_selector`, `fleet.engine_pvc_labels`) cannot be overridden
> via `DAGGER_KUBERNETES_` environment variables — Viper does not bind env vars
> to map types. The same applies to slice/array keys
> (`auth.cors.allowed_origins`, `auth.oauth.allowed_groups`). Set these in the
> YAML config file or Helm values instead.

> **Duration values** accept Go `time.ParseDuration` syntax (`ns`, `us`, `µs`,
> `ms`, `s`, `m`, `h`) plus the extensions `d` (day) and `w` (week), so
> `"7d"`, `"1w"`, `"1.5d12h"` and `"168h"` are all valid for keys like
> `auth.jwt.refresh_ttl`, `history.gc.max_age` or `lease_ttl`.
>
> **Chart duration values are stricter.** The Helm chart parses every
> `*Seconds`/duration value it renders (probe timings, `raft.termination_grace_period`,
> `history.gc.*`) with an explicit grammar: a required unit and a non-negative
> value (`300ms`, `30s`, `60m`, `10h`, `7d`, `1w`, optionally fractional like
> `1.5h`). `helm template` **fails** on a unitless number (`"300"`), a negative
> value, or garbage, instead of silently rendering a nonsense timeout. The Go
> binary keeps the Viper `mapstructure` behaviour above.
>
> **Map keys may contain dots** — registry hostnames in
> `fleet.engine_registry_mirrors` (`docker.io`, `ghcr.io`,
> `public.ecr.aws`) and label keys in `fleet.engine_pvc_labels` /
> `fleet.engine_node_selector` (e.g.
> `recurring-job-group.longhorn.io/nobackup`) are preserved verbatim.

### Full reference

See [`config/config.app.yaml.sample`](../config/config.app.yaml.sample) for every key with
inline comments. The sections below summarise the most important ones.

| Section         | Key (representative)                      | Default                                                  | Notes                                                                                                                                         |
| --------------- | ----------------------------------------- | -------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------- |
| `server`        | `control_addr`                            | `:8080`                                                  | Hertz control API (TLS when cert/key configured).                                                                                             |
|                 | `data_addr`                               | `:8443`                                                  | mTLS L4 data proxy.                                                                                                                           |
|                 | `data_hostname`                           | `data.supv.example.com`                                  | Public data-plane hostname.                                                                                                                   |
|                 | `public_url`                              | `https://supv.example.com`                               | Public control/UI URL; also the base for pipeline-view links (`/pipelines/<traceID>`).                                                        |
|                 | `forward_retry.enabled`                   | `true`                                                   | Retry the follower→leader forward hop across a leader change (ADR-072). `false` restores one attempt; the local catch-up barrier still uses `total_budget`. |
|                 | `forward_retry.max_attempts`               | `3`                                                      | Attempt ceiling per forwarded request.                                                                                                        |
|                 | `forward_retry.per_attempt_timeout`        | `2s`                                                     | Per-attempt ceiling, armed only when a retry can actually follow (ADR-073). Must be `> 0`.                                                      |
|                 | `forward_retry.total_budget`               | `5s`                                                     | Retry and local Raft catch-up budget; never bounds the final response-header wait. Must be `<= 30s`.                                         |
|                 | `forward_retry.retry_after_seconds`        | `1`                                                      | `Retry-After` hint returned with 503/504 responses (0-60).                                                                                     |
|                 | `forward_retry.response_header_timeout`    | `15m`                                                    | Bound on the follower→leader wait for response headers (transport-level, all attempts). Must be `> 0`, `<= 1h`, and `>= fleet.engine_wait_ready_timeout`. |
|                 | `control_read_timeout` / `control_write_timeout` | `60s` / `60s` | Bound reading a control request and writing a response (SEC-004). `0` disables the bound. The read bound covers the TLS handshake plus the whole first request (the server framework only applies it from the second request on); the write bound applies to every response write to a stalled reader. Hijacked (WebSocket) connections manage their own deadlines. |
|                 | `control_idle_timeout` / `control_keep_alive_timeout` | `120s` / `120s` | Idle keep-alive bound and TCP keep-alive interval on control connections (SEC-004). |
|                 | `max_control_conns`                       | `4096`                                                   | Concurrent control-connection cap per control listener (public and internal, independent); an over-cap connection is closed immediately and counted (`dagger_kubernetes_control_connections_dropped_total`), and in-use slots are reported by `dagger_kubernetes_control_connections_in_use{listener=public\|internal}` (SEC-004). `0` disables the cap. Note: a scrape of the public `/metrics` endpoint is itself one public connection, so an idle pod reports `in_use{listener="public"} == 1` (the scrape itself), never `0`; the `== 0` assertion is observable only from a scrape of the internal listener (or as "exactly 1, not accumulating" across repeated public scrapes). |
|                 | `metrics_require_auth`                    | `true`                                                   | Require the bearer token from `metrics_auth_token_file` on the public `/metrics` (SEC-005). The internal mTLS listener bypasses it. |
|                 | `metrics_auth_token_file`                 | `""`                                                     | File holding the `/metrics` bearer token; re-read per request, constant-time compare. Required when auth is on (missing/empty → `503`). |
|                 | `otel_ingest_per_account_rpm`             | `120`                                                    | OTLP ingest budget per account and repository (SEC-001); `429` when exceeded. |
| `forge.github`  | `approval_tag`                            | `/dagger-approve`                                        | Fork PR comment tag that releases a held fork run (ADR-077). |
| `checks`        | `webhook_dedup_retention`                 | `72h`                                                    | How long terminal webhook-delivery records are kept (SEC-007). |
|                 | `webhook_dedup_processing_timeout`        | `5m`                                                     | A `received` delivery older than this is retryable (SEC-007). |
| `auth.internal` | `enabled`                                 | `true`                                                   | Username/password + legacy-token auth. `false` = OAuth-only (requires `auth.oauth` fully configured); auth is always enforced.                |
|                 | `tokens_file`                             | `/etc/dagger-kubernetes/tokens`                          | One token per line.                                                                                                                           |
| `auth.oauth`    | `enabled`                                 | `false`                                                  | OAuth for UI login. Single active provider.                                                                                                   |
|                 | `provider`                                | `github`                                                 | `"github"` \| `"oidc"` (generic OIDC).                                                                                                        |
|                 | `allowed_orgs`                            | `[]`                                                     | GitHub: org-membership allowlist; OIDC: deprecated alias for `allowed_groups` (empty = allow all).                                           |
|                 | `allowed_teams`                           | `[]`                                                     | GitHub only: `"org/team"` slug allowlist (empty = allow all). AND-ed with `allowed_orgs` when both set.                                       |
|                 | `allowed_groups`                          | `[]`                                                     | OIDC only: groups-claim allowlist (canonical). Union with `allowed_orgs`; empty = allow all.                                                  |
|                 | `group_mappings`                          | `[]`                                                     | Regex provider-group → supervisor-group mapping: list of `{pattern, replacement}` (first-match-wins; no match drops the group; empty = no mapping). |
|                 | `mapped_group_max_runner_sessions`        | `0`                                                      | Default `max_runner_sessions` (0 = unlimited) for supervisor groups auto-created by `group_mappings`; applied only at creation time.          |
|                 | `default_group`                           | `""`                                                     | Auto-join group for new OAuth users (must exist); empty = none.                                                                               |
|                 | `admin_groups`                            | `[]`                                                     | Upstream IdP group names granting the **admin role** on login/revalidation (exact, case-sensitive, checked pre-mapping); empty = disabled.     |
|                 | `issuer_url`                              | `""`                                                     | OIDC issuer; required for `provider: oidc`.                                                                                                   |
|                 | `scopes`                                  | `["openid","profile","email","groups","offline_access"]` | OIDC scopes; `groups` requests the groups claim and `offline_access` requests a refresh token; `openid` and `offline_access` auto-appended when omitted. |
|                 | `username_claim`                          | `preferred_username`                                     | OIDC username claim; fallback `email`.                                                                                                        |
|                 | `groups_claim`                            | `groups`                                                 | OIDC groups claim (array or single string).                                                                                                   |
|                 | `cookie_secure`                           | `false`                                                  | Set `true` when TLS terminates in front of the supervisor so the `oauth_state` cookie is marked `Secure`.                                     |
| `auth.token`    | `encryption_key`                          | `""` (auto-generated)                                    | AES-256-GCM key (≥32 bytes) for token plaintext recovery (Connect page).                                                                      |
| `auth.cookie`   | `access_name` / `refresh_name`            | `dagger_kubernetes_access` / `dagger_kubernetes_refresh` | httpOnly session-cookie names (SPA auth).                                                                                                     |
|                 | `secure`                                  | `false`                                                  | Force the `Secure` flag on session cookies (TLS-terminating proxy).                                                                           |
| `auth.cors`     | `allowed_origins`                         | `[]` (same-origin)                                       | Exact-match `Origin` allowlist; empty = no `Access-Control-Allow-Origin`.                                                                     |
| `auth.security.lockout` | `enabled` / `max_failed_attempts` / `base_lockout` / `max_lockout` / `entry_ttl` / `max_entries` | `true` / `5` / `30s` / `15m` / `30m` / `4096` | Per-account exponential lockout (CWE-307).                                                                                                    |
| `auth.security.rate_limit` | `enabled` / `max_requests` / `window` / `login_throttle_attempts` / `login_throttle_window` / `max_entries` | `true` / `60` / `1m` / `10` / `5m` / `4096` | Per-IP auth DoS limit + per-account login throttle.                                                                                           |
| `auth.security.ban` | `enabled` / `max_unique_failures` / `ban_duration` / `window` / `max_entries` | `true` / `10` / `15m` / `5m` / `4096` | Credential-stuffing IP bans.                                                                                                                  |
| `auth.security.proxy` | `behind_reverse_proxy` / `trusted_proxy_cidrs` | `false` / `[]`                                     | Spoof-proof client IP extraction (CWE-290/CWE-348).                                                                                           |
| `attribution`   | `project_mappings`                        | `[]`                                                     | Ordered `{pattern, group}` rules mapping a project name (CI repo slug) to an existing supervisor group at OTLP ingest (first-match-wins; empty = disabled). |
| `database`      | `dir`                                     | `/var/lib/dagger-kubernetes`                             | Raft data dir: `raft.db`, `snapshots/`, `node-id`. Fresh-start store (no migration).                                                          |
| `raft`          | `node_id`                                 | `""` (auto-generated)                                    | Stable Raft node ID (persisted at `<dir>/node-id`).                                                                                           |
|                 | `bind_addr`                               | `:8081`                                                  | Dedicated Raft transport port.                                                                                                                |
|                 | `advertise_addr`                          | `""` (derived)                                           | Routable `host:port`; empty = derived from `<hostname>.<headless_service>.<namespace>.svc.<cluster_domain>`.                                  |
|                 | `peers`                                   | `[]` (single-node)                                       | Explicit voter list `[{id, address}]`; empty = DNS discovery.                                                                                 |
|                 | `replicas`                                | `1`                                                      | Bootstrap/static fallback voter count for DNS discovery. In Kubernetes the live StatefulSet `spec.replicas` is authoritative after startup. |
|                 | `statefulset_name`                        | `""`                                                     | StatefulSet name for DNS discovery.                                                                                                           |
|                 | `headless_service`                        | `""`                                                     | Headless Service name for stable pod DNS.                                                                                                     |
|                 | `namespace`                               | `""` (fleet ns)                                          | K8s namespace for pod DNS.                                                                                                                    |
|                 | `cluster_domain`                          | `"cluster.local"`                                        | K8s cluster DNS suffix appended to peer addresses (`<pod>.<headless>.<ns>.svc.<cluster_domain>`). Default `"cluster.local"` produces FQDN names that bypass CoreDNS negative-cache poisoning (short `.svc` names hit the cache plugin which can serve stale NXDOMAIN for up to 30 s during bootstrap). Set to `""` only when your cluster DNS does not serve the `cluster.local` suffix. |
|                 | `apply_timeout`                           | `5s`                                                     | `raft.Apply` enqueue timeout.                                                                                                                 |
|                 | `leader_wait_timeout`                     | `120s`                                                   | Startup wait for leadership.                                                                                                                  |
|                 | `snapshot_threshold`                      | `1000`                                                   | Raft log snapshot threshold.                                                                                                                  |
|                 | `snapshot_interval`                       | `10m`                                                    | Raft snapshot interval.                                                                                                                       |
|                 | `trailing_logs`                           | `256`                                                    | Raft trailing logs after snapshot.                                                                                                            |
|                 | `performance_multiplier`                  | `2.0`                                                    | Scales election/heartbeat/lease timeouts (`0 < m <= 10`, enforced at startup and at chart render). Lowered from `5.0`: a slow multiplier delays failure detection and lengthens every failover; raise it only for genuinely slow disks/CPU. |
|                 | `raft_log_cache_size`                     | `512`                                                    | In-memory Raft log cache size.                                                                                                                |
|                 | `termination_grace_period`                | `60s`                                                    | Pod termination grace. The drain context is `grace - 10s` (10s reserved for HTTP/process cleanup; preStop has no wait): 60s → 50s drain, 15s → 5s, 120s → 110s. The chart requires ≥ 15s. |
|                 | `livez_watchdog_interval`                 | `10s`                                                    | Cadence of the local process-progress probe behind `/livez` (must be `> 0`).                                                                  |
|                 | `livez_watchdog_threshold`                 | `5m`                                                     | How stale the last successful probe may get before `/livez` returns 503 `wedged` (`0` disables; otherwise must be `>= 3 x` the interval).     |
|                 | `allow_unsafe_replicas`                   | `false`                                                  | Allow an even or sub-quorum voter count (2, 4, …). Non-production only: such a cluster loses quorum on a single failure. The chart refuses to render without it and renders a `NOTES.txt` warning. |
|                 | `autopilot.enabled` / `cleanup_dead_servers` | `true` / `true`                                       | Autopilot dead-server cleanup. Reaping is desired-aware: it only targets committed servers absent from the live desired peer set (see `desired_peer_reap_after`). |
|                 | `autopilot.dead_server_last_contact_threshold` | `24h`                                              | No-contact age before autopilot considers a server dead.                                                                                      |
|                 | `autopilot.desired_peer_reap_after`       | `0s`                                                     | Minimum no-contact age before reaping a committed non-desired server. `0` derives `2 x termination_grace_period` (120s at the default 60s); a positive value below that floor is rejected at startup and at chart render. |
|                 | `autopilot.min_quorum` / `stabilization_time` / `heartbeat_interval` | `2` / `10s` / `1s`                    | Minimum voters preserved by autopilot, membership-change spacing, leader heartbeat check.                                                      |
|                 | `join.retry_interval` / `join.max_concurrent` | `2s` / `20`                                          | Membership reconcile retry cadence and worker bound.                                                                                          |
|                 | `tls.enabled`                             | `false` (chart: `true`)                                  | mTLS for the Raft transport. **Mandatory for the StatefulSet lifecycle**: with `statefulset_name` set, `replicas > 1`, or more than one static peer the supervisor refuses to start without it and the chart fails to render (plaintext Raft would carry password hashes, token ciphertexts, the JWT secret and the token-encryption key in the clear). |
|                 | `tls.trust_anchor_ca_cert`                | —                                                        | **Not supported**: `AdditionalTrustAnchorPEM` is only used when seeding a keyring with an external legacy anchor, which this project never does (runbook-only, ADR-071). The built-in shared-ca → self-signed migration injects its own trust-only anchor in code (ADR-084). |
|                 | `tls.dir`                                 | `<database.dir>/tls`                                     | Internal raft CA + per-pod leaf cert directory.                                                                                               |
|                 | `tls.pki_mode`                            | `self-signed`                                            | Transport PKI: `self-signed` (new-install default) or `shared-ca` (legacy). Changing it on a running cluster is the only action an upgrade needs: the supervisor migrates a `shared-ca` keyring to self-signed automatically and in-band (ADR-084). |
|                 | `tls.validity`                            | `8760h`                                                  | Leaf cert TTL.                                                                                                                                |
|                 | `tls.ca_validity`                         | `262800h`                                                | CA certificate validity (30 years).                                                                                                           |
|                 | `tls.rotation_period`                     | `24h`                                                    | How often TLS material is rotated.                                                                                                            |
|                 | `tls.organization`                        | `dagger-kubernetes-raft`                                 | CA/leaf subject organization.                                                                                                                 |
|                 | `tls.ca_cert` / `tls.cert` / `tls.key`    | `""`                                                     | Manual mode: pre-provisioned CA + leaf PEM paths (all three together).                                                                        |
|                 | `tls.ca_secret`                           | `""`                                                     | Auto/K8s mode: Secret name for sharing the internal CA.                                                                                       |
|                 | `tls.ca_bootstrap`                        | `false`                                                  | Auto/K8s mode: force this node to generate + write the CA (auto-detects ordinal 0).                                                           |
|                 | `tls.client_auth`                         | `true`                                                   | mTLS: require + verify peer client certs.                                                                                                     |
|                 | `tls.keyring_rotation_enabled`            | `true`                                                   | In-band phased CA/leaf auto-renewal (zero pod restarts).                                                                                      |
|                 | `tls.rotation_check_interval`             | `30s`                                                    | How often the leader checks whether a rotation is due.                                                                                        |
|                 | `tls.reload_poll_interval`                | `5s`                                                     | Manual-PEM mode: cert-manager/external file poll cadence.                                                                                     |
|                 | `tls.safety_margin`                       | `168h`                                                   | Re-issue window before a leaf expires (7d).                                                                                                   |
| `telemetry`     | `collector_url`                           | `http://otel-collector:4318`                             | OTLP/HTTP. Helm auto-wires `<release>-opentelemetry-collector.<ns>.svc:4318`.                                                                 |
|                 | `tempo_url` / `loki_url` / `victoria_url` | `http://tempo:3200` etc.                                 | Backend query APIs (auto-wired by Helm to `<release>-<svc>.<ns>.svc:<port>`).                                                                  |
| `cache`         | `s3.bucket`                               | `""`                                                     | Default bucket for the CLI cache.                                                                                                             |
|                 | `s3.region`                               | `us-east-1`                                              | S3 region (required by AWS S3; ignored by MinIO).                                                                                             |
|                 | `s3.endpoint`                             | `""` (chart: MinIO Service)                              | S3-compatible endpoint (`host[:port]`) for the shared S3 client (CLI cache). Empty = the supervisor logs a WARN and disables the S3-backed CLI cache. |
|                 | `s3.use_ssl`                              | `true`                                                   | Use HTTPS for the S3 endpoint.                                                                                                                |
|                 | `s3.access_key` / `s3.secret_key`         | `""`                                                     | S3 credentials (env/Secret only; empty falls back to the AWS env chain).                                                                      |
| `image_cache`   | `mirrors`                                 | `[]` (chart: generated mirrors)                          | Read-only mirror endpoints `{id, host, upstream, internal_addr, external_addr, backend, tls}` rendered from the deployed Zot mirrors. `external_addr` is the node-reachable mirror ingress host used for engine-image routing; `tls: true` marks an HTTPS mirror and is the legacy engine-image routing fallback (see "Local image cache"). |
|                 | `tls_ca_path`                             | `""`                                                     | PEM CA bundle used to verify HTTPS mirrors (`tls: true`); empty = system trust pool. Chart: mounted from `imageCache.tls.caSecretName` at `/etc/dagger-kubernetes/image-cache-ca/<key>`; a load failure fails startup. |
|                 | `gc.enabled`                              | `false`                                                  | Master switch for the image-cache TTL garbage collector (opt-in; see "Automatic TTL prune" below and [ADR-079](design/ADR-079-image-cache-ttl-gc.md)). Requires at least one mirror. |
|                 | `gc.max_age`                              | `168h`                                                   | Prune cached tags with no activity for this long (7d; minimum 1h). |
|                 | `gc.schedule`                             | `1h`                                                     | Image-cache GC sweeper ticker interval (runs only on the Raft leader). |
|                 | `gc.dry_run`                              | `false`                                                  | Report prune candidates without deleting manifests. Enable first to validate candidates. |
| `history`       | `gc.enabled`                              | `false`                                                  | Master switch for the history auto-purge sweeper.                                                                                             |
|                 | `gc.max_age`                              | `720h`                                                   | Purge traces whose last update is older than this (30d).                                                                                      |
|                 | `gc.schedule`                             | `1h`                                                     | History sweeper ticker interval.                                                                                                              |
| `pipeline`      | `disconnect_grace`                        | `0s`                                                     | Linger window before a closed tunnel fails the trace; `0s` = immediate.                                                                       |
|                 | `stale_sweep.enabled`                     | `true`                                                   | Master switch for the pipeline stale-trace sweeper.                                                                                           |
|                 | `stale_sweep.schedule`                    | `1m`                                                     | Stale sweeper ticker interval.                                                                                                                |
|                 | `stale_sweep.stale_after`                 | `5m`                                                     | Mark running traces with no active lease failed once older than this.                                                                         |
|                 | `metrics.enabled`                         | `true`                                                   | Serve `GET /api/v1/traces/:id/metrics` and `GET /api/v1/fleet/:version/metrics` (engine resource charts).                                     |
|                 | `metrics.step`                            | `15s`                                                    | `query_range` resolution for both metrics endpoints; must be > 0 when enabled.                                                                |
| `fleet`         | `namespace`                               | `dagger-kubernetes`                                      | K8s namespace for engine pods.                                                                                                                |
|                 | `max_replicas_per_version`                | `3`                                                      | Autoscaler ceiling per version.                                                                                                               |
|                 | `max_sessions_per_replica`                | `8`                                                      | Sessions pinned per pod.                                                                                                                      |
|                 | `replica_idle_ttl`                        | `5m`                                                     | Idle pod TTL before scale-down.                                                                                                               |
|                 | `version_retention`                       | `24h`                                                    | Idle version GC: delete a version's StatefulSet + Service after this long with zero replicas and no pinned sessions (`<= 0` disables; positive values `< 1m` rejected). |
|                 | `engine_wait_ready_timeout`               | `10m`                                                    | Bound on waiting for a newly scaled or pending engine pod to become Ready on the leader (`0 < value <= 1h`, must not exceed `server.forward_retry.response_header_timeout`). |
|                 | `engine_extra_env`                        | `{}`                                                     | Extra env vars on engine pods (proxy vars etc.).                                                                                              |
|                 | `engine_extra_env_from`                   | `{}`                                                     | Env vars from Secret keys (proxy credentials).                                                                                                |
|                 | `engine_ca_secret`                        | `""`                                                     | Secret with custom CA PEM bundle; empty = off.                                                                                                |
|                 | `engine_ca_secret_key`                    | `ca.crt`                                                 | Key inside `engine_ca_secret`.                                                                                                                |
|                 | `engine_debug`                            | `false`                                                  | `engine.json`: `logLevel: "debug"`.                                                                                                            |
|                 | `engine_log_format`                       | `json`                                                   | **Supervisor-only**; the engine hardcodes its text formatter, so this is not rendered into `engine.json`.                                       |
|                 | `engine_registry_mirrors`                 | `{}`                                                     | `engine.json` registry mirrors (`registries[host].mirrors`).                                                                                  |
|                 | `engine_registry_mirrors_http`            | `[]` (chart: generated plaintext mirror hosts)           | `engine.json`: `registries[host].http = true` per entry (plaintext HTTP mirrors; the chart populates it from the image-cache mirrors and omits TLS mirrors, which BuildKit dials over HTTPS). |
| `ca`            | `minting_ca_secret`                       | `supervisor-minting-ca`                                  | K8s Secret for the minting CA (holds the CA private key). **Auto-bootstrapped** on first boot; set `supervisor.dataplane.tls.caCrt`/`caKey` (Helm) to bring an existing CA. |
|                 | `minting_ca_configmap`                    | `supervisor-minting-ca-bundle`                           | K8s ConfigMap the leader keeps in sync with the public minting CA trust bundle (key `ca.crt`, certificates only — never the private key) for Gateway API `BackendTLSPolicy`; tracks phased rotation (dual-trust during the overlap). `""` disables publishing. |
|                 | `client_cert_ttl`                         | `2h`                                                     | TTL of minted client certs.                                                                                                                   |
|                 | `keyring_rotation_enabled`                | `true`                                                   | Zero-downtime phased Minting CA rotation for the engine/data-plane/internal-control mTLS plane.                                               |
|                 | `rotation_period`                         | `24h`                                                    | Minting CA rotation cadence; must be `>= 2 * client_cert_ttl` when rotation is enabled.                                                       |
|                 | `rotation_check_interval`                 | `30s`                                                    | How often the leader checks whether a rotation is due.                                                                                        |
|                 | `validity` / `ca_validity` / `safety_margin` | `8760h` / `262800h` / `168h`                          | Leaf validity / CA validity / re-issue window.                                                                                                |
| `supervisor.dataplane.tls` | `provider`                        | `embedded`                                               | Server cert source: `embedded` (auto, self-signed) \| `cert-manager` \| `external`. Chart auto-switches when `dataCert.enabled` or `dataIngress.tls.secretName` is set. Minting CA is auto-bootstrapped for all. |
|                 | `cert_path` / `key_path`                  | see loader                                               | PEM paths for the `cert-manager`/`external` providers (chart auto-wires cert-manager/dataIngress to `/etc/dagger-kubernetes/data-tls`).        |
|                 | `reload_poll_interval`                    | `5s`                                                     | `cert-manager`/`external` mode: poll cadence for hot-reloading renewed server certs.                                                          |
|                 | `lease_ttl`                               | `2m`                                                     | Lease TTL; clients renew before expiry.                                                                                                       |
| `version`       | `floor`                                   | `v0.19.0`                                                | Minimum engine version.                                                                                                                       |
|                 | `allowlist`                               | —                                                        | Admitted versions. Entries may be a minor series (`0.21`, `1.0`), a pre-release track (`1.0.0-beta`), or an exact version (`v1.0.0-beta.28`). Empty = allow all `>= floor`. |
| `ci.github`     | `job_summary` / `check_runs`              | `true` / `true`                                          | CI niceties.                                                                                                                                  |
| `ci.jenkins`    | `dynamic_stages`                          | `true`                                                   | Dynamic-stages mode; gates the `steps_*` validation.                                                                                             |
|                 | `steps_poll_interval`                     | `2s`                                                     | How often the CI wrapper polls the supervisor for new steps/logs.                                                                                |
|                 | `steps_max_depth`                         | `8`                                                      | Maximum nested step depth surfaced (0 = unlimited).                                                                                             |
| `ci.drone`      | `config_extension`                        | `true`                                                   |                                                                                                                                               |
| `cli`           | `enabled`                                 | `true`                                                   | On-the-fly Dagger CLI provisioning addon.                                                                                                    |
|                 | `s3_bucket`                               | `""` (`cache.s3.bucket`)                                 | CLI-tarball bucket; empty falls back to `cache.s3.bucket`.                                                                                    |
|                 | `s3_prefix`                               | `cli-cache`                                              | S3 key prefix for CLI tarballs.                                                                                                               |
|                 | `release_list_ttl`                        | `1h`                                                     | In-memory upstream release-list TTL.                                                                                                          |
|                 | `download_timeout`                        | `5m`                                                     | Outbound upstream fetch timeout.                                                                                                              |
|                 | `upstream.releases_url`                   | `https://api.github.com/repos/dagger/dagger/releases`    | Release discovery (mirror-able).                                                                                                              |
|                 | `upstream.download_base`                  | `https://github.com/dagger/dagger/releases/download`     | Tarball + checksums.txt base (mirror-able).                                                                                                   |
|                 | `upstream.github_token`                   | `""`                                                     | Optional GitHub API token (set via `DAGGER_KUBERNETES_CLI_UPSTREAM_GITHUB_TOKEN`; never in the file).                                          |
| `log_level`     | —                                         | `info`                                                   | `debug`/`info`/`warn`/`error`.                                                                                                                |
| `log_format`    | —                                         | `json`                                                   | Supervisor log format: `json` / `text`.                                                                                                       |
| `otel`          | `otlp_endpoint`                           | `""`                                                     | If set, the Supervisor exports its own OTLP here.                                                                                             |
|                 | `ingest_max_body_size`                    | `67108864` (64 MiB)                                      | OTLP ingest request-body cap in bytes (`0` = default). Separate from the 4 MiB control-API cap. Keep the exposition in lock step: `ingress.proxyBodySize` (Ingress) or `gateway.control.maxBodySize` (`ClientSettingsPolicy`). |
| `forge.github.oauth` | `refresh_enabled`                    | `true`                                                   | Rotate expiring GitHub OAuth App tokens (device flow refreshes without a secret; redirect flow needs `client_secret`). `false` = pre-refresh behavior (token dies at expiry → `revoked` + reconnect). |
|                 | `refresh_skew`                            | `5m`                                                     | Proactive-rotation window before access-token expiry (0..1h).                                                                                  |

Durations are parsed by Viper (e.g. `"5m"`, `"24h"`, `"2m"`).

---

## Organizations & multi-tenancy

`Organization` is the root namespace: every group, project, secret, trace,
workflow, check, and runner fleet belongs to exactly one organization. A
deployment bootstraps one protected organization with the immutable slug
`default` and a generated storage UID (`org-<16hex>`); single-tenant installs
need no configuration and all quotas default to `0` (unlimited).

- **Creating tenants.** Only a global `RoleAdmin` may create organizations
  (`POST /api/v1/orgs`, `/admin/orgs`, or GraphQL `createQuickstartOrg`). A user
  with no membership sees "No organization access" until an administrator adds
  them (`PUT /api/v1/orgs/:org/members`) or an OAuth `group_mappings[].org`
  rule assigns them.
- **Selecting a tenant.** Every request resolves an organization from the
  org-scoped `dag_<slug>_` token, the `:org` path segment, the `X-Dagger-Org`
  header, or `?org=`. Without a selector, a single accessible organization is
  auto-selected; two or more return `400 ambiguous organization`, zero returns
  `403`. The UI stores the active slug in
  `localStorage["dagger_kubernetes_active_org"]` and falls back to the first
  accessible organization alphabetically.
- **CI tokens.** Org tokens (`dag_<slug>_…`) are self-identifying and
  recommended for CI. Personal tokens (`dct_…`) need `DAGGER_ORG=<slug>` (or
  `X-Dagger-Org`) when the user belongs to more than one organization:
  ```bash
  export DAGGER_CLOUD_TOKEN='dag_default_...'
  export DAGGER_ENGINE='cloud'
  export DAGGER_CLOUD_URL='https://supv.example.com'
  export _EXPERIMENTAL_DAGGER_RUNNER_HOST='dagger-cloud://self'
  ```
- **Quotas.** `org.default_quotas` sets cluster-wide soft/hard defaults;
  `PUT /api/v1/orgs/:org/quotas` overrides them per organization (audited at
  info level). Soft limits emit `X-Dagger-Quota-Warning`; hard limits return
  `429` for every role, including administrators. Resources: groups, projects,
  members, concurrent sessions, engines, cache bytes, and pipeline retention.
  The `cache_bytes` check on a remote-cache *upload* is an **estimate**: it sums
  the declared blob sizes and pack totals in the upload message. Opaque digests
  that arrive without a declared size (or only in `digests`) are not counted
  there, so such an upload can exceed the hard cap; the single-bundle `Export`
  path is instead enforced on the exact bundle length and is hard-capped. The
  periodic `GC` still evicts down to the hard cap using the sizes recorded in
  the cache index.
- **Storage layout.** Tenant objects use
  `orgs/<org_id>/<remote.prefix>/…`, `orgs/<org_id>/artifacts/…`, and
  `orgs/<org_id>/otlp-archive/…` in the shared bucket. The CLI tarball cache and
  the Zot image mirror stay cluster-global.
- **NetworkPolicy.** Engine pods carry `app: dagger-engine` and
  `dagger-kubernetes.io/org: org-<16hex>`, so cross-tenant pod traffic can be
  denied while supervisor ingress on `:9999` is allowed:
  ```yaml
  apiVersion: networking.k8s.io/v1
  kind: NetworkPolicy
  metadata:
    name: engine-tenant-isolation
  spec:
    podSelector:
      matchLabels:
        app: dagger-engine
    policyTypes: [Ingress]
    ingress:
      - from:
          - podSelector:
              matchLabels:
                app.kubernetes.io/name: dagger-kubernetes
        ports:
          - port: 9999
  ```
  For strict cross-tenant denial, use a Cilium policy that matches
  `dagger-kubernetes.io/org` on both ends.

## Running the Supervisor

From source:

```bash
go build -trimpath -ldflags "-s -w" -o dagger-kubernetes-ci ./cmd/ci
go build -trimpath -ldflags "-s -w" -o supervisor ./cmd/api
./supervisor --config=config/config.app.yaml
```

Or via the published Docker image from GHCR:

```bash
docker run -p 8080:8080 -p 8443:8443 \
  -v "$PWD/config/config.app.yaml:/etc/dagger-kubernetes/config.app.yaml:ro" \
  -v "$PWD/tokens:/etc/dagger-kubernetes/tokens:ro" \
  ghcr.io/disaster37/dagger-kubernetes:latest
```

To build from source:

```bash
docker build -t dagger-kubernetes/supervisor:latest .
docker run -p 8080:8080 -p 8443:8443 \
  -v "$PWD/config/config.app.yaml:/etc/dagger-kubernetes/config.app.yaml:ro" \
  -v "$PWD/tokens:/etc/dagger-kubernetes/tokens:ro" \
  dagger-kubernetes/supervisor:latest
```

Health + metrics endpoints (control port). All four are **unauthenticated by
design** (SEC-012/013) so kubelet probes and Prometheus can reach them without
credentials:

- `GET /livez`    — liveness for the Raft lifecycle. Never membership-gated
  (a draining, removed, or keyring-waiting pod is not restarted mid-transition),
  but not unconditionally 200 either: a process-progress watchdog returns
  `503 {"status":"wedged"}` when no Raft progress probe has succeeded within
  `raft.livez_watchdog_threshold` (default `5m`, `0` disables). The chart's
  liveness probe calls it.
- `GET /healthz`  — liveness for the HTTP/status rollup (200 always; a down
  sidecar is reported as `degraded`, never a restart)
- `GET /readyz`   — readiness (503 while the Raft consensus layer is not in a
  clean state: not caught up, draining, removed, or a keyring install failure)
- `GET /startup`  — startup probe (200 once the node has joined the cluster)
- `GET /metrics`  — Prometheus exposition; carry no user data but do expose
  deployment telemetry, so keep the control port restricted to probes, the
  scraper, and the ingress (see [Security notes](#security-notes))

---

## Engine fleet

Engines run as a **per-version Kubernetes StatefulSet**, e.g.
`dagger-engine-v0-21-4`. The autoscaler (configured under `fleet:`) scales
each StatefulSet up to `max_replicas_per_version` based on active leases; pods
with no active sessions for `replica_idle_ttl` are scaled down. A version that
has zero replicas and no pinned sessions for `version_retention` (default
`24h`; `<= 0` disables, positive values below `1m` are rejected) is garbage
collected: the supervisor deletes its
Service and StatefulSet (the StatefulSet PVC retention policy removes its
disk).

Provisioning waits for a new or pending engine pod to become Ready for at most
`fleet.engine_wait_ready_timeout` (default `10m`). If a not-ready replica for
the version already exists, `POST /v1/engines` attaches to and waits on that
pending pod instead of scaling up a duplicate; at the version ceiling it still
answers `429 no engine capacity`. Provisioning failures are mapped honestly:
capacity/quota → `429`, wait timeout → `504` with `Retry-After` (retry to attach
to the starting engine), `ImagePullBackOff`/`InvalidImageName` or a stale
`ErrImagePull` → `500` with the pull reason (short reason token only; the raw
Kubernetes waiting message, which may embed internal registry addresses, stays
in server-side logs), other failures → `500`. The
leader-side provisioning context is detached from the client disconnect and
bounded by that wait budget plus 2 minutes, so a slow follower→leader forward
cannot orphan the pod or push the lease into a local-only registration.

The fleet provider contains both a stub (in-memory, for testing) and a real
Kubernetes provider (`internal/repository/k8s_provider.go`) that manages StatefulSets,
Services, Pods, PVCs, and ConfigMaps.

Each engine pod gets its own PVC (`volumeClaimTemplate`, storage class
`fleet.engine_storage_class`, size `fleet.engine_storage_size`). Extra labels
can be added to those PVCs via `fleet.engine_pvc_labels` (map, e.g.
`{"backup": "weekly"}`); they are merged with the managed
`app=dagger-engine`/`version=<v>` labels, which take precedence on conflicts.

### Enterprise engine environment

The supervisor can inject proxy settings, a custom CA bundle, and a generated
Dagger `engine.json` into every engine pod, driven by `fleet.*` config:

- **Proxy env vars** (`fleet.engine_extra_env`, `map[string]string`) —
  injected as literal env vars on the engine container, sorted by name for
  deterministic pod specs. Covers `HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY` and
  their lowercase variants, plus any future env (e.g.
  `KUBERNETES_SERVICE_HOST`).
- **Secret-sourced env vars** (`fleet.engine_extra_env_from`,
  `map[string]{secretName, key}`) — each entry is injected as an env var
  sourced from a Kubernetes Secret key (`SecretKeyRef`, not `Optional`).
  Use this for credentials that must never appear in plaintext config or
  Helm values, e.g. an authenticated proxy whose `HTTP_PROXY` value is
  `http://user:pass@proxy.corp.example:3128`. If the referenced Secret or
  key is missing in the cluster, the pod stays in `CreateContainerConfig`
  error until the operator fixes the Secret — the engine cannot reach the
  network without the proxy credentials anyway, so silent fallback is
  undesirable. The supervisor validates at startup that no env name is
  duplicated across `engine_extra_env` and `engine_extra_env_from` and that no
  name is empty. It no longer injects `DAGGER_KUBERNETES_TOKEN` into engine pods
  (the S3 cache backend needs no engine→proxy bearer), so that name is no
  longer reserved.
- **Custom CA bundle** (`fleet.engine_ca_secret` + `engine_ca_secret_key`,
  default `ca.crt`) — references an existing K8s Secret holding a PEM CA
  bundle. The bundle is mounted read-only at
  `/etc/ssl/certs/custom-ca.pem` (the Secret key is normalized to file
  `ca.crt` via a volume `Items` projection, so any key name works), and
  `SSL_CERT_FILE` + `NODE_EXTRA_CA_CERTS` are pointed at it. The volume is
  NOT `Optional`: a missing Secret/key fails the pod loudly rather than
  running with a dangling `SSL_CERT_FILE`. Empty `engine_ca_secret`
  disables CA injection entirely (pre-change behavior).
- **Generated `engine.json`** (`fleet.engine_debug`,
  `fleet.engine_registry_mirrors`, `fleet.engine_registry_mirrors_http`) — the
  supervisor renders the engine's own JSON config (`engine/config.Config`) and
  stores each render in the fleet-wide ConfigMap `dagger-engine-config` under
  **one key per engine version** (`engine-<sanitized-version>.json`, e.g.
  `engine-v0.21.12.json`), ensured on every `EnsureStatefulSet` (i.e. on every
  acquire). Each StatefulSet projects **only its own key** onto
  `engine.json` (`KeyToPath{Key: <version key>, Path: "engine.json"}`), together
  with the `engine-image-auth` Secret, into one engine-config volume mounted at
  `/etc/dagger`, so the file lands at `/etc/dagger/engine.json` and the Secret
  entry at `/etc/dagger/.dockerconfigjson`. The Dagger engine reads
  `/etc/dagger/engine.json` through `config.LoadDefault()`: it is the only
  config channel that carries `logLevel`, `registries` and `remoteCache`
  (`engine.toml` is BuildKit-only and was never read for these). (A file
  `subPath` mount nested under the Secret's directory mount is rejected by runc
  with `... not a directory`; the projected volume avoids that.)

  **Per-version keys, never a shared `engine.json`.** The ConfigMap is
  re-rendered on every `EnsureStatefulSet(version)`; with a single shared key
  the last provisioned version wins, so a restarted 0.21.x pod could mount the
  beta.28 render and exit on its `remoteCache` key. Version characters outside
  the ConfigMap key alphabet are sanitized and, when that rewrite is lossy, a
  short digest of the raw tag is appended so distinct versions never collide.
  Keys are **not pruned**: a prune would race a concurrent acquire (which
  writes the key before creating the StatefulSet) and a missing projected key
  leaves a pod unmountable. The leak is one key of a few hundred bytes per
  engine version ever provisioned, and an empty render writes no key. The
  projection is **not** `Optional`: a missing key keeps the pod in
  `ContainerCreating` with a `couldn't find key` event rather than falling back
  to another version's render.

  **The file is version-gated and fatal on unknown keys.** The engine decodes
  `engine.json` with `DisallowUnknownFields` and exits on a config error, so
  the renderer emits only what the target release's `engine/config.Config`
  declares:
  - every engine: `logLevel` (`"debug"` when `fleet.engine_debug`, omitted
    otherwise) and `registries` (mirrors plus `http: true` for plaintext
    mirror hosts — the chart populates `engine_registry_mirrors_http` from the
    local image-cache mirrors);
  - `remoteCache.url` **only for engines `>= v1.0.0-beta.28`**. All 0.x
    releases (including 0.21.x) and the 1.0 betas before beta.28 have no
    `RemoteCache` field (or no remote-cache package) and would fail config
    load on the unknown key. Unparseable/custom tags (`dev`, a git SHA, …)
    fail closed: no `remoteCache`, so such an engine never dials `/v1/engine`.

  `fleet.engine_log_format` is **supervisor-only**: the engine hardcodes its
  text log formatter (`logrus.TextFormatter` + slog text handler), so the value
  is not rendered into `engine.json` and changing it has no effect on engine
  logs. Config edits propagate to new pods on the next acquire; already-running
  pods keep the old config until restarted or scaled. When a version's rendered
  config is empty (debug=false, no mirrors, no gated remote cache), its
  StatefulSet falls back to the Secret-only volume and no key is written for
  it. `engine.json` never carries a token: engine tokens stay in
  `Secret/dagger-engine-token-<orgID>` and are injected via `SecretKeyRef`.

See [ADR-011](design/ADR-011-engine-env-ca-config-injection.md) for the
full rationale and alternatives considered.

---

## Caching

### CLI cache (S3)

The supervisor's on-the-fly Dagger CLI addon (`cli.enabled`) stores verified
CLI tarballs in a **S3-compatible object store** (MinIO when the Helm subchart
is enabled, or any external S3 endpoint) under
`cli-cache/<version>/<os>/<arch>/<filename>`. The S3 client is configured once
under `cache.s3.*` (endpoint, region, SSL — credentials are injected from
Kubernetes Secrets, never rendered into this config):

```yaml
cache:
  s3:
    bucket: "dagger-cache"
    region: "us-east-1"
    endpoint: "minio.dagger-kubernetes.svc:9000"  # <service>.<namespace>.svc form (see CONTRIBUTING.md)
    use_ssl: false
    access_key: ""                  # set via env/secret in production
    secret_key: ""
cli:
  s3_bucket: ""                     # empty = cache.s3.bucket
  s3_prefix: "cli-cache"
```

Credentials are never rendered into the config file. With bundled MinIO, the
default `minio.rootUser/rootPassword` mode renders `engine-s3-auth` (keys
`accessKey`/`secretKey`) and injects it into the supervisor as
`DAGGER_KUBERNETES_CACHE_S3_ACCESS_KEY` / `..._SECRET_KEY`. Alternatively,
`minio.existingSecret` references a pre-existing Secret directly; it must contain
`rootUser`/`rootPassword`, takes precedence over the explicit root values, and
is shared by MinIO, the supervisor and image-cache mirrors without rendering
`engine-s3-auth`:

```bash
kubectl -n <namespace> create secret generic minio-root \
  --from-literal=rootUser=... --from-literal=rootPassword=...
```

```yaml
minio:
  existingSecret: minio-root
```

Rotating explicit root values rolls the supervisor, MinIO and Zot mirrors via
their checksum annotations. After rotating an existing Secret's data, roll out
the consuming workloads manually; its data is not part of the chart's
`checksum/secret`. `minio.existingSecret` requires `minio.enabled=true` and
fails the render otherwise. With an external S3 provider, create
`engine-s3-auth` with `accessKey`/`secretKey` yourself (or inject the keys via
env) and set `supervisor.config.cache.s3.endpoint`.

The CLI-cache (`cli-cache/`) prefix is never swept — it uses immutable
versioned keys.

### Local engine cache (warm start)

Each engine pod keeps its BuildKit **local** cache on a per-pod PVC
(`/var/lib/dagger/worker`). The PVC uses the StatefulSet's default retention
policy: it survives scale-down (`WhenScaled: Retain`, so an engine re-created
for the same version — scale-out, node migration — reuses its warm cache) and
is deleted only when the version's StatefulSet is deleted (`WhenDeleted:
Delete`, i.e. the idle-version GC).

There is **no shared snapshot sync**: the former `cache.sync.*` config, the
`cache-restore` init container, and the `cache-sync` sidecar were removed
(2026-09). Restoring large snapshots on fresh pods was slow and could restore
data that was never used; the retained PVC already provides warm starts. A
brand-new PVC starts cold and re-fills from the remote BuildKit cache and the
upstream registries.

### Purging the local cache (admin)

The Runners page shows a per-version **"Purge cache"** button (admin-only). It
calls `POST /api/v1/fleet/:version/purge-cache` and returns an
`EngineCachePurgeResult` with a per-pod prune outcome (`pods[]`) and a
per-PVC deletion outcome (`pvcs[]`). `GET` on the same path returns the last
recorded result.

What it does, per engine version:

1. **Live prune on every pod.** The supervisor speaks the engine's session HTTP
   protocol directly over plaintext TCP (`POST http://<pod-ip>:9999/query` with
   a synthetic `X-Dagger-Client-Metadata` header) and runs the dagql mutation
   `{ engine { localCache { prune(useDefaultPolicy: false) } } }` concurrently on
   **all** pods of the version's StatefulSet. No `dagger` CLI subprocess and no
   scale-to-zero — the engines stay up and available. The purge is
   **purely local**: it has no sync/push follow-up, and the result's
   `pods[]` entries carry only `pod_name`, `ordinal`, `pruned`, and `error`
   (the former `synced` field was removed with the worker-cache sync).

2. **Delete the PVCs of runners that are not running.** Once every pod has been
   pruned, the supervisor lists the version's PVCs (label selector
   `app=dagger-engine,version=<v>`) and deletes every PVC whose ordinal has no
   non-terminating pod — the PVCs the StatefulSet retains after a scale-down
   (`WhenScaled: Retain`) and, when the version is scaled to zero, all of them.
   PVCs of running, starting and pending pods are never touched. A terminating
   pod's ordinal counts as "not running", so its PVC deletion is requested, but
   Kubernetes defers the actual volume removal until the pod releases the claim
   (safe). The outcome is reported in `pvcs[]` (`pvc_name`, `ordinal`,
   `deleted`, `error`).

Semantics and caveats:

- **Admin-only.** Both routes are gated by `adminOnly`.
- **Allowed with running sessions.** `useDefaultPolicy:false` prunes only
  *releasable* entries, so a live prune does not corrupt in-flight pipelines.
  There is no pinned-session refusal.
- **Idempotent.** Re-running after a completed/failed purge is safe: pruning an
  already-pruned cache is a no-op, and deleting an already-deleted PVC reports
  success (`NotFound` is treated as success).
- **Per-version serialization.** A concurrent purge of the same version returns
  `409 purge already in progress`; different versions can purge in parallel.
- **No `cli.enabled` requirement.** The endpoint needs only a Kubernetes
  clientset + fleet provider (always true in the live deployment) and reachable
  target pods. PVC listing/deletion uses `persistentvolumeclaims`
  `list`/`delete`, already granted by the chart's RBAC.
- **Failure reporting.** A pod that fails to prune keeps its cache; its error is
  reported in `pods[].error`. A PVC that fails to delete is reported in
  `pvcs[].error` (logged at WARN) and the remaining PVCs still proceed. The
  aggregate state is `completed` whenever the orchestration ran over all
  targeted pods and PVCs (even with per-pod/per-PVC failures); `failed` is
  reserved for precondition failures (fleet not found, listing pods or PVCs
  failed).
- **Zero replicas.** The prune step is a no-op (`replicas:0`), but the deletion
  step still removes the version's retained PVCs. When there are neither pods
  nor PVCs, the message stays `no running engine pods; nothing to prune`.
- **Status is in-memory.** A supervisor restart loses the last result; re-running
  is idempotent.

---

## Local image cache (Zot on-demand mirror)

The chart can run a **local image cache**: one [Zot](https://zotregistry.dev/)
OCI registry per upstream registry, acting as an **on-demand pull-through
cache**, backed by the shared MinIO/S3 store (Helm: `imageCache.enabled`,
default `false`). Every enabled upstream gets a `Deployment` +
`<name>-zot-config` ConfigMap + `Service` in the release namespace, and the
generated mirror addresses are merged into the engine's `engine.json`
(`registries`) so pipeline image pulls hit the mirror first. See
[ADR-033](design/ADR-033-local-image-mirror.md).

Zot's `extensions.sync` fetches an upstream image on the first request
(`onDemand: true`) and serves it from cache afterwards; by default there is
**no TTL** — invalidate explicitly with the admin image-cache prune (below), or
opt in to the automatic TTL garbage collector ("Automatic TTL prune" below).

### Streaming cold pulls (default)

The chart pins Zot `v2.1.24` and enables **streaming on-demand sync**
(`imageCache.sync.stream: true`). On a cache miss Zot returns the upstream
manifest immediately and serves each blob to the client while it downloads and
commits it in the background, instead of blocking the manifest request until
the whole image is copied. This matters for large images such as the Dagger
engine (~550 MB): a blocking cold sync takes over a minute, while
containerd/kubelet aborts a manifest request after 30 s without response
headers (`net/http: timeout awaiting response headers`). Streaming keeps the
first pull inside that deadline, so pre-warming a new engine tag is no longer
required.

Requirements and knobs:

- `stream` requires `onDemand` and an `https://` upstream with
  `tlsVerify: true`. The chart fails to render otherwise. Set
  `imageCache.sync.stream: false` for a plaintext custom upstream.
- Streaming is incompatible with `maxRetries`/`retryDelay`; the chart omits
  them while `stream` is true.
- `imageCache.sync.writeTimeout` (default `30m`) maps to `http.writeTimeout`
  and must cover the slowest blob pull: a streamed blob is sent within one
  response, so a shorter deadline cuts the client off mid-blob.
- `imageCache.sync.maxConcurrentStreams` (default `512`) caps concurrent
  distinct blobs, not images. One blob past the cap aborts the whole stream and
  falls back to a blocking on-demand sync, so the cap must exceed the layer
  count of the largest mirrored image. Current Dagger engine images have about
  125 layers; `512` leaves headroom for several concurrent cold pulls.
- `imageCache.sync.manifestCheckInterval` defaults to `-1s`: a tag that is
  already cached is served without contacting upstream, even after a restart.
  This matches the no-TTL contract and avoids blocking a pull on an upstream
  check; prune the tag to pick up a repushed upstream tag. Set it to `0` to
  check upstream on every request, or a positive duration to throttle checks.
- `imageCache.sync.manifestCheckTimeout` (default `10s`) bounds the upstream
  manifest check; past it a locally stored manifest is served.

`http.compat: ["docker2s2"]` keeps Docker media types. Streaming never converts
a manifest, so the streamed digest always matches the committed copy
(`preserveDigest` is deprecated and ignored when streaming). `@digest` pulls and
prune-by-digest keep working.

### Presets and custom registries

| Preset | Upstream | Default |
|---|---|---|
| `docker.io` | `https://registry-1.docker.io` | enabled |
| `ghcr.io` | `https://ghcr.io` | enabled |
| `public.ecr.aws` | `https://public.ecr.aws` | enabled |
| `quay.io` | `https://quay.io` | enabled |
| `gcr.io` | `https://gcr.io` | disabled |
| `registry.dagger.io` | `https://registry.dagger.io` | disabled |

Private ECR/GAR/Harbor or any other upstream goes in
`imageCache.registries` (`{host, remoteUrl, username, passwordSecretRef}`):

```yaml
imageCache:
  enabled: true
  registries:
    - host: "123456789012.dkr.ecr.us-east-1.amazonaws.com"
      remoteUrl: "https://123456789012.dkr.ecr.us-east-1.amazonaws.com"
      username: "AWS"
      passwordSecretRef: { name: "ecr-creds", key: "password" }
```

The mirror address is deterministic —
`<release>-<slug>-mirror.<namespace>.svc:5000`, with `slug` derived from the
upstream host (`docker.io` → `docker-io`) — so it lines up 1:1 with the
`engine.json` mirror entry. A slug collision between two upstreams fails `helm
template`. Private-upstream credentials (`imageCache.registries[].username`/
`passwordSecretRef`) are **not rendered yet**: v1 presets are public, and
private registries are a documented follow-up (Zot `extensions.sync.
credentialsFile`).

### Storage, GC, and invalidation

`imageCache.storage.backend` selects the cache storage:

- `s3` (default) — Zot's `storage.storageDriver` (`name: s3`) points at the
  `image-cache` bucket (`imageCache.storage.s3.bucket`, auto-created by the
  MinIO subchart; endpoint auto-wired to the in-cluster MinIO Service when
  `minio.enabled`). Credentials are injected as `AWS_ACCESS_KEY_ID`/
  `AWS_SECRET_ACCESS_KEY` from the chart-managed `engine-s3-auth` Secret or,
  with `minio.existingSecret`, directly from that Secret's `rootUser`/
  `rootPassword` keys, never embedded in the ConfigMap.
- `pvc` — per-mirror `PersistentVolumeClaim`
  (`imageCache.storage.pvc.storageClass`/`size`, default `20Gi`).

Zot runs **online GC** (no stop-the-world step): deleting a manifest unlinks it
immediately and the referenced blobs are reclaimed automatically once their
unreferenced age exceeds `imageCache.gc.delay` (default `2h`) on the next
`imageCache.gc.interval` cycle (default `1h`); `imageCache.gc.timeWindow`
optionally restricts GC to a daily off-peak window. `imageCache.dedupe` is
**disabled by default**: Zot rejects `storage.dedupe` with the S3 driver
("no remote database configured") unless a remote cache/DB (e.g. Redis) is
configured, which this chart does not render — a dedupe-capable backend is a
documented follow-up. There is **no** offline `registry garbage-collect`
procedure and no delete-enable flag — Zot always allows manifest deletion (no
auth configured).

Because `extensions.sync` must stage downloads locally, the chart always renders
`extensions.sync.downloadDir` (`imageCache.sync.downloadDir`, default
`/var/lib/registry/sync`). The path lives under the mirror's mounted data volume
(`/var/lib/registry`) for both backends — the `s3` backend's `rootDirectory`
emptyDir and the `pvc` backend's PVC — so it is writable in both cases. Zot
requires this key with S3 storage; omitting it makes the mirror pod fail at
startup.

The mirrors are unauthenticated plaintext HTTP inside the cluster by default,
so engines need no credential for them. `engine-image-auth` (`.dockerconfigjson`)
is still used by the kubelet for the engine image itself and for registries that
are not mirrored.

### TLS mirrors and the engine image (ADR-043)

`imageCache.tls.enabled: true` (requires `imageCache.tls.secretName`, a Secret
with `tls.crt` + `tls.key` valid for every mirror hostname — a wildcard
`*.<namespace>.svc` cert covers all mirrors) makes every Zot mirror serve
HTTPS: the chart mounts the cert/key at `/etc/zot/tls`, renders
`http.tls` into each `config.json`, and switches the mirror probes to
`scheme: HTTPS`. The mirror CA itself goes in `imageCache.tls.caSecretName`
(key `imageCache.tls.caSecretKey`, default `ca.crt`); the chart mounts it into
the supervisor at `/etc/dagger-kubernetes/image-cache-ca/` and points
`image_cache.tls_ca_path` at it, so the supervisor's admin image-cache client
verifies HTTPS mirrors (a load failure fails startup).

With TLS enabled the chart:

- renders `image_cache.mirrors[].tls: true`, and
- **omits** the mirror hosts from `fleet.engine_registry_mirrors_http`, so
  `engine.json` no longer emits `http: true` and BuildKit dials the mirrors
  over HTTPS instead of plaintext.

**Engine-image routing:** when a mirror's `host` matches the host of
`fleet.engine_image_registry` (the `registry.dagger.io` preset produces
exactly that), the supervisor automatically rewrites the engine image so the
fleet runner StatefulSet pulls `registry.dagger.io/engine:<version>` through
the mirror — no extra supervisor flag. The mirror's `external_addr` (the
node-reachable hostname of the dedicated, TLS-terminated mirror ingress,
`imageCache.registryIngress`, or the mirror `HTTPRoute` when Gateway API
exposition is on, `gateway.registryMirror`) wins whenever it is set: the kubelet
dials `mirror-registry.example.com:443` and the ingress/Gateway terminates TLS
in front of the mirror, so no node-level `/etc/hosts` pin or CA trust is needed
— only a DNS-resolvable host (and, in practice, a real cert in
`imageCache.registryIngress.tls.secretName` or `gateway.registryMirror.tls.secretName`).
Without `external_addr` the legacy ADR-043 path applies: a `tls: true` mirror
rewrites to its `internal_addr`
(`<release>-registry-dagger-io-mirror.<namespace>.svc:5000/engine:<version>`),
and a plaintext mirror never triggers the rewrite, because the kubelet cannot
pull from it without node-level insecure-registry configuration. See
[ADR-046](design/ADR-046-engine-image-via-mirror-ingress.md),
[ADR-043](design/ADR-043-engine-image-via-cache.md), and
[ADR-060](design/ADR-060-gateway-api-exposition.md).

Operator prerequisite (not automated by the chart): the ingress hostname must
resolve from the engine nodes, and with the legacy TLS path nodes must trust
the mirror CA for the kubelet's pull (containerd/CRI-O `certs.d`/`hosts.toml`).
A mirror that is down at pull time produces `ImagePullBackOff` for the engine
pod; the supervisor does not orchestrate pulls.

### Managing the image cache (admin)

The supervisor exposes an admin-only API and UI page (`/image-cache`) for the
configured mirrors, speaking each mirror's OCI Distribution v2 API. Its
endpoint list comes from the read-only, chart-rendered `image_cache.mirrors`
config block (`{id, host, upstream, internal_addr, backend}`). See
[ADR-034](design/ADR-034-admin-image-cache-management.md).

- `GET /api/v1/image-cache` — lists each mirror's **repository names**
  (`{repository_count, repositories}`) from a single catalog call, optionally
  filtered with `?q=<substring>` (case-insensitive). The listing is deliberately
  catalog-only: resolving tags and manifest sizes costs one registry call per
  tag per repository, so it happens per repository on expand instead of turning
  one page load into an O(repositories × tags) walk. Per-mirror failures are
  reported inline (`reachable:false` + `error`), never as a failed request.
- `GET /api/v1/image-cache/mirrors/:mirrorID/repositories/*repo` — resolves one
  repository's tags with digest, size, and layer count (`*repo` is a wildcard
  because OCI repository names are slash-separated, e.g. `library/alpine`). For
  multi-arch tags the size/layer count reflects a representative platform
  (linux/amd64 when present); the digest is the top-level index digest. A
  registry 404 or a per-tag failure is carried in `error`, an unknown mirror is
  a 404.
- `POST /api/v1/image-cache/prune` — body
  `{mirror_id, refs: [{repository, tag?|digest?}]}`; prunes the selected
  manifests (a tag is resolved to its digest first; a missing manifest counts
  as already pruned).
- `POST /api/v1/image-cache/prune-all` — body `{mirror_id}` (empty = all
  mirrors); enumerates the catalog and deletes every tag-reachable manifest,
  returning aggregate totals plus per-item failures.
- `GET /api/v1/image-cache/gc` — TTL GC status: the `image_cache.gc.*` rules,
  the last run summary, and usage-tracking stats (tracked tag count, oldest
  activity).
- `POST /api/v1/image-cache/gc/run` — manually trigger one GC sweep; body
  `{mirror_id?, dry_run?}` (empty = all mirrors with the configured
  `dry_run`). A concurrent run answers 409.

The `/image-cache` UI page includes a **GC panel** (admin-only) above the
mirror list: it tracks the rules, dry-run state, last/next run, tracked tags
and the last run summary with a per-mirror breakdown, and offers a manual
"Run GC now" trigger with a mirror selector and a tri-state dry-run override
(config default / force dry-run / force real delete) behind a
destructive-aware confirm dialog. GC configuration itself stays
file/Helm-driven — the panel never edits `image_cache.gc.*`.

Pruning calls **only the mirror's API** — no workload scaling, PVC deletion,
storage wipe, or rollout restart — so it is safe to run on a live mirror.
Deleted manifests are re-fetched from upstream on the next request; blob bytes
are reclaimed by Zot GC after `gcDelay` as described above.

### Automatic TTL prune (opt-in)

`image_cache.gc.*` (Helm: `imageCache.ttlGc.*`; the deprecated
`supervisor.config.imageCache.gc.*` still works and wins per field) enables a
**usage-tracked garbage collector** that automatically prunes cached tags which
show no activity for `max_age` ([ADR-079](design/ADR-079-image-cache-ttl-gc.md)).
The OCI Distribution API has no "last accessed" concept, so activity is
approximated by three observable signals — any one resets the tag's idle clock:

1. **First sighting** — the tag appears in the catalog for the first time (the
   first run after enabling never prunes: a built-in grace period).
2. **Digest change** — the tag's manifest digest changed (a re-push).
3. **Recent build** — the resolved image `created` timestamp is within
   `max_age` (freshly-built images are never pruned). Multi-arch tags are
   dated through their OCI image index: the
   `org.opencontainers.image.created` annotation when present, otherwise a
   representative child manifest (linux/amd64 preferred, attestations
   skipped), otherwise a child config `created`.

Every observed tag gets a usage record, including tags whose age cannot be
resolved at all — those are counted as `skipped_unknown` in the run summary
(rendered as `N unknown-age` in the UI) and start their idle clock at first
sighting like any other tag, so an unknown age can no longer make a tag
immune to the GC. Usage records persist in the Raft FSM (surviving restarts and
consistent across HA nodes); the sweeper runs **only on the Raft leader**
because it performs destructive deletes against the mirrors. Records for tags
that disappear from the catalog are cleaned up after each complete walk.

**Known limitation:** without Zot metrics, pull-based activity is not
observable — an old image pulled frequently but never re-pushed will eventually
be pruned. Zot re-syncs it from upstream on the next pull (the pull-through
cache self-heals). Roll out safely: start with `dry_run: true`, inspect the
candidates via `POST /api/v1/image-cache/gc/run`, then flip `dry_run` off.

### `engine.json` registry wiring

When `imageCache.enabled` the chart merges the generated mirror addresses into
`fleet.engine_registry_mirrors` (user-provided entries are preserved) and sets
`fleet.engine_registry_mirrors_http` to the list of plaintext mirror hosts. The
supervisor renders both as the engine's `registries` map; the HTTP list adds
`http: true` for the plaintext mirrors:

```json
{
  "registries": {
    "docker.io": {
      "mirrors": ["my-release-docker-io-mirror.dagger-kubernetes.svc:5000"]
    },
    "my-release-docker-io-mirror.dagger-kubernetes.svc:5000": {
      "http": true
    }
  }
}
```

`engine.json` `registries` mirrors cover the images pipelines pull (`container from`,
`with-exec`, …). The **engine image** is pulled by the kubelet before the pod
starts; it is routed through the mirror when an image-cache mirror's host
matches `fleet.engine_image_registry` — with the `registry.dagger.io` preset
enabled and `imageCache.registryIngress` configured (the mirror's
`external_addr`, a node-reachable TLS-terminated ingress), the StatefulSet
image is rewritten to the ingress host automatically; with
`imageCache.tls.enabled` instead, it is rewritten to the mirror's
`internal_addr` (see "TLS mirrors and the engine image" above and
[ADR-046](design/ADR-046-engine-image-via-mirror-ingress.md) /
[ADR-043](design/ADR-043-engine-image-via-cache.md)). Otherwise it
remains `fleet.engine_image_registry` + `engine-image-auth`. If a mirror is down
the engine fails that pull; BuildKit does not silently fall back to the upstream
for a configured mirror. Disabling `imageCache` removes the mirror workloads
and restores the raw upstream configuration.

---

## Dagger Cloud 1.0 parity

The supervisor implements the Dagger Cloud 1.0-beta protocols (ADR-051–057):

- **SemVer pre-releases & tenancy.** `v1.0.0-beta.*` engines are accepted
  explicitly. Each `version.allowlist` entry may be a minor series (`"1.0"`
  admits `v1.0.0-beta.*` and `v1.0.x`), a pre-release track (`"1.0.0-beta"`
  admits `v1.0.0-beta.*`), or an exact version (`"v1.0.0-beta.28"`); all remain
  subject to `version.floor`. `cli.include_prereleases` (default `false`)
  controls `latest`; `?prerelease=true` overrides per request, while explicit
  version downloads and engine provisioning honour `version.allowlist`
  regardless. Organizations are managed under
  `/api/v1/orgs` with `org_admin`/`member` memberships and org-scoped
  `dag_<org>_` tokens. `fleet.isolation` is `per_org` (default) or `shared`.
- **CLI login & CI auth.** `dagger login` uses RFC 8628
  (`POST /oauth/device/code`, `/api/v1/auth/device/approve`, `/oauth/token`).
  `POST /oauth/token` returns RFC 8628 §3.5 / RFC 6749 §5.2 error codes
  (`authorization_pending` while approval is outstanding, `expired_token` for
  an expired device code, `invalid_grant` for an unknown or already-used
  device code or an invalid/expired/revoked refresh token, and
  `unsupported_grant_type`), so `golang.org/x/oauth2` clients keep polling
  until the user approves. CI can exchange GitHub/GitLab OIDC ID tokens at
  `POST /v1/oidc`.
- **Cloud GraphQL.** `POST /query` serves the Cloud-compatible schema used by
  the Dagger CLI 1.0.0-beta.28: `user`, `org`, `trace`, cursor-paginated
  `traces` (full `TraceFilter` + `TraceSort`, custom `Time` scalar),
  `billingUsage` (zero-state on self-hosted), the org/check/integration/repo
  families (`sources`, `sourceRepositories`, `gitlab*`, `entire*`, `getRepos`,
  `repoSettings`, `moduleChecks`, `CheckCommitConnection`), and the
  `createQuickstartOrg`/`rerunChecks`/`rerunLoad` mutations. To bootstrap
  `dagger cloud login`, a freshly authenticated user with no org memberships
  may call `createQuickstartOrg(name: String!): Org!`, which creates (or
  idempotently returns) an org and grants the caller `org_admin`. `Org.features`
  is the `Feature { name status trialStart trialEnd }` object list;
  `Org.cliNotice` is a `CLINotice { level, title, body }` object (null when
  none). Operations with no self-hosted backing (billing portal, GitLab
  account linking, Entire, check rerun when `checks.enabled` is false) return a
  deterministic self-hosted error **after** the uniform authorization check.
  Query complexity is bounded by
  `graphql.max_depth`, `graphql.max_selections`, `graphql.max_query_bytes`, and
  `graphql.max_parallelism`; introspection is disabled unless
  `graphql.introspection_enabled: true`. Forge integrations are configured via
  the platform (`POST /api/v1/orgs/<org>/integrations`), the Web UI, or the
  native GitHub OAuth/PAT flow; `githubConnection` reports the caller's personal
  `UserGitHubConnection` first and falls back to the first accessible org
  GitHub account/source. `dagger cloud integration create github`,
  `integration list`, and `checks on|off|status|list|rerun` now work on
  self-hosted instances (see **GitHub CLI integration** below).
- **GitHub CLI integration (ADR-059).** `forge.github.oauth` configures a GitHub
  **OAuth App used only for credential linking** — it is independent of
  `auth.oauth` and never changes how humans log in. It must be a GitHub
  *OAuth App* (GitHub Apps do not support device flow). Two setups are
  supported; tick the app's **Enable Device Flow** checkbox when device flow is
  used. Default scopes are `repo`, `read:org`, and `admin:repo_hook`
  (list/clone private repositories, enumerate GitHub organizations, post commit
  statuses, manage webhooks).
  - **Full OAuth app (redirect flow).** `forge.github.oauth.enabled: true` plus
    `client_id` and `client_secret`; register exactly one Authorization callback
    URL, `https://<public-host>/github/callback`. This is the only setup that
    needs a secret and a callback URL.
  - **Device-only (no secret, no callback URL).** Set `client_id` (public) and
    leave `enabled: false`; `device_flow_enabled` defaults to `true`. The UI
    offers **Connect via Device Code**, which opens a modal with the user code
    and a copy button, links to `verification_uri` in a new tab, shows an expiry
    countdown (with a "code expired — start again" state that stops polling),
    and polls until approved; it closes on success. The GitHub access token is
    never displayed or returned to the browser — it is sealed server-side. With
    no `client_id`, device flow is unavailable and a PAT remains the zero-config
    fallback.
  The `dagger cloud integration create github [--open]` command prints a GitHub
  authorize URL with PKCE S256 + a replicated single-use state; the browser
  completes
  `/github/callback` → `POST /api/v1/github/oauth/complete`. After completion
  the caller's `UserGitHubConnection` is sealed under
  `github_user|<userID>`; on a single-org (or UI-bound) flow the personal
  `GitHubAccountSource` is auto-provisioned under
  `github_org_account|<orgID>/<accountID>`. `dagger cloud checks on`
  materializes a per-repo `ForgeSource` + webhook and a `RepoSetting`;
  `checks off` flips all three triggers false **without** deleting the claim or
  webhook, so `checks status` reports `off` and deliveries are acknowledged with
  `{"status":"ignored","reason":"trigger_disabled"}`.
  - **PAT fallback (zero OAuth config).** Paste a PAT in the UI or
    `POST /api/v1/orgs/:org/github/accounts` (account-wide) /
    `POST /api/v1/orgs/:org/integrations` (per-repo). Creating a per-repo
    GitHub source also idempotently mirrors the parent account and claim.
  - **Device flow endpoints.** `POST /api/v1/github/device/code` +
    `/device/poll` power the UI fallback for `kubectl port-forward` /
    single-callback-URL setups. `GET /api/v1/github/connection` reports
    `oauth_enabled` and `device_flow_enabled` independently, so the UI shows the
    PAT-only warning only when neither flow is configured; `device/code`
    returns `400` when no client ID is configured.
  - **Expiring tokens (refresh rotation).** GitHub OAuth Apps with *"Expire user
    access tokens"* keep working past the 8-hour access-token lifetime.
    `forge.github.oauth.refresh_enabled` (default `true`) rotates the token
    proactively `refresh_skew` (default `5m`) before expiry and reactively on a
    GitHub 401 (one retry). Rotation is leader-only and single-flighted, and the
    rotated pair is sealed and persisted with a `TokenVersion` CAS.
    Device-flow tokens refresh **without** a `client_secret`; redirect-flow
    tokens need `forge.github.oauth.client_secret` set. Only a rejected refresh
    token (`bad_refresh_token` / `incorrect_client_credentials`, or a refresh
    token idle for 6 months) revokes the connection (`409`, "please
    reconnect"); transient GitHub/Raft failures return `503` and never revoke.
    Connections created before this feature have no refresh token and must
    reconnect **once** to capture one. Rollback is safe: the fields are
    additive (`json:"-"` ciphertext, zero expiries = never refresh) and the old
    binary simply stops refreshing.
  - **Internal-auth & OIDC deployments.** Internal username/password
    (`auth.oauth.enabled: false`) and OIDC users can link any GitHub account;
    the browser completing `/github/callback` must be signed in as the **same
    supervisor user** who ran the CLI flow. An unauthenticated browser bounces
    through `/auth/login?redirect=/github/callback?...` preserving `code` and
    `state`; a different signed-in user gets a `403 state_user_mismatch` card
    with a one-click sign-out, and the state is **not consumed** so the owner
    can finish the same URL. Headless/SSH users sign in once in the browser
    opening the URL, or use the PAT zero-browser fallback.
  - **Legacy compatibility.** Existing per-repo `ForgeSource`s keep receiving
    webhooks/cloning/reporting statuses and appear in `sources`,
    `user.repositories`, and `org.repoSettings`; toggling them `on`/`off`
    lazily creates a linked `RepoSetting` without re-registering hooks.
  - **Trigger defaults.** `forge.github.default_events.{default_branch,
    pull_request, branch_push}` (all `true` by default) decide which webhook
    events enable Cloud Checks when a repository is **first** materialized
    without explicit flags. The UI reads them from
    `GET /api/v1/github/defaults` so enabling a repository pre-selects exactly
    what the supervisor will store; an explicit flag sent by a caller always
    wins, and later updates never re-apply the defaults.
- **GitHub webhook bridge (ADR-062).** Set
  `forge.github.webhook_bridge.url` to a **template** for one gohookbridge
  channel per organization (gohookbridge/ghroute-style). Only `{org_id}` (the
  canonical `org-<16hex>`, recommended) and `{org}` (the immutable org slug) are
  valid; the expanded URL's path must be a single `[a-zA-Z0-9_-]{1,64}` segment
  (gohookbridge accepts `/{channel}` only). Query strings, fragments, non-https
  and multi-segment paths are rejected at config load. An empty template keeps
  direct per-repository webhooks.
  - **Hooks stay per repository.** In bridge mode enabling a repository registers
    a normal per-repo hook (`POST /repos/{owner}/{repo}/hooks`, events
    `push`/`pull_request`/`release`) pointing at the org's **channel URL** and
    signed with the org-global secret. The source stores no per-repo secret.
    User-owned accounts behave the same way; owner type no longer matters.
  - **Fail closed.** If the org secret has not been generated, enabling a
    repository returns `409` ("generate it on the Webhook bridge card") and no
    source or hook is written. The secret is never generated implicitly.
  - **Org-global secret.** Stored once per organization as a sealed secret
    (`github_org_webhook|<orgID>` / `webhook`). `GET
    /api/v1/orgs/:org/github/webhook` reports
    `{bridge_url, channel_template, resolved_channel, placeholders,
    secret_exists}` (never the value); `POST` on the same path generates or
    rotates it and returns the plaintext **once**. Rotation re-registers every
    bridge-backed repo hook of the org with the new secret.
  - **Org-scoped receive endpoint.** Every per-repo bridge hook points at
    `POST /v1/webhooks/github/org/:org`. The URL org is authoritative: the HMAC
    is verified with that org's global secret **before any parsing**, then
    `repository.full_name` selects the single claimed source inside that org.
    Unknown repo, foreign-org repo, or an ambiguous repo → `404`; org with no
    secret or a bad signature → `401`; missing `repository` → `400`; oversized
    body → `413`.
    Duplicate deliveries inherit check-run idempotency.
  - **gohookbridge walkthrough.** The bridge channel is the expanded template;
    make the channel's secret (or gohookbridge's `global.Defaults.WebhookSecret`
    for unknown channels) equal the org's dagger-side secret. The client forwards
    to one static target, so run **one client per org**:
    `gohookbridge client https://<bridge>/<channel>
    https://<dagger>/v1/webhooks/github/org/<org>`. Configure and verify the
    client **before** setting the template fleet-wide, or per-repo hooks land on
    a channel nobody forwards.
  - **Reconciliation and cleanup.** A leader-only reconciler (2-minute tick plus
    a first pass) converges every source to the desired callback, covering
    bridge enable/disable, template changes, old-model sources with no stored
    hook id, and the one-time backfill of `WebhookID`/`WebhookCallbackURL`. A
    converged source is not touched, so there is no churn. Releasing a
    bridge-mode repository deletes its hook **by stored id** (suffix matching
    would destroy other repos' hooks). Leftover org-level hooks from the
    withdrawn ADR-062 model are deleted best-effort at startup; if the credential
    cannot manage org hooks, delete them manually with
    `DELETE /orgs/{owner}/hooks/{id}`. No organization-hook scope is required
    for normal operation.
- **OTLP read-back.** `GET /v1/{traces,logs,metrics}/:traceID` streams framed
  binary `application/vnd.dagger.otlp.stream` data for `dagger trace` and
  `dagger agent -r`.
- **Host-based data host & internal TLS.** `POST /v1/engines` selects the
  **internal** data host (`server.internal_data_host`) only when the effective
  request `Host` matches `server.internal_control_url`'s hostname (the
  in-cluster `-control` Service host); public clients, including in-cluster
  clients that dial the public ingress host, always receive the public
  `server.data_hostname`. The follower→leader forward hop preserves the original
  `Host` via an internal-listener-only header. The control (`:8080`) and data
  (`:8443`) listeners serve the minting-CA leaf (SANs derived from the internal
  control/data hosts) only for SNIs matching the exact configured internal
  control/data host forms; every other SNI (including arbitrary `.svc` names
  and the public host) keeps the public cert-manager/external leaf.
- **Fleet naming.** With `fleet.isolation: per_org`, a version's engine
  StatefulSet is `dagger-engine-<org>-<version>` (e.g.
  `dagger-engine-default-v0-21-8`) with pods `…-<ordinal>`; `shared` mode uses
  `dagger-engine-<version>`. The idle sweeper, cache purge, and engine/fleet
  metrics are scope-aware, so every org's fleet is discovered and reclaimed by
  its actual name.
- **Remote cache.** `GET /v1/engine` is a read-through cache WebSocket backed
  by S3 presigned URLs and a rebuildable `bbolt` index. It speaks the
  **v1.0.0-beta.28 bidirectional protocol only** (`{id,re,type,body}` envelopes
  with camelCase bodies): the service answers engine requests (`hello`,
  `open`, `settle`, `claims`, `lookup`, `renew`) and sends its own (`export`,
  `upload`, `merge`). It is enabled only for engines `>= v1.0.0-beta.28`
  (`remoteCache.url` is rendered into `engine.json` only for those tags — see
  "Generated `engine.json`" above); 0.21.x and earlier 1.0 betas never dial
  it. Enable with `cache.remote.enabled` (default `false`); stats/purge live at
  `/api/v1/remote-cache`. `cache.remote.workers` bounds concurrent exports and
  `cache.remote.gc_interval` controls GC + S3 index checkpointing.
  Exports select the entry's **complete parts** reported by telemetry
  (`dagger.io/cache.parts`): the engine captures records plus only the outputs
  it is asked for, so omitting them caches container metadata but not the
  filesystem/exec parts and the next engine re-executes the pipeline. The
  container part `metadata` is skipped (it travels in the record); zero-byte
  parts are still selected. Engine-image-shipped entries (e.g.
  `Query.container`, a dependency of the pre-warmed Go SDK bundle) are refused
  by the engine by design (`dagql.ErrFromImage`) and are never centralized; a
  lookup for them still hits the metadata the service already holds. A lookup
  answered `merging` does not block the engine's call, so the first call after
  an engine replacement can still execute before the merge commits (it then
  commits and later calls hit); a bundle whose held rows are absent on a fresh
  engine is refused as stale and needs an unmerged re-upload (not implemented
  yet). Neither loses stored parts.
  **Operational caveats:** the presigned URLs are signed for
  `cache.remote.s3_engine_endpoint`, which must equal the S3 host engines dial
  in-cluster (a mismatch makes engine PUT/GET fail even though the service
  looks healthy). The supervisor derives it automatically: the Helm value
  `cache.remote.engineEndpoint` (legacy alias `s3EngineEndpoint`), else the
  shared S3 endpoint (`cache.s3.endpoint`, or the bundled MinIO Service when
  the `minio` subchart is enabled); enabling the remote cache with no
  resolvable endpoint fails the render instead of shipping a broken presign
  host. Their validity is `cache.remote.ttl` capped at the 7-day
  SigV4 limit (MinIO rejects longer expiries); the cache key is the engine's
  telemetry-derived cache entry,
  so the engine must export OTLP traces/logs to the supervisor; and the
  protocol is pinned to beta.28, so a future engine bump needs the beta-only
  gate re-verified against that tag's `engine/remotecache` and
  `engine/config.Config`.
- **Cloud Checks.** Configure a forge under
  `/api/v1/orgs/<org>/integrations`, then webhooks at
  `/v1/webhooks/<provider>/<sourceID>` dispatch `batch/v1` check Jobs. The
  webhook secret is auto-generated when omitted, so the remote webhook and the
  sealed value always agree; `forge.webhook_secret` is the fallback HMAC secret
  used only for sources stored without one (a per-source secret always wins).
  Deleting a forge source best-effort removes its remote webhook by matching the
  callback URL, and creating one pre-cleans any stale hook with the same URL;
  cleanup needs the stored token to still be valid, otherwise delete the hook
  manually in the forge settings. The
  runner receives `DAGGER_CLOUD_TOKEN`/`DAGGER_KUBERNETES_TOKEN` and a
  per-run `DAGGER_RUN_TOKEN` from an ephemeral `check-env-*` Secret (never
  argv). The `/load` and `/complete` callbacks require the per-run
  `X-Dagger-Run-Token` header in addition to the org bearer token; only its
  SHA-256 hash is replicated and it is never returned by the API. Fork PRs
  hold in `waiting_approval` and never receive secrets; an org member may
  approve a secretless run, while only `org_admin`/global `admin` may opt into
  `include_secrets`. Crashed/timed-out Jobs are reconciled to `failed` and
  reported back to the forge. Only actionable deliveries (push, tag,
  pull/merge request, release) create runs; `ping`, `workflow_run`, deleted
  refs, and unsupported actions are acknowledged with
  `200 {"status":"ignored","reason":...,"event":...}` and write nothing.
  `checks.enabled` defaults to `true`: a claimed repository with a webhook
  dispatches `dagger check` runs out of the box. Setting it to `false` gates
  dispatch entirely (webhooks verify the signature then return
  `ignored{checks_disabled}`; REST rerun/approve return `400`; reads stay
  `200`), and checks keep working with `workflows.enabled: false` because the
  post-checks workflow bridge no-ops while workflows are off. A
  `checks.namespace` other than `fleet.namespace` is rejected: the supervisor's
  ServiceAccount is namespace-scoped (`supervisor.serviceAccount.clusterScope:
  false`), so it cannot create Jobs or per-run Secrets elsewhere. The runner Job image defaults to the supervisor
  image (`checks.job_image`; `checks.job_image_pull_secrets` defaults to
  `supervisor.image.pullSecrets`), and Jobs are created in
  `checks.namespace`/`fleet.namespace` (the release namespace, where the RBAC
  lives). A dispatch failure marks the run `failed` and reports
  `CheckFailure`; a rerun replaces the terminal Job and its env Secret.
  `DELETE /api/v1/checks/runs/:id` (org admin or global admin) removes a run
  and is idempotent. `checks.silent: true` runs every check-runner CLI call
  with `--silent` and exports `DAGGER_SILENT=1` into the Job Secret, so nested
  SDK sessions inherit it; Dagger >= 0.21.8 then skips the per-session frontend
  telemetry database, which is the memory win for concurrent runs. Older CLIs
  still accept `--silent`; the default stays `false` because silent mode
  suppresses progress output.
  Check names discovered by `dagger check -l` are normalized before they are
  persisted: ANSI escape sequences and C0/C1 control characters are stripped
  in the CLI parser, again in `RecordLoad`/`RecordComplete`, and on the REST and
  GraphQL read paths (so rows written before the fix read clean too). The child
  CLI also runs with `NO_COLOR=1`/`CLICOLOR=0`, but ingestion never depends on
  it. This matters beyond cosmetics: a control character in a check name used
  to reach a `graphql.ID!`, which graph-gophers marshals with Go quoting
  (`\x1b`), producing invalid JSON and panicking the whole `checks` query.
  Check IDs stay `<runID>/<name>` for ordinary names; an ID that would still
  be unsafe is base64url-encoded behind `ck1_` and decoded by the rerun
  resolvers.
  Per-check trace correlation is server-side (ADR-064): the supervisor reads
  `dagger.io/check.name` and, when the engine emits it,
  `dagger.io/module.commit` from the check's OTLP trace and stores the trace id
  on the matching `CheckItem.TraceID`. That field is what enables the Checks
  view's "Logs" button and the forge `DetailsURL`; the runner's own trace-id
  field is ignored because the upstream CLI never produces one. Matching is
  org-scoped and never guessed: exactly one `(run, check)` must match the
  organization + commit + check name. If the trace carries no commit at all, a
  narrow fallback requires exactly one *running* run of that check name; a trace
  with a commit that matches nothing does not fall back. Anything ambiguous
  leaves `trace_id` empty and the link disabled rather than pointing at the
  wrong pipeline.
- **Checks vs Workflows (ADR-063).** The two run histories stay separate on
  purpose. `/checks` lists `dagger check` runs created by forge webhooks with
  per-repository trigger flags and a commit-centric payload (sha, ref, PR, fork,
  checks with tests). `/workflows` lists `dagger workflow` runs dispatched after
  checks succeed or manually, with approval gates, protected environments, and
  jobs. Their lifecycles, triggers, payloads, and authorization models differ,
  so merging them would flatten "waiting for approval" into "tests failed". The
  UI explains the split with subtitles and cross-links: **Checks** links to
  Workflows (post-check automation) and **Workflows** links back to Checks (CI
  test runs).
- **Workflows.** `.dagger/workflows/*.y{a,}ml` supports `call:` jobs,
  cross-repo `trigger:` jobs (`wait` + `timeout`), typed `workflow_dispatch`
  inputs, `robfig/cron` schedules, `on: artifact` listeners, artifacts, and
  protected environments with human approval. `Approve` enforces
  `org_admin`/approver-group RBAC, `prevent_self_approval`, and
  `approval_timeout`, then resumes the DAG. Workflow job completion callbacks
  use the same per-run `X-Dagger-Run-Token` credential as checks. Arbitrary
  host-shell `run:` steps are intentionally unsupported. `workflows.enabled`
  defaults to `true`; setting it to `false` gates run creation
  (`Start`/`Dispatch`/`OnChecksSucceeded`) while reads stay `200`. As with
  checks, a `workflows.namespace` other than `fleet.namespace` is rejected
  under the namespaced ServiceAccount, and both features can be toggled
  independently. Workflow Jobs use `workflows.job_image` /
  `workflows.job_image_pull_secrets` and `workflows.namespace` (default
  `fleet.namespace`). `workflows.silent: true` applies the same `--silent` +
  `DAGGER_SILENT=1` treatment to workflow-runner calls.
  `workflows.discovery_paths` lists the workdir-relative directories scanned for
  workflow files (default `[".dagger/workflows"]`); entries outside the checkout
  are ignored. Use it for beta workspaces that keep workflows elsewhere; the
  chart's `discoveryPaths: []` omits the key so the supervisor default (and any
  future default change) applies.
- **Environment secrets.** Secrets are scoped `org`, `project`, or
  `environment` (`<orgID>/<envName>`). Resolution precedence is
  `org/env > project > org`; environment secrets are only injected into a job
  after its environment gate is approved. Check runs never receive environment
  secrets.

New configuration keys: `server.max_data_conns`,
`server.internal_control_url`, `server.internal_data_host`,
`otel.max_inflight_bytes`, `cli.include_prereleases`, `fleet.isolation`,
`cache.remote.*` (including `pack_max_member_bytes` and `gc_interval`),
`graphql.*` (including `log_queries`), `checks.*` (including `silent`),
`workflows.*` (including `silent` and `discovery_paths`), `forge.*`,
`supervisor.cache_scratch.size_limit`, and `supervisor.gomemlimit`. See
`config/config.app.yaml.sample` for the full reference.

## Pipeline history retention

Pipeline history = trace metadata (Raft FSM) + Loki logs + VictoriaMetrics
metrics. A background sweeper can auto-purge it, and admins can purge manually
from the `/history` page. See ADR-018.

```yaml
history:
  gc:
    enabled: true                 # master switch (disabled by default)
    max_age: "720h"               # purge traces whose last update is older than 30d ("30d" also accepted)
    schedule: "1h"                # sweeper interval
```

Age is `COALESCE(started_at, updated_at)`; traces with no known timestamp are
never purged (conservative). **Running traces are protected**: the sweeper and
`purge-all` skip traces whose status is `""` or `"running"`. A manual
per-trace purge is an admin override and is not protected.

### Manual purge (admin)

| Endpoint | Scope |
|---|---|
| `GET /api/v1/history` | Stats: `trace_count`, oldest update, collected time, GC rules. |
| `POST /api/v1/history/purge` | Body `{"trace_id":"<hex>"}`. Purges one trace (metadata + logs + metrics), running or not. Idempotent. |
| `POST /api/v1/history/purge-all` | Purges every trace older than `history.gc.max_age` (running traces protected). |

For each candidate, Loki logs + VictoriaMetrics series are deleted
best-effort **first**; a telemetry failure is logged but does not abort the
trace-metadata deletion, so the trace still disappears from the UI (orphaned
telemetry ages out via backend retention).

### Telemetry backend prerequisites

- **Loki** — `POST /loki/api/v1/delete` is enabled by default: the chart runs
  the Loki **compactor** with `limits_config.deletion_mode: filter-and-delete`,
  `compactor.retention_enabled: true`, and a `delete_request_store`
  (`filesystem` by default). For object-storage deployments, set
  `delete_request_store` to the S3/GCS bucket used for delete requests. The
  chart also raises `limits_config.max_global_streams_per_user` from Loki's
  5000 default to 100000: even with one stream per trace × level (the
  collector keeps `span_id` out of labels), a busy deployment crosses 5000
  within the stream-retention window and Loki then rejects the collector with
  HTTP 429, dropping every log line. Set it to 0 to disable the limit.
- **VictoriaMetrics** — `delete_series` is admin-only and deletes the entire
  series matching `match[]` (no time range; space is reclaimed lazily during
  background merges). If `-deleteAuthKey` is set on the VM deployment, the
  supervisor's delete request must include that key. The OpenTelemetry
  collector's `transform/logs` processor promotes `trace_id` to a **log**
  stream label (the supervisor queries/deletes by it) but deliberately keeps
  `span_id` out of the labels — one active stream per span trips Loki's
  `max_active_streams_per_user` limit and drops every log line; the
  supervisor instead recovers the span ID from the JSON log line the
  lokiexporter writes; the metrics pipeline (`otlp → batch →
  prometheusremotewrite`) has no such transform, and the metrics currently
  emitted (BuildKit cache hit/miss counters, engine metrics) are aggregate
  with no trace association. `{trace_id="..."}` metric deletion is therefore a
  no-op today and activates automatically only if per-trace metrics carrying a
  `trace_id` label are introduced.
- **Tempo** — spans are **not** deleted by this feature. Set `tempo.retention`
  to match (or exceed) `history.gc.max_age` so spans age out alongside the
  supervisor-side purge (see [Telemetry stack](#telemetry-stack)).

### Trace read path bounds and attribute filtering

The pipeline view reads Tempo by trace ID. That read path is memory-bounded so a
single large run cannot OOM the supervisor (1 Gi limit):

- a Tempo response above **64 MiB** is refused with `413` instead of decoded (a
  123 MiB ingested trace is therefore unreachable, not fatal);
- more than **50 000 span records** or **128 attributes per span** are refused
  with the same honest error rather than silently truncated;
- concurrent reconstruction is bounded by a weighted semaphore: the worst-case
  response weight (64 MiB) is reserved **before** the Tempo read and traded down
  to the real body size once known, so at most one maximum-size fetch+decode is
  in flight (a second one waits holding nothing) and no caller can ever park
  with an unread or read body outside the budget. The trace detail/search
  handlers add a view semaphore (3 permits) that bounds the WHOLE request path
  — clone + DeriveExec + enrichment + JSON serialization — so a burst of
  large-trace viewers holds at most 2 trees at once and saturated capacity
  fails honestly with 503. A Go soft memory limit (`GOMEMLIMIT`, chart value
  `supervisor.gomemlimit`, default 900MiB — a unit the Go runtime accepts:
  `900Mi`/`3Gi` abort startup with `fatal error: malformed GOMEMLIMIT`, so the
  chart fails the render on anything but a Go-valid integer/unit or the keyword
  `off`) turns residual allocation spikes
  into GC pressure instead of OOMKills; the formula and the measured numbers
  are in
  [ADR-074](design/ADR-074-telemetry-filtering-and-bounded-read-path.md);
- a **finished** trace (`success`/`failed`/`canceled`) is decoded once and then
  served from an immutable template (deep clone per caller, ~33 µs/request); a
  running trace is always re-fetched so the UI never freezes.

Attribute filtering is available as two chart values, both **off by default**
(see the chart README): `opentelemetry-collector.config.filtering.spanAttributeDenylist`
deletes attributes from the Tempo copy only (never spans, never on an errored
span) and `...filtering.dropEmptyEofLogs` drops whitespace-only `stdio.eof`
records from Loki. `helm template` fails if the denylist names an attribute the read
path consumes. The secret guarantee is **not** provided by this filter: it comes
from the engine contract (secrets are exported as names), read-path redaction
(`<secret>`), and canary scans.

One UI fact is still absent from telemetry and is shown honestly rather than
guessed: a `withMountedCache` mount displays its real mount point and sharing
mode but `<unnamed cache>` for the name (the engine names the cache with an
object reference carrying no literal), a documented upstream follow-up in
ADR-074. The `withEntrypoint` argv is rendered from the
`Container.withEntrypoint` span's `dagger.io/dag.call` `args`.

Cache mounts carried by **folded** sub-spans (internal transport spans,
passthrough, or children of a collapsed row) are listed in the parent row's
detail under **Hidden cache mounts (n)**: the same `<unnamed cache> → path
[SHARING]` label, deduplicated, capped at 20 labels plus a `+N more` counter,
with a bounded traversal so a pathological tree cannot stall a render. A
mount-only `withMountedCache` span therefore stays invisible — no new tree row
and no new log scope — while its mount remains reachable from its parent. The
folding rules (`hasMeaningfulExec`, `visibleChildren`/`flattenVisible`, the log
scope `LevelSpanIDs`) are unchanged by that block; a hidden config-only span
(internal `Container.withWorkdir`/`withUser`) is not meaningful for `cwd`/`user`
alone and stays folded.

### Pipeline disconnect detection

The L4 data-plane tunnel is the *owning* client connection: the Dagger CLI holds
it open for the lifetime of a run. If that tunnel closes before the run's OTLP
finish record arrives (e.g. the CLI was killed), the supervisor marks the
associated `trace_meta` `failed` with `failure_reason: "client connection lost"`
— idempotently, and only when the trace is still non-terminal. Passive UI
viewers (the `/api/v1/traces/:id/live` SSE stream) never trigger this. See
ADR-019.

A background staleness sweeper recovers traces orphaned by a supervisor
restart/crash: it marks `running` traces with no active lease (`InFlight == 0`)
older than `pipeline.stale_sweep.stale_after` as `failed` with
`failure_reason: "client session expired"`.

```yaml
pipeline:
  disconnect_grace: "0s"    # 0s = fail immediately on tunnel close (default).
                            # >0s = linger window; a same-trace reconnect cancels.
  stale_sweep:
    enabled: true           # supervisor-restart / crash recovery sweeper.
    schedule: "1m"
    stale_after: "5m"
  metrics:
    enabled: true           # serve GET /api/v1/traces/:id/metrics and GET
                             # /api/v1/fleet/:version/metrics (engine charts).
    step: "15s"             # query_range resolution; must be > 0 when enabled.
    rate_window: "1m"       # rate() lookback for cpu/disk/net series; shorter
                            # windows make charts appear sooner after an engine
                            # starts. Must be > 0 when enabled.
    record_interval: "15s"  # leader-only recorder sampling tick; persists running
                            # traces into VictoriaMetrics tagged with trace_id.
                            # Must be > 0 when enabled.
    max_record_window: "24h" # per-trace recording cap. Must be > 0 when enabled.
```

`GET /api/v1/traces/:id` returns the `failure_reason` field on the merged
`TraceMeta` so the UI can render why a pipeline failed.

### Engine resource metrics (trace-scoped)

`GET /api/v1/traces/:id/metrics` returns the engine pod's CPU, memory, disk
read/write and network rx/tx over the trace's time window, as a curated set of
series (`{name,label,unit,points:[{t,v}]}`). The supervisor builds the scoped
PromQL server-side (the UI never writes PromQL) and queries VictoriaMetrics;
the window is `[started_at, started_at+duration_ms]` (or `[started_at, now]`
while running, last 24h when unknown), bounded to 24h. The pod selector is
`{namespace="<fleet.namespace>",pod=~"<engine-statefulset>-.*",container="engine"}`.

The data source is kubelet **cAdvisor** `container_*` metrics, scraped into
VictoriaMetrics by the subchart's default `kubernetes-nodes-cadvisor` scrape job
(enabled via `victoria.server.scrape.enabled`; the subchart's ClusterRole grants
`nodes/metrics`). Do not add a second cAdvisor job — duplicate jobs double every
summed series.

**VictoriaMetrics label limit.** The `kubernetes-nodes-cadvisor` job copies all
node labels onto each series (target ≈120 labels per series), so the chart sets
`victoria.server.extraArgs.maxLabelsPerTimeseries: "300"`. VictoriaMetrics'
default `-maxLabelsPerTimeseries` of 40 silently rejects **every** cAdvisor
series with `reason="too_many_labels"` (the scrape target still reports `up`);
`container_*` queries then return nothing and both the pipeline-view engine card
and the Runners page render empty. Lowering this value below the job's
per-series label count re-breaks both views with no scrape error, so keep it
above the cAdvisor target with headroom.

Admitting that high-cardinality label set also raises VictoriaMetrics' memory
footprint to ≈0.9 GiB at idle, so the chart sets
`victoria.server.resources.limits.memory: 4Gi`. A 1Gi limit leaves no headroom
and PromQL queries are OOMKilled (the scraper itself survives); raise the limit
alongside `maxLabelsPerTimeseries` when the node carries many labels.

The endpoint is auth-gated by the same visibility rules as the
trace detail endpoint; a missing `trace_meta` or absent cAdvisor data yields an
empty-but-valid payload (HTTP 200), and a disabled/unconfigured backend returns
`501`. See [ADR-037](design/ADR-037-pipeline-view-observability.md).

**Recorded during the run.** A leader-only background recorder samples every
running trace every `pipeline.metrics.record_interval` and writes the six
cAdvisor-derived series into VictoriaMetrics under distinct `dagger_engine_*`
metric names tagged `{trace_id="<id>",version="<version>"}`. The endpoint reads
those recorded series first and only falls back to the live cAdvisor query when
nothing was recorded. This makes the pipeline card survive engine scale-down
(~310s idle TTL) and short trace windows, and the existing history purge deletes
the recorded series through the same `{trace_id="..."}` matcher
(`DeleteTraceSeries`). Recording is bounded by `pipeline.metrics.max_record_window`
per trace, "only while running", and VictoriaMetrics retention. The `rate()`
lookback is `pipeline.metrics.rate_window` (default `1m`, down from `5m`) so
charts appear promptly after an engine starts. See
[ADR-048](design/ADR-048-pipeline-metrics-recording.md).

### Fleet metrics (Runners page)

The same cAdvisor data path powers `GET /api/v1/fleet/:version/metrics`
(auth-gated, any authenticated user), which serves the Runners-page charts:

- **Window**: a rolling `[now - 15m, now]` (no trace window exists on the
  fleet page), `step` = `pipeline.metrics.step`.
- **Series**: the same six engine series (CPU, memory, disk read/write,
  network rx/tx), selected by
  `{namespace="<fleet.namespace>",pod=~"<engine-statefulset>-.*",container="engine"}`
  and summed across replicas.
- **Storage**: aggregate `container_fs_usage_bytes` (used) and
  `container_fs_limit_bytes` (capacity) for the engine pods. When cAdvisor
  reports no capacity, the fallback is `fleet.engine_storage_size × replicas`;
  when that is also unknown, `percent` is `-1` (rendered as `-`).
- **Errors**: a malformed `:version` is `400`, a disabled metrics service is
  `501`, and an unknown-but-well-formed version or a backend failure yields an
  empty-but-valid payload (HTTP 200). See
  [ADR-042](design/ADR-042-runner-fleet-metrics-storage.md).

---

## Authentication

The supervisor supports multi-user authentication with role-based access
control (RBAC). Users have roles `admin` or `user`; users belong to zero or
more **groups**; groups carry engine-session quotas and project visibility.

### Auth mechanisms

- **Username + password** → JWT (HS256, access 15m / refresh 7d, rotated on
  use). The primary path for human/UI login.
- **GitHub OAuth** (`auth.oauth.enabled: true` with `provider: github`) → JWT.
  The callback is `/api/v1/auth/oauth/github/callback`. `allowed_orgs` restricts
  org membership and `allowed_teams` restricts `"org/team"` membership (when
  both are set, both must be satisfied; empty = allow all). `default_group`
  auto-joins new OAuth users to a group.
- **Generic OIDC** (`auth.oauth.enabled: true` with `provider: oidc`) → JWT.
  Discovery via `issuer_url` `/.well-known/openid-configuration`; the callback
  is `/api/v1/auth/oauth/oidc/callback`. `allowed_groups` is the canonical
  groups-claim allowlist (`allowed_orgs` remains a deprecated alias; the
  effective allowlist is their union). Covers Dex, Keycloak, Google, Auth0, etc.

Internal (username/password) auth and an OAuth/OIDC provider can be enabled
**concurrently** (`auth.internal.enabled: true` **and**
`auth.oauth.enabled: true`): the sign-in screen offers both login paths,
`GET /api/v1/auth/providers` reports `internal`, `oauth_github` and `oauth_oidc`
independently, and only OAuth users are subject to IdP membership
revalidation — internal users carry no `oauth_provider` and bypass the
revalidator entirely (ADR-042). The only hard failure is disabling *both*:
the supervisor refuses to start.

Both providers support **regex group mapping** via `group_mappings`: an ordered
list of `{pattern, replacement}` rules applied to the upstream provider groups
(GitHub orgs + `"org/team"` teams; OIDC `groups_claim`). The first matching
rule produces the supervisor group name (`$1`/`${name}` capture substitution,
`$$` = literal `$`); a provider group matching no rule is dropped. Mapped names
are resolved by group name and the user is **added** to them; a mapped target
group that does not exist is **auto-created** (idempotently, race-safe) with
`agent_available=true` and `max_runner_sessions` set to
`auth.oauth.mapped_group_max_runner_sessions` (0 = unlimited). A group that
already exists is left unchanged — its quota is never overwritten. Membership is
applied on every login and IdP revalidation; admin-managed memberships are never
removed, while memberships this feature previously added are reconciled (a
membership is removed once its mapped group no longer resolves). An empty
`group_mappings` list means no mapping: no membership is added, and any
membership this feature previously added is removed (only `default_group`
auto-join applies).

Important notes:

- `allowed_groups` / `allowed_orgs` are checked against the **raw upstream
  group names, BEFORE mapping** (fail-closed: a user whose claim values do not
  literally match gets `group_required`).
- Mapping assigns **group membership only, never the admin role** — use
  `admin_groups` (below) for role promotion.
- Mapped target groups are **auto-created** when missing, with
  `agent_available=true` and the configured
  `mapped_group_max_runner_sessions` (0 = unlimited); an existing group is left
  unchanged. `default_group` is the only group that must pre-exist (it is
  bootstrapped as `default`).
- Always anchor mapping patterns (`^...$`): an unanchored pattern also matches
  longer names (prefix match).

### Session revocation (`token_version`, ADR-045)

Every issued JWT carries a per-user counter, `token_version`, and the
supervisor re-checks it against the stored user on **every** token resolution
(access and refresh). Three events bump the counter and therefore revoke
**all** previously issued sessions of that user, cluster-wide and immediately:

- **Logout** (`POST /api/v1/auth/logout`) — best-effort: the cookies are
  cleared and `204` is returned even if the bump fails (a WARN is logged and
  old tokens remain valid until expiry until it succeeds).
- **Self password change** (`PUT /api/v1/auth/password`) — the bump is part of
  the same persisted update as the new hash; a failed bump fails the whole
  change with `500`, so a new password is never stored while old tokens would
  stay valid.
- **Admin password reset** (`PUT /api/v1/users/:id/password`) — same
  guarantee.

A token minted before the bump fails with `401 session revoked; please sign in
again`; a fresh login (or the first refresh after the bump) issues a pair
carrying the current version. API tokens (`dct_…`) are unaffected — they carry
their own revocation (deleting the token row).

Upgrade compatibility: pre-existing user records and tokens lack the field and
default to `0`, so nothing is invalidated by deploying this change.

### Automatic admin role via `admin_groups`

`auth.oauth.admin_groups` is an allowlist of **raw upstream** provider group
names (exact, case-sensitive, matched **before** any `group_mappings` rule).
When any of the user's upstream groups exactly matches an entry, the user is
promoted to `RoleAdmin` at login and kept in sync at IdP revalidation:

```yaml
auth:
  oauth:
    # ...
    admin_groups: ["HM_ADM_ETL_Outils"]   # Dex/OIDC groups-claim value; GitHub: an org login or "org/team" slug
```

Semantics (ADR-031):

- Matching is **exact and case-sensitive** against the upstream group names the
  IdP controls (pre-mapping), so privilege escalation requires a literally
  named IdP group.
- An empty `admin_groups` disables the feature (no OAuth user is ever
  auto-promoted); the bootstrap admin and manual promotions are unaffected.
- Users promoted this way are tracked with an internal `oauth_admin` flag. When
  they lose the group in the IdP, the next login or revalidation **demotes**
  them back to `user`. A **manually promoted** admin (via the Users page / API)
  is never auto-demoted and never taken over by the group match.
- To make a demotion of an OAuth-granted admin stick, remove the user from the
  IdP group (or the group from `admin_groups`); an admin resetting the role to
  `user` via the API will be re-promoted on the next matching login.

### Troubleshooting group mapping

- Config keys are **snake_case** (`group_mappings`, `allowed_groups`,
  `issuer_url`, ...). camelCase keys decode as unknown and are silently
  ignored.
- `allowed_groups`/`allowed_orgs` run on **raw upstream** names, before
  mapping (see above).
- Mapped target groups are **auto-created** when missing (idempotent, race-safe)
  with `agent_available=true` and `mapped_group_max_runner_sessions`; an existing
  group is never modified. A mapped name that is not a valid supervisor group
  name (e.g. contains a space or exceeds 64 chars) is skipped with a Warn log and
  is never stored.
- Mapping grants membership, not the admin role — set `admin_groups` for role
  promotion.
- Each successful login/revalidation logs
  `oauth: group mapping applied` (INFO) with `upstream_groups` →
  `mapped_groups` → resulting `oauth_group_ids`, which shows exactly what
  mapped, what joined, and what was skipped. Auto-creation logs
  `oauth: auto-created mapped group` (INFO) with the group name and quota.

The upstream (provider) group names captured at the last successful
login/revalidation are persisted on the user and surfaced as `oauth_groups` in
`GET /api/v1/users` (admin) and `GET /api/v1/auth/me` (informational only;
authorization always uses the supervisor-side memberships).

### IdP group-membership revalidation (ADR-027)

When OAuth is enabled, the supervisor can detect when a user is removed from an
allowed group (or deleted from the IdP) while already holding tokens, and revoke
their access. This closes the de-provisioning gap described in ADR-027.

The mechanism works as follows:

1. At OAuth login, the upstream credential (GitHub access token or OIDC
   access+refresh token) is encrypted at rest on the user record.
2. On every **refresh** and on **Resolve** (when the per-user cache is stale),
   the supervisor re-validates the user's current IdP group membership using
   the stored credential. Results are cached behind a TTL-bounded, single-flight
   cache (default interval: 5m).
3. On **positive revocation** — userinfo succeeds but the groups no longer
   satisfy `allowed_groups`/`admin_groups` (`domain.ErrForbidden`), or GitHub
   answers 401/404 on its never-expiring token **or the stored credential
   fails to decrypt** — the user is marked
   **deactivated** cluster-wide (Raft-replicated) and their API token is
   revoked. All pods reject their JWTs within the revalidation interval.
4. An **unusable OIDC credential** (refresh rejected with
   `invalid_grant`/`invalid_token`, or a userinfo 401 that refresh cannot
   recover — i.e. the refresh token expired, was rotated, Dex restarted
   statelessly, a multi-pod refresh raced, or it was genuinely revoked; per
   RFC 6749 §5.2 these are indistinguishable) is classified as
   `stateExpired` — **"cannot verify", never "revoked"** (issue #30): the
   same grace window as an unreachable IdP serves last-known-good membership,
   then `revalidate_fail_open`/fail-closed applies. The user is **never**
   deactivated and their `dct_` API token is **never** deleted; a UI re-login
   stores a fresh credential and is picked up on the very next check (no
   waiting for `revalidate_interval`).
5. When the IdP is unreachable (transport error, `stateUnavailable`), the same
   configurable **grace window** (default 1h) serves last-known-good
   membership. After grace expires, behavior is fail-closed (deny) by default,
   or fail-open if `revalidate_fail_open: true`.
6. An optional `session_max_age` forces full re-login for OAuth users whose
   session exceeds the bound, closing the window even for pre-upgrade users
   without stored credentials.

Behaviour matrix:

| Revalidation outcome | State | Side effects |
|---|---|---|
| userinfo OK | `stateOK` | reconcile memberships/role |
| userinfo OK, groups fail allowlist | `stateRevoked` | **deactivate + revoke API token** |
| refresh `invalid_grant`/`invalid_token`/401 (expired/rotated/revoked) | `stateExpired` | serve cache within grace, then fail policy; **never deactivate/delete** |
| IdP unreachable (transport) | `stateUnavailable` | same grace/fail policy |

Config keys:

| Key | Default | Description |
|---|---|---|
| `auth.oauth.revalidate_interval` | `5m` | Per-user cache TTL for successful IdP re-checks. |
| `auth.oauth.revalidate_grace` | `1h` | Serve last-known-good when the IdP is unreachable or the OIDC credential is unusable. |
| `auth.oauth.revalidate_fail_open` | `false` | After grace: false = deny, true = allow. |
| `auth.oauth.session_max_age` | `0` | Hard bound on OAuth session age; 0 = disabled. |

**Tradeoff: revocation speed vs re-auth frequency.** `revalidate_interval`
bounds how long a removed member keeps access; `revalidate_fail_open: false`
(default) denies once `revalidate_grace` passes an unverifiable check. On the
other side, an OIDC provider that expires refresh tokens forces users through
re-auth whenever a credential lapses — which the supervisor now tolerates
(serving cache within grace) instead of deactivating the user. Operators who
want "never re-auth" keep polling-based revocation by configuring the IdP
persistently (see the Dex recipe below) and setting `session_max_age` as the
periodic hard re-login backstop.

**Warning: `revalidate_fail_open: true` combined with `session_max_age: 0`
(the default) trusts the last-known-good groups indefinitely while the
credential stays unusable.** Fail-open only ever serves cached groups, and
`session_max_age: 0` removes the only bound that would eventually force a
re-login (and therefore a fresh allowlist evaluation) — so a user whose access
should have lapsed keeps it for as long as the credential stays broken. That
is a real availability-over-security tradeoff: prefer fail-closed (the
default), or pair fail-open with a finite `session_max_age`.

During rollout, set `session_max_age: "24h"` to force re-login for pre-upgrade
users, which then captures a credential and enables revalidation.

For OIDC providers, the service now requests `offline_access` scope
(automatically appended when missing) so a refresh token is returned for later
revalidation. Operators may need to enable it for the client on the IdP.

**Dex configuration recipe** (avoid refresh-token expiry while keeping
revocation polling):

```yaml
storage:
  type: kubernetes     # persistent — a stateless Dex restart invalidates every
                       # refresh token when storage is in-memory.
oauth2:
  refreshTokens:
    # absoluteLifetime: unset (or very large) — no hard refresh-token expiry.
    validIfNotUsedFor: 90d    # generous idle window, comfortably > revalidate_grace.
    reuseInterval: 10m        # > auth.oauth.revalidate_interval; a safety
                              # margin for refresh-token rotation.
```

Pair it with `auth.oauth.session_max_age` (e.g. `"720h"`) as the hard backstop
that forces a full re-login — and therefore a fresh allowlist evaluation — on a
bounded schedule.

**Leader-only refresh (issue #61).** OIDC revalidation refreshes the upstream
credential only on the Raft leader (`OIDCOAuthService` gates on
`RaftStore.IsLeader`); followers short-circuit and serve the user's replicated
supervisor memberships from the store. This is required because only the leader
can persist a rotated refresh token through the Raft FSM — a follower that
rotated one would strand it once Dex's `reuseInterval` closed. The practical
effect is that followers serve membership up to one `revalidate_interval`
staler than the leader; the leader replicates the fresh credential and
reconciled memberships so followers converge. A user deactivated by the leader
is replicated as deactivated and denied on followers too.

**Deterministic re-login recovery (ADR-049).** A cached denial (IdP transport
error, `stateUnavailable`, or an unusable credential, `stateExpired`) is keyed
by local user ID but is invalidated by the account's **login generation**
(`OAuthLoginVersion`, advanced on every accepted login) in addition to the
encrypted credential ciphertext. This holds for every cache state, including a
cached success. The practical effect: an authorized identity can re-login
immediately after a transient IdP failure — there is no account-switch
workaround and no need to wait for the negative TTL. Encryption being disabled
(empty ciphertext) still advances the login generation, so recovery works there
too.

**Visible OAuth/authentication failures.** The SPA never silently loops back to
the login screen. The login screen renders exactly one message from the
whitelisted error hints `oauth`, `group_required`, `account_disabled`,
`auth_conflict`, `session` (unknown non-empty codes render the generic OAuth
message). The OAuth callback always terminates on the fixed local login route;
it never restarts the provider flow or retries an already exchanged code. A
canceled IdP callback, a state/nonce mismatch, a missing code, an exchange or
store failure, a non-leader forward failure and a disabled provider all land on
that fixed error target. Session cookie attributes are unchanged (names from
`auth.cookie.*`/defaults, `Path=/`, host-only, HttpOnly, SameSite=Lax,
`Secure` from config or TLS).

**Account lifecycle: disable, delete (tombstone), restore, enable (ADR-049).**
Administrators manage accounts through `POST /api/v1/users/:id/state` with
`{"action":"disable"|"enable"|"restore"}` (application/json; 200 with the
updated user; 409 for a stale write or last-active-administrator conflict; 403
for a blocked/self action; 415 for a wrong content type):

- **Disable** sets an administrator-managed `disabled_at` distinct from an IdP
  `deactivated_at`. It revokes the API token and invalidates outstanding JWTs
  (token-version bump). A later successful IdP login **cannot** clear it.
- **Delete** is a soft delete (tombstone) for every account: the ID, username
  and `(provider, subject)` identity are reserved, credentials and group
  memberships and the API token are removed, and outstanding JWTs are
  invalidated. Deleted rows are listed to admins and visibly marked.
- **Restore** clears only the deletion and leaves the account disabled and
  credentialless; an administrator then sets a password and explicitly enables
  it (an OAuth account needs a fresh IdP login).
- **Enable** rejects a still-deleted row and never restores a token.

Explicit self-disable/self-delete and removal of the **last active
administrator** (disable, delete or role demotion) are rejected atomically in
the Raft FSM. IdP policy can still revoke a user's access by design; the guard
covers administrator management only. Count includes tombstones, so bootstrap
cannot silently recreate an administrator merely because every account was
deleted. Accounts hard-deleted before this upgrade cannot be reconstructed.

**Stale-write protection.** Account and OAuth mutations are revision-checked
atomic Raft commands: the revision precondition is evaluated before any account,
membership or token effect, so a stale authentication or administrator write has
zero effect and cannot overwrite newer credentials, bans, deletions,
memberships or token versions. The user record never exposes its revision or
login generation to the browser.

**Maintenance rollout (ADR-049).** Because old binaries ignore the new fields
and commands, upgrading requires a coordinated all-voter maintenance window:
stop all supervisor processes on the target StatefulSet (retain the configured
replica count and PVCs), back up each quiesced Raft volume with the operator's
existing process, then start every voter on the same new binary and wait for
quorum. A mixed-version rollout and a rollback to the old binary after new
commands/snapshots are unsupported. The Clock seam used by tests is
service-only and not a configurable deployment option (no config/Helm key).

**Bundled test IdP (Dex + OpenLDAP subcharts).** The Helm chart ships Dex and
OpenLDAP as optional, condition-gated dependencies (`dex.enabled` /
`openldap.enabled`, both `false` by default; ADR-042). Enabling both installs
Dex behind `https://dex.example.com` (nginx ingress, cert-manager
Let's Encrypt — publicly trusted, so `auth.oauth.ca_cert_path` is not needed)
plus an in-cluster OpenLDAP seeded with a test user (`jane`) and group (`devs`)
via `customLdifFiles`; Dex's LDAP connector is what provides `groups` +
refresh tokens (the Dex `local`/passwordDB connector has **no** groups). The
revalidation knobs are chart-settable as `auth.oauth.revalidateInterval`,
`revalidateGrace`, `revalidateFailOpen` and `sessionMaxAge` (rendered to
`revalidate_interval` / `revalidate_grace` / `revalidate_fail_open` /
`session_max_age`). Two hard invariants: the Dex static-client secret must be
**identical** to `auth.oauth.clientSecret` (a mismatch fails with
`invalid_client` at the token endpoint), and issuer URLs must have **no
trailing slash** (go-oidc discovery is trailing-slash-sensitive).

**Short-expiry test tuning vs production tuning.** The bundled test IdP
deliberately runs *tight* windows so the issue #30 expiry scenario plays out
in minutes: Dex `refreshTokens.absoluteLifetime: 10m` / `validIfNotUsedFor:
5m` / `reuseInterval: 5m`, `expiry.idTokens: 1m`, memory storage (a stateless
Dex restart invalidating every refresh token **is** the intended #30
trigger), supervisor `revalidate_interval: 30s` / `revalidate_grace: 2m`.
`expiry.idTokens` matters for de-provisioning speed: Dex bakes the `groups`
claim into the access token **at issuance** (default validity **24h**) and the
supervisor refreshes a credential only once the access token is nearly
expired — so with Dex defaults a group removal reaches the allowlist check
only at the next refresh, up to a day later. At `1m` (oauth2's expiry delta
is 60s) every revalidation refreshes, Dex's LDAP connector re-queries the
directory, and removals are detected within `revalidate_interval`. This is
test tuning only — it forces periodic re-auth. Production keeps the recipe
above instead: persistent Dex storage (`kubernetes`), no `absoluteLifetime`,
generous `validIfNotUsedFor`, `reuseInterval > revalidate_interval`, a finite
`session_max_age` backstop, and an `expiry.idTokens` aligned with your
required de-provisioning latency. The tight `reuseInterval` no longer risks
stranding a credential: refresh is leader-only (issue #61), so a follower never
rotates a token it cannot persist.
- **Per-user API tokens** (`dct_<32 random bytes hex>`) for CI. Each user has
  at most one token; the plaintext is shown once at creation/regeneration.
  Tokens are stored as a SHA-256 hash plus an AES-256-GCM-encrypted ciphertext
  so the **Connect** page can reveal them on demand. Use it as
  `DAGGER_CLOUD_TOKEN`. This is the recommended path for CI. Tokens created
  before the ciphertext column was added are not recoverable — regenerate to
  enable reveal.
- **Legacy flat-file tokens** (`auth.internal.tokens_file`) — DEPRECATED.
  When configured, tokens in the file still authenticate as a synthetic
  `legacy` admin identity (full access, quota bypass) for zero-breakage
  migration. Run `supervisor migrate-tokens` to import them as real users +
  API tokens, then remove the key.

Auth is always enforced — there is no fully-disabled mode. Setting
`auth.internal.enabled: false` disables username/password login and legacy
flat-file tokens; it requires `auth.oauth.enabled: true` with a fully
configured provider, or the supervisor refuses to start. When internal auth is
disabled, `POST /api/v1/auth/login` returns 404 and OAuth is the sole login
path.

### OAuth provider: generic OIDC (Dex example)

```yaml
auth:
  internal:
    enabled: false
  oauth:
    enabled: true
    provider: "oidc"
    issuer_url: "https://dex.example.com"
    client_id: "dagger-kubernetes"
    client_secret: "${OAUTH_CLIENT_SECRET}"
    redirect_url: "https://supv.example.com/api/v1/auth/oauth/oidc/callback"
    allowed_groups: ["devs"]   # canonical groups-claim allowlist (empty = allow all)
    default_group: ""
    scopes: ["openid", "profile", "email", "groups", "offline_access"]  # offline_access -> refresh token (auto-appended anyway)
    username_claim: "preferred_username"
    groups_claim: "groups"
    group_mappings:            # optional regex group mapping (always anchor: ^...$)
      - pattern: '^dex:dev-(.*)$'
        replacement: 'dev-$1'
    # Group mapping grants MEMBERSHIP only. To also grant the admin ROLE to the
    # Dex group, list the RAW upstream group name here:
    admin_groups: ["HM_ADM_ETL_Outils"]
```

### OAuth provider: GitHub (org + team restriction example)

```yaml
auth:
  oauth:
    enabled: true
    provider: "github"
    client_id: "Ov23li...github-app-client-id"
    client_secret: "${OAUTH_CLIENT_SECRET}"
    redirect_url: "https://supv.example.com/api/v1/auth/oauth/github/callback"
    allowed_orgs: ["acme"]          # optional org restriction
    allowed_teams: ["acme/eng"]     # optional team restriction (AND-ed with orgs)
    group_mappings:
      - pattern: '^acme$'
        replacement: 'acme-all'
    # Grant the admin role to members of the acme/ops-admins team (raw slug):
    # admin_groups: ["acme/ops-admins"]
```

### Bootstrap admin

On first boot with an empty `users` table, the supervisor creates an admin
from `auth.bootstrap_admin.username` (default `admin`). When
`auth.bootstrap_admin.password` is empty, a random 16-byte hex password is
generated and written **before** the account is created to
`auth.bootstrap_admin.password_file` (mode `0600`; default
`<database.dir>/bootstrap-admin-password`, override via
`DAGGER_KUBERNETES_AUTH_BOOTSTRAP_ADMIN_PASSWORD_FILE`). The first-boot WARN
log records only the file path — never the password itself (CWE-532). If the
file cannot be written, supervisor startup fails rather than creating an
account whose password is unrecoverable. Set the password explicitly in
production to skip generation entirely.

### Default group

On first boot with an empty groups table, the supervisor auto-creates a system
group named `default` with `AgentAvailable=true` and unlimited runner sessions.
Every user that would otherwise have zero group memberships is automatically
added to this group:

- **Internal users** (created via the admin API): assigned on creation.
- **OAuth users**: assigned on every login if no group-mapping rules matched.
- **Existing users at upgrade time**: swept into the default group on first
  boot when the groups table was previously empty.

Admins can rename, reconfigure, or delete the `default` group through the
admin UI/API after bootstrap. If deleted, users with no other groups will not
be able to provision engines until manually assigned to a group.

### Groups, projects, and quota

- **Groups** carry `max_runner_sessions` (0 = unlimited),
  `agent_available` (whether engines can be provisioned for the group), and
  an optional `auto_assign_pattern` regex. Groups auto-created by OAuth
  `group_mappings` carry the configured default
  `auth.oauth.mapped_group_max_runner_sessions` (0 = unlimited).
- **Projects** (CI pipelines identified by repo slug) are assigned to groups
  with this precedence (highest first): (1) an explicit assignment (admin UI /
  API) is never touched; (2) a matching `attribution.project_mappings` rule is
  authoritative; (3) otherwise the first group (by id order) whose
  `auto_assign_pattern` matches the project name. Assignment is set-once: once a
  project has a group, later ingests do not re-evaluate it.
- **Quota**: a group's active sessions = active leases of all its members. A
  multi-group user's session counts against EACH of their groups. Admission to
  `POST /v1/engines` requires ≥1 group with `agent_available=true` and
  remaining capacity; admins bypass. Users with no groups get 403.

### Config-driven project → group mapping

`attribution.project_mappings` is a Helm-settable, ordered list of
`{pattern, group}` rules that maps a project name (CI repo slug) to a
supervisor group at OTLP ingest. It is the declarative counterpart to a
group's per-group `auto_assign_pattern` (admin API/UI only).

```yaml
attribution:
  project_mappings:
    - pattern: '^github\.com/acme/.*'   # Go regexp vs project name (case-sensitive; (?i) opts in)
      group: 'acme'                      # literal target supervisor group name (must exist)
```

- **First-match-wins**: rules are applied in config order; the first matching
  rule wins. Multiple matches are not ambiguous.
- **Unanchored, case-sensitive**: Go `regexp` `MatchString` semantics. Always
  anchor (`^...$`) or a pattern also matches longer names; use `(?i)` for
  case-insensitive matching.
- **Authoritative when matched**: if a rule matches but its target group does
  not exist, the project is skipped with a WARN — it does **not** fall through
  to `auto_assign_pattern`. Target groups are never auto-created; create them in
  the same Helm change.
- **Complement, not replace**: config mappings run before `auto_assign_pattern`;
  an empty list (the default) leaves existing behavior unchanged.
- **Ingest-only, not retroactive**: mapping applies only to projects whose
  `group_id` is empty at OTLP ingest. Already-assigned projects are never
  re-mapped; existing unassigned projects are re-evaluated on their next ingest.

### Trace visibility

- Admins see all traces.
- Users see traces where `group_id` is one of their groups, OR `user_id` is
  themselves (owner always sees own pipelines, even when unassigned).
- Unknown/missing trace metadata → admin-only (fail-closed; non-admins get
  404, not 403, to avoid leaking existence).

### JWT secret

`auth.jwt.secret` (HS256). When empty, the supervisor auto-generates a 32-byte
random secret on first boot and persists it in the Raft-backed `meta` store. Set it
explicitly in secret storage (Helm Secret / env) for production before
dropping the auto-generated one.

### API-token encryption key

`auth.token.encryption_key` (at least 32 bytes) encrypts token plaintexts at
rest so the Connect page can reveal them. The value is SHA-256-derived into a
fixed 32-byte AES-256-GCM key before use, so any secret ≥ 32 bytes works. When
empty, the supervisor auto-generates a 32-byte key on first boot and persists
it in the Raft-backed `meta` store (dev mode, with a startup warning). Set it
explicitly via env (`DAGGER_KUBERNETES_AUTH_TOKEN_ENCRYPTION_KEY`) or a K8s Secret
in production so DB compromise alone does not yield token plaintexts — exactly
as with the JWT secret.

### Configuration

See the [Full reference](#full-reference) for all `auth.*`, `database.*`, and
`raft.*` keys. Key env overrides: `DAGGER_KUBERNETES_AUTH_JWT_SECRET`,
`DAGGER_KUBERNETES_DATABASE_DIR`, `DAGGER_KUBERNETES_RAFT_BIND_ADDR`,
`DAGGER_KUBERNETES_AUTH_BOOTSTRAP_ADMIN_PASSWORD`.

### Storage (Raft) & multi-user migration

The supervisor persists all multi-user RBAC state, trace metadata, and the
cache routing tables in a **Hashicorp Raft** replicated state machine (see
ADR-015). Raft always runs — a single-node deployment is just a one-voter
cluster. On first boot with an empty FSM the store starts **fresh**: there is
**no migration path** from the legacy SQLite store, and the `modernc.org/sqlite`
dependency has been removed from the project entirely.

The Raft node lifecycle, storage wiring, peer discovery, transport, autopilot,
and follower→leader proxying are provided by the shared
`github.com/disaster37/go-raft` library (see ADR-050). The relational FSM and
the unified config loader remain supervisor-owned. Follower→leader forwarding
uses `go-raft/httpext.Forwarder`, which preserves incremental SSE streaming and
64 MiB OTLP request-body streaming.

- **Single-node (default):** leave `raft.peers` empty; the node bootstraps with
  itself as the only voter and is always the leader.
- **Multi-node:** the Helm chart ships a `StatefulSet` + headless Service.
  Peers are discovered from the StatefulSet's stable pod DNS names
  (`<sts>-<i>.<headless>.<ns>.svc.<cluster_domain>:8081` for
  `i=0..replicas-1`; `raft.cluster_domain` defaults to `"cluster.local"`,
  so peer addresses are full FQDNs — set `""` only when your cluster DNS
  does not serve the `cluster.local` suffix) —
  pure DNS arithmetic, no K8s API calls and no pod IPs. The headless
  Service sets `publishNotReadyAddresses: true` so pods resolve (and can
  elect a leader) before they are Ready. Each pod advertises its **stable pod
  DNS name**, not `127.0.0.1` and not its pod IP (pod IPs change on every pod
  recreation, which would invalidate certificates and the durable raft
  addresses). Startup resolution of the advertise address retries in-process
  for up to 2 minutes instead of exiting, so a brand-new cluster whose DNS is
  still warming up does not crash-loop the pods.
  **NodeLocal DNSCache bypass:** when the cluster runs the NodeLocal DNSCache
  add-on, its `cache 30` can serve a stale positive A record for up to 30 s
  after a pod is recreated. The chart therefore renders `dnsPolicy: None` +
  `dnsConfig` on the supervisor StatefulSet by default
  (`supervisor.dns.enabled: true`), pointing the pod straight at the cluster's
  kube-dns/CoreDNS service (`supervisor.dns.nameserver` — k3s `10.43.0.10`,
  kubeadm `10.96.0.10`) with `ndots: 1`. Set `supervisor.dns.enabled: false`
  to restore the cluster default DNS; in that case reduce the add-on's
  `cache 30` → `cache 5` for the `cluster.local` zone (a cluster add-on
  ConfigMap change, not a chart change) to shorten the stale window.
  In the chart the voter count is derived from
  `supervisor.replicaCount` (each supervisor pod is one voter; there is no
  separate `raft.replicas` knob). Set it to an **odd number ≥ 3** for quorum
  fault tolerance; a 2-node cluster loses quorum on a single failure.
  Outside the chart (bare binary / Docker) set `raft.replicas` + 
  `raft.statefulset_name` + `raft.headless_service` yourself.
- **Transport TLS:** the Raft transport is **mTLS** when `raft.tls.enabled` is
  true (the Helm chart default). New installations default to `pki_mode:
  self-signed` (Vault-style keyring verification). An existing `pki_mode:
  shared-ca` installation is migrated **automatically**: change the Helm value
  (or drop the override, since `self-signed` is the chart default) and let
  `helm upgrade` roll the StatefulSet — no CLI, Secret or FSM step. On its first
  leader tick the supervisor sees self-signed configured with a stable
  shared-ca keyring and commits **one** Raft log entry: a `STAGED` keyring whose
  active key is the legacy CA as a **keyless trust-only anchor** and whose
  pending key is a fresh self-signed key (the "CA injection" — it lives in the
  replicated keyring, so it is included in the FSM and in every keyring
  snapshot, and published to the `<release>-raft-ca` Secret by the upstream
  rotator). The transport then trusts **both** views (`CAPool` = legacy CA,
  `SelfSignedCerts` = the pinned new cert) while old and new pods overlap; the
  upstream phased rotation activates the self-signed key (`ACTIVE_DUAL`) and
  prunes the anchor only after **every** voter installed the dual-trust
  keyring, so the settled Secret carries just the self-signed cert + key.
  Downtime is zero and no human action is involved (ADR-084). In SharedCA
  mode a self-signed internal CA is generated with `goca` and shared across
  pods via the `<release>-raft-ca` Kubernetes Secret;
  each pod issues itself a per-node leaf certificate (SANs = pod DNS names +
  `127.0.0.1`, no pod IPs — they are not stable). Pod-0 writes the CA Secret;
  the others poll it before issuing their leaf. TLS 1.2+,
  `RequireAndVerifyClientCert`. A persisted leaf is reused on restart only if
  it is still valid, still chains to the **current** CA, and still **covers**
  the CN/SAN set being advertised (a superset is fine — extra names on its own
  cert are harmless) — so recreating the CA Secret, growing the required SAN
  set, or an expired cert re-issues the leaf on every pod instead of looping
  forever on `x509: certificate signed by unknown authority` between pods,
  while shrinking the advertised URI form (e.g. `.svc.cluster.local` → `.svc`)
  keeps the old cert so rolling upgrades survive mixed-dial clusters. No
  operator PVC surgery is needed: the stale leaf on the PVC is overwritten
  in place. For non-Helm deploys you
  can pre-provision CA + leaf PEM files via `raft.tls.ca_cert`/`cert`/`key`
  (manual mode) — `raft.tls.enabled` must be set uniformly across all peers.
  The `<release>-raft-ca` Secret contains the internal CA **private key** (any
  pod may issue peer certs), and the engine-client minting CA is likewise
  shared via the `<release>-minting-ca` Secret. Both Secrets hold CA private
  keys and must be RBAC-restricted to the supervisor ServiceAccount.
- **Follower reads:** every node waits until *a* leader exists, then serves
  **stale local reads**. Writes are leader-only via `raft.Apply`; a follower
  returns `ErrNotLeader` (HTTP 503) on writes — clients retry. The leader
  provisions the JWT secret and token-encryption key; followers wait for those
  meta keys to replicate to their local FSM before becoming Ready.
- **Leader forwarding / relay (ADR-041):** the chart's `-control` and `-data`
  Services select **all** pods (there is no leader label). A follower serves
  reads locally, forwards leader-pinned control-plane requests (writes and the
  SSE `/live` route) to the current leader over an HTTPS hop with full
  certificate verification, and relays the raw mTLS data-plane tunnel to the
  leader's internal relay-in port (`server.data_addr` port + 1 = 8444). The
  forward hop targets the pod-to-pod internal control listener
  (`server.control_addr` port + 2 = **8082**) serving a minting-CA leaf with
  each pod's own exact FQDN SANs in every TLS-provider mode; cert-manager is
  public-facing only. During an election writes return 503 briefly and clients
  retry; there is no zero-endpoint window.
- **Scale-up / scale-down (live):** the leader reconciles membership against the
  live StatefulSet `spec.replicas` on every pass, so a `kubectl scale
  statefulset` (or a values-only Helm replica change) is authoritative without
  restarting surviving pods. Scale-up adds the missing ordinals; scale-down
  removes undesired ordinals highest-first from the leader while quorum still
  commits. On SIGTERM each pod calls `DrainForShutdown`: a still-desired
  ordinal only transfers leadership (ordinary restart never changes voters),
  an undesired ordinal waits for its committed removal and persists a
  tombstone. Retained PVCs of removed ordinals clean-rejoin automatically from
  the tombstone and the latest versioned Secret bundle; empty PVCs never
  bootstrap a second cluster.
- **Termination / preStop:** the preStop hook waits
  `supervisor.preStopDelaySeconds` (default `5s`) for kube-proxy/ingress
  endpoint propagation, then sends `SIGTERM` to PID 1; the pod's kubelet
  `terminationGracePeriodSeconds` is the app grace plus that delay. The
  application owns the bounded drain, and its budget is
  `drainBudget = termination_grace_period - 10s` measured from SIGTERM: the
  preStop wait elapses before SIGTERM, so it never subtracts from the
  app-level budget, and **10 seconds** stay reserved for HTTP/process
  cleanup: 60s grace (default) → 50s drain, 15s (chart minimum) → 5s,
  120s → 110s. The chart fails to render below 15s. There is no
  leave command in the hook, and ordinary SIGTERM never calls `LeaveCluster`.
- **Probes and readiness:** `/startup` follows `IsStarted`, `/readyz` follows
  `IsCleanState` (503 while draining, removed, not caught up, or after a
  keyring install failure), and `/livez` is never membership-gated but reports
  `503 {"status":"wedged"}` when the process-progress watchdog sees no Raft
  progress for `raft.livez_watchdog_threshold` (default `5m`) — the chart's
  liveness probe targets `/livez` so a correctly draining pod is not killed
  mid-transition while a genuinely wedged process is restarted.
- **Verified leadership handoff (ADR-072):** a still-desired ordinal's drain no
  longer trusts a fire-and-forget transfer. go-raft v1.1.2's
  `transferLeadershipToTarget` logs and returns, so `DrainForShutdown` reports
  `restart` even when leadership never moved. The supervisor therefore re-runs
  the transfer every `1s` inside the remaining drain budget (per attempt `10s`)
  and only stops once `IsLeader()` is false; a handoff that never completes
  increments `dagger_kubernetes_raft_leadership_transfer_failures_total` and the
  pod exits as an ordinary restart (a peer re-elects) instead of blocking
  termination. v1.1.3 reports this itself via `ErrLeadershipTransferIncomplete`,
  the `transfer-incomplete` drain mode and upstream's
  `raft_leadership_transfer_failures_total{reason}`; the downstream metric keeps
  the alert working on v1.1.2.
- **Follower→leader forwarding retries (`server.forward_retry`, ADR-072 / ADR-073):** a
  forwarded request that lands on a follower while the leader is changing is
  retried up to `max_attempts` within `total_budget`; `ErrNoLeader` attempts
  are spaced across the remaining budget with a context-aware wait so an
  immediate error cannot exhaust all attempts before an election finishes;
  `per_attempt_timeout` is armed **only when another attempt can follow** (a replay-safe method
  before the final attempt), so slow leader-pinned writes such as
  `POST /v1/engines` are bounded by `response_header_timeout` (default `15m`)
  and the request context, never cut at the 2s per-attempt ceiling.
  **Idempotency contract:** a request is replayed only when the
  previous attempt provably never left the pod (`httpext.ErrNoLeader`, any
  method) or when the method is replay-safe (`GET`, `HEAD`, `OPTIONS`, and
  `DELETE` — idempotent by contract). `POST`/`PUT`/`PATCH` are **never** replayed
  on a transport error, because the write may already have been applied: the
  client receives `502`/`503` plus `Retry-After` and must reconcile by
  re-reading state (at-least-once, never silently double-applied).
  **Clean-state barrier:** a leader-pinned request served locally (on the
  leader or through a trusted internal marker) waits for `IsCleanState()` up to
  `total_budget`, even when retries are disabled, so a catching-up FSM cannot
  return a stale 404; follower-safe reads never wait. Timeout returns `503 raft
  state is catching up` with outcome `catching_up`. A subsequent forward retry
  has a separate budget (composition up to `2× total_budget`). `/readyz` checks
  Raft cleanliness before the status cache.
  **Honest error mapping:** no leader → `503 no raft leader available`;
  timeout (response-header timeout, per-attempt timeout while retryable, or
  context deadline) → `504 leader forward timed out; the request may have been
  applied on the leader`; invalid leader address → `502 leader address
  unavailable`; other dial/TLS/transport failures → `502 leader unreachable`.
  503 and 504 carry `Retry-After: <retry_after_seconds>`; a disconnected client
  gets no error body. Browser OAuth GETs keep their redirect error screen.
  Bodies are buffered for replay only up to 1 MiB; larger bodies are streamed
  once and never retried. `dagger_kubernetes_leader_forward_total{method,outcome}`
  counts every forward outcome (`success`, `no_leader`, `catching_up`, `timeout`,
  `unreachable`, `client_canceled`).
- **Forward loop-prevention markers:** the follower sets
  `X-Dagger-Kubernetes-Leader-Forwarded` (and `X-Dagger-Kubernetes-Forwarded-Host`)
  on the hop. The **public listener strips both before routing**, so a client
  can never smuggle them in to pin a request to a follower; the internal listener
  still honors the marker to break a forward loop. A request that arrives already
  marked on the internal listener is served locally, exactly like a follower
  landing on a stale leader address.
- **`/livez` progress watchdog (ADR-072):** `/livez` stays 200 whenever the pod is
  merely busy with lifecycle state, but it is **no longer unconditionally 200**. A
  local 5s-bounded Raft read (`ProgressProbe` — a `Stats()` read that a wedged
  Raft mutex can never satisfy) runs every `raft.livez_watchdog_interval`
  (default `10s`). If no probe has succeeded for `raft.livez_watchdog_threshold`
  (default `5m`, `0` disables), `/livez` returns `503 {"status":"wedged"}` and
  the kubelet restarts the container — the only failure liveness should ever act
  on: the process is not making progress at all. Membership state (draining,
  removed, not caught up, keyring install failure) still belongs to `/readyz`,
  never to `/livez`.
- **Quorum guard (ADR-072):** the chart refuses to render an even or sub-quorum
  voter count (`supervisor.replicaCount` must be odd and `>= 3` when the
  StatefulSet lifecycle is enabled) and renders a `PodDisruptionBudget` whose
  `minAvailable` defaults to `replicas/2 + 1` — exactly quorum — validated at
  render time. The supervisor enforces the same rule at startup for non-chart
  deployments; `raft.allow_unsafe_replicas: true` is the explicit, non-production
  escape hatch and renders a `NOTES.txt` warning. A PDB that lets two voters go
  down at once is a quorum-loss outage, not a maintenance window.
- **Topology spread (ADR-072):** `supervisor.topologySpread` renders a
  `topologySpreadConstraints` block (default `kubernetes.io/hostname`,
  `maxSkew: 1`, `whenUnsatisfiable: ScheduleAnyway`) so voters do not silently
  pile onto one node/zone. `ScheduleAnyway` is deliberate: `DoNotSchedule` on a
  two-AZ cluster would leave the second voter unschedulable and block scale-up.
  No `minDomains` is rendered (it needs Kubernetes ≥ 1.28 and would make
  single-node clusters unschedulable).
- **Bootstrap-Secret break-glass (ADR-072):** the admission policy guards
  `CREATE`, `UPDATE` **and `DELETE`** of the managed `<release>-raft-ca` Secret.
  Deleting it is what lets a forged re-create start a second cluster, so the
  `DELETE` rule was added; `supervisor.config.raft.secretCreateGuard.deleteBreakGlassUsers`
  lists the usernames (typically a break-glass admin) allowed to delete it, so a
  corrupted Secret can still be replaced without disabling the policy. Everyone
  else's delete is denied and audited.
- **Reaping (go-raft v1.1.2 behaviour change):** dead-server reaping is now
  desired-aware. Autopilot only reaps a server that is *committed*, absent from
  the live desired peer set, and older than
  `raft.autopilot.desired_peer_reap_after` (`0s` = `2 x
  termination_grace_period`, i.e. 120s at the 60s default). It refuses to act
  when the committed membership cannot be proven, and it skips rather than
  guesses. Operators watching removal behaviour should chart
  `dagger_kubernetes_raft_desired_reaper_threshold_seconds`,
  `..._desired_reaper_skipped_total{reason}`, `..._desired_reaper_removals_total`,
  `..._removal_catchup_sent_total`, `..._removal_target_not_caught_up_total`,
  `..._committed_configuration_available` and
  `..._committed_configuration_scan_errors_total`. Setting
  `raft.autopilot.cleanup_dead_servers: false` restores the pre-v1.1.2
  conservative behaviour for embedders that require it.
- **Secret ownership:** the upstream versioned `SecretBootstrapProvider` is the
  only Raft keyring Secret writer (post-commit STAGED / ACTIVE_DUAL / settled
  publication). The supervisor's 30s CA loop only synchronizes the separate
  Minting CA Secret and trust-bundle ConfigMap. There is no second writer and
  no downstream keyring-rotation gate: the library's exact
  `(term, applied_index, digest)` installation gate governs every phase.
  Importing an **external** legacy CA (`ImportGeneratedBootstrap`,
  `AdditionalTrustAnchorPEM`) stays a **runbook-only** operation this project
  never performs in code (ADR-071). The one in-code exception is the built-in
  `shared-ca` → `self-signed` transport migration, which builds a trust-only
  anchor from the *replicated* keyring CA it is already running (ADR-084).
- **Bootstrap-Secret admission guard:** the chart renders a
  `ValidatingAdmissionPolicy` + binding (`failurePolicy: Fail`, `Deny` + `Audit`)
  that restricts `CREATE`/`UPDATE` of the managed `<release>-raft-ca`
  bootstrap Secret to the supervisor ServiceAccount in the release namespace,
  requiring absent-or-exact Helm labels on `CREATE`. Only a missing Secret may
  start a cluster, so a forged create is a second cluster. The policy requires
  `admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy`; the chart fails
  to render without it, and every offline `helm template` passes
  `--api-versions` for it. `supervisor.config.raft.secretCreateGuard.enabled=false`
  is explicit and non-production only (it renders a `NOTES.txt` warning).
  **Residual risk:** the supervisor ServiceAccount keeps a namespace-wide
  Secret create grant because it must create per-org engine-token and per-run
  env Secrets; deleting, bypassing, or disabling the policy therefore reopens
  arbitrary Secret creation in the release namespace by that account.
- **Diagnostics:** `GET /api/v1/status` (authenticated) includes a `raft`
  snapshot with cluster/node ID, committed servers, desired replicas and
  generation, leader/indexes, keyring term/index/digest/active/presentation key
  IDs/phase/install error, per-key modes (`key_modes`, e.g.
  `["shared-ca+trust-only","self-signed"]` mid-migration), and
  drain/removed/tombstone state. It never exposes
  keys, sealed material, bootstrap tokens, or Secret contents.
- **No HPA:** the chart deliberately offers **no** supervisor autoscaling —
  the Raft voter count must equal the pod count exactly, and an HPA cannot
  honor that (scale-down disturbs quorum; scale-out would start independent
  one-voter clusters, i.e. split brain). The HPA concept was removed from the
  chart; scaling is a manual `supervisor.replicaCount` / `kubectl scale`
  change (see ADR-016 and ADR-065).
- **Lifecycle alerts:** alert on
  `dagger_kubernetes_raft_leader_present == 0` for 2m,
  `dagger_kubernetes_raft_ready == 0` for 5m,
  `dagger_kubernetes_raft_desired_current_voter_mismatch == 1` for 5m,
  `rate(dagger_kubernetes_raft_drain_timeouts_total[10m]) > 0`,
  `increase(dagger_kubernetes_raft_leadership_transfer_failures_total[30m]) > 0`
  (a shutdown exited with leadership still local: the next election is
  unplanned),
  `rate(dagger_kubernetes_raft_keyring_install_failures_total[10m]) > 0`,
  `max_over_time(dagger_kubernetes_raft_rotation_gate_blockers[5m]) > 0`
  (servers holding a keyring transition back),
  repeated `dagger_kubernetes_raft_bootstrap_attempts_total` growth while
  unstarted, `dagger_kubernetes_raft_committed_configuration_available == 0`
  for 5m (removal, drain and reaping all refuse to act without committed
  evidence), and
  `increase(dagger_kubernetes_raft_cluster_id_changes_total[5m]) > 0`
  as **critical** (a changed cluster ID means a replacement cluster, never a
  normal lifecycle event).
- **Data directory** `database.dir` holds `raft.db` (bolt log + stable store),
  `snapshots/`, `node-id`, and `tls/` (CA + leaf). Persist it on a per-pod PVC.
- The bootstrap-admin flow provisions a fresh admin when the user count is 0,
  so a fresh deployment is immediately usable.

The legacy flat-file token fallback and the `supervisor migrate-tokens`
subcommand remain (they import flat-file tokens, not SQLite data):

1. **Deploy new binary.** The Raft store starts fresh at `database.dir`; the
   bootstrap admin is created. Existing CI keeps working via the legacy
   fallback (runs as `legacy` admin identity — exactly today's full-access
   behavior).
2. **Import tokens.** `supervisor migrate-tokens --config config.app.yaml`
   imports each token line as user `legacy-N` (role `user`) with that exact
   token as its API token, member of an auto-created `legacy` group. Idempotent
   (skips tokens already present by hash). Reassign users/groups/projects in
   the UI afterwards.
3. **Cutover.** Remove/empty `auth.internal.tokens_file` in config. Legacy
   fallback disappears; only imported tokens, JWTs, and OAuth remain. Rotate
   the bootstrap admin password; set `auth.jwt.secret` explicitly.
4. **Configure attribution.** Admin creates real groups, assigns users, sets
   `auto_assign_pattern` per group, pre-creates projects as needed.

### Security notes

- Password endpoints (`/api/v1/auth/login`, `/api/v1/auth/password`) are
  protected by an in-memory per username+IP lockout: after 5 consecutive
  failures the key is locked for 30s, doubling per further failure up to
  15min. State resets on supervisor restart (single-node deployment).
- The security guardrails are provided by the shared
  `github.com/disaster37/go-secguard` library (see ADR-050): per-account
  exponential lockout, per-IP auth DoS rate limiting (`60/min` on
  `/api/v1/auth/*`), credential-stuffing IP bans (`403`), spoof-proof client
  IP extraction behind trusted proxies, and CSRF mutation-origin checks when
  `auth.cors.allowed_origins` is set. Admins can inspect and lift bans via
  `GET /api/v1/security/bans` and `DELETE /api/v1/security/bans/:ip`.
- `auth.jwt.secret`, when set explicitly, must be at least 32 bytes (HS256,
  RFC 7518); shorter values are rejected at startup. When empty, a 32-byte
  random secret is generated and persisted in the database on first boot.
- Secrets (`auth.jwt.secret`, `auth.oauth.client_secret`,
  `auth.bootstrap_admin.password`, `cache.s3.access_key`,
  `cache.s3.secret_key`) are **never rendered into the ConfigMap**.
  In the Helm chart they are mounted as K8s Secrets and injected via env vars
  (`DAGGER_KUBERNETES_AUTH_JWT_SECRET`,
  `DAGGER_KUBERNETES_AUTH_OAUTH_CLIENT_SECRET`,
  `DAGGER_KUBERNETES_AUTH_BOOTSTRAP_ADMIN_PASSWORD`); the S3 credentials are
  read from the chart-managed `engine-s3-auth` Secret (keys
  `accessKey`/`secretKey`) or directly from `minio.existingSecret` (keys
  `rootUser`/`rootPassword`), and injected as
  `DAGGER_KUBERNETES_CACHE_S3_ACCESS_KEY` / `..._SECRET_KEY` for the
  supervisor's own S3 client (image-cache mirrors use the same source). To
  manage secrets outside Helm (e.g. SealedSecrets/ExternalSecrets), point
  `auth.jwt.secretRef`, `auth.oauth.clientSecretRef`, or
  `auth.bootstrapAdmin.secretRef` at a pre-existing Secret (`{name, key}`);
  the referenced value takes precedence over the plaintext Helm value and the
  chart-managed Secret is not rendered. For S3, set `minio.existingSecret`;
  it likewise takes precedence over `minio.rootUser/rootPassword`. For non-Helm
  deploys, set those keys via environment variables or the config file directly.
- The Raft data directory (`raft.db`, `snapshots/`, `node-id`) holds password
  hashes, token hashes/ciphertexts, the JWT secret, and the token-encryption
  key. `raft.db` and `node-id` are created with `0600` permissions; the
  `snapshots/` directory is tightened to `0700` at startup. Persist the
  directory on a volume owned by the supervisor user.
- All responses carry `X-Content-Type-Options: nosniff`,
  `X-Frame-Options: DENY`, `Content-Security-Policy: frame-ancestors 'none'`
  (clickjacking), and `Referrer-Policy: no-referrer` (keeps the SSE
  `?token=` param out of Referer headers).
- `GET /healthz`, `GET /readyz`, `GET /startup` and `GET /metrics` on the
  control port are **unauthenticated by design** (CWE-306, SEC-012/013):
  kubelet probes and Prometheus scrape them without credentials, and they are
  intentionally excluded from auth middleware. They return no user data, but
  `/metrics` exposes deployment telemetry — enforce reachability at the
  network edge instead of with application auth: a Kubernetes NetworkPolicy,
  a firewall rule, or an Ingress that only forwards the probe paths to the
  kubelet-equivalent health checks and `/metrics` to the monitoring stack.
- Session JWTs are revoked server-side via `token_version` (ADR-045, see
  [Session revocation](#session-revocation-token_version-adr-045)): logout and
  password changes invalidate every outstanding JWT immediately — revocation
  no longer waits for the access TTL to expire.
- Trace backfill of group metadata after project reassignment is intentional
  (set-once).
- `?token=` query-param auth (D14) is limited to the SSE `/live` endpoint
  (EventSource cannot set headers).

### Session cookies

Browser (SPA) login delivers the access + refresh JWTs in **httpOnly cookies**
(`dagger_kubernetes_access` / `dagger_kubernetes_refresh`) instead of
`localStorage` (CWE-922: localStorage is readable by any XSS). Attributes:
`HttpOnly=true`, `SameSite=Lax` (blocks cross-site POST/PUT/DELETE — the API is
RESTful so no CSRF token is needed — while allowing the OAuth callback GET
redirect), `Path=/`, `Secure` when the request is TLS or `auth.cookie.secure`
is set (for TLS-terminating ingresses). `Max-Age` follows the JWT TTLs
(`auth.jwt.access_ttl` / `auth.jwt.refresh_ttl`).

- `POST /api/v1/auth/login` sets both cookies and returns **only** the user
  object (no tokens in the response body).
- `POST /api/v1/auth/refresh` reads the refresh cookie (falling back to the
  JSON body), rotates both cookies, and returns `204 No Content`.
- `POST /api/v1/auth/logout` clears both cookies (`Max-Age=0`).
- Bearer auth (`Authorization: Bearer dct_…` / legacy tokens / JWTs) is
  **unchanged and additive** — CI keeps working. The header is still tried
  first, then the cookie, then `?token=` (SSE only).
- CORS (`auth.cors.allowed_origins`) is opt-in for split-UI deployments; empty
  means same-origin only. An allowed `Origin` is echoed with
  `Access-Control-Allow-Credentials: true` + `Vary: Origin` (never `*` with
  credentials).

Existing localStorage sessions are invalidated by the cutover — users re-login
once after upgrading.

---

## Service accounts & run credentials

Every credential this platform issues is a least-privilege principal. Two
org-wide credential classes were **removed** in this release: `dag_<org>_` org
tokens (issuance, parsing, revocation routes, Connect reveal, dispatch use,
telemetry provisioning) and the CI OIDC exchange (`POST /v1/oidc`). CI and
telemetry integrations now authenticate as **service accounts** holding an
ordinary `dct_` API token, and the supervisor itself mints short-lived
**per-run credentials** for the runs it dispatches.

Nothing distributes a credential automatically: a token leaves the API exactly
once, to the caller that created it. `dge_` engine tokens exist only inside
trusted engine pods and are never revealed by any API route or runbook.

### CI service account runbook

1. **Create the account** (admin only, `POST /api/v1/users`):

   ```bash
   curl -fsS -X POST "https://<control>/api/v1/users" \
     -H "Authorization: Bearer <admin-token>" -H 'Content-Type: application/json' \
     -d '{"username":"ci-acme-web","password":"<random>","role":"user",
          "account_type":"service","service_scope":"ci","assigned_org_id":"acme"}'
   ```

   Validation is strict and denies by default: a service account must use
   `role: user`, must carry an existing `assigned_org_id`, must not be linked to
   an OAuth identity, and a `telemetry` scope additionally requires a non-empty
   `service_repos` list. A human account may not carry a scope, repos or an
   assigned org. `account_type` is immutable once created (create a new account
   instead of converting).
2. **Make it a member of the assigned org** (org admin,
   `PUT /api/v1/orgs/acme/members` with
   `{"username":"ci-acme-web","role":"member"}`). Any other org is rejected with
   `400`. Membership is re-checked on **every** request, so removing it disables
   the credential immediately (`401`).
3. **Mint the token once**: `POST /api/v1/auth/login` with the account
   credentials, then `POST /api/v1/tokens/me` with the returned access token.
   The plaintext `dct_…` is returned exactly once — store it as the CI secret
   `DAGGER_CLOUD_TOKEN`. The platform keeps only its hash.
4. **Rotate / revoke**: `PUT /api/v1/tokens/me/regenerate` (authenticated with
   the current `dct_`) or `DELETE /api/v1/tokens/me`; an admin can inspect
   metadata with `GET /api/v1/users/:id/token` and revoke with
   `DELETE /api/v1/users/:id/token`. Update the CI secret by hand afterwards.
5. **Capabilities** (deny-default route allowlist): the reviewed CLI download
   routes (`/api/v1/cli/versions/latest`, `/api/v1/cli/:version`,
   `/api/v1/cli/ci-wrapper/latest`) and read-only GraphQL (`POST /query` under
   the policy below) inside the assigned organization, plus the six token-lifecycle
   self routes. Everything else is `403`: no approvals, no reruns, no deletes,
   no GraphQL mutations, no admin or org management, no other organization, no
   OTLP ingest. A service-account *JWT session* is restricted to the six
   token-lifecycle routes — every data route requires the account's `dct_`.

### Telemetry service account runbook

1. Create the account as above with
   `"service_scope":"telemetry","service_repos":["owner/repo"]` (one account per
   repository, or an explicit list).
2. Make it a member of the assigned org (step 2 above; same validation).
3. Mint the `dct_` token (step 3 above) and place it **manually** as the forge
   repository secret `DAGGER_TELEMETRY_TOKEN`. No automated path exists: the
   telemetry provisioning route described in
   [Git webhook CI use cases](#git-webhook-ci-use-cases-issue-91) writes only the
   non-secret variables `DAGGER_KUBERNETES_URL` / `DAGGER_KUBERNETES_ORG` and
   never calls the forge secrets API.
4. Rotate/revoke with the same self-service and admin routes; update the forge
   secret by hand.
5. **Capabilities**: OTLP ingest only —
   `POST /v1/traces`, `/v1/logs`, `/v1/metrics` — bound to the account's
   organization and `service_repos`. Traces and logs are checked per batch
   (`CIRepo`/`GitRemote` must match), metrics are checked through the
   `X-Dagger-Repo` header; a mismatch or a missing header is `403`. Ingest is
   rate-limited per account and repository
   (`server.otel_ingest_per_account_rpm`, default `120`, `429` on exceed) on top
   of the existing body-size and memory limits. Telemetry ingest writes **no**
   cache events and creates **no** check attribution: the OTLP cache-write and
   attribution paths are skipped for this credential class. `/query`,
   `GET /v1/engine`, `POST /v1/engines`, artifacts, callbacks, approvals and
   provisioning are denied.

The generated workflow snippet exports OTLP only — the CLI stays local, and the
remote-CI `dagger call` cloud flow is no longer offered to telemetry-mode
repositories (see [functional restrictions](#functional-restrictions-in-this-release)):

```yaml
env:
  OTEL_EXPORTER_OTLP_ENDPOINT: ${{ vars.DAGGER_KUBERNETES_URL }}
  OTEL_EXPORTER_OTLP_HEADERS: "Authorization=Bearer ${{ secrets.DAGGER_TELEMETRY_TOKEN }},X-Dagger-Repo=${{ github.repository }}"
  OTEL_EXPORTER_OTLP_PROTOCOL: http/protobuf
```

### GraphQL (`/query`) policy for machine credentials

Human JWT sessions and personal `dct_` tokens are unchanged: their existing
resolver-side org checks stay authoritative. Every **machine** credential passes
a gate that parses the request document and decides on the **operation type plus
every root field selection** — never on the operation name. (`GetOrgCLINotice` is
an operation *name*; its root selection is `org`, and `org` is what the gate
evaluates.)

- Allowed read-only root fields: `user`, `org` (including `cliNotice`), `trace`,
  `traces`, `checks`, `moduleChecks`, `billingUsage`.
- Refused: any mutation or subscription (`createQuickstartOrg`, `rerunChecks`,
  `rerunLoad`, `updateOrgRepoSettings`, …), every org-wide integration field
  (`sources`, `sourceRepositories`, `githubConnection`, `repoSettings`,
  `getRepos`, `entireInstallation*`, `gitlab*`), an unparsable document, an
  unknown operation name or an unknown fragment. Fail closed, `403`.
- A **fork run credential** is additionally scoped resolver-side to its own run
  and repository: `checks`/`moduleChecks` return only its own run, and trace
  reads are limited to its own repository.
- A **ci service account** is scoped to its assigned organization; a
  **telemetry** service account never reaches `/query` (route allowlist).

### Credential capability matrix

| Credential / environment | Org data read | GraphQL other runs/repos | Trusted cache | Other-fork cache | Approve runs | Provision outside own scope |
|---|---|---|---|---|---|---|
| Human JWT / `dct_` | Yes (own orgs, resolver-checked) | Yes (own orgs) | Yes (own org ns) | n/a | Humans per role; machine creds never | Admins only, per role |
| CI service account | Assigned org only (pinned + membership re-checked) | Read-allowlist only, assigned org | No | No | No | No |
| Telemetry service account | No (ingest-only) | Denied `/query` | **No** (no cache ingest) | No | No | No (`/v1/engines` 403) |
| Engine `dge_` (trusted pod) | No GraphQL | Denied `/query` | Yes (org ns — trusted) | No | No | No (`/v1/engines` denied) |
| Run credential — trusted | Own run/repo callbacks | Read-allowlist only | Yes (org ns — trusted run) | No | No | Own scope only |
| Run credential — fork | Own run only | Own-run/own-repo, resolver-enforced | **No** (`GET /v1/engine` denied; ALL OTLP routes denied) | **No** (cache disabled, credential-free pods) | No | Fork fleet only, own scope |
| Fork engine pod | **No credential present** | **No credential present** | **No** (no remote cache configured) | **No** | No | No |

Per-run credentials are not long-lived: the server keeps only the SHA-256 hash in
the replicated store, the plaintext exists solely in the run's own job Secret
(`DAGGER_RUN_TOKEN`, also used as the cloud bearer), it auto-expires, and the
entry is deleted when the run reaches a terminal state. Fork-run credentials deny
`GET /v1/engine` and **every** OTLP route (`/v1/traces`, `/v1/logs`,
`/v1/metrics`) in `resolveIdentity`, before any handler runs — a denied fork
request therefore has zero collector, live-stream, remote-cache, trace
attribution or check attribution effect.

### Token rotation

| Credential | Rotation | Revocation |
|---|---|---|
| Service account `dct_` | `PUT /api/v1/tokens/me/regenerate` with the current token | `DELETE /api/v1/tokens/me` or admin `DELETE /api/v1/users/:id/token` |
| Per-run credential | none needed (auto-expires, `timeout + 15m`) | deleted at terminal state; sweeper removes leftovers |
| Engine `dge_` | `RevokeEngineToken` + `EnsureEngineToken`; pods pick it up at next provision | same |
| Forge clone token | rotate at the forge provider; trusted runs read it at next dispatch | n/a (never present in fork pods) |
| Human `dct_` / JWT | `PUT /api/v1/tokens/me`, re-login | `token_version` bump (ADR-045) |

`dge_` requires no external secret rotation: it exists only inside trusted engine
pods.

### Migration and rollback warnings

- **Revoke `dag_` tokens BEFORE upgrading**, with the **old** binary, for every
  org (`DELETE /api/v1/orgs/:org/token`). That route no longer exists after the
  upgrade; an unrevoked `dag_` bearer then fails closed (`401`) because no parse
  branch remains.
- **Do not restore `dag_` tokens on rollback.** Rolling back to a pre-release
  binary re-enables the org-token routes, the OIDC exchange and the Connect org
  reveal. If a rollback is unavoidable, re-revoke every org token immediately
  afterwards, treat the window as an incident, and rotate the forge clone token
  and any secret the old token could reach.
- **Telemetry migration**: repositories provisioned before this release hold a
  `DAGGER_KUBERNETES_TOKEN` Actions secret containing an old `dag_` org token.
  Run `DELETE /api/v1/orgs/:org/github/repos/:owner/:repo/telemetry/provision`
  (it deletes the legacy secret and the variables) or delete the secret at the
  forge, then create telemetry service accounts as above. No automated flow ever
  places a credential again.
- **Raft kinds**: the delivery-dedup and per-run credential kinds were
  renumbered (57-62 in the legacy security format → 59-64) when the image-cache
  GC kinds 57/58 were reintegrated; the FSM carries a payload-shape
  compatibility shim (`applyLegacySecurityCommand` in
  `internal/repository/fsm.go`) so log entries written in the legacy format
  replay with their original semantics, legacy image-cache entries decode
  unchanged, and old binary snapshots restore fine.

### Functional restrictions in this release

- **Private forks fail fast**: a fork's public head repository is cloned
  unauthenticated; a private fork cannot be cloned and the run fails instead of
  receiving a credential.
- **Fork remote cache and all fork OTLP ingest are disabled**: untrusted trace
  IDs and repository attributes cannot be bound to the fork's own run.
  **Expect to lose fork-run telemetry, including engine-originated telemetry.**
- **OIDC exchange and `dag_` org tokens are gone**: CI moves to ci service
  accounts (above).
- **Fork pipelines never start automatically**: they require a verified PR
  comment tag (see [Git webhook CI use cases](#git-webhook-ci-use-cases-issue-91)).
- **Automatic telemetry token provisioning is gone**: admins place the token
  manually; the remote-CI full-CLI flow is not offered for telemetry-mode repos.
- **`/metrics` requires authentication by default**, and the internal control
  listener requires mTLS with no optional mode.
- **Trusted non-fork runs are unchanged**: org-namespace cache, trusted fleets,
  org clone token.

---

## TLS & client certificates

The data plane is mTLS-only. The Supervisor:

1. Holds a **server cert** — where it comes from depends on
   `supervisor.dataplane.tls.provider` (see below). The Helm chart auto-switches
   this value when you enable `dataCert.enabled` (→ `"cert-manager"`) or set a
   data TLS secret — `dataIngress.tls.secretName` or `gateway.data.tls.secretName`
   with Gateway API exposition (→ `"external"`) — and auto-wires the cert/key
   paths to the mounted secret.
2. Holds a **minting CA** in `ca.minting_ca_secret`; it signs short-lived
    (`ca.client_cert_ttl`) client certs at lease grant. The minting CA is
    **auto-bootstrapped on first boot** for every provider: ordinal 0 of the
    supervisor StatefulSet generates a goca CA and writes it to the
    `<release>-minting-ca` Secret; the other pods poll the Secret before
    issuing anything. The `supervisor.dataplane.tls.ca_path` files are kept as
    a local cache. The Secret contains the CA **private key** (any pod may mint
    client certs) and must be RBAC-restricted to the supervisor ServiceAccount —
    the chart already does this. The leader additionally publishes the
    **public** trust bundle (certificates only) into the
    `<release>-minting-ca-bundle` ConfigMap (`ca.minting_ca_configmap`, key
    `ca.crt`) for Gateway API `BackendTLSPolicy`, tracking the phased rotation.
3. Pins each minted cert's lease to a specific engine pod via the L4 proxy.

The **Raft transport** is likewise mTLS (chart default) with its own
auto-bootstrapped internal CA (`<release>-raft-ca`) — see
[Storage (Raft)](#storage-raft--multi-user-migration).

**Zero-downtime renewal (ADR-050).** When `ca.keyring_rotation_enabled` is
true (default), the leader rotates the minting CA every `ca.rotation_period`
using a phased dual-trust scheme: it stages a new CA alongside the old one,
waits for every follower to apply it, then switches the active signer while
keeping the old CA trusted for `max(2 * ca.client_cert_ttl, 1h)` so in-flight
Dagger CLIs holding a `2h` client cert are never rejected. The Raft transport
rotates its own CA/leaf the same way (`raft.tls.keyring_rotation_enabled`). In
`cert-manager`/`external` mode the mounted server cert is hot-reloaded from
disk every `supervisor.dataplane.tls.reload_poll_interval` (default `5s`).

### TLS providers

| `supervisor.dataplane.tls.provider` | Server certificate source | Minting CA | Notes |
|---|---|---|---|
| `embedded` (default) | Self-signed, issued by the auto-generated minting CA | auto-bootstrapped | Zero config. Server cert SANs cover the data host, cache vhost, and pod names automatically. The Helm chart auto-switches to `"cert-manager"` when `dataCert.enabled` is set, or to `"external"` when a data TLS secret (`dataIngress.tls.secretName` / `gateway.data.tls.secretName`) is set — you do not need to set this manually in those cases. |
| `cert-manager` | cert-manager `Certificate` (e.g. Let's Encrypt) | auto-bootstrapped | Publicly trusted server cert; the minting CA is still internal. Set `dataCert.enabled: true` (the chart auto-wires paths). |
| `external` | Operator-managed PEM files (`supervisor.dataplane.tls.certPath`/`keyPath`) or `<fullname>-tls` Secret | auto-bootstrapped | Bring your own keypair (e.g. from an external PKI). When `dataIngress.tls.secretName` / `gateway.data.tls.secretName` is set, the chart auto-switches to `"external"` and auto-wires paths to the mounted secret. |

**Zero certificate generation:** with `embedded` (the default) or
`cert-manager`, you never run `openssl` by hand — the minting CA, the Raft CA,
and the server cert (embedded) are all generated automatically. To bring an
existing minting CA (e.g. migrating a prior deployment), set
`supervisor.dataplane.tls.caCrt`/`caKey` in the chart values; the supervisor
reuses it instead of generating a new one.

### cert-manager with Gateway API exposition

When the platform is exposed through the Gateway API
([ADR-060](design/ADR-060-gateway-api-exposition.md)), cert-manager issues the
Gateway listener certificates through its gateway-shim:

1. Install the Gateway API CRDs **before** cert-manager, with Gateway support
   enabled — `config.enableGatewayAPI: true` on cert-manager v1.15–1.20,
   `config.gatewayAPI.enabled: true` on v1.21+.
2. Point the ClusterIssuer's HTTP-01 solver at the Gateway (the `http` listener
   has no `hostname`, so its challenge `HTTPRoute` covers every host, including
   the data host):

   ```yaml
   solvers:
     - http01:
         gatewayHTTPRoute:
           parentRefs:
             - name: <release>
               namespace: <namespace>
               sectionName: http
   ```

3. Set `gateway.annotations: {cert-manager.io/cluster-issuer: <issuer>}` — the
   shim creates the `Certificate`s for the HTTPS `Terminate` listeners
   (control / mirror / Dex). `dataCert.enabled: true` keeps issuing the
   data-host `Certificate` from the existing template (its `dnsNames[0]` follows
   `gateway.data.host` when gateway + data are enabled).

The ACME challenge route uses an `Exact` path match on the `http` listener, so
it takes precedence over the `PathPrefix: /` HTTP→HTTPS redirect route.

The control `BackendTLSPolicy` verifies the supervisor's HTTPS `:8080` listener
against the Core `ConfigMap` `<release>-minting-ca-bundle` (key `ca.crt`), which
the leader supervisor keeps in sync with the full public minting CA trust bundle
— including the dual-trust bundle during phased rotation — so no operator action
is needed. For a **private mirror CA**, provide a `ConfigMap` (key `ca.crt`) in
the release namespace (naming it equal to `imageCache.tls.caSecretName` works
with no extra overrides), or set
`gateway.registryMirror.backendTLS.caCertificateRef.name` explicitly. NGF
`2.9.1` rejects `Opaque` Secret `caCertificateRefs`; a `kubernetes.io/tls`
Secret additionally needs valid `tls.crt` + `tls.key` *and* `ca.crt`.

### Troubleshooting data-plane TLS failures

When Dagger clients hang in "connecting to engine" with no visible error, check
the supervisor startup log for the line `data plane TLS server certificate` — it
shows exactly which cert is being served (subject, issuer, SANs, expiry, SHA-256
fingerprint). If the client rejects the cert, the supervisor logs a WARN at
handshake failure time with a stable `reason` field:

- **`client_rejected_server_certificate`** — the client does not trust the
  server certificate it received. This usually means the embedded self-signed
  cert is in use but the client verifies against its system trust pool. Fix:
  serve a publicly trusted cert via `dataCert.enabled` (cert-manager) or
  `dataIngress.tls.secretName` (custom secret).
- **`client_rejected_server_certificate_unknown_ca`** — same as above, but the
  client explicitly reported "unknown certificate authority" (our CA is not in
  its trust pool). Fix: serve a cert signed by a public CA.
- **`client_certificate_required`** — the client did not present an mTLS
  client certificate. Fix: ensure the Dagger CLI has a valid lease cert.
- **`remote_handshake_failure`** — the remote side aborted the TLS handshake.
- **`no_alpn_agreement`** — no ALPN protocol was agreed upon.
- **`remote_tls_alert`** — a generic remote TLS alert.
- **`no_client_certificate`** — the client did not provide any certificate at
  all during mTLS negotiation.
- **`client_certificate_unknown_authority`** — the supervisor rejected the
  client's mTLS certificate because it was signed by a different CA (e.g. a
  lease cert minted on another pod that had a distinct minting CA due to missing
  `ca.minting_ca_secret`). Fix: ensure multi-node deployments share the minting
  CA via `ca.minting_ca_secret`.
- **`client_certificate_not_valid`** — the client certificate has expired or is
  not yet valid.
- **`client_certificate_authentication_failed`** — the client certificate
  authentication failed for another reason.
- **`handshake_error`** — a generic/unclassified TLS error.

The Prometheus metric `dagger_kubernetes_data_handshake_failures_total` (label
`reason`) provides the same classification for monitoring/alerting.

### cert-manager (public server certificate)

Install [cert-manager](https://cert-manager.io) and a `ClusterIssuer`, then
point the chart at it. The minting CA is still auto-bootstrapped — it signs
engine client certs and never needs a public issuer.

```bash
# 1. Create a ClusterIssuer once (cluster-wide)
cat <<'EOF' | kubectl apply -f -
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

The chart renders a cert-manager `Certificate` (`dataCert.enabled: true` +
`dataCert.issuerName`/`issuerKind`) and auto-wires
`supervisor.dataplane.tls.certPath`/`keyPath` to the mounted Secret
(`/etc/dagger-kubernetes/data-tls/tls.crt` + `.key`). The `dataIngress` (nginx
`ssl-passthrough`) forwards the raw mTLS handshake to the supervisor, which
serves the cert-manager certificate.

**Passthrough mode (`dataIngress.passthroughVia`).** The data-plane passthrough
resource depends on the ingress controller:

- `annotation` (default) — community `kubernetes/ingress-nginx` (EOL): the chart
  renders an `Ingress` with `nginx.ingress.kubernetes.io/ssl-passthrough:
  "true"`. cert-manager annotations placed in `dataIngress.annotations` (e.g.
  `cert-manager.io/cluster-issuer`) work because an Ingress exists for the data
  host.
- `transportServer` — F5 NGINX Ingress Controller: the chart renders a
  `TransportServer` (`k8s.nginx.org/v1`) instead of an `Ingress`, and the
  controller must run with `enableTLSPassthrough=true`. Because **no Ingress
  exists for the data host**, `dataIngress.annotations` cert-manager annotations
  are inert; operators must set `dataCert.enabled: true` (with
  `dataIngress.tls.secretName` empty) so cert-manager still issues and renews the
  data-plane certificate. The `TransportServer` claims the host globally, so no
  other `Ingress`/`VirtualServer` may use it; if an HTTP-01 solver Ingress is
  rejected for that reason, switch the `ClusterIssuer` to a DNS-01 solver.

`dataIngress.sessionTimeout` (default `24h`) sets the F5 `TransportServer`
`sessionParameters.timeout` — the idle timeout between successive read/write
operations on the passthrough stream. The controller default is 10m, which cuts
long-lived idle connections (e.g. a Dagger CLI control connection while a CI
pipeline runs); raise it for long engine sessions.

> **Two alternative flows:** Use **either** `dataCert.enabled` (chart-rendered
> cert-manager `Certificate`) **or** `dataIngress.tls.secretName` (operator-
> managed secret) — not both. When both are set, `dataIngress.tls.secretName`
> takes mount precedence and the cert-manager Certificate is unused.

> The certificate must include the **cache vhost** (`cache.<public_url host>`,
> or the `supervisor.config.cache.publicHost` override) as a SAN alongside the
> data host, because the cache proxy shares the control-plane TLS listener.
> Add both to the `Certificate` `dnsNames` (the chart's `dataCert` template
> only adds `dataIngress.host`; include the cache host via a custom
> `Certificate`).

For local dev (Docker compose) mTLS is relaxed; in Kubernetes the minting CA
and Raft CA are auto-bootstrapped, and the server cert is either auto-issued
(`embedded`) or cert-manager-managed — no manual certificate provisioning is
required.

---

### Internal-listener mTLS cutover (maintenance window)

The pod-to-pod internal control listener (`server.internal_control_addr`, port
8082) now uses `tls.RequireAndVerifyClientCert` with the minting CA as the client
CA on **both** listener paths — the static config and the dynamically rotated
provider (`GetConfigForClient`). There is **no optional mode and no
`internal_control_client_cert_mode` key**: this release deletes the toggle, the
`optional` mode, the soak and the follow-up-removal step. The follower→leader
forward hop presents a minting-CA leaf (`clientLeaf` in the rotator state), so the
hop keeps working pod-to-pod; a cert-less dialer is rejected.

**Availability impact, stated plainly:** a new required-mode leader rejects
cert-less handshakes from old followers, and an old leader enforces nothing.
There is no rolling-compatible mixed state — a mixed old/new cluster breaks the
follower→leader forward hop (leader-pinned routes return `502`) while providing no
enforcement.

Cutover procedure:

1. Pick a maintenance window; drain or announce the ingress for the duration.
2. Perform a **coordinated full restart of every supervisor pod** on the new
   release simultaneously (scale the StatefulSet to zero and back, or an
   equivalent stop-the-world rollout). Do not roll one pod at a time.
3. During the window the control plane is **unavailable**: control-plane writes
   and leader-pinned routes fail, data-plane mTLS tunnels re-establish after the
   pods return, and in-flight runs may fail and need a rerun.
4. Post-cutover checks: a handshake without a client certificate is rejected; a
   forward hop issued by a follower is accepted by the leader; a minting-CA leaf
   from another CA is rejected; rotation swaps the client leaf without a restart.

A fresh installation needs no cutover — every pod is already on the new release.
The chart's default-deny `NetworkPolicy` is part of the same change and is
always rendered for the supervisor (there is no optional mode). Ingress: raft
`8081`, internal control `8082` and relay `8444` only from supervisor pods;
control `8080` from same-namespace pods (kubelet probes included) or
`networkPolicy.controlFrom` for an external ingress controller; data `8443` from
any source unless narrowed via `networkPolicy.dataFrom`. Egress: supervisor
peers, same-namespace destinations, DNS (UDP/TCP 53), the **Kubernetes API**
(see below), and TCP `443` to `networkPolicy.egressCIDRs`. The policy can break
flows that relied on flat networking — most commonly an external ingress
controller reaching the control port — so configure `controlFrom` (and
`dataFrom`/`egressCIDRs`) to match your cluster; extend the allowlists rather
than expecting a disable key. When the ingress controller is Traefik
(`ingress.controller: "traefik"`, `dataIngress.passthroughVia:
"ingressRouteTCP"`, or `imageCache.registryIngress.controller: "traefik"`),
add the Traefik controller's namespace/pod selector to these lists if you
narrow them — the defaults (same-namespace pods + `0.0.0.0/0` for control,
`0.0.0.0/0` for data) already admit a Traefik controller in any namespace.
Traefik mode also verifies the control-plane backend certificate against the
minting-CA bundle by default (rendered `ServersTransport`);
`ingress.traefik.serversTransport.insecureSkipVerify: true` disables that
verification and is surfaced as a NOTES.txt warning — prefer the default
trust. See [ADR-081](design/ADR-081-traefik-ingress-support.md).

### Kubernetes API egress on post-DNAT CNIs

Some CNIs — kube-router among them — evaluate egress **after DNAT**. The
supervisor reaches the kube-API through the cluster Service VIP
(`<serviceCIDR>.1:443`); after DNAT the connection presents as
`<node-or-endpoint-IP>:6443`, so an allowlist naming only TCP 443 rejects every
**new** API connection. Long-lived established connections mask the defect for
hours after a rollout; when they age out, the supervisor cannot bootstrap and
CrashLoops. The chart therefore renders a dedicated kube-API egress rule with
**both** ports:

- `networkPolicy.apiServer.servicePort` (default `443`) — the API Service VIP
  port;
- `networkPolicy.apiServer.nodePort` (default `6443`) — the post-DNAT API
  endpoint port;
- `networkPolicy.apiServer.cidrs` (default `0.0.0.0/0`) — destination CIDRs.
  The service CIDR and node CIDR are cluster-specific and cannot be hardcoded;
  narrow them on a real cluster. An empty list **fails the render** instead of
  silently dropping API egress.

Only the kube-API needs this treatment: other in-cluster destinations (DNS,
collector, registry mirrors, storage) resolve through Service VIPs whose
post-DNAT destination is a pod IP that still matches the namespace/pod-selector
rules, and external destinations (forge, registries, OIDC) are not DNATed.

**Upgrading a cluster that applied an interim workaround:** service was restored
by adding `networkPolicy.extraEgress` (TCP 6443 to the node CIDR) out of
band. When this chart is in place, remove that `extraEgress` entry and set
`networkPolicy.apiServer.cidrs` (to the service + node CIDRs, or keep the
default) **in the same `helm upgrade`**: the NetworkPolicy object is replaced
atomically, so there is no window without API egress and no duplicate 6443
rule afterwards.

**Chart-only upgrades without a pod restart:** two mechanisms keep a
chart-only upgrade from rolling healthy supervisor pods. First, the generated
`<fullname>-metrics-token` is reused from the live Secret across upgrades
(`helm lookup`), so the token does not rotate. Second, the supervisor's
`checksum/secret` annotation hashes the canonical **data** of the Secrets the
chart renders (`dagger-kubernetes.secretChecksum`), not the raw template
output of `secret.yaml` — so template whitespace can never change it. The
metrics token is deliberately excluded from that digest because `/metrics`
re-reads the token file on every request: rotating the token needs no pod
restart, while real changes to any other rendered Secret (admin password,
JWT, OAuth, S3, registry credentials, CA/TLS material) still roll the pods.

**One-time exception for the first upgrade to this chart revision:** the
previously deployed `checksum/secret` value was computed from the raw include
output with a per-render `randAlphaNum` token, so it is not reproducible by any
render — even a no-op upgrade changes the annotation once. The first `helm
upgrade` to this revision therefore performs **one** rolling restart of the
supervisor StatefulSet (the same restart every application upgrade performs);
every later chart-only upgrade is restart-free. `helm upgrade --dry-run=server`
against the live cluster is the authoritative pre-flight for the token-reuse
path, because `helm template` performs no lookup.

---

## Metrics endpoint authentication

`/metrics` requires a bearer token by default
(`server.metrics_require_auth: true`; set it to `false` only for a deliberate
dev/test opt-out). The token is read from
`server.metrics_auth_token_file` **on every request**, so rotation needs no
restart, and it is compared in constant time. If the file is missing, unreadable
or empty while auth is required, **startup fails** with a configuration error;
if the file disappears at runtime the endpoint answers `503` per request (with
a warning log) instead of exposing metrics.

- **Public listener**: `Authorization: Bearer <token>` → `200`; anything else →
  `401`. A user or machine `dct_`/JWT bearer does **not** unlock `/metrics`.
- **Internal listener bypass**: a request that arrives on the mTLS-enforced
  internal listener is allowed without the token (the listener itself is
  client-certificate authenticated from this release).
- **Helm**: the chart creates a `<release>-metrics-token` Secret and mounts it
  into the supervisor, wiring `server.metrics_auth_token_file`. Set
  `supervisor.config.server.metricsAuthTokenSecret.name` (and `.key`, default
  `token`) to manage the Secret yourself — the chart then neither generates nor
  renders a plaintext token. The `ServiceMonitor` authenticates with
  `authorization.credentialsFile`, which is a path **inside the Prometheus pod**:
  mount the same Secret into Prometheus (for example
  `prometheus.prometheusSpec.secrets: [<secret>]`) so it appears under
  `/etc/prometheus/secrets/<secret>/<key>`. Scraping the internal listener is not
  an option — it requires a client certificate that Prometheus cannot present.
- `/metrics` still exposes deployment telemetry only (no user data); keep it off
  the public internet at the network edge as well.

The former raw VictoriaMetrics proxy (`GET /api/v1/metrics`) is **removed** —
the route returns `404`. Use the trace-scoped engine metrics endpoint
(`GET /api/v1/traces/:id/metrics`), which builds PromQL server-side under the
trace-visibility rules (ADR-037 consultation note).

---

## Telemetry stack

The telemetry stack is integrated as Helm subchart dependencies and powers
the pipeline UI and Grafana dashboards. Each component is toggleable:

### OpenTelemetry Collector
Receives OTLP/HTTP telemetry from the Dagger CLI and the Supervisor on port
4318. Fans out traces to Tempo, logs to Loki, and metrics to VictoriaMetrics.

### Grafana Tempo
Distributed tracing backend. Stores OTLP traces. Exposes the HTTP query API
on port 3100. The Helm chart defaults to local filesystem storage with
persistent volumes. **Retention**: the supervisor's history purge does not
delete spans; set `tempo.retention` (Helm `tempo.tempo.retention`) to match or
exceed `history.gc.max_age` so spans age out alongside the supervisor-side
purge of trace metadata, logs, and metrics.
**Per-trace size**: Tempo refuses, skips, or partially drops a trace larger
than `max_bytes_per_trace` (5 MB by default), which can truncate a very large
Dagger run and lose its root finish record. The chart raises the bound to
32 MB (`tempo.tempo.overrides.defaults.global.max_bytes_per_trace`) as a
memory-protection limit, not a size target; raise it if your pipelines
legitimately exceed it, and watch Tempo's memory and volume. See
[ADR-070](design/ADR-070-tempo-trace-size-and-duration-policy.md).
**Large-trace queries**: the trace-by-ID response of a large run can exceed
Tempo's 16 MiB gRPC message default, which makes the query-frontend answer
`response larger than the max` (HTTP 500) and the pipeline view render no
steps. The chart raises the server and querier frontend-worker gRPC message
limits to 64 MiB (`tempo.tempo.server.grpc_server_max_recv_msg_size` /
`grpc_server_max_send_msg_size`,
`tempo.tempo.querier.frontend_worker.grpc_client_config.max_recv_msg_size` /
`max_send_msg_size`) and the Tempo memory limit to 4 Gi
(`tempo.tempo.resources.limits.memory`) — assembling one ~18 MB response
spiked the heap past 2.7 GB. Keep the four message limits consistent with
each other and sized above the JSON expansion of `max_bytes_per_trace`, and
scale the memory limit with it. When the trace backend is unreachable the
supervisor answers 502/504 (never a blanket 404), `GET /api/v1/traces/:id/logs`
still renders from `trace_meta` + Loki, and the pipeline view shows a warning
banner instead of "No steps yet".

### Grafana Loki
Log aggregation backend. Stores OTLP logs. Exposes the Loki HTTP API on port
3100. Deployed in SingleBinary mode (sufficient for up to ~20 GB/day). For
production, switch to `SimpleScalable` with S3/GCS object storage.
**Deletion**: enabled by default — the chart runs the Loki compactor with
`limits_config.deletion_mode: filter-and-delete`, `retention_enabled: true`,
and a `delete_request_store` (filesystem by default). For object-storage
deployments, set `delete_request_store` to the S3/GCS bucket used for delete
requests.
**Log ingest size ladder**: a chatty run bursts thousands of small log records
into one collector batch; the large-batch incident lost 3 581 records because Loki's
4 MiB default gRPC recv limit rejected a 5 127 162-byte batch until the
collector's retry budget expired. The chart ships one ladder where the 64 MiB
gRPC limit is the single real ceiling: collector batch cap 512 items (pushes
≤ ~32 MiB), `loki.loki.server.grpc_server_max_recv_msg_size: 64 MiB`,
`loki.limits_config.ingestion_rate_mb`/`ingestion_burst_size_mb: 16/64`,
`per_stream_rate_limit`/`_burst: 16MB/64MB` (a token bucket can never bank
more than its burst, so a push above the burst is 429-rejected forever — the
same drop, one threshold up), and `max_line_size: 64 MiB` (the 256KB default
fails the whole push on one long line). Nothing allocates: the limits bound
transient push buffers (~5 MB observed) inside the unchanged 2Gi Loki limit.
After deploying the ladder, run both canary shapes from
`tests/canary/loki_ingest_canary_test.go` (runbook in the chart README). A
single record above ~4 MiB is preserved but cannot be returned by one bounded
query — the read path keeps its limits by design (ADR-069/074). See
[ADR-074](design/ADR-074-telemetry-filtering-and-bounded-read-path.md).

### VictoriaMetrics
PromQL-compatible metrics backend. Stores OTLP metrics via the Prometheus
remote write protocol. Exposes the HTTP API on port 8428. Single-server
deployment with persistent volumes. The chart raises
`-maxLabelsPerTimeseries` to `300`
(`victoria.server.extraArgs.maxLabelsPerTimeseries`) because the subchart's
`kubernetes-nodes-cadvisor` job maps all node labels onto each series
(≈120/series); VictoriaMetrics' default of 40 drops every cAdvisor series with
`reason="too_many_labels"`, which empties the engine metrics cards. Admitting
those high-cardinality series also raises VictoriaMetrics' idle memory to
≈0.9 GiB, so the chart sets `victoria.server.resources.limits.memory` to `4Gi`
(a 1Gi limit leaves no query headroom and OOMKills PromQL requests).
**Deletion**:
the history purge calls
`POST /api/v1/admin/tsdb/delete_series`, which is admin-only and deletes the
entire series matching `match[]` (no time range); space is reclaimed lazily
during background merges. If `-deleteAuthKey` is set on the VM deployment, the
supervisor's delete request must include that key.

### Grafana
Unified dashboards for Tempo (traces), Loki (logs), and VictoriaMetrics
(metrics). Grafana is **enabled by default** (toggle with `grafana.enabled`);
its datasources are auto-provisioned via a ConfigMap with label
`grafana_datasource: "1"`. Default credentials: the `admin` user with a
**randomly generated password** stored in the `<release>-grafana` Secret
(`kubectl get secret <release>-grafana -o jsonpath="{.data.admin-password}" | base64 -d`);
set `grafana.adminPassword` explicitly to override it (with a rotation
workflow). Includes trace-to-logs correlation configured out of the box.

Default URLs (auto-wired by Helm, always in the `<service>.<namespace>.svc` form —
never bare service names or `.svc.<cluster-domain>` FQDNs, so a single `.svc`
entry in `NO_PROXY` covers every in-cluster component when `HTTP_PROXY` is set
on the supervisor; see `CONTRIBUTING.md`):

| Component | Config key | Default URL |
|---|---|---|
| OTel Collector | `telemetry.collector_url` | `<release>-opentelemetry-collector.<namespace>.svc:4318` |
| Tempo | `telemetry.tempo_url` | `<release>-tempo.<namespace>.svc:3200` |
| Loki | `telemetry.loki_url` | `<release>-loki.<namespace>.svc:3100` |
| VictoriaMetrics | `telemetry.victoria_url` | `<release>-victoria-server.<namespace>.svc:8428` |

These names are the defaults: each Service name is derived from the
corresponding subchart's own fullname rules at render time, so a subchart's
`fullnameOverride`/`nameOverride` is honored automatically — including the
collector's exporter endpoints (rendered by the parent chart into the
`otel-collector-config` ConfigMap). `global.daggerKubernetes.serviceNames.*`
remains as an explicit override for backends the subcharts do not own — see the
chart README.

To export the Supervisor's *own* OTLP (e.g. to the same collector), set
`otel.otlp_endpoint`. Leave it empty to disable.

### OTLP ingest body size

Large OTLP log batches (e.g. a verbose `RUN` step) can exceed nginx's default
`client_max_body_size` (1 MiB) and be rejected with `413` before reaching the
supervisor. Three limits must agree, and the chart sets all three to 64 MiB by
default:

| Layer | Setting | Chart default |
|---|---|---|
| nginx ingress | `nginx.ingress.kubernetes.io/proxy-body-size` (`ingress.proxyBodySize`) | `64m` |
| Supervisor | `otel.ingest_max_body_size` (`supervisor.config.otel.ingestMaxBodySize`) | `67108864` |
| OTel collector | `receivers.otlp.protocols.http.max_request_body_size` | `67108864` |

The supervisor's OTLP cap is deliberately separate from the 4 MiB control-API
cap (`maxControlBody`), which is unchanged. A chunked OTLP body (no
`Content-Length`) bypasses the supervisor's up-front check and is bounded by the
collector's own limit.

Ingest does not stop at the collector: a batch accepted here continues to
Loki, whose own size/rate ceilings must cover it — see the **Log ingest size
ladder** under "Grafana Loki" above (the large-batch incident) and ADR-074.

---

## Pipeline UI

The UI is an embedded Nuxt 4 + Nuxt UI v4 SPA (static, `ssr: false`, packaged in `ui-dist/` via `//go:embed`).
It is always served by the control plane at `/` and single-pipeline views at
`/pipelines/<id>`. No separate configuration is needed.

The page footer shows the application version and a link to the GitHub issues
page. The version is baked in at UI build time from `NUXT_PUBLIC_APP_VERSION`
(default `unknown` when unset). The image build passes it through the
`APP_VERSION` Dockerfile build arg: the release workflow passes the release
tag (so a chart release shows its version, e.g. `0.0.9`), the Dagger
`publish` function passes the published tag (`dev` images show `dev`), and
unversioned local builds fall back to `unknown`.

Features:
- **Pipeline list** — every run identified by a friendly name (`@username · org/repo`,
  or the root-folder/module name when there is no git repo) with status,
  duration, and engine version; the raw trace ID is shown as a secondary
  reference under the name. The list updates **live**: the overview subscribes
  to the `/api/v1/traces/live` SSE stream, so new pipelines appear and status
  changes propagate without a manual reload (each `pipelines_update` event is
  debounced ~300ms into a re-fetch); the 10s auto-refresh while a run is in
  flight remains as a resilience fallback, and the per-row duration ticks live
  every 1s until the run finishes. Two free-text filters narrow the list
  server-side: **Repository**
  (`?ci_repo=`, a case-insensitive substring match on `ci_repo` or
  `project_name`) and **User** (`?user=`, a substring match on the joined
  username); admins additionally keep the group `USelect` (`?group_id=`). The
  filters are AND-ed and survive the auto-refresh (the poll and the live
  re-fetch reuse the current filter values).
- **Logo / favicon** — the header and the login card show a hand-authored
  fleet-of-daggers logo, inlined so its `currentColor` fill follows the theme
  (the same artwork is also served at `/logo.svg`); the browser tab uses
  `/favicon.svg` (fixed `#58a6ff` accent) with full fallbacks for browsers
  without SVG-favicon support: `/favicon.ico` (16/32/48, same motif) for
  Safari/legacy tabs, `/apple-touch-icon.png` (180×180 on the solid
  `#0d1117` dark background) for iOS home-screen icons, and a `theme-color`
  meta tag matching the forced-dark background. The raster assets are
  generated reproducibly by `go run ./scripts/gen-favicon` (stdlib only).
- **Trace viewer** — drill-down step tree: the root's direct children are shown
  as high-level levels (with Dagger `dagger.io/ui.passthrough` spans promoted),
  each with status and wall-clock duration. Click a level's name to **zoom in**
  (a breadcrumb bar above the list tracks root ▸ … ▸ focus and lets you zoom
  back out), or its chevron to expand its sub-spans in place. `dagger.io/ui.*`
  boolean span attributes drive the collapse/passthrough grouping, and engine
  internal transport spans (`POST /query`, `GET /blobs`, `connect`, …) are
  folded away by the same name rules the CI step builder uses
  (`internalSpanPrefixes`/`internalSpanExact`, ADR-024) so they never surface
  as levels or sub-spans. `dagger.io/ui.encapsulate` (hide the **children** of
  the span, never promote them) is honoured alongside
  `ui.encapsulated`/`ui.passthrough`: the children of an encapsulate span are
  hidden/collapsed and counted in the row's "hidden" badge, so a late `filesync`
  span can never appear as a top-level step (click the step's name to zoom in
  and inspect its subtree explicitly). Collapsing is a tree concern only: the
  log panel still aggregates the whole subtree, because log scoping excludes
  internal spans and nothing else. See
  [ADR-067](design/ADR-067-trace-log-leak-encapsulate-duration.md).
  The trace viewer header shows an `@username` chip (or `anonymous` for
  legacy/anonymous runs) next to the status badge, and the Details table
  includes a "User" row — so the pipeline owner is always visible on the
  detail view, matching the list view's `@username · org/repo` identity.
- **Executed commands** — the focused-step header shows the command that ran:
  the full argv (program + args, click to copy), `cwd`, `user`, the exit code
  (green `0` / red non-zero / muted "running" only while the span is genuinely
  still running with no exit code), and the operation
  kind (`exec`, `service_start`, `io`, `call`, `config`, `image`, `other`). A collapsible
  **Environment** list shows each variable; secret entries render as
  `<secret>` and secret-ish names as `<redacted>`. The data is derived
  server-side from the OTLP span attributes + events (argv arrays, cwd, env,
  the `Container exited`/`exit.code` event) and rides the existing
  `GET /api/v1/traces/:id` response, so it refreshes live with the rest of the
  trace. On current engines the operation and its arguments arrive in the
  `dagger.io/dag.call` attribute (a base64 `callpbv1.Call` protobuf), so a
  `withExec` shows its argv, `Container.from` shows `from <address>`, and a
  publish/export/import/push shows a synthesized command line such as
  `publish ghcr.io/org/image:tag`. The same attribute
  carries `withEnvVariable`/`withEnvironmentVariable` (name + value),
  `withSecretVariable` (name only, rendered `<secret>`; the secret id is never
  surfaced), and `withWorkdir`/`withUser` (workdir path / user name), so those
  spans show their environment and container setup even though they emit no
  `dagger.io/exec.env` attribute. `dagger.io/cache.type` (the GraphQL return
  type, e.g. `Container`/`String`) is **not** treated as an operation kind, and
  engine bookkeeping spans (`wcprof.op.kind` `internal`/`lazy`/`exec_phase`,
  such as `dagql.publishResult`/`exec.containerStart`) never fabricate an empty
  exec. The derivation also rolls up facts Dagger splits across spans: a child
  `exec.processRun`'s argv is merged onto its parent `exec.run`, and a
  `resume withExec`/`exec.run` exit code is copied onto the related
  `Container.withExec` when the pairing is unambiguous.

  **Inline call details** — the step rows and their expanded sub-spans render
  the command line (or an `NAME=value` env summary, or `cwd`/`user`) inline,
  shell-quoting multi-word argv entries, plus an exit-code badge (green `exit 0`
  / red `exit N`). Sub-span rows are clickable and zoom the breadcrumb to that
  span, and top-level rows containing a meaningful exec sub-span auto-expand on
  first load (manual collapse is preserved across live refreshes). Rows with
  more than 20 children stay collapsed. A passthrough exec leaf is kept visible
  when it carries a meaningful command/exit code unless a visible child already
  shows the same argv. See
  [ADR-047](design/ADR-047-pipeline-exec-view.md).
- **Aggregated logs per level** — the step tree shows a log panel for the
  currently focused level, aggregating the logs of that node **and all its
  descendants** (internal-span logs are dropped as noise). The filter is applied
  server-side at **every** focus level, including the root: a root-focus search
  returns only non-internal spans' logs (previously only non-root focus was
  filtered, which leaked engine-internal log lines into the panel as
  `unattributed` rows — see
  [ADR-067](design/ADR-067-trace-log-leak-encapsulate-duration.md)). Internal
  spans carrying only `cwd`/`user` config (e.g. `Container.withWorkdir`) are
  not treated as user steps and stay folded, while a failing internal span, an
  entrypoint/env/exit signal or a real command keeps its logs in scope. Dagger
  verbose records (`dagger.io/logs.verbose=true`, i.e. `-v` output) and
  engine-internal records are hidden by default: payload records carrying
  `dagger.io/content.type` (base64 protobuf call data) and empty/whitespace-body
  progress ticks never appear as log lines; the panel's **verbose** toggle
  (`?verbose=1` on the search endpoint) reveals them, with binary payloads
  rendered as `[binary log data]` (decoded base64 containing control bytes is
  never printed raw). Focusing an `exec.run` sub-span also scopes its paired
  `Container.withExec` parent (matched by `dagger.io/dag.digest` or command),
  because the 1.0-beta engine emits that exec's stdout/stderr on the parent
  span; the parent's lines are attributed to the `exec.run` step. The panel is
  dedicated to the focus: it sits directly under a focused-step header (status
  dot, name, live duration, "logs for this step and its descendants" subtitle)
  and above the child rows, and the header's chevron collapses it. The panel
  pages beyond the 1000-line whole-trace cap via the server-side search endpoint.
  Log queries are scoped to **the trace's own window** (start + the trace
  duration, else the latest observed span end, else a bounded 1 h default — a
  function of the trace, never of the current time) and the server scans that
  window in bounded ≤ 5-minute Loki slices, so a 29-minute trace renders its
  first page in about a second instead of timing out. History depth is bounded
  by log retention (48 h here), so an older pipeline shows an empty panel rather
  than an error; `start`/`end` (unix nanoseconds) narrow the window further.
  Every log line carries a clickable **step badge** naming the visible row that
  owns it; clicking the badge scrolls to and briefly flashes that row. Logs that
  cannot be attributed (internal span, empty/unknown span, span outside the
  current focus) show a muted "unattributed" badge. Each step row shows a
  **matching-log count badge** (query-aware, from the first search page);
  clicking it zooms into that step, and the breadcrumb zooms back out. A badge
  is exact only when the response's `scan.complete` is true; a scan that stopped
  early (its adaptive fill budget, a full page, or a Loki deadline) renders
  `N+` — "at least N matching logs" — instead of a total it did not compute
  (see [ADR-069](design/ADR-069-bounded-trace-log-search-fill.md)). For the same
  reason an empty partial result reads "No matches in the scanned portion — load
  more to continue" rather than claiming the level has no logs.
- **Log search** — a keyword (contains) or regex search box scoped to the
  current level. Matching is server-side (`GET /api/v1/traces/:id/search`,
  RE2-safe) and results are highlighted with `<mark>` (never `v-html`); a
  "Load more" button pages through further results. The first page also returns
  per-span matching `counts` that drive the step-row count badges, plus a `scan`
  object (`scanned` raw entries, `complete`, and a `reason` of
  `page_full`/`scan_budget`/`timeout`/`upstream`). `counts` is exact only when
  `scan.complete`; otherwise it is a lower bound marked `N+` in the UI, and an
  empty partial page offers "Load more" instead of declaring no matches. The
  server fills a page over an adaptive raw-entry budget —
  `clamp(100 × limit, 5000, 50000)` entries, re-checked before every Loki call —
  and runs at most four concurrent scans per process, so a root-focus search on
  a large trace finds matches without unbounded Loki load
  (see [ADR-069](design/ADR-069-bounded-trace-log-search-fill.md)). An invalid
  regex is reported inline without calling the API. The `verbose` query param
  includes `dagger.io/logs.verbose=true` and engine-internal records (payload
  content-type or empty body), hidden by default — the server
  accepts `1|true|yes|on`, and the UI additionally honours `0|false` to force
  them off. The panel exposes the same switch as a **verbose** toggle, and the
  choice is **persistent**: an explicit `?verbose=` wins, else the browser
  remembers the last toggle (`localStorage["dagger_kubernetes_logs_verbose"]`
  holds `1`/`0`), else records stay hidden. Toggling writes both the URL (via a
  replace, keeping the other query params) and the stored preference, so it
  survives zoom, navigation, reloads and back/forward on the same browser;
  following a deep link with `?verbose=0` (or `1`) does not overwrite the stored
  default, and `?verbose=0` is the way to force verbose off once it has been
  turned on.
  Search and log fetches use a 60 s browser timeout (server verdict ≤ 25 s), so
  a slow backend surfaces the server's own message — a **504** for a query
  deadline ("narrow the window with start/end and retry") or a **502** when log
  storage is unavailable — with a working **Retry**, never an aborted request
  or a misleading "not found".
- **Services** — a summary card above the steps lists host-tunnel services
  (`dagger.Up()` / `service.Up()` / `--up`). Detection is robust: a span is a
  service when its name matches the tunable `SERVICE_SPAN_NAMES` set
  (`up`, `host.tunnel`, `Service.Up`, `service.Up`) **or** it carries a
  `tunnel started` log / non-empty `http_url`/`https_url` attribute. OTLP
  attributes are normalized whether they arrive flat (`attributes.http_url`)
  or as OTLP `AnyValue` objects (`{stringValue: ...}` / `{intValue: ...}`).
  Each row shows running state, port, URL and a collapsible log preview.
- **Engine metrics** — a card above Services charts the engine pod's CPU,
  memory, disk read/write and network rx/tx over the trace window
  (`GET /api/v1/traces/:id/metrics`, hand-rolled SVG, no charting dependency).
  The card shows "No metrics" when cAdvisor data is absent.
- **Runners metrics + storage** — each version card on the Runners page charts
  the same six engine series over a rolling 15-minute window
  (`GET /api/v1/fleet/:version/metrics`, refreshed with the page's 10s poll)
  and shows a Storage row with the aggregate used/capacity bytes in human units
  plus the used percent (from cAdvisor `container_fs_*`; capacity falls back to
  `fleet.engine_storage_size × replicas` when cAdvisor reports no limit, and
  the percent renders `-` when capacity is unknown). A failed/disabled endpoint
  renders a muted "Metrics unavailable" line instead of breaking the page.
- **Live updates** — the viewer subscribes to the `/api/v1/traces/:id/live`
  SSE stream. As the supervisor ingests each OTLP trace/log batch it extracts
  the affected trace IDs and broadcasts a lightweight `trace_update` or
  `logs_update` event; the viewer debounces these into an immediate re-fetch
  of steps/logs so new spans and log lines appear as the pipeline runs. A 5s
  polling fallback remains for resilience. The pipelines **overview** page uses
  the list-level `/api/v1/traces/live` stream instead: an OTLP trace ingest
  (a new pipeline or a status/duration update) or a disconnect/stale-sweep
  failure broadcasts `{"type":"pipelines_update"}` to the list topic, and the
  page re-fetches `GET /api/v1/traces` with its current filters (debounced
  300ms; `EventSource` reconnects on its own), so new pipelines and status
  flips render without a manual reload — the conditional 10s poll stays as a
  fallback. Log refresh is **non-disruptive**:
  it fetches only the strictly-newer tail via a forward cursor and appends it
  (deduped by timestamp + span + line), so the list is never cleared and the
  scroll position never jumps. Auto-scroll pauses while the user is scrolled up
  reading or a search is active; new lines then surface a "↓ N new logs"
  affordance, and scrolling to the bottom, clicking it, or clearing the search
  resumes. The SPA shell (`index.html` and extension-less routes) is served
  `Cache-Control: no-cache` so a new deploy's hashed asset names are picked up,
  while content-hashed `/assets/*` are served `public, max-age=31536000,
  immutable`.
- **Duration** — shown prominently in the viewer header next to the status and
  in the details table; while a pipeline or step is `running`, the displayed
  duration ticks live every 250ms (Details) / 1s (list) from the
  server-provided `start_time`/`started_at` absolute timestamp, and freezes at
  the final server `duration_ms` once the run finishes. A step that is still
  marked `running` in a finished pipeline is frozen at its subtree wall-clock
  duration instead of ticking: the Dagger CLI does not export a finish record for
  steps that were in flight when it exited. The
  `/api/v1/traces/:id` response returns `duration_ms` in milliseconds (matching
  the list endpoint), with the raw value available as `duration_ns`. For a
  finished pipeline that value is the authoritative `trace_meta` duration
  (captured from the root finish record at ingest) when Tempo's span-derived
  duration is smaller — Tempo's trace-by-ID response can lack the root finish
  record — and the root span's duration is backfilled to match, so the root
  row, the header and the pipeline list always agree. The root row of a
  terminal trace therefore renders `trace.duration_ms`, never a subtree
  maximum, and a start-only span contributes no synthetic duration (ADR-067).
- **Log viewer** — log lines correlated by span ID (the collector promotes
  `trace_id` to a Loki label; the span ID rides inside the JSON log line and
  the supervisor extracts it per entry) and rendered inline under the step
  or sub-span that produced them (`GET /api/v1/traces/:id/logs`); in the
  drill-down tree's aggregated panel, logs with no recognisable span are labeled
  "unattributed" inline (the separate "unmatched" section was removed). Logs
  attached to a passthrough/encapsulated span are attributed to the nearest
  visible ancestor, so `exec`/Dockerfile `RUN` stdout/stderr stays under the
  build step; logs attached to internal/name-internal spans are dropped as
  noise, and empty/whitespace-only records (including `stdio.eof` markers) are
  skipped. Logs load on open and auto-refresh every few seconds while the
  pipeline is still running. Each log container auto-scrolls to the end when
  opened and sticks to the bottom while new lines stream in; scrolling up
  unpins, scrolling back to the bottom re-pins (with a small hysteresis so
  jitter does not flap the state). While unpinned (or while a search is active)
  a live refresh appends new lines below the viewport and shows a "↓ N new
  logs" button instead of moving the view. Dagger engine verbose progress payloads
  (base64 protobufs) are collapsed to a placeholder rather than rendered as
  base64.
- **Fleet dashboard** — active engines, replicas per version, session counts
- **History dashboard** (`/history`) — pipeline-history trace count + oldest
  update, auto-purge (GC) rules with last/next run summary, and admin-only
  per-trace / purge-all buttons
- **Services status page** (`/services`) — every platform service
  (supervisor, collector, tempo, loki, victoria, fleet) with a
  `ok`/`degraded`/`down`/`unknown` state and a rolled-up overall state
- **Connect page** (`/connect`) — ready-to-copy Dagger CLI environment:
  every required env var (`DAGGER_CLOUD_URL`, `DAGGER_CLOUD_TOKEN`,
  `_EXPERIMENTAL_DAGGER_RUNNER_HOST`, plus `_EXPERIMENTAL_DAGGER_TAG` only
  when you pin a version) with one-click copy of bash/zsh exports,
  a `.bashrc` snippet, GitHub Actions `env:`, GitLab CI `variables:`, and a
  "Copy token value" button. The token is masked by default; checking "Show
  token plaintext" reveals it on demand (including in the CI snippets, which
  otherwise use a secret reference).
- **Header status indicator** — a colored dot in the navbar (green/amber/red/
  grey) polling `/api/v1/status` every 10s; clicking navigates to `/services`
- **Cache status** — S3 cache health, cache hit rates

### Pipeline API

| Endpoint | Purpose |
|---|---|
| `GET /api/v1/traces` | Scoped pipeline list. Optional filters: `group_id` (admin, repeatable, `unassigned` keyword), `ci_repo` (case-insensitive substring on `ci_repo`/`project_name`), `user` (case-insensitive substring on `username`), `limit`. |
| `GET /api/v1/traces/live` | SSE re-fetch signal stream for the pipeline list (`{"type":"pipelines_update"}`; header or `?token=` auth, no payload data). |
| `GET /api/v1/traces/:id` | Reconstructed span tree + status/duration/owner. A finished trace (success / failed) reports no `running` span: spans whose Dagger CLI finish record never arrived are closed with the trace status and their duration is backfilled from the trace window. For a terminal trace `duration_ms` prefers the larger `trace_meta` value over the Tempo-derived duration (and the root span's duration is backfilled to match). |
| `GET /api/v1/traces/:id/logs` | Per-span logs (Loki). Window defaults to the trace's own (see the log panel); `start`/`end` (unix ns) override it per side and `limit` (default 1000, max 5000) caps the entries. Scanned in bounded ≤ 5-minute slices; an upstream timeout answers 504 and any other upstream failure 502 (never 404). |
| `GET /api/v1/traces/:id/search` | Subtree-scoped, text-filtered, paginated log search (`span_id`, `q`, `mode=contains\|regex`, `limit`, `cursor`, `verbose`, `start`, `end`). `verbose` (`1\|true\|yes\|on`) includes `dagger.io/logs.verbose=true` records (hidden by default). The first page also returns per-span matching `counts`, exact only when the `scan` object reports `complete: true` (otherwise a lower bound), plus `scan` = `{scanned, complete, reason?}` with `reason` `page_full\|scan_budget\|timeout\|upstream`. The window defaults to the trace's own; `start`/`end` (unix ns) override it per side. The scan is sliced (≤ 5-minute Loki calls), fills over an adaptive raw-entry budget (`clamp(100×limit, 5000, 50000)`) checked before every Loki call, and runs at most 4 concurrent scans per process, so long traces stay fast; a query deadline answers 504 and any other upstream failure 502. |
| `GET /api/v1/traces/:id/live` | SSE re-fetch signal stream. |
| `GET /api/v1/traces/:id/url` | Self-hosted pipeline-view URL. |
| `GET /api/v1/traces/:id/metrics` | Trace-scoped engine resource metrics (cAdvisor). |
| `GET /api/v1/fleet/:version/metrics` | Fleet-scoped engine resource metrics over a 15m rolling window + aggregate storage usage (used/capacity/percent). |

### Pipeline view URL

The stock `dagger` CLI hardcodes the pipeline/trace link it prints to
`https://dagger.cloud/<org>/traces/<id>` (`engine/telemetry/url.go`); it never
reads a server-side field, header, or endpoint to derive that host. A
self-hosted platform therefore cannot redirect the bare CLI's printed link —
the platform supplies the self-hosted URL through the wrapper and a dedicated
endpoint instead:

- **`dagger-kubernetes-ci` wrapper** (`cmd/ci`) wraps `dagger`, extracts the trace
  ID from its stderr, and prints `Pipeline View: <base>/pipelines/<id>` (the
  canonical UI route). The base is resolved with precedence `--ui-url` >
  `server.public_url` (config) > `--server`.
- **`GET /api/v1/traces/:id/url`** returns
  `{"trace_id":"<id>","url":"<base>/pipelines/<id>"}`, auth-gated by the same
  visibility rules as the trace detail endpoint (owner/member/admin; unknown
  metadata → admin-only). Clients that already know a trace ID can resolve the
  self-hosted URL without parsing CLI output. The same URL is also returned as
  the `url` field of `GET /api/v1/traces/:id`.

> **Note:** the wrapper loads configuration through a client-only profile —
> the same file, environment variables and flags as the supervisor, but it
> validates only the client-relevant `ci.jenkins.*` fields and skips
> supervisor-only validation (`server.public_url`, `cli.s3_bucket`, auth,
> fleet, image cache, OTel, pipeline metrics). `--config /dev/null` therefore
> works (the Jenkins shared library's invocation), and `server.public_url`
> stays an optional fallback for `--server`/`--ui-url` instead of a hard
> startup requirement.

The base URL is always `server.public_url`. It must be an absolute `http(s)`
URL; only its scheme + host are used (the path `/pipelines/<id>` is fixed,
and any path/query/fragment on the configured base is dropped, so links stay
stable behind proxies and TLS-terminating ingresses). Pipeline-view links
therefore point at the same host as the control plane, UI and API — the
`--ui-url` flag of the CI wrapper is the only override (for CI environments
where the printed link must use a different host than the API endpoint).

If `server.public_url` is empty, the supervisor refuses to start (it cannot
derive a pipeline-view URL). See
[ADR-021](design/ADR-021-pipeline-view-url.md).

---

## CI integrations

### Git webhook CI use cases (issue #91)

Each enrolled repository has an **enrollment mode** (set per repo in the
GitHub integration settings, or via `PUT .../github/repos/:owner/:repo/settings`
with `enrollment_mode`):

| Mode | Behavior |
|------|----------|
| `checks` (default) | Webhook → dispatch Dagger checks as a K8s Job. Current default. |
| `workflows` | Webhook → run `.dagger/workflows/*.yaml`. A workflow with `checks: true` or a `call:` matching `checks`/`test` suppresses the separate checks dispatch (avoids double checks). |
| `telemetry` | Nothing runs in dagger-kubernetes. Provision GitHub Actions secrets/vars so a GHA runner's Dagger CLI sends traces/logs/metrics here. |

**Fork PR approval tag**: external fork PRs hold in `waiting_approval` and never
start automatically. A user whose forge permission is in **`{admin, write}`**
posts `/dagger-approve` (configurable via `forge.github.approval_tag`) as a
comment **on the pull request**. `maintain` is deliberately **excluded**: a forge
maintainer cannot start an untrusted fork pipeline. The approval binds to the
**pull request number and the head SHA**:

- a comment on another PR approves nothing (`approval_pr_mismatch`);
- a new head SHA (a push on the PR) needs a new tag — the new record waits again;
- replayed deliveries cannot release a run;
- **REST approve/rerun are rejected for fork runs** (`403 fork runs require a
  verified PR comment tag`), and machine credentials can never approve.

`/dagger-approve include-secrets` requires BOTH GitHub repo `admin` permission
AND the dagger org-admin role — the commenter's GitHub login is resolved to a
local user (via `GET /users/{login}` → OAuth identity keyed by numeric ID) and
their org membership role is checked. Any failure denies the whole tag (fail
closed, never a silent downgrade). Verified via the GitHub collaborator
permission API + payload `author_association` cross-check.

**Fork run isolation**: an approved fork run is dispatched onto a dedicated
credential-free fork fleet (`<org>-fork` scope). Fork pods get **no**
`DAGGER_CLOUD_TOKEN`, **no** `remoteCache` section in `engine.json`, **no** engine
token Secret, **no** forge/org clone token (the public head repo is cloned
unauthenticated; a private fork fails fast) and **no** remote cache on any path
(`GET /v1/engine` is denied). Fork remote cache and **all** fork OTLP ingest
(`/v1/traces`, `/v1/logs`, `/v1/metrics`) are disabled: fork trace IDs and
attributes cannot be bound to the fork's own run. Expect to lose fork-run
telemetry, including engine-originated telemetry — that is the deliberate trade,
not a misconfiguration.

**Webhook rate limiting**: per-source (default 60/min) and per-org (default
300/min) fixed 1-minute-window limits. Exceeding returns `429` with `Retry-After`.
Config: `forge.webhook_rate_limit.*`.

**Pipeline visibility filters**: `GET /api/v1/traces` accepts `origin`
(`user`/`dagger-kubernetes`/`remote-ci`), `run_kind` (`checks`/`workflow`),
and `mine` (`true`/`false`) query params. Server-side default hides
`remote-ci` unless explicitly requested.

**Telemetry provisioning** (use case 3, kill switch
`forge.github.telemetry_provisioning_enabled`):
`POST /api/v1/orgs/:org/github/repos/:owner/:repo/telemetry/provision` writes
**only the two non-secret variables** `DAGGER_KUBERNETES_URL` and
`DAGGER_KUBERNETES_ORG`. It **mints no credential and never calls the GitHub
Actions secrets API**. The repository authenticates with a manually placed
telemetry service-account token — see
[Telemetry service account runbook](#telemetry-service-account-runbook).

**Webhook delivery dedup**: every delivery gets a state machine record
(`received → dispatched | ignored | failed → failed_permanent`). A redelivery of
a terminal delivery is a no-op; a transient failure is retried at most three
times; a `received` entry older than `checks.webhook_dedup_processing_timeout`
(5m) is retryable; terminal entries are retained for
`checks.webhook_dedup_retention` (72h). Dispatch is idempotent by job name, so a
crash after dispatch never produces a second job.

See ADR-075, ADR-076, ADR-077, ADR-080 for design details.

### GitHub Actions

```yaml
- uses: ./ci-integrations/gha
  with:
    server-url: https://supv.example.com
    token: ${{ secrets.DAGGER_CLOUD_TOKEN }}
    ui-url: https://ui.supv.example.com        # optional
    version: v0.21.4                            # optional, pins engine version
    module: github.com/org/ci@v1.0.0
    args: build
```

Feature flags `ci.github.job_summary` and `ci.github.check_runs` add a
step summary with the trace link and Check Runs annotated with cache stats.

#### Cache warm start (GitHub Actions)

The GHA integration emits no cache environment variable: Dagger 0.21.x removed
the experimental BuildKit cache-config variable, so warm start comes from the
engine's retained per-pod PVC and needs no client-side configuration.

### Jenkins

Shared library source of truth is the dedicated repository
[`disaster37/dagger-kubernetes-jenkins`](https://github.com/disaster37/dagger-kubernetes-jenkins),
tracked in this repo as a git submodule at `ci-integrations/jenkins` (the
submodule root *is* the library root). Each GitHub release also publishes a
small, versioned **`jenkins-libs-<version>.tar.gz`** asset, built by
the Dagger module's `jenkins-libs` function from that directory (deterministic
byte-for-byte build — see [ADR-044](design/ADR-044-jenkins-library-release-artifact.md)).
The archive is rooted at the library root and contains the library files
(`./vars/daggerKubernetes.groovy` today, plus `src/` and `resources/` if they
are ever added) together with the repository `README.md` and `LICENSE`:

```bash
# local build (ad hoc)
dagger call -m ./dagger --src . jenkins-libs --version v0.1.0 \
  export --path jenkins-libs-v0.1.0.tar.gz

# download a published release asset
curl -fsSL -O https://github.com/disaster37/dagger-kubernetes/releases/download/v0.1.0/jenkins-libs-v0.1.0.tar.gz
```

> Cloning this repository for development requires initializing the submodule:
> `git clone --recurse-submodules …` or, after a plain clone,
> `git submodule update --init`.

> **Limitation — Jenkins global libraries are SCM-only.** Jenkins has no
> native HTTP/tar.gz/URL retriever for a global shared library, and JCasC's
> `globalLibraries[].retriever` models only SCM blocks (`modernSCM` /
> `legacySCM`). The tar.gz therefore **cannot** be wired directly into JCasC as
> a library retriever. Consume it through one of the two paths below
> ([ADR-044](design/ADR-044-jenkins-library-release-artifact.md)):

1. **Primary — dedicated repository (JCasC-native).** The library lives in
   [`disaster37/dagger-kubernetes-jenkins`](https://github.com/disaster37/dagger-kubernetes-jenkins),
   tracked here as a submodule at `ci-integrations/jenkins` (the repo root is
   the library root, so no `libraryPath` is needed). Point the `modernSCM` git
   retriever at it (snippet below). Cloning drops from the whole repository to
   a single Groovy file.
2. **Fallback — filesystem extraction.** On the Jenkins controller, download
   and extract `jenkins-libs-<version>.tar.gz` into a library directory on
   disk (e.g. an init/entrypoint step) and register that directory as the
   library location, instead of using a git retriever:

   ```bash
   mkdir -p /var/jenkins_shared_libs/dagger-kubernetes
   tar xzf jenkins-libs-<version>.tar.gz -C /var/jenkins_shared_libs/dagger-kubernetes
   ```

With the library registered (either path), a pipeline uses it as before:

```groovy
@Library('dagger-kubernetes') _
daggerKubernetes(serverUrl: 'https://supv.example.com',
            token: env.DAGGER_CLOUD_TOKEN,
            uiUrl: 'https://ui.supv.example.com',
            version: 'v0.21.4',            // pins the engine version
            provisionCli: true,             // provision the Dagger CLI on the fly
            cliVersion: 'v0.21.4') {       // optional; omit for the latest allowed
  sh 'dagger call github.com/org/ci@v1.0.0 build'
}
```

`dynamicStages: true` (or `env.DAGGER_KUBERNETES_DYNAMIC_STAGES`) runs the
Dagger command in two clean stages — Provision Dagger CLI (when
`provisionCli: true`) and Dagger — instead of the closure body.
`provisionCli: true` (or the standalone `provisionCli(serverUrl:…, token:…)`
step) downloads the verified CLI tarball from the supervisor, extracts `dagger`,
and prepends it to `PATH`. See [CLI provisioning](#cli-provisioning).

#### Cache warm start (Jenkins)

The shared library emits no cache environment variable: Dagger 0.21.x removed
the experimental BuildKit cache-config variable, so warm start comes from the
engine's retained per-pod PVC and needs no client-side configuration.

#### Dynamic stages

With `dynamicStages: true` the shared library ignores the closure body and runs
the Dagger command directly in exactly two stages:

1. **Provision Dagger CLI** — only when `provisionCli: true`; downloads the
   verified CLI tarball from the supervisor and prepends it to `PATH`.
2. **Dagger** — runs the `command` (or `env.DAGGER_COMMAND`) with `sh`. Both
   stdout and stderr **stream live** to the console (nothing is buffered to a
   temp file). When the `dagger-kubernetes-ci` wrapper is on `PATH`, it prints
   `[dagger-kubernetes-ci] Pipeline View (live): <url>` as soon as it discovers
   the trace ID (~1s after Dagger starts) and writes the ID to the file named
   by `DAGGER_KUBERNETES_TRACE_ID_FILE`. The library reads that file in
   `finally` to print the end-of-stage `/pipelines/<id>` link, falling back to
   `/traces/latest` when no trace ID was captured. The library also passes
   `--ui-url '${uiUrl}'` so both links use the correct base. The stage fails —
   failing the build — when the command exits non-zero.

The run is **not** wrapped in a timeout by default. Set `timeoutMinutes: N` to
add a Jenkins `timeout(...)` step, or use Jenkins' native
`options { timeout(...) }`.

```groovy
@Library('dagger-kubernetes') _
daggerKubernetes(serverUrl: 'https://supv.example.com',
            token: env.DAGGER_CLOUD_TOKEN,
            uiUrl: 'https://ui.supv.example.com',
            dynamicStages: true,
            command: 'dagger call github.com/org/ci@v1.0.0 build',
            provisionCli: true,        // optional; adds the provisioning stage
            timeoutMinutes: 30)        // optional; omit for no timeout
```

The Dagger command is interpolated into the `sh` step as-is: it is the
deliberate exception to the library's shell-safety validation, because it *is*
the shell command, authored by the trusted pipeline author. Every other
interpolated value (`serverUrl`, `uiUrl`, `version`, temp paths) goes
through `assertShellSafe`.

Config keys:

| Key | Default | Meaning |
|---|---|---|
| `ci.jenkins.dynamic_stages` | `true` | Selects the dynamic-stages mode. |
| `ci.jenkins.steps_poll_interval` | `2s` | Poll cadence for the CI step stream. |
| `ci.jenkins.steps_max_depth` | `8` | Maximum nested step depth surfaced (0 = unlimited). |

`timeoutMinutes` is a shared-library parameter (or the
`DAGGER_KUBERNETES_TIMEOUT_MINUTES` env var), not a `ci.jenkins.*` config key.

`steps_poll_interval` and `steps_max_depth` configure the
`dagger-kubernetes-ci` wrapper's `--steps` NDJSON mode (consumed by other
CI integrations like GitHub Actions, GitLab CI, Drone); the Jenkins shared
library no longer consumes that mode. See
[ADR-024](design/ADR-024-ci-nested-steps.md) for the wire protocol.

The pipeline UI (`/pipelines/<id>`) remains the full-fidelity reference view.

#### Jenkins on Kubernetes (official Helm chart)

When Jenkins runs on the same Kubernetes/CaaS cluster as the supervisor —
deployed with the official [`jenkins/jenkins`](https://charts.jenkins.io)
Helm chart and the
[Kubernetes plugin](https://plugins.jenkins.io/kubernetes) — three pieces
wire it together: the **agent image**, the **shared library**, and the
**token credential**.

Since agents run as pods on the same cluster, use the supervisor's
cluster-internal control endpoint as `serverUrl`:
`http://<release>-control.<namespace>.svc:8080` (the Helm
chart's `-control` Service; the `.svc` form — never bare names or
`.svc.<cluster-domain>` FQDNs — keeps a single `.svc` `NO_PROXY` entry
sufficient, see `CONTRIBUTING.md`). `uiUrl` stays the public `server.public_url`
host so the printed pipeline-view links resolve from a browser.

**1. Agent image.** All pipeline `sh` steps execute in the pod's `jnlp`
container, so bake the prerequisites into a custom inbound-agent image:

```dockerfile
FROM docker.io/jenkins/inbound-agent:latest-jdk21
USER root
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl tar \
    && rm -rf /var/lib/apt/lists/*
COPY dagger-kubernetes-ci /usr/local/bin/dagger-kubernetes-ci
USER jenkins
```

Build the wrapper from this repo (`go build -o dagger-kubernetes-ci ./cmd/ci`
— see [Development](#development)). `curl` + `tar` power `provisionCli`; the
wrapper binary itself is optional — `dynamicStages` runs the `dagger` command
directly, so bake it into the image only if your pipelines call
`dagger-kubernetes-ci` themselves (or set `env.DAGGER_KUBERNETES_CI_BIN` to its
path).

**2. Shared library (JCasC).** Register the global pipeline library. Jenkins
global libraries are SCM-only (no native tar.gz retriever), so point the
`modernSCM` git retriever at the dedicated repository (the archive root *is* the
library root, so no `libraryPath` is needed):

```yaml
jenkins:
  controller:
    JCasC:
      configScripts:
        global-libraries: |
          unclassified:
            globalLibraries:
              libraries:
                - name: "dagger-kubernetes"
                  defaultVersion: "main"
                  retriever:
                    modernSCM:
                      scm:
                        git:
                          remote: "https://github.com/disaster37/dagger-kubernetes-jenkins.git"
        kubernetes-cloud: |
          jenkins:
            clouds:
              - kubernetes:
                  name: "kubernetes"
                  serverUrl: "https://kubernetes.default.svc.cluster.local"
                  templates:
                    - name: "dagger"
                      label: "dagger"
                      containers:
                        - name: "jnlp"
                          image: "docker.io/your-org/jenkins-dagger-agent:latest"
```

**3. Token credential.** Create a Jenkins **Secret text** credential (e.g.
`dagger-kubernetes-token`) holding a supervisor API token and bind it as an
environment variable in the pipeline.

A complete Jenkinsfile (agent pods need no pre-installed Dagger — the CLI is
provisioned on the fly):

```groovy
@Library('dagger-kubernetes') _

pipeline {
  agent { label 'dagger' }
  environment {
    DAGGER_KUBERNETES_TOKEN = credentials('dagger-kubernetes-token')
  }
  stages {
    stage('Dagger') {
      steps {
        daggerKubernetes(
            serverUrl: 'http://dagger-kubernetes-control.dagger-kubernetes.svc:8080',
            token: env.DAGGER_KUBERNETES_TOKEN,
            uiUrl: 'https://supv.example.com',
            provisionCli: true,
            dynamicStages: true,
            command: 'dagger call github.com/org/ci@v1.0.0 build')
      }
    }
  }
}
```

The supervisor schedules the Dagger engine pods itself (per version
StatefulSets in its own namespace); the agent pods only need egress to the
`-control` Service over HTTP and to the `-data` Service over mTLS (both
cluster-internal).

#### Troubleshooting library loading

```
ERROR: Rejecting library: expected directory: ci-integrations/jenkins
```

Jenkins resolves and clones the dedicated repository successfully, then
rejects it at library-loading time because the registration still follows
the pre-ADR-044 convention: either a `libraryPath: "ci-integrations/jenkins"`
on the `modernSCM` retriever, or a `:ci-integrations/jenkins/` suffix in the
`@Library` annotation. Since
[ADR-044](design/ADR-044-jenkins-library-release-artifact.md) the library
lives in the dedicated repository
[`disaster37/dagger-kubernetes-jenkins`](https://github.com/disaster37/dagger-kubernetes-jenkins),
whose repository root *is* the library root (`vars/` at the top level), so
there is no `ci-integrations/jenkins` directory inside it to point at.

Delete the `libraryPath` line from the JCasC registration:

```yaml
unclassified:
  globalLibraries:
    libraries:
      - name: "dagger-kubernetes"
        defaultVersion: "0.0.1"
        retriever:
          modernSCM:
            scm:
              git:
                remote: "https://github.com/disaster37/dagger-kubernetes-jenkins.git"
```

Drop the same suffix from the pipeline annotation — the
`:ci-integrations/jenkins/` part must go:

```groovy
// before: @Library('dagger-kubernetes@0.0.1:ci-integrations/jenkins/') _
// the ':ci-integrations/jenkins/' suffix must be dropped
@Library('dagger-kubernetes@0.0.1') _
```

### Drone

Config extension at `ci-integrations/drone/config-extension.sh`, packaged
as the `dagger-kubernetes/drone-config-extension` plugin:

```yaml
steps:
  - name: dagger-kubernetes
    image: dagger-kubernetes/drone-config-extension
    settings:
      server_url: https://supv.example.com
      token:
        from_secret: dagger_kubernetes_token
      version: v0.21.4
```

`ci.drone.config_extension: true` enables the `.drone.yml` extension that
appends a summary step with the trace link. The plugin also provisions the
Dagger CLI on the fly (needs `curl` + `tar`; disable with `cli: false` or
pin with `cli_version: v0.21.4`). See [CLI provisioning](#cli-provisioning).

#### Cache warm start (Drone)

The plugin passes `DAGGER_TAG` through to the engine but emits no cache
environment variable: Dagger 0.21.x removed the experimental BuildKit
cache-config variable, so warm start comes from the engine's retained per-pod
PVC and needs no client-side configuration.

### CLI provisioning

The supervisor serves verified Dagger CLI tarballs so CI runners can provision
the CLI "on the fly" without a public Dagger image:

| Endpoint | Purpose |
|---|---|
| `GET /api/v1/cli/versions/latest?os=linux&arch=amd64` | Resolve the latest allowed version and return `{version, os, arch, filename, url, sha256, size}`. |
| `GET /api/v1/cli/<version>?os=linux&arch=amd64` | Stream the sha256-verified tarball (`Content-Type: application/gzip`, `Content-Disposition: attachment`). |

Both endpoints are auth-gated (`Authorization: Bearer <token>` — the CI
runner's `DAGGER_CLOUD_TOKEN`), matching `/api/v1/connect/env`. `os` is `linux` or `darwin`; `arch` is `amd64`, `arm64`,
or `armv7` (default `linux`/`amd64`).

**`latest` semantics (allowlist-aware):** `latest` is the highest released
`vX.Y.Z` whose `major.minor` is in `version.allowlist` **and** `>= version.floor`
(empty allowlist = the highest released `vX.Y.Z >= version.floor`). The release
list is cached in memory for `cli.release_list_ttl` (default `1h`).

**Integrity:** the supervisor fetches upstream `checksums.txt`, verifies the
tarball's sha256, and stores it on the shared backend before serving. A
mismatch (or corrupt blob/object) is rejected with `502` — a corrupt tarball is
never served. The backend acts as a cluster-wide cache so every supervisor pod
can serve cached binaries without re-downloading from GitHub.

**Storage:** the tarball is stored as an immutable object at
`s3://<bucket>/<cli.s3_prefix>/<version>/<os>/<arch>/<filename>` — e.g.
`s3://dagger-cache/cli-cache/v0.21.8/linux/amd64/dagger_v0.21.8_linux_amd64.tar.gz`.
`Has` is an S3 HEAD, `Get` an S3 GET, `Put` a verified S3 PUT; the S3 client
(endpoint, region, SSL, credentials) is configured once via `cache.s3.*`.
The bucket falls back to `cache.s3.bucket` when
`cli.s3_bucket` is empty.

**Mirror / offline:** point `cli.upstream.releases_url` and
`cli.upstream.download_base` at a mirror. `cli.enabled: false` disables the
endpoints (404).

The `dagger-kubernetes-ci` wrapper (`--cli`, `--cli-version`, `--cli-os`,
`--cli-arch`) and the Jenkins/Drone glue above use these endpoints and extract
`dagger` into a fresh directory prepended to `PATH`.

---

## Client wrapper script

`scripts/dagger-kubernetes.sh` wires up the standard env vars and prints the
pipeline-view link after the run:

```bash
export DAGGER_KUBERNETES_SERVER=https://supv.example.com
export DAGGER_KUBERNETES_UI=https://ui.supv.example.com
export DAGGER_CLOUD_TOKEN=<token>
export DAGGER_TAG=v0.21.4          # optional

./scripts/dagger-kubernetes.sh call github.com/your-org/ci@v1.0.0 build
```

It sets the standard client env vars, runs `dagger "$@"`, then greps the run
log for the trace ID and prints a boxed link to
`$DAGGER_KUBERNETES_UI/traces/<id>`. The GHA, Jenkins, and Drone integrations
all delegate to (or mirror) this script.

### `dagger-kubernetes-ci` wrapper flags

The wrapper points the CLI at this supervisor through
`_EXPERIMENTAL_DAGGER_RUNNER_HOST` (`--runner-host`, also read from that env
var; default `dagger-cloud://self`). An explicit `--engine`/`--engine=…`
argument (v1.0 remote execution: SSH, Kubernetes, cloud) always wins — the
wrapper then stops exporting the host instead of overriding the caller.

`--x-release` re-execs the CLI with a different release on the same engine
driver. Dagger preserves `_EXPERIMENTAL_DAGGER_RUNNER_HOST` across that re-exec
only from **v0.21.8**; on an older CLI the wrapper therefore refuses the
combination with a clear error rather than letting the inner CLI fall back to a
**local** engine (which hangs at "connecting to engine" on an agent without
Docker). Upgrade the CLI (or provision one with `--cli-version`) or drop
`--x-release`. `--engine=…` is the escape hatch.

`--silent` (also `DAGGER_SILENT=1`) prepends `--silent` to the wrapped command
and exports `DAGGER_SILENT=1` so nested sessions inherit it. Silent mode
suppresses progress output; the run result, exit code, NDJSON `--steps` stream
and pipeline-view link are unaffected.

`dagger shell` and `dagger check -i` need an interactive TTY. The wrapper
rejects them with a clear error when `--steps` is active (stdout is the NDJSON
protocol channel) or when stdin is not a terminal, instead of letting a
TTY-less CI job hang until `--timeout`. Run dev shells without `--steps` from a
real terminal; check/workflow Jobs never pass `-i`.

---

## Dagger version support

The version gate (`version.floor`, `version.allowlist`) admits every release in
the changelog range **v0.21.8 → v1.0.0**: the supervisor defaults are
`floor: v0.19.0` with an empty allowlist, and the chart's allowlist
(`0.19`, `0.20`, `0.21`, `1.0`) covers the same range. Per-entry obligations
and proofs are in
[ADR-061](design/ADR-061-dagger-changelog-support-matrix.md) (v0.21.8 →
v1.0.0-beta.20) and
[ADR-078](design/ADR-078-dagger-changelog-support-matrix-beta30-1.0.0.md)
(v1.0.0-beta.30 → v1.0.0).

| Range | Status | What is verified |
|---|---|---|
| v0.19.0 – v0.21.7 | admitted | version gate; runner/env plumbing unchanged |
| v0.21.8 – v0.21.10 | admitted, fully supported | version gate, silent sessions, `--x-release` host preservation, multi-column `check -l`, idle scale-down guard |
| v1.0.0-beta.1 – v1.0.0-beta.20 | admitted, supported with documented NO-OPs | per-test results, typed filters, nested traces, progress spans, workspace discovery, Cloud GraphQL parity |
| v1.0.0-beta.30 – v1.0.0 | admitted; local CLI inspection only, live capture pending | Local inspection of the v1.0.0 CLI (2026-12-22, no engine session): `check`, `check -l`, `call`, `trace`, `cloud`, `shell` commands exist; `--since`/`--changed`/`--uncommitted`/`--stop-timeout` on `check` (run and `-l`). Env-var honoring against the live instance (`_EXPERIMENTAL_DAGGER_RUNNER_HOST`, `DAGGER_CLOUD_URL`, `DAGGER_CLOUD_TOKEN`) is **not yet verified** — the V1 live capture needs a valid token. WS-1–WS-5 implemented (see ADR-078). |
| later betas / 0.21.11+ | admitted | the live fleet serves them; they are outside ADR-061/ADR-078's matrices |

What the platform does **not** do (by design): set `disableDaggerInDagger`
(it breaks self-orchestrating tests), run a module-recommendation service
(`recommendedModules` returns an empty list), or migrate this repository to
`dagger.toml` (`dagger/dagger.json` stays; it still loads in v1.0.0).

**Config keys added for the v1.0.0 range (ADR-078):** `checks.affected_only`
(default `false` — smart-checks affected-only dispatch via
`dagger check --since=<before>`), `fleet.engine_termination_grace_seconds`
default raised 120 → 420 (engine stop budget contract, WS-1).

### Engine pod termination grace (WS-1, ADR-078)

`fleet.engine_termination_grace_seconds` (default **420**) must exceed the
engine's `--graceful-stop-timeout` (300s default on >= v1.0.0-beta.33) plus
margin. Below that, Kubernetes SIGKILLs the engine mid-cache-save on
scale-down and the next replica starts cold. A startup warning is logged when
the grace is below 360s and the version gate admits a >= beta.33 engine.
Operators wanting fast scale-down set
`fleet.engine_extra_args: ["--graceful-stop-timeout=60s"]` and accept cold
starts.

### Smart checks — affected-only dispatch (WS-3, ADR-078)

`checks.affected_only` (default **false**) enables smart-checks dispatch:
when a push webhook carries a before-SHA, the runner passes
`--since=<before>` to both `dagger check -l` and each `dagger check <name>`
invocation, so only the checks the change affects run. Branch creations
(all-zero before), tag pushes, and PR events fall back to full dispatch.
Requires a >= v1.0.0-beta.33 CLI/engine.

## Operations

- **Provision a token:** create a per-user API token from the UI
  (Settings → API tokens), or via the admin API (`POST /api/v1/tokens/me`).
  Use that token as `DAGGER_CLOUD_TOKEN` / `Authorization: Bearer`.
- **Admit a new Dagger version:** add its `major.minor` to
  `version.allowlist`; bump `version.floor` if needed; restart the
  Supervisor. Engines for that version are created lazily on first lease.
- **Rotate the minting CA:** create a new `supervisor-minting-ca` Secret
  and restart; existing leases keep working until they expire
  (`ca.client_cert_ttl`).
- **Tune the autoscaler:** `fleet.max_replicas_per_version` (cost ceiling),
  `fleet.max_sessions_per_replica` (per-pod density),
  `fleet.replica_idle_ttl` (scale-down aggressiveness),
  `fleet.version_retention` (idle-version GC horizon).
- **Health:** `GET /healthz` and `GET /readyz` on the control port are
  wired to the K8s probes. The supervisor only starts serving after the Raft
  store reaches a clean state (leader/follower with all committed entries
  applied — bounded by `raft.leader_wait_timeout`); until then the pod is not
  Ready. While the Raft state is not clean, the status API and the UI
  Services view report the supervisor as `down` ("raft consensus not clean"),
  never green.
- **Labels on the Raft PVCs (Longhorn recurring jobs):** the chart exposes
  `supervisor.persistence.labels` to attach arbitrary labels to the `db`
  `volumeClaimTemplate`, so every newly created Raft PVC inherits them. On
  Longhorn, a recurring job needs **both**
  `recurring-job.longhorn.io/source: enabled` (marks the volume as a recurring
  job target) and `recurring-job-group.longhorn.io/nobackup: enabled` (selects
  the job group) on the PVC. Set them in your values file, e.g.
  `supervisor.persistence.labels: {recurring-job.longhorn.io/source: enabled,
  recurring-job-group.longhorn.io/nobackup: enabled}`. This is an
  **install-time setting**: the labels live in `volumeClaimTemplates`, which
  Kubernetes treats as immutable, so enabling or changing the map on an
  **existing** release is rejected by the API server
  (`updates to statefulset spec for fields other than 'replicas', ... are
  forbidden`) and the `helm upgrade` fails. For a live release, label the
  already-bound PVCs out-of-band instead (by name, or with
  `kubectl label pvc -l app.kubernetes.io/name=dagger-kubernetes,app.kubernetes.io/instance=<release>`);
  to apply the template labels going forward, recreate the StatefulSet
  (`kubectl delete sts <name> --cascade=orphan`, then `helm upgrade`) or do a
  fresh install. Engine PVCs use the equivalent
  `supervisor.config.fleet.enginePvcLabels`.
- **Quorum loss / bootstrap-Secret recovery (break-glass):** the chart's
  `ValidatingAdmissionPolicy` denies `DELETE` of `<release>-raft-ca` unless the
  requesting identity is listed in
  `supervisor.config.raft.secretCreateGuard.deleteBreakGlassUsers`. The
  documented recovery for a corrupted or lost bootstrap Secret is:
  1. set `deleteBreakGlassUsers: ["<your break-glass admin identity>"]`, run
     `helm upgrade`, wait for the policy binding to update;
  2. delete and recreate the Secret as that identity (or re-run the chart's
     bootstrap path with `supervisor.config.raft.recoveryMode: true` on **one**
     pod only — never on the whole StatefulSet);
  3. unset `deleteBreakGlassUsers` again. Leaving it populated means anyone with
     that identity can start a second cluster by deleting the Secret.
  Disabling `secretCreateGuard.enabled` is *not* the recovery path: it removes
  the ownership check that makes a forged bootstrap visible. Do not do it in
  production, and expect a `NOTES.txt` warning if you do.
- **Snapshots:** a settled keyring rotation is persisted on the leader
  immediately and on followers at their next snapshot (`snapshot_interval`,
  default `10m`). go-raft v1.1.3 adds `Node.SnapshotNow` to force it; on the
  pinned v1.1.2 the supervisor surfaces the snapshot position per node in
  `GET /api/v1/status` (`.raft.last_snapshot_index`) so a lagging follower is
  visible instead of inferred.
- **Backups:** the cache store and telemetry backends use persistent
  volumes. Back up the following PVCs:
  - MinIO PV (S3 cache, image cache, CLI cache)
  - Tempo PV (trace data)
  - Loki PV (log data)
  - VictoriaMetrics PV (metrics data)

---

## Production checklist

- [ ] Set `grafana.adminPassword` to a strong value
- [ ] Use `cert-manager` (`supervisor.dataplane.tls.provider: cert-manager`) for a publicly trusted server certificate (optional; `embedded` is fully auto-provisioned but self-signed)
- [ ] Back up the auto-generated `<release>-minting-ca` and `<release>-raft-ca` Secrets (or set `supervisor.dataplane.tls.caCrt`/`caKey` explicitly to reuse a known CA)
- [ ] Configure persistent storage for all stateful components
- [ ] Change the MinIO root credentials (`minio.rootUser`/`minio.rootPassword`) or set `minio.existingSecret` to a strong pre-existing Secret for production
- [ ] Set appropriate resource requests/limits per component
- [ ] Configure ingress with TLS for the control plane (or expose via the Gateway API, `gateway.enabled`, with `gateway.annotations.cert-manager.io/cluster-issuer` for listener certs — ADR-060)
- [ ] Enable Prometheus ServiceMonitor if using Prometheus Operator
- [ ] Configure object storage (S3/GCS) for Loki and Tempo in production
- [ ] Use external OAuth provider (GitHub) with org restrictions for UI access
- [ ] Rotate tokens regularly
- [ ] Keep `supervisor.replicaCount` odd and `>= 3` (the chart refuses anything else) and leave `podDisruptionBudget.enabled` on, so a node drain can never take the Raft cluster below quorum
- [ ] Leave `supervisor.topologySpread.enabled` on (`topology.kubernetes.io/zone` for multi-AZ clusters) so voters do not share a node
- [ ] Keep `supervisor.config.raft.performanceMultiplier` at `2.0` unless the storage is genuinely slow, and raise `terminationGracePeriodSeconds` together with it
- [ ] Do not leave `supervisor.config.raft.secretCreateGuard.enabled` disabled, and leave `deleteBreakGlassUsers` empty outside a documented quorum-loss recovery
- [ ] Alert on `dagger_kubernetes_raft_leadership_transfer_failures_total` and on `/livez` 503s (wedged Raft goroutine)

---

## Contract drift monitoring

The Supervisor mirrors the Dagger cloud contract. Monitor these files in
the Dagger source tree for breaking changes:

- `core/schema` — `EngineSpec` format returned by
  `POST /v1/engines`.
- `engine/telemetry/cloud.go` — OTLP export configuration.
- `engine/client/client.go` — runner-host negotiation. The experimental
  BuildKit cache-config variable this platform used (`cache` handling in older
  Dagger releases) was removed upstream in 0.21.x; the supervisor no longer
  emits it (warm start is the retained engine PVC).

When any of these change shape, update
[`internal/handler`](../internal/handler) (control handlers and L4 data-plane proxy) and the
[`tests/integration/api_test.go`](../tests/integration/api_test.go) contract tests
accordingly.

---

## Development

```bash
# Build
go build -trimpath -ldflags "-s -w" ./...

# Run unit + integration tests
go test ./...

# Run the dev stack
cd deploy/docker && docker compose up -d --build

# Build the UI (Nuxt 4 static SPA; output is ui/.output/public)
cd ui && npm install && npm run build

# Lint
golangci-lint run ./...

# Run the full CI pipeline locally (Dagger CLI required — see DAGGER.md)
dagger call -m ./dagger --src . ci export --path out
```

Integration tests (`tests/integration/api_test.go`) exercise the full
provision → lease → data-plane flow against stubbed fleet/cache/CA
providers, so they run without a cluster.

### Publishing the image (GHCR)

The local Dagger module builds the root `Dockerfile` (Dockerfile build +
`-h` smoke test) and pushes it to GHCR — see [DAGGER.md](../../DAGGER.md) for
details:

```bash
export GHCR_USERNAME="<github-username>"
export GHCR_TOKEN="<personal-access-token with write:packages>"

# Publish the mutable "last dev version" image:
dagger call -m ./dagger --src . publish \
  --tag dev \
  --registry-username env:GHCR_USERNAME \
  --registry-password env:GHCR_TOKEN

# Same, but run the full quality gate (lint + test -race + UI) first:
dagger call -m ./dagger --src . publish --tag dev --gates=true \
  --registry-username env:GHCR_USERNAME \
  --registry-password env:GHCR_TOKEN

# Anonymous smoke publish to a throwaway registry (no credentials):
dagger call -m ./dagger --src . publish \
  --registry ttl.sh --image smoke/dagger-kubernetes --tag 1h
```

The image dependency normalizes semver tags: `--tag v0.1.0` publishes as
`0.1.0` (no leading `v`); `dev`/SHA/duration tags pass through verbatim. The
`dev` tag is mutable by design (the cluster runs `imagePullPolicy: Always`).
Note that `.github/workflows/release.yml` remains the canonical **release**
path: it publishes semver tags on tag pushes via
`docker/build-push-action`; this Dagger `publish` is the dev/adhoc path.

## License

See [LICENSE](../LICENSE).
