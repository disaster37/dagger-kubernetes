package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/service"
)

// TestMain satisfies the always-on S3 prerequisites (cli cache) so the Load
// tests exercise the rest of the config surface. Tests asserting the raw S3
// defaults override these env vars.
func TestMain(m *testing.M) {
	_ = os.Setenv("DAGGER_KUBERNETES_CACHE_S3_BUCKET", "test-bucket")
	_ = os.Setenv("DAGGER_KUBERNETES_CACHE_S3_ENDPOINT", "minio.test:9000")
	os.Exit(m.Run())
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("Load with missing file: %v", err)
	}

	if cfg.Server.ControlAddr != ":8080" {
		t.Fatalf("control_addr default = %q, want :8080", cfg.Server.ControlAddr)
	}
	if cfg.Server.DataAddr != ":8443" {
		t.Fatalf("data_addr default = %q, want :8443", cfg.Server.DataAddr)
	}
	if cfg.Auth.Internal.Enabled != true {
		t.Fatal("auth.internal.enabled default should be true")
	}
	if cfg.CA.MintingCASecret != "supervisor-minting-ca" {
		t.Fatalf("ca.minting_ca_secret default = %q, want supervisor-minting-ca", cfg.CA.MintingCASecret)
	}
	if cfg.CA.MintingCAConfigMap != "supervisor-minting-ca-bundle" {
		t.Fatalf("ca.minting_ca_configmap default = %q, want supervisor-minting-ca-bundle", cfg.CA.MintingCAConfigMap)
	}
	if cfg.Auth.Internal.TokensFile != "/etc/dagger-kubernetes/tokens" {
		t.Fatalf("tokens_file default = %q", cfg.Auth.Internal.TokensFile)
	}
	if cfg.Fleet.Namespace != "dagger-kubernetes" {
		t.Fatalf("fleet.namespace default = %q, want dagger-kubernetes", cfg.Fleet.Namespace)
	}
	if cfg.Supervisor.Dataplane.TLS.CertPath != "/etc/dagger-kubernetes/tls/tls.crt" {
		t.Fatalf("supervisor.dataplane.tls.cert_path default = %q", cfg.Supervisor.Dataplane.TLS.CertPath)
	}
	if cfg.Supervisor.Dataplane.TLS.KeyPath != "/etc/dagger-kubernetes/tls/tls.key" {
		t.Fatalf("supervisor.dataplane.tls.key_path default = %q", cfg.Supervisor.Dataplane.TLS.KeyPath)
	}
	if cfg.LeaseTTL != 2*time.Minute {
		t.Fatalf("lease_ttl default = %v, want 2m", cfg.LeaseTTL)
	}
	if len(cfg.Version.Allowlist) != 0 {
		t.Fatalf("version.allowlist default should be empty, got %v", cfg.Version.Allowlist)
	}
	if cfg.OTel.OTLPEndpoint != "" {
		t.Fatalf("otel.otlp_endpoint default should be empty, got %q", cfg.OTel.OTLPEndpoint)
	}
	if cfg.LogLevel != "info" {
		t.Fatalf("log_level default = %q, want info", cfg.LogLevel)
	}
	if cfg.Database.Dir != "/var/lib/dagger-kubernetes" {
		t.Fatalf("database.dir default = %q", cfg.Database.Dir)
	}
	if cfg.Raft.BindAddr != ":8081" {
		t.Fatalf("raft.bind_addr default = %q, want :8081", cfg.Raft.BindAddr)
	}
	if cfg.Raft.ApplyTimeout != 5*time.Second {
		t.Fatalf("raft.apply_timeout default = %v, want 5s", cfg.Raft.ApplyTimeout)
	}
	if cfg.Raft.LeaderWaitTimeout != 120*time.Second {
		t.Fatalf("raft.leader_wait_timeout default = %v, want 120s", cfg.Raft.LeaderWaitTimeout)
	}
	if cfg.Raft.SnapshotThreshold != 1000 {
		t.Fatalf("raft.snapshot_threshold default = %d, want 1000", cfg.Raft.SnapshotThreshold)
	}
	if cfg.Raft.SnapshotInterval != 10*time.Minute {
		t.Fatalf("raft.snapshot_interval default = %v, want 10m", cfg.Raft.SnapshotInterval)
	}
	if cfg.Raft.TrailingLogs != 256 {
		t.Fatalf("raft.trailing_logs default = %d, want 256", cfg.Raft.TrailingLogs)
	}
	if cfg.Raft.TLS.Enabled {
		t.Fatal("raft.tls.enabled default should be false")
	}
	if cfg.Auth.JWT.Secret != "" {
		t.Fatalf("auth.jwt.secret default should be empty, got %q", cfg.Auth.JWT.Secret)
	}
	if cfg.Auth.JWT.AccessTTL != 15*time.Minute {
		t.Fatalf("auth.jwt.access_ttl default = %v, want 15m", cfg.Auth.JWT.AccessTTL)
	}
	if cfg.Auth.JWT.RefreshTTL != 168*time.Hour {
		t.Fatalf("auth.jwt.refresh_ttl default = %v, want 168h", cfg.Auth.JWT.RefreshTTL)
	}
	if cfg.Auth.BootstrapAdmin.Username != "admin" {
		t.Fatalf("auth.bootstrap_admin.username default = %q, want admin", cfg.Auth.BootstrapAdmin.Username)
	}
	if cfg.Auth.BootstrapAdmin.Password != "" {
		t.Fatalf("auth.bootstrap_admin.password default should be empty, got %q", cfg.Auth.BootstrapAdmin.Password)
	}
	if cfg.Auth.BootstrapAdmin.PasswordFile != "" {
		t.Fatalf("auth.bootstrap_admin.password_file default should be empty, got %q", cfg.Auth.BootstrapAdmin.PasswordFile)
	}
	if cfg.Auth.OAuth.DefaultGroup != "" {
		t.Fatalf("auth.oauth.default_group default should be empty, got %q", cfg.Auth.OAuth.DefaultGroup)
	}
	if cfg.Auth.OAuth.CookieSecure {
		t.Fatal("auth.oauth.cookie_secure default should be false")
	}
	if cfg.Auth.OAuth.Provider != "github" {
		t.Fatalf("auth.oauth.provider default = %q, want github", cfg.Auth.OAuth.Provider)
	}
	if cfg.Auth.OAuth.IssuerURL != "" {
		t.Fatalf("auth.oauth.issuer_url default should be empty, got %q", cfg.Auth.OAuth.IssuerURL)
	}
	wantScopes := []string{"openid", "profile", "email", "groups", "offline_access"}
	if len(cfg.Auth.OAuth.Scopes) != len(wantScopes) {
		t.Fatalf("auth.oauth.scopes default = %v, want %v", cfg.Auth.OAuth.Scopes, wantScopes)
	}
	for i := range wantScopes {
		if cfg.Auth.OAuth.Scopes[i] != wantScopes[i] {
			t.Fatalf("auth.oauth.scopes default = %v, want %v", cfg.Auth.OAuth.Scopes, wantScopes)
		}
	}
	if cfg.Auth.OAuth.UsernameClaim != "preferred_username" {
		t.Fatalf("auth.oauth.username_claim default = %q, want preferred_username", cfg.Auth.OAuth.UsernameClaim)
	}
	if cfg.Auth.OAuth.GroupsClaim != "groups" {
		t.Fatalf("auth.oauth.groups_claim default = %q, want groups", cfg.Auth.OAuth.GroupsClaim)
	}
	if cfg.Auth.OAuth.AllowedTeams == nil || len(cfg.Auth.OAuth.AllowedTeams) != 0 {
		t.Fatalf("auth.oauth.allowed_teams default should be non-nil and empty, got %v", cfg.Auth.OAuth.AllowedTeams)
	}
	if cfg.Auth.OAuth.AllowedGroups == nil || len(cfg.Auth.OAuth.AllowedGroups) != 0 {
		t.Fatalf("auth.oauth.allowed_groups default should be non-nil and empty, got %v", cfg.Auth.OAuth.AllowedGroups)
	}
	if cfg.Auth.OAuth.GroupMappings == nil || len(cfg.Auth.OAuth.GroupMappings) != 0 {
		t.Fatalf("auth.oauth.group_mappings default should be non-nil and empty, got %v", cfg.Auth.OAuth.GroupMappings)
	}
	if cfg.Attribution.ProjectMappings == nil || len(cfg.Attribution.ProjectMappings) != 0 {
		t.Fatalf("attribution.project_mappings default should be non-nil and empty, got %v", cfg.Attribution.ProjectMappings)
	}
	if cfg.LogFormat != "json" {
		t.Fatalf("log_format default = %q, want json", cfg.LogFormat)
	}
	if cfg.Fleet.EngineLogFormat != "json" {
		t.Fatalf("fleet.engine_log_format default = %q, want json", cfg.Fleet.EngineLogFormat)
	}
	if cfg.Fleet.EngineCASecretKey != "ca.crt" {
		t.Fatalf("fleet.engine_ca_secret_key default = %q, want ca.crt", cfg.Fleet.EngineCASecretKey)
	}
	if cfg.Fleet.EngineCASecret != "" {
		t.Fatalf("fleet.engine_ca_secret default should be empty, got %q", cfg.Fleet.EngineCASecret)
	}
	if cfg.Fleet.EngineDebug {
		t.Fatal("fleet.engine_debug default should be false")
	}
	if cfg.Fleet.EngineExtraEnv == nil || len(cfg.Fleet.EngineExtraEnv) != 0 {
		t.Fatalf("fleet.engine_extra_env default should be non-nil and empty, got %v", cfg.Fleet.EngineExtraEnv)
	}
	if cfg.Fleet.EngineExtraEnvFrom == nil || len(cfg.Fleet.EngineExtraEnvFrom) != 0 {
		t.Fatalf("fleet.engine_extra_env_from default should be non-nil and empty, got %v", cfg.Fleet.EngineExtraEnvFrom)
	}
	if cfg.Fleet.EngineRegistryMirrors == nil || len(cfg.Fleet.EngineRegistryMirrors) != 0 {
		t.Fatalf("fleet.engine_registry_mirrors default should be non-nil and empty, got %v", cfg.Fleet.EngineRegistryMirrors)
	}
	if cfg.Fleet.VersionRetention != 24*time.Hour {
		t.Fatalf("fleet.version_retention default = %v, want 24h", cfg.Fleet.VersionRetention)
	}
	if cfg.History.GC.Enabled {
		t.Fatal("history.gc.enabled default should be false")
	}
	if cfg.History.GC.MaxAge != 720*time.Hour {
		t.Fatalf("history.gc.max_age default = %v, want 720h", cfg.History.GC.MaxAge)
	}
	if cfg.History.GC.Schedule != time.Hour {
		t.Fatalf("history.gc.schedule default = %v, want 1h", cfg.History.GC.Schedule)
	}
}

func TestLoadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.app.yaml")
	content := []byte(`
server:
  control_addr: ":9090"
fleet:
  namespace: "custom-ns"
  max_replicas_per_version: 7
  version_retention: "2h"
  engine_extra_env:
    http_proxy: "http://proxy.corp.example:3128"
    https_proxy: "http://proxy.corp.example:3128"
  engine_extra_env_from:
    http_proxy:
      secretName: "proxy-credentials"
      key: "http_proxy"
  engine_registry_mirrors:
    acme-registry:
      - "mirror.gcr.io"
      - "hm-registry.hm.dm.ad/docker-hub"
  engine_ca_secret: "custom-ca-bundle"
  engine_debug: true
version:
  allowlist: ["0.21"]
log_level: "debug"
log_format: "text"
`)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Server.ControlAddr != ":9090" {
		t.Fatalf("control_addr = %q, want :9090", cfg.Server.ControlAddr)
	}
	if cfg.Fleet.Namespace != "custom-ns" {
		t.Fatalf("fleet.namespace = %q, want custom-ns", cfg.Fleet.Namespace)
	}
	if cfg.Fleet.MaxReplicasPerVersion != 7 {
		t.Fatalf("max_replicas_per_version = %d, want 7", cfg.Fleet.MaxReplicasPerVersion)
	}
	if cfg.Fleet.VersionRetention != 2*time.Hour {
		t.Fatalf("version_retention = %v, want 2h", cfg.Fleet.VersionRetention)
	}
	if cfg.LogLevel != "debug" {
		t.Fatalf("log_level = %q, want debug", cfg.LogLevel)
	}
	if cfg.LogFormat != "text" {
		t.Fatalf("log_format = %q, want text", cfg.LogFormat)
	}
	if len(cfg.Version.Allowlist) != 1 || cfg.Version.Allowlist[0] != "0.21" {
		t.Fatalf("allowlist = %v", cfg.Version.Allowlist)
	}
	if len(cfg.Fleet.EngineExtraEnv) != 2 {
		t.Fatalf("engine_extra_env = %v, want 2 entries", cfg.Fleet.EngineExtraEnv)
	}
	if cfg.Fleet.EngineExtraEnv["http_proxy"] != "http://proxy.corp.example:3128" {
		t.Errorf("engine_extra_env.http_proxy = %q", cfg.Fleet.EngineExtraEnv["http_proxy"])
	}
	if len(cfg.Fleet.EngineExtraEnvFrom) != 1 {
		t.Fatalf("engine_extra_env_from = %v, want 1 entry", cfg.Fleet.EngineExtraEnvFrom)
	}
	src := cfg.Fleet.EngineExtraEnvFrom["http_proxy"]
	if src.SecretName != "proxy-credentials" || src.Key != "http_proxy" {
		t.Errorf("engine_extra_env_from.http_proxy = %+v", src)
	}
	if len(cfg.Fleet.EngineRegistryMirrors) != 1 {
		t.Fatalf("engine_registry_mirrors = %v, want 1 entry", cfg.Fleet.EngineRegistryMirrors)
	}
	mirrors := cfg.Fleet.EngineRegistryMirrors["acme-registry"]
	if len(mirrors) != 2 || mirrors[0] != "mirror.gcr.io" || mirrors[1] != "hm-registry.hm.dm.ad/docker-hub" {
		t.Errorf("engine_registry_mirrors.acme-registry = %v", mirrors)
	}
	if cfg.Fleet.EngineCASecret != "custom-ca-bundle" {
		t.Errorf("engine_ca_secret = %q, want custom-ca-bundle", cfg.Fleet.EngineCASecret)
	}
	if !cfg.Fleet.EngineDebug {
		t.Error("engine_debug = false, want true")
	}
}

func TestLoadPreservesCaseOfMapKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.app.yaml")
	content := []byte(`
fleet:
  engine_extra_env:
    HTTP_PROXY: "http://proxy.corp.example:3128"
    HTTPS_PROXY: "http://proxy.corp.example:3128"
    NO_PROXY: "localhost,.corp.example"
  engine_extra_env_from:
    HTTP_PROXY:
      secretName: "proxy"
      key: "HTTP_PROXY"
    HTTPS_PROXY:
      secretName: "proxy"
      key: "HTTPS_PROXY"
    NO_PROXY:
      secretName: "proxy"
      key: "NO_PROXY"
`)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if len(cfg.Fleet.EngineExtraEnv) != 3 {
		t.Fatalf("engine_extra_env = %v, want 3 entries", cfg.Fleet.EngineExtraEnv)
	}
	if _, ok := cfg.Fleet.EngineExtraEnv["HTTP_PROXY"]; !ok {
		t.Errorf("engine_extra_env missing HTTP_PROXY (case not preserved): %v", cfg.Fleet.EngineExtraEnv)
	}
	if _, ok := cfg.Fleet.EngineExtraEnv["HTTPS_PROXY"]; !ok {
		t.Errorf("engine_extra_env missing HTTPS_PROXY (case not preserved): %v", cfg.Fleet.EngineExtraEnv)
	}
	if _, ok := cfg.Fleet.EngineExtraEnv["NO_PROXY"]; !ok {
		t.Errorf("engine_extra_env missing NO_PROXY (case not preserved): %v", cfg.Fleet.EngineExtraEnv)
	}

	if len(cfg.Fleet.EngineExtraEnvFrom) != 3 {
		t.Fatalf("engine_extra_env_from = %v, want 3 entries", cfg.Fleet.EngineExtraEnvFrom)
	}
	src, ok := cfg.Fleet.EngineExtraEnvFrom["HTTP_PROXY"]
	if !ok {
		t.Errorf("engine_extra_env_from missing HTTP_PROXY (case not preserved): %v", cfg.Fleet.EngineExtraEnvFrom)
	}
	if src.SecretName != "proxy" || src.Key != "HTTP_PROXY" {
		t.Errorf("engine_extra_env_from.HTTP_PROXY = %+v, want {proxy HTTP_PROXY}", src)
	}
	src2, ok2 := cfg.Fleet.EngineExtraEnvFrom["HTTPS_PROXY"]
	if !ok2 {
		t.Errorf("engine_extra_env_from missing HTTPS_PROXY (case not preserved): %v", cfg.Fleet.EngineExtraEnvFrom)
	}
	if src2.SecretName != "proxy" || src2.Key != "HTTPS_PROXY" {
		t.Errorf("engine_extra_env_from.HTTPS_PROXY = %+v, want {proxy HTTPS_PROXY}", src2)
	}
	src3, ok3 := cfg.Fleet.EngineExtraEnvFrom["NO_PROXY"]
	if !ok3 {
		t.Errorf("engine_extra_env_from missing NO_PROXY (case not preserved): %v", cfg.Fleet.EngineExtraEnvFrom)
	}
	if src3.SecretName != "proxy" || src3.Key != "NO_PROXY" {
		t.Errorf("engine_extra_env_from.NO_PROXY = %+v, want {proxy NO_PROXY}", src3)
	}
}

func TestLoadRaftClusterDomain(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "default",
			content: "server:\n  control_addr: \":8080\"\n",
			want:    "cluster.local",
		},
		{
			name: "explicit empty means svc-only",
			content: `raft:
  cluster_domain: ""
`,
			want: "",
		},
		{
			name: "custom domain",
			content: `raft:
  cluster_domain: "cluster.internal"
`,
			want: "cluster.internal",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.app.yaml")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Raft.ClusterDomain != tc.want {
				t.Fatalf("raft.cluster_domain = %q, want %q", cfg.Raft.ClusterDomain, tc.want)
			}
		})
	}
}

func TestLoadEnvOverride(t *testing.T) {
	t.Setenv("DAGGER_KUBERNETES_SERVER_CONTROL_ADDR", ":7070")
	t.Setenv("DAGGER_KUBERNETES_LOG_LEVEL", "error")
	t.Setenv("DAGGER_KUBERNETES_FLEET_VERSION_RETENTION", "90m")

	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Server.ControlAddr != ":7070" {
		t.Fatalf("env override control_addr = %q, want :7070", cfg.Server.ControlAddr)
	}
	if cfg.LogLevel != "error" {
		t.Fatalf("env override log_level = %q, want error", cfg.LogLevel)
	}
	if cfg.Fleet.VersionRetention != 90*time.Minute {
		t.Fatalf("env override fleet.version_retention = %v, want 90m", cfg.Fleet.VersionRetention)
	}
}

func TestLoadHistoryEnvOverride(t *testing.T) {
	t.Setenv("DAGGER_KUBERNETES_HISTORY_GC_ENABLED", "true")

	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.History.GC.Enabled {
		t.Fatal("env override history.gc.enabled = false, want true")
	}
}

func TestLoadMintingCAConfigMapOverride(t *testing.T) {
	t.Run("env override", func(t *testing.T) {
		t.Setenv("DAGGER_KUBERNETES_CA_MINTING_CA_CONFIGMAP", "custom-ca-bundle")
		cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.CA.MintingCAConfigMap != "custom-ca-bundle" {
			t.Fatalf("env override ca.minting_ca_configmap = %q, want custom-ca-bundle", cfg.CA.MintingCAConfigMap)
		}
	})

	t.Run("empty disables publishing", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.app.yaml")
		if err := os.WriteFile(path, []byte("ca:\n  minting_ca_configmap: \"\"\n"), 0o600); err != nil {
			t.Fatalf("write config: %v", err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.CA.MintingCAConfigMap != "" {
			t.Fatalf("ca.minting_ca_configmap = %q, want empty (disabled)", cfg.CA.MintingCAConfigMap)
		}
	})
}

func TestPipelineDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("Load with missing file: %v", err)
	}

	if cfg.Pipeline.DisconnectGrace != 0 {
		t.Fatalf("pipeline.disconnect_grace default = %v, want 0", cfg.Pipeline.DisconnectGrace)
	}
	if !cfg.Pipeline.StaleSweep.Enabled {
		t.Fatal("pipeline.stale_sweep.enabled default should be true")
	}
	if cfg.Pipeline.StaleSweep.Schedule != time.Minute {
		t.Fatalf("pipeline.stale_sweep.schedule default = %v, want 1m", cfg.Pipeline.StaleSweep.Schedule)
	}
	if cfg.Pipeline.StaleSweep.StaleAfter != 5*time.Minute {
		t.Fatalf("pipeline.stale_sweep.stale_after default = %v, want 5m", cfg.Pipeline.StaleSweep.StaleAfter)
	}
}

func TestPipelineEnvOverride(t *testing.T) {
	t.Setenv("DAGGER_KUBERNETES_PIPELINE_DISCONNECT_GRACE", "10s")
	t.Setenv("DAGGER_KUBERNETES_PIPELINE_STALE_SWEEP_ENABLED", "false")
	t.Setenv("DAGGER_KUBERNETES_PIPELINE_STALE_SWEEP_SCHEDULE", "30s")
	t.Setenv("DAGGER_KUBERNETES_PIPELINE_STALE_SWEEP_STALE_AFTER", "2m")

	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Pipeline.DisconnectGrace != 10*time.Second {
		t.Fatalf("env override disconnect_grace = %v, want 10s", cfg.Pipeline.DisconnectGrace)
	}
	if cfg.Pipeline.StaleSweep.Enabled {
		t.Fatal("env override stale_sweep.enabled = true, want false")
	}
	if cfg.Pipeline.StaleSweep.Schedule != 30*time.Second {
		t.Fatalf("env override stale_sweep.schedule = %v, want 30s", cfg.Pipeline.StaleSweep.Schedule)
	}
	if cfg.Pipeline.StaleSweep.StaleAfter != 2*time.Minute {
		t.Fatalf("env override stale_sweep.stale_after = %v, want 2m", cfg.Pipeline.StaleSweep.StaleAfter)
	}
}

func TestPipelineMetricsDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.Pipeline.Metrics.Enabled {
		t.Fatal("pipeline.metrics.enabled default should be true")
	}
	if cfg.Pipeline.Metrics.Step != 15*time.Second {
		t.Fatalf("pipeline.metrics.step default = %v, want 15s", cfg.Pipeline.Metrics.Step)
	}
	if cfg.Pipeline.Metrics.RateWindow != time.Minute {
		t.Fatalf("pipeline.metrics.rate_window default = %v, want 1m", cfg.Pipeline.Metrics.RateWindow)
	}
	if cfg.Pipeline.Metrics.RecordInterval != 15*time.Second {
		t.Fatalf("pipeline.metrics.record_interval default = %v, want 15s", cfg.Pipeline.Metrics.RecordInterval)
	}
	if cfg.Pipeline.Metrics.MaxRecordWindow != 24*time.Hour {
		t.Fatalf("pipeline.metrics.max_record_window default = %v, want 24h", cfg.Pipeline.Metrics.MaxRecordWindow)
	}
}

func TestPipelineMetricsEnvOverride(t *testing.T) {
	t.Setenv("DAGGER_KUBERNETES_PIPELINE_METRICS_ENABLED", "false")
	t.Setenv("DAGGER_KUBERNETES_PIPELINE_METRICS_STEP", "30s")

	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Pipeline.Metrics.Enabled {
		t.Fatal("env override pipeline.metrics.enabled = true, want false")
	}
	if cfg.Pipeline.Metrics.Step != 30*time.Second {
		t.Fatalf("env override pipeline.metrics.step = %v, want 30s", cfg.Pipeline.Metrics.Step)
	}
}

func TestLoadRejectsInvalidPipelineMetrics(t *testing.T) {
	cases := []struct {
		name    string
		envKey  string
		envVal  string
		wantErr string
	}{
		{"step", "DAGGER_KUBERNETES_PIPELINE_METRICS_STEP", "0s", "pipeline.metrics.step must be > 0"},
		{"rate_window", "DAGGER_KUBERNETES_PIPELINE_METRICS_RATE_WINDOW", "0s", "pipeline.metrics.rate_window must be > 0"},
		{"record_interval", "DAGGER_KUBERNETES_PIPELINE_METRICS_RECORD_INTERVAL", "0s", "pipeline.metrics.record_interval must be > 0"},
		{"max_record_window", "DAGGER_KUBERNETES_PIPELINE_METRICS_MAX_RECORD_WINDOW", "0s", "pipeline.metrics.max_record_window must be > 0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DAGGER_KUBERNETES_PIPELINE_METRICS_ENABLED", "true")
			t.Setenv(tc.envKey, tc.envVal)

			_, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %s", err, tc.wantErr)
			}
		})
	}
}

func TestOTelIngestDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.OTel.IngestMaxBodySize != 64<<20 {
		t.Fatalf("otel.ingest_max_body_size default = %d, want %d", cfg.OTel.IngestMaxBodySize, int64(64<<20))
	}
}

func TestOTelIngestEnvOverride(t *testing.T) {
	t.Setenv("DAGGER_KUBERNETES_OTEL_INGEST_MAX_BODY_SIZE", "1048576")

	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.OTel.IngestMaxBodySize != 1<<20 {
		t.Fatalf("env override otel.ingest_max_body_size = %d, want %d", cfg.OTel.IngestMaxBodySize, int64(1<<20))
	}
}

