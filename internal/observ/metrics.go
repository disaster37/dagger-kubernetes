package observ

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Metrics holds all Prometheus collectors used by the supervisor. It is
// constructed once via NewMetrics and injected into the components that
// observe metrics (Server, Manager), avoiding package-level global state.
type Metrics struct {
	EngineAcquireTotal    *prometheus.CounterVec
	EngineAcquireDuration *prometheus.HistogramVec
	ActiveLeases          prometheus.Gauge
	ActiveReplicas        *prometheus.GaugeVec
	OTelIngestTotal       *prometheus.CounterVec
	HistoryPurgeTotal     prometheus.Counter
	HistoryGCRunTotal     *prometheus.CounterVec
	// Image-cache TTL GC (issue #84, ADR-079): run outcomes by status and
	// mirror, pruned manifest counts per mirror, and the current prune
	// candidate count per mirror from the last run.
	ImageCacheGCRunTotal          *prometheus.CounterVec
	ImageCacheGCPrunedTotal       *prometheus.CounterVec
	ImageCacheGCCandidates        *prometheus.GaugeVec
	PipelineDisconnectFailedTotal *prometheus.CounterVec
	CLICacheTotal                 *prometheus.CounterVec
	CLIUpstreamFetchTotal         *prometheus.CounterVec
	DataHandshakeFailuresTotal    *prometheus.CounterVec
	SecurityIPBansTotal           *prometheus.CounterVec
	SecurityRejectionsTotal       *prometheus.CounterVec
	RemoteCacheLookupHits         *prometheus.CounterVec
	RemoteCacheLookupMisses       *prometheus.CounterVec
	RemoteCacheExportedBundles    *prometheus.CounterVec
	RemoteCacheStoredBytes        *prometheus.GaugeVec
	LeaderForwardTotal            *prometheus.CounterVec
	OrgQuotaUsage                 *prometheus.GaugeVec
	OrgQuotaLimit                 *prometheus.GaugeVec
	OrgQuotaSoftExceededTotal     *prometheus.CounterVec
	OrgQuotaHardRejectedTotal     *prometheus.CounterVec
	WebhookSignatureInvalid       *prometheus.CounterVec
	GitHubTokenRefreshTotal       *prometheus.CounterVec
	// ControlConnectionsDroppedTotal counts accepted control-plane
	// connections closed by the accept-loop guard because the in-flight
	// connection cap (server.max_control_conns) was reached (SEC-004). It is a
	// single counter shared by both control listeners.
	ControlConnectionsDroppedTotal prometheus.Counter
	// ControlConnectionsInUse is the per-listener gauge of control-plane
	// connections currently holding a connection slot (SEC-004). The listener
	// label distinguishes the public control listener from the internal-only
	// one; each holds an independent semaphore.
	ControlConnectionsInUse *prometheus.GaugeVec

	// Trace log search cost: how long a /search scan took and how many raw log
	// entries it examined, labelled by the scan verdict (complete, page_full,
	// scan_budget, timeout, upstream, error).
	LogSearchDuration *prometheus.HistogramVec
	LogSearchScanned  *prometheus.HistogramVec

	// Raft lifecycle health (Task 6): leader/readiness, desired/current
	// voter mismatch, drain timeouts, keyring/Secret publication failures,
	// repeated bootstrap attempts, and cluster-ID changes.
	RaftLeaderPresent                  prometheus.Gauge
	RaftNoLeaderSeconds                prometheus.Gauge
	RaftReadiness                      prometheus.Gauge
	RaftDesiredCurrentMismatch         prometheus.Gauge
	RaftDrainTimeoutsTotal             prometheus.Counter
	RaftLeadershipTransferFailures     prometheus.Counter
	RaftKeyringInstallFailuresTotal    prometheus.Counter
	RaftSecretPublicationFailuresTotal prometheus.Counter
	RaftBootstrapAttemptsTotal         prometheus.Counter
	RaftCleanRejoinsTotal              prometheus.Counter
	RaftClusterIDChangesTotal          prometheus.Counter
	RaftRotationGateBlockers           prometheus.Gauge

	// Committed-membership and desired-aware reaping (go-raft v1.1.2).
	RaftCommittedConfigurationAvailable  prometheus.Gauge
	RaftCommittedConfigurationScanErrors prometheus.Counter
	RaftDesiredReaperThresholdSeconds    prometheus.Gauge
	RaftDesiredReaperSkipped             *prometheus.CounterVec
	RaftDesiredReaperRemovals            prometheus.Counter
	RaftRemovalCatchupSent               prometheus.Counter
	RaftRemovalTargetNotCaughtUp         prometheus.Counter
}

