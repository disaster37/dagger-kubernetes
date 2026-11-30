package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

func newAttributionForTest(t *testing.T) (*AttributionService, *GroupService, *UserService, *repos) {
	t.Helper()
	return newAttributionWithMapper(t, nil)
}

// newAttributionWithMapper builds an AttributionService with the config-driven
// project→group mapper wired from rules (nil/empty = inactive).
func newAttributionWithMapper(t *testing.T, rules []domain.ProjectMappingRule) (*AttributionService, *GroupService, *UserService, *repos) {
	t.Helper()
	r := newServiceDB(t)
	psvc := NewProjectService(r.projects, r.groups, testLogger())
	gsvc := NewGroupService(r.groups, r.users, testLogger())
	usvc := NewUserService(r.users, r.groups, testLogger())
	asvc := NewAttributionService(psvc, r.groups, r.traceMeta, testLogger())
	mapper, err := NewProjectMapper(rules)
	if err != nil {
		t.Fatalf("NewProjectMapper: %v", err)
	}
	asvc.SetProjectMapper(mapper)
	return asvc, gsvc, usvc, r
}

func TestAttributionProvision(t *testing.T) {
	asvc, _, usvc, _ := newAttributionForTest(t)
	ctx := context.Background()
	u := seedUserSvc(t, usvc, "u1")

	asvc.Provision(ctx, "", "t1", u.ID, "v0.21.4")
	meta, err := asvc.traceMeta.Get(ctx, "t1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if meta.UserID != u.ID {
		t.Fatalf("user_id = %q, want %s", meta.UserID, u.ID)
	}
	if meta.Version != "v0.21.4" {
		t.Fatalf("version = %q, want v0.21.4", meta.Version)
	}

	// Second provision by a different user does not steal, and an empty
	// version does not wipe the previously recorded one.
	u2 := seedUserSvc(t, usvc, "u2")
	asvc.Provision(ctx, "", "t1", u2.ID, "")
	meta, _ = asvc.traceMeta.Get(ctx, "t1")
	if meta.UserID != u.ID {
		t.Fatalf("user_id = %q, want %s (first writer wins)", meta.UserID, u.ID)
	}
	if meta.Version != "v0.21.4" {
		t.Fatalf("version = %q, want v0.21.4 (set-once)", meta.Version)
	}

	// Empty traceID is a no-op.
	asvc.Provision(ctx, "", "", u.ID, "v0.21.4")
}

func TestAttributionIngestExplicitAssignment(t *testing.T) {
	asvc, gsvc, usvc, _ := newAttributionForTest(t)
	ctx := context.Background()
	u := seedUserSvc(t, usvc, "u1")
	g, gerr := gsvc.Create(ctx, "", GroupInput{Name: "G1", AgentAvailable: true})
	if gerr != nil || g == nil {
		t.Fatalf("create group: %v", gerr)
	}
	proj, _ := asvc.projects.Create(ctx, "", "github.com/acme/api", g.ID)

	asvc.Ingest(ctx, "", "t1", u.ID, "github.com/acme/api", "", "github", "v0.21.4", "success", 1000, time.Now().UTC())

	meta, _ := asvc.traceMeta.Get(ctx, "t1")
	if meta.GroupID != g.ID {
		t.Fatalf("group_id = %q, want %s (explicit assignment)", meta.GroupID, g.ID)
	}
	if meta.ProjectName != "github.com/acme/api" {
		t.Fatalf("project_name = %q", meta.ProjectName)
	}
	_ = proj
}

func TestAttributionIngestRegexAutoAssign(t *testing.T) {
	asvc, gsvc, usvc, _ := newAttributionForTest(t)
	ctx := context.Background()
	u := seedUserSvc(t, usvc, "u1")

	// Two groups with patterns; first by id order should win.
	g1, _ := gsvc.Create(ctx, "", GroupInput{Name: "G1", AgentAvailable: true, AutoAssignPattern: `^github\.com/acme/.*`})
	g2, _ := gsvc.Create(ctx, "", GroupInput{Name: "G2", AgentAvailable: true, AutoAssignPattern: `^github\.com/.*`})

	// Ensure g1 wins by id order. If g2's id is lower, swap patterns.
	// (We rely on Create generating ids; to make the test deterministic we
	// re-create so g1 has the lower id by insertion order — but ids are random.
	// Instead, verify the assigned group is one of the two and the project is
	// assigned.)
	asvc.Ingest(ctx, "", "t1", u.ID, "github.com/acme/api", "", "github", "v0.21.4", "success", 1000, time.Now().UTC())

	meta, _ := asvc.traceMeta.Get(ctx, "t1")
	if meta.GroupID == "" {
		t.Fatal("auto-assign should set a group")
	}
	if meta.GroupID != g1.ID && meta.GroupID != g2.ID {
		t.Fatalf("group_id = %q, want one of g1/g2", meta.GroupID)
	}
	// First-match-by-id-order: the group with the lower id whose pattern matches.
	// Both patterns match "github.com/acme/api"; the lower-id group should win.
	expected := g1.ID
	if g2.ID < g1.ID {
		expected = g2.ID
	}
	if meta.GroupID != expected {
		t.Fatalf("group_id = %q, want %s (first match by id order)", meta.GroupID, expected)
	}
}

