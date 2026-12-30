# Architecture Decision Records — dagger-kubernetes

This directory contains Architecture Decision Records (ADRs) for the
dagger-kubernetes supervisor control plane. Each ADR documents a significant
architectural choice, the alternatives considered, and the rationale for
the decision.

| #    | Title                                                            |
|------|------------------------------------------------------------------|
| 001  | [Mandatory library stack](ADR-001-mandatory-stack.md)            |
| 002  | [net/http to Hertz migration](ADR-002-net-http-to-hertz-migration.md) |
| 003  | [SSE via Hertz native](ADR-003-sse-via-hertz-native.md)          |
| 004  | [Per-version StatefulSet autoscaler](ADR-004-per-version-statefulset-autoscaler.md) |
| 005  | [Embedded minting CA](ADR-005-embedded-minting-ca.md)            |
| 006  | [OCI registry cache backend](ADR-006-oci-registry-cache-backend.md) |
| 007  | [Outbound HTTP clients](ADR-007-outbound-http-clients.md)        |
| 008  | [Prometheus metrics DI](ADR-008-prometheus-metrics-di.md)        |
| 009  | [Clean architecture layering](ADR-009-clean-architecture-layering.md) |
| 010  | [SQLite-backed multi-user RBAC](ADR-010-sqlite-multiuser-rbac.md) |
| 011  | [Engine proxy, CA, and engine.toml config injection](ADR-011-engine-env-ca-config-injection.md) |
| 012  | [MagicCache dashboard — cache stats, services status, GC, and purge](ADR-012-magiccache-dashboard.md) |
| 013  | [Connect-env UI menu](ADR-013-connect-env-menu.md) |
| 014  | [Registry proxy — token control + multi-registry load balancing](ADR-014-registry-proxy-token-loadbalancing.md) |
| 015  | [Raft replaces SQLite](ADR-015-raft-replaces-sqlite.md) |
| 016  | [Raft multi-node TLS + StatefulSet](ADR-016-raft-multinode-tls.md) |
| 017  | [Auth always enforced + multi-provider OAuth](ADR-017-auth-always-enforced-and-multi-provider-oauth.md) |
| 018  | [Pipeline history auto-purge + manual purge](ADR-018-history-purge.md) |
| 019  | [Client disconnect detection](ADR-019-client-disconnect-detection.md) |
| 020  | [Log auto-follow UX](ADR-020-log-autofollow-ux.md) |
| 021  | [Self-hosted pipeline view URL](ADR-021-pipeline-view-url.md) |
| 022  | [OAuth group allowlists + regex group mapping](ADR-022-oauth-group-allowlists-and-regex-mapping.md) |
| 023  | [On-the-fly Dagger CLI provisioning addon](ADR-023-cli-provisioning.md) |
| 024  | [CI integration — nested Dagger step view](ADR-024-ci-nested-steps.md) |
| 025  | [Robust config decoding — extended durations and dot-safe map keys](ADR-025-config-decode-durations-dotted-keys.md) |
| 026  | [Replicated session leases + leader-routed Services](ADR-026-replicated-session-leases.md) |
| 027  | [OAuth group-membership revalidation & token invalidation](ADR-027-oauth-membership-revalidation.md) |
| 028  | [Single global BuildKit cache (tag `cache`)](ADR-028-global-cache.md) |
| 029  | [Raft FQDN-only discovery + NodeLocal DNSCache bypass](ADR-029-raft-fqdn-only-discovery.md) |
| 030  | [Upstream OAuth group display + mapping diagnostics](ADR-030-upstream-oauth-group-display-and-diagnostics.md) |
| 031  | [OAuth `admin_groups` → `RoleAdmin` promotion](ADR-031-oauth-admin-groups-role-promotion.md) |
| 032  | [Engine local-cache purge (per version, live dagql prune)](ADR-032-engine-cache-purge.md) |
| 033  | [Local image cache (Zot on-demand mirror)](ADR-033-local-image-mirror.md) |
| 034  | [Admin image-cache management (list / prune / prune-all)](ADR-034-admin-image-cache-management.md) |
| 035  | [OAuth group-mapping auto-creates missing groups with a default engine limit](ADR-035-oauth-group-mapping-auto-create.md) |
| 036  | [Config-driven project → group mapping](ADR-036-config-project-group-mapping.md) |
| 037  | [Pipeline-view observability — internal-span filtering, service detection, exec logs, trace-scoped engine metrics](ADR-037-pipeline-view-observability.md) |
| 038  | [Pipeline tree drill-down, zoom, and subtree-scoped log search](ADR-038-pipeline-tree-zoom-search.md) |
| 039  | [CI timeout is opt-in, live Dagger output, and live pipeline-view URL](ADR-039-ci-timeout-live-streaming.md) |
| 040  | [Frontend is Nuxt 4 + Nuxt UI v4 (static SPA)](ADR-040-frontend-nuxt4-nuxt-ui.md) |
| 041  | [Per-pod leader-forward proxy (drop label-based leader routing)](ADR-041-per-pod-leader-forward-proxy.md) |
| 042  | [Runner-fleet metrics + storage usage (cAdvisor, 15m rolling window)](ADR-042-runner-fleet-metrics-storage.md) |
| 043  | [Engine (fleet runner) image pulled through the cache mirror](ADR-043-engine-image-via-cache.md) |
| 044  | [Jenkins shared library as a release artifact](ADR-044-jenkins-library-release-artifact.md) |
| 044  | [Pipelines overview updates live via a sentinel-topic SSE stream](ADR-044-pipelines-overview-live-stream.md) |
| 045  | [Server-side JWT revocation via `token_version`](ADR-045-server-side-jwt-revocation-token-version.md) |
| 046  | [Engine image routed through a TLS-terminated mirror ingress](ADR-046-engine-image-via-mirror-ingress.md) |
| 047  | [Surface executed commands (exec spans) in the pipeline view](ADR-047-pipeline-exec-view.md) |
| 048  | [Pipeline metrics recorded during the run (leader-only, trace-tagged)](ADR-048-pipeline-metrics-recording.md) |
| 049  | [OAuth re-login recovery, visible failures, and protected account lifecycle](ADR-049-oauth-relogin-account-lifecycle.md) |
| 050  | [Adopt shared go-raft, go-auth, and go-secguard libraries](ADR-050-adopt-shared-raft-auth-secguard-libraries.md) |
| 051  | [Supervisor & Raft stability hardening](ADR-051-supervisor-raft-stability-hardening.md) |
| 052  | [SemVer pre-releases, Org tenancy, and 1.0-beta engine provisioning](ADR-052-semver-prereleases-org-tenancy.md) |
| 053  | [Device flow, CI OIDC, and Cloud GraphQL](ADR-053-device-flow-ci-oidc-cloud-graphql.md) |
| 054  | [Framed binary otlpstream read-back](ADR-054-otlpstream-readback.md) |
| 055  | [Read-through remote cache service](ADR-055-read-through-remote-cache.md) |
| 056  | [Cloud Checks and multi-forge integration](ADR-056-cloud-checks-multi-forge.md) |
| 057  | [Dagger-native workflows, artifacts, and approvals](ADR-057-dagger-native-workflows.md) |
| 058  | [Organization as root namespace: tenancy, quotas, and storage](ADR-058-organization-root-tenancy-quotas-storage.md) |
| 059  | [GitHub CLI integration: OAuth, sealed tokens, repo claims](ADR-059-github-cli-integration-oauth-sealed-tokens-repo-claims.md) |
| 060  | [Gateway API exposition support (NGINX Gateway Fabric)](ADR-060-gateway-api-exposition.md) |
| 061  | [Dagger changelog support matrix (v0.21.8 → v1.0.0-beta.20)](ADR-061-dagger-changelog-support-matrix.md) |
| 062  | [GitHub org-channel webhook bridge (per-repo hooks)](ADR-062-github-org-webhook-bridge.md) |
| 063  | [Cloud Checks and Workflows stay separate views](ADR-063-checks-workflows-view-separation.md) |
| 064  | [Server-side check → trace correlation](ADR-064-check-trace-correlation.md) |
| 065  | [StatefulSet lifecycle rollout for the shared go-raft library](ADR-065-raft-statefulset-lifecycle-rollout.md) |
| 066  | [A terminal trace status closes still-running spans](ADR-066-terminal-trace-closes-running-spans.md) |
| 067  | [Trace log scoping, verbose records, `ui.encapsulate`, and duration truth](ADR-067-trace-log-leak-encapsulate-duration.md) |
| 068  | [Trace-scoped log window, sliced Loki scans, and timeout ordering](ADR-068-trace-scoped-log-window-and-timeout-ordering.md) |
| 069  | [Bounded fill and honest counts for trace log search](ADR-069-bounded-trace-log-search-fill.md) |
| 070  | [Tempo per-trace size bound and duration truth for oversized traces](ADR-070-tempo-trace-size-and-duration-policy.md) |
| 071  | [go-raft v1.1.2 lifecycle integration (bootstrap, rolling update, self-managed TLS rotation)](ADR-071-go-raft-v1-1-2-lifecycle-integration.md) |
| 072  | [Raft production hardening (verified handoff, forward idempotency, liveness watchdog, quorum guard)](ADR-072-raft-production-hardening.md) |
| 073  | [HA follower→leader forward must not cut slow leader-pinned writes](ADR-073-ha-forward-slow-leader-writes.md) |
| 074  | [Telemetry attribute filtering, bounded trace read path, and honest user signal (exec entrypoint + cache-mount sharing view-model)](ADR-074-telemetry-filtering-and-bounded-read-path.md) |
| 075  | [Webhook enrollment modes (checks / workflows / telemetry)](ADR-075-webhook-enrollment-modes.md) |
| 076  | [Remote-CI telemetry provisioning (GitHub Actions secrets/variables)](ADR-076-remote-ci-telemetry-provisioning.md) |
| 077  | [External PR approval tag and webhook rate limiting](ADR-077-external-pr-approval-tag.md) |
| 078  | [Dagger v1.0.0 compatibility — changelog support matrix (beta.30 → v1.0.0)](ADR-078-dagger-changelog-support-matrix-beta30-1.0.0.md) |
| 079  | [Image cache TTL garbage collector (usage-tracked automatic prune)](ADR-079-image-cache-ttl-gc.md) |
| 080  | [Internet-exposure security resolutions (SEC-001 … SEC-007)](ADR-080-internet-exposure-security-resolutions.md) |
| 081  | [Traefik ingress support — controller flavor, `IngressRouteTCP` passthrough, adaptable timeouts](ADR-081-traefik-ingress-support.md) |
| 082  | [Canonical cache values, deleted dead values keys, and CI features enabled by default](ADR-082-cache-values-canonical-schema-and-ci-defaults.md) |
| 083  | [Shared S3 credentials through MinIO existingSecret](ADR-083-minio-existing-secret-shared-s3-credentials.md) |
| 084  | [Automatic shared-ca → self-signed transport PKI migration](ADR-084-pki-mode-shared-ca-to-self-signed-auto-migration.md) |
