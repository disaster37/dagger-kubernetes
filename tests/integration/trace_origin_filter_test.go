package integration

import (
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"testing"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/service"
)

// issue91TraceIDs are the seeded trace_meta keys used by the origin/filter test.
const (
	traceLegacyUser     = "aaaa0000000000000000000000000001" // origin "" (legacy -> user)
	traceDKChecks       = "aaaa0000000000000000000000000002"
	traceDKWorkflow     = "aaaa0000000000000000000000000003"
	traceRemoteCI       = "aaaa0000000000000000000000000004"
	traceOtherOrg       = "bbbb0000000000000000000000000001"
	traceGroupBob       = "cccc0000000000000000000000000001"
	traceGroupAlice     = "cccc0000000000000000000000000002"
	traceIngestRemoteCI = "dddd0000000000000000000000000001"
)

// seedTraceMeta stores one trace_meta row.
func seedTraceMeta(t *testing.T, env *issue91Env, meta *domain.TraceMeta) {
	t.Helper()
	if meta.StartedAt.IsZero() {
		meta.StartedAt = time.Now().UTC().Add(-time.Minute)
	}
	if meta.UpdatedAt.IsZero() {
		meta.UpdatedAt = meta.StartedAt.Add(time.Second)
	}
	if err := env.traceMeta.UpsertIngest(context.Background(), meta); err != nil {
		t.Fatalf("seed trace %s: %v", meta.TraceID, err)
	}
}

// traceIDs projects a trace listing to its IDs.
func traceIDs(rows []*domain.TraceListResult) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.TraceID)
	}
	return out
}

// wantTraceIDs asserts the exact listing contents (order-insensitive).
func wantTraceIDs(t *testing.T, label string, rows []*domain.TraceListResult, want ...string) {
	t.Helper()
	got := traceIDs(rows)
	if len(got) != len(want) {
		t.Fatalf("%s: trace IDs = %v, want %v", label, got, want)
	}
	seen := make(map[string]bool, len(got))
	for _, id := range got {
		seen[id] = true
	}
	for _, id := range want {
		if !seen[id] {
			t.Fatalf("%s: trace IDs = %v, want %v", label, got, want)
		}
	}
}

