package service

import (
	"context"
	"testing"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/repository"
)

const (
	corrFullSHA   = "0123456789abcdef0123456789abcdef01234567"
	corrOtherSHA  = "fedcba9876543210fedcba9876543210fedcba98"
	corrTraceID   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	corrTraceID2  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	corrServerID  = "dddddddddddddddddddddddddddddddd"
	corrClientID  = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	corrCheckName = "lint"
)

// newCorrelationService builds the standard checks test service with the
// trace_meta repository wired, plus the Raft store for seeding.
func newCorrelationService(t *testing.T) (*ChecksService, *repository.RaftStore) {
	t.Helper()
	svc, _, _, store := newChecksServiceForTest(t)
	svc.WithTraceMeta(repository.NewTraceMetaRepo(store))
	return svc, store
}

type corrSeed struct {
	id     string
	orgID  string
	sha    string
	status string
	items  []domain.CheckItem
}

func seedCorrRuns(t *testing.T, store *repository.RaftStore, seeds []corrSeed) {
	t.Helper()
	repo := repository.NewCheckRunRepo(store)
	for _, seed := range seeds {
		rec := &domain.CheckRunRecord{
			ID: seed.id, OrgID: seed.orgID, SHA: seed.sha, Status: seed.status,
			Checks: seed.items,
		}
		if err := repo.Upsert(context.Background(), rec); err != nil {
			t.Fatalf("seed %s: %v", seed.id, err)
		}
	}
}

func readCorrRun(t *testing.T, store *repository.RaftStore, id string) *domain.CheckRunRecord {
	t.Helper()
	rec, err := repository.NewCheckRunRepo(store).Get(context.Background(), id)
	if err != nil {
		t.Fatalf("read %s: %v", id, err)
	}
	return rec
}

