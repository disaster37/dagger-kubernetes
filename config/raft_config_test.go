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

func TestForwardRetryAndEngineWaitDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "config.app.yaml"))
	if err != nil {
		t.Fatalf("Load defaults: %v", err)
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

func TestValidateForwardRetryConfig(t *testing.T) {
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
		}
	}
	tests := []struct {
		name    string
		mut     func(*domain.Config)
		wantErr bool
	}{
		{name: "defaults are valid"},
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
			if err := validateForwardRetry(cfg); (err != nil) != tc.wantErr {
				t.Fatalf("validateForwardRetry error = %v, wantErr %v", err, tc.wantErr)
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
