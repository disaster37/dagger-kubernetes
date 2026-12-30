package repository

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"time"

	raftconfig "github.com/disaster37/go-raft/config"
	"github.com/disaster37/go-raft/keyring"
	"github.com/disaster37/go-raft/storage"
	"github.com/sirupsen/logrus"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// keyringApplier is the replicated transport-keyring surface the migrator
// needs. *RaftStore implements it in production; tests stub it.
type keyringApplier interface {
	IsLeader() bool
	ReadKeyring() (*keyring.TLSKeyring, error)
	ApplyKeyring(ctx context.Context, kr *keyring.TLSKeyring) (uint64, error)
}

// PKIModeMigratorConfig configures a PKIModeMigrator.
type PKIModeMigratorConfig struct {
	// Store is the Raft store holding the replicated transport keyring.
	Store keyringApplier
	// Mode is the configured raft.tls.pki_mode. Migration runs only for
	// raftconfig.PKIModeSelfSigned: the parameter change is the trigger.
	Mode raftconfig.PKIMode
	// Sealer seals the generated self-signed private key at rest (nil when
	// at-rest sealing is disabled).
	Sealer storage.Sealer
	// CommonName/Organization/DNSNames/IPAddrs/Validity describe the
	// self-signed key exactly as the upstream rotator generates it, so the two
	// writers are interchangeable.
	CommonName   string
	Organization string
	DNSNames     []string
	IPAddrs      []net.IP
	Validity     time.Duration
	// CheckInterval is the leader-tick cadence
	// (raft.tls.rotation_check_interval).
	CheckInterval time.Duration
	Logger        *logrus.Logger
	// Now is the test clock hook.
	Now func() time.Time
}

// PKIModeMigrator performs the one-time, leader-only, idempotent transport PKI
// migration from shared-ca to self-signed material (ADR-084). Its only write is
// the legacy-CA injection: it commits a STAGED keyring whose active key is the
// legacy CA as a keyless trust-only anchor and whose pending key is a fresh
// self-signed key. Every later phase (ACTIVE_DUAL, prune) is the upstream
// keyring.PhasedRotator's job — downstream never reimplements the phases
// (ADR-071).
type PKIModeMigrator struct {
	cfg PKIModeMigratorConfig
	// reported suppresses the repeated "nothing to migrate" line once the
	// keyring is settled.
	reported atomic.Bool
}

// NewPKIModeMigrator returns a PKIModeMigrator.
func NewPKIModeMigrator(cfg *PKIModeMigratorConfig) *PKIModeMigrator {
	if cfg.CheckInterval <= 0 {
		cfg.CheckInterval = 30 * time.Second
	}
	if cfg.Validity <= 0 {
		cfg.Validity = 365 * 24 * time.Hour
	}
	if cfg.Logger == nil {
		cfg.Logger = logrus.New()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &PKIModeMigrator{cfg: *cfg}
}

// Start runs the leader-only migration loop until ctx is cancelled.
func (m *PKIModeMigrator) Start(ctx context.Context) {
	ticker := time.NewTicker(m.cfg.CheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := m.MigrateOnce(ctx); err != nil {
				m.cfg.Logger.WithError(err).Warn("transport PKI mode migration failed")
			}
		}
	}
}

