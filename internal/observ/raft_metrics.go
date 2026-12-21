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
// The node type-asserts ExtendedMetricsCollector,
// DesiredReaperMetricsCollector, and RemovalCatchUpMetricsCollector; without
// this bridge those gauges/counters could never move and would silently read
// zero.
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

// SetCommittedConfigurationAvailable projects whether the committed membership
// could be proven from retained logs.
func (b *raftMetricsBridge) SetCommittedConfigurationAvailable(available bool) {
	if b.metrics == nil {
		return
	}
	value := 0.0
	if available {
		value = 1
	}
	b.metrics.RaftCommittedConfigurationAvailable.Set(value)
}

// IncCommittedConfigurationScanErrors counts failed committed-membership scans.
func (b *raftMetricsBridge) IncCommittedConfigurationScanErrors() {
	if b.metrics == nil {
		return
	}
	b.metrics.RaftCommittedConfigurationScanErrors.Inc()
}

// SetDesiredReaperThresholdSeconds projects the effective no-contact age before
// a non-desired server may be reaped.
func (b *raftMetricsBridge) SetDesiredReaperThresholdSeconds(seconds float64) {
	if b.metrics == nil {
		return
	}
	b.metrics.RaftDesiredReaperThresholdSeconds.Set(seconds)
}

// IncDesiredReaperSkipped counts reaping passes that declined to act, by reason
// (not leader, no healthy survivor, committed view unavailable, ...).
func (b *raftMetricsBridge) IncDesiredReaperSkipped(reason string) {
	if b.metrics == nil {
		return
	}
	b.metrics.RaftDesiredReaperSkipped.WithLabelValues(reason).Inc()
}

// IncDesiredReaperRemovals counts servers reaped as absent from the desired set.
func (b *raftMetricsBridge) IncDesiredReaperRemovals() {
	if b.metrics == nil {
		return
	}
	b.metrics.RaftDesiredReaperRemovals.Inc()
}

// IncRemovalCatchUpSent counts final commit notifications to a removal target.
func (b *raftMetricsBridge) IncRemovalCatchUpSent() {
	if b.metrics == nil {
		return
	}
	b.metrics.RaftRemovalCatchupSent.Inc()
}

// IncRemovalTargetNotCaughtUp counts removals whose live target could not be
// caught up (treated as the dead-node case by the drain).
func (b *raftMetricsBridge) IncRemovalTargetNotCaughtUp() {
	if b.metrics == nil {
		return
	}
	b.metrics.RaftRemovalTargetNotCaughtUp.Inc()
}
