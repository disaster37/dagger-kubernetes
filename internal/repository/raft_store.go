package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	goraft "github.com/disaster37/go-raft"
	raftconfig "github.com/disaster37/go-raft/config"
	"github.com/disaster37/go-raft/discovery"
	raftk8s "github.com/disaster37/go-raft/k8s"
	"github.com/disaster37/go-raft/keyring"
	raftobserv "github.com/disaster37/go-raft/observ"
	"github.com/disaster37/go-raft/pki"
	"github.com/disaster37/go-raft/storage"
	rafttransport "github.com/disaster37/go-raft/transport"
	"github.com/hashicorp/raft"
	"github.com/sirupsen/logrus"
	"k8s.io/client-go/kubernetes"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// RaftStore wraps a go-raft Node. Reads are served from the local FSM; writes
// are serialized through the node's Apply. The node owns storage, transport,
// discovery, TLS, autopilot, and in-band keyring rotation.
type RaftStore struct {
	node     *goraft.Node
	fsm      *FSM
	logger   *logrus.Logger
	provider pki.BootstrapProvider
	desired  discovery.DesiredPeerSource
	dir      string
	tlsDir   string

	draining atomic.Bool

	reapThreshold time.Duration

	diagMu                sync.Mutex
	lastDesiredRead       time.Time
	lastDesiredReplicas   int
	lastDesiredGeneration int64
	lastDesiredErr        string
}

// RaftStoreConfig configures NewRaftStore. It mirrors the Raft-relevant subset
// of the supervisor configuration and is mapped onto go-raft's config via
// raftconfig.FromDaggerKubernetes.
type RaftStoreConfig struct {
	Dir           string
	NodeID        string
	BindAddr      string
	AdvertiseAddr string
	Peers         []discovery.Peer
	// Resolver is the static peer resolver fallback used when no live
	// StatefulSet desired-peer source is available.
	Resolver discovery.PeerResolver
	// DesiredPeers overrides the live desired-peer source (tests/custom
	// deployments). When nil, it is derived from the StatefulSet coordinates
	// and clientset.
	DesiredPeers             discovery.DesiredPeerSource
	Replicas                 int
	StatefulSetName          string
	HeadlessService          string
	Namespace                string
	ClusterDomain            string
	RaftPort                 int
	ApplyTimeout             time.Duration
	LeaderWaitTimeout        time.Duration
	SnapshotThreshold        uint64
	SnapshotInterval         time.Duration
	TrailingLogs             uint64
	PerformanceMultiplier    float64
	RaftLogCacheSize         int
	TransportMaxPool         int
	NoSnapshotRestoreOnStart bool
	RecoveryMode             bool

	// SessionSink receives replicated session-lease state (domain.SessionStateSink,
	// usually the pod-local session store). Set before NewRaftStore so log
	// replay restores sessions into the local store on every pod.
	SessionSink domain.SessionStateSink

	// OrgQuotaDefaults are the cluster-wide org quota defaults mirrored into
	// the FSM so hard-cap guards are deterministic on every peer.
	OrgQuotaDefaults domain.OrgQuotas

	// TLS configures the Raft transport mTLS + in-band keyring.
	TLSEnabled             bool
	TLSDir                 string
	PKIMode                string
	TLSValidity            time.Duration
	CAValidity             time.Duration
	TLSOrganization        string
	CACertPath             string
	CertPath               string
	KeyPath                string
	CASecret               string
	CABootstrap            bool
	ClientAuth             bool
	SecretPollTimeout      time.Duration
	KeyringRotationEnabled bool
	RotationPeriod         time.Duration
	RotationCheckInterval  time.Duration
	SafetyMargin           time.Duration
	ReloadPollInterval     time.Duration

	// TerminationGracePeriod bounds the graceful drain on SIGTERM. The signal
	// handler reserves at least 5s of it for HTTP/server cleanup.
	TerminationGracePeriod time.Duration

	// OnKeyringInstalled is a nonblocking observation hook invoked with the
	// installed keyring. It must not perform Raft/Secret work.
	OnKeyringInstalled func(*keyring.TLSKeyring)

	// EncryptionKey enables at-rest sealing of the replicated keyring private
	// keys (HKDF-SHA256-derived AES-256-GCM).
	EncryptionKey string

	// Autopilot configuration.
	AutopilotEnabled   bool
	CleanupDeadServers bool
	MinQuorum          int
	// DesiredPeerReapAfter is the minimum no-contact age before autopilot may
	// reap a committed server that is absent from the desired peer set. 0
	// derives 2 * TerminationGracePeriod (upstream behaviour).
	DesiredPeerReapAfter time.Duration

	// Clientset enables Kubernetes Secret CA bootstrap, stale-PVC generation
	// fencing, and StatefulSet replica-count authorization.
	Clientset kubernetes.Interface

	// BootstrapProvider overrides the CA bootstrap provider (tests / custom
	// deployments). When nil and a clientset + CA Secret are configured, a
	// Kubernetes Secret provider is used.
	BootstrapProvider pki.BootstrapProvider

	// AllowInsecureMultiNode permits a multi-node cluster without TLS (or with
	// a loopback advertise address). It is implied when TLS is disabled.
	AllowInsecureMultiNode bool

	// MetaHook, when set, is invoked for every replicated meta key/value on
	// Apply and Restore (used to observe meta["minting_tls_keyring"]).
	MetaHook func(key, value string)

	// Test hooks.
	StorageBackend       raftconfig.StorageBackendType
	CustomListener       net.Listener
	JoinInterval         time.Duration
	JoinReconcileTimeout time.Duration
	Metrics              raftobserv.MetricsCollector
}

