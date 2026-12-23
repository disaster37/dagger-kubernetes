package repository

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// Image-cache TTL GC usage-record repository (issue #84, ADR-079). The
// methods are implemented directly on *RaftStore so the service can be wired
// with the store itself; the records live in the Raft FSM
// (fsmState.imageCacheUsage) and replicate to every peer.

var _ domain.ImageCacheUsageRepository = (*RaftStore)(nil)

// GetUsage returns the usage record for (mirrorID, repo, tag), or
// domain.ErrNotFound when no record exists.
func (s *RaftStore) GetUsage(ctx context.Context, mirrorID, repo, tag string) (*domain.ImageCacheUsageEntry, error) {
	return s.fsmRead().readImageCacheUsage(domain.ImageCacheUsageKey(mirrorID, repo, tag))
}

// PutUsage writes a usage record (create or update) through Raft so every
// peer applies the same state.
func (s *RaftStore) PutUsage(ctx context.Context, entry *domain.ImageCacheUsageEntry) error {
	if entry == nil {
		return fmt.Errorf("put image cache usage: %w", domain.ErrValidation)
	}
	if entry.MirrorID == "" || entry.Repository == "" || entry.Tag == "" {
		return fmt.Errorf("put image cache usage: mirror_id, repository and tag are required: %w", domain.ErrValidation)
	}
	// The FSM key (domain.ImageCacheUsageKey) joins the three components with
	// NUL; a NUL inside any component — possible when a (possibly hostile)
	// registry returns crafted catalog/tag names — would make distinct triples
	// collide. Reject it so the key stays unambiguous (CWE-20).
	if strings.ContainsRune(entry.MirrorID, 0) || strings.ContainsRune(entry.Repository, 0) || strings.ContainsRune(entry.Tag, 0) {
		return fmt.Errorf("put image cache usage: mirror_id, repository and tag must not contain NUL: %w", domain.ErrValidation)
	}
	cp := *entry
	return s.applyCtx(ctx, kindPutImageCacheUsage, cmdPutImageCacheUsage{Entry: cp})
}

// DeleteUsage removes a usage record. Idempotent: the FSM delete of a missing
// key is a no-op.
func (s *RaftStore) DeleteUsage(ctx context.Context, mirrorID, repo, tag string) error {
	return s.applyCtx(ctx, kindDeleteImageCacheUsage, cmdDeleteImageCacheUsage{
		MirrorID:   mirrorID,
		Repository: repo,
		Tag:        tag,
	})
}

// ListUsage returns all usage records, optionally filtered by mirrorID
// (empty = all mirrors).
func (s *RaftStore) ListUsage(ctx context.Context, mirrorID string) ([]*domain.ImageCacheUsageEntry, error) {
	return s.fsmRead().listImageCacheUsage(mirrorID), nil
}

// UsageStats returns the total record count and the least-recent
// LastActivityAt (zero time when there are no records).
func (s *RaftStore) UsageStats(ctx context.Context) (int, time.Time, error) {
	count, oldest := s.fsmRead().imageCacheUsageStats()
	return count, oldest, nil
}
