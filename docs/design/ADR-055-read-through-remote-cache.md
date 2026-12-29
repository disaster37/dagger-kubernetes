# ADR-055: Read-through remote cache service (beta.28 protocol, `engine.json` config channel)

**Status:** Accepted — rewritten 2026-11-28 after the first live enablement failed  
**Date:** 2026-10-20 (original), 2026-11-28 (rewrite)

## Context

Dagger Cloud provides a shared remote cache over `GET /v1/engine` so engines
reuse values and layers across pods, restarts and nodes. This platform
implements a self-hosted equivalent.

The first implementation (October 2026) was wired against a home-grown,
one-directional `{"type":…,"data":…}` snake_case protocol and a
`/etc/dagger/engine.toml` config file. A live enablement attempt on
2026-11-28 showed both assumptions were wrong:

1. **Config channel.** Dagger engines read their own settings from
   `/etc/dagger/engine.json` (`engine/config.LoadDefault()` →
   `DefaultConfigPath()`), decoded with `DisallowUnknownFields` and fatal on
   error. `engine.toml` is BuildKit's config (`--config`), never read for
   `remoteCache`/`registries`/`logLevel`. The repo's `[remoteCache]` URL and
   registry mirrors were therefore silently ignored.
2. **Protocol.** Dagger **v1.0.0-beta.28** `engine/remotecache/protocol` frames
   every message as `{"id":N,"re":M,"type":"…","body":{…}}` with camelCase
   bodies, and both sides send requests. `export`, `upload`, `merge` and
   `offer` are service→engine requests; their `exported`/`uploaded`/`merged`/
   `offered` replies are correlated by `re`. The repo's codec matched no
   Dagger release: the engine greeted, received an uncorrelated reply and timed
   out (`hello: context deadline exceeded`).
3. **Availability.** `engine/remotecache` does not exist at any `0.19`/`0.20`/
   `0.21` release (including `0.21.12`), nor at `v1.0.0-beta.2/5/10/15`; it
   first appears at `beta.19`, and its beta.28 file set (`lookup.go`, `pack/`)
   is the one this service targets. Serving one codec to every 1.0 beta is not
   safe.

## Decision

### D1 — `engine.json` is the config channel, rendered per engine version

The supervisor renders the subset of `engine/config.Config` it manages:
`logLevel` (`"debug"` for `fleet.engine_debug`), `registries`
(`mirrors` + `http: true`), and `remoteCache.url`. Each render is stored in the
fleet-wide ConfigMap `dagger-engine-config` under **one key per engine
version** (`engine-<sanitized-version>.json`, e.g. `engine-v0.21.12.json`), and
each StatefulSet projects **only its own key** onto `/etc/dagger/engine.json`
via `KeyToPath{Key: <that key>, Path: "engine.json"}`, next to the image-pull
auth secret.

A single shared `engine.json` key was the original design and is a bug: the
ConfigMap is re-rendered on every `EnsureStatefulSet(version)`, so the last
provisioned version wins. A 0.21.x pod restarting after a beta.28 provision
then mounted a render carrying `remoteCache` and exited fatally
(`DisallowUnknownFields`). Per-version keys make every StatefulSet's mount
independent of provision order.

Key naming: characters outside the ConfigMap key alphabet
(`[-._a-zA-Z0-9]`) are replaced, and when that rewrite is lossy a short digest
of the raw version is appended, so two distinct tags can never collide on one
key. Keys are **never pruned**, even after a version's StatefulSet is gone: a
prune would race a concurrent acquire (which writes the key before creating the
StatefulSet) and a missing projected key leaves a pod unmountable. The leak is
bounded in practice — one key of a few hundred bytes per engine version ever
provisioned — and is preferable to an unmountable pod. An empty render writes
no key. The ConfigMap projection is **not** `Optional`: a missing key leaves
the pod in `ContainerCreating` with a `couldn't find key` event instead of
silently falling back to another version's render.

Because the engine's decode is fatal on unknown fields, `remoteCache` is
rendered **only** when `domain.Parse(version).Compare(Parse("v1.0.0-beta.28")) >= 0`.
The gate is a capability threshold, never `Major >= 1`: `beta.10`/`beta.15`
have no `RemoteCache` field, so a major-only gate would crash those pods at
config load. Unparseable/custom tags fail closed (no `remoteCache`).

`fleet.engine_log_format` is supervisor-only: the engine hardcodes its text
formatter, so it is not rendered.

### D2 — Implement the beta.28 protocol exactly

`internal/domain/remotecache.go` defines the envelope and every body with the
upstream JSON tags. Bundles are stored and replayed as opaque dagql
`ValueBundle` JSON; digests stay strings because `domain` is stdlib-only.

The connection is a per-connection state machine
(`internal/service/remotecache_conn.go`):

- two independent ID spaces, each starting at 1; `re` names the request a
  message answers (`re == 0` = not a reply), and `pending` is keyed by `re`;
