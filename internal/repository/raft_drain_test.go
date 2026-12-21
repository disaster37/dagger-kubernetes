package repository

import (
	"context"
	"sync"
	"testing"
	"time"

	raftconfig "github.com/disaster37/go-raft/config"
	"github.com/disaster37/go-raft/discovery"
)

type stubDesiredPeers struct {
	mu    sync.RWMutex
	peers []discovery.Peer
	gen   int64
	err   error
}

func (s *stubDesiredPeers) ResolveDesiredPeers(context.Context) ([]discovery.Peer, int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.peers, s.gen, s.err
}

func (s *stubDesiredPeers) setPeers(peers []discovery.Peer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.peers = peers
}

func (s *stubDesiredPeers) setError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func newDrainStore(t *testing.T, desired *stubDesiredPeers) *RaftStore {
	t.Helper()
	store, err := NewRaftStore(&RaftStoreConfig{
		Dir:                    t.TempDir(),
		NodeID:                 "node-0",
		BindAddr:               freeTCPAddr(t),
		Replicas:               1,
		StorageBackend:         raftconfig.StorageBackendInmem,
		AllowInsecureMultiNode: true,
		TerminationGracePeriod: 300 * time.Millisecond,
		JoinInterval:           50 * time.Millisecond,
		DesiredPeers:           desired,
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
	return store
}

func TestDrainForShutdownRestartKeepsMembership(t *testing.T) {
	self := discovery.Peer{ID: "node-0", Address: "node-0.example:8081"}
	desired := &stubDesiredPeers{peers: []discovery.Peer{self}, gen: 1}
	store := newDrainStore(t, desired)

	cfgBefore, err := store.GetConfiguration()
	if err != nil {
		t.Fatalf("GetConfiguration before: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	mode, err := store.DrainForShutdown(ctx)
	if err != nil {
		t.Fatalf("DrainForShutdown: %v", err)
	}
	if string(mode) != "restart" {
		t.Fatalf("mode = %s, want restart", mode)
	}
	cfgAfter, err := store.GetConfiguration()
	if err != nil {
		t.Fatalf("GetConfiguration after: %v", err)
	}
	if len(cfgAfter.Servers) != len(cfgBefore.Servers) {
		t.Fatalf("ordinary restart changed membership: before=%d after=%d", len(cfgBefore.Servers), len(cfgAfter.Servers))
	}
	diag, err := store.RaftDiagnostics(context.Background())
	if err != nil {
		t.Fatalf("RaftDiagnostics: %v", err)
	}
	if !diag.Draining {
		t.Fatal("diagnostics should report draining after drain start")
	}
}

func TestDrainForShutdownScaleDownTimesOutWithoutLeave(t *testing.T) {
	self := discovery.Peer{ID: "node-0", Address: "node-0.example:8081"}
	other := discovery.Peer{ID: "other-0", Address: "other-0.example:8081"}
	desired := &stubDesiredPeers{peers: []discovery.Peer{self}, gen: 2}
	store := newDrainStore(t, desired)
	desired.setPeers([]discovery.Peer{other})

	cfgBefore, cfgErr := store.GetConfiguration()
	if cfgErr != nil {
		t.Fatalf("GetConfiguration before: %v", cfgErr)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	mode, err := store.DrainForShutdown(ctx)
	if err == nil {
		t.Fatalf("drain should time out waiting for committed removal, mode=%s", mode)
	}
	if !store.draining.Load() {
		t.Fatal("drain state must stay terminal after an error")
	}
	// Upstream issue #4 regression guard: a scale-down never removes itself
	// locally, so the voter set is byte-identical when the drain times out.
	cfgAfter, cfgErr := store.GetConfiguration()
	if cfgErr != nil {
		t.Fatalf("GetConfiguration after: %v", cfgErr)
	}
	if len(cfgAfter.Servers) != len(cfgBefore.Servers) {
		t.Fatalf("timed-out drain changed membership: before=%d after=%d", len(cfgBefore.Servers), len(cfgAfter.Servers))
	}
	for i := range cfgBefore.Servers {
		if cfgBefore.Servers[i].ID != cfgAfter.Servers[i].ID || cfgBefore.Servers[i].Address != cfgAfter.Servers[i].Address {
			t.Fatalf("timed-out drain changed server %d: before=%+v after=%+v", i, cfgBefore.Servers[i], cfgAfter.Servers[i])
		}
	}
}

func TestDesiredStateAPIErrorIsReported(t *testing.T) {
	self := discovery.Peer{ID: "node-0", Address: "node-0.example:8081"}
	desired := &stubDesiredPeers{peers: []discovery.Peer{self}}
	store := newDrainStore(t, desired)
	desired.setError(context.DeadlineExceeded)
	replicas, generation, peers, err := store.DesiredState(context.Background())
	if err == nil {
		t.Fatal("DesiredState must return the API error")
	}
	if replicas != 0 || generation != 0 || len(peers) != 0 {
		t.Fatalf("API error produced replicas=%d generation=%d peers=%d; must not shrink", replicas, generation, len(peers))
	}
	diag, diagErr := store.RaftDiagnostics(context.Background())
	if diagErr != nil {
		t.Fatalf("RaftDiagnostics: %v", diagErr)
	}
	if diag.DesiredLastError == "" {
		t.Fatal("diagnostics should record the last desired-read error")
	}
}

func TestVoterCount(t *testing.T) {
	self := discovery.Peer{ID: "node-0", Address: "node-0.example:8081"}
	desired := &stubDesiredPeers{peers: []discovery.Peer{self}, gen: 1}
	store := newDrainStore(t, desired)

	if got := store.VoterCount(); got != 1 {
		t.Fatalf("VoterCount = %d, want 1 (single-node voter)", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := store.DrainForShutdown(ctx); err != nil {
		t.Fatalf("DrainForShutdown: %v", err)
	}
	if got := store.VoterCount(); got != 1 {
		t.Fatalf("VoterCount after restart drain = %d, want 1 (restart never changes voters)", got)
	}
}
