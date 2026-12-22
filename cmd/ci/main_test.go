package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/urfave/cli/v2"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/observ"
	"github.com/disaster/dagger-kubernetes/internal/service"
)

const testTraceID = "abcdef0123456789abcdef0123456789"

func newTestCLIContext(t *testing.T, args ...string) *cli.Context {
	t.Helper()
	app := cli.NewApp()
	set := flag.NewFlagSet("test", flag.ContinueOnError)
	// Apply the real app flags so the context behaves exactly like production:
	// defaults and env-var sources (e.g. DAGGER_KUBERNETES_TOKEN for --token)
	// are resolved the same way app.Run resolves them.
	for _, f := range ciFlags() {
		if err := f.Apply(set); err != nil {
			t.Fatalf("apply flag %v: %v", f.Names(), err)
		}
	}
	if err := set.Parse(args); err != nil {
		t.Fatalf("parse flags: %v", err)
	}
	return cli.NewContext(app, set, nil)
}

// stubDaggerOnPath installs a fake `dagger` executable on PATH that writes the
// given line to stderr and exits 0.
func stubDaggerOnPath(t *testing.T, stderrLine string) {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "dagger")
	content := fmt.Sprintf("#!/bin/sh\necho '%s' >&2\nexit 0\n", stderrLine)
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatalf("write stub dagger: %v", err)
	}
	t.Setenv("PATH", fmt.Sprintf("%s%c%s", dir, os.PathListSeparator, os.Getenv("PATH")))
}

// captureStderr swaps os.Stderr for the duration of fn and returns what was
// written to it.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stderr = w
	defer func() { os.Stderr = old }()

	fn()

	_ = w.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read stderr: %v", err)
	}
	return string(b)
}

func TestExtractTraceID(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   string
	}{
		{
			name:   "32 hex present",
			output: fmt.Sprintf("some log line with %s embedded", testTraceID),
			want:   testTraceID,
		},
		{
			name:   "multiple matches takes first",
			output: fmt.Sprintf("%s then 0123456789abcdef0123456789abcdef", testTraceID),
			want:   testTraceID,
		},
		{
			name:   "none",
			output: "no trace id here",
			want:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := extractTraceID(tt.output); got != tt.want {
				t.Fatalf("extractTraceID(%q) = %q, want %q", tt.output, got, tt.want)
			}
		})
	}
}

func TestResolveUIBase(t *testing.T) {
	tests := []struct {
		name            string
		uiURLFlag       string
		serverURLFlag   string
		configPublicURL string
		want            string
	}{
		{
			name:            "ui-url flag wins",
			uiURLFlag:       "https://ui.example.com",
			serverURLFlag:   "https://server.example.com",
			configPublicURL: "https://public.example.com",
			want:            "https://ui.example.com",
		},
		{
			name:            "config public_url wins over server flag",
			uiURLFlag:       "",
			serverURLFlag:   "https://server.example.com",
			configPublicURL: "https://public.example.com",
			want:            "https://public.example.com",
		},
		{
			name:          "server flag is last fallback",
			uiURLFlag:     "",
			serverURLFlag: "https://server.example.com",
			want:          "https://server.example.com",
		},
		{
			name: "all empty",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolveUIBase(tt.uiURLFlag, tt.serverURLFlag, tt.configPublicURL); got != tt.want {
				t.Fatalf("resolveUIBase = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRunPrintsPipelineView(t *testing.T) {
	stubDaggerOnPath(t, testTraceID)
	missingConfig := filepath.Join(t.TempDir(), "missing.yaml")
	// config.Load validates the always-on S3 prerequisites (CLI cache);
	// satisfy them for these config-load smoke tests.
	t.Setenv("DAGGER_KUBERNETES_CACHE_S3_BUCKET", "test-bucket")
	ctx := newTestCLIContext(t,
		"--server", "https://supv.example.com",
		"--token", "tok",
		"--ui-url", "https://supv.example.com",
		"--config", missingConfig,
		"call", "foo",
	)

	stderr := captureStderr(t, func() {
		if err := run(ctx); err != nil {
			t.Fatalf("run: %v", err)
		}
	})

	want := fmt.Sprintf("Pipeline View: https://supv.example.com/pipelines/%s", testTraceID)
	if !strings.Contains(stderr, want) {
		t.Fatalf("stderr = %q, want containing %q", stderr, want)
	}
}

func TestRunNoTraceID(t *testing.T) {
	stubDaggerOnPath(t, "no trace id here")
	missingConfig := filepath.Join(t.TempDir(), "missing.yaml")
	t.Setenv("DAGGER_KUBERNETES_CACHE_S3_BUCKET", "test-bucket")
	ctx := newTestCLIContext(t,
		"--server", "https://supv.example.com",
		"--token", "tok",
		"--config", missingConfig,
		"call", "foo",
	)

	stderr := captureStderr(t, func() {
		if err := run(ctx); err != nil {
			t.Fatalf("run: %v", err)
		}
	})

	if strings.Contains(stderr, "Pipeline View:") {
		t.Fatalf("stderr = %q, want no Pipeline View line", stderr)
	}
}

// TestRunTokenFromEnv proves the supervisor token can be supplied via the
// DAGGER_KUBERNETES_TOKEN environment variable instead of argv: the CI
// integrations rely on it to keep the credential out of the process list
// (CWE-214/CWE-532).
func TestRunTokenFromEnv(t *testing.T) {
	stubDaggerOnPath(t, testTraceID)
	t.Setenv("DAGGER_KUBERNETES_TOKEN", "env-token")
	t.Setenv("DAGGER_KUBERNETES_CACHE_S3_BUCKET", "test-bucket")
	missingConfig := filepath.Join(t.TempDir(), "missing.yaml")
	ctx := newTestCLIContext(t,
		"--server", "https://supv.example.com",
		"--ui-url", "https://supv.example.com",
		"--config", missingConfig,
		"call", "foo",
	)

	stderr := captureStderr(t, func() {
		if err := run(ctx); err != nil {
			t.Fatalf("run: %v", err)
		}
	})

	want := fmt.Sprintf("Pipeline View: https://supv.example.com/pipelines/%s", testTraceID)
	if !strings.Contains(stderr, want) {
		t.Fatalf("stderr = %q, want containing %q", stderr, want)
	}
}

// TestRunTokenFlagWinsOverEnv proves an explicit --token still takes
// precedence over the environment (urfave/cli source precedence).
func TestRunTokenFlagWinsOverEnv(t *testing.T) {
	t.Setenv("DAGGER_KUBERNETES_TOKEN", "env-token")
	ctx := newTestCLIContext(t, "--server", "https://supv.example.com", "--token", "flag-token", "call", "foo")
	if got := ctx.String("token"); got != "flag-token" {
		t.Fatalf("token = %q, want flag-token", got)
	}
}

func TestClampPollInterval(t *testing.T) {
	tests := []struct {
		in   time.Duration
		want time.Duration
	}{
		{in: -time.Second, want: minStepsPollInterval},
		{in: 0, want: minStepsPollInterval},
		{in: time.Nanosecond, want: minStepsPollInterval},
		{in: 50 * time.Millisecond, want: minStepsPollInterval},
		{in: minStepsPollInterval, want: minStepsPollInterval},
		{in: 5 * time.Second, want: 5 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.in.String(), func(t *testing.T) {
			if got := clampPollInterval(tt.in); got != tt.want {
				t.Fatalf("clampPollInterval(%v) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func buildTestTarGz(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range entries {
		hdr := &tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header: %v", err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("tar write: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func TestProvisionCLILatest(t *testing.T) {
	tarball := buildTestTarGz(t, map[string]string{"dagger": "#!/bin/sh\necho hi\n"})
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/cli/versions/latest":
			if r.URL.Query().Get("os") != "linux" || r.URL.Query().Get("arch") != "amd64" {
				t.Errorf("unexpected query %q", r.URL.RawQuery)
			}
			_, _ = fmt.Fprintf(w, `{"version":"v0.21.8","url":"%s/api/v1/cli/v0.21.8?os=linux&arch=amd64"}`, srv.URL)
		case "/api/v1/cli/v0.21.8":
			if got := r.Header.Get("Authorization"); got != "Bearer tok" {
				t.Errorf("Authorization = %q", got)
			}
			_, _ = w.Write(tarball)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	binDir, cleanup, err := provisionCLI(context.Background(), srv.URL, "tok", "", "linux", "amd64")
	if err != nil {
		t.Fatalf("provisionCLI: %v", err)
	}
	defer cleanup()

	bin := filepath.Join(binDir, "dagger")
	st, err := os.Stat(bin)
	if err != nil {
		t.Fatalf("stat dagger: %v", err)
	}
	// SEC-011: owner+group executable only — never world-executable.
	if st.Mode().Perm() != 0o750 {
		t.Fatalf("dagger mode = %04o, want 0750", st.Mode().Perm())
	}
	got, err := os.ReadFile(bin)
	if err != nil {
		t.Fatalf("read dagger: %v", err)
	}
	if !strings.Contains(string(got), "echo hi") {
		t.Fatalf("content = %q", got)
	}
}

func TestProvisionCLIPinnedVersionURL(t *testing.T) {
	tarball := buildTestTarGz(t, map[string]string{"dagger": "binary"})
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.RequestURI()
		_, _ = w.Write(tarball)
	}))
	defer srv.Close()

	binDir, cleanup, err := provisionCLI(context.Background(), srv.URL, "tok", "v0.21.4", "linux", "arm64")
	if err != nil {
		t.Fatalf("provisionCLI: %v", err)
	}
	defer cleanup()

	if gotPath != "/api/v1/cli/v0.21.4?os=linux&arch=arm64" {
		t.Fatalf("path = %q, want /api/v1/cli/v0.21.4?os=linux&arch=arm64", gotPath)
	}
	if _, err := os.Stat(filepath.Join(binDir, "dagger")); err != nil {
		t.Fatalf("dagger missing: %v", err)
	}
}

func TestProvisionCLIDownloadNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.NotFound(w, nil)
	}))
	defer srv.Close()

	_, _, err := provisionCLI(context.Background(), srv.URL, "tok", "v0.21.8", "linux", "amd64")
	if err == nil {
		t.Fatal("provisionCLI = nil, want error")
	}
	if !strings.Contains(err.Error(), "server returned 404") {
		t.Fatalf("err = %q", err)
	}
}

func TestProvisionCLILatestNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, _, err := provisionCLI(context.Background(), srv.URL, "tok", "", "linux", "amd64")
	if err == nil {
		t.Fatal("provisionCLI = nil, want error")
	}
	if !strings.Contains(err.Error(), "resolve latest cli version") {
		t.Fatalf("err = %q", err)
	}
}

func TestProvisionCLILatestInvalidJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "not json")
	}))
	defer srv.Close()

	_, _, err := provisionCLI(context.Background(), srv.URL, "tok", "", "linux", "amd64")
	if err == nil {
		t.Fatal("provisionCLI = nil, want decode error")
	}
}

