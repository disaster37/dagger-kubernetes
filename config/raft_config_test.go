package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// writeRaftConfig writes a minimal config file with the supplied raft.tls
// block and loads it through the real validation path.
func writeRaftConfig(t *testing.T, body string) (string, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.app.yaml")
	content := fmt.Sprintf("raft:\n  tls:\n%s", body)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	_, err := Load(path)
	return path, err
}

func TestRaftTLSDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("Load defaults: %v", err)
	}
	if got := cfg.Raft.TLS.PKIMode; got != "self-signed" {
		t.Fatalf("raft.tls.pki_mode default = %q, want self-signed", got)
	}
	if got := cfg.Raft.TLS.RotationPeriod; got != 24*time.Hour {
		t.Fatalf("raft.tls.rotation_period default = %v, want 24h", got)
	}
	if got := cfg.Raft.TLS.RotationCheckInterval; got != 30*time.Second {
		t.Fatalf("raft.tls.rotation_check_interval default = %v, want 30s", got)
	}
	if !cfg.Raft.TLS.KeyringRotationEnabled {
		t.Fatal("raft.tls.keyring_rotation_enabled default should be true")
	}
	if got := cfg.Raft.TLS.CAValidity; got != 262800*time.Hour {
		t.Fatalf("raft.tls.ca_validity default = %v, want 262800h", got)
	}
	if got := cfg.Raft.TerminationGracePeriod; got != 60*time.Second {
		t.Fatalf("raft.termination_grace_period default = %v, want 60s", got)
	}
}

func TestRaftTLSExplicitValues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.app.yaml")
	body := `raft:
  termination_grace_period: "45s"
  performance_multiplier: 3.5
  raft_log_cache_size: 256
  tls:
    pki_mode: "shared-ca"
    rotation_period: "12h"
    rotation_check_interval: "5s"
    keyring_rotation_enabled: false
    ca_validity: "100h"
    validity: "24h"
    reload_poll_interval: "2s"
    safety_margin: "48h"
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Raft.TLS.PKIMode != "shared-ca" {
		t.Fatalf("pki_mode = %q", cfg.Raft.TLS.PKIMode)
	}
	if cfg.Raft.TLS.RotationPeriod != 12*time.Hour {
		t.Fatalf("rotation_period = %v", cfg.Raft.TLS.RotationPeriod)
	}
	if cfg.Raft.TLS.RotationCheckInterval != 5*time.Second {
		t.Fatalf("rotation_check_interval = %v", cfg.Raft.TLS.RotationCheckInterval)
	}
	if cfg.Raft.TLS.KeyringRotationEnabled {
		t.Fatal("keyring_rotation_enabled should be false")
	}
	if cfg.Raft.TLS.CAValidity != 100*time.Hour {
		t.Fatalf("ca_validity = %v", cfg.Raft.TLS.CAValidity)
	}
	if cfg.Raft.TLS.Validity != 24*time.Hour {
		t.Fatalf("validity = %v", cfg.Raft.TLS.Validity)
	}
	if cfg.Raft.TLS.ReloadPollInterval != 2*time.Second {
		t.Fatalf("reload_poll_interval = %v", cfg.Raft.TLS.ReloadPollInterval)
	}
	if cfg.Raft.TLS.SafetyMargin != 48*time.Hour {
		t.Fatalf("safety_margin = %v", cfg.Raft.TLS.SafetyMargin)
	}
	if cfg.Raft.TerminationGracePeriod != 45*time.Second {
		t.Fatalf("termination_grace_period = %v", cfg.Raft.TerminationGracePeriod)
	}
	if cfg.Raft.PerformanceMultiplier != 3.5 {
		t.Fatalf("performance_multiplier = %v", cfg.Raft.PerformanceMultiplier)
	}
	if cfg.Raft.RaftLogCacheSize != 256 {
		t.Fatalf("raft_log_cache_size = %v", cfg.Raft.RaftLogCacheSize)
	}
}

func TestRaftTLSRejectsInvalidPKIMode(t *testing.T) {
	_, err := writeRaftConfig(t, "    pki_mode: \"bogus-mode\"\n")
	if err == nil {
		t.Fatal("invalid pki_mode must fail startup")
	}
	if !strings.Contains(err.Error(), "pki_mode") || !strings.Contains(err.Error(), "self-signed") {
		t.Fatalf("error = %v, want a pki_mode validation error", err)
	}
}

// writeRaftYAML writes a raw config file and loads it through the real
// validation path, so the returned error is exactly what the supervisor would
// report at startup.
func writeRaftYAML(t *testing.T, body string) (*domain.Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.app.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return Load(path)
}

// TestRaftTLSSelfSignedWithManualPEM proves a self-signed mode combined with
// manual PEM paths still loads: the automatic shared-ca -> self-signed migration
// is disabled for that combination by a supervisor warning, not by a startup
// error (external tooling owns the identity there, ADR-084).
func TestRaftTLSSelfSignedWithManualPEM(t *testing.T) {
	cfg, err := writeRaftYAML(t, `raft:
  tls:
    pki_mode: "self-signed"
    ca_cert: "/etc/tls/ca.crt"
    cert: "/etc/tls/tls.crt"
    key: "/etc/tls/tls.key"