// withDefaults fills unset config fields with production defaults.
func withDefaults(cfg *RaftStoreConfig) {
	if cfg.Dir == "" {
		cfg.Dir = "/var/lib/dagger-kubernetes"
	}
	if cfg.BindAddr == "" {
		cfg.BindAddr = ":8081"
	}
	if cfg.ApplyTimeout == 0 {
		cfg.ApplyTimeout = 5 * time.Second
	}
	if cfg.LeaderWaitTimeout == 0 {
		cfg.LeaderWaitTimeout = 120 * time.Second
	}
	if cfg.SnapshotThreshold == 0 {
		cfg.SnapshotThreshold = 1000
	}
	if cfg.SnapshotInterval == 0 {
		cfg.SnapshotInterval = 10 * time.Minute
	}
	if cfg.TrailingLogs == 0 {
		cfg.TrailingLogs = 256
	}
	if cfg.TransportMaxPool == 0 {
		cfg.TransportMaxPool = 1
	}
	if cfg.Replicas == 0 {
		cfg.Replicas = 1
	}
	if cfg.TLSValidity == 0 {
		cfg.TLSValidity = 8760 * time.Hour
	}
	if cfg.CAValidity == 0 {
		cfg.CAValidity = 262800 * time.Hour
	}
	if cfg.TerminationGracePeriod == 0 {
		cfg.TerminationGracePeriod = 60 * time.Second
	}
	if cfg.TLSOrganization == "" {
		cfg.TLSOrganization = "dagger-kubernetes-raft"
	}
	if cfg.RotationPeriod == 0 {
		cfg.RotationPeriod = 24 * time.Hour
	}
	if cfg.RotationCheckInterval == 0 {
		cfg.RotationCheckInterval = 30 * time.Second
	}
	if cfg.SafetyMargin == 0 {
		cfg.SafetyMargin = 7 * 24 * time.Hour
	}
}