func TestProvisionCLIInvalidGzip(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "definitely not gzip")
	}))
	defer srv.Close()

	_, _, err := provisionCLI(context.Background(), srv.URL, "tok", "v0.21.8", "linux", "amd64")
	if err == nil {
		t.Fatal("provisionCLI = nil, want gunzip error")
	}
}

func TestProvisionCLIMissingDaggerEntry(t *testing.T) {
	tarball := buildTestTarGz(t, map[string]string{"other": "not dagger"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(tarball)
	}))
	defer srv.Close()

	_, _, err := provisionCLI(context.Background(), srv.URL, "tok", "v0.21.8", "linux", "amd64")
	if err == nil {
		t.Fatal("provisionCLI = nil, want missing-dagger error")
	}
	if !strings.Contains(err.Error(), "dagger binary not found") {
		t.Fatalf("err = %q", err)
	}
}

func TestExtractDaggerOversized(t *testing.T) {
	old := maxDaggerBinaryBytes
	maxDaggerBinaryBytes = 1024
	defer func() { maxDaggerBinaryBytes = old }()

	// A `dagger` entry larger than the (lowered) cap must be rejected.
	tarball := buildTestTarGz(t, map[string]string{"dagger": strings.Repeat("x", 2048)})

	binDir := t.TempDir()
	err := extractDagger(bytes.NewReader(tarball), binDir)
	if err == nil {
		t.Fatal("extractDagger = nil, want oversize error")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("err = %q", err)
	}
	if _, statErr := os.Stat(filepath.Join(binDir, "dagger")); !os.IsNotExist(statErr) {
		t.Fatal("oversized dagger binary left on disk")
	}
}

func TestProvisionCLINetworkError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	url := srv.URL
	srv.Close()

	_, _, err := provisionCLI(context.Background(), url, "tok", "v0.21.8", "linux", "amd64")
	if err == nil {
		t.Fatal("provisionCLI = nil, want network error")
	}
}

func TestProvisionCLIInvalidServerURL(t *testing.T) {
	_, _, err := provisionCLI(context.Background(), "://bad", "tok", "v0.21.8", "linux", "amd64")
	if err == nil {
		t.Fatal("provisionCLI = nil, want build-request error")
	}
}

func TestGetJSONBuildRequestError(t *testing.T) {
	err := getJSON(context.Background(), "://bad", "tok", &struct{}{})
	if err == nil {
		t.Fatal("getJSON = nil, want build-request error")
	}
}

func TestGetJSONNetworkError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	url := srv.URL
	srv.Close()

	err := getJSON(context.Background(), url, "tok", &struct{}{})
	if err == nil {
		t.Fatal("getJSON = nil, want network error")
	}
}

// --- nested-step streaming (ADR-024) tests ---

type stubSnapshotSource struct {
	trace     *domain.TraceInfo
	traceErr  error
	logs      []domain.LogEntry
	logsErr   error
	lastStart time.Time
}

func (s *stubSnapshotSource) GetTrace(_ context.Context, _ string) (*domain.TraceInfo, error) {
	return s.trace, s.traceErr
}

func (s *stubSnapshotSource) QueryTraceLogs(_ context.Context, _ string, start, _ time.Time, _ int) ([]domain.LogEntry, error) {
	s.lastStart = start
	return s.logs, s.logsErr
}

func (s *stubSnapshotSource) ListTraces(_ context.Context, _ int) ([]domain.TraceListResult, error) {
	return nil, nil
}

type collectSink struct {
	events []domain.CIEvent
}

func (s *collectSink) Emit(e *domain.CIEvent) error {
	s.events = append(s.events, *e)
	return nil
}

func (s *collectSink) Flush() error { return nil }

func TestResolveStepsFlagDefaultsFromConfig(t *testing.T) {
	cfg := &domain.Config{CI: domain.CIConfig{Jenkins: domain.JenkinsConfig{
		DynamicStages:     true,
		StepsPollInterval: 7 * time.Second,
		StepsMaxDepth:     3,
	}}}

	// Explicit flags win over config.
	ctx := newTestCLIContext(t, "--steps", "--steps-poll-interval", "5s", "--steps-max-depth", "2")
	steps, interval, depth := resolveSteps(ctx, cfg)
	if !steps || interval != 5*time.Second || depth != 2 {
		t.Fatalf("resolveSteps = (%v, %v, %v), want (true, 5s, 2)", steps, interval, depth)
	}

	// Without flags, poll/depth fall back to config; steps stays false.
	ctx = newTestCLIContext(t)
	steps, interval, depth = resolveSteps(ctx, cfg)
	if steps || interval != 7*time.Second || depth != 3 {
		t.Fatalf("resolveSteps = (%v, %v, %v), want (false, 7s, 3)", steps, interval, depth)
	}
}

func TestPollTraceOnceEmitsEvents(t *testing.T) {
	root := &domain.SpanNode{SpanID: "r", Name: "build", Status: "success", Children: []*domain.SpanNode{}}
	src := &stubSnapshotSource{
		trace: &domain.TraceInfo{TraceID: testTraceID, RootSpan: root, Status: "success"},
		logs:  []domain.LogEntry{{Timestamp: time.Unix(100, 0), SpanID: "r", Line: "hello"}},
	}
	b := service.NewStepEventBuilder(0)
	sink := &collectSink{}

	if err := pollTraceOnce(context.Background(), src, b, sink, testTraceID, time.Time{}); err != nil {
		t.Fatalf("pollTraceOnce: %v", err)
	}
	if len(sink.events) == 0 {
		t.Fatal("no events emitted")
	}
	// First event is root node_started, last is pipeline_done.
	if sink.events[0].Type != domain.CIEventNodeStarted {
		t.Fatalf("events[0].Type = %q, want node_started", sink.events[0].Type)
	}
	if sink.events[len(sink.events)-1].Type != domain.CIEventPipelineDone {
		t.Fatalf("last event = %q, want pipeline_done", sink.events[len(sink.events)-1].Type)
	}
	// The query start bound was passed through to the source.
	if !src.lastStart.IsZero() {
		t.Fatalf("lastStart = %v, want zero", src.lastStart)
	}
}