// MigrateOnce advances the migration by at most one step. Every decision is
// derived from the replicated keyring, so re-running after a restart or a
// leadership change is a no-op unless the keyring is still a stable single
// shared-ca key.
func (m *PKIModeMigrator) MigrateOnce(ctx context.Context) error {
	if m.cfg.Mode != raftconfig.PKIModeSelfSigned {
		return nil
	}
	if m.cfg.Store == nil || !m.cfg.Store.IsLeader() {
		return nil
	}
	kr, err := m.cfg.Store.ReadKeyring()
	if err != nil {
		return fmt.Errorf("read transport keyring: %w", err)
	}
	if kr == nil {
		// The upstream rotator seeds the first keyring (Term=1).
		return nil
	}
	if !hasSharedCAKey(kr) {
		if m.reported.CompareAndSwap(false, true) {
			m.cfg.Logger.WithFields(logrus.Fields{
				"key_count":      len(kr.Keys),
				"rotation_phase": string(kr.Phase()),
			}).Info("transport PKI migration not needed: replicated keyring holds only self-signed material")
		}
		return nil
	}
	active := kr.GetActive()
	if active == nil || active.TrustOnly || len(kr.Keys) != 1 {
		// A staged or active-dual keyring means a rotation is mid-flight: the
		// upstream rotator owns activate/prune and the next tick re-evaluates
		// the settled shape. A keyless anchor can never present, so it is never
		// used as the migration base.
		return nil
	}
	anchor, err := keyring.NewTrustOnlyKeyFromCAPEM(active.CertPEM)
	if err != nil {
		// An expired/invalid legacy CA cannot become a trust anchor. The
		// upstream rotator rotates the CA first, then the next tick migrates.
		m.cfg.Logger.WithError(err).Warn("transport PKI migration deferred: legacy CA is not a usable trust anchor")
		return nil
	}
	// Preserve ActiveKeyID during STAGED: the keyring manager disconnects every
	// tracked transport connection on an active-key swap, while lagging
	// followers still need existing streams to receive the dual-trust entry.
	// The upstream rotator performs the real swap after its installation gate.
	anchor.ID = active.ID
	next, err := m.buildStagedKeyring(anchor, kr.Term+1)
	if err != nil {
		return err
	}
	if _, err := m.cfg.Store.ApplyKeyring(ctx, next); err != nil {
		if errors.Is(err, domain.ErrNotLeader) {
			// Leadership moved between the read and the apply: the new leader
			// resumes from the same replicated state on its next tick.
			return nil
		}
		return fmt.Errorf("apply migration keyring: %w", err)
	}
	m.cfg.Logger.WithFields(logrus.Fields{
		"anchor_key_id":      anchor.ID,
		"self_signed_key_id": next.PendingKey().ID,
		"term":               next.Term,
		"pki_mode":           string(raftconfig.PKIModeSelfSigned),
	}).Info("transport PKI migration staged: legacy CA injected as a trust-only anchor, self-signed key pending")
	return nil
}

// buildStagedKeyring generates the pending self-signed key with the same
// parameters and sealer the upstream rotator uses, then assembles the STAGED
// keyring around the legacy-CA anchor.
func (m *PKIModeMigrator) buildStagedKeyring(anchor *keyring.TLSKey, term uint64) (*keyring.TLSKeyring, error) {
	selfSigned, err := keyring.GenerateTLSKeyWithGoca(
		raftconfig.PKIModeSelfSigned,
		m.cfg.CommonName,
		m.cfg.Organization,
		m.cfg.DNSNames,
		m.cfg.IPAddrs,
		m.cfg.Validity,
		m.cfg.Sealer,
		m.cfg.Now(),
	)
	if err != nil {
		return nil, fmt.Errorf("generate self-signed transport key: %w", err)
	}
	return buildMigrationKeyring(anchor, selfSigned, term)
}

// buildMigrationKeyring assembles and validates the STAGED keyring that carries
// the legacy CA as the active trust-only anchor with the self-signed key
// pending. Validation fails closed instead of committing a half-built keyring.
func buildMigrationKeyring(anchor, selfSigned *keyring.TLSKey, term uint64) (*keyring.TLSKeyring, error) {
	next := &keyring.TLSKeyring{
		Keys:        []*keyring.TLSKey{anchor, selfSigned},
		ActiveKeyID: anchor.ID,
		Term:        term,
	}
	if err := next.Validate(); err != nil {
		return nil, fmt.Errorf("validate migration keyring: %w", err)
	}
	return next, nil
}

// hasSharedCAKey reports whether any key in kr is shared-ca material (a
// trust-only anchor is always shared-ca).
func hasSharedCAKey(kr *keyring.TLSKeyring) bool {
	for _, key := range kr.Keys {
		if key != nil && key.PKIMode == string(raftconfig.PKIModeSharedCA) {
			return true
		}
	}
	return false
}
