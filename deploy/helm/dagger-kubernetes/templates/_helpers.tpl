{{/* Common helpers for dagger-kubernetes chart */}}
{{- define "dagger-kubernetes.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "dagger-kubernetes.fullname" -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "dagger-kubernetes.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "dagger-kubernetes.labels" -}}
helm.sh/chart: {{ include "dagger-kubernetes.chart" . }}
{{ include "dagger-kubernetes.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "dagger-kubernetes.selectorLabels" -}}
app.kubernetes.io/name: {{ include "dagger-kubernetes.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/* Supervisor-only selection: selectorLabels plus
app.kubernetes.io/component: supervisor, so supervisor Services/PDB/
ServiceMonitor never match the image-cache mirror pods (which carry
app.kubernetes.io/component: image-cache). */}}
{{- define "dagger-kubernetes.supervisorSelectorLabels" -}}
{{ include "dagger-kubernetes.selectorLabels" . }}
app.kubernetes.io/component: supervisor
{{- end -}}

{{- define "dagger-kubernetes.supervisorLabels" -}}
{{ include "dagger-kubernetes.labels" . }}
app.kubernetes.io/component: supervisor
{{- end -}}

{{- define "dagger-kubernetes.namespace" -}}
{{- default .Release.Namespace .Values.namespace -}}
{{- end -}}

{{/* Resolve the Gateway name for Gateway API exposition: the rendered Gateway
when gateway.create is true (gateway.name overrides <fullname>), else the
existing shared Gateway named by gateway.parentRef.name (required). */}}
{{- define "dagger-kubernetes.gatewayName" -}}
{{- if .Values.gateway.create -}}
{{- default (include "dagger-kubernetes.fullname" .) .Values.gateway.name -}}
{{- else -}}
{{- required "gateway.parentRef.name is required when gateway.enabled=true and gateway.create=false" .Values.gateway.parentRef.name -}}
{{- end -}}
{{- end -}}

{{/* Resolve the Gateway namespace: the release namespace when the chart renders
its own Gateway, else gateway.parentRef.namespace (empty = release namespace). */}}
{{- define "dagger-kubernetes.gatewayNamespace" -}}
{{- if .Values.gateway.create -}}
{{- include "dagger-kubernetes.namespace" . -}}
{{- else -}}
{{- default (include "dagger-kubernetes.namespace" .) .Values.gateway.parentRef.namespace -}}
{{- end -}}
{{- end -}}

{{/* Resolve the Dex subchart Service name (honors its fullnameOverride/nameOverride). */}}
{{- define "dagger-kubernetes.dexServiceName" -}}
{{- include "dagger-kubernetes.subchartServiceName" (dict "name" "dex" "values" .Values.dex "release" .Release.Name) -}}
{{- end -}}

{{/* Resolve the node-reachable mirror hostname (image_cache.mirrors[].external_addr,
ADR-046): the Gateway API registryMirror host when gateway exposition is enabled
and the mirror route is on, else the Ingress mirror host when registryIngress is
enabled, else empty. */}}
{{- define "dagger-kubernetes.registryMirrorExternalHost" -}}
{{- if and .Values.gateway.enabled .Values.gateway.registryMirror.enabled -}}
{{- .Values.gateway.registryMirror.host -}}
{{- else if .Values.imageCache.registryIngress.enabled -}}
{{- .Values.imageCache.registryIngress.host -}}
{{- else -}}
{{- "" -}}
{{- end -}}
{{- end -}}

{{/* Resolve the data-plane TLS Secret name (mounted into the supervisor):
gateway.data.tls.secretName when gateway exposition + data are enabled, else
dataIngress.tls.secretName, else empty. */}}
{{- define "dagger-kubernetes.dataTLSSecretName" -}}
{{- if and .Values.gateway.enabled .Values.gateway.data.enabled .Values.gateway.data.tls.secretName -}}
{{- .Values.gateway.data.tls.secretName -}}
{{- else -}}
{{- .Values.dataIngress.tls.secretName -}}
{{- end -}}
{{- end -}}

{{/* True when the registry.dagger.io mirror is exposed through the Gateway:
imageCache enabled + the registry.dagger.io preset + gateway.registryMirror. */}}
{{- define "dagger-kubernetes.gatewayMirrorEnabled" -}}
{{- $preset := index .Values.imageCache.presets "registry.dagger.io" | default dict -}}
{{- and .Values.imageCache.enabled $preset.enabled .Values.gateway.registryMirror.enabled -}}
{{- end -}}

{{/* True when Dex is exposed through the Gateway: dex.enabled + gateway.dex. */}}
{{- define "dagger-kubernetes.gatewayDexEnabled" -}}
{{- and .Values.dex.enabled .Values.gateway.dex.enabled -}}
{{- end -}}

{{/* Render a Gateway listener's allowedRoutes block (namespaces from + optional
selector). The caller re-indents the whole block with `nindent 6`, so the
selector keys use a relative indent of 6. Args (dict): root. */}}
{{- define "dagger-kubernetes.gatewayAllowedRoutes" -}}
allowedRoutes:
  namespaces:
    from: {{ .root.Values.gateway.allowedRoutes.namespaces.from }}
    {{- if eq .root.Values.gateway.allowedRoutes.namespaces.from "Selector" }}
    selector:
      {{- toYaml .root.Values.gateway.allowedRoutes.namespaces.selector | nindent 6 }}
    {{- end }}
{{- end -}}

{{/* Compute a dependency subchart's Service name using that subchart's own
fullname rule (the shared "contains" pattern of grafana/tempo, grafana/loki,
minio, and opentelemetry-collector). Args (dict):
  name    - the subchart's effective Chart.Name (Helm sets .Chart.Name to the
            Chart.yaml alias when one is declared)
  values  - the subchart's values dict (e.g. .Values.tempo, .Values.minio)
  release - the release name
*/}}
{{- define "dagger-kubernetes.subchartServiceName" -}}
{{- $values := .values | default dict -}}
{{- if $values.fullnameOverride -}}
{{- $values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .name $values.nameOverride -}}
{{- if contains $name .release -}}
{{- .release | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .release $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "dagger-kubernetes.tempoServiceName" -}}
{{- include "dagger-kubernetes.subchartServiceName" (dict "name" "tempo" "values" .Values.tempo "release" .Release.Name) -}}
{{- end -}}

{{- define "dagger-kubernetes.lokiServiceName" -}}
{{- $name := "loki" -}}
{{- $enterprise := ((.Values.loki | default dict).enterprise | default dict) -}}
{{- if $enterprise.enabled -}}{{- $name = "enterprise-logs" -}}{{- end -}}
{{- include "dagger-kubernetes.subchartServiceName" (dict "name" $name "values" .Values.loki "release" .Release.Name) -}}
{{- end -}}

{{- define "dagger-kubernetes.minioServiceName" -}}
{{- include "dagger-kubernetes.subchartServiceName" (dict "name" "minio" "values" .Values.minio "release" .Release.Name) -}}
{{- end -}}

{{- define "dagger-kubernetes.otelCollectorServiceName" -}}
{{- include "dagger-kubernetes.subchartServiceName" (dict "name" "opentelemetry-collector" "values" (index .Values "opentelemetry-collector") "release" .Release.Name) -}}
{{- end -}}

{{/* VictoriaMetrics server Service name (victoria-metrics-single 0.44.0,
aliased "victoria" in Chart.yaml — Helm sets .Chart.Name to the alias inside
the subchart, so vm.fullname builds from "victoria"). Replicates
vm.plain.fullname: server.fullnameOverride wins, then the legacy
"<release>-victoria-server" name (default), or "vmvictoria-<release>" when
useLegacyNaming is false (vm.operator.kind derives the prefix from the aliased
chart name); server.useLegacyNaming overrides the chart-level key. */}}
{{- define "dagger-kubernetes.victoriaServerServiceName" -}}
{{- $sub := .Values.victoria | default dict -}}
{{- $server := $sub.server | default dict -}}
{{- if $server.fullnameOverride -}}
{{- $server.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $legacy := true -}}
{{- if hasKey $sub "useLegacyNaming" -}}
{{- $legacy = ne (toString $sub.useLegacyNaming) "false" -}}
{{- end -}}
{{- if hasKey $server "useLegacyNaming" -}}
{{- $legacy = ne (toString $server.useLegacyNaming) "false" -}}
{{- end -}}
{{- if not $legacy -}}
{{- printf "vmvictoria-%s" .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $fo := default (($sub.global | default dict).fullnameOverride) $sub.fullnameOverride -}}
{{- if $fo -}}
{{- printf "%s-server" $fo | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default "victoria" $sub.nameOverride -}}
{{- $base := "" -}}
{{- if contains $name .Release.Name -}}{{- $base = .Release.Name -}}{{- else -}}{{- $base = printf "%s-%s" .Release.Name $name -}}{{- end -}}
{{- printf "%s-server" $base | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* Service names for the OTel collector's exporters. The collector config is
rendered by this chart (templates/otel-collector-configmap.yaml) with the
parent scope, so each name is derived from the subchart's own fullname rule
(tempoServiceName/lokiServiceName/victoriaServerServiceName) and honors its
fullnameOverride/nameOverride automatically. An explicit
global.daggerKubernetes.serviceNames.* entry wins over the derived name and is
meant only for backends the subcharts do not own (renamed Services, an
external observability stack). */}}
{{- define "dagger-kubernetes.otelTempoService" -}}
{{- $svc := (((.Values.global | default dict).daggerKubernetes | default dict).serviceNames | default dict) -}}
{{- default (include "dagger-kubernetes.tempoServiceName" .) $svc.tempo -}}
{{- end -}}

{{- define "dagger-kubernetes.otelLokiService" -}}
{{- $svc := (((.Values.global | default dict).daggerKubernetes | default dict).serviceNames | default dict) -}}
{{- default (include "dagger-kubernetes.lokiServiceName" .) $svc.loki -}}
{{- end -}}

{{- define "dagger-kubernetes.otelVictoriaService" -}}
{{- $svc := (((.Values.global | default dict).daggerKubernetes | default dict).serviceNames | default dict) -}}
{{- default (include "dagger-kubernetes.victoriaServerServiceName" .) $svc.victoria -}}
{{- end -}}

{{/* Resolve the OTLP collector URL: use the dependency Service when enabled.
Always the <service>.<namespace>.svc form (see CONTRIBUTING.md): a single
`.svc` NO_PROXY entry exempts every in-cluster component from the proxy. */}}
{{- define "dagger-kubernetes.collectorUrl" -}}
{{- $ns := include "dagger-kubernetes.namespace" . -}}
{{- $auto := printf "http://%s.%s.svc:4318" (include "dagger-kubernetes.otelCollectorServiceName" .) $ns -}}
{{- if index .Values "opentelemetry-collector" "enabled" -}}
{{- $auto -}}
{{- else -}}
{{- default $auto .Values.supervisor.config.telemetry.collectorUrl -}}
{{- end -}}
{{- end -}}

{{/* Resolve the OAuth2 redirect URL: explicit value wins, else derived from
the computed public URL and the provider callback route. */}}
{{- define "dagger-kubernetes.oauthRedirectUrl" -}}
{{- if .Values.auth.oauth.redirectUrl -}}
{{- .Values.auth.oauth.redirectUrl -}}
{{- else -}}
{{- printf "%s/api/v1/auth/oauth/%s/callback" (include "dagger-kubernetes.publicUrl" .) .Values.auth.oauth.provider -}}
{{- end -}}
{{- end -}}

{{/* The in-cluster MinIO Service endpoint (host[:port] only — the scheme comes
from the consumer's TLS setting). Empty when the minio subchart is disabled.
Shared by the supervisor's S3 client, the image-cache mirrors and the
remote-cache presign host. */}}
{{- define "dagger-kubernetes.minioS3Endpoint" -}}
{{- if .Values.minio.enabled -}}
{{- printf "%s.%s.svc:%v" (include "dagger-kubernetes.minioServiceName" .) (include "dagger-kubernetes.namespace" .) (.Values.minio.service.port | default 9000) -}}
{{- end -}}
{{- end -}}

{{/* Resolve the S3 endpoint for the supervisor's shared S3 client (CLI tarball
cache, OTLP archive, workflow artifacts, remote-cache storage): explicit value
wins, else the in-cluster MinIO Service. */}}
{{- define "dagger-kubernetes.s3Endpoint" -}}
{{- default (include "dagger-kubernetes.minioS3Endpoint" .) .Values.supervisor.config.cache.s3.endpoint -}}
{{- end -}}

{{/* Resolve the S3 bucket name. Falls back through the hierarchy:
cache s3 bucket -> MinIO default bucket. */}}
{{- define "dagger-kubernetes.s3Bucket" -}}
{{- $cacheBucket := .Values.supervisor.config.cache.s3.bucket -}}
{{- if $cacheBucket -}}
{{- $cacheBucket -}}
{{- else if .Values.minio.enabled -}}
{{- index (.Values.minio.buckets | default list) 0 | default dict | dig "name" "dagger-cache" -}}
{{- else -}}
{{- "" -}}
{{- end -}}
{{- end -}}

{{/* Return the existing MinIO root-credentials Secret name when the subchart
uses one. Empty means the parent chart manages engine-s3-auth. */}}
{{- define "dagger-kubernetes.s3ExistingSecret" -}}
{{- if and .Values.minio.enabled .Values.minio.existingSecret -}}
{{- .Values.minio.existingSecret -}}
{{- end -}}
{{- end -}}

{{/* Resolve the Secret holding the shared S3 credentials. */}}
{{- define "dagger-kubernetes.s3CredentialsSecret" -}}
{{- default "engine-s3-auth" (include "dagger-kubernetes.s3ExistingSecret" .) -}}
{{- end -}}

{{/* Resolve the Secret key holding the S3 access key. The MinIO existingSecret
contract uses rootUser/rootPassword; engine-s3-auth uses accessKey/secretKey. */}}
{{- define "dagger-kubernetes.s3CredentialsAccessKey" -}}
{{- if include "dagger-kubernetes.s3ExistingSecret" . -}}
rootUser
{{- else -}}
accessKey
{{- end -}}
{{- end -}}

{{/* Resolve the Secret key holding the S3 secret key. */}}
{{- define "dagger-kubernetes.s3CredentialsSecretKey" -}}
{{- if include "dagger-kubernetes.s3ExistingSecret" . -}}
rootPassword
{{- else -}}
secretKey
{{- end -}}
{{- end -}}

{{/* Resolve the chart-managed S3 access key. Empty when minio.existingSecret
is used because the parent does not render engine-s3-auth in that mode. */}}
{{- define "dagger-kubernetes.s3AccessKey" -}}
{{- if include "dagger-kubernetes.s3ExistingSecret" . -}}
{{- "" -}}
{{- else if .Values.minio.enabled -}}
{{- .Values.minio.rootUser | default "minioadmin" -}}
{{- else -}}
{{- "" -}}
{{- end -}}
{{- end -}}

{{/* Resolve the chart-managed S3 secret key. Empty when minio.existingSecret
is used because the parent does not render engine-s3-auth in that mode. */}}
{{- define "dagger-kubernetes.s3SecretKey" -}}
{{- if include "dagger-kubernetes.s3ExistingSecret" . -}}
{{- "" -}}
{{- else if .Values.minio.enabled -}}
{{- .Values.minio.rootPassword | default "minioadmin" -}}
{{- else -}}
{{- "" -}}
{{- end -}}
{{- end -}}

{{/* Digest the S3 credential source for image-cache pod rollouts. Explicit
mode includes the chart-managed credential values so rotation rolls Zot.
Existing-secret mode includes only the name/key refs; data rotation still
requires an explicit rollout because the chart never reads the Secret data. */}}
{{- define "dagger-kubernetes.s3CredentialsChecksum" -}}
{{- $material := dict
  "secretName" (include "dagger-kubernetes.s3CredentialsSecret" .)
  "accessKeyRef" (include "dagger-kubernetes.s3CredentialsAccessKey" .)
  "secretKeyRef" (include "dagger-kubernetes.s3CredentialsSecretKey" .) -}}
{{- if not (include "dagger-kubernetes.s3ExistingSecret" .) -}}
{{- $_ := set $material "accessKey" (include "dagger-kubernetes.s3AccessKey" .) -}}
{{- $_ := set $material "secretKey" (include "dagger-kubernetes.s3SecretKey" .) -}}
{{- end -}}
{{- $material | toJson | sha256sum -}}
{{- end -}}

{{/* Resolve the S3 endpoint for the image-cache mirrors. Explicit value wins;
otherwise the in-cluster MinIO service when the subchart is enabled. */}}
{{- define "dagger-kubernetes.imageCacheS3Endpoint" -}}
{{- default (include "dagger-kubernetes.minioS3Endpoint" .) .Values.imageCache.storage.s3.endpoint -}}
{{- end -}}

{{/* Resolve the host engines dial for remote-cache presigned URLs. Precedence:
the deprecated cache.remote.s3EngineEndpoint, then cache.remote.engineEndpoint,
then the supervisor's own S3 endpoint (explicit cache.s3.endpoint or the bundled
MinIO Service). Enabling the remote cache without any resolvable endpoint fails
the render: an empty presign host silently breaks every engine PUT/GET. */}}
{{- define "dagger-kubernetes.s3EngineEndpoint" -}}
{{- $remote := .Values.supervisor.config.cache.remote | default dict -}}
{{- $endpoint := $remote.s3EngineEndpoint | default $remote.engineEndpoint | default (include "dagger-kubernetes.s3Endpoint" .) -}}
{{- if and $remote.enabled (not $endpoint) -}}
{{- fail "cache.remote.enabled requires an S3 endpoint: set supervisor.config.cache.s3.endpoint or supervisor.config.cache.remote.engineEndpoint, or enable the minio subchart" -}}
{{- end -}}
{{- $endpoint -}}
{{- end -}}

{{/* Resolve the image-cache TTL garbage-collector settings (ADR-079). The
canonical home is imageCache.ttlGc; the deprecated supervisor.config.imageCache.gc
still wins per field when set (NOTES warns). Returns YAML {enabled, maxAge,
schedule, dryRun}. */}}
{{- define "dagger-kubernetes.imageCacheTTLGC" -}}
{{- $supervisor := .Values.supervisor.config | default dict -}}
{{- $legacy := (($supervisor.imageCache | default dict).gc) | default dict -}}
{{- $canonical := .Values.imageCache.ttlGc | default dict -}}
{{- $gc := dict -}}
{{- range $key := list "enabled" "maxAge" "schedule" "dryRun" -}}
{{- $_ := set $gc $key (ternary (index $legacy $key) (index $canonical $key) (hasKey $legacy $key)) -}}
{{- end -}}
{{- $gc | toYaml -}}
{{- end -}}

{{/* Resolve one runner's Job image and pull-secret names. Takes a dict
{root, block}: an empty block.jobImage falls back to the supervisor image
(`<repo>:<tag>`), an empty block.jobImagePullSecrets to
supervisor.image.pullSecrets. Returns YAML {image, pullSecrets} where
pullSecrets is a plain list of Secret NAMES (the app-config contract). */}}
{{- define "dagger-kubernetes.runnerJob" -}}
{{- $root := .root -}}
{{- $block := .block | default dict -}}
{{- $image := default (printf "%s:%s" $root.Values.supervisor.image.repository ($root.Values.supervisor.image.tag | default $root.Chart.AppVersion)) $block.jobImage -}}
{{- $pullSecrets := list -}}
{{- range ($block.jobImagePullSecrets | default $root.Values.supervisor.image.pullSecrets) -}}
{{- $pullSecrets = append $pullSecrets .name -}}
{{- end -}}
{{- toYaml (dict "image" $image "pullSecrets" $pullSecrets) -}}
{{- end -}}

{{/* An existing MinIO root Secret is meaningful only while the bundled MinIO
subchart is enabled. Do not silently ignore a security-relevant credential
setting when the operator disables the subchart. */}}
{{- define "dagger-kubernetes.validateS3Credentials" -}}
{{- if and (not .Values.minio.enabled) .Values.minio.existingSecret -}}
{{- fail "minio.existingSecret requires minio.enabled=true; unset minio.existingSecret when using an external S3 provider and use the engine-s3-auth/AWS env credential path instead" -}}
{{- end -}}
{{- end -}}

{{/* Fail closed when a check-run or workflow Job namespace cannot be reached by
the namespaced Role the chart renders (supervisor.serviceAccount.clusterScope
=false): a Role cannot create Jobs or per-run Secrets outside the release
namespace. */}}
{{- define "dagger-kubernetes.validateRunnerNamespaces" -}}
{{- $ns := include "dagger-kubernetes.namespace" . -}}
{{- if not .Values.supervisor.serviceAccount.clusterScope -}}
{{- range $feature := list "checks" "workflows" -}}
{{- $block := index $.Values.supervisor.config $feature | default dict -}}
{{- if $block.enabled -}}
{{- $jobNS := $block.namespace | default $ns -}}
{{- if ne $jobNS $ns -}}
{{- fail (printf "supervisor.config.%s.namespace=%q must equal the release namespace %q while supervisor.serviceAccount.clusterScope=false: the namespaced Role cannot create runner Jobs (or their per-run Secrets) in another namespace. Set %s.namespace to the release namespace or enable clusterScope." $feature $jobNS $ns $feature) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* Sanitize a registry host into a DNS-label slug: lowercase, every run of
non-[a-z0-9-] characters collapsed to a single "-", trimmed. */}}
{{- define "dagger-kubernetes.imageCacheSlug" -}}
{{- regexReplaceAll "[^a-z0-9]+" (. | lower) "-" | trimAll "-" -}}
{{- end -}}

{{/* Normalize the enabled image-cache upstreams into a YAML list of
{slug, host, remoteUrl, username, passwordSecretRef}. Presets carry a fixed
remoteUrl; custom registries supply their own. Fails on a slug collision so a
custom host cannot silently shadow a preset. */}}
{{- define "dagger-kubernetes.imageCacheRegistries" -}}
{{- $presets := dict
  "docker.io" "https://registry-1.docker.io"
  "ghcr.io" "https://ghcr.io"
  "public.ecr.aws" "https://public.ecr.aws"
  "quay.io" "https://quay.io"
  "gcr.io" "https://gcr.io"
  "registry.dagger.io" "https://registry.dagger.io" -}}
{{- $registries := list -}}
{{- range $host, $remote := $presets -}}
{{- $p := index $.Values.imageCache.presets $host | default dict -}}
{{- if $p.enabled -}}
{{- $registries = append $registries (dict "slug" (include "dagger-kubernetes.imageCacheSlug" $host) "host" $host "remoteUrl" $remote "username" ($p.username | default "") "passwordSecretRef" ($p.passwordSecretRef | default dict)) -}}
{{- end -}}
{{- end -}}
{{- range .Values.imageCache.registries -}}
{{- $host := required "imageCache.registries[]: host is required (the upstream registry hostname, e.g. 123456789012.dkr.ecr.us-east-1.amazonaws.com)" .host -}}
{{- $remoteUrl := required (printf "imageCache.registries[]: remoteUrl is required for host %q (the upstream's https:// base URL, e.g. https://%s)" $host $host) .remoteUrl -}}
{{- $registries = append $registries (dict "slug" (include "dagger-kubernetes.imageCacheSlug" $host) "host" $host "remoteUrl" $remoteUrl "username" (.username | default "") "passwordSecretRef" (.passwordSecretRef | default dict)) -}}
{{- end -}}
{{- $seen := dict -}}
{{- range $registries -}}
{{- if hasKey $seen .slug -}}
{{- fail (printf "imageCache: duplicate mirror slug %q (host %q collides with another registry)" .slug .host) -}}
{{- end -}}
{{- $_ := set $seen .slug true -}}
{{- end -}}
{{- $registries | toYaml -}}
{{- end -}}

{{/* Resolve one mirror's in-cluster address. Takes a dict {root, slug}. */}}
{{- define "dagger-kubernetes.imageCacheMirrorAddress" -}}
{{- printf "%s-%s-mirror.%s.svc:5000" .root.Release.Name .slug (include "dagger-kubernetes.namespace" .root) -}}
{{- end -}}

{{/* List the generated mirror addresses (host[:port]) for every enabled
upstream. Empty list when imageCache is disabled — and when the mirrors serve
HTTPS (imageCache.tls.enabled): these hosts feed engine_registry_mirrors_http,
which makes BuildKit dial plaintext HTTP. A TLS mirror must NOT be listed there
or every pipeline pull would fail against the HTTPS listener. */}}
{{- define "dagger-kubernetes.imageCacheMirrorHosts" -}}
{{- $hosts := list -}}
{{- if and .Values.imageCache.enabled (not .Values.imageCache.tls.enabled) -}}
{{- range (fromYamlArray (include "dagger-kubernetes.imageCacheRegistries" .)) -}}
{{- $hosts = append $hosts (include "dagger-kubernetes.imageCacheMirrorAddress" (dict "root" $ "slug" .slug)) -}}
{{- end -}}
{{- end -}}
{{- $hosts | toYaml -}}
{{- end -}}

{{/* Merge the user-provided engine registry mirrors with the generated
image-cache mirror addresses (one per enabled upstream). */}}
{{- define "dagger-kubernetes.engineRegistryMirrors" -}}
{{- $mirrors := deepCopy (.Values.supervisor.config.fleet.engineRegistryMirrors | default dict) -}}
{{- if .Values.imageCache.enabled -}}
{{- range (fromYamlArray (include "dagger-kubernetes.imageCacheRegistries" .)) -}}
{{- $addr := include "dagger-kubernetes.imageCacheMirrorAddress" (dict "root" $ "slug" .slug) -}}
{{- $existing := index $mirrors .host | default list -}}
{{- $mirrors = set $mirrors .host (append $existing $addr) -}}
{{- end -}}
{{- end -}}
{{- $mirrors | toYaml -}}
{{- end -}}

{{/* Resolve the Tempo URL: use the dependency Service when enabled, in the
<service>.<namespace>.svc form (see CONTRIBUTING.md). */}}
{{- define "dagger-kubernetes.tempoUrl" -}}
{{- $ns := include "dagger-kubernetes.namespace" . -}}
{{- $auto := printf "http://%s.%s.svc:3200" (include "dagger-kubernetes.tempoServiceName" .) $ns -}}
{{- if .Values.tempo.enabled -}}
{{- $auto -}}
{{- else -}}
{{- default $auto .Values.supervisor.config.telemetry.tempoUrl -}}
{{- end -}}
{{- end -}}

{{/* Resolve the Loki URL: use the dependency Service when enabled, in the
<service>.<namespace>.svc form (see CONTRIBUTING.md). */}}
{{- define "dagger-kubernetes.lokiUrl" -}}
{{- $ns := include "dagger-kubernetes.namespace" . -}}
{{- $auto := printf "http://%s.%s.svc:3100" (include "dagger-kubernetes.lokiServiceName" .) $ns -}}
{{- if .Values.loki.enabled -}}
{{- $auto -}}
{{- else -}}
{{- default $auto .Values.supervisor.config.telemetry.lokiUrl -}}
{{- end -}}
{{- end -}}

{{/* Resolve the VictoriaMetrics URL: use the dependency Service when enabled,
in the <service>.<namespace>.svc form (see CONTRIBUTING.md). */}}
{{- define "dagger-kubernetes.victoriaUrl" -}}
{{- $ns := include "dagger-kubernetes.namespace" . -}}
{{- $auto := printf "http://%s.%s.svc:8428" (include "dagger-kubernetes.victoriaServerServiceName" .) $ns -}}
{{- if .Values.victoria.enabled -}}
{{- $auto -}}
{{- else -}}
{{- default $auto .Values.supervisor.config.telemetry.victoriaUrl -}}
{{- end -}}
{{- end -}}

{{/* Resolve the public control-plane URL (UI + API) from the exposition:
- gateway (when gateway.enabled and gateway.control.enabled): https when
  control.tls.enabled, http otherwise, host = gateway.control.host
- ingress: https when ingress.tls is set, http otherwise, host = first ingress host
- LoadBalancer/NodePort: https://<service.control.host>[:port]
- ClusterIP: internal https://<release>-control.<namespace>.svc:<port> */}}
{{- define "dagger-kubernetes.publicUrl" -}}
{{- if and .Values.gateway.enabled .Values.gateway.control.enabled -}}
{{- $host := required "gateway.control.host is required when gateway.enabled and gateway.control.enabled" .Values.gateway.control.host -}}
{{- if .Values.gateway.control.tls.enabled -}}
{{- if eq (int .Values.gateway.ports.https) 443 -}}
{{- printf "https://%s" $host -}}
{{- else -}}
{{- printf "https://%s:%v" $host .Values.gateway.ports.https -}}
{{- end -}}
{{- else -}}
{{- if eq (int .Values.gateway.ports.http) 80 -}}
{{- printf "http://%s" $host -}}
{{- else -}}
{{- printf "http://%s:%v" $host .Values.gateway.ports.http -}}
{{- end -}}
{{- end -}}
{{- else if .Values.ingress.enabled -}}
{{- $host := "" -}}
{{- range .Values.ingress.hosts -}}
{{- if not $host -}}{{- $host = .host -}}{{- end -}}
{{- end -}}
{{- $host = required "ingress.hosts is required when ingress.enabled" $host -}}
{{- if .Values.ingress.tls -}}
{{- printf "https://%s" $host -}}
{{- else -}}
{{- printf "http://%s" $host -}}
{{- end -}}
{{- else if or (eq .Values.service.control.type "LoadBalancer") (eq .Values.service.control.type "NodePort") -}}
{{- $host := required "service.control.host is required when the control plane is exposed via LoadBalancer/NodePort without an ingress" .Values.service.control.host -}}
{{- if eq (int .Values.service.control.port) 443 -}}
{{- printf "https://%s" $host -}}
{{- else -}}
{{- printf "https://%s:%v" $host .Values.service.control.port -}}
{{- end -}}
{{- else -}}
{{- printf "https://%s-control.%s.svc:%v" (include "dagger-kubernetes.fullname" .) (include "dagger-kubernetes.namespace" .) .Values.service.control.port -}}
{{- end -}}
{{- end -}}

{{/* Resolve the data-plane hostname (host[:port], no scheme — the supervisor
appends :443 itself when no port is given) from the exposition:
- gateway (when gateway.enabled and gateway.data.enabled): the passthrough host
- dataIngress: the passthrough host (TLS, port 443)
- LoadBalancer: <service.data.host>[:port]
- NodePort: <service.data.host>:<service.data.nodePort> (nodePort required)
- ClusterIP: internal <release>-data.<namespace>.svc:<port> */}}
{{- define "dagger-kubernetes.dataHostname" -}}
{{- if and .Values.gateway.enabled .Values.gateway.data.enabled -}}
{{- $host := required "gateway.data.host is required when gateway.enabled and gateway.data.enabled" .Values.gateway.data.host -}}
{{- if eq (int .Values.gateway.ports.tls) 443 -}}
{{- $host -}}
{{- else -}}
{{- printf "%s:%v" $host .Values.gateway.ports.tls -}}
{{- end -}}
{{- else if .Values.dataIngress.enabled -}}
{{- .Values.dataIngress.host -}}
{{- else if eq .Values.service.data.type "LoadBalancer" -}}
{{- $host := required "service.data.host is required when the data plane is exposed via LoadBalancer without dataIngress" .Values.service.data.host -}}
{{- if eq (int .Values.service.data.port) 443 -}}
{{- $host -}}
{{- else -}}
{{- printf "%s:%v" $host .Values.service.data.port -}}
{{- end -}}
{{- else if eq .Values.service.data.type "NodePort" -}}
{{- $host := required "service.data.host is required when the data plane is exposed via NodePort without dataIngress" .Values.service.data.host -}}
{{- $nodePort := required "service.data.nodePort is required when service.data.type=NodePort (the auto-assigned port is unknown to the chart)" .Values.service.data.nodePort -}}
{{- printf "%s:%v" $host $nodePort -}}
{{- else -}}
{{- printf "%s-data.%s.svc:%v" (include "dagger-kubernetes.fullname" .) (include "dagger-kubernetes.namespace" .) .Values.service.data.port -}}
{{- end -}}
{{- end -}}

{{/* Resolve the supervisor StatefulSet name used for raft DNS peer discovery
(<sts>-<i>.<headless>.<ns>.svc.<clusterDomain>). */}}
{{- define "dagger-kubernetes.supervisorStatefulSetName" -}}
{{- include "dagger-kubernetes.fullname" . -}}
{{- end -}}

{{/* Resolve the raft headless Service name (clusterIP: None) whose DNS A records
back the stable pod names used for discovery: <fullname>-headless. */}}
{{- define "dagger-kubernetes.supervisorHeadlessService" -}}
{{- printf "%s-headless" (include "dagger-kubernetes.fullname" .) -}}
{{- end -}}

{{/* Resolve the internal raft CA Secret name (shared CA cert+key across pods):
<fullname>-raft-ca. */}}
{{- define "dagger-kubernetes.supervisorRaftCASecret" -}}
{{- printf "%s-raft-ca" (include "dagger-kubernetes.fullname" .) -}}
{{- end -}}

{{/* Resolve the public Minting CA trust-bundle ConfigMap name (key ca.crt,
certificates only). The supervisor keeps it in sync on bootstrap and through
phased rotation; Gateway API BackendTLSPolicy reads it as a Core caCertificateRef. */}}
{{- define "dagger-kubernetes.supervisorMintingCAConfigMap" -}}
{{- printf "%s-minting-ca-bundle" (include "dagger-kubernetes.fullname" .) -}}
{{- end -}}

{{/* Resolve the data-plane server TLS provider. The chart auto-switches:
- dataTLSSecretName (gateway.data.tls.secretName or dataIngress.tls.secretName)
  -> "external" (operator/cert-manager-managed tls.crt/tls.key Secret, mounted
  at /etc/dagger-kubernetes/data-tls)
- dataCert.enabled -> "cert-manager" (chart-rendered Certificate, mounted at
  /etc/dagger-kubernetes/data-tls)
- otherwise the configured supervisor.dataplane.tls.provider (default
  "embedded"). When both dataCert.enabled and a data TLS secret are set, the
  secret wins (that secret is mounted and served; cert-manager's dataCert
  secret is unused). */}}
{{- define "dagger-kubernetes.dataplaneTLSProvider" -}}
{{- if ne (include "dagger-kubernetes.dataTLSSecretName" .) "" -}}
external
{{- else if .Values.dataCert.enabled -}}
cert-manager
{{- else -}}
{{- .Values.supervisor.dataplane.tls.provider | default "embedded" -}}
{{- end -}}
{{- end -}}

{{/* Resolve the control/data-plane server TLS certificate path. The embedded
provider issues its own server cert from the minting CA (under
supervisor.dataplane.tls.ca_path), so the path is unused. When dataCert or
dataIngress.tls.secretName is set, the chart auto-wires the mounted
data-tls Secret (/etc/dagger-kubernetes/data-tls/tls.crt). The external
provider reads the <fullname>-tls Secret mounted at
/etc/dagger-kubernetes/tls when supervisor.dataplane.tls.crt/tls.key are set
(the chart auto-wires certPath/keyPath to it), or the operator-supplied path
when supervisor.dataplane.tls.certPath/tls.keyPath are set explicitly. */}}
{{- define "dagger-kubernetes.dataplaneTLSCertPath" -}}
{{- if or .Values.dataCert.enabled (ne (include "dagger-kubernetes.dataTLSSecretName" .) "") -}}
/etc/dagger-kubernetes/data-tls/tls.crt
{{- else if eq (include "dagger-kubernetes.dataplaneTLSProvider" .) "external" -}}
{{- if and .Values.supervisor.dataplane.tls.crt .Values.supervisor.dataplane.tls.key -}}
/etc/dagger-kubernetes/tls/tls.crt
{{- else -}}
{{- .Values.supervisor.dataplane.tls.certPath | default "" -}}
{{- end -}}
{{- else -}}
{{- .Values.supervisor.dataplane.tls.certPath | default "" -}}
{{- end -}}
{{- end -}}

{{- define "dagger-kubernetes.dataplaneTLSKeyPath" -}}
{{- if or .Values.dataCert.enabled (ne (include "dagger-kubernetes.dataTLSSecretName" .) "") -}}
/etc/dagger-kubernetes/data-tls/tls.key
{{- else if eq (include "dagger-kubernetes.dataplaneTLSProvider" .) "external" -}}
{{- if and .Values.supervisor.dataplane.tls.crt .Values.supervisor.dataplane.tls.key -}}
/etc/dagger-kubernetes/tls/tls.key
{{- else -}}
{{- .Values.supervisor.dataplane.tls.keyPath | default "" -}}
{{- end -}}
{{- else -}}
{{- .Values.supervisor.dataplane.tls.keyPath | default "" -}}
{{- end -}}
{{- end -}}

{{/* Resolve the ValidatingAdmissionPolicy name that guards the managed Raft
bootstrap Secret: <fullname>-<namespace>-raft-secret-create (truncated to 63
characters, the DNS-1123 label limit). */}}
{{- define "dagger-kubernetes.raftSecretGuardName" -}}
{{- printf "%s-%s-raft-secret-create" (include "dagger-kubernetes.fullname" .) .Release.Namespace | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/* Parse a Go duration string into seconds using exactly the grammar the
supervisor loader accepts (go-raft config.ParseExtendedDuration): one or more
<number><unit> components where the unit is ns/us/µs/ms/s/m/h/d/w. Unitless
strings ("90"), negative values ("-300s"), and garbage ("abc") fail the render,
because the supervisor would reject them at startup and the pod would
crash-loop. The old parser silently read "90" as 90 and "-300s" as 300. */}}
{{- define "dagger-kubernetes.durationSeconds" -}}
{{- $s := toString . -}}
{{- if hasPrefix "-" $s -}}
{{- fail (printf "duration %q must not be negative" $s) -}}
{{- end -}}
{{- if not (regexMatch "^([0-9]+(\\.[0-9]+)?(ns|us|µs|ms|s|m|h|d|w))+$" $s) -}}
{{- fail (printf "duration %q is not a valid Go duration (optional d/w units allowed, unit required, e.g. \"90s\", \"1.5h\", \"7d\"); the supervisor loader would reject it at startup" $s) -}}
{{- end -}}
{{- $total := 0.0 -}}
{{- range $part := regexFindAll "[0-9]+(\\.[0-9]+)?(ns|us|µs|ms|s|m|h|d|w)" $s -1 -}}
{{- $num := float64 (regexReplaceAll "(ns|us|µs|ms|s|m|h|d|w)$" $part "") -}}
{{- $unit := regexReplaceAll "^[0-9.]+" $part "" -}}
{{- if eq $unit "w" -}}{{- $total = addf $total (mulf $num 604800) -}}
{{- else if eq $unit "d" -}}{{- $total = addf $total (mulf $num 86400) -}}
{{- else if eq $unit "h" -}}{{- $total = addf $total (mulf $num 3600) -}}
{{- else if eq $unit "m" -}}{{- $total = addf $total (mulf $num 60) -}}
{{- else if eq $unit "s" -}}{{- $total = addf $total $num -}}
{{- else if eq $unit "ms" -}}{{- $total = addf $total (divf $num 1000) -}}
{{- else if or (eq $unit "us") (eq $unit "µs") -}}{{- $total = addf $total (divf $num 1000000) -}}
{{- else -}}{{- $total = addf $total (divf $num 1000000000) -}}
{{- end -}}
{{- end -}}
{{- $total -}}
{{- end -}}

{{/* Validate the Raft lifecycle contract at render time. Every failure here is a
deployment that could not survive a bootstrap, a rolling update, or a keyring
rotation, so it must never reach the cluster:
- plaintext Raft is not supported for the StatefulSet lifecycle;
- the drain budget (grace - 10s of cleanup) must leave at least 5s;
- an explicit desired-peer reap threshold must not outrun 2x the grace period
  (upstream rejects it too);
- the admission guard fails closed when its API is unavailable. */}}
{{- define "dagger-kubernetes.validateRaft" -}}
{{- $raft := .Values.supervisor.config.raft -}}
{{- if not $raft.tls.enabled -}}
{{- fail "supervisor.config.raft.tls.enabled must be true: plaintext StatefulSet lifecycle is not supported" -}}
{{- end -}}
{{- $grace := int $raft.terminationGracePeriodSeconds -}}
{{- if lt $grace 15 -}}
{{- fail (printf "supervisor.config.raft.terminationGracePeriodSeconds must be >= 15: %ds left %ds for the Raft drain (10s cleanup); at least 5s is required" $grace (sub $grace 10)) -}}
{{- end -}}
{{- $preStop := int (.Values.supervisor.preStopDelaySeconds | default 0) -}}
{{- if lt $preStop 0 -}}
{{- fail (printf "supervisor.preStopDelaySeconds must be >= 0, got %d" $preStop) -}}
{{- end -}}
{{- $minReapF := float64 (mul $grace 2) -}}
{{- $reapSec := float64 (include "dagger-kubernetes.durationSeconds" $raft.autopilot.desiredPeerReapAfter) -}}
{{- if and (gt $reapSec 0.0) (lt $reapSec $minReapF) -}}
{{- fail (printf "supervisor.config.raft.autopilot.desiredPeerReapAfter (%vs) must be at least 2x supervisor.config.raft.terminationGracePeriodSeconds (%ds)" $reapSec $grace) -}}
{{- end -}}
{{- if $raft.secretCreateGuard.enabled -}}
{{- if not (.Capabilities.APIVersions.Has "admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy") -}}
{{- fail "supervisor.config.raft.secretCreateGuard requires the admissionregistration.k8s.io/v1 ValidatingAdmissionPolicy API; install it on a supported cluster with deploy-time permission to create cluster-scoped admission resources, or explicitly disable the guard for a non-production deployment" -}}
{{- end -}}
{{- end -}}
{{- $multiplier := float64 $raft.performanceMultiplier -}}
{{- if or (le $multiplier 0.0) (gt $multiplier 10.0) -}}
{{- fail (printf "supervisor.config.raft.performanceMultiplier must be > 0 and <= 10, got %v" $raft.performanceMultiplier) -}}
{{- end -}}
{{- $replicas := int .Values.supervisor.replicaCount -}}
{{- if and (not ($raft.allowUnsafeVoterCount | default false)) (or (lt $replicas 3) (eq (mod $replicas 2) 0)) -}}
{{- fail (printf "supervisor.replicaCount must be an odd number >= 3 for a quorum-safe Raft cluster (got %d); set supervisor.config.raft.allowUnsafeVoterCount=true only as an explicit non-production exception" $replicas) -}}
{{- end -}}
{{- $when := .Values.supervisor.topologySpread.whenUnsatisfiable | default "ScheduleAnyway" -}}
{{- if not (or (eq $when "ScheduleAnyway") (eq $when "DoNotSchedule")) -}}
{{- fail (printf "supervisor.topologySpread.whenUnsatisfiable must be ScheduleAnyway or DoNotSchedule, got %q" $when) -}}
{{- end -}}
{{- if lt (int (.Values.supervisor.topologySpread.maxSkew | default 1)) 1 -}}
{{- fail (printf "supervisor.topologySpread.maxSkew must be >= 1, got %v" .Values.supervisor.topologySpread.maxSkew) -}}
{{- end -}}
{{- end -}}

{{/* Canonical digest input for the supervisor `checksum/secret` annotation.
The annotation must roll supervisor pods when mounted/injected Secret DATA
changes, and must NOT roll them for template whitespace. Hashing the raw
`include` output of secret.yaml (the historical design) failed the second
requirement: a whitespace-only template edit — such as the metrics-token
lookup block — changed the digest and rolled all pods on a chart-only
upgrade. This helper instead emits a canonical JSON document (Go's json
marshaler sorts map keys, so it is deterministic) holding exactly the data
of the Secrets the chart renders in secret.yaml:
  <fullname>-admin-password, <fullname>-jwt, <fullname>-oauth,
  <fullname>-github-integration-oauth, engine-s3-auth (when chart-managed),
  engine-image-auth, <fullname>-minting-ca, <fullname>-tls.
Deliberate exclusions:
  * <fullname>-metrics-token: /metrics re-reads the token file on every
    request, so rotating the token requires no pod restart, and including a
    per-render randAlphaNum value would make the digest unproducible on
    fresh installs.
  * Secrets referenced via *Ref values are not rendered by this chart and
    never were part of the digest; changing a *Ref name/key updates the pod
    template env directly, which rolls the pods on its own.
  * minio.existingSecret follows the same rule: its data is not hashed, its
    name/key refs update the pod template directly, and rotating its data
    requires an explicit workload rollout.
*/}}
{{- define "dagger-kubernetes.secretChecksum" -}}
{{- $secrets := dict -}}
{{- $fullname := include "dagger-kubernetes.fullname" . -}}
{{- if and .Values.auth.bootstrapAdmin.password (not .Values.auth.bootstrapAdmin.secretRef.name) -}}
{{- $_ := set $secrets (printf "%s-admin-password" $fullname) (dict "password" .Values.auth.bootstrapAdmin.password) -}}
{{- end -}}
{{- if and .Values.auth.jwt.secret (not .Values.auth.jwt.secretRef.name) -}}
{{- $_ := set $secrets (printf "%s-jwt" $fullname) (dict "secret" .Values.auth.jwt.secret) -}}
{{- end -}}
{{- if and .Values.auth.oauth.clientSecret (not .Values.auth.oauth.clientSecretRef.name) -}}
{{- $_ := set $secrets (printf "%s-oauth" $fullname) (dict "client_secret" .Values.auth.oauth.clientSecret) -}}
{{- end -}}
{{- if and .Values.supervisor.config.forge.github.oauth.clientSecret (not .Values.supervisor.config.forge.github.oauth.clientSecretRef.name) -}}
{{- $_ := set $secrets (printf "%s-github-integration-oauth" $fullname) (dict "client_secret" .Values.supervisor.config.forge.github.oauth.clientSecret) -}}
{{- end -}}
{{- if not (include "dagger-kubernetes.s3ExistingSecret" .) -}}
{{- $_ := set $secrets "engine-s3-auth" (dict "accessKey" (include "dagger-kubernetes.s3AccessKey" .) "secretKey" (include "dagger-kubernetes.s3SecretKey" .)) -}}
{{- end -}}
{{- $_ := set $secrets "engine-image-auth" (dict ".dockerconfigjson" (.Values.supervisor.config.fleet.engineDockerConfig | default "e30K")) -}}
{{- if and .Values.supervisor.dataplane.tls.caCrt .Values.supervisor.dataplane.tls.caKey -}}
{{- $_ := set $secrets (printf "%s-minting-ca" $fullname) (dict "ca.crt" .Values.supervisor.dataplane.tls.caCrt "ca.key" .Values.supervisor.dataplane.tls.caKey) -}}
{{- end -}}
{{- if and .Values.supervisor.dataplane.tls.crt .Values.supervisor.dataplane.tls.key -}}
{{- $_ := set $secrets (printf "%s-tls" $fullname) (dict "tls.crt" (.Values.supervisor.dataplane.tls.crt | b64enc) "tls.key" (.Values.supervisor.dataplane.tls.key | b64enc)) -}}
{{- end -}}
{{- $secrets | toJson -}}
{{- end -}}

{{/* Validate a Traefik-facing duration value. Traefik parses annotation and
CRD timeout values with Go's time.ParseDuration (via paerser types.Duration:
suffix-less digits are read as seconds), so the accepted units are
ns/us/µs/ms/s/m/h ONLY — the "d"/"w" units the supervisor loader accepts
would be rejected by Traefik (annotation parse error, which makes the
kubernetesIngress provider skip the whole Ingress; CRD pattern rejection for
forwardingTimeouts). The literal "0" (no timeout) is also accepted. Any other
value fails the render: a bad timeout must never reach the cluster silently. */}}
{{- define "dagger-kubernetes.validateDurationOrZero" -}}
{{- $s := toString . -}}
{{- if hasPrefix "-" $s -}}
{{- fail (printf "duration %q must not be negative" $s) -}}
{{- end -}}
{{- if and (ne $s "0") (not (regexMatch "^([0-9]+(\\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$" $s)) -}}
{{- fail (printf "duration %q is not a valid Traefik duration (Go units ns/us/µs/ms/s/m/h only — no d/w — unit required, e.g. \"90s\", \"1.5h\"), or the literal \"0\" (no timeout)" $s) -}}
{{- end -}}
{{- $s -}}
{{- end -}}

{{/* Seconds for a value already validated by validateDurationOrZero: the
literal "0" means no timeout (0s), anything else goes through the shared
duration parser ("0s" already parses to 0). */}}
{{- define "dagger-kubernetes.durationSecondsOrZero" -}}
{{- $s := toString . -}}
{{- if eq $s "0" -}}
{{- 0.0 -}}
{{- else -}}
{{- include "dagger-kubernetes.durationSeconds" $s -}}
{{- end -}}
{{- end -}}

{{/* The Traefik v3 CRD API group version. Fails closed with install
instructions when the traefik.io/v1alpha1 API is not declared (offline
`helm template` runs must pass --api-versions traefik.io/v1alpha1). */}}
{{- define "dagger-kubernetes.traefikAPIVersion" -}}
{{- if .Capabilities.APIVersions.Has "traefik.io/v1alpha1" -}}
{{- "traefik.io/v1alpha1" -}}
{{- else -}}
{{- fail "the traefik.io/v1alpha1 API is required for the requested Traefik mode: install the Traefik v3 CRDs and enable the kubernetesCRD provider, declare the API for offline renders (--api-versions traefik.io/v1alpha1), or select a different mode" -}}
{{- end -}}
{{- end -}}

{{/* Resolve and validate an HTTP ingress block's controller flavor.
Args (dict): root, block (the values dict: .Values.ingress or
.Values.imageCache.registryIngress), name (block label for error messages). */}}
{{- define "dagger-kubernetes.ingressController" -}}
{{- $c := default "nginx" .block.controller -}}
{{- if not (or (eq $c "nginx") (eq $c "traefik")) -}}
{{- fail (printf "%s.controller must be \"nginx\" or \"traefik\", got %q" .name $c) -}}
{{- end -}}
{{- $c -}}
{{- end -}}

{{/* The ServersTransport CRD name for a backend: <fullname>-<suffix>-transport.
Args (dict): root, suffix ("control" or "mirror"). */}}
{{- define "dagger-kubernetes.serversTransportName" -}}
{{- printf "%s-%s-transport" (include "dagger-kubernetes.fullname" .root) .suffix -}}
{{- end -}}

{{/* The Traefik router annotation set for an HTTP ingress block (control or
mirror). Emits lines at relative indent 0 — callers nindent. Args (dict):
root, block (values dict), name (block label), tlsEnabled (bool: render
router.tls: "true" — REQUIRED for HTTPS routing: the Ingress spec.tls section
only provides certificates, it does not enable TLS on the Traefik router).
Returns empty when the block's controller is not "traefik". The per-router
read/write timeout annotations are rendered only when block.traefik.routerTimeouts
is true: they require Traefik >= v3.8 (on v3.4-v3.7 the unknown annotation
makes the provider skip the entire Ingress). readDefault is the readTimeout
fallback ("3600s" control, "300s" mirror) and must match the readDefault
passed to validateRouterTimeouts so the rendered value is the validated one.
block.traefik.annotations is merged last within the helper; the caller still
merges the block's top-level annotations after it. */}}
{{- define "dagger-kubernetes.traefikRouterAnnotations" -}}
{{- $root := .root -}}
{{- $b := .block -}}
{{- $t := $b.traefik | default dict -}}
{{- if eq (include "dagger-kubernetes.ingressController" (dict "root" $root "block" $b "name" .name)) "traefik" -}}
{{- $entryPoints := $t.entryPoints | default (list "websecure") -}}
traefik.ingress.kubernetes.io/router.entrypoints: {{ join "," $entryPoints | quote }}
{{- if .tlsEnabled }}
traefik.ingress.kubernetes.io/router.tls: "true"
{{- end }}
{{- if $t.routerTimeouts }}
traefik.ingress.kubernetes.io/router.respondingtimeouts.readtimeout: {{ include "dagger-kubernetes.validateDurationOrZero" ($t.readTimeout | default (.readDefault | default "3600s")) | quote }}
traefik.ingress.kubernetes.io/router.respondingtimeouts.writetimeout: {{ include "dagger-kubernetes.validateDurationOrZero" ($t.writeTimeout | default "0s") | quote }}
{{- end }}
{{- if $t.middlewares }}
traefik.ingress.kubernetes.io/router.middlewares: {{ join "," $t.middlewares | quote }}
{{- end }}
{{- if $t.priority }}
traefik.ingress.kubernetes.io/router.priority: {{ $t.priority | quote }}
{{- end }}
{{- if $t.tlsOptions }}
traefik.ingress.kubernetes.io/router.tls.options: {{ $t.tlsOptions | quote }}
{{- end }}
{{- if $t.certResolver }}
traefik.ingress.kubernetes.io/router.tls.certresolver: {{ $t.certResolver | quote }}
{{- end }}
{{- with $t.annotations }}
{{ toYaml . }}
{{- end }}
{{- end -}}
{{- end -}}

{{/* The Traefik service-level annotations for a backend Service (read from
the Service object by the kubernetesIngress provider). Args (dict): root,
scheme (serversscheme value), transportRef (optional serverstransport ref,
e.g. "<ns>-<name>@kubernetescrd"). Emits lines at relative indent 0. */}}
{{- define "dagger-kubernetes.traefikServiceAnnotations" -}}
traefik.ingress.kubernetes.io/service.serversscheme: {{ .scheme | quote }}
{{- if .transportRef }}
traefik.ingress.kubernetes.io/service.serverstransport: {{ .transportRef | quote }}
{{- end }}
{{- end -}}

{{/* Whether a serversTransport block is enabled. Uses the hasKey
pattern because `default true` would treat an explicit `enabled: false` as
empty and turn it back on. Args (dict): st (the serversTransport dict),
default (bool). Returns "true"/"false". */}}
{{- define "dagger-kubernetes.serversTransportEnabled" -}}
{{- $enabled := .default -}}
{{- if hasKey .st "enabled" -}}{{- $enabled = .st.enabled -}}{{- end -}}
{{- $enabled -}}
{{- end -}}

{{/* Validate the per-router timeout pair of a Traefik block (rendered only
when routerTimeouts is true, Traefik >= v3.8): duration grammar plus the
v3.8 rule that readTimeout must not be longer than writeTimeout when both
are set and writeTimeout is non-zero (Traefik disables the router
otherwise). Args (dict): t (the block's traefik dict), name (block label
for messages), readDefault (e.g. "3600s" control / "300s" mirror). */}}
{{- define "dagger-kubernetes.validateRouterTimeouts" -}}
{{- if .t.routerTimeouts -}}
{{- $read := include "dagger-kubernetes.validateDurationOrZero" (.t.readTimeout | default .readDefault) -}}
{{- $write := include "dagger-kubernetes.validateDurationOrZero" (.t.writeTimeout | default "0s") -}}
{{- $readSec := float64 (include "dagger-kubernetes.durationSecondsOrZero" $read) -}}
{{- $writeSec := float64 (include "dagger-kubernetes.durationSecondsOrZero" $write) -}}
{{- if and (gt $writeSec 0.0) (gt $readSec $writeSec) -}}
{{- fail (printf "%s.readTimeout (%s) must not be longer than writeTimeout (%s): Traefik v3.8+ disables the router otherwise" .name $read $write) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* Fail-closed validation of every Traefik mode in the values. Invoked from
the templates that render ingress/service resources (idempotent). Checks:
- controller enums (control + mirror blocks);
- dataIngress.passthroughVia enum (a typo must not silently render nothing);
- traefik.io/v1alpha1 capability when a Traefik CRD mode is active;
- dataIngress.host non-empty and different from every HTTP host when
  passthroughVia=ingressRouteTCP (TCP routers win over HTTP routers on the
  same entrypoint: a colliding SNI would hijack control-plane traffic);
- Traefik duration grammar on every timeout value in an active Traefik block
  (Go units only, no d/w; literal "0" allowed);
- entryPoints non-empty when a block is in Traefik mode;
- rootCAKind enum + rootCAName required for Secret refs and for the mirror
  transport (no default CA there);
- readTimeout must not be longer than writeTimeout when both are set and
  writeTimeout is non-zero (Traefik v3.8 disables the router otherwise). */}}
{{- define "dagger-kubernetes.validateTraefik" -}}
{{- $root := . -}}
{{- $ingressCtl := include "dagger-kubernetes.ingressController" (dict "root" $root "block" $root.Values.ingress "name" "ingress") -}}
{{- $mirrorBlock := $root.Values.imageCache.registryIngress | default dict -}}
{{- $mirrorCtl := include "dagger-kubernetes.ingressController" (dict "root" $root "block" $mirrorBlock "name" "imageCache.registryIngress") -}}
{{- $via := default "annotation" $root.Values.dataIngress.passthroughVia -}}
{{- if not (or (eq $via "annotation") (eq $via "transportServer") (eq $via "ingressRouteTCP")) -}}
{{- fail (printf "dataIngress.passthroughVia must be one of \"annotation\", \"transportServer\", \"ingressRouteTCP\", got %q" $via) -}}
{{- end -}}
{{- $traefikAPI := $root.Capabilities.APIVersions.Has "traefik.io/v1alpha1" -}}
{{- $controlST := ($root.Values.ingress.traefik | default dict).serversTransport | default dict -}}
{{- $controlSTEnabled := eq (include "dagger-kubernetes.serversTransportEnabled" (dict "st" $controlST "default" true)) "true" -}}
{{- $mirrorST := ($mirrorBlock.traefik | default dict).serversTransport | default dict -}}
{{- if and (eq $via "ingressRouteTCP") $root.Values.dataIngress.enabled (not $traefikAPI) -}}
{{- fail "dataIngress.passthroughVia=ingressRouteTCP requires the traefik.io/v1alpha1 API: install the Traefik v3 CRDs and enable the kubernetesCRD provider, declare the API for offline renders (--api-versions traefik.io/v1alpha1), or select a different passthroughVia" -}}
{{- end -}}
{{- if and (eq $ingressCtl "traefik") $controlSTEnabled (not $traefikAPI) -}}
{{- fail "ingress.controller=traefik with ingress.traefik.serversTransport.enabled requires the traefik.io/v1alpha1 API: install the Traefik v3 CRDs and enable the kubernetesCRD provider, declare the API for offline renders (--api-versions traefik.io/v1alpha1), set ingress.traefik.serversTransport.enabled=false, or select a different controller" -}}
{{- end -}}
{{- if and (eq $mirrorCtl "traefik") $mirrorST.enabled (not $traefikAPI) -}}
{{- fail "imageCache.registryIngress.controller=traefik with traefik.serversTransport.enabled requires the traefik.io/v1alpha1 API: install the Traefik v3 CRDs and enable the kubernetesCRD provider, declare the API for offline renders (--api-versions traefik.io/v1alpha1), set traefik.serversTransport.enabled=false, or select a different controller" -}}
{{- end -}}
{{- if and (eq $via "ingressRouteTCP") $root.Values.dataIngress.enabled -}}
{{- $dataHost := required "dataIngress.host is required when dataIngress.passthroughVia=ingressRouteTCP (the IngressRouteTCP HostSNI match needs the exact dedicated data host)" $root.Values.dataIngress.host -}}
{{- if regexMatch "[*`]" $dataHost -}}
{{- fail (printf "dataIngress.host %q must be an exact dedicated hostname: wildcards (*) and backticks are not allowed in the IngressRouteTCP HostSNI match — Traefik evaluates TCP routers before HTTP routers on the same entrypoint, so a wildcard would hijack every TLS host on the entrypoint into the data plane, and a backtick would break out of the Traefik rule expression" $dataHost) -}}
{{- end -}}
{{- range $root.Values.ingress.hosts -}}
{{- if eq .host $dataHost -}}
{{- fail (printf "dataIngress.host %q collides with an ingress.hosts[] host: Traefik evaluates TCP routers before HTTP routers on the same entrypoint, so the data HostSNI match would hijack control-plane traffic — use a dedicated data host" $dataHost) -}}
{{- end -}}
{{- end -}}
{{- if and $root.Values.gateway.enabled $root.Values.gateway.control.enabled (eq $root.Values.gateway.control.host $dataHost) -}}
{{- fail (printf "dataIngress.host %q collides with gateway.control.host: Traefik evaluates TCP routers before HTTP routers on the same entrypoint — use a dedicated data host" $dataHost) -}}
{{- end -}}
{{- if and $root.Values.gateway.enabled $root.Values.gateway.data.enabled (eq $root.Values.gateway.data.host $dataHost) -}}
{{- fail (printf "dataIngress.host %q collides with gateway.data.host — use a dedicated data host" $dataHost) -}}
{{- end -}}
{{- if and $root.Values.imageCache.enabled $root.Values.imageCache.registryIngress.enabled (eq $root.Values.imageCache.registryIngress.host $dataHost) -}}
{{- fail (printf "dataIngress.host %q collides with imageCache.registryIngress.host: Traefik evaluates TCP routers before HTTP routers on the same entrypoint — use a dedicated data host" $dataHost) -}}
{{- end -}}
{{- end -}}
{{- if eq $ingressCtl "traefik" -}}
{{- $t := $root.Values.ingress.traefik | default dict -}}
{{- if and (hasKey $t "entryPoints") (empty $t.entryPoints) -}}
{{- fail "ingress.traefik.entryPoints must not be empty when ingress.controller=traefik" -}}
{{- end -}}
{{- $_ := include "dagger-kubernetes.validateRouterTimeouts" (dict "t" $t "name" "ingress.traefik" "readDefault" "3600s") -}}
{{- if $controlSTEnabled -}}
{{- $_ := include "dagger-kubernetes.validateDurationOrZero" ($controlST.dialTimeout | default "30s") -}}
{{- $_ := include "dagger-kubernetes.validateDurationOrZero" ($controlST.responseHeaderTimeout | default "0s") -}}
{{- $_ := include "dagger-kubernetes.validateDurationOrZero" ($controlST.idleConnTimeout | default "90s") -}}
{{- $kind := $controlST.rootCAKind | default "ConfigMap" -}}
{{- if not (or (eq $kind "ConfigMap") (eq $kind "Secret")) -}}
{{- fail (printf "ingress.traefik.serversTransport.rootCAKind must be \"ConfigMap\" or \"Secret\", got %q" $kind) -}}
{{- end -}}
{{- if and (eq $kind "Secret") (empty $controlST.rootCAName) -}}
{{- fail "ingress.traefik.serversTransport.rootCAName is required when rootCAKind=\"Secret\" (the default rootCAName is the minting-CA ConfigMap)" -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if eq $mirrorCtl "traefik" -}}
{{- $t := $mirrorBlock.traefik | default dict -}}
{{- if and (hasKey $t "entryPoints") (empty $t.entryPoints) -}}
{{- fail "imageCache.registryIngress.traefik.entryPoints must not be empty when imageCache.registryIngress.controller=traefik" -}}
{{- end -}}
{{- $_ := include "dagger-kubernetes.validateRouterTimeouts" (dict "t" $t "name" "imageCache.registryIngress.traefik" "readDefault" "300s") -}}
{{- if $mirrorST.enabled -}}
{{- $_ := include "dagger-kubernetes.validateDurationOrZero" ($mirrorST.dialTimeout | default "30s") -}}
{{- $_ := include "dagger-kubernetes.validateDurationOrZero" ($mirrorST.responseHeaderTimeout | default "0s") -}}
{{- $_ := include "dagger-kubernetes.validateDurationOrZero" ($mirrorST.idleConnTimeout | default "90s") -}}
{{- $kind := $mirrorST.rootCAKind | default "ConfigMap" -}}
{{- if not (or (eq $kind "ConfigMap") (eq $kind "Secret")) -}}
{{- fail (printf "imageCache.registryIngress.traefik.serversTransport.rootCAKind must be \"ConfigMap\" or \"Secret\", got %q" $kind) -}}
{{- end -}}
{{- if empty $mirrorST.rootCAName -}}
{{- fail "imageCache.registryIngress.traefik.serversTransport.rootCAName is required when serversTransport.enabled=true (the mirror has no default CA: point it at the CA that signed the mirror cert, e.g. imageCache.tls.caSecretName with rootCAKind=\"Secret\")" -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