func TestPollTraceOnceGetTraceError(t *testing.T) {
	src := &stubSnapshotSource{traceErr: fmt.Errorf("network down")}
	b := service.NewStepEventBuilder(0)
	sink := &collectSink{}

	err := pollTraceOnce(context.Background(), src, b, sink, testTraceID, time.Time{})
	if err == nil || !strings.Contains(err.Error(), "get trace") {
		t.Fatalf("err = %q, want get-trace error", err)
	}
}

func TestPollTraceOnceLogsError(t *testing.T) {
	src := &stubSnapshotSource{
		trace:   &domain.TraceInfo{TraceID: testTraceID, RootSpan: &domain.SpanNode{SpanID: "r", Status: "running", Children: []*domain.SpanNode{}}},
		logsErr: fmt.Errorf("loki down"),
	}
	b := service.NewStepEventBuilder(0)
	sink := &collectSink{}

	err := pollTraceOnce(context.Background(), src, b, sink, testTraceID, time.Time{})
	if err == nil || !strings.Contains(err.Error(), "query logs") {
		t.Fatalf("err = %q, want query-logs error", err)
	}
}

func TestStreamStepsPollsUntilCancelled(t *testing.T) {
	root := &domain.SpanNode{SpanID: "r", Name: "build", Status: "running", Children: []*domain.SpanNode{}}
	src := &stubSnapshotSource{
		trace: &domain.TraceInfo{TraceID: testTraceID, RootSpan: root, Status: "running"},
	}
	b := service.NewStepEventBuilder(0)
	sink := &collectSink{}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		streamSteps(ctx, src, b, sink, testTraceID, 10*time.Millisecond, observ.NewTestLogger())
		close(done)
	}()

	time.Sleep(70 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("streamSteps did not return after cancel")
	}

	if len(sink.events) == 0 {
		t.Fatal("streamSteps emitted no events")
	}
	if sink.events[0].Type != domain.CIEventNodeStarted {
		t.Fatalf("events[0].Type = %q, want node_started", sink.events[0].Type)
	}
}

type errSink struct{}

func (errSink) Emit(*domain.CIEvent) error { return fmt.Errorf("sink boom") }
func (errSink) Flush() error               { return nil }

func TestPollTraceOnceNilTraceError(t *testing.T) {
	// GetTrace succeeds with a nil trace -> Advance wraps the nil-trace error.
	src := &stubSnapshotSource{trace: nil}
	b := service.NewStepEventBuilder(0)

	err := pollTraceOnce(context.Background(), src, b, &collectSink{}, testTraceID, time.Time{})
	if err == nil || !strings.Contains(err.Error(), "advance step snapshot") {
		t.Fatalf("err = %q, want advance error", err)
	}
}

func TestPollTraceOnceEmitError(t *testing.T) {
	root := &domain.SpanNode{SpanID: "r", Name: "build", Status: "success", Children: []*domain.SpanNode{}}
	src := &stubSnapshotSource{trace: &domain.TraceInfo{TraceID: testTraceID, RootSpan: root, Status: "success"}}
	b := service.NewStepEventBuilder(0)

	err := pollTraceOnce(context.Background(), src, b, errSink{}, testTraceID, time.Time{})
	if err == nil || !strings.Contains(err.Error(), "emit step event") {
		t.Fatalf("err = %q, want emit error", err)
	}
}

func TestStreamStepsDefaultIntervalAndErrorRetry(t *testing.T) {
	// interval <= 0 falls back to the default; poll errors are logged, not
	// fatal, and the loop still returns cleanly on cancel.
	src := &stubSnapshotSource{traceErr: fmt.Errorf("network down")}
	b := service.NewStepEventBuilder(0)
	sink := &collectSink{}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		streamSteps(ctx, src, b, sink, testTraceID, 0, observ.NewTestLogger())
		close(done)
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("streamSteps did not return after cancel")
	}

	if len(sink.events) != 0 {
		t.Fatalf("events = %d, want 0 (source always errors)", len(sink.events))
	}
}

// --- timeout + trace-id-file + live pipeline-view URL tests (issue #19) ---

// stubDaggerSleeping installs a fake `dagger` executable on PATH that sleeps
// for the given number of seconds and exits 0. `exec` replaces the shell so the
// sleep process is the direct child: when the wrapper's timeout kills it, the
// stderr copy goroutine unblocks immediately instead of waiting for an orphaned
// sleep to release the inherited pipe.
func stubDaggerSleeping(t *testing.T, seconds int) {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "dagger")
	content := fmt.Sprintf("#!/bin/sh\nexec sleep %d\n", seconds)
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatalf("write sleeping dagger: %v", err)
	}
	t.Setenv("PATH", fmt.Sprintf("%s%c%s", dir, os.PathListSeparator, os.Getenv("PATH")))
}

// startTraceListServer serves GET /api/v1/traces with a single trace whose ID
// is traceID, mimicking the supervisor's discovery endpoint.
func startTraceListServer(t *testing.T, traceID string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/traces" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprintf(w, `[{"trace_id":%q}]`, traceID)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// captureStderrAsync swaps os.Stderr for a pipe and runs fn in a goroutine. It
// returns a channel that receives each stderr line as it is written (closed
// when fn returns and the pipe drains) plus a wait func returning the full
// captured output. Unlike captureStderr it does not block until fn returns, so
// tests can assert on output emitted while fn is still running.
func captureStderrAsync(t *testing.T, fn func()) (lines <-chan string, wait func() string) {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stderr = w

	lineCh := make(chan string, 256)
	var mu sync.Mutex
	var buf strings.Builder
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer close(lineCh)
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			line := sc.Text()
			mu.Lock()
			buf.WriteString(line)
			buf.WriteByte('\n')
			mu.Unlock()
			lineCh <- line
		}
	}()

	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		fn()
		_ = w.Close()
		os.Stderr = old
	}()

	wait = func() string {
		<-runDone
		for range lineCh {
		}
		<-readerDone
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
	return lineCh, wait
}

func TestRunTimeoutNoneByDefault(t *testing.T) {
	stubDaggerOnPath(t, testTraceID)
	t.Setenv("DAGGER_KUBERNETES_CACHE_S3_BUCKET", "test-bucket")
	ctx := newTestCLIContext(t,
		"--server", "https://supv.example.com",
		"--token", "tok",
		"--ui-url", "https://supv.example.com",
		"--config", filepath.Join(t.TempDir(), "missing.yaml"),
		"call", "foo",
	)

	stderr := captureStderr(t, func() {
		if err := run(ctx); err != nil {
			t.Fatalf("run: %v", err)
		}
	})

	if !strings.Contains(stderr, "timeout=none") {
		t.Fatalf("stderr = %q, want containing timeout=none", stderr)
	}
}

func TestRunZeroTimeoutAccepted(t *testing.T) {
	stubDaggerOnPath(t, testTraceID)
	t.Setenv("DAGGER_KUBERNETES_CACHE_S3_BUCKET", "test-bucket")
	ctx := newTestCLIContext(t,
		"--server", "https://supv.example.com",
		"--token", "tok",
		"--ui-url", "https://supv.example.com",
		"--config", filepath.Join(t.TempDir(), "missing.yaml"),
		"--timeout", "0",
		"call", "foo",
	)

	stderr := captureStderr(t, func() {
		if err := run(ctx); err != nil {
			t.Fatalf("run: %v", err)
		}
	})

	if !strings.Contains(stderr, "timeout=none") {
		t.Fatalf("stderr = %q, want containing timeout=none", stderr)
	}
}

func TestRunTimeoutKillsLongRunningCommand(t *testing.T) {
	stubDaggerSleeping(t, 5)
	t.Setenv("DAGGER_KUBERNETES_CACHE_S3_BUCKET", "test-bucket")
	ctx := newTestCLIContext(t,
		"--server", "https://supv.example.com",
		"--token", "tok",
		"--config", filepath.Join(t.TempDir(), "missing.yaml"),
		"--timeout", "100ms",
		"call", "foo",
	)

	var runErr error
	captureStderr(t, func() {
		done := make(chan error, 1)
		go func() { done <- run(ctx) }()
		select {
		case runErr = <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("run did not return within 2s; timeout not enforced")
		}
	})

	if runErr == nil {
		t.Fatal("run = nil, want timeout error")
	}
}

func TestRunNegativeTimeoutRejected(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	dir := t.TempDir()
	script := filepath.Join(dir, "dagger")
	content := fmt.Sprintf("#!/bin/sh\ntouch '%s'\nexit 0\n", marker)
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatalf("write marker dagger: %v", err)
	}
	t.Setenv("PATH", fmt.Sprintf("%s%c%s", dir, os.PathListSeparator, os.Getenv("PATH")))
	t.Setenv("DAGGER_KUBERNETES_CACHE_S3_BUCKET", "test-bucket")

	ctx := newTestCLIContext(t,
		"--server", "https://supv.example.com",
		"--token", "tok",
		"--config", filepath.Join(t.TempDir(), "missing.yaml"),
		"--timeout", "-1s",
		"call", "foo",
	)

	err := run(ctx)
	if err == nil || !strings.Contains(err.Error(), "--timeout must be >= 0") {
		t.Fatalf("run err = %v, want --timeout must be >= 0", err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatal("dagger was executed despite a negative timeout")
	}
}