func TestLoadRejectsNegativeOTelIngest(t *testing.T) {
	t.Setenv("DAGGER_KUBERNETES_OTEL_INGEST_MAX_BODY_SIZE", "-1")

	_, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err == nil || !strings.Contains(err.Error(), "otel.ingest_max_body_size must be >= 0") {
		t.Fatalf("err = %v, want otel.ingest_max_body_size must be >= 0", err)
	}
}

func TestValidateAuthConfig(t *testing.T) {
	githubSet := func(cfg *domain.Config) {
		cfg.Auth.OAuth.ClientID = "cid"
		cfg.Auth.OAuth.ClientSecret = "csec"
		cfg.Auth.OAuth.RedirectURL = "https://supv.example.com/cb"
	}
	oidcSet := func(cfg *domain.Config) {
		cfg.Auth.OAuth.IssuerURL = "https://dex.example.com"
		githubSet(cfg)
	}

	tests := []struct {
		name    string
		cfg     *domain.Config
		wantErr string
	}{
		{name: "internal enabled oauth off unknown provider tolerated", cfg: &domain.Config{
			Auth: domain.AuthConfig{
				Internal: domain.InternalAuthConfig{Enabled: true},
				OAuth:    domain.OAuthConfig{Enabled: false, Provider: "gitlab"},
			},
		}},
		{name: "internal enabled github configured", cfg: func() *domain.Config {
			c := &domain.Config{Auth: domain.AuthConfig{
				Internal: domain.InternalAuthConfig{Enabled: true},
				OAuth:    domain.OAuthConfig{Enabled: true, Provider: "github"},
			}}
			githubSet(c)
			return c
		}()},
		{name: "internal enabled github missing fields", cfg: &domain.Config{
			Auth: domain.AuthConfig{
				Internal: domain.InternalAuthConfig{Enabled: true},
				OAuth:    domain.OAuthConfig{Enabled: true, Provider: "github"},
			},
		}, wantErr: "auth.oauth.enabled: true requires client_id"},
		{name: "internal enabled oidc configured", cfg: func() *domain.Config {
			c := &domain.Config{Auth: domain.AuthConfig{
				Internal: domain.InternalAuthConfig{Enabled: true},
				OAuth:    domain.OAuthConfig{Enabled: true, Provider: "oidc"},
			}}
			oidcSet(c)
			return c
		}()},
		{name: "internal enabled oidc missing issuer", cfg: func() *domain.Config {
			c := &domain.Config{Auth: domain.AuthConfig{
				Internal: domain.InternalAuthConfig{Enabled: true},
				OAuth:    domain.OAuthConfig{Enabled: true, Provider: "oidc"},
			}}
			githubSet(c)
			return c
		}(), wantErr: `provider "oidc" requires issuer_url`},
		{name: "internal enabled oidc missing client_id", cfg: &domain.Config{
			Auth: domain.AuthConfig{
				Internal: domain.InternalAuthConfig{Enabled: true},
				OAuth: domain.OAuthConfig{Enabled: true, Provider: "oidc",
					IssuerURL: "https://dex.example.com", ClientSecret: "csec", RedirectURL: "https://supv.example.com/cb"},
			},
		}, wantErr: `provider "oidc" requires issuer_url`},
		{name: "internal enabled oauth unsupported provider", cfg: &domain.Config{
			Auth: domain.AuthConfig{
				Internal: domain.InternalAuthConfig{Enabled: true},
				OAuth:    domain.OAuthConfig{Enabled: true, Provider: "gitlab"},
			},
		}, wantErr: `only "github" and "oidc" are supported`},
		{name: "internal disabled oauth off", cfg: &domain.Config{
			Auth: domain.AuthConfig{
				Internal: domain.InternalAuthConfig{Enabled: false},
				OAuth:    domain.OAuthConfig{Enabled: false},
			},
		}, wantErr: "auth.internal.enabled: false requires auth.oauth.enabled"},
		{name: "internal disabled github missing fields", cfg: &domain.Config{
			Auth: domain.AuthConfig{
				Internal: domain.InternalAuthConfig{Enabled: false},
				OAuth:    domain.OAuthConfig{Enabled: true, Provider: "github"},
			},
		}, wantErr: "auth.oauth.enabled: true requires client_id"},
		{name: "internal disabled github configured", cfg: func() *domain.Config {
			c := &domain.Config{Auth: domain.AuthConfig{
				Internal: domain.InternalAuthConfig{Enabled: false},
				OAuth:    domain.OAuthConfig{Enabled: true, Provider: "github"},
			}}
			githubSet(c)
			return c
		}()},
		{name: "internal disabled oidc configured", cfg: func() *domain.Config {
			c := &domain.Config{Auth: domain.AuthConfig{
				Internal: domain.InternalAuthConfig{Enabled: false},
				OAuth:    domain.OAuthConfig{Enabled: true, Provider: "oidc"},
			}}
			oidcSet(c)
			return c
		}()},
		{name: "internal disabled oidc missing issuer", cfg: func() *domain.Config {
			c := &domain.Config{Auth: domain.AuthConfig{
				Internal: domain.InternalAuthConfig{Enabled: false},
				OAuth:    domain.OAuthConfig{Enabled: true, Provider: "oidc"},
			}}
			githubSet(c)
			return c
		}(), wantErr: `provider "oidc" requires issuer_url`},
		{name: "internal disabled unsupported provider", cfg: &domain.Config{
			Auth: domain.AuthConfig{
				Internal: domain.InternalAuthConfig{Enabled: false},
				OAuth:    domain.OAuthConfig{Enabled: true, Provider: "gitlab"},
			},
		}, wantErr: `only "github" and "oidc" are supported`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateAuthConfig(tt.cfg)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateAuthConfig = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("validateAuthConfig = nil, want error containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateAuthConfig = %q, want containing %q", err.Error(), tt.wantErr)
			}
		})
	}
}

func TestValidateGroupMappings(t *testing.T) {
	tests := []struct {
		name    string
		cfg     *domain.Config
		wantErr string
	}{
		{name: "empty valid", cfg: &domain.Config{}},
		{name: "valid rules", cfg: &domain.Config{Auth: domain.AuthConfig{OAuth: domain.OAuthConfig{
			GroupMappings: []domain.GroupMappingRule{
				{Pattern: `^dex:(.*)$`, Replacement: `$1`},
				{Pattern: `^github\.com/acme-(.*)$`, Replacement: `acme-${1}`},
			},
			AllowedTeams: []string{"acme/eng"},
		}}}},
		{name: "bad pattern", cfg: &domain.Config{Auth: domain.AuthConfig{OAuth: domain.OAuthConfig{
			GroupMappings: []domain.GroupMappingRule{{Pattern: "[", Replacement: "x"}},
		}}}, wantErr: "auth.oauth.group_mappings[0].pattern"},
		{name: "empty pattern", cfg: &domain.Config{Auth: domain.AuthConfig{OAuth: domain.OAuthConfig{
			GroupMappings: []domain.GroupMappingRule{{Pattern: "", Replacement: "x"}},
		}}}, wantErr: "auth.oauth.group_mappings[0].pattern must not be empty"},
		{name: "empty replacement", cfg: &domain.Config{Auth: domain.AuthConfig{OAuth: domain.OAuthConfig{
			GroupMappings: []domain.GroupMappingRule{{Pattern: "^x$", Replacement: ""}},
		}}}, wantErr: "auth.oauth.group_mappings[0].replacement must not be empty"},
		{name: "allowed teams no slash", cfg: &domain.Config{Auth: domain.AuthConfig{OAuth: domain.OAuthConfig{
			AllowedTeams: []string{"noslash"},
		}}}, wantErr: "auth.oauth.allowed_teams[0] must be a non-empty \"org/team\" string"},
		{name: "allowed teams empty", cfg: &domain.Config{Auth: domain.AuthConfig{OAuth: domain.OAuthConfig{
			AllowedTeams: []string{""},
		}}}, wantErr: "auth.oauth.allowed_teams[0] must be a non-empty \"org/team\" string"},
		{name: "allowed teams too many slashes", cfg: &domain.Config{Auth: domain.AuthConfig{OAuth: domain.OAuthConfig{
			AllowedTeams: []string{"a/b/c"},
		}}}, wantErr: "auth.oauth.allowed_teams[0] must be a non-empty \"org/team\" string"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateGroupMappings(tt.cfg)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateGroupMappings = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("validateGroupMappings = nil, want error containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateGroupMappings = %q, want containing %q", err.Error(), tt.wantErr)
			}
		})
	}
}

func TestValidateOAuthGroupMappingDefaultLimit(t *testing.T) {
	tests := []struct {
		name    string
		limit   int
		wantErr string
	}{
		{name: "zero unlimited", limit: 0},
		{name: "positive", limit: 3},
		{name: "negative rejected", limit: -1, wantErr: "auth.oauth.mapped_group_max_runner_sessions must be >= 0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &domain.Config{Auth: domain.AuthConfig{OAuth: domain.OAuthConfig{
				MappedGroupMaxRunnerSessions: tt.limit,
			}}}
			err := validateOAuthGroupMappingDefaultLimit(cfg)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateOAuthGroupMappingDefaultLimit = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("validateOAuthGroupMappingDefaultLimit = nil, want error containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateOAuthGroupMappingDefaultLimit = %q, want containing %q", err.Error(), tt.wantErr)
			}
		})
	}
}

func TestLoadMappedGroupMaxRunnerSessions(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.app.yaml")
	content := []byte("server:\n  public_url: \"https://example.com\"\n")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load = %v, want nil", err)
	}
	if cfg.Auth.OAuth.MappedGroupMaxRunnerSessions != 0 {
		t.Fatalf("default mapped_group_max_runner_sessions = %d, want 0", cfg.Auth.OAuth.MappedGroupMaxRunnerSessions)
	}

	t.Setenv("DAGGER_KUBERNETES_AUTH_OAUTH_MAPPED_GROUP_MAX_RUNNER_SESSIONS", "5")
	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("Load with env = %v, want nil", err)
	}
	if cfg.Auth.OAuth.MappedGroupMaxRunnerSessions != 5 {
		t.Fatalf("env mapped_group_max_runner_sessions = %d, want 5", cfg.Auth.OAuth.MappedGroupMaxRunnerSessions)
	}
}

func TestLoadRejectsInvalidGroupMappings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.app.yaml")
	content := []byte("auth:\n  oauth:\n    group_mappings:\n      - pattern: \"[\"\n        replacement: \"x\"\n")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	_, err := Load(path)
	if err == nil {
		t.Fatal("Load = nil, want validation error")
	}
	if !strings.Contains(err.Error(), "validate group mappings") ||
		!strings.Contains(err.Error(), "auth.oauth.group_mappings[0].pattern") {
		t.Fatalf("Load error = %q, want wrapped group-mappings validation message", err.Error())
	}
}

func TestValidateProjectMappings(t *testing.T) {
	tests := []struct {
		name    string
		cfg     *domain.Config
		wantErr string
	}{
		{name: "empty valid", cfg: &domain.Config{}},
		{name: "valid rules", cfg: &domain.Config{Attribution: domain.AttributionConfig{
			ProjectMappings: []domain.ProjectMappingRule{
				{Pattern: `^github\.com/acme/.*`, Group: "acme"},
				{Pattern: `^github\.com/other/.*`, Group: "other"},
			},
		}}},
		{name: "empty pattern", cfg: &domain.Config{Attribution: domain.AttributionConfig{
			ProjectMappings: []domain.ProjectMappingRule{{Pattern: "", Group: "acme"}},
		}}, wantErr: "attribution.project_mappings[0].pattern must not be empty"},
		{name: "bad pattern", cfg: &domain.Config{Attribution: domain.AttributionConfig{
			ProjectMappings: []domain.ProjectMappingRule{{Pattern: "[", Group: "acme"}},
		}}, wantErr: "attribution.project_mappings[0].pattern"},
		{name: "empty group", cfg: &domain.Config{Attribution: domain.AttributionConfig{
			ProjectMappings: []domain.ProjectMappingRule{{Pattern: "^x$", Group: ""}},
		}}, wantErr: "attribution.project_mappings[0].group must not be empty"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateProjectMappings(tt.cfg)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateProjectMappings = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("validateProjectMappings = nil, want error containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateProjectMappings = %q, want containing %q", err.Error(), tt.wantErr)
			}
		})
	}
}

func TestLoadRejectsInvalidProjectMappings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.app.yaml")
	content := []byte("attribution:\n  project_mappings:\n    - pattern: \"[\"\n      group: \"acme\"\n")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	_, err := Load(path)
	if err == nil {
		t.Fatal("Load = nil, want validation error")
	}
	if !strings.Contains(err.Error(), "validate project mappings") ||
		!strings.Contains(err.Error(), "attribution.project_mappings[0].pattern") {
		t.Fatalf("Load error = %q, want wrapped project-mappings validation message", err.Error())
	}
}

