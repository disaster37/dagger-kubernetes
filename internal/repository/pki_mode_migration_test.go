package repository

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"sync/atomic"
	"testing"
	"time"

	raftconfig "github.com/disaster37/go-raft/config"
	"github.com/disaster37/go-raft/keyring"
	"github.com/disaster37/go-raft/storage"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// stubKeyringApplier is an in-memory keyringApplier for the migrator tests.
type stubKeyringApplier struct {
	leader bool
	// readKeyring/readErr are returned by ReadKeyring.
	readKeyring *keyring.TLSKeyring
	readErr     error
	// applyErr is returned by ApplyKeyring.
	applyErr error
	// applied records every keyring committed through ApplyKeyring.
	applied []*keyring.TLSKeyring
	// reads counts ReadKeyring calls; it is atomic because the migrator loop
	// polls it from its own goroutine.
	reads atomic.Int64
}

func (s *stubKeyringApplier) IsLeader() bool { return s.leader }

func (s *stubKeyringApplier) ReadKeyring() (*keyring.TLSKeyring, error) {
	s.reads.Add(1)
	return s.readKeyring, s.readErr
}

// readCount returns the number of ReadKeyring calls observed so far.
func (s *stubKeyringApplier) readCount() int64 { return s.reads.Load() }

func (s *stubKeyringApplier) ApplyKeyring(_ context.Context, kr *keyring.TLSKeyring) (uint64, error) {
	if s.applyErr != nil {
		return 0, s.applyErr
	}
	s.applied = append(s.applied, kr)
	return 1, nil
}

// failingSealer fails every seal, so key generation errors out before any
// keyring is committed.
type failingSealer struct{}

func (failingSealer) Seal([]byte) (storage.EncryptedValue, error) {
	return storage.EncryptedValue{}, errors.New("seal failed")
}

func (failingSealer) Open(storage.EncryptedValue) ([]byte, error) {
	return nil, errors.New("open failed")
}

func (failingSealer) SealString(string) (string, error) { return "", errors.New("seal failed") }

func (failingSealer) OpenString(string) (string, error) { return "", errors.New("open failed") }

// newMigrationTestConfig returns a migrator config with a fixed clock and a
// discarding logger.
func newMigrationTestConfig(store keyringApplier) *PKIModeMigratorConfig {
	return &PKIModeMigratorConfig{
		Store:         store,
		Mode:          raftconfig.PKIModeSelfSigned,
		CommonName:    "dagger-kubernetes-supervisor-0",
		Organization:  "dagger-kubernetes-raft",
		DNSNames:      []string{"dagger-kubernetes-supervisor-0.dagger-kubernetes-headless.test-ns.svc"},
		IPAddrs:       []net.IP{net.ParseIP("127.0.0.1")},
		Validity:      time.Hour,
		CheckInterval: 10 * time.Millisecond,
		Logger:        testLogger(),
		Now:           func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) },
	}
}

// newSharedCAKeyring returns a settled Term=1 keyring holding one shared-ca key.
func newSharedCAKeyring(t *testing.T) *keyring.TLSKeyring {
	t.Helper()
	key, err := keyring.GenerateTLSKeyWithGoca(raftconfig.PKIModeSharedCA, "legacy-ca", "dagger-kubernetes-raft", nil, nil, 24*time.Hour, nil, time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("generate shared-ca key: %v", err)
	}
	return &keyring.TLSKeyring{Keys: []*keyring.TLSKey{key}, ActiveKeyID: key.ID, Term: 1}
}

// newSelfSignedKeyring returns a settled Term=1 keyring holding one self-signed
// key (the post-migration shape).
func newSelfSignedKeyring(t *testing.T) *keyring.TLSKeyring {
	t.Helper()
	key, err := keyring.GenerateTLSKeyWithGoca(raftconfig.PKIModeSelfSigned, "node-0", "dagger-kubernetes-raft", nil, nil, 24*time.Hour, nil, time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("generate self-signed key: %v", err)
	}
	return &keyring.TLSKeyring{Keys: []*keyring.TLSKey{key}, ActiveKeyID: key.ID, Term: 4}
}

