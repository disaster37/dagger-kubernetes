package integration

import (
	"bytes"
	"context"
	"net/http"
	"testing"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// TestWebhookApprovalTag exercises the /dagger-approve PR comment flow
// (issue #91, D6/D7) against a mock GitHub API: tag parsing, collaborator
// permission verification, the payload author_association cross-check, SHA
// binding, external-user rejection, replay idempotency and out-of-order
// delivery.
//
// CRITICAL: `include-secrets` requires BOTH GitHub admin permission on the repo
// AND the dagger org-admin role, resolved by mapping the commenter's GitHub
// login to a local user (GetUserID -> GetByOAuth("github", numericID) ->
// IsOrgAdmin). When either check fails the WHOLE tag is rejected — never
// silently downgraded to a secrets-less approval.
func TestWebhookApprovalTag(t *testing.T) {
	checkRunner := &recordingCheckRunner{}
	env := newIssue91Env(t, checkRunner, nil)
	ctx := context.Background()

	// Local dagger users keyed by GitHub numeric id (the storage convention
	// used by the GitHub OAuth login flow).
	owner := &domain.User{ID: "u-tag-owner", Username: "gh-owner", Role: domain.RoleUser, OAuthProvider: "github", OAuthID: "4242"}
	if err := env.userRepo.Create(ctx, owner); err != nil {
		t.Fatalf("create owner: %v", err)
	}
	if err := env.orgs.SetMember(ctx, issue91Org, owner.ID, domain.OrgAdmin); err != nil {
		t.Fatalf("org admin membership: %v", err)
	}
	maint := &domain.User{ID: "u-tag-maint", Username: "gh-maint", Role: domain.RoleUser, OAuthProvider: "github", OAuthID: "5252"}
	if err := env.userRepo.Create(ctx, maint); err != nil {
		t.Fatalf("create maintainer: %v", err)
	}
	env.github.setUserID("owner", 4242)
	env.github.setUserID("maint", 5252)
	env.github.setUserID("writer", 6262)

	const repoName = "acme/approval-tag"
	env.setSetting(t, repoName, domain.EnrollmentModeChecks)

	// holdFork holds a fork PR in waiting_approval, the state the approval tag
	// transitions.
	holdFork := func(t *testing.T, sha string, prNumber int) {
		t.Helper()
		resp, body := env.post(t, "pull_request", forkPullRequestPayload(repoName, sha, prNumber)) //nolint:bodyclose // postTo closes the body before returning
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("fork pr status = %d body=%s", resp.StatusCode, body)
		}
		if !env.checkRunExists(t, checkRunID(sha)) {
			t.Fatalf("fork PR %s must be held for approval (body=%s)", sha, body)
		}
		record := env.checkRun(t, checkRunID(sha))
		if record.Status != "waiting_approval" {
			t.Fatalf("fork PR status = %q, want waiting_approval", record.Status)
		}
	}

	t.Run("include-secrets requires github admin and dagger org admin", func(t *testing.T) {
		cases := []struct {
			name        string
			login       string
			permission  string
			association string
			wantIgnored string
			wantSecrets bool
		}{
			{
				name:  "admin permission plus org admin approves with secrets",
				login: "owner", permission: "admin", association: "OWNER",
				wantSecrets: true,
			},
			{
				name:  "admin permission without dagger org admin is rejected",
				login: "maint", permission: "admin", association: "MEMBER",
				wantIgnored: "approval_include_secrets_unverified",
			},
			{
				name:  "admin permission without a local dagger user is rejected",
				login: "stranger", permission: "admin", association: "COLLABORATOR",
				wantIgnored: "approval_include_secrets_unverified",
			},
			{
				name:  "write permission cannot request secrets",
				login: "writer", permission: "write", association: "COLLABORATOR",
				wantIgnored: "approval_unauthorized",
			},
		}
		for i, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				sha := []string{"inclsec1sha", "inclsec2sha", "inclsec3sha", "inclsec4sha"}[i]
				prNumber := 100 + i
				env.github.setPermission(tc.login, tc.permission)
				holdFork(t, sha, prNumber)

				before := checkRunner.count()
				resp, body := env.post(t, "issue_comment", //nolint:bodyclose // postTo closes the body before returning
					issueCommentPayload(repoName, sha, tc.login, tc.association, "/dagger-approve include-secrets", prNumber))

				if tc.wantIgnored != "" {
					if reason := ignoredReason(t, resp.StatusCode, body); reason != tc.wantIgnored {
						t.Fatalf("ignored reason = %q, want %q (body=%s)", reason, tc.wantIgnored, body)
					}
					if got := checkRunner.count(); got != before {
						t.Fatalf("rejected include-secrets dispatched %d jobs, want 0", got-before)
					}
					record := env.checkRun(t, checkRunID(sha))
					if record.Status != "waiting_approval" {
						t.Fatalf("rejected tag must not approve the run: status = %q", record.Status)
					}
					if record.IncludeSecrets {
						t.Fatal("a rejected tag must never enable secrets (no silent downgrade)")
					}
					if record.ApprovalTagSHA != "" || record.ApprovedBy != "" {
						t.Fatalf("rejected tag must not record an approval: %+v", record)
					}
					return
				}

				if resp.StatusCode != http.StatusOK {
					t.Fatalf("approval status = %d body=%s", resp.StatusCode, body)
				}
				if got := checkRunner.count() - before; got != 1 {
					t.Fatalf("dispatched jobs = %d, want 1 (body=%s)", got, body)
				}
				record := env.checkRun(t, checkRunID(sha))
				if record.Status != "running" {
					t.Fatalf("status = %q, want running", record.Status)
				}
				if record.IncludeSecrets != tc.wantSecrets {
					t.Fatalf("include_secrets = %v, want %v", record.IncludeSecrets, tc.wantSecrets)
				}
				if record.ApprovedBy != "tag:"+tc.login {
					t.Fatalf("approved_by = %q, want tag:%s", record.ApprovedBy, tc.login)
				}
				if record.ApprovalTagSHA != sha || record.ApprovalTagBy != tc.login || record.ApprovalTagAt == nil {
					t.Fatalf("approval tag binding not recorded: %+v", record)
				}
			})
		}
	})

	t.Run("plain approve by a write collaborator runs without secrets", func(t *testing.T) {
		const sha = "plainapprovesha"
		env.github.setPermission("writer", "write")
		holdFork(t, sha, 111)

		before := checkRunner.count()
		resp, body := env.post(t, "issue_comment", //nolint:bodyclose // postTo closes the body before returning
			issueCommentPayload(repoName, sha, "writer", "COLLABORATOR", "/dagger-approve", 111))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("approval status = %d body=%s", resp.StatusCode, body)
		}
		if got := checkRunner.count() - before; got != 1 {
			t.Fatalf("dispatched jobs = %d, want 1", got)
		}
		record := env.checkRun(t, checkRunID(sha))
		if record.Status != "running" || record.IncludeSecrets {
			t.Fatalf("record = %+v, want running without secrets", record)
		}
	})

	t.Run("external commenter is rejected", func(t *testing.T) {
		const sha = "externalsha"
		env.github.setPermission("outsider", "read")
		holdFork(t, sha, 112)

		before := checkRunner.count()
		resp, body := env.post(t, "issue_comment", //nolint:bodyclose // post closes the body
			issueCommentPayload(repoName, sha, "outsider", "NONE", "/dagger-approve", 112))
		if reason := ignoredReason(t, resp.StatusCode, body); reason != "approval_unauthorized" {
			t.Fatalf("ignored reason = %q, want approval_unauthorized", reason)
		}
		if checkRunner.count() != before {
			t.Fatal("an external commenter must not dispatch a run")
		}
		if record := env.checkRun(t, checkRunID(sha)); record.Status != "waiting_approval" {
			t.Fatalf("status = %q, want waiting_approval", record.Status)
		}
	})

	t.Run("payload author_association alone is not trusted", func(t *testing.T) {
		// The API says "write" but the payload claims OWNER: the API wins and
		// an unprivileged permission is rejected.
		const sha = "assocspoofsha"
		env.github.setPermission("spoofer", "read")
		holdFork(t, sha, 113)

		resp, body := env.post(t, "issue_comment", //nolint:bodyclose // post closes the body
			issueCommentPayload(repoName, sha, "spoofer", "OWNER", "/dagger-approve", 113))
		if reason := ignoredReason(t, resp.StatusCode, body); reason != "approval_unauthorized" {
			t.Fatalf("ignored reason = %q, want approval_unauthorized", reason)
		}

		// ... and the reverse: a privileged API permission with an external
		// association is rejected as well (defense in depth).
		const sha2 = "assocnone2sha"
		env.github.setPermission("nobody", "write")
		holdFork(t, sha2, 114)
		resp, body = env.post(t, "issue_comment", //nolint:bodyclose // post closes the body
			issueCommentPayload(repoName, sha2, "nobody", "NONE", "/dagger-approve", 114))
		if reason := ignoredReason(t, resp.StatusCode, body); reason != "approval_unauthorized" {
			t.Fatalf("ignored reason = %q, want approval_unauthorized", reason)
		}
	})

	t.Run("collaborator API failure fails closed", func(t *testing.T) {
		const sha = "apifailuresha"
		env.github.setPermission("owner", "admin")
		holdFork(t, sha, 115)

		env.github.setFailure(false, true)
		t.Cleanup(func() { env.github.setFailure(false, false) })
		before := checkRunner.count()
		resp, body := env.post(t, "issue_comment", //nolint:bodyclose // post closes the body
			issueCommentPayload(repoName, sha, "owner", "OWNER", "/dagger-approve include-secrets", 115))
		if reason := ignoredReason(t, resp.StatusCode, body); reason != "approval_unauthorized" {
			t.Fatalf("ignored reason = %q, want approval_unauthorized", reason)
		}
		if checkRunner.count() != before {
			t.Fatal("a permission-check failure must not dispatch a run")
		}
	})

	t.Run("non approval comment is ignored", func(t *testing.T) {
		const sha = "notatagsha"
		env.github.setPermission("owner", "admin")
		holdFork(t, sha, 116)

		for _, comment := range []string{"please review this", "/dagger-approve-evil", "/dagger-approve please"} {
			resp, body := env.post(t, "issue_comment", //nolint:bodyclose // post closes the body
				issueCommentPayload(repoName, sha, "owner", "OWNER", comment, 116))
			if reason := ignoredReason(t, resp.StatusCode, body); reason != "not_approval_tag" {
				t.Fatalf("comment %q: ignored reason = %q, want not_approval_tag", comment, reason)
			}
		}
	})

	t.Run("maintain permission is excluded from fork approval", func(t *testing.T) {
		// ADR-077 revision: the fork approval roles are {admin, write} only.
		// A forge maintainer cannot start an untrusted fork pipeline.
		const sha = "maintaindeniedsha"
		env.github.setPermission("maintrole", "maintain")
		holdFork(t, sha, 120)

		before := checkRunner.count()
		resp, body := env.post(t, "issue_comment", //nolint:bodyclose // post closes the body
			issueCommentPayload(repoName, sha, "maintrole", "MEMBER", "/dagger-approve", 120))
		if reason := ignoredReason(t, resp.StatusCode, body); reason != "approval_unauthorized" {
			t.Fatalf("ignored reason = %q, want approval_unauthorized", reason)
		}
		if got := checkRunner.count() - before; got != 0 {
			t.Fatalf("a maintainer approval dispatched %d jobs, want 0", got)
		}
		if record := env.checkRun(t, checkRunID(sha)); record.Status != "waiting_approval" {
			t.Fatalf("status = %q, want waiting_approval", record.Status)
		}
	})

	t.Run("tag on a different pull request is rejected", func(t *testing.T) {
		// The same head SHA can appear on several PRs; the tag must bind to the
		// PR it was written on, never to a same-SHA record from another PR.
		const sha = "crossprbindsha01"
		env.github.setPermission("owner", "admin")
		holdFork(t, sha, 121)

		before := checkRunner.count()
		resp, body := env.post(t, "issue_comment", //nolint:bodyclose // post closes the body
			issueCommentPayload(repoName, sha, "owner", "OWNER", "/dagger-approve", 122))
		if reason := ignoredReason(t, resp.StatusCode, body); reason != "approval_pr_mismatch" {
			t.Fatalf("ignored reason = %q, want approval_pr_mismatch", reason)
		}
		if got := checkRunner.count() - before; got != 0 {
			t.Fatalf("a cross-PR tag dispatched %d jobs, want 0", got)
		}
		if record := env.checkRun(t, checkRunID(sha)); record.Status != "waiting_approval" {
			t.Fatalf("status = %q, want waiting_approval", record.Status)
		}
	})

	t.Run("replayed approval is idempotent", func(t *testing.T) {
		const sha = "replaysha"
		env.github.setPermission("owner", "admin")
		holdFork(t, sha, 117)

		payload := issueCommentPayload(repoName, sha, "owner", "OWNER", "/dagger-approve", 117)
		before := checkRunner.count()
		if resp, body := env.post(t, "issue_comment", payload); resp.StatusCode != http.StatusOK { //nolint:bodyclose // post closes the body
			t.Fatalf("first approval status = %d body=%s", resp.StatusCode, body)
		}
		first := env.checkRun(t, checkRunID(sha))
		if first.Status != "running" {
			t.Fatalf("status = %q, want running", first.Status)
		}
		resp, body := env.post(t, "issue_comment", payload) //nolint:bodyclose // post closes the body
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("replay status = %d body=%s", resp.StatusCode, body)
		}
		if got := checkRunner.count() - before; got != 1 {
			t.Fatalf("dispatched jobs = %d, want 1: a replayed approval must not re-dispatch", got)
		}
		second := env.checkRun(t, checkRunID(sha))
		if second.ApprovalTagAt == nil || first.ApprovalTagAt == nil || !second.ApprovalTagAt.Equal(*first.ApprovalTagAt) {
			t.Fatalf("replay must not rewrite the approval timestamp: %v vs %v", second.ApprovalTagAt, first.ApprovalTagAt)
		}
	})

	t.Run("approval is bound to the head sha", func(t *testing.T) {
		const approvedSHA, newSHA = "boundsha00000001", "boundsha00000002"
		env.github.setPermission("owner", "admin")
		holdFork(t, approvedSHA, 118)

		before := checkRunner.count()
		if resp, body := env.post(t, "issue_comment", //nolint:bodyclose // post closes the body
			issueCommentPayload(repoName, approvedSHA, "owner", "OWNER", "/dagger-approve", 118)); resp.StatusCode != http.StatusOK {
			t.Fatalf("approval status = %d body=%s", resp.StatusCode, body)
		}
		if got := checkRunner.count() - before; got != 1 {
			t.Fatalf("dispatched jobs = %d, want 1", got)
		}

		// A new commit (synchronize) on the same PR is a new SHA, so the old
		// approval does not carry over: the new record waits again.
		resp, body := env.post(t, "pull_request", forkPullRequestPayload(repoName, newSHA, 118)) //nolint:bodyclose // post closes the body
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("synchronize status = %d body=%s", resp.StatusCode, body)
		}
		record := env.checkRun(t, checkRunID(newSHA))
		if record.Status != "waiting_approval" {
			t.Fatalf("new commit status = %q, want waiting_approval", record.Status)
		}
		if record.ApprovalTagSHA != "" {
			t.Fatalf("approval from the previous sha must not apply: %+v", record)
		}
		if got := checkRunner.count() - before; got != 1 {
			t.Fatalf("dispatched jobs = %d, want 1: the new sha must not run before approval", got)
		}
	})

	t.Run("approval delivered before the pull_request event", func(t *testing.T) {
		const sha = "outofordersha001"
		env.github.setPermission("owner", "admin")

		// issue_comment first: no record exists yet, so the approval is parked.
		before := checkRunner.count()
		resp, body := env.post(t, "issue_comment", //nolint:bodyclose // post closes the body
			issueCommentPayload(repoName, sha, "owner", "OWNER", "/dagger-approve", 119))
		if resp.StatusCode != http.StatusOK || bytes.Contains(body, []byte(`"status":"ignored"`)) {
			t.Fatalf("out-of-order approval status = %d body=%s", resp.StatusCode, body)
		}
		if checkRunner.count() != before {
			t.Fatal("a parked approval must not dispatch before the PR event")
		}

		// pull_request second: the parked approval is consumed and the run
		// starts without waiting again.
		resp, body = env.post(t, "pull_request", forkPullRequestPayload(repoName, sha, 119)) //nolint:bodyclose // post closes the body
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("pr status = %d body=%s", resp.StatusCode, body)
		}
		record := env.checkRun(t, checkRunID(sha))
		if record.Status != "running" {
			t.Fatalf("status = %q, want running from the parked approval", record.Status)
		}
		if record.ApprovedBy != "tag:owner" {
			t.Fatalf("approved_by = %q, want tag:owner", record.ApprovedBy)
		}
		if record.ApprovalTagSHA != sha {
			t.Fatalf("approval_tag_sha = %q, want %q", record.ApprovalTagSHA, sha)
		}
		if got := checkRunner.count() - before; got != 1 {
			t.Fatalf("dispatched jobs = %d, want 1", got)
		}
	})
}