func TestLoadProjectMappings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.app.yaml")
	content := []byte("attribution:\n  project_mappings:\n    - pattern: '^github\\.com/acme/.*'\n      group: 'acme'\n    - pattern: '^github\\.com/other/.*'\n      group: 'other'\n")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load = %v, want nil", err)
	}
	want := []domain.ProjectMappingRule{
		{Pattern: `^github\.com/acme/.*`, Group: "acme"},
		{Pattern: `^github\.com/other/.*`, Group: "other"},
	}
	if !reflect.DeepEqual(cfg.Attribution.ProjectMappings, want) {
		t.Fatalf("attribution.project_mappings = %#v, want %#v", cfg.Attribution.ProjectMappings, want)
	}
}

func TestValidateOAuthAdminGroups(t *testing.T) {
	tests := []struct {
		name    string
		cfg     *domain.Config
		wantErr string
	}{
		{name: "empty list", cfg: &domain.Config{}},
		{name: "valid entries", cfg: &domain.Config{Auth: domain.AuthConfig{OAuth: domain.OAuthConfig{
			AdminGroups: []string{"HM_ADM_ETL_Outils", "platform-admins"},
		}}}},
		{name: "empty string entry", cfg: &domain.Config{Auth: domain.AuthConfig{OAuth: domain.OAuthConfig{
			AdminGroups: []string{"valid", ""},
		}}}, wantErr: "auth.oauth.admin_groups[1] must not be empty"},
		{name: "whitespace-only entry", cfg: &domain.Config{Auth: domain.AuthConfig{OAuth: domain.OAuthConfig{
			AdminGroups: []string{"  "},
		}}}, wantErr: "auth.oauth.admin_groups[0] must not be empty"},
		{name: "duplicate entry", cfg: &domain.Config{Auth: domain.AuthConfig{OAuth: domain.OAuthConfig{
			AdminGroups: []string{"admins", "admins"},
		}}}, wantErr: "auth.oauth.admin_groups[1] \"admins\" duplicates an earlier entry"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateOAuthAdminGroups(tt.cfg)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateOAuthAdminGroups = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("validateOAuthAdminGroups = nil, want error containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateOAuthAdminGroups = %q, want containing %q", err.Error(), tt.wantErr)
			}
		})
	}
}

func TestLoadAdminGroupsDefault(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.app.yaml")
	content := []byte("server:\n  public_url: \"https://example.com\"\n")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load = %v, want nil", err)
	}
	if cfg.Auth.OAuth.AdminGroups == nil {
		t.Fatal("admin_groups default should be non-nil empty slice")
	}
	if len(cfg.Auth.OAuth.AdminGroups) != 0 {
		t.Fatalf("admin_groups default should be empty, got %v", cfg.Auth.OAuth.AdminGroups)
	}
}

func TestLoadForgeGitHubDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	g := cfg.Forge.GitHub
	if g.HTTPTimeout != 15*time.Second {
		t.Fatalf("http_timeout = %v", g.HTTPTimeout)
	}
	if g.OAuth.OAuthBaseURL != "https://github.com" {
		t.Fatalf("oauth_base_url = %q", g.OAuth.OAuthBaseURL)
	}
	if g.OAuth.StateTTL != 10*time.Minute {
		t.Fatalf("state_ttl = %v", g.OAuth.StateTTL)
	}
	if !g.OAuth.DeviceFlowEnabled {
		t.Fatal("device_flow_enabled default should be true")
	}
	if !g.OAuth.RefreshEnabled {
		t.Fatal("refresh_enabled default should be true")
	}
	if g.OAuth.RefreshSkew != 5*time.Minute {
		t.Fatalf("refresh_skew = %v", g.OAuth.RefreshSkew)
	}
	wantScopes := []string{"repo", "read:org", "admin:repo_hook"}
	if len(g.OAuth.Scopes) != len(wantScopes) {
		t.Fatalf("scopes = %v", g.OAuth.Scopes)
	}
	for i := range wantScopes {
		if g.OAuth.Scopes[i] != wantScopes[i] {
			t.Fatalf("scopes = %v", g.OAuth.Scopes)
		}
	}
	if g.OAuth.Enabled {
		t.Fatal("oauth.enabled default should be false")
	}
	wantDefaults := domain.RepoTriggerDefaults{DefaultBranch: true, PullRequest: true, BranchPush: true}
	if g.DefaultEvents != wantDefaults {
		t.Fatalf("default_events = %+v, want %+v", g.DefaultEvents, wantDefaults)
	}
	if g.WebhookBridge.URL != "" {
		t.Fatalf("webhook_bridge.url default = %q, want empty (per-repo webhooks)", g.WebhookBridge.URL)
	}
}

func TestLoadForgeGitHubTriggerDefaultsAndBridge(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.app.yaml")
	content := []byte(`forge:
  github:
    default_events:
      default_branch: false
      pull_request: true
      branch_push: false
    webhook_bridge:
      url: "https://bridge.example.com/{org_id}"
`)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load = %v", err)
	}
	want := domain.RepoTriggerDefaults{DefaultBranch: false, PullRequest: true, BranchPush: false}
	if cfg.Forge.GitHub.DefaultEvents != want {
		t.Fatalf("default_events = %+v, want %+v", cfg.Forge.GitHub.DefaultEvents, want)
	}
	if cfg.Forge.GitHub.WebhookBridge.URL != "https://bridge.example.com/{org_id}" {
		t.Fatalf("webhook_bridge.url = %q", cfg.Forge.GitHub.WebhookBridge.URL)
	}
}

func TestLoadRejectsInvalidWebhookBridgeURL(t *testing.T) {
	cases := []struct {
		name string
		url  string
	}{
		{name: "non-https", url: "ftp://bridge.example.com/{org_id}"},
		{name: "http non-loopback", url: "http://bridge.example.com/{org_id}"},
		{name: "unknown placeholder", url: "https://bridge.example.com/{repo}"},
		{name: "multi segment", url: "https://bridge.example.com/a/b"},
		{name: "bad charset", url: "https://bridge.example.com/acme.repo"},
		{name: "query", url: "https://bridge.example.com/{org_id}?x=1"},
		{name: "fragment", url: "https://bridge.example.com/{org_id}#frag"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.app.yaml")
			content := []byte(fmt.Sprintf("forge:\n  github:\n    webhook_bridge:\n      url: %q\n", tc.url))
			if err := os.WriteFile(path, content, 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path)
			if err == nil || !strings.Contains(err.Error(), "forge.github.webhook_bridge.url") {
				t.Fatalf("err = %v, want a webhook_bridge.url validation error", err)
			}
		})
	}
}

func TestLoadForgeGitHubEnvOverride(t *testing.T) {
	t.Setenv("DAGGER_KUBERNETES_FORGE_GITHUB_OAUTH_ENABLED", "true")
	t.Setenv("DAGGER_KUBERNETES_FORGE_GITHUB_OAUTH_CLIENT_ID", "client-id")
	t.Setenv("DAGGER_KUBERNETES_FORGE_GITHUB_OAUTH_CLIENT_SECRET", "client-secret")
	t.Setenv("DAGGER_KUBERNETES_FORGE_GITHUB_OAUTH_STATE_TTL", "20m")
	t.Setenv("DAGGER_KUBERNETES_FORGE_GITHUB_HTTP_TIMEOUT", "20s")
	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	o := cfg.Forge.GitHub.OAuth
	if !o.Enabled || o.ClientID != "client-id" || o.ClientSecret != "client-secret" {
		t.Fatalf("oauth = %+v", o)
	}
	if o.StateTTL != 20*time.Minute || cfg.Forge.GitHub.HTTPTimeout != 20*time.Second {
		t.Fatalf("durations = %v / %v", o.StateTTL, cfg.Forge.GitHub.HTTPTimeout)
	}
}

// TestLoadForgeOAuthIndependentOfAuthOAuth proves credential linking needs no
// login provider: internal auth alone plus forge.github.oauth is valid.
func TestLoadForgeOAuthIndependentOfAuthOAuth(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.app.yaml")
	content := []byte(`auth:
  internal:
    enabled: true
  oauth:
    enabled: false
forge:
  github:
    oauth:
      enabled: true
      client_id: "client-id"
      client_secret: "client-secret"
`)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load = %v", err)
	}
	if !cfg.Forge.GitHub.OAuth.Enabled {
		t.Fatal("forge oauth must be enabled")
	}
	if cfg.Auth.OAuth.Enabled {
		t.Fatal("auth.oauth must remain disabled")
	}
}

func TestValidateForgeConfigRejections(t *testing.T) {
	base := func() *domain.Config {
		return &domain.Config{Forge: domain.ForgeConfig{GitHub: domain.ForgeGitHubConfig{
			HTTPTimeout: 15 * time.Second,
			OAuth: domain.ForgeGitHubOAuthConfig{
				OAuthBaseURL:      "https://github.com",
				DeviceFlowEnabled: true,
				RefreshEnabled:    true,
				Enabled:           true,
				ClientID:          "id",
				ClientSecret:      "secret",
				Scopes:            []string{"repo"},
				StateTTL:          10 * time.Minute,
			},
		}}}
	}
	cases := []struct {
		name   string
		mutate func(*domain.Config)
		want   string
	}{
		{"timeout zero", func(c *domain.Config) { c.Forge.GitHub.HTTPTimeout = 0 }, "http_timeout"},
		{"timeout too long", func(c *domain.Config) { c.Forge.GitHub.HTTPTimeout = 3 * time.Minute }, "http_timeout"},
		{"api url insecure", func(c *domain.Config) { c.Forge.GitHub.AllowedAPIURLs = []string{"http://evil.example.com"} }, "allowed_api_urls"},
		{"api url userinfo", func(c *domain.Config) { c.Forge.GitHub.AllowedAPIURLs = []string{"https://u:p@example.com"} }, "allowed_api_urls"},
		{"oauth base insecure", func(c *domain.Config) { c.Forge.GitHub.OAuth.OAuthBaseURL = "http://evil.example.com" }, "oauth_base_url"},
		{"redirect wrong path", func(c *domain.Config) {
			c.Forge.GitHub.OAuth.AllowedRedirectURIs = []string{"https://example.com/other"}
		}, "allowed_redirect_uris"},
		{"client id missing", func(c *domain.Config) { c.Forge.GitHub.OAuth.ClientID = "" }, "client_id"},
		{"client secret missing", func(c *domain.Config) { c.Forge.GitHub.OAuth.ClientSecret = "" }, "client_secret"},
		{"scopes empty", func(c *domain.Config) { c.Forge.GitHub.OAuth.Scopes = nil }, "scopes"},
		{"scope control char", func(c *domain.Config) { c.Forge.GitHub.OAuth.Scopes = []string{"repo\x00"} }, "scopes"},
		{"state ttl too short", func(c *domain.Config) { c.Forge.GitHub.OAuth.StateTTL = 30 * time.Second }, "state_ttl"},
		{"state ttl too long", func(c *domain.Config) { c.Forge.GitHub.OAuth.StateTTL = 2 * time.Hour }, "state_ttl"},
		{"refresh skew negative", func(c *domain.Config) { c.Forge.GitHub.OAuth.RefreshSkew = -time.Minute }, "refresh_skew"},
		{"refresh skew too long", func(c *domain.Config) { c.Forge.GitHub.OAuth.RefreshSkew = 2 * time.Hour }, "refresh_skew"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.mutate(cfg)
			err := validateForgeConfig(cfg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v want substring %q", err, tc.want)
			}
		})
	}
	if err := validateForgeConfig(base()); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	loopback := base()
	loopback.Forge.GitHub.OAuth.AllowedRedirectURIs = []string{"http://127.0.0.1:3000/github/callback"}
	loopback.Forge.GitHub.AllowedAPIURLs = []string{"http://localhost:8081"}
	if err := validateForgeConfig(loopback); err != nil {
		t.Fatalf("loopback URLs rejected: %v", err)
	}
}