// NewRaftStore constructs and starts a go-raft Node. It maps the supervisor
// config onto go-raft's config, wires the Kubernetes Secret CA bootstrap /
// generation fencing / replica authorization when a clientset is available,
// derives the at-rest sealer, and starts the node (storage, transport, TLS,
// discovery, autopilot, keyring rotation, join loop). The caller must call
// WaitForLeader before issuing writes.
func NewRaftStore(cfg *RaftStoreConfig, logger *logrus.Logger) (*RaftStore, error) {
	withDefaults(cfg)

	rcfg := raftconfig.FromDaggerKubernetes(raftconfig.DaggerKubernetesConfig{
		Dir:                    cfg.Dir,
		NodeID:                 cfg.NodeID,
		BindAddr:               cfg.BindAddr,
		AdvertiseAddr:          cfg.AdvertiseAddr,
		Peers:                  toPeerConfigs(cfg.Peers),
		Replicas:               cfg.Replicas,
		StatefulSetName:        cfg.StatefulSetName,
		HeadlessService:        cfg.HeadlessService,
		Namespace:              cfg.Namespace,
		ClusterDomain:          cfg.ClusterDomain,
		RaftPort:               cfg.RaftPort,
		ApplyTimeout:           cfg.ApplyTimeout,
		LeaderWaitTimeout:      cfg.LeaderWaitTimeout,
		SnapshotThreshold:      cfg.SnapshotThreshold,
		SnapshotInterval:       cfg.SnapshotInterval,
		TrailingLogs:           cfg.TrailingLogs,
		PerformanceMultiplier:  cfg.PerformanceMultiplier,
		RaftLogCacheSize:       cfg.RaftLogCacheSize,
		TransportMaxPool:       cfg.TransportMaxPool,
		TLSEnabled:             cfg.TLSEnabled,
		TLSDir:                 cfg.TLSDir,
		PKIMode:                raftconfig.PKIMode(cfg.PKIMode),
		TLSValidity:            cfg.TLSValidity,
		CAValidity:             cfg.CAValidity,
		SafetyMargin:           cfg.SafetyMargin,
		TLSOrganization:        cfg.TLSOrganization,
		CACertPath:             cfg.CACertPath,
		CertPath:               cfg.CertPath,
		KeyPath:                cfg.KeyPath,
		CASecret:               cfg.CASecret,
		CABootstrap:            cfg.CABootstrap,
		ClientAuth:             cfg.ClientAuth,
		SecretPollTimeout:      cfg.SecretPollTimeout,
		ReloadPollInterval:     cfg.ReloadPollInterval,
		KeyringRotationEnabled: &cfg.KeyringRotationEnabled,
		RotationPeriod:         cfg.RotationPeriod,
		RotationCheckInterval:  cfg.RotationCheckInterval,
		TerminationGracePeriod: cfg.TerminationGracePeriod,
		EncryptionKey:          cfg.EncryptionKey,
		AutopilotEnabled:       cfg.AutopilotEnabled,
		CleanupDeadServers:     cfg.CleanupDeadServers,
		MinQuorum:              cfg.MinQuorum,
	})

	// Overrides not covered by FromDaggerKubernetes.
	rcfg.AllowInsecureMultiNode = cfg.AllowInsecureMultiNode || !cfg.TLSEnabled
	rcfg.NoSnapshotRestoreOnStart = cfg.NoSnapshotRestoreOnStart
	rcfg.RecoveryMode = cfg.RecoveryMode
	// Manual PEM mode is renewed by external tooling (cert-manager); in-band
	// keyring rotation would fight it, so disable it unless explicitly wanted.
	if cfg.manualPEMEnabled() {
		rcfg.TLS.KeyringRotationEnabled = false
	}
	if cfg.StorageBackend != "" {
		rcfg.Storage.Backend = cfg.StorageBackend
	}
	if cfg.JoinInterval > 0 {
		rcfg.Join.Interval = cfg.JoinInterval
	}
	if cfg.JoinReconcileTimeout > 0 {
		rcfg.Join.ReconcileTimeout = cfg.JoinReconcileTimeout
	}
	// The upstream DaggerKubernetesConfig adapter has no field for the
	// desired-peer reap threshold, so it is applied after the adapter.
	rcfg.Autopilot.DesiredPeerReapAfter = cfg.DesiredPeerReapAfter

	fsm := NewFSM()
	fsm.state.sessionSink = cfg.SessionSink
	fsm.state.quotaDefaults = cfg.OrgQuotaDefaults
	if cfg.MetaHook != nil {
		fsm.SetMetaHook(cfg.MetaHook)
	}

	sealer, err := DeriveSealer(cfg.EncryptionKey)
	if err != nil {
		return nil, err
	}

	bootstrapProvider := cfg.BootstrapProvider
	if bootstrapProvider == nil {
		bootstrapProvider = buildBootstrapProvider(cfg, logger)
	}
	genFencer, replicaReader := buildK8sHooks(cfg)
	desiredPeers := buildDesiredPeerResolver(cfg)
	if desiredPeers != nil && cfg.NodeID != "" {
		// The live desired resolver derives IDs from the StatefulSet name;
		// the pod hostname (node ID) must match so self-in-peers validation
		// is meaningful.
		logger.WithFields(logrus.Fields{
			"node_id":     cfg.NodeID,
			"statefulset": cfg.StatefulSetName,
		}).Debug("using live StatefulSet desired-peer membership")
	}

	metrics := cfg.Metrics
	if metrics == nil {
		metrics = raftobserv.NewNoopMetrics()
	}

	node, err := goraft.NewNode(context.Background(), &rcfg, goraft.NodeOptions{
		FSM:                    fsm,
		Resolver:               cfg.Resolver,
		BootstrapProvider:      bootstrapProvider,
		GenerationFencer:       genFencer,
		ReplicaCountAuthorizer: replicaReader,
		DesiredPeers:           desiredPeers,
		Sealer:                 sealer,
		Logger:                 raftobserv.NewLogrusAdapter(logger),
		Metrics:                metrics,
		OnKeyringInstalled:     cfg.OnKeyringInstalled,
		CustomListener:         cfg.CustomListener,
	})
	if err != nil {
		return nil, fmt.Errorf("create raft node: %w", err)
	}
	if err := node.Start(context.Background()); err != nil {
		_ = node.Close()
		return nil, fmt.Errorf("start raft node: %w", err)
	}

	return &RaftStore{
		node:     node,
		fsm:      fsm,
		logger:   logger,
		provider: bootstrapProvider,
		desired:  desiredPeers,
		dir:      cfg.Dir,
		tlsDir:   cfg.TLSDir,
		// The effective reap threshold is fixed for the node's lifetime: an
		// explicit value wins, otherwise twice the termination grace.
		reapThreshold: reapAfterOrDefault(cfg.TerminationGracePeriod, cfg.DesiredPeerReapAfter),
	}, nil
}

// deriveSealer builds the at-rest sealer from the encryption key, or returns
// nil when no key is configured.
func DeriveSealer(encryptionKey string) (storage.Sealer, error) {
	if encryptionKey == "" {
		return nil, nil
	}
	sealer, err := storage.DeriveAESGCMKeeper([]byte(encryptionKey), storage.DefaultHKDFInfo, storage.DefaultHKDFInfo)
	if err != nil {
		return nil, fmt.Errorf("derive at-rest sealer: %w", err)
	}
	return sealer, nil
}