// TestAttributeCheckTrace covers the SHA-based correlation rules: unique match
// (full or >=7 prefix), negative wrong commit/cross-org/ambiguous, late traces,
// no-op cases, module-qualified names, and the A1 no-commit runtime fallback.
func TestAttributeCheckTrace(t *testing.T) {
	lintItem := []domain.CheckItem{{Name: corrCheckName, State: domain.CheckPending}}
	tests := []struct {
		name    string
		seeds   []corrSeed
		orgID   string
		traceID string
		check   string
		commit  string
		want    string
		// wantAllEmpty asserts every seeded run stays unanswered (used by the
		// ambiguity and cross-org negatives).
		wantAllEmpty bool
	}{
		{
			name:    "exact sha match",
			seeds:   []corrSeed{{id: "r1", orgID: "acme", sha: corrFullSHA, status: "running", items: lintItem}},
			orgID:   "acme",
			traceID: corrTraceID,
			check:   corrCheckName,
			commit:  corrFullSHA,
			want:    corrTraceID,
		},
		{
			name:    "short commit prefix",
			seeds:   []corrSeed{{id: "r1", orgID: "acme", sha: corrFullSHA, status: "running", items: lintItem}},
			orgID:   "acme",
			traceID: corrTraceID,
			check:   corrCheckName,
			commit:  "0123456789ab",
			want:    corrTraceID,
		},
		{
			name:         "wrong commit is never guessed",
			seeds:        []corrSeed{{id: "r1", orgID: "acme", sha: corrFullSHA, status: "running", items: lintItem}},
			orgID:        "acme",
			traceID:      corrTraceID,
			check:        corrCheckName,
			commit:       corrOtherSHA,
			wantAllEmpty: true,
		},
		{
			name:         "cross-org record is not matched",
			seeds:        []corrSeed{{id: "r1", orgID: "other", sha: corrFullSHA, status: "running", items: lintItem}},
			orgID:        "acme",
			traceID:      corrTraceID,
			check:        corrCheckName,
			commit:       corrFullSHA,
			wantAllEmpty: true,
		},
		{
			name: "ambiguous same org sha and name",
			seeds: []corrSeed{
				{id: "r1", orgID: "acme", sha: corrFullSHA, status: "running", items: lintItem},
				{id: "r2", orgID: "acme", sha: corrFullSHA, status: "running", items: lintItem},
			},
			orgID:        "acme",
			traceID:      corrTraceID,
			check:        corrCheckName,
			commit:       corrFullSHA,
			wantAllEmpty: true,
		},
		{
			name:    "late trace on terminal record still matches",
			seeds:   []corrSeed{{id: "r1", orgID: "acme", sha: corrFullSHA, status: "success", items: lintItem}},
			orgID:   "acme",
			traceID: corrTraceID,
			check:   corrCheckName,
			commit:  corrFullSHA,
			want:    corrTraceID,
		},
		{
			name: "already resolved trace is a no-op",
			seeds: []corrSeed{{id: "r1", orgID: "acme", sha: corrFullSHA, status: "running", items: []domain.CheckItem{
				{Name: corrCheckName, State: domain.CheckPending, TraceID: corrServerID},
			}}},
			orgID:   "acme",
			traceID: corrTraceID,
			check:   corrCheckName,
			commit:  corrFullSHA,
			want:    corrServerID,
		},
		{
			name:         "empty check name is ignored",
			seeds:        []corrSeed{{id: "r1", orgID: "acme", sha: corrFullSHA, status: "running", items: lintItem}},
			orgID:        "acme",
			traceID:      corrTraceID,
			check:        "",
			commit:       corrFullSHA,
			wantAllEmpty: true,
		},
		{
			name:         "invalid trace id is ignored",
			seeds:        []corrSeed{{id: "r1", orgID: "acme", sha: corrFullSHA, status: "running", items: lintItem}},
			orgID:        "acme",
			traceID:      "-not-a-trace-id",
			check:        corrCheckName,
			commit:       corrFullSHA,
			wantAllEmpty: true,
		},
		{
			name:    "module-qualified name uses suffix fallback",
			seeds:   []corrSeed{{id: "r1", orgID: "acme", sha: corrFullSHA, status: "running", items: lintItem}},
			orgID:   "acme",
			traceID: corrTraceID,
			check:   "build:" + corrCheckName,
			commit:  corrFullSHA,
			want:    corrTraceID,
		},
		{
			name: "module-qualified names stay ambiguous",
			seeds: []corrSeed{{id: "r1", orgID: "acme", sha: corrFullSHA, status: "running", items: []domain.CheckItem{
				{Name: "build:" + corrCheckName, State: domain.CheckPending},
				{Name: "test:" + corrCheckName, State: domain.CheckPending},
			}}},
			orgID:        "acme",
			traceID:      corrTraceID,
			check:        corrCheckName,
			commit:       corrFullSHA,
			wantAllEmpty: true,
		},
		{
			name:    "A1 no commit unique running record",
			seeds:   []corrSeed{{id: "r1", orgID: "acme", sha: corrFullSHA, status: "running", items: lintItem}},
			orgID:   "acme",
			traceID: corrTraceID,
			check:   corrCheckName,
			want:    corrTraceID,
		},
		{
			name: "A1 no commit two running records is ambiguous",
			seeds: []corrSeed{
				{id: "r1", orgID: "acme", sha: corrFullSHA, status: "running", items: lintItem},
				{id: "r2", orgID: "acme", sha: corrOtherSHA, status: "running", items: lintItem},
			},
			orgID:        "acme",
			traceID:      corrTraceID,
			check:        corrCheckName,
			wantAllEmpty: true,
		},
		{
			name:         "A1 no commit ignores terminal record",
			seeds:        []corrSeed{{id: "r1", orgID: "acme", sha: corrFullSHA, status: "success", items: lintItem}},
			orgID:        "acme",
			traceID:      corrTraceID,
			check:        corrCheckName,
			wantAllEmpty: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc, store := newCorrelationService(t)
			seedCorrRuns(t, store, tc.seeds)
			svc.AttributeCheckTrace(context.Background(), tc.orgID, tc.traceID, tc.check, tc.commit)
			for _, seed := range tc.seeds {
				got := readCorrRun(t, store, seed.id)
				if tc.wantAllEmpty {
					for i := range got.Checks {
						if got.Checks[i].TraceID != "" {
							t.Fatalf("run %s item %d trace_id = %q, want empty", seed.id, i, got.Checks[i].TraceID)
						}
					}
					continue
				}
				if got.Checks[0].TraceID != tc.want {
					t.Fatalf("run %s trace_id = %q, want %q", seed.id, got.Checks[0].TraceID, tc.want)
				}
			}
		})
	}
}

// TestAttributeCheckTracePersistsIdentity proves the OTLP check name/commit is
// stored on trace_meta (needed by the completion backfill) within the trace's
// own org.
func TestAttributeCheckTracePersistsIdentity(t *testing.T) {
	svc, store := newCorrelationService(t)
	seedCorrRuns(t, store, []corrSeed{{id: "r1", orgID: "acme", sha: corrFullSHA, status: "running", items: []domain.CheckItem{{Name: corrCheckName, State: domain.CheckPending}}}})

	svc.AttributeCheckTrace(context.Background(), "acme", corrTraceID, corrCheckName, corrFullSHA)

	meta, err := repository.NewTraceMetaRepo(store).Get(context.Background(), corrTraceID)
	if err != nil {
		t.Fatalf("trace_meta: %v", err)
	}
	if meta.OrgID != "acme" || meta.CheckName != corrCheckName || meta.ModuleCommit != corrFullSHA {
		t.Fatalf("trace_meta = %+v", meta)
	}
}

