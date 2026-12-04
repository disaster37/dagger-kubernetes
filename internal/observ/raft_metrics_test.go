package observ

import (
	"testing"

	raftobserv "github.com/disaster37/go-raft/observ"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestRaftMetricsBridgeImplementsCollectorInterfaces(t *testing.T) {
	// NewRaftMetricsBridge returns a raftobserv.MetricsCollector; only the
	// optional extended surface needs a runtime check.
	bridge := NewRaftMetricsBridge(NewMetrics(nil))
	if _, ok := bridge.(raftobserv.ExtendedMetricsCollector); !ok {
		t.Fatal("bridge does not implement raftobserv.ExtendedMetricsCollector")
	}
}

func TestRaftMetricsBridgeSetsRotationGateBlockers(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)
	bridge := NewRaftMetricsBridge(m)

	extended, ok := bridge.(raftobserv.ExtendedMetricsCollector)
	if !ok {
		t.Fatal("bridge does not implement raftobserv.ExtendedMetricsCollector")
	}
	extended.SetRotationGateBlockers(3)
	if got := testutil.ToFloat64(m.RaftRotationGateBlockers); got != 3 {
		t.Fatalf("RaftRotationGateBlockers = %v, want 3", got)
	}
	extended.SetRotationGateBlockers(0)
	if got := testutil.ToFloat64(m.RaftRotationGateBlockers); got != 0 {
		t.Fatalf("RaftRotationGateBlockers = %v, want 0", got)
	}
}

func TestRaftMetricsBridgeNilMetricsNoop(t *testing.T) {
	bridge := NewRaftMetricsBridge(nil)
	extended, ok := bridge.(raftobserv.ExtendedMetricsCollector)
	if !ok {
		t.Fatal("bridge does not implement raftobserv.ExtendedMetricsCollector")
	}
	// Must not panic.
	extended.SetRotationGateBlockers(2)
	extended.SetDrainMode("restart", 0.5)
}
