package main

import (
	"context"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/observ"
)

// TestSyncCASecretLoopNeverWritesRaftKeyringSecret proves the downstream loop
// no longer writes the Raft CA/keyring Secret. The upstream versioned
// SecretBootstrapProvider is the only writer, so a STAGED keyring can never be
// overwritten with an old active key by this loop.
func TestSyncCASecretLoopNeverWritesRaftKeyringSecret(t *testing.T) {
	clientset := fake.NewSimpleClientset()
	store := newRaftStoreForTest(t)
	cfg := &domain.Config{}
	cfg.Raft.Namespace = "ns"
	cfg.Raft.TLS.CASecret = "raft-ca"
	cfg.CA.MintingCASecret = ""
	cfg.CA.MintingCAConfigMap = ""

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		syncCASecretLoop(ctx, cfg, clientset, store, nil, make(chan struct{}), observ.NewTestLogger())
		close(done)
	}()

	// Give the immediate pass and a notify wake-up time to run.
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("syncCASecretLoop did not return after cancel")
	}

	if _, err := clientset.CoreV1().Secrets("ns").Get(context.Background(), "raft-ca", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("syncCASecretLoop must not write the Raft CA Secret; get err = %v", err)
	}
}