func TestValidateForgeConfigDeviceFlow(t *testing.T) {
	base := func() *domain.Config {
		return &domain.Config{Forge: domain.ForgeConfig{GitHub: domain.ForgeGitHubConfig{
			HTTPTimeout: 15 * time.Second,
			OAuth: domain.ForgeGitHubOAuthConfig{
				OAuthBaseURL:      "https://github.com",
				DeviceFlowEnabled: true,
				Enabled:           false,
				ClientID:          "device-client-id",
				Scopes:            []string{"repo"},
				StateTTL:          10 * time.Minute,
			},
		}}}
	}
	cases := []struct {
		name   string
		mutate func(*domain.Config)
		want   string
	}{
		{"device only valid", func(*domain.Config) {}, ""},
		{"device only without secret valid", func(c *domain.Config) { c.Forge.GitHub.OAuth.ClientSecret = "" }, ""},
		{"device only without redirect url valid", func(c *domain.Config) { c.Forge.GitHub.OAuth.AllowedRedirectURIs = nil }, ""},
		{"device only without scopes", func(c *domain.Config) { c.Forge.GitHub.OAuth.Scopes = nil }, "scopes"},
		{"device only invalid scope", func(c *domain.Config) { c.Forge.GitHub.OAuth.Scopes = []string{"repo\x00"} }, "scopes"},
		{"redirect flow without secret", func(c *domain.Config) { c.Forge.GitHub.OAuth.Enabled = true }, "client_secret"},
		{"redirect flow valid", func(c *domain.Config) {
			c.Forge.GitHub.OAuth.Enabled = true
			c.Forge.GitHub.OAuth.ClientSecret = "secret"
		}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.mutate(cfg)
			err := validateForgeConfig(cfg)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("valid config rejected: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v want substring %q", err, tc.want)
			}
		})
	}
}

func TestLoadForgeGitHubDeviceOnlyConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.app.yaml")
	content := []byte(`auth:
  internal:
    enabled: true
forge:
  github:
    oauth:
      enabled: false
      client_id: "device-client-id"
      device_flow_enabled: true
`)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("device-only config rejected: %v", err)
	}
	o := cfg.Forge.GitHub.OAuth
	if o.Enabled || o.ClientID != "device-client-id" || !o.DeviceFlowEnabled {
		t.Fatalf("oauth = %+v", o)
	}
	if o.ClientSecret != "" {
		t.Fatalf("client_secret must stay empty for a device-only config, got %q", o.ClientSecret)
	}
	svc := service.NewGitHubIntegrationService(service.GitHubIntegrationConfig{
		OAuthEnabled:      o.Enabled,
		ClientID:          o.ClientID,
		ClientSecret:      o.ClientSecret,
		Scopes:            o.Scopes,
		StateTTL:          o.StateTTL,
		DeviceFlowEnabled: o.DeviceFlowEnabled,
	}, service.GitHubIntegrationDeps{})
	if !svc.DeviceFlowEnabled() {
		t.Fatal("device flow must be available with a client ID and no redirect flow")
	}
}

func TestLoadForgeGitHubDeviceFlowWithoutClientIDIsUnavailable(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("default config rejected: %v", err)
	}
	o := cfg.Forge.GitHub.OAuth
	if o.ClientID != "" || !o.DeviceFlowEnabled {
		t.Fatalf("defaults changed: %+v", o)
	}
	svc := service.NewGitHubIntegrationService(service.GitHubIntegrationConfig{
		OAuthEnabled:      o.Enabled,
		ClientID:          o.ClientID,
		Scopes:            o.Scopes,
		StateTTL:          o.StateTTL,
		DeviceFlowEnabled: o.DeviceFlowEnabled,
	}, service.GitHubIntegrationDeps{})
	if svc.DeviceFlowEnabled() {
		t.Fatal("device flow must be unavailable without a client ID")
	}
}

func TestLoadRejectsInvalidForgeConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.app.yaml")
	content := []byte(`forge:
  github:
    oauth:
      enabled: true
      client_id: "id"
      client_secret: "secret"
      oauth_base_url: "http://evil.example.com"
`)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "validate forge config") {
		t.Fatalf("err = %v want wrapped forge validation", err)
	}
}

func TestLoadRejectsInternalDisabledWithoutOAuth(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.app.yaml")
	content := []byte("auth:\n  internal:\n    enabled: false\n")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	_, err := Load(path)
	if err == nil {
		t.Fatal("Load = nil, want validation error")
	}
	if !strings.Contains(err.Error(), "validate auth config") ||
		!strings.Contains(err.Error(), "auth.internal.enabled: false requires auth.oauth.enabled") {
		t.Fatalf("Load error = %q, want wrapped validation message", err.Error())
	}
}

func TestLoadInvalidPublicURLScheme(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.app.yaml")
	content := []byte("server:\n  public_url: \"ftp://x\"\n")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	_, err := Load(path)
	if err == nil {
		t.Fatal("Load = nil, want validation error")
	}
	if !strings.Contains(err.Error(), "server.public_url") ||
		!strings.Contains(err.Error(), "pipeline url base must be http(s)") {
		t.Fatalf("Load error = %q, want public_url scheme validation message", err.Error())
	}
}

func TestLoadEmptyPublicURL(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.app.yaml")
	content := []byte("server:\n  public_url: \"\"\n")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	_, err := Load(path)
	if err == nil {
		t.Fatal("Load = nil, want validation error")
	}
	if !strings.Contains(err.Error(), "server.public_url must be set so a pipeline view URL can be derived") {
		t.Fatalf("Load error = %q, want empty public_url message", err.Error())
	}
}

func TestLoadPublicURLValid(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.app.yaml")
	content := []byte("server:\n  public_url: \"https://supv.example.com\"\n")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	if _, err := Load(path); err != nil {
		t.Fatalf("Load: %v", err)
	}
}

func TestLoadVersionRetentionRejectsTinyPositive(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{name: "unquoted integer decodes to nanoseconds", content: "fleet:\n  version_retention: 24\n"},
		{name: "quoted nanosecond string", content: "fleet:\n  version_retention: \"1ns\"\n"},
		{name: "seconds below floor", content: "fleet:\n  version_retention: \"30s\"\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.app.yaml")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}

			_, err := Load(path)
			if err == nil {
				t.Fatal("Load = nil, want validation error")
			}
			if !strings.Contains(err.Error(), "fleet.version_retention") ||
				!strings.Contains(err.Error(), "too small") {
				t.Fatalf("Load error = %q, want version_retention validation message", err.Error())
			}
		})
	}
}

func TestLoadVersionRetentionDisabledAndValid(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{name: "zero disables", content: "fleet:\n  version_retention: \"0s\"\n"},
		{name: "negative disables", content: "fleet:\n  version_retention: \"-1h\"\n"},
		{name: "valid duration", content: "fleet:\n  version_retention: \"2h\"\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.app.yaml")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}

			if _, err := Load(path); err != nil {
				t.Fatalf("Load: %v", err)
			}
		})
	}
}

func TestLoadPublicURLWithUserinfo(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.app.yaml")
	content := []byte("server:\n  public_url: \"https://user:pass@supv.example.com\"\n")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	_, err := Load(path)
	if err == nil {
		t.Fatal("Load = nil, want validation error for userinfo in public_url")
	}
	if !strings.Contains(err.Error(), "must not contain userinfo") {
		t.Fatalf("Load error = %q, want userinfo rejection message", err.Error())
	}
}

func TestLoadCLIDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("Load with missing file: %v", err)
	}

	if !cfg.CLI.Enabled {
		t.Fatal("cli.enabled default should be true")
	}
	if cfg.CLI.CacheRepo != "dagger-kubernetes/cli-cache" {
		t.Fatalf("cli.cache_repo default = %q, want dagger-kubernetes/cli-cache", cfg.CLI.CacheRepo)
	}
	if cfg.CLI.ReleaseListTTL != time.Hour {
		t.Fatalf("cli.release_list_ttl default = %v, want 1h", cfg.CLI.ReleaseListTTL)
	}
	if cfg.CLI.DownloadTimeout != 5*time.Minute {
		t.Fatalf("cli.download_timeout default = %v, want 5m", cfg.CLI.DownloadTimeout)
	}
	if cfg.CLI.Upstream.ReleasesURL != "https://api.github.com/repos/dagger/dagger/releases" {
		t.Fatalf("cli.upstream.releases_url default = %q", cfg.CLI.Upstream.ReleasesURL)
	}
	if cfg.CLI.Upstream.DownloadBase != "https://github.com/dagger/dagger/releases/download" {
		t.Fatalf("cli.upstream.download_base default = %q", cfg.CLI.Upstream.DownloadBase)
	}
	if cfg.CLI.Upstream.GitHubToken != "" {
		t.Fatalf("cli.upstream.github_token default should be empty, got %q", cfg.CLI.Upstream.GitHubToken)
	}
}

func TestLoadCLIEnvOverride(t *testing.T) {
	t.Setenv("DAGGER_KUBERNETES_CLI_RELEASE_LIST_TTL", "30m")
	t.Setenv("DAGGER_KUBERNETES_CLI_UPSTREAM_GITHUB_TOKEN", "ghp_testtoken")
	t.Setenv("DAGGER_KUBERNETES_CLI_UPSTREAM_RELEASES_URL", "https://mirror.example.com/releases")

	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.CLI.ReleaseListTTL != 30*time.Minute {
		t.Fatalf("cli.release_list_ttl = %v, want 30m", cfg.CLI.ReleaseListTTL)
	}
	if cfg.CLI.Upstream.GitHubToken != "ghp_testtoken" {
		t.Fatalf("cli.upstream.github_token = %q, want ghp_testtoken", cfg.CLI.Upstream.GitHubToken)
	}
	if cfg.CLI.Upstream.ReleasesURL != "https://mirror.example.com/releases" {
		t.Fatalf("cli.upstream.releases_url = %q, want mirror", cfg.CLI.Upstream.ReleasesURL)
	}
}

func TestValidateCLIConfig(t *testing.T) {
	base := func() *domain.Config {
		cfg := &domain.Config{
			CLI: domain.CLIConfig{
				Enabled:         true,
				CacheRepo:       "dagger-kubernetes/cli-cache",
				S3Prefix:        "cli-cache",
				ReleaseListTTL:  time.Hour,
				DownloadTimeout: 5 * time.Minute,
				Upstream: domain.CLIUpstreamConfig{
					ReleasesURL:  "https://api.github.com/repos/dagger/dagger/releases",
					DownloadBase: "https://github.com/dagger/dagger/releases/download",
				},
			},
		}
		cfg.Cache.S3.Bucket = "shared"
		return cfg
	}

	tests := []struct {
		name    string
		mut     func(c *domain.Config)
		wantErr string
	}{
		{name: "valid", mut: func(c *domain.Config) {}},
		{name: "disabled skips validation", mut: func(c *domain.Config) {
			c.CLI.Enabled = false
			c.CLI.Upstream.ReleasesURL = "not-a-url"
			c.CLI.ReleaseListTTL = 0
			c.CLI.DownloadTimeout = 0
			c.CLI.CacheRepo = ""
		}},
		{name: "bad releases_url", mut: func(c *domain.Config) {
			c.CLI.Upstream.ReleasesURL = "ftp://x"
		}, wantErr: "cli.upstream.releases_url must be an absolute http(s) URL"},
		{name: "relative releases_url", mut: func(c *domain.Config) {
			c.CLI.Upstream.ReleasesURL = "/releases"
		}, wantErr: "cli.upstream.releases_url must be an absolute http(s) URL"},
		{name: "bad download_base", mut: func(c *domain.Config) {
			c.CLI.Upstream.DownloadBase = "not a url"
		}, wantErr: "cli.upstream.download_base must be an absolute http(s) URL"},
		{name: "zero release_list_ttl", mut: func(c *domain.Config) {
			c.CLI.ReleaseListTTL = 0
		}, wantErr: "cli.release_list_ttl must be > 0"},
		{name: "negative download_timeout", mut: func(c *domain.Config) {
			c.CLI.DownloadTimeout = -time.Second
		}, wantErr: "cli.download_timeout must be > 0"},
		{name: "empty cache_repo", mut: func(c *domain.Config) {
			c.CLI.CacheRepo = ""
		}, wantErr: "cli.cache_repo must not be empty"},
		{name: "invalid cache_repo", mut: func(c *domain.Config) {
			c.CLI.CacheRepo = "UPPER/INVALID"
		}, wantErr: "not a valid OCI repository name"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := base()
			tt.mut(cfg)
			err := validateCLIConfig(cfg)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateCLIConfig = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("validateCLIConfig = nil, want error containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateCLIConfig = %q, want containing %q", err.Error(), tt.wantErr)
			}
		})
	}
}

func TestLoadRejectsInvalidCLIConfig(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{name: "bad releases url", content: "cli:\n  enabled: true\n  upstream:\n    releases_url: \"ftp://x\"\n"},
		{name: "zero ttl", content: "cli:\n  enabled: true\n  release_list_ttl: \"0s\"\n"},
		{name: "disabled bad url tolerated", content: "cli:\n  enabled: false\n  upstream:\n    releases_url: \"ftp://x\"\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.app.yaml")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}

			_, err := Load(path)
			if tc.name == "disabled bad url tolerated" {
				if err != nil {
					t.Fatalf("Load = %v, want nil (disabled)", err)
				}
				return
			}
			if err == nil {
				t.Fatal("Load = nil, want validation error")
			}
			if !strings.Contains(err.Error(), "validate cli config") {
				t.Fatalf("Load error = %q, want wrapped cli validation message", err.Error())
			}
		})
	}
}

