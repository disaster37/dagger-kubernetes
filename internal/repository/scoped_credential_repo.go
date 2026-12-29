package repository

import (
	"context"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// ScopedCredentialRepo is the Raft implementation of
// domain.ScopedCredentialRepository.
type ScopedCredentialRepo struct{ store *RaftStore }

var _ domain.ScopedCredentialRepository = (*ScopedCredentialRepo)(nil)

// NewScopedCredentialRepo returns a ScopedCredentialRepo.
func NewScopedCredentialRepo(store *RaftStore) *ScopedCredentialRepo {
	return &ScopedCredentialRepo{store: store}
}

// cmdScopedCredential is the replicated payload for one per-run credential.
type cmdScopedCredential struct {
	Credential domain.ScopedCredential `json:"credential"`
}

// cmdDeleteScopedCredential removes every credential minted for one run.
type cmdDeleteScopedCredential struct {
	RunID string `json:"run_id"`
}

// cmdDeleteExpiredScopedCredential removes every credential expired at Now.
// Now is carried in the payload so every Raft peer applies an identical set.
type cmdDeleteExpiredScopedCredential struct {
	Now time.Time `json:"now"`
}

// Put stores cred, replacing any existing entry with the same hash.
func (r *ScopedCredentialRepo) Put(ctx context.Context, cred *domain.ScopedCredential) error {
	if cred == nil || cred.Hash == "" {
		return domain.ErrValidation
	}
	return r.store.applyCtx(ctx, kindUpsertScopedCredential, cmdScopedCredential{Credential: *cred})
}

// GetByHash returns the credential for hash, or ErrNotFound when it is unknown
// or already expired.
func (r *ScopedCredentialRepo) GetByHash(ctx context.Context, hash string) (*domain.ScopedCredential, error) {
	return r.store.fsmRead().readScopedCredential(hash, time.Now().UTC())
}

// DeleteByRun removes every credential minted for runID.
func (r *ScopedCredentialRepo) DeleteByRun(ctx context.Context, runID string) error {
	if runID == "" {
		return nil
	}
	return r.store.applyCtx(ctx, kindDeleteScopedCredentialsByRun, cmdDeleteScopedCredential{RunID: runID})
}

// DeleteExpired removes every expired credential and returns the count.
func (r *ScopedCredentialRepo) DeleteExpired(ctx context.Context, now time.Time) (int, error) {
	resp, err := r.store.applyCtxResponse(ctx, kindDeleteExpiredScopedCredentials, cmdDeleteExpiredScopedCredential{Now: now})
	if err != nil {
		return 0, err
	}
	removed, _ := resp.(int)
	return removed, nil
}

// upsertScopedCredential stores cred inside the FSM state.
func (s *fsmState) upsertScopedCredential(cred *domain.ScopedCredential) error {
	if cred == nil || cred.Hash == "" {
		return domain.ErrValidation
	}
	cp := *cred
	s.scopedCredentials[cp.Hash] = &cp
	return nil
}

// deleteExpiredScopedCredentials removes entries expired at now.
func (s *fsmState) deleteExpiredScopedCredentials(now time.Time) int {
	removed := 0
	for hash, cred := range s.scopedCredentials {
		if cred.Expired(now) {
			delete(s.scopedCredentials, hash)
			removed++
		}
	}
	return removed
}

// readScopedCredential returns a copy of the credential for hash.
func (f *FSM) readScopedCredential(hash string, now time.Time) (*domain.ScopedCredential, error) {
	s := f.state
	s.mu.RLock()
	defer s.mu.RUnlock()
	cred, ok := s.scopedCredentials[hash]
	if !ok || cred.Expired(now) {
		return nil, domain.ErrNotFound
	}
	cp := *cred
	return &cp, nil
}