// expiredCAPEM returns a CA certificate PEM that is not currently valid, so it
// cannot become a trust anchor.
func expiredCAPEM(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "expired-legacy-ca"},
		NotBefore:             time.Now().Add(-72 * time.Hour),
		NotAfter:              time.Now().Add(-24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestPKIModeMigratorMigrateOnce(t *testing.T) {
	tests := []struct {
		name string
		// setup mutates the config before the migrator is built, so a per-case
		// mode or sealer can be exercised.
		setup func(*PKIModeMigratorConfig)
		// keyring is what ReadKeyring returns (nil means unset).
		keyring  func(t *testing.T) *keyring.TLSKeyring
		leader   bool
		readErr  error
		applyErr error
		noStore  bool

		wantErr      bool
		wantNotErr   error
		wantApplies  int
		wantKeyCount int
	}{
		{
			name:        "shared-ca mode is a no-op",
			setup:       func(cfg *PKIModeMigratorConfig) { cfg.Mode = raftconfig.PKIModeSharedCA },
			keyring:     newSharedCAKeyring,
			leader:      true,
			wantApplies: 0,
		},
		{
			name:    "no store is a no-op",
			noStore: true,
			leader:  true,
		},
		{
			name:    "follower is a no-op",
			keyring: newSharedCAKeyring,
			leader:  false,
		},
		{
			name:    "read error is returned",
			keyring: newSharedCAKeyring,
			leader:  true,
			readErr: errors.New("fsm unavailable"),
			wantErr: true,
		},
		{
			name:    "nil keyring waits for the upstream seed",
			keyring: func(*testing.T) *keyring.TLSKeyring { return nil },
			leader:  true,
		},
		{
			name:    "settled self-signed keyring needs no migration",
			keyring: newSelfSignedKeyring,
			leader:  true,
		},
		{
			name:         "stable shared-ca keyring injects the anchor and stages the self-signed key",
			keyring:      newSharedCAKeyring,
			leader:       true,
			wantApplies:  1,
			wantKeyCount: 2,
		},
		{
			name: "mixed staged keyring is left to the upstream rotator",
			keyring: func(t *testing.T) *keyring.TLSKeyring {
				kr := newSharedCAKeyring(t)
				pending, err := keyring.GenerateTLSKeyWithGoca(raftconfig.PKIModeSelfSigned, "node-0", "dagger-kubernetes-raft", nil, nil, time.Hour, nil, time.Now())
				if err != nil {
					t.Fatalf("generate pending key: %v", err)
				}
				kr.Keys = append(kr.Keys, pending)
				kr.Term = 2
				return kr
			},
			leader: true,
		},
		{
			name: "lone trust-only anchor is never used as a migration base",
			keyring: func(t *testing.T) *keyring.TLSKeyring {
				anchor, err := keyring.NewTrustOnlyKeyFromCAPEM(newSharedCAKeyring(t).Keys[0].CertPEM)
				if err != nil {
					t.Fatalf("build trust-only anchor: %v", err)
				}
				return &keyring.TLSKeyring{Keys: []*keyring.TLSKey{anchor}, ActiveKeyID: anchor.ID, Term: 3}
			},
			leader: true,
		},
		{
			name: "expired legacy CA defers the migration",
			keyring: func(t *testing.T) *keyring.TLSKeyring {
				key, err := keyring.GenerateTLSKeyWithGoca(raftconfig.PKIModeSharedCA, "legacy-ca", "dagger-kubernetes-raft", nil, nil, 24*time.Hour, nil, time.Now())
				if err != nil {
					t.Fatalf("generate shared-ca key: %v", err)
				}
				key.CertPEM = expiredCAPEM(t)
				return &keyring.TLSKeyring{Keys: []*keyring.TLSKey{key}, ActiveKeyID: key.ID, Term: 1}
			},
			leader: true,
		},
		{
			name:        "leadership loss during apply is retried next tick",
			keyring:     newSharedCAKeyring,
			leader:      true,
			applyErr:    domain.ErrNotLeader,
			wantApplies: 0,
		},
		{
			name:        "apply failure is returned",
			keyring:     newSharedCAKeyring,
			leader:      true,
			applyErr:    errors.New("quorum lost"),
			wantNotErr:  nil,
			wantErr:     true,
			wantApplies: 0,
		},
		{
			name:    "unsealable key generation is returned",
			setup:   func(cfg *PKIModeMigratorConfig) { cfg.Sealer = failingSealer{} },
			keyring: newSharedCAKeyring,
			leader:  true,
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := &stubKeyringApplier{leader: tc.leader, readErr: tc.readErr, applyErr: tc.applyErr}
			if tc.keyring != nil {
				store.readKeyring = tc.keyring(t)
			}
			cfg := newMigrationTestConfig(store)
			if tc.setup != nil {
				tc.setup(cfg)
			}
			if tc.noStore {
				cfg.Store = nil
			}
			migrator := NewPKIModeMigrator(cfg)

			err := migrator.MigrateOnce(context.Background())
			if tc.wantErr {
				if err == nil {
					t.Fatal("MigrateOnce() = nil, want an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("MigrateOnce() error = %v", err)
			}
			if len(store.applied) != tc.wantApplies {
				t.Fatalf("ApplyKeyring calls = %d, want %d", len(store.applied), tc.wantApplies)
			}
			if tc.wantApplies == 0 {
				return
			}
			assertStagedMigrationKeyring(t, store.applied[0], store.readKeyring)
		})
	}
}

// assertStagedMigrationKeyring asserts the injected keyring carries the legacy
// CA as the active keyless anchor with a fresh self-signed pending key.
func assertStagedMigrationKeyring(t *testing.T, got, legacy *keyring.TLSKeyring) {
	t.Helper()
	if got == nil {
		t.Fatal("applied keyring is nil")
	}
	if len(got.Keys) != 2 {
		t.Fatalf("applied keyring has %d keys, want 2", len(got.Keys))
	}
	if got.Term != legacy.Term+1 {
		t.Fatalf("applied keyring term = %d, want %d", got.Term, legacy.Term+1)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("applied keyring does not validate: %v", err)
	}
	anchor := got.GetActive()
	if anchor == nil {
		t.Fatal("applied keyring has no active key")
	}
	if !anchor.TrustOnly {
		t.Fatal("active key is not the trust-only legacy CA anchor")
	}
	if anchor.KeyPEM != "" {
		t.Fatalf("trust-only anchor carries a private key: %q", anchor.KeyPEM)
	}
	if anchor.PKIMode != string(raftconfig.PKIModeSharedCA) {
		t.Fatalf("anchor pki_mode = %q, want shared-ca", anchor.PKIMode)
	}
	if len(anchor.CertPEM) == 0 || !bytes.Equal(anchor.CertPEM, legacy.GetActive().CertPEM) {
		t.Fatal("anchor certificate does not reproduce the legacy CA certificate")
	}
	// Preserving ActiveKeyID avoids disconnecting replication streams during
	// STAGED; the upstream rotator swaps it only after the installation gate.
	if got.ActiveKeyID != legacy.ActiveKeyID || anchor.ID != legacy.ActiveKeyID {
		t.Fatalf("staged active key id = %q, anchor id = %q, want legacy %q", got.ActiveKeyID, anchor.ID, legacy.ActiveKeyID)
	}
	if got.Phase() != keyring.PhaseStaged {
		t.Fatalf("applied keyring phase = %q, want %q", got.Phase(), keyring.PhaseStaged)
	}
	pending := got.PendingKey()
	if pending == nil {
		t.Fatal("applied keyring has no pending key")
	}
	if pending.PKIMode != string(raftconfig.PKIModeSelfSigned) {
		t.Fatalf("pending pki_mode = %q, want self-signed", pending.PKIMode)
	}
	if pending.KeyPEM == "" {
		t.Fatal("pending self-signed key has no private key")
	}
	if got.PresentationKey() != pending {
		t.Fatal("presentation key is not the pending self-signed key")
	}
}

func TestPKIModeMigratorMigrateOnceReportsOnce(t *testing.T) {
	store := &stubKeyringApplier{leader: true, readKeyring: newSelfSignedKeyring(t)}
	migrator := NewPKIModeMigrator(newMigrationTestConfig(store))

	for i := 0; i < 3; i++ {
		if err := migrator.MigrateOnce(context.Background()); err != nil {
			t.Fatalf("MigrateOnce() error = %v", err)
		}
	}
	if got := store.readCount(); got != 3 {
		t.Fatalf("ReadKeyring calls = %d, want 3 (every tick re-reads replicated state)", got)
	}
	if len(store.applied) != 0 {
		t.Fatalf("ApplyKeyring calls = %d, want 0", len(store.applied))
	}
}

func TestPKIModeMigratorStart(t *testing.T) {
	// A read error on every tick drives the loop's warn path; the cancelled
	// context must stop it.
	store := &stubKeyringApplier{leader: true, readErr: errors.New("fsm unavailable")}
	migrator := NewPKIModeMigrator(newMigrationTestConfig(store))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		migrator.Start(ctx)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for store.readCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after the context was cancelled")
	}
	if store.readCount() == 0 {
		t.Fatal("Start never ran a migration tick")
	}
}

func TestBuildMigrationKeyring(t *testing.T) {
	anchor, err := keyring.NewTrustOnlyKeyFromCAPEM(newSharedCAKeyring(t).Keys[0].CertPEM)
	if err != nil {
		t.Fatalf("build trust-only anchor: %v", err)
	}
	selfSigned, err := keyring.GenerateTLSKeyWithGoca(raftconfig.PKIModeSelfSigned, "node-0", "dagger-kubernetes-raft", nil, nil, time.Hour, nil, time.Now())
	if err != nil {
		t.Fatalf("generate self-signed key: %v", err)
	}

	t.Run("valid", func(t *testing.T) {
		kr, err := buildMigrationKeyring(anchor, selfSigned, 7)
		if err != nil {
			t.Fatalf("buildMigrationKeyring() error = %v", err)
		}
		if kr.Term != 7 || kr.ActiveKeyID != anchor.ID || len(kr.Keys) != 2 {
			t.Fatalf("unexpected keyring: term=%d active=%q keys=%d", kr.Term, kr.ActiveKeyID, len(kr.Keys))
		}
	})

	t.Run("half-built keyring fails closed", func(t *testing.T) {
		if _, err := buildMigrationKeyring(anchor, nil, 7); err == nil {
			t.Fatal("buildMigrationKeyring() = nil error, want a validation failure")
		}
	})
}

func TestHasSharedCAKey(t *testing.T) {
	sharedCA := newSharedCAKeyring(t).Keys[0]
	selfSigned := newSelfSignedKeyring(t).Keys[0]
	anchor, err := keyring.NewTrustOnlyKeyFromCAPEM(sharedCA.CertPEM)
	if err != nil {
		t.Fatalf("build trust-only anchor: %v", err)
	}

	tests := []struct {
		name string
		kr   *keyring.TLSKeyring
		want bool
	}{
		{name: "shared-ca key", kr: &keyring.TLSKeyring{Keys: []*keyring.TLSKey{sharedCA}, ActiveKeyID: sharedCA.ID, Term: 1}, want: true},
		{name: "trust-only anchor", kr: &keyring.TLSKeyring{Keys: []*keyring.TLSKey{anchor}, ActiveKeyID: anchor.ID, Term: 1}, want: true},
		{name: "self-signed key", kr: &keyring.TLSKeyring{Keys: []*keyring.TLSKey{selfSigned}, ActiveKeyID: selfSigned.ID, Term: 1}, want: false},
		{name: "nil key is skipped", kr: &keyring.TLSKeyring{Keys: []*keyring.TLSKey{nil}, ActiveKeyID: selfSigned.ID, Term: 1}, want: false},
		{name: "empty keyring", kr: &keyring.TLSKeyring{}, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasSharedCAKey(tc.kr); got != tc.want {
				t.Fatalf("hasSharedCAKey() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestKeyringKeyModes(t *testing.T) {
	sharedCA := newSharedCAKeyring(t).Keys[0]
	selfSigned := newSelfSignedKeyring(t).Keys[0]
	anchor, err := keyring.NewTrustOnlyKeyFromCAPEM(sharedCA.CertPEM)
	if err != nil {
		t.Fatalf("build trust-only anchor: %v", err)
	}

	tests := []struct {
		name string
		kr   *keyring.TLSKeyring
		want string
	}{
		{name: "settled self-signed", kr: &keyring.TLSKeyring{Keys: []*keyring.TLSKey{selfSigned}, ActiveKeyID: selfSigned.ID, Term: 1}, want: "self-signed"},
		{name: "stable shared-ca", kr: &keyring.TLSKeyring{Keys: []*keyring.TLSKey{sharedCA}, ActiveKeyID: sharedCA.ID, Term: 1}, want: "shared-ca"},
		{
			name: "staged migration",
			kr:   &keyring.TLSKeyring{Keys: []*keyring.TLSKey{anchor, selfSigned}, ActiveKeyID: anchor.ID, Term: 2},
			want: "shared-ca+trust-only,self-signed",
		},
		{name: "nil key is skipped", kr: &keyring.TLSKeyring{Keys: []*keyring.TLSKey{nil, selfSigned}, ActiveKeyID: selfSigned.ID, Term: 1}, want: "self-signed"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := keyringKeyModes(tc.kr)
			joined := ""
			for i, mode := range got {
				if i > 0 {
					joined += ","
				}
				joined += mode
			}
			if joined != tc.want {
				t.Fatalf("keyringKeyModes() = %q, want %q", joined, tc.want)
			}
		})
	}
}

func TestNewPKIModeMigratorDefaults(t *testing.T) {
	migrator := NewPKIModeMigrator(&PKIModeMigratorConfig{})
	if migrator.cfg.CheckInterval != 30*time.Second {
		t.Fatalf("CheckInterval = %s, want 30s", migrator.cfg.CheckInterval)
	}
	if migrator.cfg.Validity != 365*24*time.Hour {
		t.Fatalf("Validity = %s, want 8760h", migrator.cfg.Validity)
	}
	if migrator.cfg.Logger == nil || migrator.cfg.Now == nil {
		t.Fatal("Logger and Now must be defaulted")
	}
	if got := migrator.cfg.Now(); got.IsZero() {
		t.Fatal("Now() must return a usable clock")
	}
}