// TestTraceOriginFilter covers the issue #91 D8 UI pipeline visibility filters:
// server-side defaults, repeatable origin/run_kind filters, the mine switch and
// cross-org isolation.
func TestTraceOriginFilter(t *testing.T) {
	env := newIssue91Env(t, nil, nil)
	ctx := context.Background()

	seedTraceMeta(t, env, &domain.TraceMeta{TraceID: traceLegacyUser, OrgID: issue91Org, CIRepo: "acme/api"})
	seedTraceMeta(t, env, &domain.TraceMeta{TraceID: traceDKChecks, OrgID: issue91Org, Origin: service.TraceOriginDaggerKubernetes, RunKind: service.TraceRunKindChecks})
	seedTraceMeta(t, env, &domain.TraceMeta{TraceID: traceDKWorkflow, OrgID: issue91Org, Origin: service.TraceOriginDaggerKubernetes, RunKind: service.TraceRunKindWorkflow})
	seedTraceMeta(t, env, &domain.TraceMeta{TraceID: traceRemoteCI, OrgID: issue91Org, Origin: service.TraceOriginRemoteCI, CIProvider: "github", CIRepo: "acme/logs-metrics"})
	seedTraceMeta(t, env, &domain.TraceMeta{TraceID: traceOtherOrg, OrgID: "beta", Origin: service.TraceOriginRemoteCI})

	// mine: a group shared by two users distinguishes "my pipelines" from the
	// group's other pipelines.
	group, err := env.groups.Create(ctx, issue91Org, service.GroupInput{Name: "issue91-group", AgentAvailable: true, MaxRunnerSessions: 1})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	alice, err := env.users.Create(ctx, service.CreateUserParams{Username: "alice", Password: "password123", Role: domain.RoleUser})
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	bob, err := env.users.Create(ctx, service.CreateUserParams{Username: "bob", Password: "password123", Role: domain.RoleUser})
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}
	if err := env.groups.SetUserGroupsInOrg(ctx, issue91Org, alice.ID, []string{group.ID}); err != nil {
		t.Fatalf("set alice groups: %v", err)
	}
	aliceToken, _, err := env.tokens.Generate(ctx, alice.ID)
	if err != nil {
		t.Fatalf("alice token: %v", err)
	}
	seedTraceMeta(t, env, &domain.TraceMeta{TraceID: traceGroupBob, OrgID: issue91Org, GroupID: group.ID, UserID: bob.ID})
	seedTraceMeta(t, env, &domain.TraceMeta{TraceID: traceGroupAlice, OrgID: issue91Org, GroupID: group.ID, UserID: alice.ID})

	t.Run("origin defaults to user and dagger-kubernetes", func(t *testing.T) {
		// The org's two group traces are origin "user" as well, so the admin
		// sees them alongside the seeded rows.
		rows := env.traceRows(t, "org="+issue91Org)
		wantTraceIDs(t, "default", rows, traceLegacyUser, traceDKChecks, traceDKWorkflow, traceGroupBob, traceGroupAlice)
		for _, r := range rows {
			if r.Origin == service.TraceOriginRemoteCI {
				t.Fatalf("remote-ci trace %s leaked into the default view", r.TraceID)
			}
		}
	})

	t.Run("remote-ci is opt-in", func(t *testing.T) {
		rows := env.traceRows(t, "org="+issue91Org+"&origin=remote-ci")
		wantTraceIDs(t, "remote-ci", rows, traceRemoteCI)
	})

	t.Run("repeatable origin filter", func(t *testing.T) {
		rows := env.traceRows(t, "org="+issue91Org+"&origin=user&origin=dagger-kubernetes")
		wantTraceIDs(t, "user+dagger-kubernetes", rows, traceLegacyUser, traceDKChecks, traceDKWorkflow, traceGroupBob, traceGroupAlice)
	})

	t.Run("run_kind filter narrows origins", func(t *testing.T) {
		rows := env.traceRows(t, "org="+issue91Org+"&origin=dagger-kubernetes&run_kind=workflow")
		wantTraceIDs(t, "workflow", rows, traceDKWorkflow)
		rows = env.traceRows(t, "org="+issue91Org+"&run_kind=checks")
		wantTraceIDs(t, "checks", rows, traceDKChecks)
	})

	t.Run("cross-org traces never leak", func(t *testing.T) {
		for _, query := range []string{
			"org=" + issue91Org,
			"org=" + issue91Org + "&origin=remote-ci",
			"org=" + issue91Org + "&origin=remote-ci&origin=user&origin=dagger-kubernetes",
		} {
			for _, r := range env.traceRows(t, query) {
				if r.TraceID == traceOtherOrg {
					t.Fatalf("query %q returned a trace from another org", query)
				}
			}
		}
	})

	t.Run("mine scopes to the caller", func(t *testing.T) {
		wantTraceIDs(t, "alice all", env.traceRowsAs(t, aliceToken, "org="+issue91Org), traceGroupBob, traceGroupAlice)
		wantTraceIDs(t, "alice mine", env.traceRowsAs(t, aliceToken, "org="+issue91Org+"&mine=true"), traceGroupAlice)
		wantTraceIDs(t, "alice not mine", env.traceRowsAs(t, aliceToken, "org="+issue91Org+"&mine=false"), traceGroupBob)
		// A non-boolean mine value is ignored (same as absent), never coerced to false.
		wantTraceIDs(t, "alice mine garbage", env.traceRowsAs(t, aliceToken, "org="+issue91Org+"&mine=banana"), traceGroupBob, traceGroupAlice)
	})

	t.Run("filters cannot widen non-admin scoping", func(t *testing.T) {
		// A crafted URL asking for remote-ci must not reach traces alice
		// cannot see: the group/user scoping applies first.
		rows := env.traceRowsAs(t, aliceToken, "org="+issue91Org+"&origin=remote-ci")
		wantTraceIDs(t, "alice remote-ci", rows)
	})
}

// otlpCITraceBody builds an OTLP ExportTraceServiceRequest carrying resource
// attributes (the Dagger CLI reports CI metadata at the resource level).
func otlpCITraceBody(t *testing.T, traceIDHex string, attrs map[string]string) []byte {
	t.Helper()
	traceID, err := hex.DecodeString(traceIDHex)
	if err != nil {
		t.Fatalf("decode trace id: %v", err)
	}
	spanID, err := hex.DecodeString("1111111111111111")
	if err != nil {
		t.Fatalf("decode span id: %v", err)
	}
	kvs := make([]*commonpb.KeyValue, 0, len(attrs))
	for k, v := range attrs {
		kvs = append(kvs, &commonpb.KeyValue{
			Key:   k,
			Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}},
		})
	}
	now := time.Now().UnixNano()
	rs := &tracepb.ResourceSpans{
		Resource: &resourcepb.Resource{Attributes: kvs},
		ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{
			TraceId:           traceID,
			SpanId:            spanID,
			Name:              "dagger call",
			StartTimeUnixNano: uint64(now),
			EndTimeUnixNano:   uint64(now + int64(time.Second)),
			Status:            &tracepb.Status{Code: tracepb.Status_STATUS_CODE_OK},
		}}}},
	}
	rsBytes, err := proto.Marshal(rs)
	if err != nil {
		t.Fatalf("marshal resource spans: %v", err)
	}
	body := protowire.AppendTag(nil, 1, protowire.BytesType)
	return protowire.AppendBytes(body, rsBytes)
}

