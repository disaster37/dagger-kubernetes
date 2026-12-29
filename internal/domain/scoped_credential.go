package domain

import (
	"context"
	"time"
)

// ScopedCredential is a short-lived, per-run credential. Only the SHA-256 hash
// of the bearer is stored server-side; the plaintext exists solely in the
// environment of the run's own job pod. It replaces the former org-wide dag_
// token so no long-lived org credential ever reaches a runner or engine pod.
type ScopedCredential struct {
	// Hash is the hex SHA-256 of the credential plaintext.
	Hash string `json:"hash"`
	// RunID is the check run or workflow run the credential was minted for.
	RunID string `json:"run_id"`
	// Kind is "check" or "workflow".
	Kind string `json:"kind"`
	// OrgID is the owning organization.
	OrgID string `json:"org_id"`
	// Repo is the owner/repo slug the credential is scoped to.
	Repo string `json:"repo"`
	// IsFork marks a credential minted for a fork pull request: its route
	// allowlist is a strict subset (no cache on any path, no OTLP ingest).
	IsFork bool `json:"is_fork"`
	// ExpiresAt bounds the credential lifetime; expired entries never resolve.
	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
}

// Expired reports whether the credential is unusable at now.
func (c *ScopedCredential) Expired(now time.Time) bool {
	return c == nil || !now.Before(c.ExpiresAt)
}

// ScopedCredentialRepository persists per-run credentials in the replicated
// store so any pod can resolve a callback that lands on a follower.
type ScopedCredentialRepository interface {
	Put(ctx context.Context, cred *ScopedCredential) error
	// GetByHash returns ErrNotFound for an unknown or expired hash.
	GetByHash(ctx context.Context, hash string) (*ScopedCredential, error)
	// DeleteByRun removes every credential minted for runID (idempotent).
	DeleteByRun(ctx context.Context, runID string) error
	// DeleteExpired removes every entry expired at now and returns the count.
	DeleteExpired(ctx context.Context, now time.Time) (int, error)
}
