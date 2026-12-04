package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