// buildBootstrapProvider returns the Kubernetes Secret CA bootstrap provider
// when a clientset + CA Secret are configured; otherwise nil (the node falls
// back to manual PEM or local CA bootstrap).
func buildBootstrapProvider(cfg *RaftStoreConfig, logger *logrus.Logger) pki.BootstrapProvider {
	if cfg.Clientset == nil || cfg.CASecret == "" {
		return nil
	}
	return raftk8s.NewSecretBootstrapProvider(raftk8s.SecretBootstrapConfig{
		Clientset:    cfg.Clientset,
		Namespace:    cfg.Namespace,
		SecretName:   cfg.CASecret,
		CABootstrap:  cfg.CABootstrap,
		CACommonName: "dagger-kubernetes-raft-ca",
		Organization: cfg.TLSOrganization,
		CAValidity:   cfg.CAValidity,
		PKIMode:      raftconfig.PKIMode(cfg.PKIMode),
		PollTimeout:  cfg.SecretPollTimeout,
		CacheDir:     cfg.TLSDir,
		Logger:       raftobserv.NewLogrusAdapter(logger),
	})
}

// manualPEMEnabled reports whether external PEM paths drive the transport
// identity. In-band keyring rotation would fight external renewal
// (cert-manager), so NewRaftStore disables it in that case.
func (cfg *RaftStoreConfig) manualPEMEnabled() bool {
	return cfg.CACertPath != "" || cfg.CertPath != "" || cfg.KeyPath != ""
}

// buildDesiredPeerResolver returns the live StatefulSet desired-peer source
// when a clientset and StatefulSet coordinates are available. The static
// resolver remains the fallback for non-StatefulSet/test deployments.
func buildDesiredPeerResolver(cfg *RaftStoreConfig) discovery.DesiredPeerSource {
	if cfg.DesiredPeers != nil {
		return cfg.DesiredPeers
	}
	if cfg.Clientset == nil || cfg.StatefulSetName == "" || cfg.HeadlessService == "" || cfg.Namespace == "" || cfg.RaftPort <= 0 {
		return nil
	}
	return raftk8s.NewDesiredPeerResolver(
		cfg.Clientset,
		cfg.Namespace,
		cfg.StatefulSetName,
		cfg.HeadlessService,
		cfg.ClusterDomain,
		cfg.RaftPort,
	)
}

// buildK8sHooks returns the generation fencer and replica-count authorizer when
// a clientset is available.
func buildK8sHooks(cfg *RaftStoreConfig) (goraft.GenerationFencer, goraft.ReplicaCountAuthorizer) {
	if cfg.Clientset == nil {
		return nil, nil
	}
	var fencer goraft.GenerationFencer
	if cfg.CASecret != "" {
		fencer = raftk8s.NewGenerationStore(cfg.Clientset, cfg.Namespace, cfg.CASecret)
	}
	var replicas goraft.ReplicaCountAuthorizer
	if cfg.StatefulSetName != "" {
		replicas = raftk8s.NewStatefulSetReplicaReader(cfg.Clientset, cfg.Namespace, cfg.StatefulSetName)
	}
	return fencer, replicas
}

// toPeerConfigs converts discovery peers to go-raft config peers.
func toPeerConfigs(peers []discovery.Peer) []raftconfig.PeerConfig {
	out := make([]raftconfig.PeerConfig, 0, len(peers))
	for _, p := range peers {
		out = append(out, raftconfig.PeerConfig{ID: p.ID, Address: p.Address, NonVoter: p.NonVoter})
	}
	return out
}

// NewInmemRaftStore constructs a single-node Raft store backed entirely by
// in-memory log/stable/snapshot stores and an in-memory transport. Intended
// for tests (fast, no disk/network). Call WaitForLeader before writes.
func NewInmemRaftStore(nodeID string, logger *logrus.Logger, applyTimeout time.Duration) (*RaftStore, error) {
	fsm := NewFSM()
	node, err := goraft.NewInmemNode(nodeID, fsm, applyTimeout, raftobserv.NewLogrusAdapter(logger))
	if err != nil {
		return nil, fmt.Errorf("create inmem raft node: %w", err)
	}
	return &RaftStore{node: node, fsm: fsm, logger: logger}, nil
}

// WaitForLeader blocks until A leader exists in the cluster (not necessarily
// this node) or ctx expires.
func (s *RaftStore) WaitForLeader(ctx context.Context) error {
	return s.node.WaitForLeader(ctx)
}

// WaitForSelfLeadership blocks until this node is the leader or ctx expires.
func (s *RaftStore) WaitForSelfLeadership(ctx context.Context) error {
	return s.node.WaitForSelfLeadership(ctx)
}

