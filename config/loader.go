package config

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	raftconfig "github.com/disaster37/go-raft/config"
	sgconfig "github.com/disaster37/go-secguard/config"
	"github.com/spf13/viper"
	"gopkg.in/yaml.v3"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// validation pairs an error-prefix with the validator that produces the
// underlying error, so the supervisor and CI-wrapper load paths can share the
// same validators while enabling different subsets.
type validation struct {
	wrap string
	fn   func(*domain.Config) error
}

// supervisorValidations is the full set, in the exact order they previously
// ran inline in Load — order matters because the first failure wins and
// determines the returned error string.
var supervisorValidations = []validation{
	{wrap: "validate auth config", fn: validateAuthConfig},
	{wrap: "validate security config", fn: validateSecurityConfig},
	{wrap: "validate ca config", fn: validateCAConfig},
	{wrap: "validate raft tls config", fn: validateRaftTLSConfig},
	{wrap: "validate raft autopilot config", fn: validateRaftAutopilotConfig},
	{wrap: "validate raft performance multiplier", fn: validateRaftPerformanceMultiplier},
	{wrap: "validate raft livez watchdog config", fn: validateRaftWatchdog},
	{wrap: "validate oauth revalidation config", fn: validateOAuthRevalidation},
	{wrap: "validate group mappings", fn: validateGroupMappings},
	{wrap: "validate project mappings", fn: validateProjectMappings},
	{wrap: "validate group mapping default limit", fn: validateOAuthGroupMappingDefaultLimit},
	{wrap: "validate oauth admin_groups", fn: validateOAuthAdminGroups},
	{wrap: "validate server config", fn: validateServerConfig},
	{wrap: "validate forward retry config", fn: validateForwardRetry},
	{wrap: "validate org config", fn: validateOrgConfig},
	{wrap: "validate fleet config", fn: validateFleetConfig},
	{wrap: "validate cli config", fn: validateCLIConfig},
	{wrap: "validate image cache config", fn: validateImageCacheConfig},
	{wrap: "validate ci config", fn: validateCIConfig},
	{wrap: "validate otel config", fn: validateOTelConfig},
	{wrap: "validate pipeline metrics config", fn: validatePipelineMetricsConfig},
	{wrap: "validate remote cache config", fn: validateRemoteCacheConfig},
	{wrap: "validate checks config", fn: validateChecksConfig},
	{wrap: "validate workflows config", fn: validateWorkflowsConfig},
	{wrap: "validate graphql config", fn: validateGraphQLConfig},
	{wrap: "validate forge config", fn: validateForgeConfig},
}

// ciWrapperValidations is the client-relevant subset. The wrapper consumes only
// cfg.CI.Jenkins.StepsPollInterval / StepsMaxDepth (resolveSteps) and reads
// cfg.Server.PublicURL, cfg.LogLevel, cfg.LogFormat as optional inputs, so
// validateCIConfig is the only validation that guards values it actually uses.
var ciWrapperValidations = []validation{
	{wrap: "validate ci config", fn: validateCIConfig},
}

// runValidations runs each validation in order and wraps the first error with
// its prefix, preserving the exact historical error strings.
func runValidations(cfg *domain.Config, validations []validation) error {
	for _, v := range validations {
		if err := v.fn(cfg); err != nil {
			return fmt.Errorf("%s: %w", v.wrap, err)
		}
	}
	return nil
}

