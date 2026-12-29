package repository

import (
	"context"
	"testing"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// forkScopeCtx returns the resolver context of a fork run credential bound to
// one repository and one run (SEC-001).
func forkScopeCtx(runID, repo string) context.Context {
	return WithGraphQLIdentity(context.Background(), GraphQLIdentity{
		OrgID:  "acme",
		RunID:  runID,
		Repo:   repo,
		IsFork: true,
	})
}

// seedScopeChecks seeds three check runs: the fork's own run, another run of the
// same repository, and a run of a different repository.
func seedScopeChecks(t *testing.T, e *parityEnv) {
	t.Helper()
	seedCheckRun(t, e.checks, &domain.CheckRunRecord{ID: "check-run-fork", OrgID: "acme", Repo: "acme/api", SHA: "sha-fork", Status: "running"})
	seedCheckRun(t, e.checks, &domain.CheckRunRecord{ID: "check-run-other", OrgID: "acme", Repo: "acme/api", SHA: "sha-other", Status: "running"})
	seedCheckRun(t, e.checks, &domain.CheckRunRecord{ID: "check-run-other-repo", OrgID: "acme", Repo: "acme/other", SHA: "sha-other-repo", Status: "running"})
}

// checkCommitSHAs returns the commitSHAs of an Org.checks result.
func checkCommitSHAs(t *testing.T, res map[string]any) map[string]bool {
	t.Helper()
	if hasErrors(res) {
		t.Fatalf("errors: %v", errorMessages(t, res))
	}
	nodes := res["data"].(map[string]any)["org"].(map[string]any)["checks"].(map[string]any)["nodes"].([]any)
	out := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		out[n.(map[string]any)["commitSHA"].(string)] = true
	}
	return out
}

// TestForkRunCredentialSeesOnlyItsOwnRun proves the fork run credential is
// resolver-scoped to its own run: neither a sibling run of the same repository
// nor a run of another repository is visible.
func TestForkRunCredentialSeesOnlyItsOwnRun(t *testing.T) {
	e := newParityEnv(t, false)
	seedScopeChecks(t, e)

	got := checkCommitSHAs(t, execJSON(t, e.g, forkScopeCtx("check-run-fork", "acme/api"), `{ org(name: "acme") { checks { nodes { commitSHA } } } }`, nil))
	if len(got) != 1 || !got["sha-fork"] {
		t.Fatalf("fork credential checks = %v, want only sha-fork", got)
	}

	// A trusted run credential is not run-bound: it keeps the org-scoped,
	// read-only view.
	trusted := WithGraphQLIdentity(context.Background(), GraphQLIdentity{OrgID: "acme"})
	if got := checkCommitSHAs(t, execJSON(t, e.g, trusted, `{ org(name: "acme") { checks { nodes { commitSHA } } } }`, nil)); len(got) != 3 {
		t.Fatalf("trusted credential checks = %v, want all three runs", got)
	}
}

// TestForkRunCredentialCannotReadOtherRepos proves the fork credential cannot
// read another repository's traces, neither by ID nor through the list.
func TestForkRunCredentialCannotReadOtherRepos(t *testing.T) {
	e := newParityEnv(t, false)
	seedTrace(t, e.traces, &domain.TraceMeta{TraceID: "aaaa000000000001", OrgID: "acme", UserID: e.user.ID, CIRepo: "acme/api", Status: "success"})
	seedTrace(t, e.traces, &domain.TraceMeta{TraceID: "aaaa000000000002", OrgID: "acme", UserID: e.user.ID, CIRepo: "acme/other", Status: "success"})
	ctx := forkScopeCtx("check-run-fork", "acme/api")

	own := execJSON(t, e.g, ctx, `{ trace(id: "aaaa000000000001", org: "acme") { id } }`, nil)
	if hasErrors(own) || own["data"].(map[string]any)["trace"] == nil {
		t.Fatalf("own-repo trace must resolve: %v", own)
	}
	other := execJSON(t, e.g, ctx, `{ trace(id: "aaaa000000000002", org: "acme") { id } }`, nil)
	if hasErrors(other) {
		t.Fatalf("cross-repo trace must be null, not an error: %v", other)
	}
	if other["data"].(map[string]any)["trace"] != nil {
		t.Fatalf("cross-repo trace must be null: %v", other)
	}

	list := execJSON(t, e.g, ctx, `{ org(name: "acme") { traces { nodes { id } } } }`, nil)
	if hasErrors(list) {
		t.Fatalf("errors: %v", errorMessages(t, list))
	}
	nodes := list["data"].(map[string]any)["org"].(map[string]any)["traces"].(map[string]any)["nodes"].([]any)
	if len(nodes) != 1 || nodes[0].(map[string]any)["id"] != "aaaa000000000001" {
		t.Fatalf("fork credential traces = %v, want only its own repo", nodes)
	}
}
