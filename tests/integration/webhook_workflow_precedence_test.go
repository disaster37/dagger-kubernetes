package integration

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// TestWebhookWorkflowPrecedence covers the issue #91 D3 orchestration rules in
// workflows mode:
//
//   - a checks-inclusive workflow (root checks: true, or a checks-equivalent
//     call such as checks:lint) suppresses the separate checks dispatch;
//   - a workflow without checks runs alongside checks;
//   - a parse failure fails closed (500) instead of silently falling back to
//     checks, because the operator explicitly chose workflow-driven CI.
func TestWebhookWorkflowPrecedence(t *testing.T) {
	cases := []struct {
		name string
		mode string
		// catalog defs seeded into the indexed workflow catalog.
		defs []*domain.WorkflowDef
		// repoFiles configures the mock forge API (slow path) when the catalog
		// is empty. nil leaves the repo without workflow files.
		repoFiles map[string]string
		event     string
		wantJob   bool
		wantFlow  bool
		wantCode  int
	}{
		{
			name:  "root checks flag suppresses checks dispatch",
			mode:  domain.EnrollmentModeWorkflows,
			defs:  []*domain.WorkflowDef{checksInclusiveWorkflow("ci")},
			event: "push", wantFlow: true, wantCode: http.StatusOK,
		},
		{
			name: "checks-equivalent call suppresses checks dispatch",
			mode: domain.EnrollmentModeWorkflows,
			defs: []*domain.WorkflowDef{{
				Workflow: domain.Workflow{
					Name: "ci",
					On:   domain.WorkflowTriggers{Push: true, PullRequest: true},
					Jobs: map[string]domain.WorkflowJob{"lint": {Call: "checks:lint"}},
				},
			}},
			event: "push", wantFlow: true, wantCode: http.StatusOK,
		},
		{
			name: "test-prefixed call suppresses checks dispatch",
			mode: domain.EnrollmentModeWorkflows,
			defs: []*domain.WorkflowDef{{
				Workflow: domain.Workflow{
					Name: "ci",
					On:   domain.WorkflowTriggers{PullRequest: true},
					Jobs: map[string]domain.WorkflowJob{"unit": {Call: "test:unit"}},
				},
			}},
			event: "pull_request", wantFlow: true, wantCode: http.StatusOK,
		},
		{
			name:  "workflow without checks runs alongside checks",
			mode:  domain.EnrollmentModeWorkflows,
			defs:  []*domain.WorkflowDef{plainWorkflow("release")},
			event: "push", wantJob: true, wantFlow: true, wantCode: http.StatusOK,
		},
		{
			name: "workflow not matching the event dispatches checks",
			mode: domain.EnrollmentModeWorkflows,
			defs: []*domain.WorkflowDef{{
				Workflow: domain.Workflow{
					Name: "release-only",
					On:   domain.WorkflowTriggers{Release: true},
					Jobs: map[string]domain.WorkflowJob{"publish": {Call: "publish"}},
				},
			}},
			event: "push", wantJob: true, wantCode: http.StatusOK,
		},
		{
			name:  "unparseable workflow fails closed in workflows mode",
			mode:  domain.EnrollmentModeWorkflows,
			event: "push", wantCode: http.StatusInternalServerError,
			repoFiles: map[string]string{".dagger/workflows/broken.yaml": "name: ci\non: [\n"},
		},
		{
			name:  "unparseable workflow falls back to checks in checks mode",
			mode:  domain.EnrollmentModeChecks,
			event: "push", wantJob: true, wantCode: http.StatusOK,
			repoFiles: map[string]string{".dagger/workflows/broken.yaml": "name: ci\non: [\n"},
		},
	}

	checkRunner := &recordingCheckRunner{}
	flowRunner := &recordingWorkflowRunner{}
	env := newIssue91Env(t, checkRunner, flowRunner)

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoName := fmt.Sprintf("acme/precedence-%d", i)
			sha := fmt.Sprintf("precedence%02dsha", i)
			env.setSetting(t, repoName, tc.mode)
			projID := env.projectID(t, repoName)
			if len(tc.defs) > 0 {
				env.syncWorkflows(t, projID, tc.defs...)
			}
			if len(tc.repoFiles) > 0 {
				paths := make([]string, 0, len(tc.repoFiles))
				for p := range tc.repoFiles {
					paths = append(paths, p)
				}
				env.github.setRepoFiles(paths, tc.repoFiles)
			}

			jobsBefore, flowsBefore := checkRunner.count(), len(flowRunner.snapshot())
			payload := pushPayload(repoName, sha)
			if tc.event == "pull_request" {
				payload = pullRequestPayload(repoName, sha, 77)
			}
			resp, body := env.post(t, tc.event, payload) //nolint:bodyclose // post closes the body
			if resp.StatusCode != tc.wantCode {
				t.Fatalf("webhook status = %d, want %d (body=%s)", resp.StatusCode, tc.wantCode, body)
			}

			jobs, flows := checkRunner.count()-jobsBefore, len(flowRunner.snapshot())-flowsBefore
			if tc.wantJob && jobs != 1 {
				t.Fatalf("check jobs = %d, want 1 (body=%s)", jobs, body)
			}
			if !tc.wantJob && jobs != 0 {
				t.Fatalf("check jobs = %d, want 0 (body=%s)", jobs, body)
			}
			if tc.wantFlow && flows != 1 {
				t.Fatalf("workflow calls = %d, want 1 (body=%s)", flows, body)
			}
			if !tc.wantFlow && flows != 0 {
				t.Fatalf("workflow calls = %d, want 0 (body=%s)", flows, body)
			}

			switch tc.wantCode {
			case http.StatusInternalServerError:
				// Fail closed: nothing dispatched, no record stranded.
				if env.checkRunExists(t, checkRunID(sha)) {
					t.Fatal("a failed workflow lookup must not create a check run record")
				}
				if got := len(env.workflowRuns(t, projID)); got != 0 {
					t.Fatalf("workflow runs = %d, want 0", got)
				}
			default:
				hasRecord := env.checkRunExists(t, checkRunID(sha))
				if tc.wantJob != hasRecord {
					t.Fatalf("check run record exists = %v, want %v", hasRecord, tc.wantJob)
				}
				if tc.wantFlow {
					runs := env.workflowRuns(t, projID)
					if len(runs) != 1 {
						t.Fatalf("workflow runs = %+v, want 1", runs)
					}
					if runs[0].SHA != sha {
						t.Fatalf("workflow run sha = %q, want %q", runs[0].SHA, sha)
					}
				}
			}
		})
	}
}

// TestWebhookWorkflowModeIdempotent proves a duplicate delivery does not
// double-start a checks-inclusive workflow (issue #91, D3 idempotency).
func TestWebhookWorkflowModeIdempotent(t *testing.T) {
	checkRunner := &recordingCheckRunner{}
	flowRunner := &recordingWorkflowRunner{}
	env := newIssue91Env(t, checkRunner, flowRunner)

	const repoName, sha = "acme/precedence-idempotent", "idempotentsha001"
	env.setSetting(t, repoName, domain.EnrollmentModeWorkflows)
	projID := env.projectID(t, repoName)
	env.syncWorkflows(t, projID, checksInclusiveWorkflow("ci"))

	for i := 0; i < 2; i++ {
		resp, body := env.post(t, "push", pushPayload(repoName, sha)) //nolint:bodyclose // post closes the body
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("delivery %d status = %d body=%s", i+1, resp.StatusCode, body)
		}
	}
	if runs := env.workflowRuns(t, projID); len(runs) != 1 {
		t.Fatalf("workflow runs = %d, want 1 for a duplicate delivery", len(runs))
	}
	if checkRunner.count() != 0 {
		t.Fatalf("check jobs = %d, want 0", checkRunner.count())
	}
}