// DeleteOrgSeries removes every Prometheus series labelled with org (and the
// remote-cache namespace series) when an organization is deleted.
func (m *Metrics) DeleteOrgSeries(orgID string) {
	if m == nil || orgID == "" {
		return
	}
	org := prometheus.Labels{"org": orgID}
	m.EngineAcquireTotal.DeletePartialMatch(org)
	m.EngineAcquireDuration.DeletePartialMatch(org)
	m.ActiveReplicas.DeletePartialMatch(org)
	m.OrgQuotaUsage.DeletePartialMatch(org)
	m.OrgQuotaLimit.DeletePartialMatch(org)
	m.OrgQuotaSoftExceededTotal.DeletePartialMatch(org)
	m.OrgQuotaHardRejectedTotal.DeletePartialMatch(org)
	ns := prometheus.Labels{"namespace": orgID}
	m.RemoteCacheLookupHits.DeletePartialMatch(ns)
	m.RemoteCacheLookupMisses.DeletePartialMatch(ns)
	m.RemoteCacheExportedBundles.DeletePartialMatch(ns)
	m.RemoteCacheStoredBytes.DeletePartialMatch(ns)
}

// ObserveLogSearch records one trace log search: its wall-clock duration and the
// number of raw log entries it examined, both labelled with the scan outcome.
// A nil Metrics is a no-op.
func (m *Metrics) ObserveLogSearch(outcome string, duration time.Duration, scanned int) {
	if m == nil {
		return
	}
	m.LogSearchDuration.WithLabelValues(outcome).Observe(duration.Seconds())
	m.LogSearchScanned.WithLabelValues(outcome).Observe(float64(scanned))
}