func TestTraceIDFileWrittenFromRegexFallback(t *testing.T) {
	stubDaggerOnPath(t, testTraceID)
	t.Setenv("DAGGER_KUBERNETES_CACHE_S3_BUCKET", "test-bucket")
	idFile := filepath.Join(t.TempDir(), "trace.id")
	ctx := newTestCLIContext(t,
		"--server", "https://supv.example.com",
		"--token", "tok",
		"--ui-url", "https://supv.example.com",
		"--config", filepath.Join(t.TempDir(), "missing.yaml"),
		"--trace-id-file", idFile,
		"call", "foo",
	)

	captureStderr(t, func() {
		if err := run(ctx); err != nil {
			t.Fatalf("run: %v", err)
		}
	})

	got, err := os.ReadFile(idFile)
	if err != nil {
		t.Fatalf("read trace-id file: %v", err)
	}
	if string(got) != testTraceID {
		t.Fatalf("trace-id file = %q, want %q (no trailing newline)", got, testTraceID)
	}
}

func TestTraceIDFileNotWrittenWhenNoTraceID(t *testing.T) {
	stubDaggerOnPath(t, "no trace id here")
	t.Setenv("DAGGER_KUBERNETES_CACHE_S3_BUCKET", "test-bucket")
	idFile := filepath.Join(t.TempDir(), "trace.id")
	ctx := newTestCLIContext(t,
		"--server", "https://supv.example.com",
		"--token", "tok",
		"--config", filepath.Join(t.TempDir(), "missing.yaml"),
		"--trace-id-file", idFile,
		"call", "foo",
	)

	captureStderr(t, func() {
		if err := run(ctx); err != nil {
			t.Fatalf("run: %v", err)
		}
	})

	if _, err := os.Stat(idFile); !os.IsNotExist(err) {
		t.Fatalf("trace-id file exists (err=%v), want absent when no trace ID", err)
	}
}

func TestTraceIDFileEnvVar(t *testing.T) {
	stubDaggerOnPath(t, testTraceID)
	t.Setenv("DAGGER_KUBERNETES_CACHE_S3_BUCKET", "test-bucket")
	idFile := filepath.Join(t.TempDir(), "trace.id")
	t.Setenv("DAGGER_KUBERNETES_TRACE_ID_FILE", idFile)
	ctx := newTestCLIContext(t,
		"--server", "https://supv.example.com",
		"--token", "tok",
		"--ui-url", "https://supv.example.com",
		"--config", filepath.Join(t.TempDir(), "missing.yaml"),
		"call", "foo",
	)

	captureStderr(t, func() {
		if err := run(ctx); err != nil {
			t.Fatalf("run: %v", err)
		}
	})

	got, err := os.ReadFile(idFile)
	if err != nil {
		t.Fatalf("read trace-id file: %v", err)
	}
	if string(got) != testTraceID {
		t.Fatalf("trace-id file = %q, want %q", got, testTraceID)
	}
}

func TestTraceIDFileWriteErrorNonFatal(t *testing.T) {
	stubDaggerOnPath(t, testTraceID)
	t.Setenv("DAGGER_KUBERNETES_CACHE_S3_BUCKET", "test-bucket")
	badPath := filepath.Join(t.TempDir(), "does-not-exist", "trace.id")
	ctx := newTestCLIContext(t,
		"--server", "https://supv.example.com",
		"--token", "tok",
		"--ui-url", "https://supv.example.com",
		"--config", filepath.Join(t.TempDir(), "missing.yaml"),
		"--trace-id-file", badPath,
		"call", "foo",
	)

	stderr := captureStderr(t, func() {
		if err := run(ctx); err != nil {
			t.Fatalf("run: %v", err)
		}
	})

	if !strings.Contains(stderr, "Pipeline View:") {
		t.Fatalf("stderr = %q, want Pipeline View line despite write failure", stderr)
	}
}

func TestTraceIDFileWrittenOnDiscovery(t *testing.T) {
	const supervisorID = "11111111111111111111111111111111"
	srv := startTraceListServer(t, supervisorID)
	stubDaggerSleeping(t, 2)
	t.Setenv("DAGGER_KUBERNETES_CACHE_S3_BUCKET", "test-bucket")
	idFile := filepath.Join(t.TempDir(), "trace.id")
	ctx := newTestCLIContext(t,
		"--server", srv.URL,
		"--token", "tok",
		"--ui-url", "https://supv.example.com",
		"--config", filepath.Join(t.TempDir(), "missing.yaml"),
		"--trace-id-file", idFile,
		"call", "foo",
	)

	var runErr error
	var runReturned atomic.Bool
	done := make(chan struct{})
	go func() {
		runErr = run(ctx)
		runReturned.Store(true)
		close(done)
	}()

	var content []byte
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(idFile); err == nil {
			if runReturned.Load() {
				t.Fatal("trace-id file appeared only after run returned")
			}
			content = b
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if content == nil {
		t.Fatal("trace-id file never appeared before run returned")
	}
	<-done
	if runErr != nil {
		t.Fatalf("run: %v", runErr)
	}
	if string(content) != supervisorID {
		t.Fatalf("trace-id file = %q, want supervisor id %q", content, supervisorID)
	}
}

func TestPipelineViewURLLiveOnDiscovery(t *testing.T) {
	const supervisorID = "22222222222222222222222222222222"
	srv := startTraceListServer(t, supervisorID)
	stubDaggerSleeping(t, 2)
	t.Setenv("DAGGER_KUBERNETES_CACHE_S3_BUCKET", "test-bucket")
	ctx := newTestCLIContext(t,
		"--server", srv.URL,
		"--token", "tok",
		"--ui-url", "https://supv.example.com",
		"--config", filepath.Join(t.TempDir(), "missing.yaml"),
		"call", "foo",
	)

	var runErr error
	var runReturned atomic.Bool
	lines, wait := captureStderrAsync(t, func() {
		runErr = run(ctx)
		runReturned.Store(true)
	})

	wantLive := fmt.Sprintf("[dagger-kubernetes-ci] Pipeline View (live): https://supv.example.com/pipelines/%s", supervisorID)
	liveSeen, liveBeforeReturn := false, false
	timeout := time.After(1500 * time.Millisecond)
loop:
	for {
		select {
		case line := <-lines:
			if line == wantLive {
				liveSeen = true
				liveBeforeReturn = !runReturned.Load()
				break loop
			}
		case <-timeout:
			break loop
		}
	}
	full := wait()

	if runErr != nil {
		t.Fatalf("run: %v", runErr)
	}
	if !liveSeen {
		t.Fatalf("live pipeline-view line not seen; stderr=%q", full)
	}
	if !liveBeforeReturn {
		t.Fatal("live pipeline-view line emitted only after run returned")
	}
	if got := strings.Count(full, wantLive); got != 1 {
		t.Fatalf("live line count = %d, want 1; stderr=%q", got, full)
	}
	wantFinal := fmt.Sprintf("Pipeline View: https://supv.example.com/pipelines/%s", supervisorID)
	if !strings.Contains(full, wantFinal) {
		t.Fatalf("stderr = %q, want end-of-run summary %q", full, wantFinal)
	}
}

func TestPipelineViewURLLiveErrorNonFatal(t *testing.T) {
	const badID = "bad id!"
	srv := startTraceListServer(t, badID)
	stubDaggerSleeping(t, 2)
	t.Setenv("DAGGER_KUBERNETES_CACHE_S3_BUCKET", "test-bucket")
	ctx := newTestCLIContext(t,
		"--server", srv.URL,
		"--token", "tok",
		"--ui-url", "https://supv.example.com",
		"--config", filepath.Join(t.TempDir(), "missing.yaml"),
		"call", "foo",
	)

	stderr := captureStderr(t, func() {
		if err := run(ctx); err != nil {
			t.Fatalf("run: %v", err)
		}
	})

	if !strings.Contains(stderr, "discovered trace "+badID) {
		t.Fatalf("stderr = %q, want discovered trace line", stderr)
	}
	if strings.Contains(stderr, "Pipeline View (live):") {
		t.Fatalf("stderr = %q, want no live line for an invalid trace ID", stderr)
	}
}

// newCIApp builds the app exactly like main() does, so tests can drive the
// real flag set and run() through app.Run.
func newCIApp() *cli.App {
	return &cli.App{
		Name:   "dagger-kubernetes-ci",
		Usage:  "Dagger Kubernetes CI helper",
		Flags:  ciFlags(),
		Action: run,
	}
}

// TestRunConfigLoadsWithDevNull drives the exact Jenkins shared-library
// invocation (--config /dev/null): the config load must pass the wrapper's
// client-only validation profile, so the run fails on the missing
// --server/--token and never on supervisor-only validation.
func TestRunConfigLoadsWithDevNull(t *testing.T) {
	t.Setenv("DAGGER_KUBERNETES_TOKEN", "")

	err := newCIApp().Run([]string{"dagger-kubernetes-ci", "--config", "/dev/null"})
	if err == nil {
		t.Fatal("app.Run = nil, want --server/--token error")
	}
	if !strings.Contains(err.Error(), "--server and --token required") {
		t.Fatalf("app.Run error = %q, want --server and --token required", err.Error())
	}
	for _, banned := range []string{"validate cli config", "validate server config"} {
		if strings.Contains(err.Error(), banned) {
			t.Fatalf("app.Run error = %q, must not contain %q", err.Error(), banned)
		}
	}
}

// TestRunFailsFastOnInvalidCIConfig proves client-relevant validation is
// retained: a bad ci.jenkins.steps_poll_interval still fails the wrapper at
// config load, before any dagger command runs.
func TestRunFailsFastOnInvalidCIConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.app.yaml")
	content := "ci:\n  jenkins:\n    dynamic_stages: true\n    steps_poll_interval: \"0s\"\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	err := newCIApp().Run([]string{"dagger-kubernetes-ci", "--config", path})
	if err == nil {
		t.Fatal("app.Run = nil, want config validation error")
	}
	for _, want := range []string{
		"load config",
		"validate ci config",
		"ci.jenkins.steps_poll_interval must be > 0",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("app.Run error = %q, want containing %q", err.Error(), want)
		}
	}
}