func TestValidateCIConfig(t *testing.T) {
	base := func() *domain.Config {
		return &domain.Config{
			CI: domain.CIConfig{
				Jenkins: domain.JenkinsConfig{
					DynamicStages:     true,
					StepsPollInterval: 2 * time.Second,
					StepsMaxDepth:     8,
				},
			},
		}
	}

	tests := []struct {
		name    string
		mut     func(c *domain.Config)
		wantErr string
	}{
		{name: "valid", mut: func(c *domain.Config) {}},
		{name: "disabled skips poll-interval check", mut: func(c *domain.Config) {
			c.CI.Jenkins.DynamicStages = false
			c.CI.Jenkins.StepsPollInterval = 0
		}},
		{name: "zero poll interval when enabled", mut: func(c *domain.Config) {
			c.CI.Jenkins.StepsPollInterval = 0
		}, wantErr: "ci.jenkins.steps_poll_interval must be > 0"},
		{name: "negative poll interval when enabled", mut: func(c *domain.Config) {
			c.CI.Jenkins.StepsPollInterval = -time.Second
		}, wantErr: "ci.jenkins.steps_poll_interval must be > 0"},
		{name: "negative max depth", mut: func(c *domain.Config) {
			c.CI.Jenkins.StepsMaxDepth = -1
		}, wantErr: "ci.jenkins.steps_max_depth must be >= 0"},
		{name: "zero max depth allowed", mut: func(c *domain.Config) {
			c.CI.Jenkins.StepsMaxDepth = 0
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := base()
			tt.mut(cfg)
			err := validateCIConfig(cfg)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateCIConfig = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("validateCIConfig = nil, want error containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateCIConfig = %q, want containing %q", err.Error(), tt.wantErr)
			}
		})
	}
}

func TestLoadRejectsInvalidCIConfig(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{name: "zero poll interval", content: "ci:\n  jenkins:\n    dynamic_stages: true\n    steps_poll_interval: \"0s\"\n"},
		{name: "negative max depth", content: "ci:\n  jenkins:\n    steps_max_depth: -1\n"},
		{name: "disabled zero poll interval tolerated", content: "ci:\n  jenkins:\n    dynamic_stages: false\n    steps_poll_interval: \"0s\"\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.app.yaml")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}

			_, err := Load(path)
			if tc.name == "disabled zero poll interval tolerated" {
				if err != nil {
					t.Fatalf("Load = %v, want nil (disabled)", err)
				}
				return
			}
			if err == nil {
				t.Fatal("Load = nil, want validation error")
			}
			if !strings.Contains(err.Error(), "validate ci config") {
				t.Fatalf("Load error = %q, want wrapped ci validation message", err.Error())
			}
		})
	}
}

func TestLoadExtendedDurationUnits(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.app.yaml")
	content := []byte(`
auth:
  jwt:
    refresh_ttl: "7d"
history:
  gc:
    max_age: "7d"
fleet:
  replica_idle_ttl: "1w"
  version_retention: "1.5d"
cli:
  release_list_ttl: "2d3h"
`)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Auth.JWT.RefreshTTL != 168*time.Hour {
		t.Fatalf("auth.jwt.refresh_ttl = %v, want 168h (7d)", cfg.Auth.JWT.RefreshTTL)
	}
	if cfg.History.GC.MaxAge != 168*time.Hour {
		t.Fatalf("history.gc.max_age = %v, want 168h (7d)", cfg.History.GC.MaxAge)
	}
	if cfg.Fleet.ReplicaIdleTTL != 7*24*time.Hour {
		t.Fatalf("fleet.replica_idle_ttl = %v, want 168h (1w)", cfg.Fleet.ReplicaIdleTTL)
	}
	if cfg.Fleet.VersionRetention != 36*time.Hour {
		t.Fatalf("fleet.version_retention = %v, want 36h (1.5d)", cfg.Fleet.VersionRetention)
	}
	if cfg.CLI.ReleaseListTTL != 51*time.Hour {
		t.Fatalf("cli.release_list_ttl = %v, want 51h (2d3h)", cfg.CLI.ReleaseListTTL)
	}
}

func TestLoadEnvExtendedDuration(t *testing.T) {
	t.Setenv("DAGGER_KUBERNETES_AUTH_JWT_REFRESH_TTL", "7d")
	t.Setenv("DAGGER_KUBERNETES_HISTORY_GC_MAX_AGE", "14d")

	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Auth.JWT.RefreshTTL != 168*time.Hour {
		t.Fatalf("env auth.jwt.refresh_ttl = %v, want 168h (7d)", cfg.Auth.JWT.RefreshTTL)
	}
	if cfg.History.GC.MaxAge != 14*24*time.Hour {
		t.Fatalf("env history.gc.max_age = %v, want 336h (14d)", cfg.History.GC.MaxAge)
	}
}

func TestLoadDottedMapKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.app.yaml")
	content := []byte(`
fleet:
  engine_pvc_labels:
    recurring-job-group.longhorn.io/nobackup: "enabled"
    recurring-job-group.longhorn.io/source: "enabled"
    recurring-job.longhorn.io/snapshots: "enabled"
  engine_node_selector:
    node-role.kubernetes.io/control-plane: "true"
  engine_extra_env_from:
    http.proxy:
      secretName: "proxy"
      key: "HTTP_PROXY"
  engine_registry_mirrors:
    docker.io:
      - "hm-registry.hm.dm.ad/docker-hub"
      - "mirror.gcr.io"
    public.ecr.aws:
      - "hm-registry.hm.dm.ad/docker-aws"
    ghcr.io:
      - "hm-registry.hm.dm.ad/docker-github"
    docker.elastic.co:
      - "hm-registry.hm.dm.ad/docker-elastic"
    gcr.io:
      - "hm-registry.hm.dm.ad/gcr.io"
`)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	wantLabels := map[string]string{
		"recurring-job-group.longhorn.io/nobackup": "enabled",
		"recurring-job-group.longhorn.io/source":   "enabled",
		"recurring-job.longhorn.io/snapshots":      "enabled",
	}
	if len(cfg.Fleet.EnginePVCLabels) != len(wantLabels) {
		t.Fatalf("engine_pvc_labels = %v, want %v", cfg.Fleet.EnginePVCLabels, wantLabels)
	}
	for k, want := range wantLabels {
		if cfg.Fleet.EnginePVCLabels[k] != want {
			t.Errorf("engine_pvc_labels[%q] = %q, want %q", k, cfg.Fleet.EnginePVCLabels[k], want)
		}
	}

	if cfg.Fleet.EngineNodeSelector["node-role.kubernetes.io/control-plane"] != "true" {
		t.Errorf("engine_node_selector = %v, want dotted key preserved", cfg.Fleet.EngineNodeSelector)
	}

	src, ok := cfg.Fleet.EngineExtraEnvFrom["http.proxy"]
	if !ok {
		t.Fatalf("engine_extra_env_from = %v, want dotted key http.proxy", cfg.Fleet.EngineExtraEnvFrom)
	}
	if src.SecretName != "proxy" || src.Key != "HTTP_PROXY" {
		t.Errorf("engine_extra_env_from[http.proxy] = %+v", src)
	}

	wantMirrors := map[string][]string{
		"docker.io":         {"hm-registry.hm.dm.ad/docker-hub", "mirror.gcr.io"},
		"public.ecr.aws":    {"hm-registry.hm.dm.ad/docker-aws"},
		"ghcr.io":           {"hm-registry.hm.dm.ad/docker-github"},
		"docker.elastic.co": {"hm-registry.hm.dm.ad/docker-elastic"},
		"gcr.io":            {"hm-registry.hm.dm.ad/gcr.io"},
	}
	if len(cfg.Fleet.EngineRegistryMirrors) != len(wantMirrors) {
		t.Fatalf("engine_registry_mirrors = %v, want %v", cfg.Fleet.EngineRegistryMirrors, wantMirrors)
	}
	for k, want := range wantMirrors {
		got := cfg.Fleet.EngineRegistryMirrors[k]
		if len(got) != len(want) {
			t.Fatalf("engine_registry_mirrors[%q] = %v, want %v", k, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("engine_registry_mirrors[%q][%d] = %q, want %q", k, i, got[i], want[i])
			}
		}
	}
}

func TestLoadRejectsInvalidDuration(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{name: "jwt refresh_ttl", content: "auth:\n  jwt:\n    refresh_ttl: \"banana\"\n"},
		{name: "history gc max_age", content: "history:\n  gc:\n    max_age: \"7x\"\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.app.yaml")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}

			_, err := Load(path)
			if err == nil {
				t.Fatal("Load = nil, want duration parse error")
			}
			if !strings.Contains(err.Error(), "unmarshal config") || !strings.Contains(err.Error(), "time:") {
				t.Fatalf("Load error = %q, want wrapped duration parse error", err.Error())
			}
		})
	}
}

func TestParseExtendedDuration(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    time.Duration
		wantErr string
	}{
		{name: "days", in: "7d", want: 168 * time.Hour},
		{name: "weeks", in: "1w", want: 7 * 24 * time.Hour},
		{name: "two weeks", in: "2w", want: 14 * 24 * time.Hour},
		{name: "fractional days", in: "1.5d", want: 36 * time.Hour},
		{name: "negative days", in: "-7d", want: -168 * time.Hour},
		{name: "days and hours", in: "1d12h", want: 36 * time.Hour},
		{name: "mixed with minutes", in: "2d3h4m", want: 51*time.Hour + 4*time.Minute},
		{name: "std minutes", in: "90m", want: 90 * time.Minute},
		{name: "std composite", in: "1m30s", want: 90 * time.Second},
		{name: "std hours", in: "168h", want: 168 * time.Hour},
		{name: "zero", in: "0", want: 0},
		{name: "zero unit", in: "0s", want: 0},
		{name: "fractional hours", in: "1.5h", want: 90 * time.Minute},
		{name: "microseconds", in: "250us", want: 250 * time.Microsecond},
		{name: "huge days overflow float", in: strings.Repeat("9", 400) + "d", wantErr: "time:"},
		{name: "huge hours overflow int", in: strings.Repeat("9", 400) + "h", wantErr: "time:"},
		{name: "empty", in: "", wantErr: "invalid duration"},
		{name: "garbage", in: "abc", wantErr: "invalid duration"},
		{name: "unknown unit", in: "7x", wantErr: "unknown unit"},
		{name: "double unit", in: "7dd", wantErr: "time:"},
		{name: "unit first", in: "d7", wantErr: "time:"},
		{name: "bad decimal", in: "1.2.3d", wantErr: "time:"},
		{name: "space", in: "7d 1h", wantErr: "time:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseExtendedDuration(tt.in)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("parseExtendedDuration(%q) = %v, want %v", tt.in, err, tt.want)
				}
				if got != tt.want {
					t.Fatalf("parseExtendedDuration(%q) = %v, want %v", tt.in, got, tt.want)
				}
				return
			}
			if err == nil {
				t.Fatalf("parseExtendedDuration(%q) = %v, want error containing %q", tt.in, got, tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("parseExtendedDuration(%q) error = %q, want containing %q", tt.in, err.Error(), tt.wantErr)
			}
		})
	}
}

func TestExactKeyPrefix(t *testing.T) {
	tests := []struct {
		name string
		src  any
		key  string
		want string
	}{
		{name: "nil source", src: nil, key: "a.b", want: ""},
		{name: "longest dotted match", src: map[string]any{"a.b": 1, "a": 2, "x": 3}, key: "a.b.c", want: "a.b"},
		{name: "exact dotted match", src: map[string]any{"docker.io": []any{"x"}}, key: "docker.io", want: "docker.io"},
		{name: "no match", src: map[string]any{"a": 1}, key: "x.y", want: ""},
		{name: "typed string map match", src: map[string]string{"a.b": "v"}, key: "a.b.c", want: "a.b"},
		{name: "typed string map no match", src: map[string]string{"a": "v"}, key: "b.c", want: ""},
		{name: "unhandled source type", src: []string{"a"}, key: "a.b", want: ""},
		{name: "empty key", src: map[string]any{"a": 1}, key: "", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := exactKeyPrefix(tt.src, tt.key); got != tt.want {
				t.Fatalf("exactKeyPrefix(%#v, %q) = %q, want %q", tt.src, tt.key, got, tt.want)
			}
		})
	}
}

