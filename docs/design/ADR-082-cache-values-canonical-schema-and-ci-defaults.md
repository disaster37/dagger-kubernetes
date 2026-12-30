# ADR-082: Canonical cache values, deleted dead keys, and CI features enabled by default

**Status:** Accepted  
**Date:** 2026-12-27

## Context

Three unrelated kinds of drift accumulated in the Helm chart's default values:

1. **Dead keys.** Five `supervisor.config.*` keys were documented but rendered
   nowhere (`cache.s3.accessKey`, `cache.s3.secretKey`, `raft.recoveryMode`,
   `cli.upstream.githubToken`, `forge.webhookSecret`). Setting them was a silent
   no-op, and three of them had *hardcoded* empty counterparts in
   `templates/configmap.yaml` (`access_key`, `secret_key`, `github_token`,
   `webhook_secret`). The credentials are supplied out of band (the
   `engine-s3-auth` Secret → `DAGGER_KUBERNETES_CACHE_S3_*` env vars,
   `DAGGER_KUBERNETES_CLI_UPSTREAM_GITHUB_TOKEN`,
   `DAGGER_KUBERNETES_FORGE_WEBHOOK_SECRET`), and the remaining two keys are
   never rendered by the chart at all.
2. **Confusing cache layering.** `cache.s3.*` is the supervisor's *shared S3
   client* (CLI tarball cache, OTLP archive, workflow artifacts, remote-cache
   storage) but was commented "(CLI cache)"; `cache.remote.*` is the engine's
   *remote content cache* over `/v1/engine` (ADR-055); top-level
   `imageCache.*` is the Zot *Docker/OCI image cache* (ADR-033). Two live keys
   also had misleading homes: `cache.remote.s3EngineEndpoint` (never
   auto-computed, so it rendered empty even when MinIO was bundled) and
   `supervisor.config.imageCache.gc.*` (the supervisor TTL tag pruner of
   ADR-079, sitting next to the unrelated `imageCache.gc.*` Zot blob GC).
3. **Opt-in defaults that hid the product.** `checks.enabled` and
   `workflows.enabled` defaulted to `false` in all three config surfaces, so a
   fresh install silently dropped every forge webhook.

## Decision

### D1 — Delete dead values keys, no aliases

All five keys and their hardcoded render artifacts are removed. No compatibility
alias is added: they had zero consumers in `templates/`, `tests/` and `dagger/`,
so an alias would add a second no-op rather than restore behavior. The Go
app-config keys they named stay alive (consumed from Viper defaults + env), so
the rendered config schema is unchanged: `cache.s3.access_key`,
`cache.s3.secret_key`, `raft.recovery_mode`, `cli.upstream.github_token` and
`forge.webhook_secret` remain valid config keys, supplied out of band.

### D2 — Canonical cache values, renames only where the key is live

| Canonical | Deprecated alias | Rule |
|---|---|---|
| `cache.remote.engineEndpoint` | `cache.remote.s3EngineEndpoint` | Legacy wins when both are set, and `NOTES.txt` warns. |
| `imageCache.ttlGc.{enabled,maxAge,schedule,dryRun}` | `supervisor.config.imageCache.gc.*` | Legacy wins per field, and `NOTES.txt` warns. |

`cache.s3.*`, `cache.remote.*` (other keys) and `imageCache.*` keep their paths;
the fix there is naming/comments, not structure. Dead keys (D1) get no alias.

### D3 — Auto-computed presign host with a fail-fast

`cache.remote.s3_engine_endpoint` resolves as: legacy `s3EngineEndpoint` →
`cache.remote.engineEndpoint` → the supervisor's own S3 endpoint
(`cache.s3.endpoint`, else the bundled MinIO Service
`<minio>.<namespace>.svc:<port>`). An empty resolution while
`cache.remote.enabled=true` fails the render:

```
cache.remote.enabled requires an S3 endpoint: set supervisor.config.cache.s3.endpoint
or supervisor.config.cache.remote.engineEndpoint, or enable the minio subchart
```

The value is `host[:port]` only — the scheme stays `cache.s3.useSSL` — matching
the Go client (`s3_remotecache.go`: empty endpoint falls back to the storage
client; a different endpoint gets its own presign client). Upgrade impact: the
effective behavior is identical, but the ConfigMap changes once, so a single
rollout makes the presign host explicit.

### D4 — `checks` and `workflows` enabled by default, independently

`checks.enabled` and `workflows.enabled` flip to `true` together in
`deploy/helm/dagger-kubernetes/values.yaml`, `config/loader.go` and
`config/config.app.yaml.sample` (CONTRIBUTING requires the three to stay in
sync). Explicit `false` in any of them remains a kill switch per feature. The
dependency analysis is one-directional: the checks→workflows bridge
(`OnChecksSucceeded`) returns early while workflows are disabled, so
`checks=true, workflows=false` is a supported combination; both features share
the runner image default, the pull-secret fallback, the namespace resolution and
the already-unconditional Job/Secret RBAC, so no RBAC or NetworkPolicy change is
needed.

### D5 — Foreign runner namespaces fail closed

Both `checks.namespace` and `workflows.namespace` must equal the release
namespace while `supervisor.serviceAccount.clusterScope=false`, because the
namespaced Role cannot create Jobs (or per-run Secrets) elsewhere. The chart
fails the render in that case. The Go loader intentionally does NOT duplicate
the check: it cannot know the ServiceAccount's RBAC scope, and a cluster-scoped
deployment (`clusterScope=true`, a ClusterRole granting Jobs and Secrets
cluster-wide) may legitimately dispatch runner Jobs in another namespace, so
rejecting a foreign namespace at load time would break a documented, supported
configuration. Disabled features may name any namespace.

## Consequences

- One rollout on upgrade (ConfigMap checksum) for the auto-computed presign
  host; no behavior change for engines.
- Fresh installs dispatch checks and workflows from the first webhook; the blast
  radius stays bounded by the namespaced Role, the per-run token model and the
  NetworkPolicy defaults, and the kill switches are documented.
- Operators who still set `s3EngineEndpoint` or
  `supervisor.config.imageCache.gc` keep working, with a deprecation warning.
- The chart's values files are duplicate-key clean (a new test enforces it); the
  only remaining duplicate literal is inside the vendored
  `openldap` → `ltb-passwd` archive, which the parent never enables and which is
  allowlisted rather than patched.
- Vendored chart archives are out of scope; `imageCache.dedupe` stays off (Zot
  rejects dedupe on the S3 driver without a remote DB).

## Update 2026-12-30 — MinIO existingSecret

ADR-083 adds a second supported credential source for bundled MinIO:
`minio.existingSecret` references a pre-existing Secret directly from MinIO,
the supervisor and the Zot mirrors, while the explicit
`minio.rootUser/rootPassword` mode keeps rendering `engine-s3-auth`. This does
not restore the dead `cache.s3.accessKey/secretKey` values removed by D1 and
does not render credentials into the ConfigMap.
