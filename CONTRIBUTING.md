# Contributing to dagger-kubernetes

## Tooling & Dependencies

| Purpose        | Library                          |
|----------------|----------------------------------|
| CLI framework  | `github.com/urfave/cli/v2`       |
| Configuration  | `github.com/spf13/viper`         |
| Logging        | `github.com/sirupsen/logrus`     |
| HTTP server    | `github.com/cloudwego/hertz`     |

## Code Style

### String formatting
**Never concatenate strings with `+`.** Use `fmt.Sprintf` for all string composition.

```go
// WRONG
name := "engine-" + version + "-" + instanceID

// RIGHT
name := fmt.Sprintf("engine-%s-%s", version, instanceID)
```

### Error handling
Wrap errors with `fmt.Errorf` using `%w`:

```go
if err != nil {
    return nil, fmt.Errorf("generate CA key: %w", err)
}
```

Import order: stdlib, blank line, third-party (Viper / logrus / hertz), blank line, project packages. Managed by `goimports` with local prefix `github.com/disaster/dagger-kubernetes`.

### Logging (logrus)
Initialize a `*logrus.Logger` with structured fields. Pass loggers via constructor injection.

```go
import "github.com/sirupsen/logrus"

func NewLogger(level, format string) *logrus.Logger {
    logger := logrus.New()
    if strings.EqualFold(format, "text") {
        logger.SetFormatter(&logrus.TextFormatter{
            TimestampFormat: "2006-01-02T15:04:05.000Z07:00",
            FullTimestamp:   true,
        })
    } else {
        logger.SetFormatter(&logrus.JSONFormatter{
            TimestampFormat: "2006-01-02T15:04:05.000Z07:00",
        })
    }
    lvl, err := logrus.ParseLevel(level)
    if err != nil {
        lvl = logrus.InfoLevel
    }
    logger.SetLevel(lvl)
    return logger
}
```

Use structured fields with `WithFields` and `WithError`:

```go
logger.WithFields(logrus.Fields{
    "control_addr": cfg.Addr,
    "version":      ver,
}).Info("server starting")
```

### HTTP server (hertz)
Use `github.com/cloudwego/hertz` for the HTTP server.

```go
h := server.Default(server.WithHostPorts(cfg.Addr))
h.GET("/v1/engines", handleProvisionEngine)
h.Spin()
```

Prefer `hertz` (cloudwego) for all HTTP concerns.

### SSE / streaming
Use Hertz's native `pkg/protocol/sse` for server-to-client push (no external dep). Replaces WebSocket when communication is server→client only.

```go
import "github.com/cloudwego/hertz/pkg/protocol/sse"
```

### gRPC
Project does not use gRPC. If introduced, use `github.com/cloudwego/kitex`.

### Configuration (Viper)
Config structs use `mapstructure` tags. Every field must have a default set via `v.SetDefault()`. Env vars use `DAGGER_KUBERNETES_` prefix.

```go
type ServerConfig struct {
    ControlAddr string `mapstructure:"control_addr"`
    DataAddr    string `mapstructure:"data_addr"`
}
```

### Dependency injection
All components receive dependencies via constructors. No global state, no `init()` for wiring.

```go
func NewManager(provider Provider, store *Store, cfg ManagerConfig, logger *logrus.Logger) *Manager
```

### HTTP responses
JSON responses via `json.NewEncoder(w).Encode(v)`. Error responses as `{"message": "..."}`.

### In-cluster endpoints must use the `.svc` suffix
When the supervisor is configured to dial an in-cluster remote component — the
Dagger engine registry (`fleet.engine_image_registry`,
`fleet.engine_registry_mirrors`), Loki (`telemetry.loki_url`), VictoriaMetrics
(`telemetry.victoria_url`), or any other cluster-local service — the address
must use the `<service>.<namespace>.svc` form (e.g.
`http://loki.dagger-kubernetes.svc:3100`). Do not use bare service names
(`loki:3100`) or full FQDNs (`loki.<ns>.svc.cluster.local`).

This keeps proxy configuration minimal: when `HTTP_PROXY` is needed on the
supervisor (e.g. to download the Dagger CLI via `cli.upstream`), a single
`.svc` entry in `NO_PROXY` exempts every in-cluster component from the proxy.
Bare names would require one `NO_PROXY` entry per component, and FQDNs tie the
entry to a specific cluster domain.

## Testing

### Coverage target: 100%
Every package must target 100% code coverage. CI enforces this with `go test -coverprofile`. Packages below 100% require explicit justification in the PR.

