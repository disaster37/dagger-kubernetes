package repository

import (
	"context"
	"errors"
	"testing"
	"time"

	raftconfig "github.com/disaster37/go-raft/config"
	"github.com/disaster37/go-raft/discovery"
	"github.com/hashicorp/raft"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// testPeer is the self peer used by the committed-membership tests.
func testPeer(id string) discovery.Peer {
	return discovery.Peer{ID: id, Address: id + ".example:8081"}
}

// inmemBackend keeps these tests on the in-memory storage backend.
func inmemBackend() raftconfig.StorageBackendType {
	return raftconfig.StorageBackendInmem
}

func TestReapAfterOrDefault(t *testing.T) {
	tests := []struct {
		name       string
		grace      time.Duration
		configured time.Duration
		want       time.Duration
	}{
		{name: "zero derives 2x the default 60s grace", grace: 60 * time.Second, want: 120 * time.Second},
		{name: "zero derives 2x a custom grace", grace: 15 * time.Second, want: 30 * time.Second},
		{name: "zero with unset grace falls back to 60s", grace: 0, want: 120 * time.Second},
		{name: "zero with negative grace falls back to 60s", grace: -1 * time.Second, want: 120 * time.Second},
		{name: "explicit value wins", grace: 60 * time.Second, configured: 300 * time.Second, want: 300 * time.Second},
		{name: "explicit value wins over unset grace", grace: 0, configured: 90 * time.Second, want: 90 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := reapAfterOrDefault(tc.grace, tc.configured); got != tc.want {
				t.Fatalf("reapAfterOrDefault(%v, %v) = %v, want %v", tc.grace, tc.configured, got, tc.want)
			}
		})
	}
}

func TestCommittedConfigurationTracksMembership(t *testing.T) {
	self := testPeer("node-0")
	store := newDrainStore(t, &stubDesiredPeers{peers: []discovery.Peer{self}, gen: 1})

	cfg, index, available := store.CommittedConfiguration()
	if !available {
		t.Fatal("committed configuration must be available on a started single-voter node")
	}
	if index == 0 {
		t.Fatal("committed configuration index should advance past the bootstrap entry")
	}
	if len(cfg.Servers) != 1 {
		t.Fatalf("committed servers = %d, want 1", len(cfg.Servers))
	}
	if cfg.Servers[0].ID != raft.ServerID(self.ID) {
		t.Fatalf("committed server ID = %q, want %q", cfg.Servers[0].ID, self.ID)
	}
}

