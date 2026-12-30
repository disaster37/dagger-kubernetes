package domain

import "context"

// ServiceState is the rollup health of a single platform service.
type ServiceState string

const (
	ServiceOK       ServiceState = "ok"
	ServiceDegraded ServiceState = "degraded"
	ServiceDown     ServiceState = "down"
	ServiceUnknown  ServiceState = "unknown"
)

// ServiceStatus is one row in the services/status view.
type ServiceStatus struct {
	Name       string       `json:"name"`     // "supervisor" | "cache" | "collector" | "tempo" | "loki" | "victoria" | "fleet"
	Category   string       `json:"category"` // "control" | "cache" | "telemetry" | "fleet"
	State      ServiceState `json:"state"`
	Message    string       `json:"message,omitempty"`
	Configured bool         `json:"configured"` // false when the URL/feature is not configured (then state=unknown)
	CheckedAt  string       `json:"checked_at"` // RFC3339 UTC
}

// PlatformStatus is the aggregated response of GET /api/v1/status.
type PlatformStatus struct {
	State     ServiceState    `json:"state"` // rollup: down if any down; degraded if any degraded & none down; else ok
	Services  []ServiceStatus `json:"services"`
	CheckedAt string          `json:"checked_at"`
	// Raft carries authenticated, non-sensitive lifecycle diagnostics. It
	// never includes private keys, sealed material, bootstrap tokens, or
	// Secret contents.
	Raft *RaftDiagnostics `json:"raft,omitempty"`
}

// RaftServerDiagnostic is one committed Raft server entry.
type RaftServerDiagnostic struct {
	ID       string `json:"id"`
	Address  string `json:"address"`
	Suffrage string `json:"suffrage"`
}

// RaftDiagnostics is the read-only lifecycle snapshot exposed through the
// authenticated platform status endpoint.
type RaftDiagnostics struct {
	ClusterID  string `json:"cluster_id,omitempty"`
	NodeID     string `json:"node_id"`
	Generation uint64 `json:"generation,omitempty"`

	Servers []RaftServerDiagnostic `json:"servers"`

	DesiredReplicas   int    `json:"desired_replicas"`
	DesiredGeneration int64  `json:"desired_generation"`
	DesiredLastReadAt string `json:"desired_last_read_at,omitempty"`
	DesiredLastError  string `json:"desired_last_error,omitempty"`

	LeaderID      string `json:"leader_id,omitempty"`
	LeaderAddress string `json:"leader_address,omitempty"`
	AppliedIndex  uint64 `json:"applied_index"`
	CommitIndex   uint64 `json:"commit_index"`

	// CommittedAvailable reports whether the committed membership could be
	// proven from retained logs. False means "no evidence": removal, drain, and
	// reaping all refuse to act on it.
	CommittedAvailable          bool    `json:"committed_available"`
	CommittedConfigurationIndex uint64  `json:"committed_configuration_index,omitempty"`
	ReapAfterSeconds            float64 `json:"reap_after_seconds,omitempty"`

	// LastSnapshotIndex/LastSnapshotTerm are the local Raft snapshot position
	// (hashicorp raft's last_snapshot_* stats). A follower whose snapshot index
	// trails KeyringIndex after a settled rotation has not yet persisted the new
	// keyring locally; the runbook documents forcing a snapshot in that case.
	LastSnapshotIndex uint64 `json:"last_snapshot_index,omitempty"`
	LastSnapshotTerm  uint64 `json:"last_snapshot_term,omitempty"`

	KeyringTerm       uint64 `json:"keyring_term,omitempty"`
	KeyringIndex      uint64 `json:"keyring_index,omitempty"`
	KeyringDigest     string `json:"keyring_digest,omitempty"`
	ActiveKeyID       string `json:"active_key_id,omitempty"`
	PresentationKeyID string `json:"presentation_key_id,omitempty"`
	KeyCount          int    `json:"key_count"`
	// KeyModes lists the PKI mode of every replicated transport keyring key in
	// keyring order, suffixed with "+trust-only" for a keyless legacy-CA trust
	// anchor. It proves shared-ca -> self-signed migration progress without
	// exposing key material.
	KeyModes            []string `json:"key_modes,omitempty"`
	RotationPhase       string   `json:"rotation_phase,omitempty"`
	KeyringInstallError string   `json:"keyring_install_error,omitempty"`
	RecoverySource      string   `json:"recovery_source,omitempty"`

	Draining   bool `json:"draining"`
	Removed    bool `json:"removed"`
	Tombstoned bool `json:"tombstoned"`
	Clean      bool `json:"clean"`
	Started    bool `json:"started"`
	Voter      bool `json:"voter"`
}

// StatusProvider aggregates platform service health.
type StatusProvider interface {
	Status(ctx context.Context) (*PlatformStatus, error)
}

// RaftDiagnosticsProvider optionally augments PlatformStatus with a read-only
// Raft lifecycle snapshot.
type RaftDiagnosticsProvider interface {
	RaftDiagnostics(ctx context.Context) (*RaftDiagnostics, error)
}

// RaftCleanState reports whether the Raft consensus layer is in a clean state
// (all committed log entries applied, node is a cluster member, not shut down).
// When the Raft state is not clean the supervisor pod should not be considered
// ready.
type RaftCleanState interface {
	IsCleanState() bool
}

// StartupProvider reports whether the startup phase is complete.
// Used by the Kubernetes startupProbe (/startup endpoint).
type StartupProvider interface {
	IsStarted() bool
}