// TestRunDevNullWithTokenFailsWithoutServer proves the exact hazard the code
// review flagged: with the Jenkins shared library's invocation shape
// (--config /dev/null, no --server) and a NON-EMPTY DAGGER_KUBERNETES_TOKEN,
// the wrapper must fail with "--server and --token required" instead of
// silently falling back to the compiled-in default server.public_url
// (https://supv.example.com) and targeting the wrong server.
func TestRunDevNullWithTokenFailsWithoutServer(t *testing.T) {
	t.Setenv("DAGGER_KUBERNETES_TOKEN", "env-token")

	err := newCIApp().Run([]string{"dagger-kubernetes-ci", "--config", "/dev/null"})
	if err == nil {
		t.Fatal("app.Run = nil, want --server/--token error")
	}
	if !strings.Contains(err.Error(), "--server and --token required") {
		t.Fatalf("app.Run error = %q, want --server and --token required", err.Error())
	}
	for _, banned := range []string{"validate cli config", "validate server config"} {
		if strings.Contains(err.Error(), banned) {
			t.Fatalf("app.Run error = %q, must not contain %q", err.Error(), banned)
		}
	}
}

// TestFileExistsRegularOnly proves fileExists reports true only for regular
// files: /dev/null (a char device) and directories count as "no config file"
// so compiled-in defaults are never trusted as the wrapper's target.
func TestFileExistsRegularOnly(t *testing.T) {
	dir := t.TempDir()
	regular := filepath.Join(dir, "config.app.yaml")
	if err := os.WriteFile(regular, []byte("server: {}\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	tests := []struct {
		name string
		path string
		want bool
	}{
		{name: "regular file", path: regular, want: true},
		{name: "dev null char device", path: "/dev/null", want: false},
		{name: "directory", path: dir, want: false},
		{name: "missing path", path: filepath.Join(dir, "missing.yaml"), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := fileExists(tt.path); got != tt.want {
				t.Fatalf("fileExists(%q) = %v, want %v", tt.path, got, tt.want)
			}
		})
	}
}

// TestPollSummaryCancelledContextReturnsImmediately covers SEC-010: a
// cancelled root context stops the summary poll at once instead of sleeping
// out the remaining 2s iterations.
func TestPollSummaryCancelledContextReturnsImmediately(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		pollSummary(ctx, "http://127.0.0.1:1/trace")
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("pollSummary did not return after context cancel")
	}
}

// TestPollSummaryStopsOnTerminalStatus: the poll returns once the trace
// reaches a terminal status (non-cancel path).
func TestPollSummaryStopsOnTerminalStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status": "success"}`))
	}))
	defer srv.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		pollSummary(context.Background(), srv.URL)
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("pollSummary did not return after terminal status")
	}
}

