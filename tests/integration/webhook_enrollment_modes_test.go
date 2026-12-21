package integration

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// TestWebhookEnrollmentModes walks every enrollment mode against every event
// type with HMAC-signed payloads and asserts the dispatch decision:
//
//   - checks:    a check run record is created and one check Job is dispatched.
//   - workflows: a checks-inclusive workflow runs and NO check Job is dispatched.
//   - telemetry: nothing runs locally; the delivery is ignored as telemetry_only.
func TestWebhookEnrollmentModes(t *testing.T) {
	checkRunner := &recordingCheckRunner{}
	flowRunner := &recordingWorkflowRunner{}
	env := newIssue91Env(t, checkRunner, flowRunner)

	cases := []struct {
		name     string
		mode     string
		event    string
		ignored  string // expected ignored reason; "" when the delivery is accepted
		wantJob  bool   // one check Job must be dispatched
		wantFlow bool   // one workflow run must be started
	}{
		{name: "checks mode dispatches push", mode: domain.EnrollmentModeChecks, event: "push", wantJob: true},
		{name: "checks mode dispatches pull request", mode: domain.EnrollmentModeChecks, event: "pull_request", wantJob: true},
		{name: "workflows mode runs the checks-inclusive workflow on push", mode: domain.EnrollmentModeWorkflows, event: "push", wantFlow: true},
		{name: "workflows mode runs the checks-inclusive workflow on pull request", mode: domain.EnrollmentModeWorkflows, event: "pull_request", wantFlow: true},
		{name: "telemetry mode ignores push", mode: domain.EnrollmentModeTelemetry, event: "push", ignored: "telemetry_only"},
		{name: "telemetry mode ignores pull request", mode: domain.EnrollmentModeTelemetry, event: "pull_request", ignored: "telemetry_only"},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoName := fmt.Sprintf("acme/enroll-%d", i)
			sha := fmt.Sprintf("enroll%02dsha", i)
			env.setSetting(t, repoName, tc.mode)
			projID := env.projectID(t, repoName)
			if tc.mode == domain.EnrollmentModeWorkflows {
				env.syncWorkflows(t, projID, checksInclusiveWorkflow("ci"))
			}

			payload := pushPayload(repoName, sha)
			if tc.event == "pull_request" {
				payload = pullRequestPayload(repoName, sha, 40+i)
			}

			jobsBefore, flowsBefore := checkRunner.count(), len(flowRunner.snapshot())
			resp, body := env.post(t, tc.event, payload) //nolint:bodyclose // post closes the body

			if tc.ignored != "" {
				if reason := ignoredReason(t, resp.StatusCode, body); reason != tc.ignored {
					t.Fatalf("ignored reason = %q, want %q (body=%s)", reason, tc.ignored, body)
				}
				if env.checkRunExists(t, checkRunID(sha)) {
					t.Fatal("an ignored delivery must not create a check run record")
				}
				if got := len(env.workflowRuns(t, projID)); got != 0 {
					t.Fatalf("workflow runs = %d, want 0 for an ignored delivery", got)
				}
			} else if resp.StatusCode != http.StatusOK {
				t.Fatalf("webhook status = %d body=%s", resp.StatusCode, body)
			}

			jobs, flows := checkRunner.count()-jobsBefore, len(flowRunner.snapshot())-flowsBefore
			switch {
			case tc.wantJob:
				if jobs != 1 {
					t.Fatalf("check jobs = %d, want 1 (body=%s)", jobs, body)
				}
				if flows != 0 {
					t.Fatalf("workflow runs = %d, want 0", flows)
				}
				record := env.checkRun(t, checkRunID(sha))
				if record.Status != "running" {
					t.Fatalf("check run status = %q, want running", record.Status)
				}
				if record.Repo != repoName {
					t.Fatalf("check run repo = %q, want %q", record.Repo, repoName)
				}
			case tc.wantFlow:
				if jobs != 0 {
					t.Fatalf("check jobs = %d, want 0: a checks-inclusive workflow replaces checks dispatch", jobs)
				}
				if env.checkRunExists(t, checkRunID(sha)) {
					t.Fatal("workflows mode must not create a separate check run record")
				}
				runs := env.workflowRuns(t, projID)
				if len(runs) != 1 || runs[0].Workflow != "ci" || runs[0].SHA != sha {
					t.Fatalf("workflow runs = %+v, want one ci run for %s", runs, sha)
				}
			default:
				if jobs != 0 || flows != 0 {
					t.Fatalf("jobs = %d flows = %d, want none", jobs, flows)
				}
			}
		})
	}
}