func TestInsertSetting(t *testing.T) {
	t.Run("fallback walk without structure", func(t *testing.T) {
		v := viper.New()
		dst := map[string]any{}
		insertSetting(v, dst, "x.y.z", "v", nil)
		sub, ok := dst["x"].(map[string]any)
		if !ok {
			t.Fatalf("dst = %#v, want nested maps", dst)
		}
		sub2, ok := sub["y"].(map[string]any)
		if !ok || sub2["z"] != "v" {
			t.Fatalf("dst = %#v, want x.y.z = v", dst)
		}
	})

	t.Run("descends into existing subtree", func(t *testing.T) {
		v := viper.New()
		v.Set("a.b", 1)
		v.Set("a.c", 2)
		dst := map[string]any{}
		insertSetting(v, dst, "a.b", 1, nil)
		insertSetting(v, dst, "a.c", 2, nil)
		sub, ok := dst["a"].(map[string]any)
		if !ok || sub["b"] != 1 || sub["c"] != 2 {
			t.Fatalf("dst = %#v, want a.b = 1 and a.c = 2", dst)
		}
	})

	t.Run("dotted map key preserved", func(t *testing.T) {
		v := viper.New()
		v.Set("fleet.engine_registry_mirrors", map[string]any{"docker.io": []any{"mirror.gcr.io"}})
		dst := map[string]any{}
		insertSetting(v, dst, "fleet.engine_registry_mirrors.docker.io", []string{"mirror.gcr.io"}, nil)
		fleet, ok := dst["fleet"].(map[string]any)
		if !ok {
			t.Fatalf("dst = %#v, want fleet subtree", dst)
		}
		mirrors, ok := fleet["engine_registry_mirrors"].(map[string]any)
		if !ok {
			t.Fatalf("dst = %#v, want engine_registry_mirrors map", dst)
		}
		if _, ok := mirrors["docker.io"]; !ok {
			t.Fatalf("mirrors = %#v, want intact docker.io key", mirrors)
		}
		if _, mangled := mirrors["docker"]; mangled {
			t.Fatalf("mirrors = %#v, docker.io key was split on the dot", mirrors)
		}
	})

	t.Run("dotted key with nested map value", func(t *testing.T) {
		v := viper.New()
		v.Set("fleet.engine_extra_env_from", map[string]any{"http.proxy": map[string]any{"secretName": "proxy", "key": "HTTP_PROXY"}})
		dst := map[string]any{}
		insertSetting(v, dst, "fleet.engine_extra_env_from.http.proxy.secretname", "proxy", nil)
		fleet, ok := dst["fleet"].(map[string]any)
		if !ok {
			t.Fatalf("dst = %#v, want fleet subtree", dst)
		}
		envFrom, ok := fleet["engine_extra_env_from"].(map[string]any)
		if !ok {
			t.Fatalf("dst = %#v, want engine_extra_env_from map", dst)
		}
		proxy, ok := envFrom["http.proxy"].(map[string]any)
		if !ok {
			t.Fatalf("envFrom = %#v, want intact http.proxy key", envFrom)
		}
		if proxy["secretname"] != "proxy" {
			t.Fatalf("envFrom = %#v, want http.proxy.secretname = proxy", envFrom)
		}
	})
}

func TestCollectSettingsSkipsShadowedKeys(t *testing.T) {
	t.Setenv("DAGGER_KUBERNETES_SERVER", "whole-tree-value")
	v := viper.New()
	v.SetEnvPrefix("DAGGER_KUBERNETES")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()
	v.SetDefault("server.control_addr", ":8080")
	v.SetDefault("log_level", "info")

	settings := collectSettings(v, nil)
	if _, ok := settings["server"]; ok {
		t.Fatalf("settings = %#v, want server subtree shadowed by env and skipped", settings)
	}
	if settings["log_level"] != "info" {
		t.Fatalf("settings[log_level] = %v, want info", settings["log_level"])
	}
}

func TestDecodeSettingsRejectsNonPointer(t *testing.T) {
	err := decodeSettings(nil, struct{}{})
	if err == nil || !strings.Contains(err.Error(), "pointer") {
		t.Fatalf("decodeSettings(nil, struct) = %v, want pointer error", err)
	}
}

func TestLoadCacheS3Defaults(t *testing.T) {
	// Disable the S3 consumer and clear the TestMain-provided prerequisites
	// to observe the raw defaults.
	t.Setenv("DAGGER_KUBERNETES_CLI_ENABLED", "false")
	t.Setenv("DAGGER_KUBERNETES_CACHE_S3_BUCKET", "")
	t.Setenv("DAGGER_KUBERNETES_CACHE_S3_ENDPOINT", "")

	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("Load with missing file: %v", err)
	}

	if cfg.Cache.S3.Endpoint != "" {
		t.Fatalf("cache.s3.endpoint default should be empty, got %q", cfg.Cache.S3.Endpoint)
	}
	if cfg.Cache.S3.Bucket != "" {
		t.Fatalf("cache.s3.bucket default should be empty, got %q", cfg.Cache.S3.Bucket)
	}
	if cfg.Cache.S3.Region != "us-east-1" {
		t.Fatalf("cache.s3.region default = %q, want us-east-1", cfg.Cache.S3.Region)
	}
	if !cfg.Cache.S3.UseSSL {
		t.Fatal("cache.s3.use_ssl default should be true")
	}
	if cfg.Cache.S3.AccessKey != "" || cfg.Cache.S3.SecretKey != "" {
		t.Fatal("cache.s3.access_key/secret_key defaults should be empty")
	}
	if cfg.CLI.S3Bucket != "" {
		t.Fatalf("cli.s3_bucket default should be empty, got %q", cfg.CLI.S3Bucket)
	}
	if cfg.CLI.S3Prefix != "cli-cache" {
		t.Fatalf("cli.s3_prefix default = %q, want cli-cache", cfg.CLI.S3Prefix)
	}
}

func TestLoadCacheS3EnvOverride(t *testing.T) {
	t.Setenv("DAGGER_KUBERNETES_CACHE_S3_ENDPOINT", "minio.example.com:9000")
	t.Setenv("DAGGER_KUBERNETES_CACHE_S3_BUCKET", "snapshots")
	t.Setenv("DAGGER_KUBERNETES_CACHE_S3_REGION", "eu-west-1")
	t.Setenv("DAGGER_KUBERNETES_CACHE_S3_USE_SSL", "false")
	t.Setenv("DAGGER_KUBERNETES_CLI_S3_PREFIX", "mirror/cli")

	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Cache.S3.Endpoint != "minio.example.com:9000" {
		t.Fatalf("cache.s3.endpoint = %q", cfg.Cache.S3.Endpoint)
	}
	if cfg.Cache.S3.Bucket != "snapshots" {
		t.Fatalf("cache.s3.bucket = %q", cfg.Cache.S3.Bucket)
	}
	if cfg.Cache.S3.Region != "eu-west-1" {
		t.Fatalf("cache.s3.region = %q", cfg.Cache.S3.Region)
	}
	if cfg.Cache.S3.UseSSL {
		t.Fatal("cache.s3.use_ssl = true, want false")
	}
	if cfg.CLI.S3Prefix != "mirror/cli" {
		t.Fatalf("cli.s3_prefix = %q", cfg.CLI.S3Prefix)
	}
}

func TestLoadEngineRegistryMirrorsHTTP(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.app.yaml")
	content := []byte(`
fleet:
  engine_registry_mirrors_http:
    - "docker-io-mirror.dagger-kubernetes.svc:5000"
    - "ghcr-io-mirror.dagger-kubernetes.svc:5000"
`)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := []string{
		"docker-io-mirror.dagger-kubernetes.svc:5000",
		"ghcr-io-mirror.dagger-kubernetes.svc:5000",
	}
	if len(cfg.Fleet.EngineRegistryMirrorsHTTP) != len(want) {
		t.Fatalf("engine_registry_mirrors_http = %v, want %v", cfg.Fleet.EngineRegistryMirrorsHTTP, want)
	}
	for i := range want {
		if cfg.Fleet.EngineRegistryMirrorsHTTP[i] != want[i] {
			t.Errorf("engine_registry_mirrors_http[%d] = %q, want %q", i, cfg.Fleet.EngineRegistryMirrorsHTTP[i], want[i])
		}
	}
}

func TestValidateS3Prerequisites(t *testing.T) {
	// baseConfig returns a config whose S3 prerequisites are satisfied, so
	// each case only mutates what it tests.
	baseConfig := func() *domain.Config {
		cfg := &domain.Config{
			CLI: domain.CLIConfig{Enabled: true, S3Prefix: "cli-cache"},
		}
		cfg.Cache.S3.Bucket = "shared"
		cfg.CLI.Upstream.ReleasesURL = "https://api.github.com/repos/dagger/dagger/releases"
		cfg.CLI.Upstream.DownloadBase = "https://github.com/dagger/dagger/releases/download"
		cfg.CLI.CacheRepo = "dagger-kubernetes/cli-cache"
		cfg.CLI.ReleaseListTTL = time.Hour
		cfg.CLI.DownloadTimeout = 5 * time.Minute
		return cfg
	}

	t.Run("cli cache", func(t *testing.T) {
		tests := []struct {
			name    string
			mut     func(*domain.Config)
			wantErr string
		}{
			{
				name: "bucket from cache.s3.bucket",
				mut:  func(c *domain.Config) {},
			},
			{
				name: "own cli bucket",
				mut: func(c *domain.Config) {
					c.Cache.S3.Bucket = ""
					c.CLI.S3Bucket = "cli-only"
				},
			},
			{
				name: "missing bucket",
				mut: func(c *domain.Config) {
					c.Cache.S3.Bucket = ""
				},
				wantErr: "cli.s3_bucket (or cache.s3.bucket) is required when cli.enabled",
			},
			{
				name: "empty prefix",
				mut: func(c *domain.Config) {
					c.CLI.S3Prefix = ""
				},
				wantErr: "cli.s3_prefix must not be empty when cli.enabled",
			},
			{
				name: "cli disabled skips bucket check",
				mut: func(c *domain.Config) {
					c.CLI.Enabled = false
					c.Cache.S3.Bucket = ""
				},
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				cfg := baseConfig()
				tt.mut(cfg)
				err := validateCLIConfig(cfg)
				if tt.wantErr == "" {
					if err != nil {
						t.Fatalf("validateCLIConfig err = %v, want nil", err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("validateCLIConfig err = %v, want %q", err, tt.wantErr)
				}
			})
		}
	})
}

func TestLoadImageCacheMirrors(t *testing.T) {
	// Defaults: no mirrors configured.
	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("Load defaults: %v", err)
	}
	if len(cfg.ImageCache.Mirrors) != 0 {
		t.Fatalf("image_cache.mirrors default = %v, want empty", cfg.ImageCache.Mirrors)
	}
	if cfg.ImageCache.TLSCAPath != "" {
		t.Fatalf("image_cache.tls_ca_path default = %q, want empty", cfg.ImageCache.TLSCAPath)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "config.app.yaml")
	content := []byte(`
image_cache:
  tls_ca_path: "/etc/dagger-kubernetes/image-cache-ca/ca.crt"
  mirrors:
    - id: "docker-io"
      host: "docker.io"
      upstream: "https://registry-1.docker.io"
      internal_addr: "rel-docker-io-mirror.dagger.svc:5000"
      external_addr: "mirror.example.com"
      backend: "s3"
    - id: "ghcr-io"
      host: "ghcr.io"
      upstream: "https://ghcr.io"
      internal_addr: "rel-ghcr-io-mirror.dagger.svc:5000"
      backend: "pvc"
      tls: true
`)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.ImageCache.Mirrors) != 2 {
		t.Fatalf("mirrors = %v, want 2", cfg.ImageCache.Mirrors)
	}
	m := cfg.ImageCache.Mirrors[0]
	if m.ID != "docker-io" || m.Host != "docker.io" || m.Upstream != "https://registry-1.docker.io" ||
		m.InternalAddr != "rel-docker-io-mirror.dagger.svc:5000" || m.Backend != "s3" {
		t.Fatalf("mirror[0] = %+v", m)
	}
	if m.ExternalAddr != "mirror.example.com" {
		t.Fatalf("mirror[0].external_addr = %q, want mirror.example.com", m.ExternalAddr)
	}
	if m.TLS {
		t.Fatalf("mirror[0].tls = true, want false (unset)")
	}
	if cfg.ImageCache.TLSCAPath != "/etc/dagger-kubernetes/image-cache-ca/ca.crt" {
		t.Fatalf("image_cache.tls_ca_path = %q", cfg.ImageCache.TLSCAPath)
	}
	if cfg.ImageCache.Mirrors[1].Backend != "pvc" {
		t.Fatalf("mirror[1].backend = %q, want pvc", cfg.ImageCache.Mirrors[1].Backend)
	}
	if !cfg.ImageCache.Mirrors[1].TLS {
		t.Fatalf("mirror[1].tls = false, want true")
	}
}