// WaitForCleanState blocks until IsCleanState reports true or ctx expires.
func (s *RaftStore) WaitForCleanState(ctx context.Context) error {
	return s.node.WaitForCleanState(ctx)
}

// GetConfiguration returns the current raft cluster configuration.
func (s *RaftStore) GetConfiguration() (raft.Configuration, error) {
	return s.node.GetConfiguration()
}

// AddVoter adds a new voter to the running cluster (idempotent). Leader-only.
func (s *RaftStore) AddVoter(id, address string, timeout time.Duration) error {
	return s.node.AddVoter(id, address, timeout)
}

// RemoveServer removes a server from the running cluster. Leader-only.
func (s *RaftStore) RemoveServer(id string, timeout time.Duration) error {
	return s.node.RemoveServer(id, timeout)
}

// CommittedConfiguration returns the membership that the retained log proves
// committed, plus its configuration index. available=false means "no
// evidence": callers must treat removal, drain, and reaping decisions as
// unavailable rather than as an empty cluster.
func (s *RaftStore) CommittedConfiguration() (raft.Configuration, uint64, bool) {
	return s.node.CommittedConfiguration()
}

// RemoveServerAt removes a server, refusing to act on a stale view: the caller
// passes the configuration index it observed. Leader-only. Removals of
// undesired live targets get one bounded catch-up before the call reports
// ErrRemovalTargetNotCaughtUp.
func (s *RaftStore) RemoveServerAt(ctx context.Context, id string, previousConfigurationIndex uint64) (uint64, error) {
	index, err := s.node.RemoveServerAt(ctx, id, previousConfigurationIndex)
	if err != nil {
		return index, mapMembershipError(err)
	}
	return index, nil
}

// TransferLeadershipTo transfers leadership to a specific peer (bounded).
func (s *RaftStore) TransferLeadershipTo(ctx context.Context, id, address string) error {
	if err := s.node.TransferLeadershipTo(ctx, id, address); err != nil {
		return mapMembershipError(err)
	}
	return nil
}

// ReconcileMembership ensures the cluster configuration matches the desired
// voter list (idempotent). Leader-only.
func (s *RaftStore) ReconcileMembership(desired []discovery.Peer, timeout time.Duration) (added, updated, removed []string, err error) {
	return s.node.ReconcileMembership(desired, timeout)
}

// apply marshals cmd, calls Apply, and maps the result to a Go error.
func (s *RaftStore) apply(cmd *command) error {
	return fsmError(s.applyResponse(cmd))
}

// applyCtx is the shared repository write path: it short-circuits on a
// cancelled context, then marshals and applies a command of the given kind.
func (s *RaftStore) applyCtx(ctx context.Context, kind commandKind, payload any) error {
	return fsmError(s.applyCtxResponse(ctx, kind, payload))
}

// applyCtxResponse is applyCtx but returns the raw FSM response (used by
// ReapUploadSessions to extract the reaped count).
func (s *RaftStore) applyCtxResponse(ctx context.Context, kind commandKind, payload any) (interface{}, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmd, err := newCommand(kind, payload)
	if err != nil {
		return nil, err
	}
	return s.applyResponse(cmd)
}

// fsmError converts an apply result into an error, treating a non-nil error
// returned by the FSM as the operation's error (domain sentinel).
func fsmError(resp interface{}, err error) error {
	if err != nil {
		return err
	}
	if respErr, ok := resp.(error); ok && respErr != nil {
		return respErr
	}
	return nil
}

// applyResponse is the shared apply path; it also returns the FSM response.
func (s *RaftStore) applyResponse(cmd *command) (interface{}, error) {
	data, err := json.Marshal(cmd)
	if err != nil {
		return nil, fmt.Errorf("marshal raft command: %w", err)
	}
	resp, err := s.node.Apply(context.Background(), data)
	if err != nil {
		return nil, mapApplyError(err)
	}
	return resp, nil
}

// mapApplyError translates raft apply-future errors into domain sentinels.
func mapApplyError(err error) error {
	switch {
	case errors.Is(err, goraft.ErrNotLeader), errors.Is(err, raft.ErrNotLeader), errors.Is(err, raft.ErrLeadershipLost):
		return domain.ErrNotLeader
	case errors.Is(err, goraft.ErrRaftTimeout), errors.Is(err, raft.ErrEnqueueTimeout), errors.Is(err, context.DeadlineExceeded):
		return domain.ErrRaftTimeout
	}
	if mapped, ok := membershipSentinel(err); ok {
		return mapped
	}
	return fmt.Errorf("raft apply: %w", err)
}

// mapMembershipError translates go-raft membership-operation refusals into
// domain sentinels. Every mapped error is a fail-closed refusal: membership is
// unchanged whenever one of these is returned.
func mapMembershipError(err error) error {
	switch {
	case errors.Is(err, goraft.ErrNotLeader), errors.Is(err, raft.ErrNotLeader), errors.Is(err, raft.ErrLeadershipLost):
		return domain.ErrNotLeader
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return fmt.Errorf("%w: %w", domain.ErrRaftTimeout, err)
	}
	if mapped, ok := membershipSentinel(err); ok {
		return mapped
	}
	return fmt.Errorf("raft membership: %w", err)
}