// load reads, decodes, and validates the configuration file with the supplied
// validation profile.
func load(configFile string, validations []validation) (*domain.Config, error) {
	v := viper.New()

	v.SetConfigFile(configFile)
	v.SetConfigType("yaml")

	v.SetEnvPrefix("DAGGER_KUBERNETES")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))

	v.SetDefault("server.control_addr", ":8080")
	v.SetDefault("server.data_addr", ":8443")
	v.SetDefault("server.data_hostname", "data.supv.example.com")
	v.SetDefault("server.public_url", "https://supv.example.com")
	v.SetDefault("server.max_data_conns", 2048)
	v.SetDefault("server.control_read_timeout", 60*time.Second)
	v.SetDefault("server.control_write_timeout", 60*time.Second)
	v.SetDefault("server.control_idle_timeout", 120*time.Second)
	v.SetDefault("server.control_keep_alive_timeout", 120*time.Second)
	v.SetDefault("server.max_control_conns", 4096)
	v.SetDefault("server.metrics_require_auth", true)
	v.SetDefault("server.metrics_auth_token_file", "")
	v.SetDefault("server.otel_ingest_per_account_rpm", 120)
	v.SetDefault("server.internal_control_url", "")
	v.SetDefault("server.internal_data_host", "")
	v.SetDefault("server.forward_retry.enabled", true)
	v.SetDefault("server.forward_retry.max_attempts", 3)
	v.SetDefault("server.forward_retry.per_attempt_timeout", "2s")
	v.SetDefault("server.forward_retry.total_budget", "5s")
	v.SetDefault("server.forward_retry.retry_after_seconds", 1)
	v.SetDefault("server.forward_retry.response_header_timeout", "15m")

	v.SetDefault("auth.internal.enabled", true)
	v.SetDefault("auth.internal.tokens_file", "/etc/dagger-kubernetes/tokens")
	v.SetDefault("auth.oauth.enabled", false)
	v.SetDefault("auth.oauth.provider", "github")
	v.SetDefault("auth.oauth.client_id", "")
	v.SetDefault("auth.oauth.client_secret", "")
	v.SetDefault("auth.oauth.redirect_url", "")
	v.SetDefault("auth.oauth.allowed_orgs", []string{})
	v.SetDefault("auth.oauth.allowed_teams", []string{})
	v.SetDefault("auth.oauth.allowed_groups", []string{})
	v.SetDefault("auth.oauth.group_mappings", []domain.GroupMappingRule{})
	v.SetDefault("auth.oauth.mapped_group_max_runner_sessions", 0)
	v.SetDefault("auth.oauth.admin_groups", []string{})
	v.SetDefault("auth.oauth.default_group", "")
	v.SetDefault("auth.oauth.cookie_secure", false)
	v.SetDefault("auth.oauth.issuer_url", "")
	v.SetDefault("auth.oauth.scopes", []string{"openid", "profile", "email", "groups", "offline_access"})
	v.SetDefault("auth.oauth.username_claim", "preferred_username")
	v.SetDefault("auth.oauth.groups_claim", "groups")
	v.SetDefault("auth.oauth.ca_cert_path", "")
	v.SetDefault("auth.oauth.revalidate_interval", 5*time.Minute)
	v.SetDefault("auth.oauth.revalidate_grace", time.Hour)
	v.SetDefault("auth.oauth.revalidate_fail_open", false)
	v.SetDefault("auth.oauth.session_max_age", 0)

	v.SetDefault("attribution.project_mappings", []domain.ProjectMappingRule{})

	v.SetDefault("org.default.display_name", domain.DefaultOrgDisplayName)
	v.SetDefault("org.default_quotas.max_groups.soft", 0)
	v.SetDefault("org.default_quotas.max_groups.hard", 0)
	v.SetDefault("org.default_quotas.max_projects.soft", 0)
	v.SetDefault("org.default_quotas.max_projects.hard", 0)
	v.SetDefault("org.default_quotas.max_members.soft", 0)
	v.SetDefault("org.default_quotas.max_members.hard", 0)
	v.SetDefault("org.default_quotas.max_concurrent_sessions.soft", 0)
	v.SetDefault("org.default_quotas.max_concurrent_sessions.hard", 0)
	v.SetDefault("org.default_quotas.max_engines.soft", 0)
	v.SetDefault("org.default_quotas.max_engines.hard", 0)
	v.SetDefault("org.default_quotas.max_cache_bytes.soft", 0)
	v.SetDefault("org.default_quotas.max_cache_bytes.hard", 0)
	v.SetDefault("org.default_quotas.max_pipeline_retention", time.Duration(0))

	v.SetDefault("auth.jwt.secret", "")
	v.SetDefault("auth.jwt.access_ttl", 15*time.Minute)
	v.SetDefault("auth.jwt.refresh_ttl", 168*time.Hour) // 7d

	v.SetDefault("auth.token.encryption_key", "")

	v.SetDefault("auth.bootstrap_admin.username", "admin")
	v.SetDefault("auth.bootstrap_admin.password", "")
	v.SetDefault("auth.bootstrap_admin.password_file", "")

	v.SetDefault("auth.device.code_ttl", 10*time.Minute)
	v.SetDefault("auth.device.poll_interval", 5*time.Second)

	v.SetDefault("auth.cookie.access_name", "dagger_kubernetes_access")
	v.SetDefault("auth.cookie.refresh_name", "dagger_kubernetes_refresh")
	v.SetDefault("auth.cookie.secure", false)
	v.SetDefault("auth.cors.allowed_origins", []string{})

	// go-secguard guardrails (lockout, auth rate limit, IP bans, trusted
	// proxies). Defaults mirror go-secguard/config.DefaultConfig().
	v.SetDefault("auth.security.lockout.enabled", true)
	v.SetDefault("auth.security.lockout.max_failed_attempts", 5)
	v.SetDefault("auth.security.lockout.base_lockout", 30*time.Second)
	v.SetDefault("auth.security.lockout.max_lockout", 15*time.Minute)
	v.SetDefault("auth.security.lockout.entry_ttl", 30*time.Minute)
	v.SetDefault("auth.security.lockout.max_entries", 4096)
	v.SetDefault("auth.security.rate_limit.enabled", true)
	v.SetDefault("auth.security.rate_limit.max_requests", 60)
	v.SetDefault("auth.security.rate_limit.window", time.Minute)
	v.SetDefault("auth.security.rate_limit.login_throttle_attempts", 10)
	v.SetDefault("auth.security.rate_limit.login_throttle_window", 5*time.Minute)
	v.SetDefault("auth.security.rate_limit.max_entries", 4096)
	v.SetDefault("auth.security.ban.enabled", true)
	v.SetDefault("auth.security.ban.max_unique_failures", 10)
	v.SetDefault("auth.security.ban.ban_duration", 15*time.Minute)
	v.SetDefault("auth.security.ban.window", 5*time.Minute)
	v.SetDefault("auth.security.ban.max_entries", 4096)
	v.SetDefault("auth.security.proxy.behind_reverse_proxy", false)
	v.SetDefault("auth.security.proxy.trusted_proxy_cidrs", []string{})

	v.SetDefault("database.dir", "/var/lib/dagger-kubernetes")

	v.SetDefault("raft.node_id", "")
	v.SetDefault("raft.bind_addr", ":8081")
	v.SetDefault("raft.advertise_addr", "")
	v.SetDefault("raft.peers", []domain.RaftPeer{})
	v.SetDefault("raft.replicas", 1)
	v.SetDefault("raft.statefulset_name", "")
	v.SetDefault("raft.headless_service", "")
	v.SetDefault("raft.namespace", "")
	// Fully-qualified DNS names (<pod>.<headless>.<ns>.svc.<clusterDomain>)
	// avoid CoreDNS negative-cache poisoning: short names (ending at .svc)
	// go through the cache plugin which can serve stale NXDOMAIN for up to
	// 30 s, delaying Raft peer discovery during bootstrap.
	v.SetDefault("raft.cluster_domain", "cluster.local")
	v.SetDefault("raft.apply_timeout", 5*time.Second)
	v.SetDefault("raft.leader_wait_timeout", 120*time.Second)
	v.SetDefault("raft.snapshot_threshold", uint64(1000))
	v.SetDefault("raft.snapshot_interval", 10*time.Minute)
	v.SetDefault("raft.trailing_logs", uint64(256))
	v.SetDefault("raft.tls.enabled", false)
	v.SetDefault("raft.tls.dir", "")
	v.SetDefault("raft.tls.validity", 8760*time.Hour)
	v.SetDefault("raft.tls.organization", "dagger-kubernetes-raft")
	v.SetDefault("raft.tls.ca_cert", "")
	v.SetDefault("raft.tls.cert", "")
	v.SetDefault("raft.tls.key", "")
	v.SetDefault("raft.tls.ca_secret", "")
	v.SetDefault("raft.tls.ca_bootstrap", false)
	v.SetDefault("raft.tls.client_auth", true)
	v.SetDefault("raft.tls.pki_mode", "self-signed")
	v.SetDefault("raft.tls.keyring_rotation_enabled", true)
	v.SetDefault("raft.tls.rotation_check_interval", 30*time.Second)
	v.SetDefault("raft.tls.reload_poll_interval", 5*time.Second)
	v.SetDefault("raft.tls.safety_margin", 168*time.Hour) // 7d

	v.SetDefault("raft.performance_multiplier", 2.0)
	v.SetDefault("raft.raft_log_cache_size", 512)
	v.SetDefault("raft.no_snapshot_restore_on_start", false)
	v.SetDefault("raft.termination_grace_period", "60s")
	v.SetDefault("raft.livez_watchdog_interval", "10s")
	v.SetDefault("raft.livez_watchdog_threshold", "5m")
	v.SetDefault("raft.allow_unsafe_replicas", false)
	v.SetDefault("raft.recovery_mode", false)
	v.SetDefault("raft.transport_max_pool", 1)

	v.SetDefault("raft.autopilot.enabled", true)
	v.SetDefault("raft.autopilot.cleanup_dead_servers", true)
	v.SetDefault("raft.autopilot.dead_server_last_contact_threshold", "24h")
	v.SetDefault("raft.autopilot.desired_peer_reap_after", "0s")
	v.SetDefault("raft.autopilot.min_quorum", 2)
	v.SetDefault("raft.autopilot.stabilization_time", "10s")
	v.SetDefault("raft.autopilot.heartbeat_interval", "1s")

	v.SetDefault("raft.join.retry_interval", "2s")
	v.SetDefault("raft.join.max_concurrent", 20)

	v.SetDefault("raft.tls.rotation_period", "24h")
	v.SetDefault("raft.tls.ca_validity", "262800h") // 30 years

	// Bare-name defaults are non-K8s (dev / docker-compose) fallbacks. On
	// Kubernetes, in-cluster endpoints MUST use <service>.<namespace>.svc
	// (never a bare name or a .svc.<cluster-domain> FQDN) so a single `.svc`
	// NO_PROXY entry covers every in-cluster component when HTTP_PROXY is set
	// on the supervisor (see CONTRIBUTING.md). The Helm chart auto-wires the
	// .svc form.
	v.SetDefault("telemetry.collector_url", "http://otel-collector:4318")
	v.SetDefault("telemetry.tempo_url", "http://tempo:3200")
	v.SetDefault("telemetry.loki_url", "http://loki:3100")
	v.SetDefault("telemetry.victoria_url", "http://victoria:8428")

	// Shared S3 client config for the CLI cache (cli.enabled).
	// cache.s3.bucket is also the default bucket for the CLI cache
	// (cli.s3_bucket).
	v.SetDefault("cache.s3.bucket", "")
	v.SetDefault("cache.s3.region", "us-east-1")
	v.SetDefault("cache.s3.endpoint", "")
	v.SetDefault("cache.s3.use_ssl", true)
	v.SetDefault("cache.s3.access_key", "")
	v.SetDefault("cache.s3.secret_key", "")

	v.SetDefault("cache.remote.enabled", false)
	v.SetDefault("cache.remote.bucket", "")
	v.SetDefault("cache.remote.prefix", "remote-cache")
	v.SetDefault("cache.remote.s3_engine_endpoint", "")
	v.SetDefault("cache.remote.index_path", "/var/cache/dagger-kubernetes/remotecache.db")
	v.SetDefault("cache.remote.ttl", 720*time.Hour)
	v.SetDefault("cache.remote.max_bytes", int64(100<<30))
	v.SetDefault("cache.remote.workers", 16)
	v.SetDefault("cache.remote.pack_max_member_bytes", int64(4<<20))
	v.SetDefault("cache.remote.gc_interval", 5*time.Minute)

	// Local image mirrors (Zot) the supervisor lists/prunes over their OCI
	// Distribution v2 API. Admin-visible/read-only; the Helm chart renders the
	// block from what it deploys.
	v.SetDefault("graphql.introspection_enabled", false)
	v.SetDefault("graphql.max_depth", 15)
	v.SetDefault("graphql.max_selections", 250)
	v.SetDefault("graphql.max_query_bytes", 65536)
	v.SetDefault("graphql.max_parallelism", 10)
	v.SetDefault("graphql.log_queries", false)

	v.SetDefault("image_cache.mirrors", []domain.ImageCacheMirror{})
	v.SetDefault("image_cache.tls_ca_path", "")
	v.SetDefault("image_cache.gc.enabled", false)
	v.SetDefault("image_cache.gc.max_age", "168h") // 7d
	v.SetDefault("image_cache.gc.schedule", "1h")
	v.SetDefault("image_cache.gc.dry_run", false)

	v.SetDefault("history.gc.enabled", false)
	v.SetDefault("history.gc.max_age", "720h") // 30d
	v.SetDefault("history.gc.schedule", "1h")

	v.SetDefault("pipeline.disconnect_grace", 0) // 0 = immediate
	v.SetDefault("pipeline.stale_sweep.enabled", true)
	v.SetDefault("pipeline.stale_sweep.schedule", time.Minute)
	v.SetDefault("pipeline.stale_sweep.stale_after", 5*time.Minute)
	v.SetDefault("pipeline.metrics.enabled", true)
	v.SetDefault("pipeline.metrics.step", 15*time.Second)
	v.SetDefault("pipeline.metrics.rate_window", time.Minute)
	v.SetDefault("pipeline.metrics.record_interval", 15*time.Second)
	v.SetDefault("pipeline.metrics.max_record_window", 24*time.Hour)

	v.SetDefault("fleet.namespace", "dagger-kubernetes")
	v.SetDefault("fleet.max_replicas_per_version", 3)
	v.SetDefault("fleet.max_sessions_per_replica", 8)
	v.SetDefault("fleet.replica_idle_ttl", 5*time.Minute)
	v.SetDefault("fleet.version_retention", 24*time.Hour)
	v.SetDefault("fleet.engine_wait_ready_timeout", "10m")
	v.SetDefault("fleet.engine_image_registry", "registry.dagger.io/engine")
	v.SetDefault("fleet.engine_storage_class", "")
	v.SetDefault("fleet.engine_storage_size", "50Gi")
	v.SetDefault("fleet.engine_pvc_labels", map[string]string{})
	v.SetDefault("fleet.engine_cpu_request", "500m")
	v.SetDefault("fleet.engine_cpu_limit", "2000m")
	v.SetDefault("fleet.engine_memory_request", "1Gi")
	v.SetDefault("fleet.engine_memory_limit", "8Gi")
	v.SetDefault("fleet.engine_termination_grace_seconds", 420)
	v.SetDefault("fleet.engine_node_selector", map[string]string{})
	v.SetDefault("fleet.engine_tolerations", []string{})
	v.SetDefault("fleet.engine_extra_args", []string{})
	v.SetDefault("fleet.engine_pull_policy", "IfNotPresent")
	v.SetDefault("fleet.engine_privileged", false)
	v.SetDefault("fleet.engine_extra_env", map[string]string{})
	v.SetDefault("fleet.engine_ca_secret", "")
	v.SetDefault("fleet.engine_ca_secret_key", "ca.crt")
	v.SetDefault("fleet.engine_debug", false)
	v.SetDefault("fleet.engine_log_format", "json")
	v.SetDefault("fleet.engine_registry_mirrors", map[string][]string{})
	v.SetDefault("fleet.engine_registry_mirrors_http", []string{})
	v.SetDefault("fleet.engine_extra_env_from", map[string]domain.EnvVarSource{})
	v.SetDefault("fleet.isolation", "per_org")

	v.SetDefault("ca.minting_ca_secret", "supervisor-minting-ca")
	v.SetDefault("ca.minting_ca_configmap", "supervisor-minting-ca-bundle")
	v.SetDefault("ca.client_cert_ttl", 2*time.Hour)
	v.SetDefault("ca.keyring_rotation_enabled", true)
	v.SetDefault("ca.rotation_period", 24*time.Hour)
	v.SetDefault("ca.rotation_check_interval", 30*time.Second)
	v.SetDefault("ca.validity", 8760*time.Hour)      // 1y
	v.SetDefault("ca.ca_validity", 262800*time.Hour) // 30y
	v.SetDefault("ca.safety_margin", 168*time.Hour)  // 7d

	v.SetDefault("lease_ttl", 2*time.Minute)

	v.SetDefault("supervisor.dataplane.tls.provider", "embedded")
	v.SetDefault("supervisor.dataplane.tls.ca_path", "/var/lib/dagger-kubernetes/ca")
	v.SetDefault("supervisor.dataplane.tls.cert_path", "/etc/dagger-kubernetes/tls/tls.crt")
	v.SetDefault("supervisor.dataplane.tls.key_path", "/etc/dagger-kubernetes/tls/tls.key")
	v.SetDefault("supervisor.dataplane.tls.reload_poll_interval", 5*time.Second)
	v.SetDefault("supervisor.cache_scratch.size_limit", "8Gi")
	v.SetDefault("supervisor.gomemlimit", "")

	v.SetDefault("version.floor", "v0.19.0")
	v.SetDefault("version.allowlist", []string{})

	v.SetDefault("ci.github.job_summary", true)
	v.SetDefault("ci.github.check_runs", true)
	v.SetDefault("ci.jenkins.dynamic_stages", true)
	v.SetDefault("ci.jenkins.steps_poll_interval", 2*time.Second)
	v.SetDefault("ci.jenkins.steps_max_depth", 8)
	v.SetDefault("ci.drone.config_extension", true)

	v.SetDefault("cli.enabled", true)
	v.SetDefault("cli.cache_repo", "dagger-kubernetes/cli-cache")
	v.SetDefault("cli.release_list_ttl", time.Hour)
	v.SetDefault("cli.download_timeout", 5*time.Minute)
	v.SetDefault("cli.s3_bucket", "")
	v.SetDefault("cli.s3_prefix", "cli-cache")
	v.SetDefault("cli.upstream.releases_url", "https://api.github.com/repos/dagger/dagger/releases")
	v.SetDefault("cli.upstream.download_base", "https://github.com/dagger/dagger/releases/download")
	v.SetDefault("cli.upstream.github_token", "")
	v.SetDefault("cli.ci_wrapper_path", "/usr/local/bin/dagger-kubernetes-ci")
	v.SetDefault("cli.include_prereleases", false)

	v.SetDefault("log_level", "info")
	v.SetDefault("log_format", "json")

	v.SetDefault("otel.otlp_endpoint", "")
	v.SetDefault("otel.ingest_max_body_size", int64(64<<20)) // 64 MiB
	v.SetDefault("otel.max_inflight_bytes", int64(256<<20))  // 256 MiB

	v.SetDefault("checks.enabled", true)
	v.SetDefault("checks.namespace", "")
	v.SetDefault("checks.job_image", "ghcr.io/disaster37/dagger-kubernetes:latest")
	v.SetDefault("checks.job_image_pull_secrets", []string{})
	v.SetDefault("checks.timeout", 30*time.Minute)
	v.SetDefault("checks.webhook_dedup_processing_timeout", 5*time.Minute)
	v.SetDefault("checks.webhook_dedup_retention", 72*time.Hour)
	v.SetDefault("checks.silent", false)
	v.SetDefault("checks.affected_only", false)

	v.SetDefault("workflows.enabled", true)
	v.SetDefault("workflows.namespace", "")
	v.SetDefault("workflows.job_image", "ghcr.io/disaster37/dagger-kubernetes:latest")
	v.SetDefault("workflows.job_image_pull_secrets", []string{})
	v.SetDefault("workflows.default_timeout", 30*time.Minute)
	v.SetDefault("workflows.max_parallel", 8)
	v.SetDefault("workflows.silent", false)
	v.SetDefault("workflows.discovery_paths", []string{".dagger/workflows"})

	v.SetDefault("forge.github_api_url", "https://api.github.com")
	v.SetDefault("forge.gitlab_api_url", "https://gitlab.com/api/v4")
	v.SetDefault("forge.gitea_api_url", "")
	v.SetDefault("forge.webhook_secret", "")
	v.SetDefault("forge.github.allowed_api_urls", []string{})
	v.SetDefault("forge.github.ca_cert_path", "")
	v.SetDefault("forge.github.http_timeout", 15*time.Second)
	v.SetDefault("forge.github.oauth.enabled", false)
	v.SetDefault("forge.github.oauth.client_id", "")
	v.SetDefault("forge.github.oauth.client_secret", "")
	v.SetDefault("forge.github.oauth.oauth_base_url", "https://github.com")
	v.SetDefault("forge.github.oauth.scopes", []string{"repo", "read:org", "admin:repo_hook"})
	v.SetDefault("forge.github.oauth.state_ttl", 10*time.Minute)
	v.SetDefault("forge.github.oauth.device_flow_enabled", true)
	v.SetDefault("forge.github.oauth.allowed_redirect_uris", []string{})
	v.SetDefault("forge.github.oauth.refresh_enabled", true)
	v.SetDefault("forge.github.oauth.refresh_skew", 5*time.Minute)
	v.SetDefault("forge.github.default_events.default_branch", true)
	v.SetDefault("forge.github.default_events.pull_request", true)
	v.SetDefault("forge.github.default_events.branch_push", true)
	v.SetDefault("forge.github.webhook_bridge.url", "")
	v.SetDefault("forge.github.approval_tag", "/dagger-approve")
	v.SetDefault("forge.github.telemetry_provisioning_enabled", false)
	v.SetDefault("forge.webhook_rate_limit.enabled", true)
	v.SetDefault("forge.webhook_rate_limit.per_source_per_minute", 60)
	v.SetDefault("forge.webhook_rate_limit.per_org_per_minute", 300)
	v.SetDefault("forge.webhook_rate_limit.burst", 10)

	v.AutomaticEnv()

	if err := v.ReadInConfig(); err != nil {
		var nf viper.ConfigFileNotFoundError
		if !errors.As(err, &nf) && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("read config: %w", err)
		}
	}

	var cfg domain.Config
	if err := unmarshalConfig(v, &cfg, configFile); err != nil {
		return nil, fmt.Errorf("unmarshal config: %w", err)
	}

	if err := runValidations(&cfg, validations); err != nil {
		return nil, err
	}

	return &cfg, nil
}