func TestValidateImageCacheConfig(t *testing.T) {
	base := func() *domain.Config {
		return &domain.Config{ImageCache: domain.ImageCacheConfig{Mirrors: []domain.ImageCacheMirror{{
			ID:           "docker-io",
			Host:         "docker.io",
			Upstream:     "https://registry-1.docker.io",
			InternalAddr: "rel-docker-io-mirror.dagger.svc:5000",
			Backend:      "s3",
		}}}}
	}

	tests := []struct {
		name    string
		mut     func(c *domain.Config)
		wantErr string
	}{
		{name: "valid"},
		{name: "empty is valid", mut: func(c *domain.Config) { c.ImageCache.Mirrors = nil }},
		{name: "missing id", mut: func(c *domain.Config) { c.ImageCache.Mirrors[0].ID = "" }, wantErr: "id must not be empty"},
		{name: "missing host", mut: func(c *domain.Config) { c.ImageCache.Mirrors[0].Host = "" }, wantErr: "host must not be empty"},
		{name: "missing internal_addr", mut: func(c *domain.Config) { c.ImageCache.Mirrors[0].InternalAddr = "" }, wantErr: "internal_addr must not be empty"},
		{name: "bad backend", mut: func(c *domain.Config) { c.ImageCache.Mirrors[0].Backend = "nfs" }, wantErr: `backend "nfs" must be "s3" or "pvc"`},
		{name: "duplicate id", mut: func(c *domain.Config) {
			c.ImageCache.Mirrors = append(c.ImageCache.Mirrors, c.ImageCache.Mirrors[0])
		}, wantErr: "duplicates an earlier entry"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := base()
			if tt.mut != nil {
				tt.mut(cfg)
			}
			err := validateImageCacheConfig(cfg)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateImageCacheConfig = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateImageCacheConfig err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadImageCacheGCDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("Load defaults: %v", err)
	}
	gc := cfg.ImageCache.GC
	if gc.Enabled {
		t.Fatal("image_cache.gc.enabled default = true, want false (opt-in)")
	}
	if gc.MaxAge != 168*time.Hour {
		t.Fatalf("image_cache.gc.max_age default = %s, want 168h", gc.MaxAge)
	}
	if gc.Schedule != time.Hour {
		t.Fatalf("image_cache.gc.schedule default = %s, want 1h", gc.Schedule)
	}
	if gc.DryRun {
		t.Fatal("image_cache.gc.dry_run default = true, want false")
	}
}

func TestLoadImageCacheGCFromFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.app.yaml")
	content := []byte(`
image_cache:
  mirrors:
    - id: "docker-io"
      host: "docker.io"
      upstream: "https://registry-1.docker.io"
      internal_addr: "rel-docker-io-mirror.dagger.svc:5000"
      backend: "s3"
  gc:
    enabled: true
    max_age: "72h"
    schedule: "30m"
    dry_run: true
`)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	gc := cfg.ImageCache.GC
	if !gc.Enabled || gc.MaxAge != 72*time.Hour || gc.Schedule != 30*time.Minute || !gc.DryRun {
		t.Fatalf("gc = %+v, want enabled/72h/30m/dry-run", gc)
	}
}

func TestValidateImageCacheGCConfig(t *testing.T) {
	base := func() *domain.Config {
		return &domain.Config{ImageCache: domain.ImageCacheConfig{
			Mirrors: []domain.ImageCacheMirror{{
				ID:           "docker-io",
				Host:         "docker.io",
				Upstream:     "https://registry-1.docker.io",
				InternalAddr: "rel-docker-io-mirror.dagger.svc:5000",
				Backend:      "s3",
			}},
			GC: domain.ImageCacheGCConfig{Enabled: true, MaxAge: 168 * time.Hour, Schedule: time.Hour},
		}}
	}

	tests := []struct {
		name    string
		mut     func(c *domain.Config)
		wantErr string
	}{
		{name: "valid"},
		{name: "disabled skips validation", mut: func(c *domain.Config) {
			c.ImageCache.GC = domain.ImageCacheGCConfig{}
		}},
		{name: "max_age zero", mut: func(c *domain.Config) {
			c.ImageCache.GC.MaxAge = 0
		}, wantErr: "image_cache.gc.max_age must be > 0"},
		{name: "max_age negative", mut: func(c *domain.Config) {
			c.ImageCache.GC.MaxAge = -time.Hour
		}, wantErr: "image_cache.gc.max_age must be > 0"},
		{name: "schedule zero", mut: func(c *domain.Config) {
			c.ImageCache.GC.Schedule = 0
		}, wantErr: "image_cache.gc.schedule must be > 0"},
		{name: "max_age below 1h floor", mut: func(c *domain.Config) {
			c.ImageCache.GC.MaxAge = 30 * time.Minute
		}, wantErr: "image_cache.gc.max_age must be >= 1h"},
		{name: "enabled without mirrors", mut: func(c *domain.Config) {
			c.ImageCache.Mirrors = nil
		}, wantErr: "requires at least one image_cache.mirrors entry"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := base()
			if tt.mut != nil {
				tt.mut(cfg)
			}
			err := validateImageCacheConfig(cfg)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateImageCacheConfig = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateImageCacheConfig err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestValidateChecksAndWorkflowsConfig(t *testing.T) {
	base := func() *domain.Config {
		return &domain.Config{
			Checks:    domain.ChecksConfig{Enabled: true, JobImage: "ghcr.io/acme/runner:latest", Timeout: time.Minute},
			Workflows: domain.WorkflowConfig{Enabled: true, JobImage: "ghcr.io/acme/runner:latest", DefaultTimeout: time.Minute, MaxParallel: 1},
		}
	}
	tests := []struct {
		name    string
		mut     func(c *domain.Config)
		wantErr string
	}{
		{name: "valid", mut: func(c *domain.Config) {}},
		{name: "checks disabled skips", mut: func(c *domain.Config) {
			c.Checks.Enabled = false
			c.Checks.JobImage = ""
			c.Checks.Timeout = 0
		}},
		{name: "checks empty job_image", mut: func(c *domain.Config) {
			c.Checks.JobImage = ""
		}, wantErr: "checks.job_image must not be empty"},
		{name: "checks zero timeout", mut: func(c *domain.Config) {
			c.Checks.Timeout = 0
		}, wantErr: "checks.timeout must be > 0"},
		{name: "workflows disabled skips", mut: func(c *domain.Config) {
			c.Workflows.Enabled = false
			c.Workflows.JobImage = ""
			c.Workflows.DefaultTimeout = 0
		}},
		{name: "workflows empty job_image", mut: func(c *domain.Config) {
			c.Workflows.JobImage = ""
		}, wantErr: "workflows.job_image must not be empty"},
		{name: "workflows zero default_timeout", mut: func(c *domain.Config) {
			c.Workflows.DefaultTimeout = 0
		}, wantErr: "workflows.default_timeout must be > 0"},
		{name: "workflows negative max_parallel", mut: func(c *domain.Config) {
			c.Workflows.MaxParallel = -1
		}, wantErr: "workflows.max_parallel must be >= 0"},
		// A runner Job namespace other than fleet.namespace is deliberately
		// NOT rejected here: the loader cannot know the ServiceAccount's RBAC
		// scope (a cluster-scoped deployment may legitimately dispatch to
		// another namespace). The namespaced-Role constraint is enforced at
		// chart render time (tests/helm/values_contract_test.go,
		// TestRenderedForeignRunnerNamespaceFails).
		{name: "checks foreign namespace needs cluster-wide RBAC but loads", mut: func(c *domain.Config) {
			c.Fleet.Namespace = "release-ns"
			c.Checks.Namespace = "other-ns"
		}},
		{name: "workflows foreign namespace needs cluster-wide RBAC but loads", mut: func(c *domain.Config) {
			c.Fleet.Namespace = "release-ns"
			c.Workflows.Namespace = "other-ns"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := base()
			tt.mut(cfg)
			err := validateChecksConfig(cfg)
			if err == nil {
				err = validateWorkflowsConfig(cfg)
			}
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadChecksAndWorkflowsDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	// Both features ship enabled: forge webhooks dispatch check runs and
	// workflow runs out of the box, with --set/<file> false as the kill switch.
	if !cfg.Checks.Enabled {
		t.Fatal("checks.enabled default = false, want true")
	}
	if !cfg.Workflows.Enabled {
		t.Fatal("workflows.enabled default = false, want true")
	}
	if cfg.Checks.JobImage != "ghcr.io/disaster37/dagger-kubernetes:latest" {
		t.Fatalf("checks.job_image default = %q", cfg.Checks.JobImage)
	}
	if cfg.Workflows.JobImage != "ghcr.io/disaster37/dagger-kubernetes:latest" {
		t.Fatalf("workflows.job_image default = %q", cfg.Workflows.JobImage)
	}
	if len(cfg.Checks.JobImagePullSecrets) != 0 || len(cfg.Workflows.JobImagePullSecrets) != 0 {
		t.Fatal("job_image_pull_secrets must default to empty")
	}
}

// TestLoadChecksAndWorkflowsExplicitDisable proves the enabled-by-default flags
// stay overridable per feature: either one can be turned off without touching
// the other.
func TestLoadChecksAndWorkflowsExplicitDisable(t *testing.T) {
	cases := []struct {
		name          string
		content       string
		wantChecks    bool
		wantWorkflows bool
	}{
		{
			name:          "checks disabled only",
			content:       "checks:\n  enabled: false\n",
			wantChecks:    false,
			wantWorkflows: true,
		},
		{
			name:          "workflows disabled only",
			content:       "workflows:\n  enabled: false\n",
			wantChecks:    true,
			wantWorkflows: false,
		},
		{
			name:          "both disabled",
			content:       "checks:\n  enabled: false\nworkflows:\n  enabled: false\n",
			wantChecks:    false,
			wantWorkflows: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.app.yaml")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Checks.Enabled != tc.wantChecks {
				t.Fatalf("checks.enabled = %v, want %v", cfg.Checks.Enabled, tc.wantChecks)
			}
			if cfg.Workflows.Enabled != tc.wantWorkflows {
				t.Fatalf("workflows.enabled = %v, want %v", cfg.Workflows.Enabled, tc.wantWorkflows)
			}
		})
	}
}

// TestLoadJobImagePullSecretsStringList locks the config contract with the Helm
// template: job_image_pull_secrets is a plain string list of pull-secret NAMES
// (not the Kubernetes {name: ...} object shape). A non-empty list must decode.
func TestLoadJobImagePullSecretsStringList(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.app.yaml")
	content := []byte(`checks:
  enabled: true
  job_image: "ghcr.io/acme/runner:latest"
  job_image_pull_secrets:
    - "ghcr-pull"
    - "other-pull"
  timeout: "30m"
workflows:
  enabled: true
  job_image: "ghcr.io/acme/runner:latest"
  job_image_pull_secrets:
    - "ghcr-pull"
  default_timeout: "30m"
  max_parallel: 4
`)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Checks.JobImagePullSecrets) != 2 || cfg.Checks.JobImagePullSecrets[0] != "ghcr-pull" || cfg.Checks.JobImagePullSecrets[1] != "other-pull" {
		t.Fatalf("checks.job_image_pull_secrets = %v", cfg.Checks.JobImagePullSecrets)
	}
	if len(cfg.Workflows.JobImagePullSecrets) != 1 || cfg.Workflows.JobImagePullSecrets[0] != "ghcr-pull" {
		t.Fatalf("workflows.job_image_pull_secrets = %v", cfg.Workflows.JobImagePullSecrets)
	}
}

func TestFleetGraceDefault(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Fleet.EngineTerminationGrace != 420 {
		t.Fatalf("fleet.engine_termination_grace_seconds default = %d, want 420", cfg.Fleet.EngineTerminationGrace)
	}
}

func TestFleetGraceWarning(t *testing.T) {
	cases := []struct {
		name      string
		grace     int
		floor     string
		allowlist []string
		wantWarn  bool
	}{
		{name: "default 420 no warning", grace: 420, floor: "v0.19.0", wantWarn: false},
		{name: "above threshold no warning", grace: 500, floor: "v0.19.0", wantWarn: false},
		{name: "at threshold no warning", grace: 360, floor: "v0.19.0", wantWarn: false},
		{name: "below threshold warns with default floor", grace: 120, floor: "v0.19.0", wantWarn: true},
		{name: "below threshold warns with beta.33 floor", grace: 200, floor: "v1.0.0-beta.33", wantWarn: true},
		{name: "below threshold no warning when floor above beta.33 and allowlist pins old", grace: 120, floor: "v0.19.0", allowlist: []string{"v0.21.8"}, wantWarn: false},
		{name: "below threshold warns when allowlist includes beta.33+", grace: 120, floor: "v0.19.0", allowlist: []string{"v0.21.8", "v1.0.0-beta.33"}, wantWarn: true},
		{name: "zero grace no warning", grace: 0, floor: "v0.19.0", wantWarn: false},
		{name: "negative grace no warning", grace: -1, floor: "v0.19.0", wantWarn: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &domain.Config{
				Fleet: domain.FleetConfig{EngineTerminationGrace: tc.grace},
				Version: domain.VersionConfig{
					Floor:     tc.floor,
					Allowlist: tc.allowlist,
				},
			}
			warn := FleetGraceWarning(cfg)
			if tc.wantWarn && warn == "" {
				t.Fatal("expected warning, got empty")
			}
			if !tc.wantWarn && warn != "" {
				t.Fatalf("expected no warning, got %q", warn)
			}
		})
	}
}