// membershipSentinel maps the v1.1.2 membership sentinels onto their domain
// equivalents, keeping both errors in the chain so logs stay diagnosable.
func membershipSentinel(err error) (error, bool) {
	switch {
	case errors.Is(err, goraft.ErrCommittedConfigurationUnavailable):
		return fmt.Errorf("%w: %w", domain.ErrCommittedConfigurationUnavailable, err), true
	case errors.Is(err, goraft.ErrNotDesiredLeader):
		return fmt.Errorf("%w: %w", domain.ErrNotDesiredLeader, err), true
	case errors.Is(err, goraft.ErrSelfRemovalForbidden):
		return fmt.Errorf("%w: %w", domain.ErrSelfRemovalForbidden, err), true
	case errors.Is(err, goraft.ErrDesiredServerRemoval):
		return fmt.Errorf("%w: %w", domain.ErrDesiredServerRemoval, err), true
	case errors.Is(err, goraft.ErrRemovalTargetNotCaughtUp):
		return fmt.Errorf("%w: %w", domain.ErrRemovalTargetNotCaughtUp, err), true
	}
	return nil, false
}

// SetMetaHook installs the FSM meta-change callback (used by tests and by the
// Minting CA rotator wiring).
func (s *RaftStore) SetMetaHook(hook func(key, value string)) {
	s.fsm.SetMetaHook(hook)
}

// SetSessionSink wires the pod-local session-state sink into the FSM.
func (s *RaftStore) SetSessionSink(sink domain.SessionStateSink) {
	s.fsm.state.mu.Lock()
	defer s.fsm.state.mu.Unlock()
	s.fsm.state.sessionSink = sink
}

// fsmRead returns the FSM for direct reads.
func (s *RaftStore) fsmRead() *FSM {
	return s.fsm
}

// IsLeader reports whether this node is the Raft leader.
func (s *RaftStore) IsLeader() bool {
	return s.node.IsLeader()
}

// LeaderAddress returns the current leader's Raft transport address, or "".
func (s *RaftStore) LeaderAddress() string {
	return s.node.LeaderAddress()
}

// ProgressProbe is a process-liveness probe: it fails only when the local Raft
// state cannot be read within ctx (a wedged Raft goroutine or mutex), never on
// membership, drain, or keyring state. It is deliberately NOT gated on
// IsCleanState: a draining or removed pod is progressing normally, and
// restarting it mid-drain would turn a safe lifecycle transition into an
// outage.
func (s *RaftStore) ProgressProbe(ctx context.Context) error {
	if s.node == nil {
		return fmt.Errorf("raft progress probe: %w", domain.ErrRaftTimeout)
	}
	done := make(chan struct{}, 1)
	go func() {
		_ = s.node.Stats()
		done <- struct{}{}
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("raft progress probe: %w", ctx.Err())
	}
}

// IsCleanState reports whether the Raft consensus layer is in a clean state.
func (s *RaftStore) IsCleanState() bool {
	return s.node.IsCleanState()
}

// Close shuts the raft node down. Idempotent.
func (s *RaftStore) Close() error {
	if s.node == nil {
		return nil
	}
	return s.node.Close()
}

// StepDown causes the leader to step down to follower status.
func (s *RaftStore) StepDown(ctx context.Context) error {
	return s.node.StepDown(ctx)
}

// IsStarted returns true when the Raft node has joined the cluster.
func (s *RaftStore) IsStarted() bool {
	return s.node.IsStarted()
}

// IsVoter returns true if this node is a voting member of the cluster.
func (s *RaftStore) IsVoter() bool {
	return s.node.IsVoter()
}

// IsRemoved checks if this node has been removed from the Raft configuration.
func (s *RaftStore) IsRemoved() bool {
	return s.node.IsRemoved()
}

// TransferLeadership attempts to transfer leadership to another node.
func (s *RaftStore) TransferLeadership(ctx context.Context, timeout time.Duration) error {
	return s.node.TransferLeadership(ctx, timeout)
}

// LeaveCluster removes this node from the voter configuration gracefully.
// It is an explicit administrative operation only; termination uses
// DrainForShutdown.
func (s *RaftStore) LeaveCluster(ctx context.Context, timeout time.Duration) error {
	return s.node.LeaveCluster(ctx, timeout)
}

// DrainForShutdown performs lifecycle-aware shutdown. If the ordinal is still
// desired it only transfers leadership; if it is undesired it waits for a
// committed removal and persists a tombstone. Drain is terminal until Close.
func (s *RaftStore) DrainForShutdown(ctx context.Context) (goraft.ShutdownMode, error) {
	s.draining.Store(true)
	mode, err := s.node.DrainForShutdown(ctx)
	if err != nil {
		s.logger.WithError(err).WithField("mode", string(mode)).Warn("raft drain for shutdown failed")
		return mode, err
	}
	return mode, nil
}