// Load loads and fully validates the supervisor configuration.
func Load(configFile string) (*domain.Config, error) {
	return load(configFile, supervisorValidations)
}

// LoadForCIWrapper loads configuration for the CI wrapper, validating only the
// client-relevant fields (ci.jenkins.*) and skipping supervisor-only
// validation (server.public_url, cli.s3_bucket, auth, fleet, image cache,
// OTel, pipeline metrics).
func LoadForCIWrapper(configFile string) (*domain.Config, error) {
	return load(configFile, ciWrapperValidations)
}

// unmarshalConfig decodes the merged Viper settings into cfg. It deliberately
// does NOT use viper.Unmarshal: Viper rebuilds the settings tree by splitting
// every flat key on "." (viper.getSettings), which corrupts map keys that
// themselves contain dots — Longhorn PVC label keys such as
// "recurring-job-group.longhorn.io/nobackup", registry hostnames such as
// "docker.io"/"ghcr.io" in fleet.engine_registry_mirrors, env names such as
// "http.proxy" in fleet.engine_extra_env_from, etc. Instead the tree is
// rebuilt leaf-by-leaf following the real nested structure of the sources
// (see collectSettings) and then decoded with mapstructure using the same
// weak-typing hooks Viper uses, plus a duration parser that also accepts day
// ("d") and week ("w") units, which Go's time.ParseDuration rejects with
// "unknown unit".
//
// To preserve the original case of map keys (which Viper lowercases
// internally), the raw config file is read via yaml.v3 and used as a
// case-preserving reference during settings tree construction.
func unmarshalConfig(v *viper.Viper, cfg *domain.Config, configFile string) error {
	rawConfig := readRawConfig(configFile)
	return decodeSettings(collectSettings(v, rawConfig), cfg)
}

