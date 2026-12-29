# ADR-081: Traefik ingress support — per-block controller flavor, data-plane TLS passthrough via `IngressRouteTCP`, adaptable timeouts

- **Status:** accepted
- **Date:** 2026-12-29
- **Deciders:** dagger-kubernetes maintainers
- **Relates to:** [ADR-046](ADR-046-engine-image-via-mirror-ingress.md),
  [ADR-060](ADR-060-gateway-api-exposition.md),
  [ADR-080](ADR-080-internet-exposure-security-resolutions.md)

## Context

The chart's Ingress exposition targets the NGINX controllers only: the
control-plane and mirror Ingresses carry hardcoded
`nginx.ingress.kubernetes.io/*` (community) and `nginx.org/*` (F5) annotations,
and the data-plane mTLS passthrough is limited to the community
`ssl-passthrough` annotation or the F5 `TransportServer` CRD. The community
ingress-nginx project is EOL, and Traefik v3 is a widely deployed
alternative that needs first-class support:

- Traefik **terminates** TLS at the ingress by default and **verifies backend
  certificates against system roots** — a naive Traefik Ingress 502s against
  the control plane, whose internal SNI serves a minting-CA-signed leaf
  (the same problem ADR-060 solved for Gateway API with a
  `BackendTLSPolicy` reading the `<fullname>-minting-ca-bundle` ConfigMap).
- Traefik's standard-Ingress provider has **no TLS-passthrough annotation**;
  the only Traefik-native passthrough is the `IngressRouteTCP` CRD with
  `tls.passthrough: true` and a `HostSNI` match. The data plane terminates
  mTLS itself (client-cert verification), so passthrough is mandatory there.
- Traefik evaluates **TCP routers before HTTP routers** on the same
  entrypoint: a data `HostSNI` colliding with an HTTP host would silently
  hijack control-plane traffic into the data plane.

Implementation-time verification against the Traefik source (v3.3–v3.8.3)
established hard version minimums that shape the design:

| Feature | Traefik >= | Evidence |
|---|---|---|
| `ServersTransport` `rootCAs` ConfigMap/Secret refs | **v3.4** | `rootCAs []RootCA` added in v3.4; v3.3- has only the deprecated Secret-only `rootCAsSecrets`, and the unknown field is silently pruned by the API server |
| `IngressRouteTCP` `spec.ingressClassName` | **v3.7** | field added 2026-01-14; older versions silently prune it (CRD routers were picked up regardless of class anyway) |
| Per-router `router.respondingtimeouts.*` Ingress annotations | **v3.8** | `RouterIng.RespondingTimeouts` added after v3.7.x; on v3.4–v3.7 the paerser decode fails with "field not found" and the kubernetesIngress provider **skips the entire Ingress** ("Failed to parse annotations") — a silent outage, not an inert annotation |
| Traefik duration grammar | Go `time.ParseDuration` units only | paerser `types.Duration`: suffix-less digits = seconds, else `time.ParseDuration` — **no `d`/`w` units**; the CRD `forwardingTimeouts` pattern is `^([0-9]+(ns|us|µs|ms|s|m|h)?)+$` |

Also verified: the Ingress `spec.tls` section only provides certificates to
Traefik — it does **not** enable TLS on the router, so
`traefik.ingress.kubernetes.io/router.tls: "true"` must be rendered explicitly;
entrypoint `transport.respondingTimeouts.{read,write,idle}Timeout` (defaults
60s/0s/180s) are static controller config with no per-Ingress equivalent; and
the v3.8 router rule "readTimeout must not be longer than writeTimeout when
both are set and writeTimeout > 0" (Traefik disables the router otherwise).

## Decision

**D1 — Per-block `controller` flavor key; default render unchanged.**
`ingress.controller` and `imageCache.registryIngress.controller` accept
`"nginx"` (default) or `"traefik"`. Per-block keys (not one global switch)
match the existing per-block `className` pattern and allow mixed setups
during migrations. With `"nginx"` the templates render exactly today's
annotations — the default render is asserted unchanged by
`TestRenderedDefaultHasNoTraefik` and the CI matrix `forbid` entries.
User-supplied `annotations` maps keep working and always merge last.

