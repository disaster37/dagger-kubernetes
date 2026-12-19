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

// raftLifecycleBridge exposes every optional surface the node type-asserts so
// the assertions below stay readable.
type raftLifecycleBridge interface {
	raftobserv.DesiredReaperMetricsCollector
	raftobserv.RemovalCatchUpMetricsCollector
}

func TestRaftMetricsBridgeImplementsLifecycleCollectors(t *testing.T) {
	bridge := NewRaftMetricsBridge(NewMetrics(nil))
	if _, ok := bridge.(raftLifecycleBridge); !ok {
		t.Fatal("bridge does not implement the desired-reaper and removal-catch-up collectors")
	}
	if _, ok := NewRaftMetricsBridge(nil).(raftLifecycleBridge); !ok {
		t.Fatal("nil-metrics bridge does not implement the lifecycle collectors")
	}
}

func TestRaftMetricsBridgeProjectsLifecycleSignals(t *testing.T) {
	tests := []struct {
		name  string
		apply func(raftLifecycleBridge)
		got   func(*Metrics) float64
		want  float64
	}{
		{
			name:  "committed configuration available",
			apply: func(b raftLifecycleBridge) { b.SetCommittedConfigurationAvailable(true) },
			got:   func(m *Metrics) float64 { return testutil.ToFloat64(m.RaftCommittedConfigurationAvailable) },
			want:  1,
		},
		{
			name:  "committed configuration unavailable",
			apply: func(b raftLifecycleBridge) { b.SetCommittedConfigurationAvailable(false) },
			got:   func(m *Metrics) float64 { return testutil.ToFloat64(m.RaftCommittedConfigurationAvailable) },
			want:  0,
		},
		{
			name:  "committed configuration scan errors",
			apply: func(b raftLifecycleBridge) { b.IncCommittedConfigurationScanErrors() },
			got:   func(m *Metrics) float64 { return testutil.ToFloat64(m.RaftCommittedConfigurationScanErrors) },
			want:  1,
		},
		{
			name:  "desired reaper threshold",
			apply: func(b raftLifecycleBridge) { b.SetDesiredReaperThresholdSeconds(120) },
			got:   func(m *Metrics) float64 { return testutil.ToFloat64(m.RaftDesiredReaperThresholdSeconds) },
			want:  120,
		},
		{
			name:  "desired reaper skipped by reason",
			apply: func(b raftLifecycleBridge) { b.IncDesiredReaperSkipped("not-leader") },
			got: func(m *Metrics) float64 {
				return testutil.ToFloat64(m.RaftDesiredReaperSkipped.WithLabelValues("not-leader"))
			},
			want: 1,
		},
		{
			name:  "desired reaper removals",
			apply: func(b raftLifecycleBridge) { b.IncDesiredReaperRemovals() },
			got:   func(m *Metrics) float64 { return testutil.ToFloat64(m.RaftDesiredReaperRemovals) },
			want:  1,
		},
		{
			name:  "removal catch-up sent",
			apply: func(b raftLifecycleBridge) { b.IncRemovalCatchUpSent() },
			got:   func(m *Metrics) float64 { return testutil.ToFloat64(m.RaftRemovalCatchupSent) },
			want:  1,
		},
		{
			name:  "removal target not caught up",
			apply: func(b raftLifecycleBridge) { b.IncRemovalTargetNotCaughtUp() },
			got:   func(m *Metrics) float64 { return testutil.ToFloat64(m.RaftRemovalTargetNotCaughtUp) },
			want:  1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := NewMetrics(prometheus.NewRegistry())
			bridge, ok := NewRaftMetricsBridge(m).(raftLifecycleBridge)
			if !ok {
				t.Fatal("bridge does not implement the lifecycle collectors")
			}
			tc.apply(bridge)
			if got := tc.got(m); got != tc.want {
				t.Fatalf("metric = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRaftMetricsBridgeLifecycleNilMetricsNoop(t *testing.T) {
	bridge, ok := NewRaftMetricsBridge(nil).(raftLifecycleBridge)
	if !ok {
		t.Fatal("bridge does not implement the lifecycle collectors")
	}
	// Must not panic without a Metrics instance.
	bridge.SetCommittedConfigurationAvailable(true)
	bridge.IncCommittedConfigurationScanErrors()
	bridge.SetDesiredReaperThresholdSeconds(60)
	bridge.IncDesiredReaperSkipped("no-healthy-survivor")
	bridge.IncDesiredReaperRemovals()
	bridge.IncRemovalCatchUpSent()
	bridge.IncRemovalTargetNotCaughtUp()
}