### Test types required
1. **Unit tests** — Test individual functions, edge cases, error paths. Use table-driven tests.
2. **Integration / functional tests** — Tests that spin up a real server and prove the feature works end-to-end with a real Dagger client or against the Dagger Cloud API contract.

### Test conventions
- Use standard `testing` package (no testify/ginkgo)
- Stub implementations for external dependencies (see `repository.StubProvider`)
- Use `t.Fatalf("describe: %v", err)` for fatal assertions
- `logrus.New()` with `Discard` output for test loggers
- Place integration tests in `tests/integration/` directory; unit tests alongside source in `*_test.go` files

### Running tests
```bash
go test -race -coverprofile=coverage.out -covermode=atomic ./...
go tool cover -func=coverage.out | grep total
```

## Linting
`golangci-lint` v2 with the project's `.golangci.yml`. Must pass before merge.

```bash
golangci-lint run ./...
```

## CI validation (mandatory)

The GitHub Actions workflow (`.github/workflows/ci.yml`) is the merge gate: it
runs the **same Dagger CI pipeline you must run locally**. Any change that
breaks it blocks the PR — do not push first and let CI find it for you.

**Before every push, run the exact command the workflow runs:**

```bash
dagger call -m ./dagger --src . ci export --path out
```

Requirements to mirror CI locally:

- Use the **same Dagger CLI version** as the workflow (see `env.DAGGER_VERSION`
  in `.github/workflows/ci.yml`, currently pinned). Install it with
  `curl -fsSL https://dl.dagger.io/dagger/install.sh | DAGGER_VERSION=<version> sh`.
- The command must **exit 0**. `go test ./...` passing is not enough: the
  pipeline also runs `golangci-lint`, `go vet`, `go test -race -covermode=atomic`,
  the UI build, the binary builds, the Dockerfile smoke test, and the Helm
  lint/template matrix — all inside containers, which is where
  timing-sensitive and environment-dependent failures (e.g. raft cluster
  tests under `-race` on loaded runners) show up.

The CI pipeline is a local Dagger module in `dagger/` (module name `dagger-kubernetes`).
It delegates lint and build to the `golang` module and helm lint to the `helm`
module from `github.com/disaster37/dagger-library-go` (pinned in `dagger/dagger.json`: `golang`/`helm` at `2.0.12`, `image` at `2.0.19`); test,
UI, docker, and the helm template matrix are implemented locally because the
upstream modules cannot express `-race`, the UI build, the Dockerfile smoke
test, or `helm template`. See [`DAGGER.md`](./DAGGER.md) for the full reference.

### Why did my push break CI? The three most common causes

Lint (`golangci-lint run`) is the first pipeline step and the most frequent
source of breakage. The three recurring failures are:

1. **Dead code left after a refactor.** The `unused` linter fails the build on
   any symbol that lost its last call site. When you delete or change a call
   site, delete the now-orphaned helper too — e.g. removing the all-peers
   bootstrap in `internal/repository/raft_store.go` left `withSelf` unused and
   broke CI. After any refactor, grep for the function/type you touched and
   remove every definition with zero remaining references.
2. **A hardcoded port in a new integration test.** `tests/integration/` spins
   up real Hertz servers. A new test that reuses a fixed port (`:18090` …) or
   duplicates a port already used by another test gets *stale-server* failures:
   the previous test's shutdown may still be draining, so the new test's
   requests hit the old server and fail (typically `401`). NEVER hardcode a
   control/data port in a new integration test and never probe-then-close a
   port (`freeAddr`): the freed port can be grabbed by an httptest server or a
   concurrent test binary before the supervisor binds it (Hertz panics if the
   control-plane bind loses that race). Bind the listeners with
   `freeListener(t)` (see `tests/integration/net_helpers_test.go`) and pass
   them via `ServerConfig.ControlListener`/`DataListener`, then shut the server
   down with a timed context in `t.Cleanup`:
   ```go
   t.Cleanup(func() {
       shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
       defer cancel()
       _ = srv.Shutdown(shutdownCtx)
   })
   ```
3. **Assuming a pinned lint version runs.** There is no local golangci-lint
   pin: the `lint` step installs the **latest release** through the Go module
   proxy. Code must pass with the current latest `golangci-lint`; run
   `dagger call -m ./dagger --src . lint` after tooling changes.

