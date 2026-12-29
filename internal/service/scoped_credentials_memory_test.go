package service

import (
	"context"
	"sync"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// memScopedCreds is an in-memory domain.ScopedCredentialRepository for tests.
type memScopedCreds struct {
	mu      sync.Mutex
	creds   map[string]*domain.ScopedCredential
	deletes []string // run IDs passed to DeleteByRun, in order
}

func newMemScopedCreds() *memScopedCreds {
	return &memScopedCreds{creds: make(map[string]*domain.ScopedCredential)}
}

func (m *memScopedCreds) Put(_ context.Context, cred *domain.ScopedCredential) error {
	if cred == nil || cred.Hash == "" {
		return domain.ErrValidation
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	stored := *cred
	m.creds[cred.Hash] = &stored
	return nil
}

func (m *memScopedCreds) GetByHash(_ context.Context, hash string) (*domain.ScopedCredential, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cred, ok := m.creds[hash]
	if !ok || cred.Expired(time.Now().UTC()) {
		return nil, domain.ErrNotFound
	}
	cp := *cred
	return &cp, nil
}

func (m *memScopedCreds) DeleteByRun(_ context.Context, runID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deletes = append(m.deletes, runID)
	for hash, cred := range m.creds {
		if cred.RunID == runID {
			delete(m.creds, hash)
		}
	}
	return nil
}

func (m *memScopedCreds) DeleteExpired(_ context.Context, now time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	removed := 0
	for hash, cred := range m.creds {
		if cred.Expired(now) {
			delete(m.creds, hash)
			removed++
		}
	}
	return removed, nil
}

// deleteCalls reports how many times DeleteByRun was called for runID.
func (m *memScopedCreds) deleteCalls(runID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, id := range m.deletes {
		if id == runID {
			n++
		}
	}
	return n
}
