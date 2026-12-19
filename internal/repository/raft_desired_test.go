package repository

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/disaster37/go-raft/discovery"
	"github.com/disaster37/go-raft/keyring"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func desiredPeerStatefulSet(name, namespace string, replicas int32, generation int64) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Generation: generation},
		Spec:       appsv1.StatefulSetSpec{Replicas: &replicas},
	}
}

func TestBuildDesiredPeerResolverRequiresCoordinates(t *testing.T) {
	client := fake.NewSimpleClientset()
	cases := []struct {
		name string
		cfg  *RaftStoreConfig
	}{
		{"no clientset", &RaftStoreConfig{StatefulSetName: "sts", HeadlessService: "headless", Namespace: "ns", RaftPort: 8081}},
		{"no statefulset", &RaftStoreConfig{Clientset: client, HeadlessService: "headless", Namespace: "ns", RaftPort: 8081}},
		{"no headless", &RaftStoreConfig{Clientset: client, StatefulSetName: "sts", Namespace: "ns", RaftPort: 8081}},
		{"no namespace", &RaftStoreConfig{Clientset: client, StatefulSetName: "sts", HeadlessService: "headless", RaftPort: 8081}},
		{"no port", &RaftStoreConfig{Clientset: client, StatefulSetName: "sts", HeadlessService: "headless", Namespace: "ns"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := buildDesiredPeerResolver(tc.cfg); got != nil {
				t.Fatalf("resolver = %#v, want nil", got)
			}
		})
	}
}

func TestDesiredPeerResolverLiveReplicas(t *testing.T) {
	client := fake.NewSimpleClientset(desiredPeerStatefulSet("supervisor", "ns", 3, 7))
	cfg := &RaftStoreConfig{
		Clientset:       client,
		StatefulSetName: "supervisor",
		HeadlessService: "supervisor-headless",
		Namespace:       "ns",
		ClusterDomain:   "cluster.local",
		RaftPort:        8081,
	}
	resolver := buildDesiredPeerResolver(cfg)
	if resolver == nil {
		t.Fatal("resolver is nil")
	}
	peers, generation, err := resolver.ResolveDesiredPeers(context.Background())
	if err != nil {
		t.Fatalf("ResolveDesiredPeers: %v", err)
	}
	if generation != 7 {
		t.Fatalf("generation = %d, want 7", generation)
	}
	if len(peers) != 3 {
		t.Fatalf("peers = %d, want 3", len(peers))
	}
	for i, peer := range peers {
		wantID := fmt.Sprintf("supervisor-%d", i)
		if peer.ID != wantID {
			t.Fatalf("peer[%d].ID = %q, want %q", i, peer.ID, wantID)
		}
		wantAddr := fmt.Sprintf("%s.supervisor-headless.ns.svc.cluster.local:8081", wantID)
		if peer.Address != wantAddr {
			t.Fatalf("peer[%d].Address = %q, want %q", i, peer.Address, wantAddr)
		}
	}
}

func TestDesiredPeerResolverAPIFailureDoesNotShrink(t *testing.T) {
	client := fake.NewSimpleClientset(desiredPeerStatefulSet("supervisor", "ns", 3, 7))
	client.PrependReactor("get", "statefulsets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})
	cfg := &RaftStoreConfig{
		Clientset:       client,
		StatefulSetName: "supervisor",
		HeadlessService: "supervisor-headless",
		Namespace:       "ns",
		ClusterDomain:   "cluster.local",
		RaftPort:        8081,
	}
	resolver := buildDesiredPeerResolver(cfg)
	peers, _, err := resolver.ResolveDesiredPeers(context.Background())
	if err == nil {
		t.Fatal("API failure must return an error")
	}
	if len(peers) != 0 {
		t.Fatalf("API failure returned %d peers; must not shrink", len(peers))
	}
}

func TestBuildBootstrapProviderImplementsAllOptionalInterfaces(t *testing.T) {
	cfg := &RaftStoreConfig{
		Clientset:       fake.NewSimpleClientset(),
		Namespace:       "ns",
		CASecret:        "raft-ca",
		TLSDir:          t.TempDir(),
		CAValidity:      24 * time.Hour,
		PKIMode:         "self-signed",
		TLSOrganization: "test-org",
	}
	provider := buildBootstrapProvider(cfg, testLogger())
	if provider == nil {
		t.Fatal("provider is nil")
	}
	if _, ok := provider.(keyring.Store); !ok {
		t.Fatal("provider does not implement keyring.Store")
	}
	if _, ok := provider.(keyring.RotationPublisher); !ok {
		t.Fatal("provider does not implement keyring.RotationPublisher")
	}
}

// TestManualPEMDisablesInBandRotation proves the companion plan Task 1 rule:
// any manual PEM path turns off in-band keyring rotation so external renewal
// (cert-manager) never races the rotator.
func TestManualPEMDisablesInBandRotation(t *testing.T) {
	cases := []struct {
		name string
		cfg  RaftStoreConfig
		want bool
	}{
		{"no manual paths", RaftStoreConfig{}, false},
		{"ca only", RaftStoreConfig{CACertPath: "/ca.crt"}, true},
		{"cert only", RaftStoreConfig{CertPath: "/node.crt"}, true},
		{"key only", RaftStoreConfig{KeyPath: "/node.key"}, true},
		{"all three", RaftStoreConfig{CACertPath: "/ca.crt", CertPath: "/node.crt", KeyPath: "/node.key"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.manualPEMEnabled(); got != tc.want {
				t.Fatalf("manualPEMEnabled = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDesiredPeerReapAfterAppliedPostAdapter(t *testing.T) {
	// The upstream DaggerKubernetesConfig adapter exposes no field for the
	// desired-peer reap threshold, so NewRaftStore must set it after the
	// adapter. The diagnostics snapshot reports the effective value, which is
	// the only observable proof of the wiring.
	tests := []struct {
		name       string
		grace      time.Duration
		configured time.Duration
		want       float64
	}{
		{name: "unset derives 2x grace", grace: 60 * time.Second, want: 120},
		{name: "explicit value wins", grace: 60 * time.Second, configured: 300 * time.Second, want: 300},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store, err := NewRaftStore(&RaftStoreConfig{
				Dir:                    t.TempDir(),
				NodeID:                 "node-0",
				BindAddr:               freeTCPAddr(t),
				Replicas:               1,
				StorageBackend:         inmemBackend(),
				AllowInsecureMultiNode: true,
				TerminationGracePeriod: tc.grace,
				DesiredPeerReapAfter:   tc.configured,
				JoinInterval:           50 * time.Millisecond,
				DesiredPeers:           &stubDesiredPeers{peers: []discovery.Peer{testPeer("node-0")}, gen: 1},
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
			if diag.ReapAfterSeconds != tc.want {
				t.Fatalf("reap_after_seconds = %v, want %v", diag.ReapAfterSeconds, tc.want)
			}
		})
	}
}
