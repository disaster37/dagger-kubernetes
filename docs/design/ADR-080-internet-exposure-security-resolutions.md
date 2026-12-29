# ADR-080: Internet-exposure security resolutions (SEC-001 … SEC-007)

- **Status:** accepted
- **Date:** 2026-12-28
- **Deciders:** dagger-kubernetes maintainers
- **Amends:** [ADR-009](ADR-009-clean-architecture-layering.md),
  [ADR-037](ADR-037-pipeline-view-observability.md),
  [ADR-041](ADR-041-per-pod-leader-forward-proxy.md),
  [ADR-053](ADR-053-device-flow-ci-oidc-cloud-graphql.md),
  [ADR-075](ADR-075-webhook-enrollment-modes.md),
  [ADR-076](ADR-076-remote-ci-telemetry-provisioning.md),
  [ADR-077](ADR-077-external-pr-approval-tag.md)
- **Relates to:** [ADR-056](ADR-056-fork-pr-approval-hold.md),
  [ADR-072](ADR-072-raft-production-hardening.md)

## Context

An internet-exposure review of the supervisor found seven classes of finding.
Each one was reachable from a network position that an attacker can realistically
obtain (a fork PR pipeline, a public scrape, a slow client, a webhook replay, a
mis-scoped CI token):

| ID | Finding |
|----|---------|
| SEC-001 | Org-wide long-lived credentials (`dag_` tokens, CI OIDC exchange) reached runner pods, plus an effectively unrestricted GraphQL surface for those credentials |
| SEC-002 | A raw VictoriaMetrics proxy (`/api/v1/metrics`) exposed the whole metrics backend |
| SEC-003 | Fork PR pipelines could be released by REST or an under-scoped forge role, and ran on fleets that carried credentials |
| SEC-004 | Control-listener connections had no timeouts and no concurrency cap (slow-loris / connection flood) |
| SEC-005 | `/metrics` was scraped without authentication |
| SEC-006 | The pod-to-pod internal control listener accepted cert-less clients |
| SEC-007 | Webhook deliveries had no dedup/idempotency state machine, so replays re-ran work |

The constraint throughout was to remove capability rather than add a mode. No
finding is mitigated by a configuration toggle: where the previous design offered
one, the toggle itself is deleted.

## Decision

### SEC-001 — credential model (replaces org-wide tokens)

- **Removed:** the CI OIDC exchange (`POST /v1/oidc`) and `dag_<org>_` org tokens
  (issuance, parse branch, revocation routes, Connect reveal, dispatch, telemetry
  provisioning). A `dag_` bearer now matches no branch and fails closed (401).
- **Added:** least-privilege **service accounts** (`dct_`, `account_type=service`)
  with an explicit scope: `ci` (reviewed CLI downloads + read-only GraphQL inside
  one assigned organization) or `telemetry` (OTLP ingest only, bound to an
  explicit repository allowlist). Accounts carry `service_repos` and
  `assigned_org_id`; both ride the replicated user record, and identity
  resolution re-checks organization membership on every request.
- **Added:** **per-run credentials**. A check/workflow dispatch mints a
  short-lived credential (`ScopedCredential`) for that run only; the server
  stores the SHA-256 hash in the replicated store and the plaintext exists solely
  in the run's own job Secret (`DAGGER_RUN_TOKEN`, also the cloud bearer).
  Fork-run credentials additionally deny `GET /v1/engine` and **every** OTLP
  route (`/v1/traces`, `/v1/logs`, `/v1/metrics`). Lifecycle: the credential
  survives the load phase and repeated loads; a re-dispatch (delivery retry,
  rerun, approval release) revokes the superseded credential and mints a fresh
  one; a run that reaches a terminal state has its credential revoked and its
  stored callback-token hash cleared, so no callback auth path can mutate a
  terminal record. A workflow run is terminal only once **every** job is
  terminal — a fail-fast "failed" run with independent jobs still in flight
  keeps its credential so those jobs can report.
- **Added:** the trusted engine credential `dge_<org>_` is injected only into
  trusted engine pods by the fleet provider. It is never revealed by Connect,
  OIDC, dispatch, telemetry provisioning, an API route or any runbook.
- **Enforcement:** every machine credential is deny-default
  (`machineRouteDenied`, matched on the Hertz route template) and additionally
  passes the `/query` gate below. The denial happens in `resolveIdentity`, before
  the handler runs, so a denied request has no side effect whatsoever.

### `/query` policy for machine credentials