// VoterCount returns the number of voters in the committed configuration, or
// -1 when the configuration cannot be read.
func (s *RaftStore) VoterCount() int {
	cfg, err := s.node.GetConfiguration()
	if err != nil {
		return -1
	}
	voters := 0
	for _, srv := range cfg.Servers {
		if srv.Suffrage == raft.Voter {
			voters++
		}
	}
	return voters
}

// DesiredState resolves the live StatefulSet desired membership and records
// the outcome for diagnostics. API errors are returned, never treated as zero
// replicas.
func (s *RaftStore) DesiredState(ctx context.Context) (replicas int, generation int64, peers []discovery.Peer, err error) {
	if s.desired == nil {
		return 0, 0, nil, fmt.Errorf("desired peer source unavailable")
	}
	peers, generation, err = s.desired.ResolveDesiredPeers(ctx)
	s.diagMu.Lock()
	if err != nil {
		s.lastDesiredErr = err.Error()
	} else {
		s.lastDesiredErr = ""
		s.lastDesiredRead = time.Now()
		s.lastDesiredReplicas = len(peers)
		s.lastDesiredGeneration = generation
	}
	s.diagMu.Unlock()
	if err != nil {
		return 0, 0, nil, err
	}
	return len(peers), generation, peers, nil
}

// RaftDiagnostics returns the authenticated, non-sensitive lifecycle snapshot.
// It never includes private keys, sealed material, bootstrap tokens, or Secret
// contents.
func (s *RaftStore) RaftDiagnostics(ctx context.Context) (*domain.RaftDiagnostics, error) {
	diag := &domain.RaftDiagnostics{
		NodeID:       s.node.NodeID(),
		AppliedIndex: s.node.AppliedIndex(),
		CommitIndex:  s.node.CommittedIndex(),
		Draining:     s.draining.Load(),
		Removed:      s.node.IsRemoved(),
		Clean:        s.node.IsCleanState(),
		Started:      s.node.IsStarted(),
		Voter:        s.node.IsVoter(),
	}
	diag.LeaderAddress, diag.LeaderID = s.node.LeaderWithID()
	diag.ReapAfterSeconds = s.reapThreshold.Seconds()
	stats := s.node.Stats()
	diag.LastSnapshotIndex = parseStatUint(stats["last_snapshot_index"])
	diag.LastSnapshotTerm = parseStatUint(stats["last_snapshot_term"])
	if _, cfgIndex, available := s.node.CommittedConfiguration(); available {
		diag.CommittedAvailable = true
		diag.CommittedConfigurationIndex = cfgIndex
	}

	if cfg, err := s.node.GetConfiguration(); err == nil {
		diag.Servers = make([]domain.RaftServerDiagnostic, 0, len(cfg.Servers))
		for _, srv := range cfg.Servers {
			suffrage := "nonvoter"
			if srv.Suffrage == raft.Voter {
				suffrage = "voter"
			}
			diag.Servers = append(diag.Servers, domain.RaftServerDiagnostic{
				ID:       string(srv.ID),
				Address:  string(srv.Address),
				Suffrage: suffrage,
			})
		}
	}

	s.populateClusterIdentity(ctx, diag)
	s.populateDesired(ctx, diag)
	s.populateKeyring(diag)
	diag.Tombstoned = s.tombstoneExists()

	return diag, nil
}

// parseStatUint decodes an unsigned hashicorp-raft stat value, returning 0 for
// an absent or unparsable entry (diagnostics-only, never load-bearing).
func parseStatUint(raw string) uint64 {
	value, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0
	}
	return value
}

// reapAfterOrDefault mirrors go-raft's desiredPeerReapThreshold: an explicit
// positive value wins, otherwise twice the termination grace period (60s when
// the grace is unset) is the no-contact age before reaping may act.
func reapAfterOrDefault(grace, configured time.Duration) time.Duration {
	if configured > 0 {
		return configured
	}
	if grace <= 0 {
		grace = 60 * time.Second
	}
	return 2 * grace
}

// populateClusterIdentity reads the stable cluster ID and generation from the
// versioned Secret (preferred) with a local-file fallback.
func (s *RaftStore) populateClusterIdentity(ctx context.Context, diag *domain.RaftDiagnostics) {
	if store, ok := s.provider.(keyring.Store); ok {
		if _, identity, err := store.LoadKeyring(ctx); err == nil {
			diag.ClusterID = identity.ClusterID
			diag.Generation = identity.Generation
		}
	}
	if diag.ClusterID == "" && s.dir != "" {
		// #nosec G304 -- fixed cluster-id file under the configured data dir.
		if raw, err := os.ReadFile(filepath.Join(s.dir, "cluster-id")); err == nil {
			diag.ClusterID = string(raw)
		}
	}
}

