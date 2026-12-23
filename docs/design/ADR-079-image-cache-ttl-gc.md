# ADR-079: Image-cache TTL garbage collector (usage-tracked automatic prune)

**Status:** Accepted  
**Date:** 2026-12-23

## Context

The local image cache (ADR-033) runs one Zot pull-through mirror per upstream
registry. ADR-034 gave operators an explicit admin prune
(`POST /api/v1/image-cache/prune`, `/prune-all`) and stated clearly: *"there is
no TTL — invalidation is explicit via prune"*. Issue #84 asks for the opposite:
an automatic mechanism that prunes images from the cache when they have not
been used for some delay — "a kind of garbage collector the last usage
tracking".

The OCI Distribution v2 API has **no "last accessed" concept**. Zot serves
cached tags indefinitely once synced (`manifestCheckInterval: -1s` — cached
tags are authoritative). The only observable activity signals without changing
Zot's configuration are:

| Signal | Source | Detects |
|---|---|---|
| **Digest change** | `GET /v2/<repo>/manifests/<tag>` → `Docker-Content-Digest` | Re-push of a tag (new image version) |
| **Manifest `created` timestamp** | OCI config `created` field | Recently built images |
| **First appearance in catalog** | `GET /v2/_catalog` + `GET /v2/<repo>/tags/list` | First pull (cache miss → sync → cached) |
| **Pull counts** | Zot metrics `zot_repo_downloads_total{repo=...}` | Actual pulls — requires enabling Zot `extensions.metrics` (not rendered by the chart) |

## Decision

### D1 — Usage-tracking model: Raft-FSM-persisted observation log

Track per-`mirrorID/repo:tag` usage records in the Raft FSM
(`fsmState.imageCacheUsage`, keyed by `mirrorID\x00repo\x00tag`). Each GC scan
observes the current state of every tag and updates activity timestamps. A tag
is a prune candidate when its `lastActivityAt` is older than `max_age`.

Activity signals (any fires → `lastActivityAt = now`):

1. **First seen**: tag appears in the catalog for the first time →
   `firstSeenAt = lastActivityAt = now` (the built-in grace period: the first
   run after enabling never prunes).
2. **Digest change**: current manifest digest ≠ recorded digest → re-push
   detected → `lastActivityAt = now`.
3. **Recent build**: manifest OCI config `created` timestamp within `max_age` →
   `lastActivityAt = now` (protective: never prune freshly-built images).

A tag still present with the same digest and an old `created` only refreshes
`lastSeenAt`; idle time accumulates. Tags whose age is unknown (no usage record
and no parseable `created` timestamp) are **skipped, never pruned**
(conservative). Usage records for tags that disappear from the catalog are
deleted after each complete mirror walk, bounding FSM growth.

This requires **zero Zot configuration changes** and reuses the existing
`DistributionClient` (extended with `ManifestCreated`, which reads the OCI
config blob). True pull-based tracking (Zot metrics) is future work; the
activity-signal abstraction leaves a clean integration point.

### D2 — Config shape: `image_cache.gc.*` mirroring `history.gc.*`

```yaml
image_cache:
  gc:
    enabled: false       # master switch; disabled by default (opt-in)
    max_age: "168h"      # 7d — prune tags with no activity for this long (min 1h)
    schedule: "1h"       # background sweeper interval
    dry_run: false       # true = report candidates without deleting
```

Mirrors `history.gc.{enabled,max_age,schedule}` (ADR-018) exactly, plus
`dry_run` for safe rollout. Validation rejects `enabled: true` with
`max_age <= 0`, `schedule <= 0`, `max_age < 1h`, or no configured mirrors.

### D3 — Leader-only execution

The GC sweeper runs **only on the Raft leader** (unlike history GC, which runs
everywhere). Rationale: the GC performs destructive deletes against external
systems (Zot mirrors); running it on multiple nodes would cause duplicate
delete attempts and conflicting usage-record writes. It uses the
`StartGCSweeper(ctx, isLeader)` pattern from `WorkflowService`.
Usage-record writes go through Raft (replicated to all nodes), so followers
have consistent read state for the status endpoint.

