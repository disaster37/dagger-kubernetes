package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/common/ut"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// TestHandleTracesDetailEnrichesUser covers the user-attribution enrichment in
// handleTracesDetail: the Tempo span tree is merged with trace_meta.user_id
// and a best-effort users-table join for the username. The traces dependency
// (Tempo) is stubbed because newTestEnv wires a SpanTreeReconstructor("") that
// cannot reach a real Tempo.
func TestHandleTracesDetailEnrichesUser(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	admin, err := env.users.GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("get admin: %v", err)
	}
	bearer := env.loginAsAdmin(t)

	minimalTrace := func(traceID string) *domain.TraceInfo {
		return &domain.TraceInfo{TraceID: traceID, Status: "running"}
	}

	cases := []struct {
		name       string
		traceID    string
		seed       bool // seed a trace_meta row before the request
		seedUser   string
		trace      *domain.TraceInfo
		traceErr   error
		wantCode   int
		wantUserID string // "" asserts the JSON key is omitted
		wantUser   string // "" asserts the JSON key is omitted
	}{
		{
			name:       "user_enriched",
			traceID:    "trace-user",
			seed:       true,
			seedUser:   admin.ID,
			trace:      minimalTrace("trace-user"),
			wantCode:   http.StatusOK,
			wantUserID: admin.ID,
			wantUser:   "admin",
		},
		{
			name:     "legacy_anonymous",
			traceID:  "trace-legacy",
			seed:     true,
			seedUser: "",
			trace:    minimalTrace("trace-legacy"),
			wantCode: http.StatusOK,
		},
		{
			name:       "user_deleted",
			traceID:    "trace-deleted",
			seed:       true,
			seedUser:   "deleted-uuid",
			trace:      minimalTrace("trace-deleted"),
			wantCode:   http.StatusOK,
			wantUserID: "deleted-uuid",
			// Username stays empty: the users-table lookup fails and is logged
			// at debug, leaving the JSON key omitted.
		},
		{
			name:     "no_trace_meta",
			traceID:  "trace-tempo-only",
			seed:     false,
			trace:    minimalTrace("trace-tempo-only"),
			wantCode: http.StatusOK,
			// No trace_meta row: enrichment is skipped (debug log emitted) and
			// both user fields remain omitted.
		},
		{
			name:     "tempo_only_admin",
			traceID:  "trace-tempo-404",
			seed:     false,
			traceErr: domain.ErrNotFound,
			wantCode: http.StatusNotFound,
		},
		{
			// An upstream failure is not a missing trace: the pipeline view must
			// surface an honest error, never a blanket "no steps" 404.
			name:     "tempo timeout maps to 504",
			traceID:  "trace-tempo-timeout",
			seed:     false,
			traceErr: fmt.Errorf("%w: tempo slow", domain.ErrTraceQueryTimeout),
			wantCode: http.StatusGatewayTimeout,
		},
		{
			name:     "tempo unavailable maps to 502",
			traceID:  "trace-tempo-502",
			seed:     false,
			traceErr: fmt.Errorf("%w: tempo 500", domain.ErrTraceUpstreamUnavailable),
			wantCode: http.StatusBadGateway,
		},
		{
			name:     "tempo generic failure maps to 502",
			traceID:  "trace-tempo-generic",
			seed:     false,
			traceErr: fmt.Errorf("decode tempo response: unexpected EOF"),
			wantCode: http.StatusBadGateway,
		},
		{
			name:     "invalid trace id maps to 400",
			traceID:  "trace-invalid",
			seed:     false,
			traceErr: fmt.Errorf("invalid trace ID format: %w", domain.ErrValidation),
			wantCode: http.StatusBadRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.seed {
				if err := env.server.traceMeta.UpsertProvision(ctx, "", tc.traceID, tc.seedUser, ""); err != nil {
					t.Fatalf("upsert provision: %v", err)
				}
			}
			env.server.traces = &stubTraceRepo{trace: tc.trace, err: tc.traceErr}
			e := newAuthEngine(env.server)

			resp := ut.PerformRequest(e, "GET", fmt.Sprintf("/api/v1/traces/%s", tc.traceID), nil, ut.Header{Key: "Authorization", Value: bearer})
			if resp.Result().StatusCode() != tc.wantCode {
				t.Fatalf("status: %d, want %d", resp.Result().StatusCode(), tc.wantCode)
			}
			if tc.wantCode != http.StatusOK {
				return
			}

			var body map[string]any
			if err := json.Unmarshal(resp.Result().Body(), &body); err != nil {
				t.Fatalf("decode: %v", err)
			}
			assertOmitOrEqual(t, body, "user_id", tc.wantUserID)
			assertOmitOrEqual(t, body, "username", tc.wantUser)
		})
	}
}