func TestResolveCloneURL(t *testing.T) {
	cases := []struct {
		name     string
		repo     string
		cloneURL string
		want     string
	}{
		{name: "explicit wins", repo: "acme/repo", cloneURL: "https://git.example.com/acme/repo.git", want: "https://git.example.com/acme/repo.git"},
		{name: "already url", repo: "https://github.com/acme/repo.git", want: "https://github.com/acme/repo.git"},
		{name: "host qualified", repo: "github.com/acme/repo", want: "https://github.com/acme/repo.git"},
		{name: "host qualified with git suffix", repo: "github.com/acme/repo.git", want: "https://github.com/acme/repo.git"},
		{name: "bare owner/repo rejected", repo: "acme/repo", want: ""},
		{name: "empty", repo: "", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveCloneURL(tc.repo, tc.cloneURL); got != tc.want {
				t.Fatalf("resolveCloneURL = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRunnerEnvSetsBothEngineVars(t *testing.T) {
	env := runnerEnv("https://example.com", "tok", "acme", defaultRunnerHost)
	joined := strings.Join(env, "\n")
	for _, want := range []string{
		"DAGGER_ENGINE=cloud",
		"_EXPERIMENTAL_DAGGER_RUNNER_HOST=dagger-cloud://self",
		"OTEL_EXPORTER_OTLP_TRACES_LIVE=1",
		"DAGGER_ORG=acme",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("env missing %q: %v", want, env)
		}
	}
	if strings.Contains(strings.Join(runnerEnv("https://example.com", "tok", "", defaultRunnerHost), "\n"), "DAGGER_ORG=") {
		t.Fatal("empty org must not set DAGGER_ORG")
	}
	// No runner host means no export: an explicit --engine selector must win.
	// The inherited process env is left untouched (it is neither replaced nor
	// duplicated).
	noHost := runnerEnv("https://example.com", "tok", "", "")
	if got, want := envKeyCount(noHost, runnerHostEnvName), envKeyCount(os.Environ(), runnerHostEnvName); got != want {
		t.Fatalf("empty runner host changed %s entries: got %d, want %d", runnerHostEnvName, got, want)
	}
}

// envKeyCount counts entries for key in env.
func envKeyCount(env []string, key string) int {
	prefix := fmt.Sprintf("%s=", key)
	n := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			n++
		}
	}
	return n
}

func TestWithSilentFlag(t *testing.T) {
	cases := []struct {
		name   string
		args   []string
		silent bool
		want   []string
	}{
		{name: "off", args: []string{"call", "build"}, want: []string{"call", "build"}},
		{name: "prepends before subcommand", args: []string{"call", "build"}, silent: true, want: []string{"--silent", "call", "build"}},
		{name: "already present", args: []string{"--silent", "call"}, silent: true, want: []string{"--silent", "call"}},
		{name: "short form present", args: []string{"call", "-s", "build"}, silent: true, want: []string{"call", "-s", "build"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := withSilentFlag(tc.args, tc.silent)
			if strings.Join(got, " ") != strings.Join(tc.want, " ") {
				t.Fatalf("withSilentFlag = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSilentArgs(t *testing.T) {
	cases := []struct {
		name string
		env  string
		args []string
		want []string
	}{
		{name: "unset", env: "", args: []string{"check", "-l"}, want: []string{"check", "-l"}},
		{name: "true", env: "1", args: []string{"check", "-l"}, want: []string{"--silent", "check", "-l"}},
		{name: "parse bool true", env: "TRUE", args: []string{"check", "-l"}, want: []string{"--silent", "check", "-l"}},
		{name: "false", env: "0", args: []string{"check", "-l"}, want: []string{"check", "-l"}},
		{name: "unparseable", env: "maybe", args: []string{"check", "-l"}, want: []string{"check", "-l"}},
		{name: "idempotent", env: "1", args: []string{"--silent", "check"}, want: []string{"--silent", "check"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DAGGER_SILENT", tc.env)
			got := silentArgs(tc.args)
			if strings.Join(got, " ") != strings.Join(tc.want, " ") {
				t.Fatalf("silentArgs = %v, want %v", got, tc.want)
			}
		})
	}
}

// renderCheckTable renders an aligned table (2+ spaces between columns) so the
// parser sees the same shape a CLI tablewriter produces.
func renderCheckTable(header []string, rows [][]string) string {
	widths := make([]int, len(header))
	for i, h := range header {
		widths[i] = len(h)
	}
	for _, row := range rows {
		for i := 0; i < len(row) && i < len(widths); i++ {
			if len(row[i]) > widths[i] {
				widths[i] = len(row[i])
			}
		}
	}
	renderRow := func(cells []string) string {
		var b strings.Builder
		for i := range header {
			cell := ""
			if i < len(cells) {
				cell = cells[i]
			}
			b.WriteString(cell)
			if i+1 < len(header) {
				b.WriteString(strings.Repeat(" ", widths[i]-len(cell)+2))
			}
		}
		return strings.TrimRight(b.String(), " ")
	}
	var b strings.Builder
	b.WriteString(renderRow(header))
	b.WriteString("\n")
	sep := make([]string, len(header))
	for i := range sep {
		sep[i] = strings.Repeat("-", widths[i])
	}
	b.WriteString(renderRow(sep))
	b.WriteString("\n")
	for _, row := range rows {
		b.WriteString(renderRow(row))
		b.WriteString("\n")
	}
	return b.String()
}

func TestParseCheckList(t *testing.T) {
	legacy := renderCheckTable(
		[]string{"NAME", "DESCRIPTION"},
		[][]string{{"build", "Build the project"}, {"test", "Run the tests"}},
	)
	v1 := renderCheckTable(
		[]string{"MODULE", "GO-PACKAGE", "GO-TEST", "VITEST-PROJECT", "VITEST-TEST-FILE", "CHECK", "DESCRIPTION"},
		[][]string{
			{"go", "./...", "TestGet", "", "", "get-item", "fetch one item"},
			{"go", "./...", "", "", "", "list-items", "list every item"},
			{"node", "", "", "web", "app.test.ts", "vitest", "run vitest"},
		},
	)
	cases := []struct {
		name string
		out  string
		want []string
	}{
		{name: "legacy name table", out: legacy, want: []string{"build", "test"}},
		{name: "v1.0 multi-column table", out: v1, want: []string{"get-item", "list-items", "vitest"}},
		{name: "header only", out: renderCheckTable([]string{"NAME", "DESCRIPTION"}, nil)},
		{name: "empty output", out: ""},
		{name: "short row skipped", out: strings.Join([]string{
			"NAME    DESCRIPTION",
			"------  -----------",
			"build   Build it",
			"",
		}, "\n") + "\n", want: []string{"build"}},
		{name: "name with separators", out: renderCheckTable(
			[]string{"NAME", "DESCRIPTION"},
			[][]string{{"go/pkg:Test=a", "unit test"}},
		), want: []string{"go/pkg:Test=a"}},
		{name: "tab separated", out: "NAME\tDESCRIPTION\nbuild\tBuild it\ntest\tRun it\n", want: []string{"build", "test"}},
		{name: "headerless rows use first column", out: "build  Build it\ntest   Run it\n", want: []string{"build", "test"}},
		{
			// The live beta.28 failure: lipgloss styled the whole row, so the
			// ESC[1m prefix landed inside the persisted check name.
			name: "styled header and cell",
			out: "\x1b[1mNAME\x1b[0m    DESCRIPTION\n" +
				"------    -----------\n" +
				"\x1b[1mName\x1b[0m    \x1b[2mstyled row\x1b[0m\n",
			want: []string{"Name"},
		},
		{
			name: "styled check column",
			out: "MODULE    CHECK\n" +
				"------    -----\n" +
				"go        \x1b[32mget-item\x1b[0m\n",
			want: []string{"get-item"},
		},
		{
			name: "osc hyperlink in cell",
			out: "NAME    DESCRIPTION\n" +
				"------  -----------\n" +
				"\x1b]8;;https://example.test\x07build\x1b]8;;\x07    build it\n",
			want: []string{"build"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseCheckTable(tc.out).names()
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("check names = %v, want %v (input %q)", got, tc.want, tc.out)
			}
		})
	}
}

func TestCheckDescriptors(t *testing.T) {
	out := renderCheckTable(
		[]string{"MODULE", "GO-PACKAGE", "GO-TEST", "VITEST-PROJECT", "VITEST-TEST-FILE", "CHECK", "DESCRIPTION"},
		[][]string{
			{"go", "./...", "TestGet", "", "", "get-item", "fetch one item"},
			{"node", "", "", "web", "app.test.ts", "vitest", "run vitest"},
		},
	)
	got := parseCheckTable(out).descriptors()
	if len(got) != 2 {
		t.Fatalf("descriptors = %+v, want 2", got)
	}
	if got[0].Name != "get-item" || got[0].Filters["MODULE"] != "go" || got[0].Filters["GO-TEST"] != "TestGet" {
		t.Fatalf("first descriptor = %+v", got[0])
	}
	if _, ok := got[0].Filters["CHECK"]; ok {
		t.Fatal("CHECK column must not be a filter")
	}
	if _, ok := got[0].Filters["DESCRIPTION"]; ok {
		t.Fatal("DESCRIPTION column must not be a filter")
	}
	if _, ok := got[0].Filters["VITEST-PROJECT"]; ok {
		t.Fatal("empty columns must be omitted")
	}
	if got[1].Name != "vitest" || got[1].Filters["VITEST-TEST-FILE"] != "app.test.ts" {
		t.Fatalf("second descriptor = %+v", got[1])
	}

	// Legacy NAME/DESCRIPTION table: no filters, names still reported.
	legacy := parseCheckTable(renderCheckTable([]string{"NAME", "DESCRIPTION"}, [][]string{{"build", "Build it"}})).descriptors()
	if len(legacy) != 1 || legacy[0].Name != "build" || len(legacy[0].Filters) != 0 {
		t.Fatalf("legacy descriptors = %+v", legacy)
	}

	// Styled cells must not leak ANSI into a descriptor name or filter value.
	styled := parseCheckTable(strings.Join([]string{
		"MODULE    CHECK        GO-TEST",
		"------    -----        -------",
		"\x1b[36mgo\x1b[0m        \x1b[1mget-item\x1b[0m     \x1b[33mTestGet\x1b[0m",
	}, "\n")).descriptors()
	if len(styled) != 1 || styled[0].Name != "get-item" {
		t.Fatalf("styled descriptors = %+v", styled)
	}
	if styled[0].Filters["MODULE"] != "go" || styled[0].Filters["GO-TEST"] != "TestGet" {
		t.Fatalf("styled filters = %+v", styled[0].Filters)
	}
}

func TestParseCheckListTruncatedTable(t *testing.T) {
	// A row that ends before the CHECK column must be skipped, never reported
	// with a DESCRIPTION value as its name.
	out := strings.Join([]string{
		"MODULE    GO-PACKAGE    CHECK    DESCRIPTION",
		"------    ----------    -----    -----------",
		"go        ./...",
	}, "\n")
	if got := parseCheckTable(out).names(); len(got) != 0 {
		t.Fatalf("truncated row must be skipped, got %v", got)
	}
}

func TestUpsertEnv(t *testing.T) {
	base := []string{"PATH=/bin", "DAGGER_ORG=old", "DAGGER_ORG=duplicate", "OTHER=1"}
	got := upsertEnv(base, "DAGGER_ORG", "new")
	if got[0] != "PATH=/bin" {
		t.Errorf("unrelated entry lost: %v", got)
	}
	if got[2] != "OTHER=1" {
		t.Errorf("unrelated entry lost: %v", got)
	}
	count := 0
	for _, kv := range got {
		if strings.HasPrefix(kv, "DAGGER_ORG=") {
			count++
			if kv != "DAGGER_ORG=new" {
				t.Errorf("value = %q, want DAGGER_ORG=new", kv)
			}
		}
	}
	if count != 1 {
		t.Errorf("duplicate keys left behind: %v", got)
	}
	appended := upsertEnv([]string{"PATH=/bin"}, "NEW", "v")
	if len(appended) != 2 || appended[1] != "NEW=v" {
		t.Errorf("append failed: %v", appended)
	}
	// A key that is a prefix of another must not match.
	kept := upsertEnv([]string{"FOOBAR=1"}, "FOO", "2")
	if len(kept) != 2 || kept[0] != "FOOBAR=1" {
		t.Errorf("prefix key matched: %v", kept)
	}
}

func TestDaggerEnvUpsert(t *testing.T) {
	base := []string{"DAGGER_ORG=stale", "PATH=/bin"}
	env := daggerEnv(base, &daggerEnvOpts{
		Server: "https://example.com", Token: "tok", RunnerHost: defaultRunnerHost,
		EngineVersion: "v1.0.0-beta.20", Org: "acme",
	})
	// CI=true is what makes the Dagger CLI tag the trace as a CI run
	// (dagger.io/ci=true → ci_provider), so checks/workflows stop looking
	// anonymous in the pipeline view.
	want := map[string]string{
		"CI":                             "true",
		"DAGGER_CLOUD_URL":               "https://example.com",
		"DAGGER_CLOUD_TOKEN":             "tok",
		"OTEL_EXPORTER_OTLP_TRACES_LIVE": "1",
		runnerHostEnvName:                defaultRunnerHost,
		"_EXPERIMENTAL_DAGGER_TAG":       "v1.0.0-beta.20",
		"DAGGER_ORG":                     "acme",
	}
	seen := make(map[string]int, len(env))
	for _, kv := range env {
		key, value, ok := strings.Cut(kv, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", kv)
		}
		seen[key]++
		if w, ok := want[key]; ok && value != w {
			t.Errorf("%s = %q, want %q", key, value, w)
		}
	}
	for key := range want {
		if seen[key] != 1 {
			t.Errorf("%s appears %d times, want 1 (%v)", key, seen[key], env)
		}
	}

	// An inherited CI= (e.g. a developer shell) is normalized, not duplicated.
	inherited := daggerEnv([]string{"PATH=/bin", "CI=false"}, &daggerEnvOpts{Server: "s", Token: "t"})
	ciEntries := 0
	for _, kv := range inherited {
		if kv == "CI=true" {
			ciEntries++
		}
	}
	if ciEntries != 1 {
		t.Fatalf("CI entries = %d, want exactly one CI=true in %v", ciEntries, inherited)
	}

	// Empty optional values are omitted, not blanked.
	minimal := daggerEnv([]string{"PATH=/bin"}, &daggerEnvOpts{Server: "s", Token: "t"})
	joined := strings.Join(minimal, "\n")
	for _, absent := range []string{runnerHostEnvName, "_EXPERIMENTAL_DAGGER_TAG", "DAGGER_ORG="} {
		if strings.Contains(joined, absent) {
			t.Errorf("optional %q must be omitted: %v", absent, minimal)
		}
	}
}

func TestResolveRunnerHost(t *testing.T) {
	cases := []struct {
		name      string
		requested string
		args      []string
		want      string
	}{
		{name: "default", requested: defaultRunnerHost, args: []string{"call", "build"}, want: defaultRunnerHost},
		{name: "explicit engine flag", requested: defaultRunnerHost, args: []string{"call", "--engine", "ssh://host", "build"}, want: ""},
		{name: "inline engine flag", requested: defaultRunnerHost, args: []string{"call", "--engine=k8s://ctx", "build"}, want: ""},
		{name: "empty requested stays empty", requested: "", args: []string{"call"}, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveRunnerHost(tc.requested, tc.args); got != tc.want {
				t.Fatalf("resolveRunnerHost = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestXReleaseRequested(t *testing.T) {
	cases := []struct {
		name string
		args []string
		env  []string
		want bool
	}{
		{name: "flag", args: []string{"call", "--x-release", "v1.0.0"}, want: true},
		{name: "flag with value", args: []string{"call", "--x-release=v1.0.0"}, want: true},
		{name: "env", args: []string{"call"}, env: []string{"DAGGER_X_RELEASE=v1.0.0"}, want: true},
		{name: "empty env", args: []string{"call"}, env: []string{"DAGGER_X_RELEASE="}, want: false},
		{name: "absent", args: []string{"call"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := xReleaseRequested(tc.args, tc.env); got != tc.want {
				t.Fatalf("xReleaseRequested = %v, want %v", got, tc.want)
			}
		})
	}
}

// fakeCLI writes an executable that prints version as its `version` output.
func fakeCLI(t *testing.T, version string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "dagger")
	script := fmt.Sprintf("#!/bin/sh\necho \"dagger %s (dagger-cloud://self) linux/amd64\"\n", version)
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil { //nolint:gosec // test helper must be executable
		t.Fatalf("write fake cli: %v", err)
	}
	return path
}

func TestCheckXReleaseRunnerHost(t *testing.T) {
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	ctx := context.Background()

	cases := []struct {
		name       string
		version    string
		args       []string
		env        []string
		runnerHost string
		wantErr    bool
	}{
		{name: "no x-release", version: "v0.21.7", args: []string{"call"}, runnerHost: defaultRunnerHost},
		{name: "explicit engine wins", version: "v0.21.7", args: []string{"call", "--x-release", "--engine", "ssh://h"}, runnerHost: ""},
		{name: "old cli rejected", version: "v0.21.7", args: []string{"call", "--x-release"}, runnerHost: defaultRunnerHost, wantErr: true},
		{name: "minimum accepted", version: "v0.21.8", args: []string{"call", "--x-release"}, runnerHost: defaultRunnerHost},
		{name: "beta accepted", version: "v1.0.0-beta.28", args: []string{"call", "--x-release"}, runnerHost: defaultRunnerHost},
		{name: "env-triggered rejected", version: "v0.21.7", args: []string{"call"}, env: []string{"DAGGER_X_RELEASE=v1.0.0"}, runnerHost: defaultRunnerHost, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bin := fakeCLI(t, tc.version)
			err := checkXReleaseRunnerHost(ctx, logger, bin, tc.args, tc.env, tc.runnerHost)
			if (err != nil) != tc.wantErr {
				t.Fatalf("checkXReleaseRunnerHost error = %v, wantErr %v", err, tc.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), runnerHostEnvName) {
				t.Fatalf("error must name the dropped env var: %v", err)
			}
		})
	}
}

func TestCheckXReleaseRunnerHostUnknownVersion(t *testing.T) {
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	bin := fakeCLI(t, "devel")
	if err := checkXReleaseRunnerHost(context.Background(), logger, bin, []string{"call", "--x-release"}, nil, defaultRunnerHost); err != nil {
		t.Fatalf("unknown CLI version must warn and proceed, got %v", err)
	}
	// A missing binary is also "unknown": warn, do not fail the run here (the
	// dispatch itself reports the real exec error).
	if err := checkXReleaseRunnerHost(context.Background(), logger, filepath.Join(t.TempDir(), "absent"), []string{"call", "--x-release"}, nil, defaultRunnerHost); err != nil {
		t.Fatalf("missing CLI must warn and proceed, got %v", err)
	}
}

func TestCliSemver(t *testing.T) {
	cases := []struct {
		name    string
		version string
		want    string
	}{
		{name: "0.21 form", version: "v0.21.10", want: "v0.21.10"},
		{name: "beta form", version: "v1.0.0-beta.28", want: "v1.0.0-beta.28"},
		{name: "unparseable", version: "devel", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cliSemver(context.Background(), fakeCLI(t, tc.version), nil); got != tc.want {
				t.Fatalf("cliSemver = %q, want %q", got, tc.want)
			}
		})
	}
	if got := cliSemver(context.Background(), filepath.Join(t.TempDir(), "absent"), nil); got != "" {
		t.Fatalf("missing binary must yield empty version, got %q", got)
	}
}

func TestProvisionCLILatestUsesServerURL(t *testing.T) {
	tarball := buildTestTarGz(t, map[string]string{"dagger": "binary"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/cli/versions/latest":
			// Point url at an unreachable host to prove the download URL is
			// built from serverURL, not latest.url (hairpin NAT avoidance).
			_, _ = fmt.Fprintf(w, `{"version":"v0.21.8","url":"https://unreachable.invalid/api/v1/cli/v0.21.8?os=linux&arch=amd64"}`)
		case "/api/v1/cli/v0.21.8":
			_, _ = w.Write(tarball)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	binDir, cleanup, err := provisionCLI(context.Background(), srv.URL, "tok", "", "linux", "amd64")
	if err != nil {
		t.Fatalf("provisionCLI: %v", err)
	}
	defer cleanup()
	if _, err := os.Stat(filepath.Join(binDir, "dagger")); err != nil {
		t.Fatalf("dagger missing: %v", err)
	}
}

func TestResolveDaggerBinProvisionsAbsolutePath(t *testing.T) {
	tarball := buildTestTarGz(t, map[string]string{"dagger": "#!/bin/sh\necho hi\n"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/cli/versions/latest":
			_, _ = fmt.Fprintf(w, `{"version":"v0.21.8","url":""}`)
		case "/api/v1/cli/v0.21.8":
			_, _ = w.Write(tarball)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Force the provisioning path by emptying PATH so LookPath fails.
	t.Setenv("PATH", t.TempDir())
	bin, env, cleanup, err := resolveDaggerBin(context.Background(), srv.URL, "tok")
	if err != nil {
		t.Fatalf("resolveDaggerBin: %v", err)
	}
	defer cleanup()
	if !filepath.IsAbs(bin) {
		t.Fatalf("bin = %q, want absolute", bin)
	}
	if _, err := os.Stat(bin); err != nil {
		t.Fatalf("provisioned dagger missing: %v", err)
	}
	if !strings.Contains(strings.Join(env, "\n"), filepath.Dir(bin)) {
		t.Fatalf("env must prepend the provisioned bin dir: %v", env)
	}
}

func TestCheckFilterArgv(t *testing.T) {
	got, err := checkFilterArgv([]string{"go-test=TestGet", "vitest-test-file=app.test.ts"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--go-test=TestGet", "--vitest-test-file=app.test.ts"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("checkFilterArgv = %v, want %v", got, want)
	}
	if empty, err := checkFilterArgv(nil); err != nil || len(empty) != 0 {
		t.Fatalf("empty filters = %v, %v", empty, err)
	}
	if _, err := checkFilterArgv([]string{"--rm -rf"}); err == nil {
		t.Fatal("invalid filter must be rejected")
	}
}

func TestGuardInteractive(t *testing.T) {
	original := stdinIsTerminal
	t.Cleanup(func() { stdinIsTerminal = original })

	cases := []struct {
		name      string
		args      []string
		steps     bool
		tty       bool
		wantError bool
	}{
		{name: "call is fine", args: []string{"call", "build"}, tty: false},
		{name: "check -l is fine", args: []string{"check", "-l"}, tty: false},
		{name: "shell without tty", args: []string{"shell"}, tty: false, wantError: true},
		{name: "shell with tty", args: []string{"shell"}, tty: true},
		{name: "shell in steps mode", args: []string{"shell"}, tty: true, steps: true, wantError: true},
		{name: "silent prefix still detects shell", args: []string{"--silent", "shell"}, tty: false, wantError: true},
		{name: "check interactive short without tty", args: []string{"check", "-i", "build"}, tty: false, wantError: true},
		{name: "check interactive short with tty", args: []string{"check", "-i", "build"}, tty: true},
		{name: "check interactive long", args: []string{"check", "--interactive", "build"}, tty: false, wantError: true},
		{name: "interactive flag before check is not a shell", args: []string{"call", "-i"}, tty: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdinIsTerminal = func() bool { return tc.tty }
			err := guardInteractive(tc.args, tc.steps)
			if (err != nil) != tc.wantError {
				t.Fatalf("guardInteractive(%v, %v) err = %v, wantError %v", tc.args, tc.steps, err, tc.wantError)
			}
		})
	}
}

func TestScanWorkflowFilesDiscoveryPaths(t *testing.T) {
	workdir := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		path := filepath.Join(workdir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(".dagger/workflows/release.yaml", "name: release\njobs: {build: {call: build}}\n")
	write("ci/workflows/test.yml", "name: test\njobs: {test: {call: test}}\n")
	write("ci/context/payload.json", `{"a":1}`)
	write("ci/workflows/refs.yaml", `jobs: {x: {call: file("ci/context/payload.json")}}`)

	files, contextFiles := scanWorkflowFiles(workdir, []string{".dagger/workflows", "ci/workflows"})
	if len(files) != 3 {
		t.Fatalf("workflow files = %v, want 3", files)
	}
	if _, ok := files["release.yaml"]; !ok {
		t.Fatalf("missing release.yaml: %v", files)
	}
	if _, ok := contextFiles["ci/context/payload.json"]; !ok {
		t.Fatalf("context file not captured: %v", contextFiles)
	}

	// An escaping path is ignored and does not leak files outside the checkout.
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.yaml"), []byte("name: secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	escaped, _ := scanWorkflowFiles(workdir, []string{filepath.Join("..", filepath.Base(outside))})
	if len(escaped) != 0 {
		t.Fatalf("escaping path must be ignored: %v", escaped)
	}

	// Missing directories are skipped silently.
	if files, ctx := scanWorkflowFiles(workdir, []string{"absent"}); len(files) != 0 || len(ctx) != 0 {
		t.Fatalf("missing dir = %v / %v", files, ctx)
	}
}

func TestWorkflowPaths(t *testing.T) {
	if got := workflowPaths(nil); len(got) != 1 || got[0] != defaultWorkflowPath {
		t.Fatalf("default workflow paths = %v", got)
	}
	if got := workflowPaths([]string{"a", "b"}); len(got) != 2 || got[0] != "a" {
		t.Fatalf("configured workflow paths = %v", got)
	}
}

// startCancelHelper spawns the cancelGraceful helper process in the given
// mode ("1" traps SIGTERM and exits 0, "ignore" ignores SIGTERM) and blocks
// until the helper reports over a pipe that its signal disposition is
// installed. The readiness handshake removes any timing assumption: without
// it, a slow helper start (e.g. under -race) lets SIGTERM arrive before the
// handler is installed and kills the helper with the default disposition.
func startCancelHelper(t *testing.T, mode string) *exec.Cmd {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("signal semantics differ on windows")
	}
	readyR, readyW, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=TestCancelGracefulHelperProcess")
	cmd.Env = append(os.Environ(), "GO_WANT_CANCEL_HELPER="+mode)
	cmd.ExtraFiles = []*os.File{readyW} // becomes fd 3 in the child
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	_ = readyW.Close()
	ready := make(chan struct{})
	go func() {
		_, _ = io.ReadFull(readyR, make([]byte, 1))
		close(ready)
	}()
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("helper did not report readiness within 10s")
	}
	_ = readyR.Close()
	return cmd
}

// TestCancelGracefulSIGTERMFirst verifies that cancelGraceful sends SIGTERM
// before SIGKILL: a helper process that traps SIGTERM and exits 0 must exit
// cleanly (no SIGKILL escalation).
func TestCancelGracefulSIGTERMFirst(t *testing.T) {
	// Helper process: trap SIGTERM, exit 0. If SIGKILL arrived first the
	// exit code would be 137 (128+9); a clean SIGTERM trap exits 0.
	cmd := startCancelHelper(t, "1")
	cancel := cancelGraceful(cmd, 2*time.Second)
	if err := cancel(); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper exited with error (SIGKILL escalated?): %v", err)
	}
}

// TestCancelGracefulEscalates verifies that a process ignoring SIGTERM is
// SIGKILLed after the grace period.
func TestCancelGracefulEscalates(t *testing.T) {
	cmd := startCancelHelper(t, "ignore")
	cancel := cancelGraceful(cmd, 500*time.Millisecond)
	if err := cancel(); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	err := cmd.Wait()
	if err == nil {
		t.Fatal("expected SIGKILL escalation, helper exited cleanly")
	}
	if exitErr, ok := err.(*exec.ExitError); ok {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signal() != syscall.SIGKILL {
			t.Fatalf("expected SIGKILL, got signal %v", status.Signal())
		}
	}
}

// TestCancelGracefulDoubleCancel verifies that calling cancel twice is safe.
func TestCancelGracefulDoubleCancel(t *testing.T) {
	cmd := startCancelHelper(t, "1")
	cancel := cancelGraceful(cmd, 2*time.Second)
	_ = cancel()
	// Second call must not panic or error.
	if err := cancel(); err != nil {
		t.Fatalf("second cancel: %v", err)
	}
	_ = cmd.Wait()
}

// TestCancelGracefulNilProcess verifies that cancelling a cmd that was never
// started (nil Process) is a no-op.
func TestCancelGracefulNilProcess(t *testing.T) {
	cmd := exec.Command("true")
	cancel := cancelGraceful(cmd, time.Second)
	if err := cancel(); err != nil {
		t.Fatalf("nil-process cancel: %v", err)
	}
}

// TestCancelGracefulHelperProcess is the helper process entry point. It is
// never run directly; the cancel tests above spawn it via -test.run.
func TestCancelGracefulHelperProcess(_ *testing.T) {
	mode := os.Getenv("GO_WANT_CANCEL_HELPER")
	if mode == "" {
		return
	}
	if mode == "ignore" {
		signal.Ignore(syscall.SIGTERM)
	} else {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGTERM)
		go func() {
			<-ch
			os.Exit(0)
		}()
	}
	// Tell the parent (fd 3) that the signal disposition is installed, so
	// it can cancel without racing the handler setup.
	if f := os.NewFile(3, "ready"); f != nil {
		_, _ = f.WriteString("R")
		_ = f.Close()
	}
	// Sleep long enough for the parent to cancel us.
	time.Sleep(30 * time.Second)
	os.Exit(0)
}