// NewMetrics builds the Metrics collectors and registers them on reg when
// reg is non-nil. Pass prometheus.DefaultRegisterer in production; pass nil
// (or a fresh registry) in tests to avoid double-registration panics.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		EngineAcquireTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dagger_kubernetes_engine_acquire_total",
			Help: "Total number of engine acquire requests",
		}, []string{"org", "version", "status"}),

		EngineAcquireDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "dagger_kubernetes_engine_acquire_duration_seconds",
			Help:    "Duration of engine acquire requests",
			Buckets: prometheus.DefBuckets,
		}, []string{"org", "version"}),

		LeaderForwardTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dagger_kubernetes_leader_forward_total",
			Help: "Total follower-to-leader forward outcomes by method and outcome",
		}, []string{"method", "outcome"}),

		ActiveLeases: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dagger_kubernetes_active_leases",
			Help: "Number of active session leases",
		}),

		ActiveReplicas: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "dagger_kubernetes_active_replicas",
			Help: "Number of active engine replicas per version",
		}, []string{"org", "version"}),

		OTelIngestTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dagger_kubernetes_otel_ingest_total",
			Help: "Total OTLP ingest requests",
		}, []string{"signal", "status"}),

		HistoryPurgeTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dagger_kubernetes_history_purge_total",
			Help: "Total number of traces purged from history (manual + GC)",
		}),

		HistoryGCRunTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dagger_kubernetes_history_gc_run_total",
			Help: "Total number of history GC sweeper runs",
		}, []string{"status"}),

		ImageCacheGCRunTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dagger_kubernetes_image_cache_gc_run_total",
			Help: "Total number of image-cache GC sweeper runs by status and mirror",
		}, []string{"status", "mirror"}),

		ImageCacheGCPrunedTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dagger_kubernetes_image_cache_gc_pruned_total",
			Help: "Total number of image-cache manifests pruned by the TTL GC, by mirror",
		}, []string{"mirror"}),

		ImageCacheGCCandidates: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "dagger_kubernetes_image_cache_gc_candidates",
			Help: "Current number of image-cache prune candidates from the last GC run, by mirror",
		}, []string{"mirror"}),

		PipelineDisconnectFailedTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dagger_kubernetes_pipeline_disconnect_failed_total",
			Help: "Total number of pipelines marked failed by disconnect detection",
		}, []string{"source"}),

		CLICacheTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dagger_kubernetes_cli_cache_total",
			Help: "Total number of Dagger CLI tarball cache resolutions by result",
		}, []string{"result"}),

		CLIUpstreamFetchTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dagger_kubernetes_cli_upstream_fetch_total",
			Help: "Total number of Dagger CLI upstream fetches by status",
		}, []string{"status"}),

		DataHandshakeFailuresTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dagger_kubernetes_data_handshake_failures_total",
			Help: "Total number of failed data-plane TLS handshakes by reason (e.g. client_rejected_server_certificate)",
		}, []string{"reason"}),

		SecurityIPBansTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dagger_kubernetes_security_ip_bans_total",
			Help: "Total number of client IP bans issued by the security guard, by source",
		}, []string{"source"}),

		SecurityRejectionsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dagger_kubernetes_security_rejections_total",
			Help: "Total number of requests rejected by the security guard, by reason",
		}, []string{"reason"}),

		RemoteCacheLookupHits: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dagger_kubernetes_remote_cache_lookup_hits_total",
			Help: "Total remote-cache lookup hits",
		}, []string{"namespace"}),
		RemoteCacheLookupMisses: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dagger_kubernetes_remote_cache_lookup_misses_total",
			Help: "Total remote-cache lookup misses",
		}, []string{"namespace"}),
		RemoteCacheExportedBundles: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dagger_kubernetes_remote_cache_exported_bundles_total",
			Help: "Total remote-cache bundles exported",
		}, []string{"namespace"}),
		RemoteCacheStoredBytes: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "dagger_kubernetes_remote_cache_stored_bytes",
			Help: "Total bytes stored in the remote cache index",
		}, []string{"namespace"}),
		OrgQuotaUsage: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "dagger_kubernetes_org_quota_usage",
			Help: "Current organization quota usage by resource",
		}, []string{"org", "resource"}),
		OrgQuotaLimit: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "dagger_kubernetes_org_quota_limit",
			Help: "Configured organization quota limits by resource and tier",
		}, []string{"org", "resource", "tier"}),
		OrgQuotaSoftExceededTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dagger_kubernetes_org_quota_soft_exceeded_total",
			Help: "Total admissions that exceeded an organization soft quota",
		}, []string{"org", "resource"}),
		OrgQuotaHardRejectedTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dagger_kubernetes_org_quota_hard_rejected_total",
			Help: "Total admissions rejected by an organization hard quota",
		}, []string{"org", "resource"}),
		WebhookSignatureInvalid: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dagger_kubernetes_webhook_signature_invalid_total",
			Help: "Total webhook requests rejected for an invalid signature, by provider",
		}, []string{"provider"}),
		GitHubTokenRefreshTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dagger_kubernetes_github_token_refresh_total",
			Help: "Total GitHub OAuth token refresh attempts by scope and result",
		}, []string{"scope", "result"}),

		LogSearchDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "dagger_kubernetes_log_search_duration_seconds",
			Help:    "Duration of trace log search scans by outcome",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 30},
		}, []string{"outcome"}),
		LogSearchScanned: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "dagger_kubernetes_log_search_raw_entries_scanned",
			Help:    "Raw log entries examined per trace log search by outcome",
			Buckets: []float64{0, 1000, 2500, 5000, 10000, 25000, 50000},
		}, []string{"outcome"}),

		RaftLeaderPresent: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dagger_kubernetes_raft_leader_present",
			Help: "1 when this Raft node knows a leader, 0 otherwise",
		}),
		RaftNoLeaderSeconds: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dagger_kubernetes_raft_no_leader_seconds",
			Help: "Seconds since this node last knew a Raft leader (0 when a leader is present)",
		}),
		RaftReadiness: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dagger_kubernetes_raft_ready",
			Help: "1 when the Raft node reports a clean, membership-aware ready state",
		}),
		RaftDesiredCurrentMismatch: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dagger_kubernetes_raft_desired_current_voter_mismatch",
			Help: "1 when the live desired replica count differs from the committed voter count",
		}),
		RaftDrainTimeoutsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dagger_kubernetes_raft_drain_timeouts_total",
			Help: "Total graceful drain operations that timed out or failed",
		}),
		RaftLeadershipTransferFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dagger_kubernetes_raft_leadership_transfer_failures_total",
			Help: "Total shutdowns where leadership was still local at the drain deadline",
		}),
		RaftKeyringInstallFailuresTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dagger_kubernetes_raft_keyring_install_failures_total",
			Help: "Total Raft keyring installation failures observed by this node",
		}),
		RaftSecretPublicationFailuresTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dagger_kubernetes_raft_secret_publication_failures_total",
			Help: "Total failed Raft Secret/keyring publication-or-install operations observed by this node",
		}),
		RaftBootstrapAttemptsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dagger_kubernetes_raft_bootstrap_attempts_total",
			Help: "Total observed attempts to bootstrap a fresh Raft cluster",
		}),
		RaftCleanRejoinsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dagger_kubernetes_raft_clean_rejoins_total",
			Help: "Total automatic clean rejoins from a removal tombstone",
		}),
		RaftClusterIDChangesTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dagger_kubernetes_raft_cluster_id_changes_total",
			Help: "Total observed changes of the stable Raft cluster ID (critical)",
		}),
		RaftRotationGateBlockers: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dagger_kubernetes_raft_rotation_gate_blockers",
			Help: "Number of servers currently blocking a keyring rotation gate",
		}),
		RaftCommittedConfigurationAvailable: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dagger_kubernetes_raft_committed_configuration_available",
			Help: "1 when the committed Raft membership can be proven from retained logs, 0 when there is no evidence",
		}),
		RaftCommittedConfigurationScanErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dagger_kubernetes_raft_committed_configuration_scan_errors_total",
			Help: "Total failed attempts to derive the committed Raft membership from retained logs",
		}),
		RaftDesiredReaperThresholdSeconds: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dagger_kubernetes_raft_desired_reaper_threshold_seconds",
			Help: "No-contact age required before a non-desired Raft server may be reaped",
		}),
		ControlConnectionsDroppedTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dagger_kubernetes_control_connections_dropped_total",
			Help: "Total control-plane connections dropped because the concurrent connection cap was reached",
		}),
		ControlConnectionsInUse: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "dagger_kubernetes_control_connections_in_use",
			Help: "Control-plane connections currently holding a connection slot (listener label: public|internal)",
		}, []string{"listener"}),
		RaftDesiredReaperSkipped: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dagger_kubernetes_raft_desired_reaper_skipped_total",
			Help: "Total desired-aware reaping passes that declined to act, by reason",
		}, []string{"reason"}),
		RaftDesiredReaperRemovals: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dagger_kubernetes_raft_desired_reaper_removals_total",
			Help: "Total committed servers reaped because they are absent from the desired peer set",
		}),
		RaftRemovalCatchupSent: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dagger_kubernetes_raft_removal_catchup_sent_total",
			Help: "Total final commit notifications sent to a removal target before its removal",
		}),
		RaftRemovalTargetNotCaughtUp: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dagger_kubernetes_raft_removal_target_not_caught_up_total",
			Help: "Total removals whose live target could not be caught up to its committed removal",
		}),
	}

	if reg != nil {
		reg.MustRegister(
			m.EngineAcquireTotal,
			m.EngineAcquireDuration,
			m.ActiveLeases,
			m.ActiveReplicas,
			m.OTelIngestTotal,
			m.HistoryPurgeTotal,
			m.HistoryGCRunTotal,
			m.ImageCacheGCRunTotal,
			m.ImageCacheGCPrunedTotal,
			m.ImageCacheGCCandidates,
			m.PipelineDisconnectFailedTotal,
			m.CLICacheTotal,
			m.CLIUpstreamFetchTotal,
			m.DataHandshakeFailuresTotal,
			m.SecurityIPBansTotal,
			m.SecurityRejectionsTotal,
			m.RemoteCacheLookupHits,
			m.RemoteCacheLookupMisses,
			m.RemoteCacheExportedBundles,
			m.RemoteCacheStoredBytes,
			m.LeaderForwardTotal,
			m.WebhookSignatureInvalid,
			m.GitHubTokenRefreshTotal,
			m.ControlConnectionsDroppedTotal,
			m.ControlConnectionsInUse,
			m.LogSearchDuration,
			m.LogSearchScanned,
			m.OrgQuotaUsage,
			m.OrgQuotaLimit,
			m.OrgQuotaSoftExceededTotal,
			m.OrgQuotaHardRejectedTotal,
			m.RaftLeaderPresent,
			m.RaftNoLeaderSeconds,
			m.RaftReadiness,
			m.RaftDesiredCurrentMismatch,
			m.RaftDrainTimeoutsTotal,
			m.RaftLeadershipTransferFailures,
			m.RaftKeyringInstallFailuresTotal,
			m.RaftSecretPublicationFailuresTotal,
			m.RaftBootstrapAttemptsTotal,
			m.RaftCleanRejoinsTotal,
			m.RaftClusterIDChangesTotal,
			m.RaftRotationGateBlockers,
			m.RaftCommittedConfigurationAvailable,
			m.RaftCommittedConfigurationScanErrors,
			m.RaftDesiredReaperThresholdSeconds,
			m.RaftDesiredReaperSkipped,
			m.RaftDesiredReaperRemovals,
			m.RaftRemovalCatchupSent,
			m.RaftRemovalTargetNotCaughtUp,
		)
	}

	return m
}