// decodeSettings decodes the nested settings map into result using the same
// weak-typing semantics Viper uses. See unmarshalConfig for why this replaces
// viper.Unmarshal. It delegates to the shared go-raft config decoder so the
// weak-slice and extended-duration hooks stay identical across projects.
func decodeSettings(settings map[string]any, result any) error {
	return raftconfig.DecodeSettings(settings, result)
}

// readRawConfig reads the YAML config file into a case-preserving map.
// Returns nil if the file cannot be read (e.g. missing, env-only config).
func readRawConfig(configFile string) map[string]any {
	if configFile == "" {
		return nil
	}
	// #nosec G304 -- configFile is an intentional user-provided path.
	raw, err := os.ReadFile(configFile)
	if err != nil {
		return nil
	}
	var m map[string]any
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return m
}

// collectSettings rebuilds the merged settings as a nested map. Each leaf key
// reported by viper.AllKeys is resolved with v.Get (which applies the
// override/flags/env/config/defaults priority and resolves map keys
// containing dots via prefix search) and inserted by walking the real key
// structure of the sources, so dotted map keys are preserved instead of being
// split into nested maps.
//
// rawConfig is an optional case-preserving map from the config file, used to
// recover the original case of map keys that Viper lowercases internally.
func collectSettings(v *viper.Viper, rawConfig map[string]any) map[string]any {
	settings := map[string]any{}
	for _, key := range v.AllKeys() {
		val := v.Get(key)
		if val == nil {
			continue
		}
		// Viper returns both individual leaf keys and the whole map
		// as a single key (e.g. fleet.engine_extra_env_from). The
		// whole map has lowercased keys and would overwrite the
		// case-corrected subtree built from individual leaf keys.
		// Skip non-leaf map values — the leaf keys cover them.
		if _, isMap := val.(map[string]interface{}); isMap {
			continue
		}
		insertSetting(v, settings, key, val, rawConfig)
	}
	return settings
}

// insertSetting inserts val for the dot-joined flat key into dst. At each
// level the walk consults the source subtree (via v.Get of the prefix
// traversed so far) to find the longest remaining prefix that is an actual
// map key, so keys containing dots stay intact. When no structural hint is
// available the walk falls back to consuming a single path element.
//
// rawConfig is an optional case-preserving map from the original config file.
// When non-nil, each map key discovered via exactKeyPrefix is looked up
// case-insensitively in the corresponding rawConfig subtree to recover the
// original case that Viper lowercased.
func insertSetting(v *viper.Viper, dst map[string]any, key string, val any, rawConfig map[string]any) {
	parts := strings.Split(key, ".")
	cur := dst
	curRaw := rawConfig
	prefix := ""
	i := 0
	for i < len(parts) {
		rest := strings.Join(parts[i:], ".")
		keyPart := exactKeyPrefix(v.Get(prefix), rest)
		if keyPart == "" {
			keyPart = parts[i]
		}
		// Recover original case from the raw config file when available.
		if curRaw != nil {
			if rawKey := casePreservingKey(curRaw, keyPart); rawKey != "" {
				keyPart = rawKey
			}
		}
		consumed := strings.Split(keyPart, ".")
		if i+len(consumed) >= len(parts) {
			cur[keyPart] = val
			return
		}
		next, ok := cur[keyPart].(map[string]any)
		if !ok {
			next = map[string]any{}
			cur[keyPart] = next
		}
		cur = next
		// Walk rawConfig alongside the source tree.
		if curRaw != nil {
			if rawNext, ok := curRaw[keyPart].(map[string]any); ok {
				curRaw = rawNext
			} else {
				curRaw = nil
			}
		}
		if prefix != "" {
			prefix += "."
		}
		prefix += keyPart
		i += len(consumed)
	}
}

// casePreservingKey returns the key in m that matches lowerKey
// case-insensitively, or "" if no match is found.
func casePreservingKey(m map[string]any, lowerKey string) string {
	for k := range m {
		if strings.EqualFold(k, lowerKey) {
			return k
		}
	}
	return ""
}

// exactKeyPrefix returns the longest prefix of the dot-joined key that exists
// as an actual map key in src, or "" if none does. It is the structural probe
// that keeps map keys containing dots intact during insertSetting.
func exactKeyPrefix(src any, key string) string {
	m, ok := src.(map[string]any)
	if !ok {
		// Viper stores defaults declared with a concrete Go map type (e.g.
		// map[string]string for fleet.engine_pvc_labels) with that type;
		// normalize so probing works there too.
		typed, okTyped := src.(map[string]string)
		if !okTyped {
			return ""
		}
		m = make(map[string]any, len(typed))
		for k, val := range typed {
			m[k] = val
		}
	}
	parts := strings.Split(key, ".")
	for i := len(parts); i >= 1; i-- {
		candidate := strings.Join(parts[:i], ".")
		if _, ok := m[candidate]; ok {
			return candidate
		}
	}
	return ""
}

// parseExtendedDuration parses a duration like time.ParseDuration but
// additionally accepts day ("d") and week ("w") units, so values such as
// "7d", "1w" or "1.5d12h" work. It delegates to the shared go-raft parser.
func parseExtendedDuration(s string) (time.Duration, error) {
	return raftconfig.ParseExtendedDuration(s)
}

// validateServerConfig ensures server.public_url is an absolute http(s) URL
// with a host (validated via PipelineViewURL with a placeholder trace ID),
// since it doubles as the pipeline-view base URL. Fails fast at startup when
// it is not.
func validateServerConfig(cfg *domain.Config) error {
	if cfg.Server.PublicURL == "" {
		return fmt.Errorf("server.public_url must be set so a pipeline view URL can be derived")
	}
	if _, err := domain.PipelineViewURL(cfg.Server.PublicURL, "traceid-placeholder"); err != nil {
		return fmt.Errorf("server.public_url: %w", err)
	}
	return nil
}

// validateForwardRetry bounds the follower->leader forward retry policy. The
// total budget must stay below typical client and ingress timeouts so a retried
// request can never outlive the caller's patience.
func validateForwardRetry(cfg *domain.Config) error {
	r := cfg.Server.ForwardRetry
	// The response-header timeout bounds the whole leader wait (transport
	// level), so it is validated even when retries are disabled, and it must
	// cover the leader's provisioning budget or a slow provision could never
	// complete through a follower (ADR-073).
	if r.ResponseHeaderTimeout <= 0 {
		return fmt.Errorf("server.forward_retry.response_header_timeout must be > 0, got %s", r.ResponseHeaderTimeout)
	}
	if r.ResponseHeaderTimeout > time.Hour {
		return fmt.Errorf("server.forward_retry.response_header_timeout must be <= 1h, got %s", r.ResponseHeaderTimeout)
	}
	if cfg.Fleet.EngineWaitReadyTimeout > 0 && r.ResponseHeaderTimeout < cfg.Fleet.EngineWaitReadyTimeout {
		return fmt.Errorf("server.forward_retry.response_header_timeout (%s) must be >= fleet.engine_wait_ready_timeout (%s)", r.ResponseHeaderTimeout, cfg.Fleet.EngineWaitReadyTimeout)
	}
	if !r.Enabled {
		return nil
	}
	if r.MaxAttempts < 1 {
		return fmt.Errorf("server.forward_retry.max_attempts must be >= 1, got %d", r.MaxAttempts)
	}
	if r.PerAttemptTimeout <= 0 {
		return fmt.Errorf("server.forward_retry.per_attempt_timeout must be > 0, got %s", r.PerAttemptTimeout)
	}
	if r.TotalBudget <= 0 || r.TotalBudget > 30*time.Second {
		return fmt.Errorf("server.forward_retry.total_budget must be > 0 and <= 30s, got %s", r.TotalBudget)
	}
	if r.RetryAfterSeconds < 0 || r.RetryAfterSeconds > 60 {
		return fmt.Errorf("server.forward_retry.retry_after_seconds must be between 0 and 60, got %d", r.RetryAfterSeconds)
	}
	return nil
}

