package repository

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	raftconfig "github.com/disaster37/go-raft/config"
	"github.com/disaster37/go-raft/keyring"
	"github.com/disaster37/go-raft/storage"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// seedSharedCAKeyring commits a settled Term=1 shared-ca keyring through the
// leader and waits until every store reads it. It reproduces the pre-upgrade
// state of a cluster installed with raft.tls.pki_mode=shared-ca.
func seedSharedCAKeyring(t *testing.T, stores []*RaftStore) {
	t.Helper()
	leader := findLeader(t, stores)
	key, err := keyring.GenerateTLSKeyWithGoca(raftconfig.PKIModeSharedCA, "legacy-raft-ca", "dagger-kubernetes-raft", nil, nil, 24*time.Hour, nil, time.Now())
	if err != nil {
		t.Fatalf("generate shared-ca key: %v", err)
	}
	kr := &keyring.TLSKeyring{Keys: []*keyring.TLSKey{key}, ActiveKeyID: key.ID, Term: 1}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := leader.ApplyKeyring(ctx, kr); err != nil {
		t.Fatalf("seed shared-ca keyring: %v", err)
	}
	waitForEveryStore(t, stores, "seeded shared-ca keyring", 60*time.Second, func(got *keyring.TLSKeyring) bool {
		return got != nil && len(got.Keys) == 1 && got.Keys[0].ID == key.ID
	})
}

// newMigrationMigrator builds a migrator in the post-upgrade self-signed mode
// against one store, mirroring a pod rolled by a pkiMode-only Helm change. A nil
// sealer stands for a cluster without at-rest sealing.
func newMigrationMigrator(store keyringApplier, sealer storage.Sealer) *PKIModeMigrator {
	return NewPKIModeMigrator(&PKIModeMigratorConfig{
		Store:         store,
		Mode:          raftconfig.PKIModeSelfSigned,
		Sealer:        sealer,
		CommonName:    "node-0",
		Organization:  "dagger-kubernetes-raft",
		DNSNames:      []string{"node-0.test-headless.test-ns.svc"},
		Validity:      time.Hour,
		CheckInterval: 50 * time.Millisecond,
		Logger:        testLogger(),
	})
}

// migrationKeyringRecorder captures the exact write without reading mutable
// cluster state after the upstream rotator may have advanced it.
type migrationKeyringRecorder struct {
	keyringApplier
	applied *keyring.TLSKeyring
}

func (r *migrationKeyringRecorder) ApplyKeyring(ctx context.Context, kr *keyring.TLSKeyring) (uint64, error) {
	index, err := r.keyringApplier.ApplyKeyring(ctx, kr)
	if err == nil {
		r.applied = kr.Clone()
	}
	return index, err
}

