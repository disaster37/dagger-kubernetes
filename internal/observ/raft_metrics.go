package observ

import (
	raftobserv "github.com/disaster37/go-raft/observ"
)

// raftMetricsBridge projects the go-raft lifecycle metrics that cannot be
// observed by polling the diagnostics snapshot into the downstream Prometheus
// metrics. It embeds the upstream no-op collector so every other signal stays
// with the downstream diagnostics poller and is never double counted.
type raftMetricsBridge struct {
	raftobserv.NoopMetrics
	metrics *Metrics
}

// NewRaftMetricsBridge returns the MetricsCollector handed to the go-raft node.
// The node type-asserts ExtendedMetricsCollector and pushes the rotation gate
// blocker count into dagger_kubernetes_raft_rotation_gate_blockers; without
// this bridge that gauge could never move and would silently read zero.
func NewRaftMetricsBridge(m *Metrics) raftobserv.MetricsCollector {
	return &raftMetricsBridge{metrics: m}
}

// SetRotationGateBlockers projects the number of servers currently holding a
// keyring rotation transition back (plan Task 6: rotation gate blockers).
func (b *raftMetricsBridge) SetRotationGateBlockers(count int) {
	if b.metrics == nil {
		return
	}
	b.metrics.RaftRotationGateBlockers.Set(float64(count))
}