// validateAuthConfig enforces the auth-provider gating rules:
//   - auth is always required (no fully-disabled mode);
//   - auth.internal.enabled: false is only allowed when OAuth is enabled and
//     fully configured for the chosen provider (github: client_id+secret+redirect_url;
//     oidc: issuer_url+client_id+secret+redirect_url);
//   - when auth.oauth.enabled: true, the provider must be "github" or "oidc"
//     and the per-provider required fields must be non-empty.
func validateAuthConfig(cfg *domain.Config) error {
	o := cfg.Auth.OAuth
	if o.Enabled {
		switch o.Provider {
		case "github":
			if anyEmpty(o.ClientID, o.ClientSecret, o.RedirectURL) {
				return fmt.Errorf("auth.oauth.enabled: true requires client_id, client_secret, and redirect_url")
			}
		case "oidc":
			if anyEmpty(o.IssuerURL, o.ClientID, o.ClientSecret, o.RedirectURL) {
				return fmt.Errorf(`auth.oauth.enabled: true with provider "oidc" requires issuer_url, client_id, client_secret, and redirect_url`)
			}
		default:
			return fmt.Errorf(`auth.oauth.provider: only "github" and "oidc" are supported`)
		}
	}

	if !cfg.Auth.Internal.Enabled && !o.Enabled {
		return fmt.Errorf("auth.internal.enabled: false requires auth.oauth.enabled: true with a fully configured provider")
	}

	return nil
}

// ToSecguardConfig converts the domain security configuration into the
// go-secguard config shape consumed by secguard.New.
func ToSecguardConfig(s *domain.SecurityConfig) sgconfig.Config {
	return sgconfig.Config{
		Lockout: sgconfig.LockoutConfig{
			Enabled:           s.Lockout.Enabled,
			MaxFailedAttempts: s.Lockout.MaxFailedAttempts,
			BaseLockout:       s.Lockout.BaseLockout,
			MaxLockout:        s.Lockout.MaxLockout,
			EntryTTL:          s.Lockout.EntryTTL,
			MaxEntries:        s.Lockout.MaxEntries,
		},
		RateLimit: sgconfig.RateLimitConfig{
			Enabled:               s.RateLimit.Enabled,
			MaxRequests:           s.RateLimit.MaxRequests,
			Window:                s.RateLimit.Window,
			LoginThrottleAttempts: s.RateLimit.LoginThrottleAttempts,
			LoginThrottleWindow:   s.RateLimit.LoginThrottleWindow,
			MaxEntries:            s.RateLimit.MaxEntries,
		},
		Ban: sgconfig.BanConfig{
			Enabled:           s.Ban.Enabled,
			MaxUniqueFailures: s.Ban.MaxUniqueFailures,
			BanDuration:       s.Ban.BanDuration,
			Window:            s.Ban.Window,
			MaxEntries:        s.Ban.MaxEntries,
		},
		Proxy: sgconfig.ProxyConfig{
			BehindReverseProxy: s.Proxy.BehindReverseProxy,
			TrustedProxyCIDRs:  s.Proxy.TrustedProxyCIDRs,
		},
	}
}

// validateSecurityConfig validates the go-secguard guardrail configuration
// (durations, thresholds, and trusted-proxy CIDRs).
func validateSecurityConfig(cfg *domain.Config) error {
	sg := ToSecguardConfig(&cfg.Auth.Security)
	return sg.Validate()
}

// validateCAConfig enforces the Minting CA rotation invariant: when keyring
// rotation is enabled, the rotation period must be at least twice the engine
// client-cert TTL so an in-flight Dagger CLI holding a client cert minted under
// the old CA is never rejected during the dual-trust overlap window.
func validateCAConfig(cfg *domain.Config) error {
	if !cfg.CA.KeyringRotationEnabled {
		return nil
	}
	if cfg.CA.RotationPeriod < 2*cfg.CA.ClientCertTTL {
		return fmt.Errorf("ca.rotation_period (%s) must be >= 2 * ca.client_cert_ttl (%s) when ca.keyring_rotation_enabled is true", cfg.CA.RotationPeriod, 2*cfg.CA.ClientCertTTL)
	}
	return nil
}

// validRaftPKIModes is the accepted raft.tls.pki_mode set. It is kept as
// plain strings so the stdlib-only domain package never imports go-raft.
var validRaftPKIModes = map[string]bool{
	"self-signed": true,
	"shared-ca":   true,
}

// validateRaftTLSConfig rejects an unknown transport PKI mode at startup
// instead of surfacing it deep inside the Raft node. An empty value is
// accepted and keeps the upstream shared-ca compatibility semantics for
// existing installations.
func validateRaftTLSConfig(cfg *domain.Config) error {
	// A multi-node Raft deployment never runs plaintext: replication
	// carries password hashes, token ciphertexts, the JWT secret and the
	// token-encryption key. Static peers count as multi-node too (the
	// non-StatefulSet fallback): the downstream check must catch them,
	// because the store sets AllowInsecureMultiNode whenever TLS is off,
	// which would otherwise neutralize upstream's own refusal.
	if !cfg.Raft.TLS.Enabled && (cfg.Raft.StatefulSetName != "" || cfg.Raft.Replicas > 1 || len(cfg.Raft.Peers) > 1) {
		return fmt.Errorf("raft.tls.enabled must be true for multi-node Raft deployments: plaintext Raft transport is not supported")
	}
	mode := cfg.Raft.TLS.PKIMode
	if mode == "" {
		return nil
	}
	if !validRaftPKIModes[mode] {
		return fmt.Errorf("raft.tls.pki_mode %q must be \"self-signed\" or \"shared-ca\"", mode)
	}
	return nil
}

// validateRaftAutopilotConfig mirrors go-raft's config.Validate for the
// desired-peer reap threshold so a bad value fails at startup instead of deep
// inside the node. A positive value below 2x the termination grace period
// would let reaping outrun a graceful drain; negative values are meaningless.
func validateRaftAutopilotConfig(cfg *domain.Config) error {
	reap := cfg.Raft.Autopilot.DesiredPeerReapAfter
	if reap > 0 && cfg.Raft.TerminationGracePeriod > 0 {
		minimum := 2 * cfg.Raft.TerminationGracePeriod
		if reap < minimum {
			return fmt.Errorf("autopilot.desired_peer_reap_after %s must be at least 2 * termination_grace_period (%s)", reap, minimum)
		}
	}
	if reap < 0 {
		return fmt.Errorf("autopilot.desired_peer_reap_after must be >= 0, got %s", reap)
	}
	return nil
}

// validateRaftPerformanceMultiplier bounds the election/heartbeat/lease
// scaling factor. go-raft multiplies hashicorp raft's 1s/1s/500ms defaults by
// this value, so 0 (or a negative) would disable the election timers and a huge
// value would turn a pod restart into a multi-minute outage.
func validateRaftPerformanceMultiplier(cfg *domain.Config) error {
	m := cfg.Raft.PerformanceMultiplier
	if m <= 0 || m > 10 {
		return fmt.Errorf("raft.performance_multiplier must be > 0 and <= 10, got %v", m)
	}
	return nil
}

// validateRaftWatchdog bounds the process-only /livez progress watchdog. A
// threshold of 0 disables it; otherwise it must leave room for at least three
// probe intervals so a single slow probe cannot fail a healthy pod.
func validateRaftWatchdog(cfg *domain.Config) error {
	if cfg.Raft.LivezWatchdogInterval <= 0 {
		return fmt.Errorf("raft.livez_watchdog_interval must be > 0, got %s", cfg.Raft.LivezWatchdogInterval)
	}
	if cfg.Raft.LivezWatchdogThreshold == 0 {
		return nil
	}
	if cfg.Raft.LivezWatchdogThreshold < 0 {
		return fmt.Errorf("raft.livez_watchdog_threshold must be 0 (disabled) or > 0, got %s", cfg.Raft.LivezWatchdogThreshold)
	}
	if cfg.Raft.LivezWatchdogThreshold < 3*cfg.Raft.LivezWatchdogInterval {
		return fmt.Errorf("raft.livez_watchdog_threshold (%s) must be at least 3x raft.livez_watchdog_interval (%s)",
			cfg.Raft.LivezWatchdogThreshold, cfg.Raft.LivezWatchdogInterval)
	}
	return nil
}