// TestPKIModeMigrationInjectsLegacyCAAnchor proves the single migration write on
// a real TLS cluster: the legacy CA lands in the Raft FSM keyring as a keyless
// trust-only anchor, the self-signed key is pending and presents, replication
// keeps working across the mixed-mode trust view, and the diagnostics expose the
// modes without key material (ADR-084).
//
// Keyring rotation is off for this cluster so nothing advances the phase and the
// STAGED assertion is deterministic; phase progression is covered by
// TestPKIModeMigrationSettlesViaUpstreamRotator.
func TestPKIModeMigrationInjectsLegacyCAAnchor(t *testing.T) {
	stores := newRaftCluster(t, 1, true)
	seedSharedCAKeyring(t, stores)
	leader := stores[0]
	legacy, err := leader.ReadKeyring()
	if err != nil {
		t.Fatalf("ReadKeyring before migration: %v", err)
	}
	legacyActive := legacy.GetActive()
	if legacyActive == nil {
		t.Fatal("legacy keyring has no active key")
	}
	legacyActiveID := legacyActive.ID

	if err := newMigrationMigrator(leader, nil).MigrateOnce(context.Background()); err != nil {
		t.Fatalf("MigrateOnce: %v", err)
	}

	staged := waitForEveryStore(t, stores, "staged migration keyring", 30*time.Second, func(kr *keyring.TLSKeyring) bool {
		return kr != nil && len(kr.Keys) == 2 && kr.Phase() == keyring.PhaseStaged
	})
	anchor := staged.GetActive()
	if anchor == nil || !anchor.TrustOnly {
		t.Fatalf("active key is not the trust-only anchor: %+v", anchor)
	}
	if anchor.KeyPEM != "" {
		t.Fatalf("trust-only anchor carries a private key: %q", anchor.KeyPEM)
	}
	if anchor.PKIMode != string(raftconfig.PKIModeSharedCA) {
		t.Fatalf("anchor pki_mode = %q, want shared-ca", anchor.PKIMode)
	}
	// The injection must not trigger an early active-key connection swap.
	if staged.ActiveKeyID != legacyActiveID || anchor.ID != legacyActiveID {
		t.Fatalf("staged active key id = %q, anchor id = %q, want legacy %q", staged.ActiveKeyID, anchor.ID, legacyActiveID)
	}
	pending := staged.PendingKey()
	if pending == nil || pending.PKIMode != string(raftconfig.PKIModeSelfSigned) || pending.KeyPEM == "" {
		t.Fatalf("pending key is not a self-signed key with a private key: %+v", pending)
	}
	if staged.PresentationKey() != pending {
		t.Fatal("presentation key is not the pending self-signed key")
	}
	if staged.Term != 2 {
		t.Fatalf("staged keyring term = %d, want 2 (one term above the shared-ca keyring)", staged.Term)
	}

	// Replication is one TLS dial per peer, so a write that commits after the
	// injection proves the mixed-mode trust view (CA pool + pinned self-signed)
	// keeps the transport working.
	cmd := mustCommand(t, kindSetMeta, cmdSetMeta{Key: "migration-probe", Value: "ok"})
	if err := leader.apply(cmd); err != nil {
		t.Fatalf("apply during mixed-mode keyring: %v", err)
	}

	// The diagnostics prove the shape without exposing key material.
	diag, err := leader.RaftDiagnostics(context.Background())
	if err != nil {
		t.Fatalf("RaftDiagnostics: %v", err)
	}
	if diag.KeyCount != 2 {
		t.Fatalf("diagnostics key_count = %d, want 2", diag.KeyCount)
	}
	if diag.RotationPhase != string(keyring.PhaseStaged) {
		t.Fatalf("diagnostics rotation_phase = %q, want staged", diag.RotationPhase)
	}
	if got, want := fmt.Sprintf("%v", diag.KeyModes), "[shared-ca+trust-only self-signed]"; got != want {
		t.Fatalf("diagnostics key_modes = %q, want %q", got, want)
	}
	if diag.KeyringInstallError != "" {
		t.Fatalf("diagnostics keyring_install_error = %q, want empty", diag.KeyringInstallError)
	}

	// Re-running on the staged keyring is a no-op: an upstream rotation owns
	// every later phase.
	if err := newMigrationMigrator(leader, nil).MigrateOnce(context.Background()); err != nil {
		t.Fatalf("MigrateOnce on the staged keyring: %v", err)
	}
	again, err := leader.ReadKeyring()
	if err != nil {
		t.Fatalf("ReadKeyring after the staged re-run: %v", err)
	}
	if again.Term != staged.Term || again.ActiveKeyID != staged.ActiveKeyID {
		t.Fatalf("staged re-run changed the keyring: term %d -> %d", staged.Term, again.Term)
	}
}