func TestAttributionIngestInvalidRegexSkipped(t *testing.T) {
	asvc, gsvc, usvc, _ := newAttributionForTest(t)
	ctx := context.Background()
	u := seedUserSvc(t, usvc, "u1")

	// Group with an invalid pattern is skipped (no panic); a valid group matches.
	// Note: GroupService rejects invalid patterns at Create time, so we insert
	// directly via the repo to simulate a bad row.
	gBad := &domain.Group{ID: newID(), Name: "BadPat", AgentAvailable: true, AutoAssignPattern: "["}
	_ = asvc.groups.Create(ctx, gBad)
	gGood, _ := gsvc.Create(ctx, "", GroupInput{Name: "GoodPat", AgentAvailable: true, AutoAssignPattern: `^github\.com/.*`})

	asvc.Ingest(ctx, "", "t1", u.ID, "github.com/acme/api", "", "github", "v0.21.4", "success", 0, time.Now().UTC())
	meta, _ := asvc.traceMeta.Get(ctx, "t1")
	if meta.GroupID == "" {
		t.Fatal("expected auto-assign via good pattern")
	}
	if meta.GroupID != gGood.ID {
		t.Fatalf("group_id = %q, want %s", meta.GroupID, gGood.ID)
	}
}

func TestAttributionIngestGroupSetOnce(t *testing.T) {
	asvc, gsvc, usvc, r := newAttributionForTest(t)
	ctx := context.Background()
	u := seedUserSvc(t, usvc, "u1")
	g1, _ := gsvc.Create(ctx, "", GroupInput{Name: "G1", AgentAvailable: true})
	asvc.projects.Create(ctx, "", "github.com/acme/api", g1.ID)

	asvc.Ingest(ctx, "", "t1", u.ID, "github.com/acme/api", "", "github", "v0.21.4", "success", 100, time.Now().UTC())

	// Reassign the project to a different group; the existing trace's group
	// must NOT change (set-once).
	g2, _ := gsvc.Create(ctx, "", GroupInput{Name: "G2", AgentAvailable: true})
	proj, _ := r.projects.GetByName(ctx, "", "github.com/acme/api")
	asvc.projects.Assign(ctx, "", proj.ID, g2.ID)

	asvc.Ingest(ctx, "", "t1", u.ID, "github.com/acme/api", "", "github", "v0.21.4", "failed", 200, time.Now().UTC())
	meta, _ := asvc.traceMeta.Get(ctx, "t1")
	if meta.GroupID != g1.ID {
		t.Fatalf("group_id = %q, want %s (set-once)", meta.GroupID, g1.ID)
	}
	if meta.Status != "failed" {
		t.Fatalf("status = %q, want failed (updated)", meta.Status)
	}
}

func TestAttributionIngestNoCIRepo(t *testing.T) {
	asvc, _, usvc, _ := newAttributionForTest(t)
	ctx := context.Background()
	u := seedUserSvc(t, usvc, "u1")
	asvc.Ingest(ctx, "", "t1", u.ID, "", "", "", "v0.21.4", "success", 0, time.Now().UTC())
	meta, _ := asvc.traceMeta.Get(ctx, "t1")
	if meta.GroupID != "" {
		t.Fatalf("group_id = %q, want empty (no ci_repo)", meta.GroupID)
	}
	if meta.UserID != u.ID {
		t.Fatalf("user_id = %q", meta.UserID)
	}
}

