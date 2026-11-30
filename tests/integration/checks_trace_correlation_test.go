package integration

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/handler"
	"github.com/disaster/dagger-kubernetes/internal/repository"
)

const (
	corrE2EFullSHA  = "0123456789abcdef0123456789abcdef01234567"
	corrE2EOtherSHA = "fedcba9876543210fedcba9876543210fedcba98"
	corrE2EOrg      = "acme"
)

// otlpStringAttr builds one string-valued OTLP attribute.
func otlpStringAttr(key, value string) *commonpb.KeyValue {
	return &commonpb.KeyValue{
		Key:   key,
		Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value}},
	}
}

// otlpCheckTraceBody builds an ExportTraceServiceRequest whose child span
// carries the check identity attributes (proving extraction works off the root
// too). Empty checkName/moduleCommit omit the attribute.
func otlpCheckTraceBody(t *testing.T, traceIDHex, checkName, moduleCommit string) []byte {
	t.Helper()
	traceID, err := hex.DecodeString(traceIDHex)
	if err != nil {
		t.Fatalf("decode trace id: %v", err)
	}
	rootID, err := hex.DecodeString("1111111111111111")
	if err != nil {
		t.Fatalf("decode root span id: %v", err)
	}
	childID, err := hex.DecodeString("2222222222222222")
	if err != nil {
		t.Fatalf("decode child span id: %v", err)
	}
	var attrs []*commonpb.KeyValue
	if checkName != "" {
		attrs = append(attrs, otlpStringAttr("dagger.io/check.name", checkName))
	}
	if moduleCommit != "" {
		attrs = append(attrs, otlpStringAttr("dagger.io/module.commit", moduleCommit))
	}
	rs := &tracepb.ResourceSpans{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
		{TraceId: traceID, SpanId: rootID, Name: "dagger check"},
		{TraceId: traceID, SpanId: childID, ParentSpanId: rootID, Name: checkName, Attributes: attrs},
	}}}}
	rsBytes, err := proto.Marshal(rs)
	if err != nil {
		t.Fatalf("marshal resource spans: %v", err)
	}
	body := protowire.AppendTag(nil, 1, protowire.BytesType)
	return protowire.AppendBytes(body, rsBytes)
}

// postCheckOTLPTrace replays one OTLP trace batch through the real /v1/traces
// ingest path for the correlation test's organization.
func postCheckOTLPTrace(t *testing.T, controlURL, token string, body []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/v1/traces", controlURL), bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build OTLP request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Dagger-Org", corrE2EOrg)
	req.Header.Set("Content-Type", "application/x-protobuf")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/traces: %v", err)
	}
	data, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/traces status = %d body=%s", resp.StatusCode, data)
	}
}

// seedCheckRun stores one running check run with a single check item.
func seedCheckRun(t *testing.T, store *repository.RaftStore, id, orgID, sha, checkName string) {
	t.Helper()
	rec := &domain.CheckRunRecord{
		ID: id, OrgID: orgID, SHA: sha, Status: "running",
		Checks: []domain.CheckItem{{Name: checkName, State: domain.CheckPending}},
	}
	if err := repository.NewCheckRunRepo(store).Upsert(context.Background(), rec); err != nil {
		t.Fatalf("seed check run %s: %v", id, err)
	}
}

// checkRunTraceID reads a check run through the REST surface and returns the
// first item's trace ID.
func checkRunTraceID(t *testing.T, srv *parityServer, id string) string {
	t.Helper()
	resp, body := srv.do(t, http.MethodGet, "/api/v1/checks/runs/"+id, nil) //nolint:bodyclose // srv.do closes the body
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET check run %s status = %d body=%s", id, resp.StatusCode, body)
	}
	var got domain.CheckRunRecord
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode check run: %v", err)
	}
	if len(got.Checks) != 1 {
		t.Fatalf("check items = %+v, want one", got.Checks)
	}
	return got.Checks[0].TraceID
}

