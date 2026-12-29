package observ

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/sirupsen/logrus"
)

func TestNewLoggerLevels(t *testing.T) {
	tests := []struct {
		in   string
		want logrus.Level
	}{
		{"debug", logrus.DebugLevel},
		{"info", logrus.InfoLevel},
		{"warn", logrus.WarnLevel},
		{"error", logrus.ErrorLevel},
	}

	for _, tt := range tests {
		l := NewLogger(tt.in, "json")
		if l == nil {
			t.Fatalf("NewLogger(%q) returned nil", tt.in)
		}
		if l.GetLevel() != tt.want {
			t.Fatalf("NewLogger(%q) level = %v, want %v", tt.in, l.GetLevel(), tt.want)
		}
	}
}

func TestNewLoggerInvalidLevelFallback(t *testing.T) {
	l := NewLogger("bogus-level", "json")
	if l.GetLevel() != logrus.InfoLevel {
		t.Fatalf("expected fallback to InfoLevel, got %v", l.GetLevel())
	}
}

func TestNewLoggerFormat(t *testing.T) {
	tests := []struct {
		format   string
		wantText bool
	}{
		{"text", true},
		{"TEXT", true},
		{"json", false},
		{"", false},
		{"bogus", false},
	}

	for _, tt := range tests {
		l := NewLogger("info", tt.format)
		if _, isText := l.Formatter.(*logrus.TextFormatter); isText != tt.wantText {
			t.Errorf("format %q: formatter = %T, wantText = %v", tt.format, l.Formatter, tt.wantText)
		}
		// Level fallback behavior is independent of format.
		if l.GetLevel() != logrus.InfoLevel {
			t.Errorf("format %q: expected InfoLevel, got %v", tt.format, l.GetLevel())
		}
	}
}

func TestNewTestLogger(t *testing.T) {
	l := NewTestLogger()
	if l == nil {
		t.Fatal("nil test logger")
	}
	if l.GetLevel() != logrus.DebugLevel {
		t.Fatalf("expected DebugLevel, got %v", l.GetLevel())
	}
	// Should not panic when logging.
	l.Info("discarded")
}

func TestNewMetricsRegisters(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)
	if m == nil {
		t.Fatal("nil metrics")
	}

	m.EngineAcquireTotal.WithLabelValues("", "v0.21.4", "request").Inc()
	m.EngineAcquireDuration.WithLabelValues("", "v0.21.4").Observe(0.1)
	m.LeaderForwardTotal.WithLabelValues("POST", "success").Inc()
	m.ActiveLeases.Inc()
	m.ActiveReplicas.WithLabelValues("", "v0.21.4").Set(1)
	m.OTelIngestTotal.WithLabelValues("traces", "success").Inc()
	m.PipelineDisconnectFailedTotal.WithLabelValues("tunnel_close").Inc()
	m.PipelineDisconnectFailedTotal.WithLabelValues("stale_sweep").Inc()
	m.CLICacheTotal.WithLabelValues("hit").Inc()
	m.CLIUpstreamFetchTotal.WithLabelValues("success").Inc()
	m.GitHubTokenRefreshTotal.WithLabelValues("user", "success").Inc()
	m.GitHubTokenRefreshTotal.WithLabelValues("org_account", "bad_refresh_token").Inc()
	m.DataHandshakeFailuresTotal.WithLabelValues("client_rejected_server_certificate").Inc()
	m.SecurityIPBansTotal.WithLabelValues("login").Inc()
	m.SecurityRejectionsTotal.WithLabelValues("ip_banned").Inc()

	fam, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	if len(fam) == 0 {
		t.Fatal("no metric families gathered")
	}

	found := false
	for _, f := range fam {
		if f.GetName() == "dagger_kubernetes_pipeline_disconnect_failed_total" {
			found = true
			if len(f.GetMetric()) != 2 {
				t.Fatalf("pipeline disconnect metric has %d series, want 2", len(f.GetMetric()))
			}
		}
	}
	if !found {
		t.Fatal("pipeline_disconnect_failed_total metric not registered")
	}

	found = false
	for _, f := range fam {
		if f.GetName() == "dagger_kubernetes_leader_forward_total" {
			found = true
			if len(f.GetMetric()) != 1 {
				t.Fatalf("leader forward metric has %d series, want 1", len(f.GetMetric()))
			}
		}
	}
	if !found {
		t.Fatal("leader_forward_total metric not registered")
	}

	found = false
	for _, f := range fam {
		if f.GetName() == "dagger_kubernetes_cli_cache_total" {
			found = true
		}
	}
	if !found {
		t.Fatal("cli_cache_total metric not registered")
	}

	for _, name := range []string{
		"dagger_kubernetes_security_ip_bans_total",
		"dagger_kubernetes_security_rejections_total",
		"dagger_kubernetes_github_token_refresh_total",
	} {
		found = false
		for _, f := range fam {
			if f.GetName() == name {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s metric not registered", name)
		}
	}
}

// TestControlConnectionsInUsePerListener pins the SEC-004 in-use gauge: it is
// registered, carries the listener label, and reports the public and internal
// control listeners independently.
func TestControlConnectionsInUsePerListener(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)

	m.ControlConnectionsInUse.WithLabelValues("public").Set(2)
	m.ControlConnectionsInUse.WithLabelValues("internal").Set(1)

	fam, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	var found bool
	for _, f := range fam {
		if f.GetName() != "dagger_kubernetes_control_connections_in_use" {
			continue
		}
		found = true
		got := map[string]float64{}
		for _, metric := range f.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "listener" {
					got[label.GetValue()] = metric.GetGauge().GetValue()
				}
			}
		}
		if got["public"] != 2 {
			t.Fatalf("public in-use gauge = %v, want 2", got["public"])
		}
		if got["internal"] != 1 {
			t.Fatalf("internal in-use gauge = %v, want 1", got["internal"])
		}
	}
	if !found {
		t.Fatal("dagger_kubernetes_control_connections_in_use metric not registered")
	}
}

func TestNewMetricsNilRegistry(t *testing.T) {
	m := NewMetrics(nil)
	// Counters must still be usable without registration (no panic).
	m.EngineAcquireTotal.WithLabelValues("", "v0.21.4", "request").Inc()
	m.ActiveLeases.Inc()
	m.DataHandshakeFailuresTotal.WithLabelValues("handshake_error").Inc()
}