func TestAttributionMarkFailed(t *testing.T) {
	asvc, _, _, _ := newAttributionForTest(t)
	ctx := context.Background()

	// Empty trace ID is a no-op.
	if asvc.MarkFailed(ctx, "", "reason") {
		t.Fatal("empty trace ID should not transition")
	}

	// A provisioned (non-terminal) trace transitions to failed with the reason.
	asvc.Provision(ctx, "", "t1", "u1", "v0.21.4")
	if !asvc.MarkFailed(ctx, "t1", "client connection lost") {
		t.Fatal("expected transition for t1")
	}
	meta, err := asvc.traceMeta.Get(ctx, "t1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if meta.Status != "failed" || meta.FailureReason != "client connection lost" {
		t.Fatalf("trace = %+v", meta)
	}

	// A terminal trace does not transition again.
	if asvc.MarkFailed(ctx, "t1", "again") {
		t.Fatal("terminal trace should not transition")
	}
}

// errorTraceMetaRepo is a TraceMetaRepository whose MarkFailed always errors.
type errorTraceMetaRepo struct{}

func (errorTraceMetaRepo) UpsertProvision(context.Context, string, string, string, string) error {
	return nil
}
func (errorTraceMetaRepo) UpsertIngest(context.Context, *domain.TraceMeta) error { return nil }
func (errorTraceMetaRepo) Get(context.Context, string) (*domain.TraceMeta, error) {
	return nil, errors.New("boom")
}
func (errorTraceMetaRepo) List(context.Context, *domain.TraceFilter) ([]*domain.TraceListResult, error) {
	return nil, nil
}
func (errorTraceMetaRepo) ListByCheck(context.Context, string, string, string) ([]*domain.TraceMeta, error) {
	return nil, nil
}
func (errorTraceMetaRepo) ListBefore(context.Context, time.Time, bool) ([]*domain.TraceMeta, error) {
	return nil, nil
}
func (errorTraceMetaRepo) ListRunning(context.Context) ([]*domain.TraceMeta, error) {
	return nil, nil
}
func (errorTraceMetaRepo) Delete(context.Context, string) error { return nil }
func (errorTraceMetaRepo) MarkFailed(context.Context, string, string) (bool, error) {
	return false, errors.New("boom")
}
func (errorTraceMetaRepo) Stats(context.Context, string) (int, time.Time, error) {
	return 0, time.Time{}, nil
}

func TestAttributionMarkFailedRepoError(t *testing.T) {
	asvc := NewAttributionService(nil, nil, errorTraceMetaRepo{}, testLogger())
	if asvc.MarkFailed(context.Background(), "t1", "reason") {
		t.Fatal("expected false when the repo errors")
	}
}

// TestAttributionIngestGitRemoteFallback verifies that a local (non-CI) run,
// which emits "dagger.io/git.remote" but not "dagger.io/ci.repo", still gets
// an identity persisted (project_name + ci_repo) and can auto-assign a group.
func TestAttributionIngestGitRemoteFallback(t *testing.T) {
	asvc, gsvc, usvc, _ := newAttributionForTest(t)
	ctx := context.Background()
	u := seedUserSvc(t, usvc, "u1")
	g, _ := gsvc.Create(ctx, "", GroupInput{Name: "G1", AgentAvailable: true, AutoAssignPattern: `^github\.com/.*`})

	asvc.Ingest(ctx, "", "t1", u.ID, "", "github.com/acme/api", "", "v0.21.4", "success", 0, time.Now().UTC())

	meta, _ := asvc.traceMeta.Get(ctx, "t1")
	if meta.ProjectName != "github.com/acme/api" {
		t.Fatalf("project_name = %q, want github.com/acme/api", meta.ProjectName)
	}
	if meta.CIRepo != "github.com/acme/api" {
		t.Fatalf("ci_repo = %q, want github.com/acme/api", meta.CIRepo)
	}
	if meta.GroupID != g.ID {
		t.Fatalf("group_id = %q, want %s (auto-assigned via git remote)", meta.GroupID, g.ID)
	}
}

// TestAttributionIngestCIRepoPrecedence verifies the CI repo slug wins over
// the git remote when both are present (existing behavior preserved).
func TestAttributionIngestCIRepoPrecedence(t *testing.T) {
	asvc, _, usvc, _ := newAttributionForTest(t)
	ctx := context.Background()
	u := seedUserSvc(t, usvc, "u1")

	asvc.Ingest(ctx, "", "t1", u.ID, "github.com/ci/slug", "github.com/git/remote", "github", "v0.21.4", "success", 0, time.Now().UTC())

	meta, _ := asvc.traceMeta.Get(ctx, "t1")
	if meta.ProjectName != "github.com/ci/slug" {
		t.Fatalf("project_name = %q, want github.com/ci/slug (ci.repo wins)", meta.ProjectName)
	}
	if meta.CIRepo != "github.com/ci/slug" {
		t.Fatalf("ci_repo = %q, want github.com/ci/slug", meta.CIRepo)
	}
}