```bash
# Full CI pipeline (lint + test + ui + build + docker + helm + jenkins-libs) — what the workflow runs
dagger call -m ./dagger --src . ci export --path out

# Individual functions (useful while iterating)
dagger call -m ./dagger --src . lint
dagger call -m ./dagger --src . test export --path coverage.out
dagger call -m ./dagger --src . ui export --path ui-dist
dagger call -m ./dagger --src . build export --path .
dagger call -m ./dagger --src . docker
dagger call -m ./dagger --src . helm
dagger call -m ./dagger --src . jenkins-libs --version v0.1.0 export --path jenkins-libs-v0.1.0.tar.gz
```

### Jenkins shared library (git submodule)

The Jenkins integration is a git submodule at `ci-integrations/jenkins`
(dedicated repo `disaster37/dagger-kubernetes-jenkins`). Clone with
`git clone --recurse-submodules …` or run `git submodule update --init` after a
plain clone — the Dagger `ci` gate packages that directory and fails with
`ci-integrations/jenkins is empty … (is the submodule initialized? …)` if it is
not materialized. Groovy changes follow a **2-PR workflow**: PR + merge in the
dedicated repo, then bump the pin here
(`git submodule update --remote ci-integrations/jenkins` + commit) in a second PR.

## Project structure
```
cmd/api/             Main server entry point (urfave/cli, binary `supervisor`)
cmd/ci/              CI helper binary (urfave/cli, binary `dagger-kubernetes-ci`)
config/              Viper config loader + config.app.yaml / sample
internal/domain/     Pure entities + interfaces (stdlib only)
internal/service/    Business logic (imports domain, observ)
internal/repository/ Infrastructure implementations (imports domain + drivers)
internal/handler/    Hertz HTTP/SSE/L4 handlers (imports service, repository, domain, observ)
internal/observ/     logrus logger factory + Prometheus metrics (cross-cutting)
dagger/              Local Dagger module — CI pipeline (delegates to dagger-library-go golang/helm)
scripts/             Dev scripts (dagger-kubernetes.sh client wrapper, update-helm-docs.sh)
tests/integration/   Black-box integration tests
docs/design/         Architecture decision records
ui/                  Vue 3 SPA (Vite + TypeScript); embeds via internal/handler/ui-dist/
deploy/docker        Docker Compose dev stack
deploy/helm/         Helm chart
```