// TestTraceOriginClassifiedAtIngest proves D9: a trace ingested from a
// telemetry-mode repository is classified as remote-ci at OTLP ingest time, so
// the default pipeline view hides it and an explicit origin=remote-ci shows it.
func TestTraceOriginClassifiedAtIngest(t *testing.T) {
	env := newIssue91Env(t, nil, nil)
	const telemetryRepo = "acme/logs-metrics"
	env.setSetting(t, telemetryRepo, domain.EnrollmentModeTelemetry)

	body := otlpCITraceBody(t, traceIngestRemoteCI, map[string]string{
		"dagger.io/ci.vendor": "github",
		"dagger.io/ci.repo":   telemetryRepo,
		"dagger.io/ci":        "true",
	})
	req, err := http.NewRequest(http.MethodPost, env.base+"/v1/traces", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build OTLP request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+env.admin)
	req.Header.Set("X-Dagger-Org", issue91Org)
	req.Header.Set("Content-Type", "application/x-protobuf")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/traces: %v", err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/traces status = %d body=%s", resp.StatusCode, respBody)
	}

	meta, err := env.traceMeta.Get(context.Background(), traceIngestRemoteCI)
	if err != nil {
		t.Fatalf("trace meta for ingested trace: %v", err)
	}
	if meta.Origin != service.TraceOriginRemoteCI {
		t.Fatalf("origin = %q, want %q", meta.Origin, service.TraceOriginRemoteCI)
	}
	if meta.CIRepo != telemetryRepo || meta.CIProvider != "github" {
		t.Fatalf("ci metadata = %q/%q", meta.CIProvider, meta.CIRepo)
	}

	// Hidden by default, visible on request.
	for _, r := range env.traceRows(t, "org="+issue91Org) {
		if r.TraceID == traceIngestRemoteCI {
			t.Fatal("a remote-ci trace must not appear in the default pipeline view")
		}
	}
	wantTraceIDs(t, "remote-ci after ingest", env.traceRows(t, "org="+issue91Org+"&origin=remote-ci"), traceIngestRemoteCI)

	// A "user" default row ingested without CI metadata stays origin=user.
	const localTrace = "dddd0000000000000000000000000002"
	req, err = http.NewRequest(http.MethodPost, env.base+"/v1/traces", bytes.NewReader(otlpCITraceBody(t, localTrace, map[string]string{
		"dagger.io/git.remote": "acme/local-repo",
	})))
	if err != nil {
		t.Fatalf("build local OTLP request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+env.admin)
	req.Header.Set("X-Dagger-Org", issue91Org)
	req.Header.Set("Content-Type", "application/x-protobuf")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/traces (local): %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/traces (local) status = %d", resp.StatusCode)
	}
	wantTraceIDs(t, "user origin after local ingest", env.traceRows(t, "org="+issue91Org), localTrace)

	// A trace whose ID matches a WorkflowJobRun classifies as
	// dagger-kubernetes/workflow at ingest (issue #91 D9).
	const wfTrace = "dddd0000000000000000000000000003"
	proj, err := env.projects.GetOrCreateByName(context.Background(), issue91Org, telemetryRepo)
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	if _, err := env.wfRepo.CreateRun(context.Background(), &domain.WorkflowRun{
		Workflow: "ci", OrgID: issue91Org, ProjectID: proj.ID, SHA: "wfingestsha",
		Status: "running", TriggeredBy: "webhook",
		Jobs: map[string]domain.WorkflowJobRun{
			"lint": {Name: "lint", Status: "running", TraceID: wfTrace},
		},
	}); err != nil {
		t.Fatalf("seed workflow run: %v", err)
	}
	req, err = http.NewRequest(http.MethodPost, env.base+"/v1/traces", bytes.NewReader(otlpCITraceBody(t, wfTrace, map[string]string{
		"dagger.io/git.remote": "acme/logs-metrics",
	})))
	if err != nil {
		t.Fatalf("build workflow OTLP request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+env.admin)
	req.Header.Set("X-Dagger-Org", issue91Org)
	req.Header.Set("Content-Type", "application/x-protobuf")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/traces (workflow): %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/traces (workflow) status = %d", resp.StatusCode)
	}
	meta, err = env.traceMeta.Get(context.Background(), wfTrace)
	if err != nil {
		t.Fatalf("trace meta for workflow trace: %v", err)
	}
	if meta.Origin != service.TraceOriginDaggerKubernetes || meta.RunKind != service.TraceRunKindWorkflow {
		t.Fatalf("workflow trace origin/run_kind = %q/%q, want dagger-kubernetes/workflow", meta.Origin, meta.RunKind)
	}
	wantTraceIDs(t, "workflow origin visible via dagger-kubernetes", env.traceRows(t, "org="+issue91Org+"&origin=dagger-kubernetes&run_kind=workflow"), wfTrace)
}