**D2 — Data-plane passthrough: `dataIngress.passthroughVia: "ingressRouteTCP"`.**
Renders a `traefik.io/v1alpha1` `IngressRouteTCP` with `tls.passthrough: true`
(no `secretName` — no termination), an exact ``HostSNI(`<dataIngress.host>)``
match (never a wildcard), and the `<fullname>-data` Service backend. Fail-closed
validations: the host must be non-empty, contain no wildcard (`*`) or backtick,
and differ from every HTTP host
(`ingress.hosts[]`, `gateway.control.host`, `gateway.data.host`,
`imageCache.registryIngress.host`) — the TCP-router-precedence hijack guard
(a wildcard `HostSNI(`*`)` would match every TLS host on the entrypoint, and a
backtick would break out of the Traefik rule expression);
the `traefik.io/v1alpha1` API must be declared (offline renders pass
`--api-versions traefik.io/v1alpha1`); `passthroughVia` must be one of the
three known values (a typo previously rendered nothing after the
`data-ingress.yaml` gate tightening from `ne` to `eq`). `sessionTimeout` is
inert in this mode (Traefik passthrough does not idle-cut established TCP
connections) and is documented as such. cert-manager caveat identical to
`transportServer` mode: no data Ingress renders, so use `dataCert.enabled`
with a DNS-01-style solver.

**D3 — HTTP routes stay on the standard Ingress (annotation mode).**
Control plane and mirror keep `networking.k8s.io/v1` Ingress +
`traefik.ingress.kubernetes.io/*` annotations. Rejected: rendering
`IngressRoute` (HTTP CRD) — it would duplicate the `ingress.hosts[].paths[]`
schema with Host/PathPrefix matcher translation, require the `kubernetesCRD`
provider cluster-wide, and break cert-manager ingress-shim. CRDs are rendered
only where Traefik has no Ingress-provider equivalent: data-plane passthrough
(`IngressRouteTCP`) and backend transport verification
(`ServersTransport`).

**D4 — Adaptable timeouts, with the per-router annotations opt-in.**
Router-level knobs (`entryPoints`, `middlewares`, `priority`, `tlsOptions`,
`certResolver`, `backendScheme`) render as annotations. The per-router
`readTimeout`/`writeTimeout` annotations render **only when
`*.traefik.routerTimeouts: true`** (default false) — deviating from a
render-by-default design because verification showed that on Traefik
v3.4–v3.7 those annotations make the provider skip the whole Ingress. When
not rendered, the entrypoint static timeouts apply (operator prerequisite,
documented + NOTES.txt warning: raise `idleTimeout` for long-lived
`/v1/engine` WebSockets, `readTimeout` for large OTLP batches). Defaults when
enabled: control `readTimeout: "3600s"` / `writeTimeout: "0s"` (a finite
writeTimeout is a total cap that cuts SSE streams; it does not apply to
hijacked WebSockets), mirror `"300s"`/`"0s"`. Backend connection timeouts
live on the `ServersTransport` (`dialTimeout`/`responseHeaderTimeout`/
`idleConnTimeout`, Traefik defaults `30s`/`0s`/`90s`). All Traefik-facing
durations are validated at render time against the Go-only grammar (no
`d`/`w`, no unitless except the literal `"0"`) — values Traefik would reject
fail the render instead of silently breaking routing. The v3.8
readTimeout ≤ writeTimeout rule is enforced at render time too.

**D5 — Backend transport: `ServersTransport` trusting the minting CA (secure
default).** When `ingress.controller == "traefik"` and
`ingress.traefik.serversTransport.enabled` (default **true**), the chart
renders a `ServersTransport` with `serverName` defaulting to
`<fullname>-control.<namespace>.svc` (the internal SNI the supervisor serves
the minting-CA leaf for — same default as `gateway.control.backendTLS`),
`insecureSkipVerify: false`, and `rootCAs` referencing the
`<fullname>-minting-ca-bundle` ConfigMap (key `ca.crt`, supervisor-synced,
rotation-safe), referenced from the control Service via
`service.serverstransport: "<ns>-<name>@kubernetescrd"`. This is the Traefik
twin of the ADR-060 `BackendTLSPolicy`. `insecureSkipVerify: true` remains an
explicit opt-in with a NOTES.txt warning. The mirror transport is opt-in
(default false) and requires an explicit `rootCAName` (no default CA).
Requires Traefik >= v3.4 (documented; Helm cannot detect the controller
version at render time, so the prerequisite is carried by docs + NOTES.txt
rather than a silent fallback). CA-rotation caveat: the bundle ConfigMap is
updated at runtime by the supervisor; whether a given Traefik version watches
referenced ConfigMaps and rebuilds the transport must be confirmed on the
target version — if not, a Traefik restart is required after rotation (the
chart cannot checksum a runtime-updated ConfigMap).

**D6 — Fail-closed validation helper.** `dagger-kubernetes.validateTraefik`
(invoked from every template that renders ingress/service resources)
fails the render on: bad `controller`/`passthroughVia` enums; a Traefik CRD
mode without the `traefik.io/v1alpha1` capability; a data-host collision,
empty/wildcard/backtick host in `ingressRouteTCP` mode; any invalid Traefik
duration; empty
`entryPoints`; bad `rootCAKind`; missing `rootCAName` where required;
readTimeout > writeTimeout (both set, writeTimeout > 0).

**D7 — Mirror ingress Traefik flavor.** `imageCache.registryIngress.controller:
"traefik"` renders the Traefik router annotations on the mirror Ingress and
`service.serversscheme` (`https` iff `imageCache.tls.enabled`) **only on the
targeted mirror Service** (the `registry.dagger.io` preset slug) — other
mirror Services stay untouched. New generic escape hatches:
`service.control.annotations`, `service.data.annotations`,
`imageCache.registryIngress.serviceAnnotations` (merged after the
chart-rendered annotations).

**D8 — NetworkPolicy: documentation only.** The default `controlFrom`/
`dataFrom` already admit a Traefik controller in any namespace; operators who
tighten the lists must add the Traefik namespace/pod selector (documented in
values comments, chart README, docs/README.md security notes).

**D9 — Chart version 0.1.1 → 0.2.0** (new backwards-compatible feature;
default render unchanged). No application Go code and no
`config/config.app.yaml.sample` change: exposure is entirely chart-level and
the URL helpers reuse the existing `ingress.*`/`dataIngress.*`/
`imageCache.registryIngress.*` knobs.

## Consequences

- Traefik v3 becomes a supported ingress controller for all three HTTP
  exposition blocks plus the data-plane passthrough, with secure defaults
  (backend verification against the minting CA, passthrough preserving
  end-to-end mTLS).
- Version minimums are documented, not render-enforced (Helm cannot detect
  the controller version): `ServersTransport` rootCAs >= v3.4,
  `IngressRouteTCP` ingressClassName >= v3.7, per-router timeout annotations
  >= v3.8 (opt-in). The timeout annotations default OFF precisely because
  rendering them on older versions silently unroutes the control plane.
- The data host must be dedicated (validated); SNI-less clients cannot match
  the passthrough router (Dagger CLI/engines send SNI).
- Mixed nginx/Traefik setups are possible per block during migrations; the
  data plane has exactly one passthrough resource at a time (enum).
- Rollback is a plain `helm rollback` (all resources are Helm-managed and
  namespaced); the Traefik CRDs themselves are cluster-wide and not
  Helm-managed — their removal is a separate operator action.
- Live validation on a Traefik cluster (kind e2e pattern) remains an
  operator/orchestrator step; the home cluster does not run Traefik, so the
  §6 mandate is satisfied there by the asserted unchanged default render.