// TestRecordCompletePreservesServerTraceID proves the server-resolved id
// survives the runner payload overwrite (even when the payload carries an ANSI
// styled name) and that a client-supplied TraceID is never trusted.
func TestRecordCompletePreservesServerTraceID(t *testing.T) {
	svc, store := newCorrelationService(t)
	seedCorrRuns(t, store, []corrSeed{{id: "run-1", orgID: "acme", sha: corrFullSHA, status: "running", items: []domain.CheckItem{
		{Name: corrCheckName, State: domain.CheckPending, TraceID: corrServerID},
	}}})

	got, err := svc.RecordComplete(context.Background(), "acme", "run-1", CompleteReportInput{
		Checks: []domain.CheckItem{{
			Name: "\x1b[1m" + corrCheckName + "\x1b[0m", State: domain.CheckSuccess, TraceID: corrClientID,
		}},
	})
	if err != nil {
		t.Fatalf("RecordComplete: %v", err)
	}
	if len(got.Checks) != 1 || got.Checks[0].Name != corrCheckName {
		t.Fatalf("checks = %+v", got.Checks)
	}
	if got.Checks[0].TraceID != corrServerID {
		t.Fatalf("trace_id = %q, want server id %q (client value must be ignored)", got.Checks[0].TraceID, corrServerID)
	}
}

// TestRecordCompleteBackfillsTraceID proves an already-ingested trace fills a
// still-empty item via the exact (org, name, commit) key, and that zero or
// several candidates leave it empty.
func TestRecordCompleteBackfillsTraceID(t *testing.T) {
	tests := []struct {
		name     string
		traces   []*domain.TraceMeta
		runSHA   string
		want     string
		wantNone bool
	}{
		{
			name:   "unique exact match",
			traces: []*domain.TraceMeta{{TraceID: corrTraceID, OrgID: "acme", CheckName: corrCheckName, ModuleCommit: corrFullSHA}},
			runSHA: corrFullSHA,
			want:   corrTraceID,
		},
		{
			name:   "unique prefix match",
			traces: []*domain.TraceMeta{{TraceID: corrTraceID, OrgID: "acme", CheckName: corrCheckName, ModuleCommit: "0123456789ab"}},
			runSHA: corrFullSHA,
			want:   corrTraceID,
		},
		{
			name: "two candidate traces stay empty",
			traces: []*domain.TraceMeta{
				{TraceID: corrTraceID, OrgID: "acme", CheckName: corrCheckName, ModuleCommit: corrFullSHA},
				{TraceID: corrTraceID2, OrgID: "acme", CheckName: corrCheckName, ModuleCommit: corrFullSHA},
			},
			runSHA:   corrFullSHA,
			wantNone: true,
		},
		{
			name:     "other org is not matched",
			traces:   []*domain.TraceMeta{{TraceID: corrTraceID, OrgID: "other", CheckName: corrCheckName, ModuleCommit: corrFullSHA}},
			runSHA:   corrFullSHA,
			wantNone: true,
		},
		{
			name:     "other commit is not matched",
			traces:   []*domain.TraceMeta{{TraceID: corrTraceID, OrgID: "acme", CheckName: corrCheckName, ModuleCommit: corrOtherSHA}},
			runSHA:   corrFullSHA,
			wantNone: true,
		},
		{
			name:     "no stored trace",
			runSHA:   corrFullSHA,
			wantNone: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc, store := newCorrelationService(t)
			traceRepo := repository.NewTraceMetaRepo(store)
			for _, tm := range tc.traces {
				if err := traceRepo.UpsertIngest(context.Background(), tm); err != nil {
					t.Fatalf("seed trace_meta: %v", err)
				}
			}
			seedCorrRuns(t, store, []corrSeed{{id: "run-1", orgID: "acme", sha: tc.runSHA, status: "running", items: []domain.CheckItem{
				{Name: corrCheckName, State: domain.CheckPending},
			}}})

			got, err := svc.RecordComplete(context.Background(), "acme", "run-1", CompleteReportInput{
				Checks: []domain.CheckItem{{Name: corrCheckName, State: domain.CheckSuccess}},
			})
			if err != nil {
				t.Fatalf("RecordComplete: %v", err)
			}
			if tc.wantNone {
				if got.Checks[0].TraceID != "" {
					t.Fatalf("trace_id = %q, want empty", got.Checks[0].TraceID)
				}
				return
			}
			if got.Checks[0].TraceID != tc.want {
				t.Fatalf("trace_id = %q, want %q", got.Checks[0].TraceID, tc.want)
			}
		})
	}
}