// TestAttributionIngestBoundsFields verifies hostile OTLP values are bounded
// before persistence (CWE-770): oversized trace IDs are dropped and
// oversized span fields are treated as absent.
func TestAttributionIngestBoundsFields(t *testing.T) {
	asvc, _, usvc, r := newAttributionForTest(t)
	ctx := context.Background()
	u := seedUserSvc(t, usvc, "u1")

	// Oversized trace ID: dropped entirely.
	asvc.Ingest(ctx, "", strings.Repeat("t", maxIngestFieldLen+1), u.ID, "github.com/acme/api", "", "", "", "", 0, time.Time{})
	if _, err := asvc.traceMeta.Get(ctx, strings.Repeat("t", maxIngestFieldLen+1)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("oversized trace_id should not be persisted: %v", err)
	}

	// Oversized ci_repo: treated as absent (no project row created).
	asvc.Ingest(ctx, "", "t-big-repo", u.ID, strings.Repeat("r", maxIngestFieldLen+1), "", "github", "v0.21.4", "success", 0, time.Time{})
	meta, err := asvc.traceMeta.Get(ctx, "t-big-repo")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if meta.CIRepo != "" || meta.ProjectName != "" {
		t.Fatalf("oversized ci_repo should be dropped, got %q/%q", meta.CIRepo, meta.ProjectName)
	}
	projects, _ := r.projects.List(ctx)
	if len(projects) != 0 {
		t.Fatalf("no project should be created for oversized ci_repo, got %d", len(projects))
	}
}

func TestAttributionIngestProjectMappingAssigns(t *testing.T) {
	asvc, gsvc, usvc, r := newAttributionWithMapper(t, []domain.ProjectMappingRule{
		{Pattern: `^github\.com/acme/.*`, Group: "acme"},
	})
	ctx := context.Background()
	u := seedUserSvc(t, usvc, "u1")
	g, _ := gsvc.Create(ctx, "", GroupInput{Name: "acme", AgentAvailable: true})

	asvc.Ingest(ctx, "", "t1", u.ID, "github.com/acme/api", "", "github", "v0.21.4", "success", 0, time.Now().UTC())

	meta, _ := asvc.traceMeta.Get(ctx, "t1")
	if meta.GroupID != g.ID {
		t.Fatalf("group_id = %q, want %s (mapped)", meta.GroupID, g.ID)
	}
	proj, err := r.projects.GetByName(ctx, "", "github.com/acme/api")
	if err != nil {
		t.Fatalf("GetByName: %v", err)
	}
	if proj.GroupID != g.ID {
		t.Fatalf("project group_id = %q, want %s (persisted)", proj.GroupID, g.ID)
	}
}

func TestAttributionIngestProjectMappingPrecedenceExplicitWins(t *testing.T) {
	asvc, gsvc, usvc, _ := newAttributionWithMapper(t, []domain.ProjectMappingRule{
		{Pattern: `^github\.com/acme/.*`, Group: "mapped"},
	})
	ctx := context.Background()
	u := seedUserSvc(t, usvc, "u1")
	gExplicit, _ := gsvc.Create(ctx, "", GroupInput{Name: "explicit", AgentAvailable: true})
	gsvc.Create(ctx, "", GroupInput{Name: "mapped", AgentAvailable: true})
	asvc.projects.Create(ctx, "", "github.com/acme/api", gExplicit.ID)

	asvc.Ingest(ctx, "", "t1", u.ID, "github.com/acme/api", "", "github", "v0.21.4", "success", 0, time.Now().UTC())

	meta, _ := asvc.traceMeta.Get(ctx, "t1")
	if meta.GroupID != gExplicit.ID {
		t.Fatalf("group_id = %q, want %s (explicit assignment wins)", meta.GroupID, gExplicit.ID)
	}
}