### D4 — Service architecture: extend `ImageCacheService`

The GC methods (`RunGC`, `StartGCSweeper`, `GCRules`, `GCStatus`) are added to
the existing `service.ImageCacheService` (exposed to the handler as the
separate `domain.ImageCacheGC` interface) rather than creating a parallel
service — the existing service already owns the mirror config, client factory,
prune worker pool, and sentinel errors. Runs are serialized with a mutex; a
concurrent run returns `ErrImageCacheGCRunning` (mapped to 409).

### D5 — Admin API

- `GET /api/v1/image-cache/gc` — GC rules + last run summary + usage-tracking
  stats (tracked tag count, oldest activity).
- `POST /api/v1/image-cache/gc/run` — manual trigger; body
  `{mirror_id?, dry_run?}` (empty = all mirrors, configured dry_run). Both
  admin-only; the POST is leader-forwarded automatically.

### D6 — Metrics

- `dagger_kubernetes_image_cache_gc_run_total{status,mirror}` — run outcomes.
- `dagger_kubernetes_image_cache_gc_pruned_total{mirror}` — pruned manifests.
- `dagger_kubernetes_image_cache_gc_candidates{mirror}` — candidate count from
  the last run.

## Known limitation

An old image that is pulled frequently but never re-pushed (e.g.
`alpine:3.18` pulled daily for months) will eventually be pruned because no
activity signal fires — the OCI Distribution API cannot observe pulls without
Zot metrics. Operators who need pull-accurate tracking must enable Zot
`extensions.metrics` (future work). The blast radius is limited: the GC is
opt-in, supports `dry_run`, enforces a `max_age >= 1h` floor, protects
recently-built images via the `created` timestamp, resets activity on re-push,
and Zot re-syncs a pruned image from upstream on the next pull (pull-through
cache self-heals).

## Alternatives considered

| Alternative | Rejected because |
|---|---|
| **Zot metrics-based pull tracking** (`zot_repo_downloads_total`) | Requires enabling Zot `extensions.metrics` (chart change + scraping infra); per-repo granularity only. Documented as future work. |
| **Zot access-log parsing** | Fragile (log format dependency), no structured per-tag query API. |
| **Zot GraphQL API** (`LastUpdated`, `PushTimestamp`) | Requires `extensions.search`; `LastUpdated` is push-time, not pull-time — same limitation with more infrastructure. |
| **In-memory-only usage tracking** | Lost on restart (all tags become "first seen" → GC never prunes until `max_age` elapses again); divergent across HA nodes. |
| **Blind age-based prune (no usage tracking)** | Would prune frequently-pulled old images immediately; no grace period; no activity reset on re-push. |
| **Supervisor-side pipeline image-reference tracking** | Requires parsing trace data for image references; fragile; digest-referenced images cannot be mapped to tags. |
| **Separate `ImageCacheGCService`** | Duplicates mirror config, client factory, and prune logic already in `ImageCacheService`. |
| **Run GC on all nodes (like history GC)** | Destructive external deletes would be attempted by every node; conflicting usage-record writes. |

## Consequences

- Cached images now expire automatically when `image_cache.gc.enabled` is true;
  operators must choose `max_age` deliberately and validate with `dry_run`
  first.
- The Raft FSM grows by one ~200-byte record per tracked tag (bounded by the
  catalog caps: 1000 repos × 1000 tags per mirror); stale records are cleaned
  after each complete walk.
- ADR-034's "no TTL" statement is superseded by this ADR: invalidation is now
  explicit (prune) **or** automatic (TTL GC), both admin-controlled.
- UI support landed as the follow-up: the admin `/image-cache` page renders a
  GC panel (`ui/app/components/ImageCacheGCPanel.vue`) on top of
  `GET /api/v1/image-cache/gc` and `POST /api/v1/image-cache/gc/run` — status
  tracking (rules, dry-run badge, last/next run, tracked tags, last-run
  summary with per-mirror breakdown) plus a manual trigger with mirror
  selector and tri-state dry-run override behind a destructive-aware confirm
  dialog. GC configuration remains file/Helm-driven; the panel never edits
  `image_cache.gc.*`.