The gate parses the request document and decides on the **operation type plus
every root field selection** (root-level fragment and inline-fragment spreads
included) — never on the operation name. `GetOrgCLINotice` is an operation
*name*; its root selection is `org`, which is what the gate evaluates. The
allowlist is `{user, org, trace, traces, checks, moduleChecks, billingUsage}`;
anything else, any mutation/subscription, an unparsable document, an unknown
operation name or an unknown fragment is refused (fail closed).

A **fork run credential** is additionally scoped resolver-side through
`GraphQLIdentity.RunID/Repo/IsFork`: the `checks` and `moduleChecks` resolvers
return only the credential's own run (`RunID`) of its own repository, and trace
reads (`trace`, `org.traces`) are limited to its own repository. Trusted run
credentials and ci service accounts stay org-scoped — their capability is
already read-only, and they legitimately read the whole assigned organization.
Telemetry service accounts never reach `/query` at all (route allowlist).

### SEC-002 — metrics proxy removed

`GET /api/v1/metrics` (VictoriaMetrics proxy) is deleted along with its handler
and configuration. Trace-scoped engine metrics remain available at
`GET /api/v1/traces/:id/metrics`, which builds PromQL server-side under the
trace-visibility rules.

### SEC-003 — fork PR approval and credential-free fork fleets

- Approval requires a forge-API-verified PR comment tag from a user whose
  permission is in **`{admin, write}`** — **`maintain` is excluded** — combined
  with the payload `author_association` cross-check (`OWNER`/`MEMBER`/
  `COLLABORATOR`). The forge API stays authoritative and fails closed.
- The tag is bound to the **pull request number and the head SHA**: the comment
  must be on the PR, and an approval for another PR or a superseded SHA
  approves nothing. A new head SHA returns to `waiting_approval`.
- **REST approve/rerun are disabled for fork runs**
  (`403 fork runs require a verified PR comment tag`). Machine credentials can
  never approve.
- Fork runs dispatch onto a **dedicated credential-free fork fleet**
  (`<org>-fork` scope): no `DAGGER_CLOUD_TOKEN`, no `engine.json` `remoteCache`
  section, no engine-token Secret. Fork jobs receive no forge/org clone token —
  the public head repository is cloned unauthenticated and a private fork fails
  fast. Fork scope is dedicated even under `fleet.isolation: shared`, so a fork
  run can never land on the trusted fleet.
- **Fork remote cache and all fork OTLP ingest are disabled** (see the telemetry
  section). This is an accepted functional restriction: fork trace IDs and
  repository attributes cannot be bound to the fork's own run, so untrusted
  telemetry cannot be scoped safely. Expected loss: fork-run telemetry,
  including engine-originated telemetry.

### SEC-004 — control-listener resource bounds

Config: `server.control_read_timeout` (60s), `control_write_timeout` (60s),
`control_idle_timeout` (120s), `control_keep_alive_timeout` (120s),
`max_control_conns` (4096). Streaming bodies stay enabled so large OTLP batches
are not buffered before the handler reads them.

The connection cap is implemented as a `net.Listener` wrapper (`guardListener`)
that admits at most `max_control_conns` concurrent connections through a
semaphore (`connGuard`). The wrapper is installed **below** `tls.Server` (the
standard transporter applies TLS per accepted connection, above the listener),
and the control listeners pin the standard transporter explicitly
(`server.WithTransport(standard.NewTransporter)`) because the default netpoll
transporter cannot serve a wrapped listener at all — it requires a real
`*net.TCPListener`. An over-cap connection is closed immediately and counted
(`dagger_kubernetes_control_connections_dropped_total`), and the accept loop
never blocks on the cap: over-cap connections are dropped inline and only the
concrete transient accept errors (`ECONNABORTED`, `EAGAIN`, `EINTR`) are
retried, so the transport's fail-fast accept loop is preserved.

Each admitted connection is wrapped (`guardConn`) and releases its slot exactly
once from `Close` (`sync.Once`), which fires on client disconnect (read error →
`Serve` returns), on a server-side timeout close, on shutdown, and on a
repeated `Close`. Release deliberately does **not** depend on the
per-connection context: the original implementation released from a goroutine
waiting on `context.Done()` wired by `WithSenseClientDisconnection`, and under
the standard transport with TLS — the production control plane — that
registration always failed because `connstate.ListenConnState` receives the
`*crypto/tls.Conn`, which is not a `syscall.Conn`. The context was therefore
never cancelled and one slot leaked per closed TLS connection until the cap was
exhausted and every further connection (including `/livez`) was dropped.