// TestHandleTracesDetailDerivesExec proves handleTracesDetail enriches the
// span tree with the derived exec view-model: an exec span carries
// command/args/env/exit_code, while a plain span omits the exec field.
func TestHandleTracesDetailDerivesExec(t *testing.T) {
	env := newTestEnv(t)
	bearer := env.loginAsAdmin(t)

	execSpan := &domain.SpanNode{
		SpanID: "exec-span",
		Name:   "exec.run",
		Status: "success",
		Attributes: map[string]string{
			"dagger.io/exec.args":       `["go","build","./..."]`,
			"dagger.io/exec.cwd":        "/src",
			"dagger.io/exec.env":        `["FOO=bar"]`,
			"dagger.io/exec.secret.env": `["DB_PASSWORD"]`,
		},
		Events: []domain.SpanEvent{
			{Name: "Container exited", Attributes: map[string]string{"exit.code": "0"}},
		},
	}
	plainSpan := &domain.SpanNode{SpanID: "plain-span", Name: "compile", Status: "success"}
	root := &domain.SpanNode{
		SpanID:   "root",
		Name:     "build",
		Status:   "success",
		Children: []*domain.SpanNode{execSpan, plainSpan},
	}
	env.server.traces = &stubTraceRepo{trace: &domain.TraceInfo{TraceID: "trace-exec", RootSpan: root, Status: "success"}}
	e := newAuthEngine(env.server)

	resp := ut.PerformRequest(e, "GET", "/api/v1/traces/trace-exec", nil, ut.Header{Key: "Authorization", Value: bearer})
	if resp.Result().StatusCode() != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.Result().StatusCode())
	}

	var body struct {
		RootSpan struct {
			Exec     *domain.ExecInfo `json:"exec"`
			Children []struct {
				SpanID string           `json:"span_id"`
				Exec   *domain.ExecInfo `json:"exec"`
			} `json:"children"`
		} `json:"root_span"`
	}
	if err := json.Unmarshal(resp.Result().Body(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.RootSpan.Exec != nil {
		t.Fatalf("root exec = %+v, want nil", body.RootSpan.Exec)
	}
	if len(body.RootSpan.Children) != 2 {
		t.Fatalf("children = %d, want 2", len(body.RootSpan.Children))
	}
	got := body.RootSpan.Children[0].Exec
	if got == nil {
		t.Fatal("exec span exec = nil, want derived ExecInfo")
	}
	if got.Command != "go" || len(got.Args) != 3 || got.Cwd != "/src" {
		t.Fatalf("exec = %+v, want go build ./... in /src", got)
	}
	if got.ExitCode == nil || *got.ExitCode != 0 {
		t.Fatalf("exit_code = %v, want 0", got.ExitCode)
	}
	if len(got.Env) != 2 {
		t.Fatalf("env = %+v, want 2 entries", got.Env)
	}
	if body.RootSpan.Children[1].Exec != nil {
		t.Fatalf("plain span exec = %+v, want nil", body.RootSpan.Children[1].Exec)
	}
}

// assertOmitOrEqual checks that body[key] is omitted when want is empty and
// otherwise equals want.
func assertOmitOrEqual(t *testing.T, body map[string]any, key, want string) {
	t.Helper()
	got, present := body[key]
	if want == "" {
		if present {
			t.Fatalf("%s should be omitted, got %v", key, got)
		}
		return
	}
	if got != want {
		t.Fatalf("%s = %v, want %v", key, got, want)
	}
}

// TestHandleTracesListTextFilters proves handleTracesList parses the ci_repo
// and user query params into the TraceFilter: both are case-insensitive
// substring filters (repo on ci_repo/project_name, user on the joined
// username) applied on top of the admin visibility scope.
func TestHandleTracesListTextFilters(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	bearer := env.loginAsAdmin(t)

	admin, err := env.users.GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("get admin: %v", err)
	}
	_, alice := env.createUserAndToken(t)

	seed := func(traceID, userID, ciRepo, project string) {
		t.Helper()
		if err := env.server.traceMeta.UpsertProvision(ctx, "", traceID, userID, ""); err != nil {
			t.Fatalf("provision: %v", err)
		}
		if err := env.server.traceMeta.UpsertIngest(ctx, &domain.TraceMeta{
			TraceID: traceID, CIRepo: ciRepo, ProjectName: project,
			StartedAt: time.Now(), UpdatedAt: time.Now(),
		}); err != nil {
			t.Fatalf("ingest: %v", err)
		}
	}
	// admin's repo run, alice's project-only run, and an anonymous run.
	seed("trace-repo", admin.ID, "github.com/org/repo", "")
	seed("trace-alice", alice.ID, "", "alice-project")
	seed("trace-anon", "", "unrelated", "")

	cases := []struct {
		name  string
		query string
		want  []string
	}{
		{"repo substring", "ci_repo=github.com", []string{"trace-repo"}},
		{"repo project fallback", "ci_repo=ALICE-PROJECT", []string{"trace-alice"}},
		{"user substring", "user=alice", []string{"trace-alice"}},
		{"user case-insensitive", "user=ADMIN", []string{"trace-repo"}},
		{"combined", "ci_repo=github&user=alice", nil},
		{"no match", "ci_repo=missing&user=missing", nil},
		{"no filters", "", []string{"trace-repo", "trace-alice", "trace-anon"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newAuthEngine(env.server)
			path := "/api/v1/traces"
			if tc.query != "" {
				path = fmt.Sprintf("%s?%s", path, tc.query)
			}
			resp := ut.PerformRequest(e, "GET", path, nil, ut.Header{Key: "Authorization", Value: bearer})
			if resp.Result().StatusCode() != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.Result().StatusCode())
			}
			var rows []domain.TraceListResult
			if err := json.Unmarshal(resp.Result().Body(), &rows); err != nil {
				t.Fatalf("decode: %v", err)
			}
			got := make(map[string]bool, len(rows))
			for _, r := range rows {
				got[r.TraceID] = true
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %d rows, want %d: %+v", len(got), len(tc.want), got)
			}
			for _, w := range tc.want {
				if !got[w] {
					t.Fatalf("missing %q in %+v", w, got)
				}
			}
		})
	}
}