`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Raft.TLS.PKIMode != "self-signed" {
		t.Fatalf("pki_mode = %q, want self-signed", cfg.Raft.TLS.PKIMode)
	}
	if cfg.Raft.TLS.CACertPath == "" || cfg.Raft.TLS.CertPath == "" || cfg.Raft.TLS.KeyPath == "" {
		t.Fatalf("manual PEM paths not loaded: %+v", cfg.Raft.TLS)
	}
}

func TestRaftAutopilotDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("Load defaults: %v", err)
	}
	if got := cfg.Raft.Autopilot.DesiredPeerReapAfter; got != 0 {
		t.Fatalf("raft.autopilot.desired_peer_reap_after default = %v, want 0 (derive 2x grace)", got)
	}
	if !cfg.Raft.Autopilot.CleanupDeadServers {
		t.Fatal("raft.autopilot.cleanup_dead_servers default should be true")
	}
	if got := cfg.Raft.Join.RetryInterval; got != 2*time.Second {
		t.Fatalf("raft.join.retry_interval default = %v, want 2s", got)
	}
}

func TestRaftAutopilotDesiredPeerReapAfter(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		want    time.Duration
		wantErr string
	}{
		{
			name: "explicit value above 2x grace is accepted",
			body: "raft:\n  termination_grace_period: \"60s\"\n  autopilot:\n    desired_peer_reap_after: \"120s\"\n",
			want: 120 * time.Second,
		},
		{
			name: "explicit value above 2x a custom grace is accepted",
			body: "raft:\n  termination_grace_period: \"15s\"\n  autopilot:\n    desired_peer_reap_after: \"45s\"\n",
			want: 45 * time.Second,
		},
		{
			name:    "value below 2x grace is rejected with the upstream message",
			body:    "raft:\n  termination_grace_period: \"60s\"\n  autopilot:\n    desired_peer_reap_after: \"30s\"\n",
			wantErr: "autopilot.desired_peer_reap_after 30s must be at least 2 * termination_grace_period (2m0s)",
		},
		{
			name:    "negative value is rejected",
			body:    "raft:\n  autopilot:\n    desired_peer_reap_after: \"-5s\"\n",
			wantErr: "autopilot.desired_peer_reap_after must be >= 0, got -5s",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := writeRaftYAML(t, tc.body)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("expected an error containing %q, got nil", tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := cfg.Raft.Autopilot.DesiredPeerReapAfter; got != tc.want {
				t.Fatalf("desired_peer_reap_after = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRaftTLSMandatoryForStatefulSet(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{
			name:    "plaintext StatefulSet deployment is rejected",
			body:    "raft:\n  statefulset_name: \"supervisor\"\n  replicas: 3\n",
			wantErr: true,
		},
		{
			name:    "plaintext multi-node deployment is rejected",
			body:    "raft:\n  replicas: 3\n  peers:\n    - id: \"a\"\n      address: \"a:8081\"\n",
			wantErr: true,
		},
		{
			// replicas stays at the default 1, so only the peer list makes
			// this multi-node: the static-peers path must not bypass the
			// TLS-mandatory rule (the store sets AllowInsecureMultiNode
			// whenever TLS is off, which would neutralize upstream's own
			// plaintext-multi-node refusal).
			name:    "plaintext multi-node via static peers is rejected",
			body:    "raft:\n  peers:\n    - id: \"a\"\n      address: \"a:8081\"\n    - id: \"b\"\n      address: \"b:8081\"\n",
			wantErr: true,
		},
		{
			name: "plaintext single-node dev deployment stays allowed",
			body: "raft:\n  replicas: 1\n",
		},
		{
			name: "plaintext single static peer stays allowed",
			body: "raft:\n  peers:\n    - id: \"a\"\n      address: \"a:8081\"\n",
		},
		{
			name: "TLS StatefulSet deployment is allowed",
			body: "raft:\n  statefulset_name: \"supervisor\"\n  replicas: 3\n  tls:\n    enabled: true\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := writeRaftYAML(t, tc.body)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected a plaintext-transport rejection")
				}
				if !strings.Contains(err.Error(), "raft.tls.enabled must be true for multi-node Raft deployments") {
					t.Fatalf("error = %v, want the TLS-mandatory message", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
		})
	}
}

func TestRaftHardeningDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("Load defaults: %v", err)
	}
	// 2.0 keeps failover detection near 2s (election 2s/heartbeat 2s/lease 1s)
	// instead of the 5s a WAN-tuned multiplier implies for in-cluster networking.
	if got := cfg.Raft.PerformanceMultiplier; got != 2.0 {
		t.Fatalf("raft.performance_multiplier default = %v, want 2.0", got)
	}
	if got := cfg.Raft.LivezWatchdogInterval; got != 10*time.Second {
		t.Fatalf("raft.livez_watchdog_interval default = %v, want 10s", got)
	}
	if got := cfg.Raft.LivezWatchdogThreshold; got != 5*time.Minute {
		t.Fatalf("raft.livez_watchdog_threshold default = %v, want 5m", got)
	}
	if cfg.Raft.AllowUnsafeReplicas {
		t.Fatal("raft.allow_unsafe_replicas default must be false")
	}
	want := domain.ForwardRetryConfig{
		Enabled:               true,
		MaxAttempts:           3,
		PerAttemptTimeout:     2 * time.Second,
		TotalBudget:           5 * time.Second,
		RetryAfterSeconds:     1,
		ResponseHeaderTimeout: 15 * time.Minute,
	}
	if got := cfg.Server.ForwardRetry; got != want {
		t.Fatalf("server.forward_retry default = %+v, want %+v", got, want)
	}
	if got := cfg.Fleet.EngineWaitReadyTimeout; got != 10*time.Minute {
		t.Fatalf("fleet.engine_wait_ready_timeout default = %v, want 10m", got)
	}
}

func TestValidateRaftHardening(t *testing.T) {
	base := func() *domain.Config {
		return &domain.Config{
			Server: domain.ServerConfig{
				PublicURL: "https://supv.example.com",
				ForwardRetry: domain.ForwardRetryConfig{
					Enabled:               true,
					MaxAttempts:           3,
					PerAttemptTimeout:     2 * time.Second,
					TotalBudget:           5 * time.Second,
					RetryAfterSeconds:     1,
					ResponseHeaderTimeout: 15 * time.Minute,
				},
			},
			Fleet: domain.FleetConfig{EngineWaitReadyTimeout: 10 * time.Minute},
			Raft: domain.RaftConfig{
				PerformanceMultiplier:  2.0,
				LivezWatchdogInterval:  10 * time.Second,
				LivezWatchdogThreshold: 5 * time.Minute,
			},
		}
	}

	tests := []struct {
		name    string
		mut     func(*domain.Config)
		wantErr bool
	}{
		{name: "defaults are valid"},
		{
			name:    "zero multiplier rejected",
			mut:     func(c *domain.Config) { c.Raft.PerformanceMultiplier = 0 },
			wantErr: true,
		},
		{
			name:    "negative multiplier rejected",
			mut:     func(c *domain.Config) { c.Raft.PerformanceMultiplier = -1.5 },
			wantErr: true,
		},
		{
			name:    "multiplier above 10 rejected",
			mut:     func(c *domain.Config) { c.Raft.PerformanceMultiplier = 11 },
			wantErr: true,
		},
		{
			name: "multiplier at the upper bound accepted",
			mut:  func(c *domain.Config) { c.Raft.PerformanceMultiplier = 10 },
		},
		{
			name:    "watchdog interval must be positive",
			mut:     func(c *domain.Config) { c.Raft.LivezWatchdogInterval = 0 },
			wantErr: true,
		},
		{
			name:    "negative watchdog threshold rejected",
			mut:     func(c *domain.Config) { c.Raft.LivezWatchdogThreshold = -time.Second },
			wantErr: true,
		},
		{
			name:    "watchdog threshold below three intervals rejected",
			mut:     func(c *domain.Config) { c.Raft.LivezWatchdogThreshold = 20 * time.Second },
			wantErr: true,
		},
		{
			name: "watchdog threshold at three intervals accepted",
			mut:  func(c *domain.Config) { c.Raft.LivezWatchdogThreshold = 30 * time.Second },
		},
		{
			name: "zero watchdog threshold disables the check",
			mut:  func(c *domain.Config) { c.Raft.LivezWatchdogThreshold = 0 },
		},
		{
			name: "forward retry disabled skips the retry bounds",
			mut: func(c *domain.Config) {
				c.Server.ForwardRetry = domain.ForwardRetryConfig{
					Enabled: false, MaxAttempts: 0, PerAttemptTimeout: 0,
					TotalBudget: 0, RetryAfterSeconds: -1, ResponseHeaderTimeout: 15 * time.Minute,
				}
			},
		},
		{
			name: "forward retry disabled still validates response_header_timeout",
			mut: func(c *domain.Config) {
				c.Server.ForwardRetry = domain.ForwardRetryConfig{Enabled: false}
			},
			wantErr: true,
		},
		{
			name: "forward retry defaults are valid",
			mut: func(c *domain.Config) {
				c.Server.ForwardRetry = domain.ForwardRetryConfig{
					Enabled: true, MaxAttempts: 3, PerAttemptTimeout: 2 * time.Second,
					TotalBudget: 5 * time.Second, RetryAfterSeconds: 1,
					ResponseHeaderTimeout: 15 * time.Minute,
				}
			},
		},
		{
			name: "forward retry needs at least one attempt",
			mut: func(c *domain.Config) {
				c.Server.ForwardRetry = domain.ForwardRetryConfig{Enabled: true, MaxAttempts: 0, PerAttemptTimeout: time.Second, TotalBudget: time.Second, ResponseHeaderTimeout: 15 * time.Minute}
			},
			wantErr: true,
		},
		{
			name: "forward retry per-attempt timeout must be positive",
			mut: func(c *domain.Config) {
				c.Server.ForwardRetry = domain.ForwardRetryConfig{Enabled: true, MaxAttempts: 3, TotalBudget: time.Second, ResponseHeaderTimeout: 15 * time.Minute}
			},
			wantErr: true,
		},
		{
			name: "forward retry budget must stay below the client timeout",
			mut: func(c *domain.Config) {
				c.Server.ForwardRetry = domain.ForwardRetryConfig{Enabled: true, MaxAttempts: 3, PerAttemptTimeout: time.Second, TotalBudget: time.Minute, ResponseHeaderTimeout: 15 * time.Minute}
			},
			wantErr: true,
		},
		{
			name: "forward retry retry-after must be bounded",
			mut: func(c *domain.Config) {
				c.Server.ForwardRetry = domain.ForwardRetryConfig{Enabled: true, MaxAttempts: 3, PerAttemptTimeout: time.Second, TotalBudget: time.Second, RetryAfterSeconds: 61, ResponseHeaderTimeout: 15 * time.Minute}
			},
			wantErr: true,
		},
		{
			name: "forward retry negative retry-after rejected",
			mut: func(c *domain.Config) {
				c.Server.ForwardRetry = domain.ForwardRetryConfig{Enabled: true, MaxAttempts: 3, PerAttemptTimeout: time.Second, TotalBudget: time.Second, RetryAfterSeconds: -1, ResponseHeaderTimeout: 15 * time.Minute}
			},
			wantErr: true,
		},
		{
			name:    "forward retry zero response_header_timeout rejected",
			mut:     func(c *domain.Config) { c.Server.ForwardRetry.ResponseHeaderTimeout = 0 },
			wantErr: true,
		},
		{
			name:    "forward retry negative response_header_timeout rejected",
			mut:     func(c *domain.Config) { c.Server.ForwardRetry.ResponseHeaderTimeout = -time.Second },
			wantErr: true,
		},
		{
			name:    "forward retry response_header_timeout above one hour rejected",
			mut:     func(c *domain.Config) { c.Server.ForwardRetry.ResponseHeaderTimeout = 61 * time.Minute },
			wantErr: true,
		},
		{
			name:    "forward retry response_header_timeout below engine wait budget rejected",
			mut:     func(c *domain.Config) { c.Server.ForwardRetry.ResponseHeaderTimeout = 5 * time.Minute },
			wantErr: true,
		},
		{
			name: "forward retry response_header_timeout equal to engine wait budget accepted",
			mut:  func(c *domain.Config) { c.Server.ForwardRetry.ResponseHeaderTimeout = 10 * time.Minute },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			if tc.mut != nil {
				tc.mut(cfg)
			}
			var errs []error
			if err := validateRaftPerformanceMultiplier(cfg); err != nil {
				errs = append(errs, err)
			}
			if err := validateRaftWatchdog(cfg); err != nil {
				errs = append(errs, err)
			}
			if err := validateForwardRetry(cfg); err != nil {
				errs = append(errs, err)
			}
			if (len(errs) > 0) != tc.wantErr {
				t.Fatalf("validation errors = %v, wantErr %v", errs, tc.wantErr)
			}
		})
	}
}

func TestValidateFleetEngineWaitReadyTimeout(t *testing.T) {
	tests := []struct {
		name    string
		value   time.Duration
		wantErr bool
	}{
		{name: "default 10m accepted", value: 10 * time.Minute},
		{name: "one hour accepted", value: time.Hour},
		{name: "zero rejected", value: 0, wantErr: true},
		{name: "negative rejected", value: -time.Minute, wantErr: true},
		{name: "above one hour rejected", value: 61 * time.Minute, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &domain.Config{Fleet: domain.FleetConfig{EngineWaitReadyTimeout: tc.value}}
			err := validateFleetConfig(cfg)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateFleetConfig error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