// TestRecordCompleteBackfillRejectsShortCommitCollision proves the backfill
// never resurrects an ingest-rejected ambiguous match: when one stored trace's
// short module commit is a prefix of two records' SHAs in the org, neither
// record's completion may link to it (the never-wrong-link rule).
func TestRecordCompleteBackfillRejectsShortCommitCollision(t *testing.T) {
	svc, store := newCorrelationService(t)
	traceRepo := repository.NewTraceMetaRepo(store)
	if err := traceRepo.UpsertIngest(context.Background(), &domain.TraceMeta{
		TraceID: corrTraceID, OrgID: "acme", CheckName: corrCheckName, ModuleCommit: "0123456789ab",
	}); err != nil {
		t.Fatalf("seed trace_meta: %v", err)
	}
	// Two records sharing the "0123456789ab" prefix, both with the same check.
	seedCorrRuns(t, store, []corrSeed{
		{id: "run-1", orgID: "acme", sha: "0123456789abcdef0123456789abcdef01234567", status: "running", items: []domain.CheckItem{{Name: corrCheckName, State: domain.CheckPending}}},
		{id: "run-2", orgID: "acme", sha: "0123456789ab0000000000000000000000000000", status: "running", items: []domain.CheckItem{{Name: corrCheckName, State: domain.CheckPending}}},
	})

	got, err := svc.RecordComplete(context.Background(), "acme", "run-1", CompleteReportInput{
		Checks: []domain.CheckItem{{Name: corrCheckName, State: domain.CheckSuccess}},
	})
	if err != nil {
		t.Fatalf("RecordComplete: %v", err)
	}
	if got.Checks[0].TraceID != "" {
		t.Fatalf("trace_id = %q, want empty for a colliding short commit", got.Checks[0].TraceID)
	}
}

// TestSetCheckTraceIDDoesNotRevertCompletion proves the surgical merge never
// reverts a concurrent RecordComplete: a stale pre-completion snapshot (status
// "running", item pending) carrying the trace only sets the item's TraceID and
// leaves the stored terminal status and item states intact.
func TestSetCheckTraceIDDoesNotRevertCompletion(t *testing.T) {
	_, store := newCorrelationService(t)
	repo := repository.NewCheckRunRepo(store)
	if err := repo.Upsert(context.Background(), &domain.CheckRunRecord{
		ID: "run-1", OrgID: "acme", SHA: corrFullSHA, Status: "success",
		Checks: []domain.CheckItem{{Name: corrCheckName, State: domain.CheckSuccess}},
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	stale := &domain.CheckRunRecord{
		ID: "run-1", OrgID: "acme", SHA: corrFullSHA, Status: "running",
		Checks: []domain.CheckItem{{Name: corrCheckName, State: domain.CheckPending, TraceID: corrTraceID}},
	}
	if err := repo.SetCheckTraceID(context.Background(), stale, corrCheckName, corrTraceID); err != nil {
		t.Fatalf("SetCheckTraceID: %v", err)
	}
	got, err := repo.Get(context.Background(), "run-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != "success" || got.Checks[0].State != domain.CheckSuccess {
		t.Fatalf("surgical merge reverted completion: status=%q state=%q", got.Status, got.Checks[0].State)
	}
	if got.Checks[0].TraceID != corrTraceID {
		t.Fatalf("trace_id = %q, want %q", got.Checks[0].TraceID, corrTraceID)
	}
}

// TestSetCheckTraceIDPreservesTraceID proves the merge is write-once: an
// already-populated TraceID is never overwritten by a later trace.
func TestSetCheckTraceIDPreservesTraceID(t *testing.T) {
	_, store := newCorrelationService(t)
	repo := repository.NewCheckRunRepo(store)
	if err := repo.Upsert(context.Background(), &domain.CheckRunRecord{
		ID: "run-1", OrgID: "acme", SHA: corrFullSHA, Status: "running",
		Checks: []domain.CheckItem{{Name: corrCheckName, State: domain.CheckPending, TraceID: corrTraceID}},
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := repo.SetCheckTraceID(context.Background(), &domain.CheckRunRecord{ID: "run-1"}, corrCheckName, corrTraceID2); err != nil {
		t.Fatalf("SetCheckTraceID: %v", err)
	}
	got, err := repo.Get(context.Background(), "run-1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Checks[0].TraceID != corrTraceID {
		t.Fatalf("trace_id = %q, want first-write-wins %q", got.Checks[0].TraceID, corrTraceID)
	}
}