// TestCheckTraceCorrelationIngest proves the full server-side correlation path:
// a crafted OTLP check trace replayed through the real Hertz ingest endpoint
// populates CheckItem.TraceID, while a wrong commit, a cross-org run, and an
// ambiguous runtime match stay empty.
func TestCheckTraceCorrelationIngest(t *testing.T) {
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(collector.Close)

	srv := newParityServerWith(t, domain.GraphQLConfig{
		MaxDepth: 15, MaxSelections: 250, MaxQueryBytes: 65536, MaxParallelism: 10,
	}, nil, nil, nil, nil, func(cfg *handler.ServerConfig) {
		cfg.CollectorURL = collector.URL
	})

	t.Run("exact commit sets the trace id", func(t *testing.T) {
		const runID, traceID, checkName = "corr-e2e-happy", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "lint"
		seedCheckRun(t, srv.store, runID, "acme", corrE2EFullSHA, checkName)

		postCheckOTLPTrace(t, srv.base, srv.admin, otlpCheckTraceBody(t, traceID, checkName, corrE2EFullSHA))

		if got := checkRunTraceID(t, srv, runID); got != traceID {
			t.Fatalf("trace_id = %q, want %q", got, traceID)
		}
	})

	t.Run("wrong module commit stays empty", func(t *testing.T) {
		const runID, traceID, checkName = "corr-e2e-wrong-sha", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "wrongsha"
		seedCheckRun(t, srv.store, runID, "acme", corrE2EFullSHA, checkName)

		postCheckOTLPTrace(t, srv.base, srv.admin, otlpCheckTraceBody(t, traceID, checkName, corrE2EOtherSHA))

		if got := checkRunTraceID(t, srv, runID); got != "" {
			t.Fatalf("trace_id = %q, want empty for a wrong commit", got)
		}
	})

	t.Run("cross-org run stays empty", func(t *testing.T) {
		const runID, traceID, checkName = "corr-e2e-cross-org", "cccccccccccccccccccccccccccccccc", "crossorg"
		seedCheckRun(t, srv.store, runID, "other", corrE2EFullSHA, checkName)

		postCheckOTLPTrace(t, srv.base, srv.admin, otlpCheckTraceBody(t, traceID, checkName, corrE2EFullSHA))

		if got := checkRunTraceID(t, srv, runID); got != "" {
			t.Fatalf("trace_id = %q, want empty; a trace must not cross orgs", got)
		}
	})

	t.Run("A1 no commit matches one running record", func(t *testing.T) {
		const runID, traceID, checkName = "corr-e2e-a1-single", "dddddddddddddddddddddddddddddddd", "a1single"
		seedCheckRun(t, srv.store, runID, "acme", corrE2EFullSHA, checkName)

		postCheckOTLPTrace(t, srv.base, srv.admin, otlpCheckTraceBody(t, traceID, checkName, ""))

		if got := checkRunTraceID(t, srv, runID); got != traceID {
			t.Fatalf("trace_id = %q, want %q via the A1 runtime fallback", got, traceID)
		}
	})

	t.Run("A1 no commit with two running records stays empty", func(t *testing.T) {
		const traceID, checkName = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "a1ambiguous"
		seedCheckRun(t, srv.store, "corr-e2e-a1-one", "acme", corrE2EFullSHA, checkName)
		seedCheckRun(t, srv.store, "corr-e2e-a1-two", "acme", corrE2EOtherSHA, checkName)

		postCheckOTLPTrace(t, srv.base, srv.admin, otlpCheckTraceBody(t, traceID, checkName, ""))

		for _, runID := range []string{"corr-e2e-a1-one", "corr-e2e-a1-two"} {
			if got := checkRunTraceID(t, srv, runID); got != "" {
				t.Fatalf("%s trace_id = %q, want empty for an ambiguous runtime match", runID, got)
			}
		}
	})
}