// TestHandleTracesDetailPromotesRootSpanStatus proves the terminal-status
// invariant: when trace_meta captured a final status, the (stale) root span is
// promoted to it and a zero root duration is backfilled from the trace
// duration; a terminal root status is never downgraded.
func TestHandleTracesDetailPromotesRootSpanStatus(t *testing.T) {
	cases := []struct {
		name        string
		rootStatus  string
		rootDurMS   int64
		metaStatus  string
		metaDurMS   int64
		wantStatus  string
		wantRootDur int64
	}{
		{
			name:       "running root promoted to success with duration backfill",
			rootStatus: "running", rootDurMS: 0,
			metaStatus: "success", metaDurMS: 1847,
			wantStatus: "success", wantRootDur: 1847,
		},
		{
			name:       "empty root promoted to failed",
			rootStatus: "", rootDurMS: 0,
			metaStatus: "failed", metaDurMS: 500,
			wantStatus: "failed", wantRootDur: 500,
		},
		{
			name:       "terminal root never downgraded",
			rootStatus: "failed", rootDurMS: 900,
			metaStatus: "running", metaDurMS: 0,
			wantStatus: "failed", wantRootDur: 900,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			bearer := env.loginAsAdmin(t)
			ctx := context.Background()

			const traceID = "trace-root-promote"
			root := &domain.SpanNode{SpanID: "root", Name: "build", Status: tc.rootStatus, DurationMS: tc.rootDurMS}
			env.server.traces = &stubTraceRepo{trace: &domain.TraceInfo{
				TraceID: traceID, RootSpan: root, Status: "running", DurationMS: 0,
			}}
			if err := env.server.traceMeta.UpsertIngest(ctx, &domain.TraceMeta{
				TraceID: traceID, Status: tc.metaStatus, DurationMS: tc.metaDurMS, StartedAt: time.Now().UTC(),
			}); err != nil {
				t.Fatalf("seed trace_meta: %v", err)
			}

			e := newAuthEngine(env.server)
			resp := ut.PerformRequest(e, "GET", "/api/v1/traces/"+traceID, nil, ut.Header{Key: "Authorization", Value: bearer})
			if resp.Result().StatusCode() != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.Result().StatusCode())
			}
			var body struct {
				Status   string `json:"status"`
				RootSpan struct {
					Status     string `json:"status"`
					DurationMS int64  `json:"duration_ms"`
				} `json:"root_span"`
			}
			if err := json.Unmarshal(resp.Result().Body(), &body); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if body.Status != tc.wantStatus {
				t.Fatalf("trace status = %q, want %q", body.Status, tc.wantStatus)
			}
			if body.RootSpan.Status != tc.wantStatus {
				t.Fatalf("root_span.status = %q, want %q", body.RootSpan.Status, tc.wantStatus)
			}
			if body.RootSpan.DurationMS != tc.wantRootDur {
				t.Fatalf("root_span.duration_ms = %d, want %d", body.RootSpan.DurationMS, tc.wantRootDur)
			}
		})
	}
}