Both control listeners (public, and the internal-only one) get an independent
semaphore with the same cap and its own
`dagger_kubernetes_control_connections_in_use{listener="public|internal"}` gauge
series; the guard is created lazily on the listener path, so no construction
path (including a `Server` built as a struct literal) can silently lose the
cap. A long-lived SSE/OTLP-stream/WebSocket connection correctly holds exactly
one slot for its lifetime and releases it on close.

**First-request bounds (review correction).** Under the pinned standard
transporter, Hertz applies its `ReadTimeout`/`IdleTimeout` only from the
SECOND request on a connection (`pkg/protocol/http1/server.go`:
`if connRequestNum > 1`), and v0.10.5 never applies `WriteTimeout` on the
server side at all; with ALPN disabled by default, even the TLS handshake was
unbounded. A client could therefore hold a slot indefinitely by connecting and
stalling mid-first-request (or before the handshake), and a client could pin a
slot by never reading a streamed response. The wrapper closes both holes:
`guardListener.Accept` installs `control_read_timeout` as an absolute read
deadline covering the TLS handshake plus the whole first request (Hertz
replaces it from the second request on, and hijacked connections — e.g. the
remote-cache WebSocket upgrade — clear it), and `guardConn.Write` bounds every
write by `control_write_timeout` until an upper layer takes over deadline
management. Both bounds are proven by regression tests
(`TestFirstRequestMidHeaderStallReleased`,
`TestFirstRequestPreHandshakeStallReleased`, `TestStalledResponseReaderReleased`)
and by streaming regressions proving a slow first response and an SSE stream
outliving the deadline are unaffected.

**In-use gauge and scrapes (live-proof semantics).** A scrape of the public
`/metrics` endpoint is itself a public control connection: an otherwise-idle
pod reports `dagger_kubernetes_control_connections_in_use{listener="public"}
== 1` — never `0` — while the scrape response is rendered, and returns to `0`
only after the scrape connection closes. A public scrape can therefore never
observe `listener="public" == 0` on itself. Valid per-pod live assertions:

- scrape the public listener (bearer token) and require the exposition to
  report exactly `1` on an idle pod, with repeated sequential scrapes each
  reporting exactly `1` (never accumulating) and
  `dagger_kubernetes_control_connections_dropped_total` unchanged — under the
  slot leak every sequential scrape would report one more;
- or scrape the internal mTLS listener (`control_addr` port + 2, i.e. 8082;
  requires a minting-CA client certificate) and require
  `dagger_kubernetes_control_connections_in_use{listener="public"} == 0`
  (only the `listener="internal"` series includes that scrape itself, as `1`).

### SEC-005 — `/metrics` authentication

`server.metrics_require_auth` defaults to **true**. The endpoint reads the token
from `server.metrics_auth_token_file` on every request (rotation needs no
restart) and compares it in constant time; a missing or unreadable token file
with auth required answers `503` instead of exposing the metric surface. The only
bypass is `s.onInternalListener(c)` — the mTLS-enforced internal listener, whose
client certificate is the authentication. The Helm chart generates a
`<fullname>-metrics-token` Secret (or uses `metricsAuthTokenSecret.name`) and the
ServiceMonitor scrapes with `authorization.credentialsFile`.

### SEC-006 — internal-listener mTLS required immediately

Both listener paths set `tls.RequireAndVerifyClientCert` with
`ClientCAs: mintingCA.CertPool()`; the dynamic provider is constructed with
`clientAuth=true` and every dialer (forward hop, WS dialer, relay) presents a
minting-CA client leaf. There is no optional mode and no configuration key.
A NetworkPolicy restricts the internal listener and Raft ports to supervisor
pods. The Helm chart additionally renders a default-deny NetworkPolicy —
always, with no optional mode — covering supervisor pods with
both policy types:

- **Ingress** — Raft (8081), the internal control port (8082) and the relay
  port (8444) accept traffic only from supervisor pods. The control port (8080)
  accepts same-namespace traffic plus any source the cluster uses for kubelet
  HTTP probes; external ingress is allowed by configuring
  `networkPolicy.controlFrom` (e.g. the ingress controller's namespace). The
  data port (8443) defaults to any source, matching the pre-existing TLS
  exposure decision, and can be narrowed via `networkPolicy.dataFrom`.
  `networkPolicy.extraInternalControlFrom` and `networkPolicy.extraIngress`
  append operator-defined rules.
- **Egress** — supervisor peers on the pod-to-pod ports, same-namespace
  destinations (telemetry collector, registry mirrors, storage, gateway), DNS
  (UDP/TCP 53 to kube-system), the **Kubernetes API** (see the post-DNAT note
  below), and TCP 443 to `networkPolicy.egressCIDRs`
  (default `0.0.0.0/0`, narrowable to the forge/telemetry egress ranges).
  `networkPolicy.extraEgress` appends operator-defined rules.

  **Post-DNAT CNI note:** kube-router evaluates
  egress after DNAT, so the API Service `<VIP>:443` is checked as
  `<node-IP>:6443`; a TCP-443-only allowlist therefore rejected every NEW
  kube-API connection once established connections aged out, and all
  supervisor pods CrashLooped at bootstrap. The chart now renders a dedicated
  kube-API rule allowing both `networkPolicy.apiServer.servicePort` (443, the
  Service VIP port) and `networkPolicy.apiServer.nodePort` (6443, the
  post-DNAT endpoint port) to `networkPolicy.apiServer.cidrs` (default
  `0.0.0.0/0`; an empty list fails the render rather than silently dropping
  API egress). Only the kube-API needs this treatment: same-namespace and
  kube-system Service VIPs DNAT to pod IPs that still match the
  pod/namespace-selector rules, and external destinations are not DNATed.
  Clusters that applied an interim `extraEgress` (TCP 6443) rule
  must remove it and configure `apiServer.cidrs` in the same `helm upgrade`
  (atomic single-object replace: no gap, no duplicate rule).

**Upgrade impact:** the policy can block flows that previously worked
only if the deployment relied on cross-namespace or external sources that the
defaults do not cover — most commonly an external ingress controller reaching
the control port (set `networkPolicy.controlFrom`) or a non-443 egress
destination (extend `egressCIDRs`/`extraEgress`). Per the approved plan there is
no disable key: operators extend the allowlists; the mTLS requirements above
are unaffected. The NetworkPolicy is rendering-
and lint-verified but has not been validated against a live cluster's CNI
implementation.

Because a new required-mode leader rejects cert-less handshakes from old
followers, the upgrade is a **coordinated cutover**: a maintenance window with a
full simultaneous restart of every supervisor pod, ingress drained. There is no
rolling-compatible mixed state, and this ADR states the cost plainly: during the
window, control-plane writes and leader-pinned routes are unavailable, and
in-flight runs may fail and need a rerun. New installations need no cutover.

### SEC-007 — webhook delivery state machine

Each delivery is recorded (`WebhookDelivery`:
`received|dispatched|ignored|failed|failed_permanent`) with `PutIfAbsent`,
`CAS` and `DeleteExpired`, so a replay is a no-op and a transient failure can be
retried a bounded number of times. Classification is pure: project creation,
pending-approval consumption, workflow start, record upsert and forge reporting
all happen only after the dedup gate. Dispatch is idempotent via the
deterministic job name plus `runner.JobStatus`, so a crash after dispatch cannot
duplicate a job. Terminal states are retained for
`checks.webhook_dedup_retention` (72h); a `received` entry older than
`checks.webhook_dedup_processing_timeout` (5m) is retryable.

## Consequences

- **No org-wide credential is reachable from a fork-reachable environment**
  (fork job pods, fork engine pods). Fork pods hold one per-run fork credential
  (own-run callbacks and artifacts, resolver-scoped GraphQL, no cache on any
  path, no OTLP at all) and no other bearer.
- **Operator work increases** for two flows: CI moves to ci service accounts, and
  telemetry tokens are placed manually. Both are documented runbooks rather than
  automated flows.
- **Availability impact**: the mTLS cutover needs a maintenance window; fork runs
  produce no telemetry.
- **Private forks remain unsupported** until an explicitly configured,
  repo-scoped read-only clone credential exists.
- **Raft kind renumbering**: the legacy security format shipped these commands
  as kinds 57-62; the image-cache TTL GC reintegrated with this line took 57/58
  and the security kinds moved to 59-64. The FSM applies a payload-shape
  compatibility shim (`applyLegacySecurityCommand`,
  `internal/repository/fsm.go`): log entries written in the legacy format
  replay with their original semantics, legacy image-cache entries decode
  unchanged, and snapshots — which persist state, not kind numbers — restore
  identically.
- The capability matrix in `docs/README.md` is the operational contract for what
  each credential can do; it is part of this decision, not documentation drift.