- engine requests: `hello`, `open`, `settle`, `claims`, `lookup`, `renew`;
- service requests: `export`, `upload`, `merge`, `offer`;
- `hello` must be welcomed before any service request; a duplicate `hello` is
  answered with `error`; a `settle` for an older period with
  `error{"stale settle"}`;
- the service selects the **parts** an export must capture: telemetry's
  `dagger.io/cache.parts` / `dagger.io/cache.parts.sizes`
  (`engine/telemetryattrs/attrs.go:869-884`, stamped in `core/telemetry.go:436-448`)
  name each entry's complete part addresses (e.g. `{"part":"fs"}`,
  `{"part":"execMeta"}`, `{"part":"mount:/src"}`). `export.outputs` carries
  those addresses, minus `metadata` (configuration that already travels in the
  bundle's record). This is required, not optional: `Export.Outputs` is what
  makes the engine capture a part's bytes
  (`engine/remotecache/protocol/protocol.go`: "Export asks the engine for the
  values of some of its entries, by number, and the selected parts' bytes").
  Without it the bundle carries records and zero outputs
  (`outputs=0 layers=0 blob_bytes=0`), so a container's filesystem never
  reaches S3 and the next engine re-executes the pipeline;
- it uploads the bundle's outputs' layer blobs via presigned PUTs, grouping
  blobs ≤ `cache.remote.pack_max_member_bytes` (default 4 MiB) into one upstream
  `dagger-pack v1` object and presigning the larger blobs as standalone
  objects. The engine marshals `snapshots.ExportLayer` with default Go field
  names, so the descriptor is `Descriptor` (capital), not `descriptor`; the
  parser accepts both and reads the shared top-level layer list as well as each
  output's inline chain (`dagql.ShareChainLayers`). Packs are produced on the
  wire; `offer` (placing parts on the engine's own entries) is the only request
  the service never sends. **Every** export that produced a bundle is answered
  with an `upload`, even when it carries no blobs: the engine holds the
  bundle's chains until `Upload`, so staying silent fails the export after its
  pause window.

Read path: a `lookup` miss that the index knows is answered `lookedUp` with
`status: "merging"`, a reserved `merge` id and `parts: "complete"`, then a
`merge` request carrying the stored bundle and `lookup` = the engine lookup id.
`renew` answers with a presigned GET address (the pack object's address when the
member lives in a pack, so the engine ranges inside it).

Write path: after `settle` (and on a reconnect that arrives `settled`), the
leader exports the cache entries it learned from the engine's OTLP cache
evidence (`dagger.io/engine.cache` + `dagger.io/cache.result.id` +
`dagger.io/dag.digest`), stores each bundle in S3 and the index, then sends
`upload` with presigned PUTs for the bundle's layer blobs. An engine reconnected
already settled is idle, so it can be asked immediately.

### D3 — Transport and auth

- `/v1/engine` is served on the control listener and shares the route table
  with the internal listener (port + 2).
- The engine dials with `Authorization: Basic base64(orgEngineToken+":")`.
  The handler resolves the identity through `AuthService` and derives the
  namespace from `Identity.OrgID`; it never uses user membership or
  `X-Dagger-Org`.
- A follower relays the upgrade to the leader's **internal service hostname**
  (`hostOnly(server.internal_control_url)`, internal port), forwarding the
  Authorization header, so the minting-CA leaf's SAN matches. The minting-CA
  internal leaf already carries the internal control host's bare, `.svc` and
  `.svc.<clusterDomain>` forms.
- The engine ingress names the control Service in
  `nginx.org/websocket-services` (F5 NGINX Ingress Controller) alongside the
  community controller's long read/send timeouts. Remote cache stays disabled
  by default.
- Keepalive matches upstream: 64 MiB read limit, 15 s service ping, pong
  deadline 3× the interval, close code `4001` when the per-heartbeat
  `auth.Resolve` finds the token revoked.

### D4 — Isolation, quota and index

- Namespace = org ID (`per_org`) or `_shared` (deprecated `shared` mode); the
  index and S3 prefix are per namespace.
- The `bbolt` index remains rebuildable and is checkpointed to S3; GC runs on
  the leader every `cache.remote.gc_interval`.
- `cache.remote.workers` bounds concurrent export→upload chains through a
  semaphore; each service request has a 30 s timeout.
- A `read-only` connection (`X-Dagger-Cache-Mode: read-only`, kept for future
  clients) welcomes, answers `lookedUp` with `notStored`, and never exports,
  uploads or merges.
- Presigned URLs are signed for `cache.remote.s3_engine_endpoint` and never
  against an engine-supplied host. Their expiry is `cache.remote.ttl` capped at
  the 7-day SigV4 maximum (MinIO rejects longer expiries, which broke every
  container upload once layers were actually selected). Tokens and signed URLs
  are never logged; logs carry digests and counts only.

## Consequences

- Registry mirrors and `debug` work on every engine release again; the remote
  cache works on `>= v1.0.0-beta.28` and is inert (no dial) below it.
- **Pinned protocol.** Any engine bump requires re-verifying the new tag's
  `engine/remotecache` file set and `engine/config.Config` fields before
  moving `engineRemoteCacheMinVersion`.
- **Telemetry dependency.** The write path learns roots from OTLP cache
  evidence; without it the service can still serve read hits but its own
  exports stay empty. The engine sets `Telemetry.EngineEvents` when the remote
  cache is on and exports session spans with the cache attributes.
- **Presign host.** If `s3_engine_endpoint` differs from the host engines dial,
  uploads/downloads fail at the engine while the service reports healthy;
  documented as an operator caveat. The Helm chart now derives the value
  (`cache.remote.engineEndpoint`, legacy alias `s3EngineEndpoint`, else
  `cache.s3.endpoint` / the bundled MinIO Service) and fails the render when
  `cache.remote.enabled` resolves to an empty endpoint — an empty presign host
  used to render silently (ADR-082).
- **Log format is not configurable** on the engine; `engine_log_format` remains
  a supervisor-side value only.

## Finding — container roots, image-shipped entries, and the `outputs` contract

Live beta.28 (`856a3dac`) validation of a simple `container from alpine
with-exec` pipeline logged, for every export:

```
remote cache export roots=4 skipped=2 skipped_gone=1 skipped_refused=1
  skipped_roots="[1:refused 131474:gone]" records=3 held=0 outputs=0
  layers=0 blob_bytes=0
```

Three independent causes:

1. **Root 1 (`Query.container`, result id 1) is refused by design.** The
   engine's pre-warmed Go SDK bundle includes the container constructor as a
   dependency of its shipped `golang.Container.from` result, so the result
   carries an image holding. `RemoteCacheAdapter.Export` skips it with
   `SkipRefused` / `dagql.ErrFromImage`
   (`engine/server/remote_cache_protocol.go:102-105`;
   `dagql/cache_image_content.go:211-229`). Every engine built from the image
   has that entry, so it must not be centralized. This is not a bug and needs no
   service change; the service still learns and serves its recipe from earlier
   runs (the live span showed `cache.hit.remote=true` for it).
2. **The container's value parts were never requested.** The service sent
   `outputs=[]`, and the engine captures only the selected outputs
   (`engine/server/remote_cache_protocol.go:108-133`;
   `dagql/cache_value_capture.go:827-896`). The bundle therefore carried three
   records and no outputs/layers, so S3 held metadata only; after an engine
   replacement every lookup for the pipeline's entries answered `not_stored`
   and `withExec` re-executed. Telemetry for the same run reported the parts
   to select — root 131472 `{"part":"fs"}` at 8,470,528 B, root 131473
   `{"part":"execMeta"}` at 16,384 B and `{"part":"fs"}` at 8,740,864 B
   (`dagger.io/cache.parts` / `dagger.io/cache.parts.sizes`). Selecting them
   makes the engine report `outputs=2 layers=1`.
3. **The layer descriptor was parsed with the wrong key.** The engine marshals
   `snapshots.ExportLayer` (untagged) as `{"Descriptor":{"digest","size"}}`;
   the service read `descriptor` and found zero blobs even after outputs were
   selected, so it asked for no upload. It also returned without sending
   `Upload` at all when it had no blobs, while the engine holds the bundle's
   chains until `Upload` — the export then failed 20 s later with
   `the engine gave up its remote-cache work after its last session ended`.
   Both are fixed: the parser accepts the engine's casing (and shared-layer
   indices), and every bundle-bearing export is answered with an `upload`.

D2 now selects those parts on every export. The remaining root-1 refusal is an
upstream design property of OSS beta.28, not a limitation the platform can or
should work around.

**Residual (beta.28 protocol timing).** A `lookup` answered `merging` does not
block the engine's call: it evaluates the call and receives the merge
asynchronously (`engine/remotecache/lookup.go:44-99` only logs the answer). In a
minimal single-shot CLI pipeline the merge can lose that race by ~100 ms, so
the first `withExec` after an engine replacement still executes even though the
merge then commits (`records=5 roots=4 committed=true stale=0`); a call
evaluated later in the session hits the merged row. A bundle that carries held
rows from the previous engine is refused as stale on a fresh one
(`records=2 held=2 committed=false stale=2`); the protocol expects the service
to answer that with an unmerged `upload` and re-ask the roots, which this
service does not implement yet. Neither loses data: the parts are stored and
merged; only the first post-replacement call's hit is timing-dependent.

## Alternatives considered

- **Render `engine.toml` for mirrors only** — rejected: proven unread by the
  engine for `registries`; the live symptom was silently ignored mirrors.
- **Gate remote cache on `Major >= 1`** — rejected: `beta.10`/`beta.15` have
  no `RemoteCache` field and the engine exits on the unknown key.
- **Serve beta.19/20 codecs too** — rejected: different, smaller file set and
  the service targets beta.28's `lookup`/`pack` flow.
- **Keep the legacy snake_case codec** — rejected: it matches no Dagger
  release; 0.21 has no remote cache to be compatible with.
