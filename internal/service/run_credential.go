package service

import (
	"context"
	"fmt"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// Run credential kinds. The kind is carried on the stored credential so the
// resolver and the audit log can tell a check-run credential from a workflow
// one.
const (
	RunKindCheck    = "check"
	RunKindWorkflow = "workflow"
)

// defaultRunCredentialTTL bounds a per-run credential when the caller has no
// run timeout to derive one from.
const defaultRunCredentialTTL = 45 * time.Minute

// runCredentialTTLSlack is added to the run timeout so the credential outlives
// the run it was minted for without becoming long-lived.
const runCredentialTTLSlack = 15 * time.Minute

// mintRunCredential creates a per-run credential for cred and returns its
// plaintext. The plaintext is never stored: only the SHA-256 hash is persisted
// (SEC-001/SEC-003), so the secret exists solely in the run's own job pod.
func mintRunCredential(ctx context.Context, repo domain.ScopedCredentialRepository, ttl time.Duration, cred *domain.ScopedCredential) (string, error) {
	if repo == nil {
		return "", fmt.Errorf("%w: per-run credential store is not configured", domain.ErrValidation)
	}
	if cred == nil || cred.RunID == "" || cred.OrgID == "" {
		return "", fmt.Errorf("%w: run credential needs a run ID and an organization", domain.ErrValidation)
	}
	if ttl <= 0 {
		ttl = defaultRunCredentialTTL
	}
	plaintext := randomHex(32)
	now := time.Now().UTC()
	cred.Hash = HashRunCredential(plaintext)
	cred.CreatedAt = now
	cred.ExpiresAt = now.Add(ttl)
	if err := repo.Put(ctx, cred); err != nil {
		return "", fmt.Errorf("store run credential: %w", err)
	}
	return plaintext, nil
}

// revokeRunCredentials deletes every credential minted for runID. Best-effort:
// callers log the error and the TTL/sweeper is the backstop.
func revokeRunCredentials(ctx context.Context, repo domain.ScopedCredentialRepository, runID string) error {
	if repo == nil || runID == "" {
		return nil
	}
	return repo.DeleteByRun(ctx, runID)
}