// validateGroupMappings fails fast on invalid group-mapping rules: each rule
// needs a non-empty pattern that compiles as a Go regexp, and a non-empty
// replacement. allowed_teams entries must be non-empty "org/team" strings.
// Errors name the offending config path and regex.
func validateGroupMappings(cfg *domain.Config) error {
	for i, rule := range cfg.Auth.OAuth.GroupMappings {
		if rule.Pattern == "" {
			return fmt.Errorf("auth.oauth.group_mappings[%d].pattern must not be empty", i)
		}
		if _, err := regexp.Compile(rule.Pattern); err != nil {
			return fmt.Errorf("auth.oauth.group_mappings[%d].pattern %q: %w", i, rule.Pattern, err)
		}
		if rule.Replacement == "" {
			return fmt.Errorf("auth.oauth.group_mappings[%d].replacement must not be empty", i)
		}
	}

	for i, team := range cfg.Auth.OAuth.AllowedTeams {
		if team == "" || strings.Count(team, "/") != 1 {
			return fmt.Errorf("auth.oauth.allowed_teams[%d] must be a non-empty \"org/team\" string", i)
		}
	}

	return nil
}

// validateProjectMappings fails fast on invalid config-driven project → group
// mapping rules: each rule needs a non-empty pattern that compiles as a Go
// regexp, and a non-empty target group. Errors name the offending config path
// and regex. Group-name charset/length is deliberately NOT validated here (the
// config package does not import service); cmd/api warns about invalid names at
// startup and a runtime lookup of an invalid name simply misses.
func validateProjectMappings(cfg *domain.Config) error {
	for i, rule := range cfg.Attribution.ProjectMappings {
		if rule.Pattern == "" {
			return fmt.Errorf("attribution.project_mappings[%d].pattern must not be empty", i)
		}
		if _, err := regexp.Compile(rule.Pattern); err != nil {
			return fmt.Errorf("attribution.project_mappings[%d].pattern %q: %w", i, rule.Pattern, err)
		}
		if rule.Group == "" {
			return fmt.Errorf("attribution.project_mappings[%d].group must not be empty", i)
		}
	}
	return nil
}

// validateOAuthGroupMappingDefaultLimit rejects a negative default engine
// limit for auto-created mapped groups. 0 (unlimited) is valid and is the
// default.
func validateOAuthGroupMappingDefaultLimit(cfg *domain.Config) error {
	if cfg.Auth.OAuth.MappedGroupMaxRunnerSessions < 0 {
		return fmt.Errorf("auth.oauth.mapped_group_max_runner_sessions must be >= 0 (0 = unlimited)")
	}
	return nil
}

// validateOAuthAdminGroups rejects empty/whitespace-only entries and
// duplicates. Entries are exact string equality (case-sensitive, matching the
// exact-match semantics). Entries are NOT checked against the supervisor
// group-name regex because they are upstream IdP names, not supervisor groups.
func validateOAuthAdminGroups(cfg *domain.Config) error {
	seen := make(map[string]bool, len(cfg.Auth.OAuth.AdminGroups))
	for i, g := range cfg.Auth.OAuth.AdminGroups {
		if strings.TrimSpace(g) == "" {
			return fmt.Errorf("auth.oauth.admin_groups[%d] must not be empty", i)
		}
		if seen[g] {
			return fmt.Errorf("auth.oauth.admin_groups[%d] %q duplicates an earlier entry", i, g)
		}
		seen[g] = true
	}
	return nil
}

// validateOAuthRevalidation enforces constraints on the IdP revalidation config.
// Only validated when auth.oauth.enabled is true.
func validateOAuthRevalidation(cfg *domain.Config) error {
	o := cfg.Auth.OAuth
	if !o.Enabled {
		return nil
	}
	if o.RevalidateInterval <= 0 {
		return fmt.Errorf("auth.oauth.revalidate_interval must be > 0 when auth.oauth.enabled is true")
	}
	if o.RevalidateGrace < 0 {
		return fmt.Errorf("auth.oauth.revalidate_grace must be >= 0")
	}
	if o.SessionMaxAge < 0 {
		return fmt.Errorf("auth.oauth.session_max_age must be >= 0 (0 disables)")
	}
	return nil
}

// validateFleetConfig guards against a misconfigured version_retention that
// would silently cause irreversible engine-fleet deletion (StatefulSet +
// Service, and its PVCs via the StatefulSet retention policy). version_retention
// <= 0 is the documented "disabled" value; a positive value below one minute is
// almost always a unit mistake — in particular, an unquoted YAML integer (e.g.
// `version_retention: 24`) is decoded by Viper/mapstructure as *nanoseconds*,
// not hours, which would GC idle fleets within one sweep tick.
// validateOrgConfig validates the bootstrap organization presentation and the
// cluster-wide default quotas, plus optional org targets on mapping rules.
func validateOrgConfig(cfg *domain.Config) error {
	if n := len(strings.TrimSpace(cfg.Org.Default.DisplayName)); n > 128 {
		return fmt.Errorf("org.default.display_name must be at most 128 characters (got %d)", n)
	}
	if cfg.Org.Default.DisplayName == "" {
		cfg.Org.Default.DisplayName = domain.DefaultOrgDisplayName
	}
	if err := cfg.Org.DefaultQuotas.Validate(); err != nil {
		return fmt.Errorf("org.default_quotas: %w", err)
	}
	for i, rule := range cfg.Auth.OAuth.GroupMappings {
		if err := validateOrgSelector(fmt.Sprintf("auth.oauth.group_mappings[%d].org", i), rule.Org); err != nil {
			return err
		}
	}
	for i, rule := range cfg.Attribution.ProjectMappings {
		if err := validateOrgSelector(fmt.Sprintf("attribution.project_mappings[%d].org", i), rule.Org); err != nil {
			return err
		}
	}
	return nil
}

var orgSlugRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// validOrgSelector reports whether s is a valid org slug or org-<16hex> ID.
// It mirrors service.OrgService.ValidateOrgName without importing service.
func validOrgSelector(s string) bool {
	if orgSlugRe.MatchString(s) {
		return true
	}
	if len(s) != 20 || !strings.HasPrefix(s, "org-") {
		return false
	}
	for _, r := range s[4:] {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func validateOrgSelector(field, value string) error {
	if value == "" {
		return nil
	}
	if !validOrgSelector(value) {
		return fmt.Errorf("%s must be a valid organization slug or org-<16hex> id, got %q", field, value)
	}
	return nil
}

func validateFleetConfig(cfg *domain.Config) error {
	if cfg.Fleet.Isolation != "" && cfg.Fleet.Isolation != "per_org" && cfg.Fleet.Isolation != "shared" {
		return fmt.Errorf("fleet.isolation must be \"per_org\" or \"shared\"")
	}
	if cfg.Fleet.VersionRetention > 0 && cfg.Fleet.VersionRetention < time.Minute {
		return fmt.Errorf("fleet.version_retention = %v is too small; use a duration with an explicit unit of at least 1m (or <= 0 to disable GC)", cfg.Fleet.VersionRetention)
	}
	if cfg.Fleet.EngineWaitReadyTimeout <= 0 || cfg.Fleet.EngineWaitReadyTimeout > time.Hour {
		return fmt.Errorf("fleet.engine_wait_ready_timeout must be > 0 and <= 1h, got %s", cfg.Fleet.EngineWaitReadyTimeout)
	}
	return nil
}

// fleetGraceMinSeconds is the minimum engine pod termination grace that
// covers the engine's graceful-stop budget (300s default --graceful-stop-timeout
// on >= v1.0.0-beta.33) plus margin. Below this, a scale-down SIGKILLs the
// engine mid-cache-save and the next replica starts cold.
const fleetGraceMinSeconds = 360

// engineStopBudgetVersion is the first engine version whose graceful stop
// saves the cache (beta.33, row 47 of the v1.0.0 compatibility matrix).
const engineStopBudgetVersion = "v1.0.0-beta.33"

// FleetGraceWarning returns a startup warning when the configured engine pod
// termination grace is below the engine's graceful-stop budget and the
// version gate admits an engine that saves its cache on stop. Empty string
// means no warning. The caller logs the result; this function never fails
// startup — operators who deliberately want fast scale-down keep working.
func FleetGraceWarning(cfg *domain.Config) string {
	grace := cfg.Fleet.EngineTerminationGrace
	if grace <= 0 || grace >= fleetGraceMinSeconds {
		return ""
	}
	if !versionGateAdmitsStopBudget(cfg.Version) {
		return ""
	}
	return fmt.Sprintf("fleet.engine_termination_grace_seconds=%d is below the engine's graceful-stop budget (300s default --graceful-stop-timeout on >= %s) plus margin; scale-down will SIGKILL the engine mid-cache-save and the next replica starts cold. Raise the grace or set fleet.engine_extra_args: [\"--graceful-stop-timeout=60s\"] to accept cold starts", grace, engineStopBudgetVersion)
}

// versionGateAdmitsStopBudget reports whether the version gate (floor +
// allowlist) admits an engine version >= engineStopBudgetVersion. An empty
// allowlist admits every version at or above the floor, so the gate admits
// the stop-budget version whenever the floor is at or below it (or the floor
// itself is newer). A non-empty allowlist is checked entry by entry.
func versionGateAdmitsStopBudget(vc domain.VersionConfig) bool {
	budget, err := domain.Parse(engineStopBudgetVersion)
	if err != nil {
		return false
	}
	if len(vc.Allowlist) == 0 {
		// Empty allowlist admits every version >= floor, which always includes
		// some version >= the stop-budget version (either beta.33 itself when
		// floor <= beta.33, or newer versions when floor > beta.33).
		if _, err := domain.Parse(vc.Floor); err != nil {
			return false
		}
		return true
	}
	for _, raw := range vc.Allowlist {
		v, err := domain.Parse(raw)
		if err != nil {
			continue
		}
		if v.Compare(budget) >= 0 {
			return true
		}
	}
	return false
}

// anyEmpty reports whether any of the supplied strings is empty.
func anyEmpty(fields ...string) bool {
	for _, f := range fields {
		if f == "" {
			return true
		}
	}
	return false
}

// validOCIRepoName checks that repo is a non-empty OCI repository name
// matching [a-z0-9]+([._-][a-z0-9]+)*(/[a-z0-9]+([._-][a-z0-9]+)*)*.
var validOCIRepoNameRe = regexp.MustCompile(`^[a-z0-9]+([._-][a-z0-9]+)*(/[a-z0-9]+([._-][a-z0-9]+)*)*$`)

func validOCIRepoName(repo string) bool {
	return validOCIRepoNameRe.MatchString(repo)
}

// validateCLIConfig guards the on-the-fly Dagger CLI provisioning addon. When
// enabled, the upstream release-discovery and download URLs must be absolute
// http(s) URLs and the two TTL/timeouts must be positive (a 0 TTL would hot-loop
// the GitHub Releases API). The cache repo must be a valid OCI repository name.
func validateCLIConfig(cfg *domain.Config) error {
	if !cfg.CLI.Enabled {
		return nil
	}

	for _, u := range []struct {
		key string
		val string
	}{
		{key: "cli.upstream.releases_url", val: cfg.CLI.Upstream.ReleasesURL},
		{key: "cli.upstream.download_base", val: cfg.CLI.Upstream.DownloadBase},
	} {
		parsed, err := url.ParseRequestURI(u.val)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" ||
			(parsed.Scheme != "http" && parsed.Scheme != "https") {
			return fmt.Errorf("%s must be an absolute http(s) URL", u.key)
		}
	}

	if cfg.CLI.ReleaseListTTL <= 0 {
		return fmt.Errorf("cli.release_list_ttl must be > 0")
	}
	if cfg.CLI.DownloadTimeout <= 0 {
		return fmt.Errorf("cli.download_timeout must be > 0")
	}
	if cfg.CLI.CacheRepo == "" {
		return fmt.Errorf("cli.cache_repo must not be empty")
	}
	if !validOCIRepoName(cfg.CLI.CacheRepo) {
		return fmt.Errorf("cli.cache_repo %q is not a valid OCI repository name", cfg.CLI.CacheRepo)
	}

	// When the cache backend is s3, the CLI cache lives in an S3 bucket that
	// shares the cache.s3.* S3 client; validate its prerequisites.
	if s3BucketWithFallback(cfg.CLI.S3Bucket, cfg.Cache.S3.Bucket) == "" {
		return fmt.Errorf("cli.s3_bucket (or cache.s3.bucket) is required when cli.enabled")
	}
	if cfg.CLI.S3Prefix == "" {
		return fmt.Errorf("cli.s3_prefix must not be empty when cli.enabled")
	}

	return nil
}

// validateImageCacheConfig guards the local image-mirror endpoints the
// supervisor manages. Each mirror needs a non-empty id/host/internal_addr, a
// backend of "s3" or "pvc", and a unique id (the id is the API/UI lookup key
// and the chart-derived slug of host).
func validateImageCacheConfig(cfg *domain.Config) error {
	seen := make(map[string]bool, len(cfg.ImageCache.Mirrors))
	for i, m := range cfg.ImageCache.Mirrors {
		if strings.TrimSpace(m.ID) == "" {
			return fmt.Errorf("image_cache.mirrors[%d].id must not be empty", i)
		}
		if strings.TrimSpace(m.Host) == "" {
			return fmt.Errorf("image_cache.mirrors[%d].host must not be empty", i)
		}
		if strings.TrimSpace(m.InternalAddr) == "" {
			return fmt.Errorf("image_cache.mirrors[%d].internal_addr must not be empty", i)
		}
		if m.Backend != "s3" && m.Backend != "pvc" {
			return fmt.Errorf("image_cache.mirrors[%d].backend %q must be \"s3\" or \"pvc\"", i, m.Backend)
		}
		if seen[m.ID] {
			return fmt.Errorf("image_cache.mirrors[%d].id %q duplicates an earlier entry", i, m.ID)
		}
		seen[m.ID] = true
	}
	if cfg.ImageCache.GC.Enabled {
		if cfg.ImageCache.GC.MaxAge <= 0 {
			return fmt.Errorf("image_cache.gc.max_age must be > 0 when image_cache.gc.enabled is true")
		}
		if cfg.ImageCache.GC.Schedule <= 0 {
			return fmt.Errorf("image_cache.gc.schedule must be > 0 when image_cache.gc.enabled is true")
		}
		if cfg.ImageCache.GC.MaxAge < time.Hour {
			return fmt.Errorf("image_cache.gc.max_age must be >= 1h (got %s)", cfg.ImageCache.GC.MaxAge)
		}
		if len(cfg.ImageCache.Mirrors) == 0 {
			return fmt.Errorf("image_cache.gc.enabled requires at least one image_cache.mirrors entry")
		}
	}
	return nil
}

// validateCIConfig guards the CI step-stream feature flags. When
// ci.jenkins.dynamic_stages is enabled, the step-stream poll interval must be
// positive (0 would hot-loop the supervisor API) and the depth clamp must not
// be negative.
func validateCIConfig(cfg *domain.Config) error {
	if cfg.CI.Jenkins.DynamicStages {
		if cfg.CI.Jenkins.StepsPollInterval <= 0 {
			return fmt.Errorf("ci.jenkins.steps_poll_interval must be > 0 when ci.jenkins.dynamic_stages is enabled")
		}
	}
	if cfg.CI.Jenkins.StepsMaxDepth < 0 {
		return fmt.Errorf("ci.jenkins.steps_max_depth must be >= 0")
	}
	return nil
}

// validateOTelConfig rejects a negative OTLP ingest body cap. 0 is valid and
// means "use the handler default" (64 MiB); a negative value is a
// misconfiguration that would otherwise be silently ignored.
func validateOTelConfig(cfg *domain.Config) error {
	if cfg.OTel.IngestMaxBodySize < 0 {
		return fmt.Errorf("otel.ingest_max_body_size must be >= 0")
	}
	if cfg.OTel.MaxInflightBytes < 0 {
		return fmt.Errorf("otel.max_inflight_bytes must be >= 0")
	}
	return nil
}

// validateRemoteCacheConfig guards the read-through remote cache settings.
func validateRemoteCacheConfig(cfg *domain.Config) error {
	r := cfg.Cache.Remote
	if !r.Enabled {
		return nil
	}
	if r.Workers < 0 {
		return fmt.Errorf("cache.remote.workers must be >= 0")
	}
	if r.TTL < 0 {
		return fmt.Errorf("cache.remote.ttl must be >= 0")
	}
	if r.MaxBytes < 0 {
		return fmt.Errorf("cache.remote.max_bytes must be >= 0")
	}
	if r.IndexPath == "" {
		return fmt.Errorf("cache.remote.index_path must not be empty when cache.remote.enabled is true")
	}
	if r.PackMaxMemberBytes < 0 {
		return fmt.Errorf("cache.remote.pack_max_member_bytes must be >= 0")
	}
	if r.GCInterval <= 0 {
		return fmt.Errorf("cache.remote.gc_interval must be > 0 when cache.remote.enabled is true")
	}
	return nil
}

// validateChecksConfig guards Cloud Checks settings. The runner-namespace
// constraint (a foreign checks.namespace needs cluster-wide RBAC) is enforced
// at chart render time (dagger-kubernetes.validateRunnerNamespaces), where
// supervisor.serviceAccount.clusterScope is known; the loader cannot know the
// ServiceAccount's RBAC scope, so it must not reject a namespace that a
// cluster-scoped deployment can legitimately dispatch to.
func validateChecksConfig(cfg *domain.Config) error {
	if !cfg.Checks.Enabled {
		return nil
	}
	if cfg.Checks.Timeout <= 0 {
		return fmt.Errorf("checks.timeout must be > 0 when checks.enabled is true")
	}
	if cfg.Checks.JobImage == "" {
		return fmt.Errorf("checks.job_image must not be empty when checks.enabled is true")
	}
	return nil
}

// validateWorkflowsConfig guards Dagger-native workflow settings.
func validateWorkflowsConfig(cfg *domain.Config) error {
	if !cfg.Workflows.Enabled {
		return nil
	}
	if cfg.Workflows.DefaultTimeout <= 0 {
		return fmt.Errorf("workflows.default_timeout must be > 0 when workflows.enabled is true")
	}
	if cfg.Workflows.JobImage == "" {
		return fmt.Errorf("workflows.job_image must not be empty when workflows.enabled is true")
	}
	if cfg.Workflows.MaxParallel < 0 {
		return fmt.Errorf("workflows.max_parallel must be >= 0")
	}
	return nil
}

// validateGraphQLConfig guards the Cloud GraphQL complexity bounds.
func validateGraphQLConfig(cfg *domain.Config) error {
	g := cfg.GraphQL
	if g.MaxDepth <= 0 {
		return fmt.Errorf("graphql.max_depth must be > 0")
	}
	if g.MaxSelections <= 0 {
		return fmt.Errorf("graphql.max_selections must be > 0")
	}
	if g.MaxQueryBytes <= 0 {
		return fmt.Errorf("graphql.max_query_bytes must be > 0")
	}
	if g.MaxParallelism <= 0 {
		return fmt.Errorf("graphql.max_parallelism must be > 0")
	}
	return nil
}

// validatePipelineMetricsConfig requires a positive query_range step when the
// metrics endpoints are enabled (a 0 step would make every VictoriaMetrics
// range query invalid). pipeline.metrics gates both GET
// /api/v1/traces/:id/metrics and the runners-page GET
// /api/v1/fleet/:version/metrics endpoint.
func validatePipelineMetricsConfig(cfg *domain.Config) error {
	if !cfg.Pipeline.Metrics.Enabled {
		return nil
	}
	if cfg.Pipeline.Metrics.Step <= 0 {
		return fmt.Errorf("pipeline.metrics.step must be > 0 when pipeline.metrics.enabled is true")
	}
	if cfg.Pipeline.Metrics.RateWindow <= 0 {
		return fmt.Errorf("pipeline.metrics.rate_window must be > 0 when pipeline.metrics.enabled is true")
	}
	if cfg.Pipeline.Metrics.RecordInterval <= 0 {
		return fmt.Errorf("pipeline.metrics.record_interval must be > 0 when pipeline.metrics.enabled is true")
	}
	if cfg.Pipeline.Metrics.MaxRecordWindow <= 0 {
		return fmt.Errorf("pipeline.metrics.max_record_window must be > 0 when pipeline.metrics.enabled is true")
	}
	return nil
}

// validateForgeConfig guards outbound forge and GitHub OAuth-app settings. It
// is deliberately independent of auth.oauth: credential linking works on
// internal-auth-only and OIDC deployments.
func validateForgeConfig(cfg *domain.Config) error {
	g := cfg.Forge.GitHub
	if g.HTTPTimeout <= 0 || g.HTTPTimeout > 2*time.Minute {
		return fmt.Errorf("forge.github.http_timeout must be > 0 and <= 2m")
	}
	for _, raw := range g.AllowedAPIURLs {
		if err := validateForgeAPIURL(raw); err != nil {
			return fmt.Errorf("forge.github.allowed_api_urls: %w", err)
		}
	}
	if b := g.WebhookBridge.URL; b != "" {
		// The bridge URL is a template for the org's gohookbridge channel. Both
		// the channel-charset/single-segment rules and the https policy are
		// enforced at load time so a bad template never reaches the reconciler.
		expanded, err := domain.ExpandWebhookBridgeURL(b, "org-0123456789abcdef", "acme")
		if err != nil {
			return fmt.Errorf("forge.github.webhook_bridge.url: %w", err)
		}
		if err := validateForgeAPIURL(expanded); err != nil {
			return fmt.Errorf("forge.github.webhook_bridge.url: %w", err)
		}
	}
	if err := validateForgeGitHubOAuth(&g.OAuth); err != nil {
		return err
	}
	// Issue #91: approval tag must match ^/[a-z0-9-]{1,64}$ when set. Empty is
	// allowed here because the viper default ("/dagger-approve") is applied at
	// load time; direct struct construction in tests may leave it empty.
	if g.ApprovalTag != "" && !approvalTagRe.MatchString(g.ApprovalTag) {
		return fmt.Errorf("forge.github.approval_tag %q must match ^/[a-z0-9-]{1,64}$", g.ApprovalTag)
	}
	// Issue #91: rate limit values must be positive when enabled.
	rl := cfg.Forge.WebhookRateLimit
	if rl.Enabled {
		if rl.PerSourcePerMinute <= 0 {
			return fmt.Errorf("forge.webhook_rate_limit.per_source_per_minute must be > 0 when enabled")
		}
		if rl.PerOrgPerMinute <= 0 {
			return fmt.Errorf("forge.webhook_rate_limit.per_org_per_minute must be > 0 when enabled")
		}
		if rl.Burst < 0 {
			return fmt.Errorf("forge.webhook_rate_limit.burst must be >= 0")
		}
	}
	return nil
}

// approvalTagRe is the strict charset for the PR approval tag (issue #91).
var approvalTagRe = regexp.MustCompile(`^/[a-z0-9-]{1,64}$`)

// validateForgeGitHubOAuth validates the GitHub OAuth App used for credential
// linking. The redirect flow (enabled) requires a client secret, scopes, and a
// state TTL. Device flow only needs the public client ID and its scopes, so a
// device-only deployment is valid with enabled=false and no secret.
func validateForgeGitHubOAuth(o *domain.ForgeGitHubOAuthConfig) error {
	if o.OAuthBaseURL == "" {
		return fmt.Errorf("forge.github.oauth.oauth_base_url must not be empty")
	}
	if err := validateForgeAPIURL(o.OAuthBaseURL); err != nil {
		return fmt.Errorf("forge.github.oauth.oauth_base_url: %w", err)
	}
	for _, raw := range o.AllowedRedirectURIs {
		if err := validateGitHubCallbackURI(raw); err != nil {
			return fmt.Errorf("forge.github.oauth.allowed_redirect_uris: %w", err)
		}
	}
	if err := validateGitHubRefreshConfig(o); err != nil {
		return err
	}
	// Device flow is not gated on enabled: device_flow_enabled defaults to true,
	// so requiring a client ID here would invalidate every existing config at
	// startup. With an empty client ID, device flow is simply unavailable.
	deviceFlowConfigured := o.ClientID != "" && o.DeviceFlowEnabled
	if !o.Enabled && !deviceFlowConfigured {
		return nil
	}
	if o.Enabled {
		if o.ClientID == "" {
			return fmt.Errorf("forge.github.oauth.client_id must not be empty when forge.github.oauth.enabled is true")
		}
		if o.ClientSecret == "" {
			return fmt.Errorf("forge.github.oauth.client_secret must not be empty when forge.github.oauth.enabled is true")
		}
		if o.StateTTL < time.Minute || o.StateTTL > time.Hour {
			return fmt.Errorf("forge.github.oauth.state_ttl must be >= 1m and <= 1h when forge.github.oauth.enabled is true")
		}
	}
	if len(o.Scopes) == 0 {
		if o.Enabled {
			return fmt.Errorf("forge.github.oauth.scopes must not be empty when forge.github.oauth.enabled is true")
		}
		return fmt.Errorf("forge.github.oauth.scopes must not be empty when forge.github.oauth.client_id is set and device flow is enabled")
	}
	for _, scope := range o.Scopes {
		if strings.TrimSpace(scope) == "" || hasControlChars(scope) {
			return fmt.Errorf("forge.github.oauth.scopes contains an invalid scope")
		}
	}
	return nil
}

// validateGitHubRefreshConfig bounds the refresh-token rotation knobs.
func validateGitHubRefreshConfig(o *domain.ForgeGitHubOAuthConfig) error {
	if o.RefreshEnabled && (o.RefreshSkew < 0 || o.RefreshSkew > time.Hour) {
		return fmt.Errorf("forge.github.oauth.refresh_skew must be within 0..1h")
	}
	return nil
}

// validateForgeAPIURL requires an absolute https URL, or a loopback http URL
// for local testing, with no userinfo, query, or fragment (CWE-918).
func validateForgeAPIURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL %q: %w", raw, err)
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("URL %q must be absolute with no userinfo, query, or fragment", raw)
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !isLoopbackHost(u.Hostname())) {
		return fmt.Errorf("URL %q must use https (http is allowed only for loopback)", raw)
	}
	return nil
}

// validateGitHubCallbackURI requires an absolute http(s) URL whose path is
// exactly /github/callback and which carries no userinfo, query, or fragment.
func validateGitHubCallbackURI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL %q: %w", raw, err)
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("URL %q must be absolute with no userinfo, query, or fragment", raw)
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !isLoopbackHost(u.Hostname())) {
		return fmt.Errorf("URL %q must use https (http is allowed only for loopback)", raw)
	}
	if u.Path != "/github/callback" {
		return fmt.Errorf("URL %q must use path /github/callback", raw)
	}
	return nil
}

func isLoopbackHost(host string) bool {
	switch strings.ToLower(host) {
	case "localhost", "127.0.0.1", "::1":
		return true
	default:
		return false
	}
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// s3BucketWithFallback returns the effective bucket for an S3-backed
// subsystem: its own bucket wins, falling back to the shared cache.s3.bucket.
func s3BucketWithFallback(own, shared string) string {
	if own != "" {
		return own
	}
	return shared
}