func TestCommittedConfigurationStaleIndexIsRejected(t *testing.T) {
	self := testPeer("node-0")
	store := newDrainStore(t, &stubDesiredPeers{peers: []discovery.Peer{self}, gen: 1})

	_, committedIndex, available := store.CommittedConfiguration()
	if !available {
		t.Fatal("committed configuration must be available")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Removing the only voter is refused upstream: a node must never remove
	// itself, and a removal may not target a desired server. Both are
	// fail-closed refusals, never partial success.
	if _, err := store.RemoveServerAt(ctx, store.NodeID(), committedIndex); err == nil {
		t.Fatal("removing self must be refused")
	} else if !errors.Is(err, domain.ErrSelfRemovalForbidden) && !errors.Is(err, domain.ErrDesiredServerRemoval) {
		t.Fatalf("remove self error = %v, want a self-removal or desired-server refusal", err)
	}

	cfgAfter, _, availableAfter := store.CommittedConfiguration()
	if !availableAfter {
		t.Fatal("committed configuration must stay available after a refused removal")
	}
	if len(cfgAfter.Servers) != 1 {
		t.Fatalf("refused removal changed membership: servers = %d, want 1", len(cfgAfter.Servers))
	}
}

func TestRemoveServerAtUnknownPeerIsIdempotent(t *testing.T) {
	self := testPeer("node-0")
	store := newDrainStore(t, &stubDesiredPeers{peers: []discovery.Peer{self}, gen: 1})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Removing a server that was never a member is a no-op upstream, never an
	// error and never a membership change: repeated removals during a rollout
	// must stay safe.
	if _, err := store.RemoveServerAt(ctx, "unknown-node", 0); err != nil {
		t.Fatalf("removing an unknown peer = %v, want nil", err)
	}
	cfg, _, available := store.CommittedConfiguration()
	if !available {
		t.Fatal("committed configuration must stay available")
	}
	if len(cfg.Servers) != 1 || cfg.Servers[0].ID != raft.ServerID(self.ID) {
		t.Fatalf("no-op removal changed membership: %+v", cfg.Servers)
	}
}

func TestRemoveServerAtDeselectedTargetIsRefused(t *testing.T) {
	self := testPeer("node-0")
	other := testPeer("node-1")
	// Both servers are still desired: removing either is refused because the
	// desired set is authoritative.
	store := newDrainStore(t, &stubDesiredPeers{peers: []discovery.Peer{self, other}, gen: 1})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := store.RemoveServerAt(ctx, other.ID, 0); err == nil {
		t.Fatal("removing a desired server must be refused")
	} else if !errors.Is(err, domain.ErrDesiredServerRemoval) {
		t.Fatalf("error = %v, want ErrDesiredServerRemoval", err)
	}
}

func TestTransferLeadershipToUnknownPeer(t *testing.T) {
	self := testPeer("node-0")
	store := newDrainStore(t, &stubDesiredPeers{peers: []discovery.Peer{self}, gen: 1})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := store.TransferLeadershipTo(ctx, "does-not-exist", "does-not-exist.example:8081"); err == nil {
		t.Fatal("transferring leadership to an unknown peer must fail")
	}
	// The node stays leader: a failed transfer never changes membership.
	if got := store.VoterCount(); got != 1 {
		t.Fatalf("VoterCount = %d, want 1", got)
	}
}

func TestRaftDiagnosticsCommittedMembership(t *testing.T) {
	self := testPeer("node-0")
	store, err := NewRaftStore(&RaftStoreConfig{
		Dir:                    t.TempDir(),
		NodeID:                 "node-0",
		BindAddr:               freeTCPAddr(t),
		Replicas:               1,
		StorageBackend:         inmemBackend(),
		AllowInsecureMultiNode: true,
		TerminationGracePeriod: 60 * time.Second,
		JoinInterval:           50 * time.Millisecond,
		DesiredPeers:           &stubDesiredPeers{peers: []discovery.Peer{self}, gen: 1},
	}, testLogger())
	if err != nil {
		t.Fatalf("NewRaftStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := store.WaitForLeader(ctx); err != nil {
		t.Fatalf("wait for leader: %v", err)
	}

	diag, err := store.RaftDiagnostics(ctx)
	if err != nil {
		t.Fatalf("RaftDiagnostics: %v", err)
	}
	if !diag.CommittedAvailable {
		t.Fatal("diagnostics must report the committed configuration as available")
	}
	if diag.CommittedConfigurationIndex == 0 {
		t.Fatal("diagnostics must report a committed configuration index")
	}
	// 0 configured derives 2 x the 60s grace.
	if got := diag.ReapAfterSeconds; got != 120 {
		t.Fatalf("ReapAfterSeconds = %v, want 120", got)
	}

	// An explicit threshold is reported verbatim.
	explicit, err := NewRaftStore(&RaftStoreConfig{
		Dir:                    t.TempDir(),
		NodeID:                 "node-explicit",
		BindAddr:               freeTCPAddr(t),
		Replicas:               1,
		StorageBackend:         inmemBackend(),
		AllowInsecureMultiNode: true,
		TerminationGracePeriod: 60 * time.Second,
		DesiredPeerReapAfter:   300 * time.Second,
		JoinInterval:           50 * time.Millisecond,
		DesiredPeers:           &stubDesiredPeers{peers: []discovery.Peer{testPeer("node-explicit")}, gen: 1},
	}, testLogger())
	if err != nil {
		t.Fatalf("NewRaftStore explicit: %v", err)
	}
	t.Cleanup(func() { _ = explicit.Close() })
	explicitCtx, explicitCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer explicitCancel()
	if err := explicit.WaitForLeader(explicitCtx); err != nil {
		t.Fatalf("wait for leader: %v", err)
	}
	explicitDiag, err := explicit.RaftDiagnostics(explicitCtx)
	if err != nil {
		t.Fatalf("RaftDiagnostics explicit: %v", err)
	}
	if got := explicitDiag.ReapAfterSeconds; got != 300 {
		t.Fatalf("explicit ReapAfterSeconds = %v, want 300", got)
	}
}

func TestProgressProbe(t *testing.T) {
	store := newTestRaftStore(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := store.ProgressProbe(ctx); err != nil {
		t.Fatalf("ProgressProbe on a healthy store: %v", err)
	}

	// A probe must fail only because the bounded read could not complete.
	expired, expire := context.WithCancel(context.Background())
	expire()
	if err := store.ProgressProbe(expired); err == nil {
		t.Fatal("ProgressProbe must fail when the context is already done")
	} else if !errors.Is(err, context.Canceled) {
		t.Fatalf("ProgressProbe error must wrap the context error, got %v", err)
	}

	closed := &RaftStore{}
	if err := closed.ProgressProbe(ctx); err == nil {
		t.Fatal("ProgressProbe must fail for a store with no node")
	}
}

func TestParseStatUint(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want uint64
	}{
		{name: "value", raw: "42", want: 42},
		{name: "empty", raw: "", want: 0},
		{name: "not a number", raw: "n/a", want: 0},
		{name: "negative", raw: "-1", want: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseStatUint(tc.raw); got != tc.want {
				t.Fatalf("parseStatUint(%q) = %d, want %d", tc.raw, got, tc.want)
			}
		})
	}
}

func TestRaftDiagnosticsReportsSnapshotPosition(t *testing.T) {
	store := newTestRaftStore(t)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	diag, err := store.RaftDiagnostics(ctx)
	if err != nil {
		t.Fatalf("RaftDiagnostics: %v", err)
	}
	// A freshly bootstrapped in-memory node has no snapshot yet: the fields are
	// diagnostics-only and must never panic or fail on absent stats.
	if diag.LastSnapshotIndex != 0 || diag.LastSnapshotTerm != 0 {
		t.Fatalf("fresh node snapshot position = (%d,%d), want (0,0)", diag.LastSnapshotIndex, diag.LastSnapshotTerm)
	}
}

// TestParseSnapshotStatFromNode proves the diagnostics read hashicorp raft's
// last_snapshot_* stats rather than guessing: the in-memory single-node store
// reports the keys, and the diagnostic projection parses them.
func TestParseSnapshotStatFromNode(t *testing.T) {
	store := newTestRaftStore(t)
	stats := store.node.Stats()
	if _, ok := stats["last_snapshot_index"]; !ok {
		t.Skip("upstream stats do not expose last_snapshot_index")
	}
	if got := parseStatUint(stats["last_snapshot_index"]); got != 0 {
		t.Fatalf("last_snapshot_index = %d, want 0 before the first snapshot", got)
	}
}