func TestAttributionIngestProjectMappingAuthoritativeOverAutoAssign(t *testing.T) {
	asvc, gsvc, usvc, _ := newAttributionWithMapper(t, []domain.ProjectMappingRule{
		{Pattern: `^github\.com/acme/.*`, Group: "mapped"},
	})
	ctx := context.Background()
	u := seedUserSvc(t, usvc, "u1")
	gsvc.Create(ctx, "", GroupInput{Name: "auto", AgentAvailable: true, AutoAssignPattern: `^github\.com/.*`})
	gMapped, _ := gsvc.Create(ctx, "", GroupInput{Name: "mapped", AgentAvailable: true})

	asvc.Ingest(ctx, "", "t1", u.ID, "github.com/acme/api", "", "github", "v0.21.4", "success", 0, time.Now().UTC())

	meta, _ := asvc.traceMeta.Get(ctx, "t1")
	if meta.GroupID != gMapped.ID {
		t.Fatalf("group_id = %q, want %s (mapping is authoritative over auto-assign)", meta.GroupID, gMapped.ID)
	}
}

func TestAttributionIngestProjectMappingNoMatchFallsBackToAutoAssign(t *testing.T) {
	asvc, gsvc, usvc, _ := newAttributionWithMapper(t, []domain.ProjectMappingRule{
		{Pattern: `^github\.com/other/.*`, Group: "mapped"},
	})
	ctx := context.Background()
	u := seedUserSvc(t, usvc, "u1")
	gAuto, _ := gsvc.Create(ctx, "", GroupInput{Name: "auto", AgentAvailable: true, AutoAssignPattern: `^github\.com/.*`})
	gsvc.Create(ctx, "", GroupInput{Name: "mapped", AgentAvailable: true})

	asvc.Ingest(ctx, "", "t1", u.ID, "github.com/acme/api", "", "github", "v0.21.4", "success", 0, time.Now().UTC())

	meta, _ := asvc.traceMeta.Get(ctx, "t1")
	if meta.GroupID != gAuto.ID {
		t.Fatalf("group_id = %q, want %s (no rule match falls back to auto-assign)", meta.GroupID, gAuto.ID)
	}
}

func TestAttributionIngestProjectMappingMissingGroupSkipped(t *testing.T) {
	asvc, gsvc, usvc, _ := newAttributionWithMapper(t, []domain.ProjectMappingRule{
		{Pattern: `^github\.com/acme/.*`, Group: "missing"},
	})
	ctx := context.Background()
	u := seedUserSvc(t, usvc, "u1")
	// An auto-assign group also matches; the matched rule must NOT fall through.
	gsvc.Create(ctx, "", GroupInput{Name: "auto", AgentAvailable: true, AutoAssignPattern: `^github\.com/.*`})

	asvc.Ingest(ctx, "", "t1", u.ID, "github.com/acme/api", "", "github", "v0.21.4", "success", 0, time.Now().UTC())

	meta, _ := asvc.traceMeta.Get(ctx, "t1")
	if meta.GroupID != "" {
		t.Fatalf("group_id = %q, want empty (missing target skipped, no fallthrough)", meta.GroupID)
	}
}

func TestAttributionIngestProjectMappingFirstMatchWins(t *testing.T) {
	asvc, gsvc, usvc, _ := newAttributionWithMapper(t, []domain.ProjectMappingRule{
		{Pattern: `^github\.com/acme/.*`, Group: "first"},
		{Pattern: `^github\.com/.*`, Group: "second"},
	})
	ctx := context.Background()
	u := seedUserSvc(t, usvc, "u1")
	gFirst, _ := gsvc.Create(ctx, "", GroupInput{Name: "first", AgentAvailable: true})
	gsvc.Create(ctx, "", GroupInput{Name: "second", AgentAvailable: true})

	asvc.Ingest(ctx, "", "t1", u.ID, "github.com/acme/api", "", "github", "v0.21.4", "success", 0, time.Now().UTC())

	meta, _ := asvc.traceMeta.Get(ctx, "t1")
	if meta.GroupID != gFirst.ID {
		t.Fatalf("group_id = %q, want %s (first match wins)", meta.GroupID, gFirst.ID)
	}
}

func TestAttributionIngestProjectMappingEmptyConfigPreservesBehavior(t *testing.T) {
	asvc, gsvc, usvc, _ := newAttributionForTest(t)
	ctx := context.Background()
	u := seedUserSvc(t, usvc, "u1")
	gAuto, _ := gsvc.Create(ctx, "", GroupInput{Name: "auto", AgentAvailable: true, AutoAssignPattern: `^github\.com/.*`})

	asvc.Ingest(ctx, "", "t1", u.ID, "github.com/acme/api", "", "github", "v0.21.4", "success", 0, time.Now().UTC())

	meta, _ := asvc.traceMeta.Get(ctx, "t1")
	if meta.GroupID != gAuto.ID {
		t.Fatalf("group_id = %q, want %s (empty config preserves auto-assign)", meta.GroupID, gAuto.ID)
	}
}
