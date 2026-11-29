package repository

import (
	"context"
	"fmt"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// TraceMetaRepo is the Raft implementation of domain.TraceMetaRepository.
type TraceMetaRepo struct {
	store *RaftStore
}

var _ domain.TraceMetaRepository = (*TraceMetaRepo)(nil)

// NewTraceMetaRepo returns a TraceMetaRepo backed by store.
func NewTraceMetaRepo(store *RaftStore) *TraceMetaRepo {
	return &TraceMetaRepo{store: store}
}

// UpsertProvision records trace_id -> user_id (and the engine version) at
// provision time. The user_id is set only when the existing row's user_id is
// empty (first writer wins); the version follows the same first-non-empty-wins
// rule so a later empty version never wipes a recorded one.
func (r *TraceMetaRepo) UpsertProvision(ctx context.Context, orgID, traceID, userID, version string) error {
	if !domain.ValidTraceIDKey(traceID) {
		return fmt.Errorf("invalid trace ID: %w", domain.ErrValidation)
	}
	return r.store.applyCtx(ctx, kindUpsertTraceProvision, cmdUpsertTraceProvision{
		TraceID:   traceID,
		OrgID:     orgID,
		UserID:    userID,
		Version:   version,
		UpdatedAt: time.Now().UTC(),
	})
}

// UpsertIngest enriches an existing trace_meta row with OTLP-derived fields.
// The group_id is set once (first non-empty writer wins); other fields take
// the newer non-empty value.
func (r *TraceMetaRepo) UpsertIngest(ctx context.Context, m *domain.TraceMeta) error {
	if !domain.ValidTraceIDKey(m.TraceID) {
		return fmt.Errorf("invalid trace ID: %w", domain.ErrValidation)
	}
	if m.UpdatedAt.IsZero() {
		m.UpdatedAt = time.Now().UTC()
	}
	return r.store.applyCtx(ctx, kindUpsertTraceIngest, m)
}

// maxReasonLen bounds the MarkFailed reason string before it is persisted,
// mirroring attribution.maxIngestFieldLen (CWE-770).
const maxReasonLen = 256

// MarkFailed transitions a non-terminal trace to "failed" with reason (see
// fsmState.markTraceFailed). Idempotent: terminal traces are untouched. The
// returned bool reports whether the status actually changed.
func (r *TraceMetaRepo) MarkFailed(ctx context.Context, traceID, reason string) (bool, error) {
	if !domain.ValidTraceIDKey(traceID) {
		return false, fmt.Errorf("invalid trace ID: %w", domain.ErrValidation)
	}
	if len(reason) > maxReasonLen {
		reason = reason[:maxReasonLen]
	}
	resp, err := r.store.applyCtxResponse(ctx, kindMarkTraceFailed, cmdMarkTraceFailed{
		TraceID:   traceID,
		Reason:    reason,
		UpdatedAt: time.Now().UTC(),
	})
	if err != nil {
		return false, err
	}
	transitioned, _ := resp.(bool)
	return transitioned, nil
}

func (r *TraceMetaRepo) Get(ctx context.Context, traceID string) (*domain.TraceMeta, error) {
	return r.store.fsmRead().readTrace(traceID)
}

// List returns trace metadata scoped by the filter, joined with group/user
// names for display.
func (r *TraceMetaRepo) List(ctx context.Context, f *domain.TraceFilter) ([]*domain.TraceListResult, error) {
	return r.store.fsmRead().listTraces(f), nil
}

// ListByCheck returns trace_meta rows for one org/check/commit key (see FSM
// helper). Used by the check-trace backfill.
func (r *TraceMetaRepo) ListByCheck(ctx context.Context, orgID, checkName, commitSHA string) ([]*domain.TraceMeta, error) {
	return r.store.fsmRead().listTracesByCheck(orgID, checkName, commitSHA), nil
}

// ListBefore returns trace_meta rows older than cutoff (see FSM helper).
func (r *TraceMetaRepo) ListBefore(ctx context.Context, cutoff time.Time, protectRunning bool) ([]*domain.TraceMeta, error) {
	return r.store.fsmRead().listTracesBefore(cutoff, protectRunning), nil
}

// ListRunning implements domain.TraceMetaRepository (see fsm.go).
func (r *TraceMetaRepo) ListRunning(ctx context.Context) ([]*domain.TraceMeta, error) {
	return r.store.fsmRead().listRunningTraces(), nil
}

// Delete removes a single trace_meta row. Idempotent: the FSM delete(map, key)
// on a missing key is a no-op (returns nil).
func (r *TraceMetaRepo) Delete(ctx context.Context, traceID string) error {
	return r.store.applyCtx(ctx, kindDeleteTrace, cmdDeleteTrace{TraceID: traceID})
}

// Stats returns the total trace count and the oldest trace sort key.
func (r *TraceMetaRepo) Stats(ctx context.Context, orgID string) (int, time.Time, error) {
	count, oldest := r.store.fsmRead().traceStats(orgID)
	return count, oldest, nil
}