// TestTerminalTraceIgnoresLateNestedSpan proves a nested span that arrives (or
// is indexed) after the trace reached a terminal state never downgrades it: the
// status and duration stay authoritative, and adoption does not recompute them
// from children (ADR-061 G5).
func TestTerminalTraceIgnoresLateNestedSpan(t *testing.T) {
	env := newTestEnv(t)
	bearer := env.loginAsAdmin(t)
	const traceID = "trace-late-nested"

	late := &domain.SpanNode{
		SpanID: "nested", ParentSpanID: "root", Name: "nested-run",
		Status: "running", StartTime: time.Now().Add(-time.Minute), DurationMS: 0,
	}
	root := &domain.SpanNode{
		SpanID: "root", Name: "build", Status: "failed", DurationMS: 1200,
		Children: []*domain.SpanNode{late},
	}
	env.server.traces = &stubTraceRepo{trace: &domain.TraceInfo{
		TraceID: traceID, RootSpan: root, Status: "failed", DurationMS: 1200,
	}}

	e := newAuthEngine(env.server)
	resp := ut.PerformRequest(e, "GET", "/api/v1/traces/"+traceID, nil, ut.Header{Key: "Authorization", Value: bearer})
	if resp.Result().StatusCode() != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.Result().StatusCode())
	}
	var body struct {
		Status   string `json:"status"`
		Duration int64  `json:"duration_ms"`
		RootSpan struct {
			Status   string `json:"status"`
			Duration int64  `json:"duration_ms"`
			Children []struct {
				Name   string `json:"name"`
				Status string `json:"status"`
			} `json:"children"`
		} `json:"root_span"`
	}
	if err := json.Unmarshal(resp.Result().Body(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Status != "failed" || body.RootSpan.Status != "failed" {
		t.Fatalf("status = %q / root %q, want failed", body.Status, body.RootSpan.Status)
	}
	if body.Duration != 1200 || body.RootSpan.Duration != 1200 {
		t.Fatalf("duration = %d / root %d, want 1200 (never recomputed)", body.Duration, body.RootSpan.Duration)
	}
	if len(body.RootSpan.Children) != 1 || body.RootSpan.Children[0].Name != "nested-run" {
		t.Fatalf("late nested span lost: %+v", body.RootSpan.Children)
	}
	if body.RootSpan.Children[0].Status != "failed" {
		t.Fatalf("nested span status = %q, want failed", body.RootSpan.Children[0].Status)
	}
}

// TestHandleTracesDetailPrefersTraceMetaDuration proves the duration truth of
// issue #87: for a terminal trace the authoritative trace_meta.DurationMS
// (captured from the OTLP root finish record at ingest) wins over Tempo's
// span-derived duration, and the root span's duration is backfilled before
// FinalizeSpanStatuses. The two fixture IDs are the real issue-#87 traces.
func TestHandleTracesDetailPrefersTraceMetaDuration(t *testing.T) {
	const (
		traceBeta30  = "43e4b1416cd6796041d2b8f23ea475df"
		traceV02112  = "017a4083b3067657b125eef4f1099f5a"
		traceNoMeta  = "ffffffffffffffffffffffffffffffff"
		traceLegacy  = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
		traceRunning = "dddddddddddddddddddddddddddddddd"
		traceSmaller = "cccccccccccccccccccccccccccccccc"
	)

	cases := []struct {
		name        string
		traceID     string
		traceStatus string
		tempoDurMS  int64
		rootStatus  string
		rootDurMS   int64
		meta        *domain.TraceMeta
		wantDurMS   int64
		wantStatus  string
		wantRootDur int64
	}{
		{
			name:        "terminal trace adopts the larger trace_meta duration and backfills the root",
			traceID:     traceBeta30,
			traceStatus: "running",
			tempoDurMS:  39101,
			rootStatus:  "running",
			meta:        &domain.TraceMeta{Status: "success", DurationMS: 123004},
			wantDurMS:   123004,
			wantStatus:  "success",
			wantRootDur: 123004,
		},
		{
			name:        "v0.21.12 fixture adopts 214056 ms",
			traceID:     traceV02112,
			traceStatus: "running",
			tempoDurMS:  168944,
			rootStatus:  "running",
			meta:        &domain.TraceMeta{Status: "success", DurationMS: 214056},
			wantDurMS:   214056,
			wantStatus:  "success",
			wantRootDur: 214056,
		},
		{
			name:        "terminal trace keeps the larger Tempo duration",
			traceID:     traceSmaller,
			traceStatus: "success",
			tempoDurMS:  5000,
			rootStatus:  "success",
			rootDurMS:   5000,
			meta:        &domain.TraceMeta{Status: "success", DurationMS: 1000},
			wantDurMS:   5000,
			wantStatus:  "success",
			wantRootDur: 5000,
		},
		{
			name:        "running trace keeps the Tempo duration",
			traceID:     traceRunning,
			traceStatus: "running",
			tempoDurMS:  39101,
			rootStatus:  "running",
			meta:        &domain.TraceMeta{Status: "running", DurationMS: 123004},
			wantDurMS:   39101,
			wantStatus:  "running",
			wantRootDur: 0,
		},
		{
			name:        "legacy zero duration adopts the meta value for any status",
			traceID:     traceLegacy,
			traceStatus: "running",
			tempoDurMS:  0,
			rootStatus:  "running",
			meta:        &domain.TraceMeta{Status: "running", DurationMS: 500},
			wantDurMS:   500,
			wantStatus:  "running",
			wantRootDur: 500,
		},
		{
			name:        "no trace_meta row leaves the Tempo duration intact",
			traceID:     traceNoMeta,
			traceStatus: "success",
			tempoDurMS:  39101,
			rootStatus:  "success",
			rootDurMS:   39101,
			wantDurMS:   39101,
			wantStatus:  "success",
			wantRootDur: 39101,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			bearer := env.loginAsAdmin(t)
			ctx := context.Background()

			root := &domain.SpanNode{SpanID: "root", Name: "build", Status: tc.rootStatus, DurationMS: tc.rootDurMS}
			env.server.traces = &stubTraceRepo{trace: &domain.TraceInfo{
				TraceID: tc.traceID, RootSpan: root, Status: tc.traceStatus, DurationMS: tc.tempoDurMS,
			}}
			if tc.meta != nil {
				tc.meta.TraceID = tc.traceID
				tc.meta.StartedAt = time.Now().UTC()
				if err := env.server.traceMeta.UpsertIngest(ctx, tc.meta); err != nil {
					t.Fatalf("seed trace_meta: %v", err)
				}
			}

			e := newAuthEngine(env.server)
			resp := ut.PerformRequest(e, "GET", "/api/v1/traces/"+tc.traceID, nil, ut.Header{Key: "Authorization", Value: bearer})
			if resp.Result().StatusCode() != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.Result().StatusCode())
			}
			var body struct {
				Status   string `json:"status"`
				Duration int64  `json:"duration_ms"`
				RootSpan struct {
					Status     string `json:"status"`
					DurationMS int64  `json:"duration_ms"`
				} `json:"root_span"`
			}
			if err := json.Unmarshal(resp.Result().Body(), &body); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if body.Duration != tc.wantDurMS {
				t.Fatalf("duration_ms = %d, want %d", body.Duration, tc.wantDurMS)
			}
			if body.Status != tc.wantStatus {
				t.Fatalf("status = %q, want %q", body.Status, tc.wantStatus)
			}
			if body.RootSpan.DurationMS != tc.wantRootDur {
				t.Fatalf("root_span.duration_ms = %d, want %d", body.RootSpan.DurationMS, tc.wantRootDur)
			}
		})
	}
}