// populateDesired resolves the live desired membership with a bounded context
// and records the last successful read/error.
func (s *RaftStore) populateDesired(ctx context.Context, diag *domain.RaftDiagnostics) {
	if s.desired != nil {
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		peers, generation, err := s.desired.ResolveDesiredPeers(probeCtx)
		s.diagMu.Lock()
		if err != nil {
			s.lastDesiredErr = err.Error()
		} else {
			s.lastDesiredErr = ""
			s.lastDesiredRead = time.Now()
			s.lastDesiredReplicas = len(peers)
			s.lastDesiredGeneration = generation
		}
		s.diagMu.Unlock()
	}
	s.diagMu.Lock()
	diag.DesiredReplicas = s.lastDesiredReplicas
	diag.DesiredGeneration = s.lastDesiredGeneration
	diag.DesiredLastError = s.lastDesiredErr
	if !s.lastDesiredRead.IsZero() {
		diag.DesiredLastReadAt = s.lastDesiredRead.UTC().Format(time.RFC3339)
	}
	s.diagMu.Unlock()
}

// populateKeyring copies the versioned keyring summary without any key
// material.
func (s *RaftStore) populateKeyring(diag *domain.RaftDiagnostics) {
	km := s.node.KeyringManager()
	if km == nil {
		diag.RecoverySource = s.recoverySource()
		return
	}
	diag.KeyringInstallError = km.InstallError()
	diag.KeyringDigest = km.InstalledDigest()
	kr := km.CurrentKeyring()
	if kr != nil {
		diag.KeyringTerm = kr.Term
		diag.KeyringIndex = kr.AppliedIndex
		diag.ActiveKeyID = kr.ActiveKeyID
		diag.KeyCount = len(kr.Keys)
		diag.KeyModes = keyringKeyModes(kr)
		diag.RotationPhase = string(kr.Phase())
		if presentation := kr.PresentationKey(); presentation != nil {
			diag.PresentationKeyID = presentation.ID
		}
	}
	diag.RecoverySource = s.recoverySource()
}

// keyringKeyModes summarizes every replicated key's PKI mode for diagnostics,
// suffixing a keyless trust-only anchor so the migration state is readable from
// GET /api/v1/status without exposing key material.
func keyringKeyModes(kr *keyring.TLSKeyring) []string {
	modes := make([]string, 0, len(kr.Keys))
	for _, key := range kr.Keys {
		if key == nil {
			continue
		}
		if key.TrustOnly {
			modes = append(modes, fmt.Sprintf("%s+trust-only", key.PKIMode))
			continue
		}
		modes = append(modes, key.PKIMode)
	}
	return modes
}

// recoverySource reports which durable source supplied the current keyring.
func (s *RaftStore) recoverySource() string {
	if s.tlsDir == "" {
		return ""
	}
	if _, err := os.Stat(filepath.Join(s.tlsDir, keyring.CacheFileName)); err == nil {
		return "local-cache"
	}
	if s.provider != nil {
		return "secret"
	}
	return ""
}

// tombstoneExists reports whether a removal tombstone is present.
func (s *RaftStore) tombstoneExists() bool {
	if s.dir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(s.dir, "removed.json"))
	return err == nil
}

// MinFollowerAppliedIndex returns the minimum applied index across followers.
func (s *RaftStore) MinFollowerAppliedIndex() uint64 {
	return s.node.MinFollowerAppliedIndex()
}

// AppliedIndex returns the FSM applied index.
func (s *RaftStore) AppliedIndex() uint64 {
	return s.node.AppliedIndex()
}

// NodeID returns the stable node ID.
func (s *RaftStore) NodeID() string {
	return s.node.NodeID()
}

// TLSProvider returns the dynamic TLS provider used by the Raft transport.
func (s *RaftStore) TLSProvider() *rafttransport.DynamicTLSProvider {
	return s.node.TLSProvider()
}

// KeyringManager returns the in-band TLS keyring manager.
func (s *RaftStore) KeyringManager() *keyring.Manager {
	return s.node.KeyringManager()
}

// ReadKeyring returns the replicated transport keyring from the FSM (nil when
// unset). Reads are served from the local FSM, so a follower observes the
// committed state without a leader round-trip.
func (s *RaftStore) ReadKeyring() (*keyring.TLSKeyring, error) {
	return s.node.ReadKeyring()
}

// ApplyKeyring commits a keyring through the Raft log (SysKindSetKeyring).
// Leader-only; apply errors are mapped to domain sentinels so callers branch on
// domain.ErrNotLeader / domain.ErrRaftTimeout instead of library errors.
func (s *RaftStore) ApplyKeyring(ctx context.Context, kr *keyring.TLSKeyring) (uint64, error) {
	index, err := s.node.ApplyKeyring(ctx, kr)
	if err != nil {
		return 0, mapApplyError(err)
	}
	return index, nil
}