// TestPKIModeMigrationSettlesViaUpstreamRotator proves the migration hand-over
// completes without any downstream phase logic: after the single injection the
// upstream keyring.PhasedRotator activates the pending self-signed key and prunes
// the legacy-CA anchor, so every store settles on the same self-signed keyring
// (ADR-071/ADR-084).
func TestPKIModeMigrationSettlesViaUpstreamRotator(t *testing.T) {
	const encryptionKey = "0123456789abcdef0123456789abcdef"
	// The rotation-enabled helper cluster keeps its rotator on the pre-upgrade
	// shared-ca mode, which is how the seeded keyring was produced.
	stores := newRaftClusterOpts(t, 3, true, true)
	waitForClusterSettled(t, stores, 3)
	leader := findLeader(t, stores)
	seeded := waitForEveryStore(t, stores, "seeded shared-ca keyring", 60*time.Second, func(kr *keyring.TLSKeyring) bool {
		return kr != nil && len(kr.Keys) == 1 && kr.Keys[0].PKIMode == string(raftconfig.PKIModeSharedCA)
	})
	seededActive := seeded.GetActive()
	if seededActive == nil {
		t.Fatal("seeded keyring has no active key")
	}
	legacyActiveID := seededActive.ID

	sealer, err := DeriveSealer(encryptionKey)
	if err != nil {
		t.Fatalf("DeriveSealer: %v", err)
	}
	recorder := &migrationKeyringRecorder{keyringApplier: leader}
	if err := newMigrationMigrator(recorder, sealer).MigrateOnce(context.Background()); err != nil {
		t.Fatalf("MigrateOnce: %v", err)
	}
	if recorder.applied == nil {
		t.Fatal("migration did not apply a keyring")
	}
	if recorder.applied.ActiveKeyID != legacyActiveID {
		t.Fatalf("staged ActiveKeyID = %q, want legacy %q", recorder.applied.ActiveKeyID, legacyActiveID)
	}

	// Cross-mode dials: replication is one TLS dial per peer, so a write that
	// reaches every follower proves CA-signed and pinned self-signed peers trust
	// each other while both anchors are live.
	cmd := mustCommand(t, kindSetMeta, cmdSetMeta{Key: "migration-probe", Value: "ok"})
	committed := false
	for attempt := 0; attempt < 10 && !committed; attempt++ {
		// A leadership change is legitimate during the migration window.
		leader = findLeader(t, stores)
		if err := leader.apply(cmd); err != nil {
			if errors.Is(err, domain.ErrNotLeader) {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			t.Fatalf("apply during the migration window: %v", err)
		}
		committed = true
	}
	if !committed {
		t.Fatal("apply never committed during the migration window")
	}
	for _, s := range stores {
		waitForMetaValue(t, s, "migration-probe", "ok")
	}

	// Each store must reach the settled single-self-signed shape on its own (a
	// pod may legitimately be one phase behind its peers), then all three must
	// agree on the same committed keyring: the FSM is the authority.
	settled := waitForEveryStore(t, stores, "settled self-signed keyring", 180*time.Second, func(kr *keyring.TLSKeyring) bool {
		return kr != nil && len(kr.Keys) == 1 && kr.Keys[0].PKIMode == string(raftconfig.PKIModeSelfSigned)
	})
	active := settled.GetActive()
	if active == nil {
		t.Fatal("settled keyring has no active key")
	}
	if active.KeyPEM == "" {
		t.Fatalf("settled keyring key %q lost its private key", active.ID)
	}
	want, err := settled.CanonicalDigest("migration-cluster")
	if err != nil {
		t.Fatalf("CanonicalDigest: %v", err)
	}
	for i, s := range stores {
		kr, err := s.ReadKeyring()
		if err != nil {
			t.Fatalf("node-%d ReadKeyring: %v", i, err)
		}
		got, err := kr.CanonicalDigest("migration-cluster")
		if err != nil {
			t.Fatalf("node-%d CanonicalDigest: %v", i, err)
		}
		if got != want {
			t.Fatalf("node-%d keyring digest = %s, want %s", i, got, want)
		}
	}

	// Idempotency: re-running on the settled keyring does not move it back or
	// below the committed version.
	currentLeader := findLeader(t, stores)
	if err := newMigrationMigrator(currentLeader, sealer).MigrateOnce(context.Background()); err != nil {
		t.Fatalf("MigrateOnce on the settled keyring: %v", err)
	}
	after, err := currentLeader.ReadKeyring()
	if err != nil {
		t.Fatalf("ReadKeyring after the settled re-run: %v", err)
	}
	if after != nil && len(after.Keys) == 2 && after.GetActive() != nil && after.GetActive().TrustOnly {
		t.Fatal("the settled re-run re-injected the legacy CA anchor")
	}
}

// waitForEveryStore polls until every store's replicated keyring satisfies pred
// at the same (term, active key) and returns that keyring.
func waitForEveryStore(t *testing.T, stores []*RaftStore, what string, timeout time.Duration, pred func(*keyring.TLSKeyring) bool) *keyring.TLSKeyring {
	t.Helper()
	deadline := time.Now().Add(timeout)
	last := "no keyring observed"
	for time.Now().Before(deadline) {
		var agreed *keyring.TLSKeyring
		for i, s := range stores {
			kr, err := s.ReadKeyring()
			if err != nil || !pred(kr) {
				last = fmt.Sprintf("node-%d keyring not in the expected shape", i)
				agreed = nil
				break
			}
			if agreed == nil {
				agreed = kr
				continue
			}
			if agreed.Term != kr.Term || agreed.ActiveKeyID != kr.ActiveKeyID {
				last = fmt.Sprintf("node-%d disagrees on term/active key", i)
				agreed = nil
				break
			}
		}
		if agreed != nil {
			return agreed
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s never converged on every store (%s)", what, last)
	return nil
}