// TestWebhookApprovalTagModeGates covers the interaction of the approval tag
// with the issue #91 enrollment-mode gate and workflows-mode dispatch:
//
//   - a stale waiting_approval record in a repo switched to telemetry mode must
//     NOT be dispatchable via an approval tag (the mode gate wins);
//   - in workflows mode, an approved fork PR starts the checks-inclusive
//     workflow and never dispatches a separate check Job;
//   - an out-of-order approval (comment before the PR event) starts the
//     workflow directly in workflows mode instead of parking forever.
func TestWebhookApprovalTagModeGates(t *testing.T) {
	t.Run("telemetry mode ignores approval tags on stale records", func(t *testing.T) {
		checkRunner := &recordingCheckRunner{}
		env := newIssue91Env(t, checkRunner, nil)
		const repoName = "acme/tag-telemetry"
		env.setSetting(t, repoName, domain.EnrollmentModeChecks)
		env.github.setPermission("owner", "admin")

		// Hold a fork PR while the repo is in checks mode...
		const sha = "telemode000sha"
		resp, body := env.post(t, "pull_request", forkPullRequestPayload(repoName, sha, 201)) //nolint:bodyclose // post closes the body
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("fork pr status = %d body=%s", resp.StatusCode, body)
		}
		if record := env.checkRun(t, checkRunID(sha)); record.Status != "waiting_approval" {
			t.Fatalf("status = %q, want waiting_approval", record.Status)
		}

		// ...then the operator switches the repo to telemetry-only.
		env.setSetting(t, repoName, domain.EnrollmentModeTelemetry)

		before := checkRunner.count()
		resp, body = env.post(t, "issue_comment", //nolint:bodyclose // post closes the body
			issueCommentPayload(repoName, sha, "owner", "OWNER", "/dagger-approve", 201))
		if reason := ignoredReason(t, resp.StatusCode, body); reason != "telemetry_only" {
			t.Fatalf("ignored reason = %q, want telemetry_only", reason)
		}
		if checkRunner.count() != before {
			t.Fatal("a telemetry-mode repo must never dispatch from an approval tag")
		}
		if record := env.checkRun(t, checkRunID(sha)); record.Status != "waiting_approval" {
			t.Fatalf("status = %q, want waiting_approval (approval must not apply)", record.Status)
		}
	})

	t.Run("workflows mode approval starts the workflow, not a check job", func(t *testing.T) {
		checkRunner := &recordingCheckRunner{}
		flowRunner := &recordingWorkflowRunner{}
		env := newIssue91Env(t, checkRunner, flowRunner)
		const repoName = "acme/tag-workflows"
		env.setSetting(t, repoName, domain.EnrollmentModeWorkflows)
		projID := env.projectID(t, repoName)
		env.syncWorkflows(t, projID, checksInclusiveWorkflow())
		env.github.setPermission("owner", "admin")

		const sha = "wffork000000sha"
		// Fork PR in workflows mode: held as the approval vehicle, no workflow yet.
		resp, body := env.post(t, "pull_request", forkPullRequestPayload(repoName, sha, 202)) //nolint:bodyclose // post closes the body
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("fork pr status = %d body=%s", resp.StatusCode, body)
		}
		if record := env.checkRun(t, checkRunID(sha)); record.Status != "waiting_approval" {
			t.Fatalf("status = %q, want waiting_approval", record.Status)
		}
		if got := len(env.workflowRuns(t, projID)); got != 0 {
			t.Fatalf("workflow runs = %d, want 0 before approval", got)
		}

		// Approval tag: the workflow starts and NO check Job is dispatched.
		jobsBefore := checkRunner.count()
		resp, body = env.post(t, "issue_comment", //nolint:bodyclose // post closes the body
			issueCommentPayload(repoName, sha, "owner", "OWNER", "/dagger-approve", 202))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("approval status = %d body=%s", resp.StatusCode, body)
		}
		if got := checkRunner.count() - jobsBefore; got != 0 {
			t.Fatalf("check jobs dispatched = %d, want 0: workflows mode must not run a check Job", got)
		}
		runs := env.workflowRuns(t, projID)
		if len(runs) != 1 || runs[0].Workflow != "ci" || runs[0].SHA != sha || !runs[0].IsFork {
			t.Fatalf("workflow runs = %+v, want one fork ci run for %s", runs, sha)
		}
	})

	t.Run("workflows mode out-of-order approval starts the workflow on the PR event", func(t *testing.T) {
		checkRunner := &recordingCheckRunner{}
		flowRunner := &recordingWorkflowRunner{}
		env := newIssue91Env(t, checkRunner, flowRunner)
		const repoName = "acme/tag-ooo-wf"
		env.setSetting(t, repoName, domain.EnrollmentModeWorkflows)
		projID := env.projectID(t, repoName)
		env.syncWorkflows(t, projID, checksInclusiveWorkflow())
		env.github.setPermission("owner", "admin")

		const sha = "wfoo000000000sha"
		// Comment first: parked as a pending approval.
		resp, body := env.post(t, "issue_comment", //nolint:bodyclose // post closes the body
			issueCommentPayload(repoName, sha, "owner", "OWNER", "/dagger-approve", 203))
		if resp.StatusCode != http.StatusOK || bytes.Contains(body, []byte(`"status":"ignored"`)) {
			t.Fatalf("out-of-order approval status = %d body=%s", resp.StatusCode, body)
		}
		if got := len(env.workflowRuns(t, projID)); got != 0 {
			t.Fatalf("workflow runs = %d, want 0 before the PR event", got)
		}

		// PR event second: the parked approval applies and the workflow starts.
		resp, body = env.post(t, "pull_request", forkPullRequestPayload(repoName, sha, 203)) //nolint:bodyclose // post closes the body
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("pr status = %d body=%s", resp.StatusCode, body)
		}
		runs := env.workflowRuns(t, projID)
		if len(runs) != 1 || runs[0].Workflow != "ci" || runs[0].SHA != sha {
			t.Fatalf("workflow runs = %+v, want one ci run for %s", runs, sha)
		}
		if checkRunner.count() != 0 {
			t.Fatalf("check jobs = %d, want 0 in workflows mode", checkRunner.count())
		}
	})
}
