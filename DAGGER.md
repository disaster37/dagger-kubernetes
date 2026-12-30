# Dagger CI

## Overview

The CI pipeline for this repository is a **local Dagger module** in [`dagger/`](./dagger) (module name `dagger-kubernetes`). It delegates lint and build to the [`golang`](https://github.com/disaster37/dagger-library-go) module, helm lint to the [`helm`](https://github.com/disaster37/dagger-library-go) module, and the registry push to the [`image`](https://github.com/disaster37/dagger-library-go) module. **Dependency pins** (each independent, in [`dagger/dagger.json`](./dagger/dagger.json)): `golang` + `helm` at `2.0.12`, `image` at `2.0.19`. Test, UI, docker, and the helm template matrix are implemented locally because the upstream modules cannot express them.

> **Note on the dependencies:** all dependencies load **remotely** from `github.com/disaster37/dagger-library-go`, pinned per-dependency in `dagger/dagger.json`. The formerly vendored copy at `dagger/deps/golang/` **no longer exists** — do not reference it.

| Function | Delegated / Local | Why |
|----------|-------------------|-----|
| `lint`   | Local (in the `golang` module's container) | Upstream `Lint` downloads golangci-lint through the Dagger core GitHub module, which is incompatible with recent engines (OTel import cycle); install the latest release via the Go module proxy instead |
| `build`  | Delegated to `golang` module `Build` ×2 | Upstream handles CGO_ENABLED=0, ldflags, cross-compile |
| `helm`   | Lint delegated to `helm` module; template matrix local | Upstream `Lint` = `helm dependency update` + `helm lint`; no `helm template` support. The local template matrix also covers the three data-plane TLS cases (embedded default, `dataCert.enabled`, `dataIngress.tls.secretName`) plus the external-provider keypair rendering, a `minio.enabled=false` variant that renders the chart without the bundled S3 object store, a subchart-`fullnameOverride` variant that renames tempo/loki/victoria/minio/opentelemetry-collector (in lock step with the `global.daggerKubernetes.serviceNames.*` collector-exporter keys), a `dex.enabled=true` + `openldap.enabled=true` variant that renders the optional Dex/OpenLDAP OIDC subcharts (both disabled by default; the default variant proves they stay out when disabled), and a `dataIngress.passthroughVia=transportServer` + `dataCert.enabled=true` + `imageCache.enabled=true` + `serviceMonitor.enabled=true` variant that asserts the F5 `TransportServer` (`protocol: TLS_PASSTHROUGH`), the cert-manager `Certificate`, the `sessionParameters` idle timeout (`timeout: "24h"`, so the controller's 10m default does not cut long-lived idle engine sessions), and the `app.kubernetes.io/component: supervisor`/`image-cache` labels (proving the supervisor component selector keeps mirror pods out of the supervisor Services/PDB/ServiceMonitor). The default and subchart-rename variants additionally assert URL substrings in the rendered manifests — the default variant covers both the supervisor ConfigMap URLs and the collector's own exporter endpoints under their default Service names, the rename variant the renamed ones — so the matrix proves the auto-wired service URLs follow each dependency's own fullname rules instead of only checking that rendering succeeds; the default variant also asserts the collector config volume maps the `relay` ConfigMap key to `relay.yaml` (so the mounted file matches `--config=/conf/relay.yaml`) and the numeric supervisor Service `targetPort`s (8080/8081/8443); the dex/openldap variant asserts the `dagger-kubernetes-dex` Deployment name appears. Every `helm template` invocation passes `--api-versions admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy` because the Raft bootstrap-Secret admission guard is on by default and fails the render closed without its API (see [ADR-071](./docs/design/ADR-071-go-raft-v1-1-2-lifecycle-integration.md)). The default variant additionally asserts the rendered `checks`/`workflows` runner defaults (`job_image` derived from the supervisor image, empty `job_image_pull_secrets`), that both features render `enabled: true` (they ship on by default; the `supervisor.config.checks.enabled=false`, `supervisor.config.workflows.enabled=false` and both-off variants prove each kill switch stays independent), and that `cache.remote.s3_engine_endpoint` is auto-computed from the bundled MinIO Service instead of rendering empty. Two remote-cache endpoint variants cover the precedence rules: an external-S3 variant (`minio.enabled=false` + `cache.remote.enabled=true` + `cache.remote.engineEndpoint=s3.example.com:9000`) and a deprecated-key variant (`cache.remote.s3EngineEndpoint` alongside the canonical key, which the deprecated key wins). An `imageCache.ttlGc` variant proves the TTL tag pruner's new values path still renders `image_cache.gc` (`enabled: true` + `max_age: "24h"`). Two Gateway API variants ([ADR-060](./docs/design/ADR-060-gateway-api-exposition.md)): a full NGINX Gateway Fabric stack (`gateway.enabled=true` + control/data/mirror/dex hosts + `dataCert` + the `registry.dagger.io` mirror + `imageCache.tls`) that asserts the `Gateway` (`gatewayClassName: "nginx"`), the `TLS` `Passthrough` listener, `HTTPRoute`/`TLSRoute`/`BackendTLSPolicy`, the NGF `ClientSettingsPolicy`/`ProxySettingsPolicy`/`SnippetsPolicy` (`context: "stream.server"`, `value: "proxy_timeout 24h;"`), and the gateway-precedence URLs (`public_url` from `gateway.control.host`, `data_hostname` from `gateway.data.host`, `external_addr` from `gateway.registryMirror.host`, the data `Certificate` SAN, and the control `BackendTLSPolicy` hostname); and a shared-Gateway variant (`gateway.create=false` + `gateway.parentRef` + `gateway.nginxPolicies.enabled=false`) that asserts the routes attach to the existing `shared-gw` Gateway in `gateway-system` and, via the variant `forbid` list, that no `Gateway` or `SnippetsPolicy` and no non-GA `gateway.networking.k8s.io/v1alpha2` route leaks into the render; a third variant sets `gateway.allowedRoutes.namespaces.from=Selector` and asserts the rendered listener selector block (`from: Selector`, `matchLabels:`, `gateway: shared`). The Gateway variant additionally asserts the GA `TLSRoute` (`apiVersion: gateway.networking.k8s.io/v1\nkind: TLSRoute`), the control `BackendTLSPolicy` Core `ConfigMap` ref (`kind: "ConfigMap"` + `name: "dagger-kubernetes-dagger-kubernetes-minting-ca-bundle"`, the bundle the supervisor syncs via `ca.minting_ca_configmap`), the mirror `BackendTLSPolicy` ref (`ConfigMap/mirror-ca`), and — via `forbid` — that no `gateway.networking.k8s.io/v1alpha2`/`v1alpha3`/`v1beta1` resource renders; the default variant asserts the rendered `<release>-minting-ca-bundle` ConfigMap name and its `ca.minting_ca_configmap` wiring. An image-cache streaming variant (`imageCache.enabled=true` plus the `registry.dagger.io` preset) asserts the rendered Zot `config.json` contains `"stream": true`, `"maxConcurrentStreams": 512`, `"writeTimeout": "30m"`, `"manifestCheckInterval": "-1s"` and `"manifestCheckTimeout": "10s"`, that the mirror pod carries a `checksum/zot-config` annotation (so ConfigMap-only changes roll the Deployment), and — via `forbid` — that the incompatible `"maxRetries": 3` is not rendered. The default variant also asserts the raised Tempo per-trace bound (`max_bytes_per_trace: 32000000`, `tempo.tempo.overrides.defaults.global`) renders into the Tempo config. Three Traefik variants ([ADR-081](./docs/design/ADR-081-traefik-ingress-support.md)): a control-plane variant (`ingress.controller=traefik` + `ingress.className=traefik` + TLS host/secret) that asserts the Traefik router annotations (`traefik.ingress.kubernetes.io/router.entrypoints`, `router.tls: "true"`), the `ServersTransport` CRD trusting the minting-CA bundle (`- configMap: "dagger-kubernetes-dagger-kubernetes-minting-ca-bundle"`), and the control Service `service.serversscheme`/`service.serverstransport` annotations, and — via `forbid` — that no NGINX annotation and no per-router `router.respondingtimeouts` annotation (opt-in behind `ingress.traefik.routerTimeouts`, Traefik >= v3.8 only) leaks; a data-plane passthrough variant (`dataIngress.passthroughVia=ingressRouteTCP`) that asserts the `IngressRouteTCP` (`apiVersion: traefik.io/v1alpha1`, `passthrough: true`, exact ``HostSNI(`data.example.com`)`` match) and — via `forbid` — that neither a `TransportServer` nor an `ssl-passthrough` Ingress renders; and a mirror variant (`imageCache.registryIngress.controller=traefik` + `imageCache.tls.enabled`) that asserts the mirror router annotations and the targeted mirror Service `service.serversscheme: "https"`. Every `helm template` invocation also passes `--api-versions traefik.io/v1alpha1` so the Traefik CRD variants render offline; the default variant's `forbid` list (`traefik.ingress.kubernetes.io`, `traefik.io`, `IngressRouteTCP`, `ServersTransport`) proves no Traefik resource leaks without an explicit opt-in. A transport-PKI variant (`supervisor.config.raft.tls.pkiMode=shared-ca`) asserts the rendered `pki_mode` value, the only knob the supervisor's automatic shared-ca → self-signed migration needs ([ADR-084](./docs/design/ADR-084-pki-mode-shared-ca-to-self-signed-auto-migration.md)). |
| `test`   | Local (in the `golang` module's container) | Upstream hardcodes flags (no `-race`, `-vet=off`); `-race` requires CGO, provided by the module's debian-based image. Runs `go test -race -timeout 15m -coverprofile=coverage.out -covermode=atomic ./...` — the explicit `-timeout 15m` exceeds Go's default 10m package timeout so the ~8m integration package and slower remote runners do not flake |
| `ui`     | Local | Local Nuxt 4 + Nuxt UI v4 build + Node harnesses (`auth-regression`, `span-tree`, `log-preferences`, `image-cache-gc`; upstream has no UI support) |
| `docker` | Local | Upstream has no Dockerfile support |
| `publish` | Delegated to the `image` module `Build`+`Push` (build container injected) | Build/push to GHCR |

**Base images:** the pipeline never overrides the images the dependency
modules provide — `build` delegates to the `golang` module; `lint`, `test`,
and `jenkins-libs` run in that module's own container
(`Golang.Container()`); and `helm` uses `Helm.HelmContainer()`. Only the
local UI build uses its own image (`node:22-alpine`), and `docker` builds
the repository's `Dockerfile`.

## Prerequisites

- **Dagger CLI** `0.21.8` (pinned in CI via `DAGGER_VERSION`; newer versions may work).
- A running **Docker daemon** (Dagger uses it as the build engine).
- `--x-release` through the `dagger-kubernetes-ci` wrapper requires an
  installed CLI **>= 0.21.8**: earlier CLIs drop
  `_EXPERIMENTAL_DAGGER_RUNNER_HOST` on the re-exec and fall back to a local
  engine, so the wrapper rejects that combination with a clear error. The
  pinned CI CLI (0.21.8) is the minimum; pass `--engine=…` to opt out of the
  supervisor driver entirely.
- An **initialized submodule**: `git submodule update --init` (the `ci` gate
  packages `ci-integrations/jenkins`, which is a git submodule).

Install the CLI:

```bash
curl -fsSL https://dl.dagger.io/dagger/install.sh | DAGGER_VERSION=0.21.8 sh
```

The installer places the binary in `./bin` by default (override with
`BIN_DIR=/some/dir`); add it to your `PATH` or invoke it as `./bin/dagger`.

## Full CI

```bash
dagger call -m ./dagger --src . ci export --path out
```

Outputs:

| Path | Contents |
|------|----------|
| `out/bin/supervisor` | Supervisor binary |
| `out/bin/dagger-kubernetes-ci` | CI helper binary |
| `out/coverage.out` | Go test coverage profile |
| `out/jenkins-libs-dev.tar.gz` | Jenkins shared-library release artifact (dev build; packaging proof on every run — not uploaded by `ci.yml`) |

## Individual functions

| Function | Command | Returns |
|----------|---------|---------|
| `lint` | `dagger call -m ./dagger --src . lint` | golangci-lint stdout |
| `test` | `dagger call -m ./dagger --src . test export --path coverage.out` | `coverage.out` file |
| `ui` | `dagger call -m ./dagger --src . ui export --path ui-dist` | `.output/public/` directory (runs `npm ci`, the Node harnesses `tests/auth-regression.mjs`, `tests/span-tree.mjs`, `tests/log-preferences.mjs`, `tests/image-cache-gc.mjs`, `typecheck`, `build`, then `tests/workflow-dispatch-modal.mjs` — a Playwright/Chromium headless check of the `/workflows` dispatch dialog against the generated SPA, which self-SKIPs when no browser is installed) |
| `build` | `dagger call -m ./dagger --src . build export --path .` | `bin/` directory with both binaries (the returned directory already contains `bin/`, so export to `.`) |
| `docker` | `dagger call -m ./dagger --src . docker --version dev` | built `Container` (`--version` optional: baked into the UI footer via the `APP_VERSION` build arg; empty = `unknown`) |
| `helm` | `dagger call -m ./dagger --src . helm` | (no return value; fails on error) |
| `publish` | `dagger call -m ./dagger --src . publish --tag dev --registry-username env:GHCR_USERNAME --registry-password env:GHCR_TOKEN` | image reference + digest (string) |
| `jenkins-libs` | `dagger call -m ./dagger --src . jenkins-libs --version v0.1.0 export --path jenkins-libs-v0.1.0.tar.gz` | deterministic `tar.gz` of the `ci-integrations/jenkins` submodule (repo `disaster37/dagger-kubernetes-jenkins`, `vars/` at the archive root) |

## Publishing the image (GHCR)

```bash
export GHCR_USERNAME="<github-username>"
export GHCR_TOKEN="<PAT with write:packages>"

# Publish the mutable "last dev version" image:
dagger call -m ./dagger --src . publish \
  --tag dev \
  --registry-username env:GHCR_USERNAME \
  --registry-password env:GHCR_TOKEN

# Same, but run the full quality gate (lint + test -race + UI) first:
dagger call -m ./dagger --src . publish --tag dev --gates=true \
  --registry-username env:GHCR_USERNAME --registry-password env:GHCR_TOKEN

# Anonymous smoke publish to a throwaway registry (no credentials):
dagger call -m ./dagger --src . publish \
  --registry ttl.sh --image smoke/dagger-kubernetes --tag 1h
```

Flags:

| Flag | Required | Default | Meaning |
|------|----------|---------|---------|
| `--tag` | yes | — | Image tag (`dev`, `v0.1.0`, git SHA, …) |
| `--registry` | no | `ghcr.io` | Bare registry host (no scheme) |
| `--image` | no | `disaster37/dagger-kubernetes` | Repository path (no registry host) |
| `--registry-username` / `--registry-password` | for GHCR | none (anonymous) | Credentials as Secrets; pass **both** or neither |
| `--gates` | no | `false` | Run Lint + Test + Ui before pushing |

Secrets are passed with the `env:` prefix (`env:GHCR_USERNAME`), which resolves
the value from the local environment without printing it. The PAT needs the
`write:packages` scope.

**Semver normalization:** the `image` module normalizes semver tags —
`--tag v0.1.0` publishes as `0.1.0` (leading `v` stripped). Non-semver tags
(`dev`, `1h`, a git SHA) pass through verbatim. `release.yml` pushes
`ghcr.io/…:<ref_name>` from the raw release tag (repo tags carry no `v`); it
stays the canonical release path, `publish` is the dev/adhoc path.

**UI footer version:** both paths bake the version into the UI footer through
the Dockerfile's `APP_VERSION` build arg (→ `NUXT_PUBLIC_APP_VERSION` at UI
build time). `publish` passes `--tag` verbatim (so `dev` images show `dev`);
`release.yml` passes the release tag (so a chart release shows its version,
e.g. `0.0.9`). Manual `docker build` without the arg falls back to `unknown`.

**Mutable tags:** `dev` and `latest` are mutable by design — the cluster runs
`imagePullPolicy: Always` and expects re-publishes under the same tag. Treat
published semver tags as immutable (GHCR does not enforce this).

## Jenkins libs artifact

`jenkins-libs --version <version>` packages **only** the `ci-integrations/jenkins`
submodule (repo `disaster37/dagger-kubernetes-jenkins`, `vars/` at the archive
root) into `jenkins-libs-<version>.tar.gz` (version is validated to be
filesystem/shell-safe; `release.yml` passes the release tag, `ci` uses `dev`).
The source is selected with `.WithoutFile(".git")`, which strips the submodule's
`.git` pointer file so the artifact stays deterministic across clones. The build
runs in the `golang` module's own container (the `golang` image resolved from the repository's `go.mod`) with GNU `tar`
`--sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner` piped through
`gzip -n`, so identical input yields a byte-identical archive. On release
(`release: created`), the `publish-jenkins-libs` job in `release.yml` builds
the artifact and uploads it to the GitHub release with `gh release upload`.

Jenkins global shared libraries are **SCM-only** — there is no native
tar.gz/URL retriever, so the artifact cannot be plugged directly into JCasC.
JCasC instead points its `modernSCM` git retriever at the dedicated repository
`disaster37/dagger-kubernetes-jenkins` (no `libraryPath`); the artifact is the
filesystem-extraction fallback for that consumption: see the Jenkins section in
[`docs/README.md`](docs/README.md) and
[ADR-044](docs/design/ADR-044-jenkins-library-release-artifact.md).

## Direct module usage (bypassing local module)

The dependency modules can be called directly at their pinned tags. Because the
repo root has no Go files, `--main` is required:

```bash
dagger call -m github.com/disaster37/dagger-library-go/golang@2.0.12 --src . ci --main ./cmd/api --out bin/supervisor export --path .
```

> **Caveat:** upstream `test` runs without `-race` (hardcoded flags). The local module's `Test` is used instead for parity with the original CI. Upstream `Build` omits `-trimpath` (release builds still use the Dockerfile / `release.yml` path, unaffected).

The upstream `helm` module:

```bash
dagger call -m github.com/disaster37/dagger-library-go/helm@2.0.12 --src deploy/helm/dagger-kubernetes lint
```

## Raft StatefulSet E2E job

`.github/workflows/ci.yml` also defines a `raft-e2e` job (kind + pinned
kubectl/Helm, real supervisor image, real chart) that runs
`go test -tags e2e ./tests/e2e/...`. It is a **required merge gate** and runs
on every PR: the completion plan (`§2`, Task 7) blocks downstream merge on the
real-Kubernetes matrix, so the job is unconditional. The harness resolves the
cluster's real kube-dns ClusterIP (`supervisor.dns.nameserver`) and disables
unrelated chart dependencies (minio/telemetry/grafana/CLI) so the supervisor
pods start on any conformant cluster. The E2E test itself skips with an
explicit reason when `KIND_E2E != 1` (local runs without the toolchain), and
E2E-7 skips when `E2E_PREVIOUS_CHART_DIR` is absent — enabling it with the
tagged previous chart is a recorded release-approval precondition, never a
silent pass. On failure the job exports current and previous pod logs via
`kind export logs` plus a full `kubectl get pods -A` snapshot as an artifact.

E2E-10 and E2E-11 add the zero-outage write proofs from ADR-072: E2E-10 runs a
continuous 250 ms group create+delete loop through the control Service during
`kubectl rollout restart` and asserts 0 failed writes plus no orphan
`e2e-write-*` groups after quiesce; E2E-11 force-kills the leader pod
(identified via `GET /api/v1/status` → `raft.leader_id`, not pod labels) and
asserts a new leader within ~6 s (3× election timeout at
`performanceMultiplier: 2.0`) with 0 write failures outside the explicitly
defined election window. Both scenarios authenticate as the first-boot admin
(password read from the generating pod's recovery file before any PVC
replacement) and reach the Service from the runner through a temporary
NodePort patch — the runner cannot route the ClusterIP, and `kubectl
port-forward` would pin a single backend pod and mask the endpoint-propagation
failures these scenarios exist to catch.

## Secrets / env

No secrets are required for CI. `publish` needs a registry username/password for GHCR (passed as `--registry-username env:GHCR_USERNAME --registry-password env:GHCR_TOKEN`; a PAT with `write:packages`). An optional `DAGGER_CLOUD_TOKEN` enables Dagger Cloud trace observability.

## Troubleshooting

- **Engine startup on first run:** Dagger pulls the engine image on the first invocation; subsequent runs are faster.
- **`jenkins-libs` / `ci` fails with "is empty … submodule not initialized":**
  the Jenkins library is a git submodule. Run `git submodule update --init`
  (or clone with `--recurse-submodules`) before `dagger call … ci`.
- **`helm dependency update` needs network:** The chart depends on 8 public Helm charts (see `Chart.yaml`); ensure outbound network access is available. Two of them come from repos that are not Grafana/OTel/Victoria: `dex` from `https://charts.dexidp.io` and `openldap` (community jp-gouin chart — bitnami/openldap was removed from `https://charts.bitnami.com/bitnami`) from `https://jp-gouin.github.io/helm-openldap/` (that repo is archived/read-only, so the pinned 2.0.4 receives no updates; if the fetch ever 404s, vendor the archive); both are condition-gated (`dex.enabled` / `openldap.enabled`, default `false`), but the archives are still fetched on every `helm dependency update`.
- **Collector exporter endpoints are templated in values.yaml:** the
  opentelemetry-collector subchart renders its config through `tpl`, so the
  `{{ include "dagger-kubernetes.otel*Service" . }}` expressions inside
  `values.yaml` resolve to real `<service>.<namespace>.svc` URLs. The CI helm
  matrix (default + rename variants) asserts these endpoints render, so a
  subchart upgrade that drops the `tpl` fails CI.
- **golangci-lint version drift:** there is no pinned golangci-lint anymore: the `lint` step installs the **latest release** through the Go module proxy (the upstream module's GitHub download path is incompatible with recent engines). Code must therefore pass the current latest `golangci-lint`; check with `dagger call -m ./dagger --src . lint`.
- **GHCR push fails with 401/403:** the PAT behind `env:GHCR_TOKEN` needs the `write:packages` scope (and the username must match the token owner). Both credentials must be passed together — see the next bullet.
- **`publish` with only one credential:** the `image` module **silently skips auth** when only one of `WithRegistryUsername`/`WithRegistryPassword` is set; the local module therefore rejects a lone credential up front (`registryUsername and registryPassword must be provided together`). Pass both, or neither for anonymous registries (ttl.sh).
- **Mutable `dev`/`latest` tags:** re-publishing over them is expected (`imagePullPolicy: Always`); do not re-publish a published semver tag.
- **The Raft admission guard is validated by the API server, not just Helm:** the chart's ValidatingAdmissionPolicy must be compiled by a real API server, so the `raft-e2e` job (`go test -tags e2e ./tests/e2e/...`, E2E-12) renders the chart and runs `kubectl apply --dry-run=server` on the policy + binding. Helm renders CEL it cannot compile (the rev-200 `has()` regression), so a chart-only check is not sufficient — see [ADR-072](./docs/design/ADR-072-raft-production-hardening.md).
- **`go test` panics with `DAGGER_SESSION_PORT` unset:** the generated SDK panics at `init()` without a Dagger session, so tests must not import `package main` or `internal/dagger`. Pure logic lives in `dagger/internal/ref` (stdlib only) and runs under plain `go test`.
- **Dependency pins:** dependencies are remote at `github.com/disaster37/dagger-library-go/{golang,helm}@2.0.12` and `.../image@2.0.19`, pinned in `dagger/dagger.json` (`dagger/deps/` no longer exists). Bump each independently; regenerate with `dagger develop -m ./dagger`.
- **UI build is a static Nuxt SPA:** `ui` runs `nuxt generate` with `ssr: false` and returns `.output/public/` (not `dist/`). `app.buildAssetsDir` is pinned to `/assets/` so the Go handler's immutable-cache path (`internal/handler/ui.go`) stays unchanged. The build needs Node `20.19+`/`22.12+`; the module uses `node:22-alpine`.
- **Very large traces can lose their root finish record:** Tempo enforces `max_bytes_per_trace` (5 MB by default) at ingest, search, and compaction, so a several-thousand-span Dagger run can be stored partially and its root finish record dropped. The chart raises the bound to 32 MB (`tempo.tempo.overrides.defaults.global.max_bytes_per_trace`); the default helm variant asserts it renders. This is a protection bound, not a size target — see [ADR-070](./docs/design/ADR-070-tempo-trace-size-and-duration-policy.md).