## Commit messages
Follow [Conventional Commits](https://www.conventionalcommits.org/):
```
feat(api): add engine provision endpoint
fix(fleet): handle scale-down race condition
test(session): add expiry edge case coverage
```

## Documentation maintenance

Every change that introduces, modifies, or removes a feature, a configuration key, or a design decision must update the corresponding documentation:

- **`config/config.app.yaml.sample`** — Must reflect all config keys, their types, defaults, and a brief comment for each. Always kept in sync with `config/loader.go`. If a new key is added to the config struct, add the corresponding entry with a comment in the sample file.

- **`deploy/helm/dagger-kubernetes/README.md`** — Helm chart documentation covering install, upgrade, dependencies, configuration reference, production recommendations, and storage sizing. Must be updated when:
  - A new subchart dependency is added or removed
  - A new Helm value is introduced or changed
  - Auto-wiring logic changes
  - Production sizing recommendations change

- **`deploy/helm/dagger-kubernetes/values.yaml`** — The canonical default values for the Helm chart. Every `supervisor.config.*` key must match the Viper config struct. Every subchart value exposed must have a comment. Keep comments consistent with `config/config.app.yaml.sample`.

- **`docs/README.md`** — User-facing documentation covering setup, configuration, operations, and CI integrations. Must be updated when:
  - A new feature is added or removed
  - The deployment method changes
  - New ports, endpoints, or services are introduced
  - The architecture diagram needs updating
  - CI integration instructions change

- **`docs/design/`** — Architecture Decision Records (ADRs) must be created for new architectural decisions and updated when existing decisions change. ADRs explain *why* a decision was made, not just *what* was done. Follow the existing `ADR-NNN-title.md` naming convention.

### Files that must stay in sync

These three files define the same configuration schema from different perspectives. They **must** be updated together:

| File | Perspective |
|---|---|
| `config/loader.go` | Go struct definition + defaults |
| `config/config.app.yaml.sample` | Full YAML reference with comments |
| `deploy/helm/dagger-kubernetes/values.yaml` | Helm chart default values |

When adding a config key:
1. Add the struct field + `mapstructure` tag + `v.SetDefault()` in `config/loader.go`
2. Add the key + comment in `config/config.app.yaml.sample`
3. Add the key + Helm template rendering in `deploy/helm/dagger-kubernetes/templates/configmap.yaml`
4. Add the default value + comment in `deploy/helm/dagger-kubernetes/values.yaml`

Outdated docs are a bug. Documentation changes are part of the same PR as the code change.

### Wrapper script sync
`scripts/dagger-kubernetes.sh` and `ci-integrations/gha/dagger-kubernetes.sh` must stay
byte-identical. The copy in `ci-integrations/gha/` exists so the GitHub Actions
composite action (`ci-integrations/gha/action.yml`) can invoke it from its own
directory. When editing one, copy it verbatim to the other and verify with
`cmp scripts/dagger-kubernetes.sh ci-integrations/gha/dagger-kubernetes.sh`.

## PR checklist
- [ ] `dagger call -m ./dagger --src . ci export --path out` exits 0 locally (same command as `.github/workflows/ci.yml`, same pinned Dagger CLI version)
- [ ] No dead code left behind: every removed call site has its helper/function removed (`unused` lint passes — grep your touched symbols for zero remaining references)
- [ ] New integration tests hand `freeListener(t)` listeners to `ServerConfig.ControlListener`/`DataListener` (no hardcoded or probe-then-close ports) and shut down servers with a timed context
- [ ] In-cluster component URLs (cache registry, loki, victoria, ...) use the `<service>.<namespace>.svc` suffix
- [ ] Tests cover new code (target 100% coverage)
- [ ] Integration test proves feature works with real Dagger client
- [ ] `golangci-lint run ./...` passes (CI runs the latest golangci-lint release — it must pass too)
- [ ] No string concatenation (`+`), use `fmt.Sprintf`
- [ ] Config fields have defaults in `config.Load()`
- [ ] Errors are wrapped with `%w`
- [ ] Logging uses logrus structured fields
- [ ] HTTP uses hertz (cloudwego)
- [ ] CLI uses urfave/cli
- [ ] `config/config.app.yaml.sample` updated if config keys changed
- [ ] `docs/README.md` updated if user-facing behavior changed
- [ ] `docs/design/` updated if architectural decisions changed

## Testing git webhook / CI use cases (issue #91)

Three enrollment modes are supported per repo (see ADR-075): `checks`
(default), `workflows`, `telemetry`. Manual operator validation requires a
deployment (local cluster per `AGENTS.local.md` §6) and a GitHub org where the
operator has admin.

### Repo 1: checks-only (`dagger-kubernetes-test-checks`)
1. Create a private repo with a Dagger module with at least one check.
2. In the UI: org → Integrations → GitHub → claim the repo → set enrollment
   mode = **Checks** → enable triggers (default branch + PR).
3. Push to `main` → webhook → `CheckRunRecord` → K8s Job runs `dagger check`.
4. Fork PR → `waiting_approval` until `/dagger-approve` comment by owner.

### Repo 2: workflows with embedded checks (`dagger-kubernetes-test-workflows`)
1. Create a private repo with `.dagger/workflows/ci.yaml`:
   ```yaml
   name: ci
   on: {push: true, pull_request: true}
   checks: true
   jobs:
     lint: {call: checks:lint}
     build: {call: build:image, needs: [lint]}
   ```
2. Claim repo, set enrollment mode = **Workflows**.
3. Push → workflow run started, NO separate `CheckRunRecord`/check Job.

### Repo 3: remote-CI telemetry (`dagger-kubernetes-test-logs-metrics`)
1. Create a private repo with a Dagger module.
2. Claim repo, set enrollment mode = **Telemetry only**.
3. `POST .../telemetry/provision` (or UI button) to provision GitHub Actions
   secrets/vars. Requires `forge.github.telemetry_provisioning_enabled: true`.
4. Commit the generated `.github/workflows/dagger-telemetry.yaml` (from
   `GET .../telemetry/workflow`).
5. Push → GHA runs Dagger → traces appear in `/pipelines` with origin
   `remote-ci` (enable the "Remote CI" filter checkbox).

### Security validation checklist
- Fork PR from external org → no auto-run; `waiting_approval`.
- External user comments `/dagger-approve` → ignored (not a collaborator).
- Owner comments `/dagger-approve` → run starts, bound to current head SHA.
- Owner approves, then external user pushes new commit → approval invalidated.
- 100 rapid commits → rate limiter returns 429 after threshold.
- Fork PR run → no org/project secrets in the Job env.
