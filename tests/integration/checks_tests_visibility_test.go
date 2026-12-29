package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/repository"
)

// seedPushRun creates a check run through a signed push webhook and returns the
// run ID plus the per-run callback token captured by the recording runner.
func seedPushRun(t *testing.T, srv *parityServer, runner *recordingCheckRunner, sha string) (runID, runToken string) {
	t.Helper()
	body := []byte(fmt.Sprintf(`{"ref":"refs/heads/main","after":"%s","repository":{"full_name":"acme/repo","default_branch":"main"}}`, sha))
	if status, respBody := postWebhook(t, srv, "push", "webhook-secret", body); status != http.StatusOK {
		t.Fatalf("webhook status = %d body=%s", status, respBody)
	}
	runID = fmt.Sprintf("check-src-1-%s", sha)
	runToken = runner.tokenFor(runID)
	if runToken == "" {
		t.Fatalf("no check runner token recorded for %s", runID)
	}
	return runID, runToken
}

// TestCheckRunTestsVisibility proves per-test results reach both the check-run
// API (read-time enrichment from the run's trace) and the trace detail endpoint,
// without persisting tests in the replicated record. The trace id is resolved
// server-side (ADR-064): the runner payload's trace_id is deliberately a
// different, valid-looking id and must be ignored in favour of the trace_meta
// backfill.
func TestCheckRunTestsVisibility(t *testing.T) {
	runner := &recordingCheckRunner{}
	srv := newParityServer(t, domain.GraphQLConfig{MaxDepth: 15, MaxSelections: 250, MaxQueryBytes: 65536, MaxParallelism: 10}, nil, nil, runner, nil)
	seedResidualForgeSource(t, srv)
	traceMeta := repository.NewTraceMetaRepo(srv.store)

	const traceID = "0123456789abcdef0123456789abcdef"
	const clientTraceID = "ffffffffffffffffffffffffffffffff"
	srv.traces.set(&domain.TraceInfo{
		TraceID: traceID,
		RootSpan: &domain.SpanNode{
			SpanID: "root", Name: "go test", Status: "success",
			Children: []*domain.SpanNode{
				{
					SpanID: "t1", Name: "TestGet", Status: "success", DurationMS: 42,
					Attributes: map[string]string{"test.case.name": "TestGet", "test.case.result.status": "pass"},
				},
				{
					SpanID: "t2", Name: "TestPut", Status: "success", DurationMS: 7,
					Attributes: map[string]string{"test.case.name": "TestPut", "test.case.result.status": "pass"},
				},
			},
		},
		Status: "success", DurationMS: 49,
	})

	runID, runToken := seedPushRun(t, srv, runner, "abc123")
	if _, body := srv.doWithRunToken(t, fmt.Sprintf("/api/v1/checks/runs/%s/load", runID), map[string]any{ //nolint:bodyclose // doWithRunToken closes the body
		"checks": []string{"go"},
	}, runToken); len(body) == 0 {
		t.Fatal("empty load response")
	}
	// Seed the trace identity the way OTLP ingest would, then complete. The
	// server must ignore the payload's clientTraceID and backfill traceID.
	if err := traceMeta.UpsertIngest(context.Background(), &domain.TraceMeta{
		TraceID: traceID, OrgID: "acme", CheckName: "go", ModuleCommit: "abc123",
	}); err != nil {
		t.Fatalf("seed trace_meta: %v", err)
	}
	if _, body := srv.doWithRunToken(t, fmt.Sprintf("/api/v1/checks/runs/%s/complete", runID), map[string]any{ //nolint:bodyclose // doWithRunToken closes the body
		"checks": []map[string]any{{"name": "go", "state": "success", "trace_id": clientTraceID}},
	}, runToken); len(body) == 0 {
		t.Fatal("empty complete response")
	}

	_, body := srv.do(t, http.MethodGet, fmt.Sprintf("/api/v1/checks/runs/%s", runID), nil) //nolint:bodyclose // do closes the body
	var record domain.CheckRunRecord
	if err := json.Unmarshal(body, &record); err != nil {
		t.Fatalf("decode run: %v (%s)", err, body)
	}
	if len(record.Checks) != 1 || len(record.Checks[0].Tests) != 2 {
		t.Fatalf("check tests = %+v", record.Checks)
	}
	if record.Checks[0].Tests[0].Name != "TestGet" || record.Checks[0].Tests[0].DurationMS != 42 {
		t.Fatalf("first test = %+v", record.Checks[0].Tests[0])
	}

	// The list endpoint enriches too.
	_, listBody := srv.do(t, http.MethodGet, "/api/v1/orgs/acme/checks", nil) //nolint:bodyclose // do closes the body
	var records []domain.CheckRunRecord
	if err := json.Unmarshal(listBody, &records); err != nil || len(records) != 1 {
		t.Fatalf("list = %s err=%v", listBody, err)
	}
	if len(records[0].Checks) != 1 || len(records[0].Checks[0].Tests) != 2 {
		t.Fatalf("listed check tests = %+v", records[0].Checks)
	}

	// The trace detail derives the same flattened list.
	traceResp, traceBody := srv.do(t, http.MethodGet, fmt.Sprintf("/api/v1/traces/%s", traceID), nil) //nolint:bodyclose // do closes the body
	var trace domain.TraceInfo
	if traceResp.StatusCode != http.StatusOK {
		t.Fatalf("trace status = %d body=%s", traceResp.StatusCode, traceBody)
	}
	if err := json.Unmarshal(traceBody, &trace); err != nil {
		t.Fatalf("decode trace: %v (%s)", err, traceBody)
	}
	if len(trace.Tests) != 2 || trace.Tests[1].Name != "TestPut" {
		t.Fatalf("trace tests = %+v body=%s", trace.Tests, traceBody)
	}

	// A missing trace identity is not an error and yields no tests. A fresh
	// run proves it: no stored trace id, no trace_meta row, and the payload's
	// trace_id is ignored in favour of the (absent) server-side identity.
	// The earlier run is terminal: per the per-run credential model a
	// terminal record can no longer be mutated through any callback auth
	// path, so the post-terminal rejection is pinned below instead.
	srv.traces.set(&domain.TraceInfo{TraceID: "other", RootSpan: &domain.SpanNode{SpanID: "r", Status: "success"}})
	secondRunID, secondToken := seedPushRun(t, srv, runner, "def456")
	if resp, body := srv.doWithRunToken(t, fmt.Sprintf("/api/v1/checks/runs/%s/complete", secondRunID), map[string]any{ //nolint:bodyclose // doWithRunToken closes the body
		"checks": []map[string]any{{"name": "go", "state": "success", "trace_id": "absent"}},
	}, secondToken); resp.StatusCode != http.StatusOK {
		t.Fatalf("complete status = %d body=%s", resp.StatusCode, body)
	}
	// The first run's terminal record rejects a second complete even through
	// the identity+run-token fallback: the callback-token hash is cleared
	// when the run reached its terminal state.
	if resp, body := srv.doWithRunToken(t, fmt.Sprintf("/api/v1/checks/runs/%s/complete", runID), map[string]any{ //nolint:bodyclose // doWithRunToken closes the body
		"checks": []map[string]any{{"name": "go", "state": "success"}},
	}, runToken); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("post-terminal complete status = %d, want 403", resp.StatusCode)
	} else if !bytes.Contains(body, []byte("invalid run token")) {
		t.Fatalf("post-terminal complete body = %s, want invalid run token", body)
	}
	time.Sleep(50 * time.Millisecond)
	_, body = srv.do(t, http.MethodGet, fmt.Sprintf("/api/v1/checks/runs/%s", secondRunID), nil) //nolint:bodyclose // do closes the body
	record = domain.CheckRunRecord{}
	if err := json.Unmarshal(body, &record); err != nil {
		t.Fatal(err)
	}
	if len(record.Checks) != 1 || len(record.Checks[0].Tests) != 0 {
		t.Fatalf("missing trace must yield no tests: %+v body=%s", record.Checks, body)
	}
}
