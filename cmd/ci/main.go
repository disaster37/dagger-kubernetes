package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/urfave/cli/v2"

	"github.com/disaster/dagger-kubernetes/config"
	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/observ"
	"github.com/disaster/dagger-kubernetes/internal/repository"
	"github.com/disaster/dagger-kubernetes/internal/service"
)

var traceIDRe = regexp.MustCompile(`[a-f0-9]{32,}`)

// ciStepsHTTPTimeout bounds each supervisor poll so a stalled supervisor cannot
// hang the step-stream goroutine. 10s is well above normal supervisor latency
// yet caps the wrapper's worst-case post-dagger exit delay to ~2 polls.
const ciStepsHTTPTimeout = 10 * time.Second

// ciLogQueryLimit is the per-poll log query limit for the CI step stream.
const ciLogQueryLimit = 1000

// traceDiscoveryInterval is the poll cadence for discovering the trace ID from
// the supervisor after the dagger command starts. The engine provision happens
// early (during the "connect" step), so a 1s interval catches the trace quickly.
const traceDiscoveryInterval = 1 * time.Second

// cliHTTPClient is used for the provisioning/download requests so a stalled
// supervisor cannot hang a CI job indefinitely (http.DefaultClient has no
// timeout). 5m mirrors the supervisor's cli.download_timeout default.
var cliHTTPClient = &http.Client{Timeout: 5 * time.Minute}

// minStepsPollInterval is the floor for the step-stream poll cadence (flag or
// config): below it the poller would effectively hot-loop the supervisor's
// REST API (CWE-400). The first poll always fires immediately regardless.
const minStepsPollInterval = 100 * time.Millisecond

func main() {
	app := &cli.App{
		Name:   "dagger-kubernetes-ci",
		Usage:  "Dagger Kubernetes CI helper — runs a Dagger command against the Supervisor and prints the pipeline-view link",
		Flags:  ciFlags(),
		Action: run,
		Commands: []*cli.Command{
			{
				Name:   "check-runner",
				Usage:  "run Cloud Checks for a commit (used by leader-created Jobs)",
				Flags:  checkRunnerFlags(),
				Action: runCheckRunner,
			},
			{
				Name:   "workflow-runner",
				Usage:  "run one Dagger-native workflow job (used by leader-created Jobs)",
				Flags:  workflowRunnerFlags(),
				Action: runWorkflowRunner,
			},
		},
	}
	if err := app.Run(os.Args); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

// ciFlags returns the wrapper's CLI flags. Extracted so tests can build a
// cli.Context that behaves exactly like the real app's (including env-var
// sourcing and flag defaults).
func ciFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{Name: "server", Usage: "Dagger Kubernetes server URL (required unless server.public_url is set in --config)"},
		// The token may also be supplied via the DAGGER_KUBERNETES_TOKEN
		// environment variable: passing secrets through argv exposes them in
		// the process list (ps / /proc/<pid>/cmdline) to every local user on
		// shared CI agents (CWE-214/CWE-532), so env is the preferred source.
		&cli.StringFlag{Name: "token", EnvVars: []string{"DAGGER_KUBERNETES_TOKEN"}, Usage: "Dagger Cloud token (required; prefer the DAGGER_KUBERNETES_TOKEN env var to keep it out of process argv)"},
		&cli.StringFlag{Name: "org", EnvVars: []string{"DAGGER_ORG", "DAGGER_KUBERNETES_ORG"}, Usage: "organization slug or ID (sent as X-Dagger-Org; required when the token belongs to multiple organizations)"},
		&cli.StringFlag{Name: "ui-url", Usage: "UI base URL for pipeline-view links (overrides server.public_url; links use /pipelines/<traceID>)"},
		&cli.StringFlag{Name: "config", Value: "config.app.yaml", Usage: "path to config file (provides server.public_url fallback)"},
		&cli.StringFlag{Name: "version", Usage: "Dagger engine version"},
		&cli.StringFlag{Name: "runner-host", EnvVars: []string{runnerHostEnvName}, Value: defaultRunnerHost, Usage: "Dagger engine driver for the wrapped CLI; an explicit --engine argument always wins (empty = do not export)"},
		&cli.StringFlag{Name: "ci", Usage: "CI mode: gha, jenkins, drone"},
		&cli.BoolFlag{Name: "silent", EnvVars: []string{"DAGGER_SILENT"}, Usage: "run Dagger with --silent (suppresses progress and per-session frontend telemetry)"},
		&cli.BoolFlag{Name: "cli", Usage: "Provision the Dagger CLI binary on the fly from the supervisor"},
		&cli.StringFlag{Name: "cli-version", Usage: "Dagger CLI version to provision (empty = latest allowed)"},
		&cli.StringFlag{Name: "cli-os", Value: "linux", Usage: "CLI target OS (linux, darwin)"},
		&cli.StringFlag{Name: "cli-arch", Value: "amd64", Usage: "CLI target architecture (amd64, arm64, armv7)"},
		&cli.BoolFlag{Name: "steps", Usage: "stream nested Dagger steps on stdout (format controlled by --steps-format)"},
		&cli.StringFlag{Name: "steps-format", Value: "ndjson", Usage: "output format for --steps: ndjson (default) or plain"},
		&cli.DurationFlag{Name: "steps-poll-interval", Usage: "poll cadence for the CI step stream (default from ci.jenkins.steps_poll_interval)"},
		&cli.IntFlag{Name: "steps-max-depth", Usage: "maximum nested step depth surfaced (0 = unlimited; default from ci.jenkins.steps_max_depth)"},
		&cli.DurationFlag{Name: "timeout", Value: 0, Usage: "maximum time the dagger command is allowed to run (0 = no timeout)"},
		&cli.StringFlag{Name: "trace-id-file", EnvVars: []string{"DAGGER_KUBERNETES_TRACE_ID_FILE"}, Usage: "write the discovered trace ID to this file as soon as it is known (empty = disabled)"},
	}
}

func run(c *cli.Context) error {
	// SIGINT/SIGTERM cancel the root context: the in-flight dagger command
	// (exec.CommandContext) and every derived poller stop promptly.
	rootCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	cfg, err := config.LoadForCIWrapper(c.String("config"))
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	logger := observ.NewLogger(cfg.LogLevel, cfg.LogFormat)

	// Only trust config values when an actual regular config file was
	// present; config.LoadForCIWrapper otherwise returns compiled-in
	// defaults (e.g. the example public_url) that must not silently become
	// the wrapper's target. Non-regular paths — /dev/null (the Jenkins
	// shared library's --config value), directories, device nodes — count
	// as "no config file" (see fileExists).
	hasConfigFile := fileExists(c.String("config"))
	var configPublicURL string
	if hasConfigFile {
		configPublicURL = cfg.Server.PublicURL
	}

	serverURL := c.String("server")
	if serverURL == "" {
		serverURL = configPublicURL
	}
	token := c.String("token")

	if serverURL == "" || token == "" {
		return fmt.Errorf("--server and --token required")
	}

	uiURL := resolveUIBase(c.String("ui-url"), c.String("server"), configPublicURL)

	version := c.String("version")
	ciMode := c.String("ci")
	traceIDFile := c.String("trace-id-file")

	steps, pollInterval, maxDepth := resolveSteps(c, cfg)

	cmdArgs := c.Args().Slice()
	// The shell-script form `dagger call ...` leaves "dagger" as the first
	// positional arg after wrapper flags. Strip it so we don't end up executing
	// `dagger dagger call ...`.
	if len(cmdArgs) > 0 && cmdArgs[0] == "dagger" {
		cmdArgs = cmdArgs[1:]
	}
	if len(cmdArgs) == 0 {
		return fmt.Errorf("no dagger command specified")
	}

	silent := c.Bool("silent")
	cmdArgs = withSilentFlag(cmdArgs, silent)
	if gerr := guardInteractive(cmdArgs, steps); gerr != nil {
		return gerr
	}

	runnerHost := resolveRunnerHost(c.String("runner-host"), cmdArgs)
	org := c.String("org")
	env := daggerEnv(os.Environ(), &daggerEnvOpts{
		Server:        serverURL,
		Token:         token,
		RunnerHost:    runnerHost,
		EngineVersion: version,
		Org:           org,
	})
	if silent {
		// Nested SDK sessions in the same process tree inherit silent mode.
		env = upsertEnv(env, "DAGGER_SILENT", "1")
	}

	// Resolve the CLI the wrapper will actually exec (PATH lookup happens in
	// the parent process, so a provisioned PATH entry does not change it).
	// The x-release guard must inspect that exact binary: before 0.21.8 the
	// re-exec drops the runner host and would dial a local engine.
	daggerBin := "dagger"
	if p, lerr := exec.LookPath("dagger"); lerr == nil {
		daggerBin = p
	}
	if gerr := checkXReleaseRunnerHost(rootCtx, logger, daggerBin, cmdArgs, env, runnerHost); gerr != nil {
		return gerr
	}
	timeout := c.Duration("timeout")
	if timeout < 0 {
		return fmt.Errorf("--timeout must be >= 0")
	}
	var cmdCtx = rootCtx
	var cmdCancel context.CancelFunc = func() {}
	if timeout > 0 {
		cmdCtx, cmdCancel = context.WithTimeout(rootCtx, timeout)
	}
	defer cmdCancel()
	//nolint:gosec // intentional: shell out to dagger CLI with user-supplied args
	cmd := exec.CommandContext(cmdCtx, "dagger", cmdArgs...)
	cmd.Cancel = cancelGraceful(cmd, cancelGracefulGrace)
	cmd.WaitDelay = cancelGracefulGrace + 5*time.Second
	cmd.Stdin = os.Stdin
	// In --steps mode stdout is reserved for the NDJSON event protocol, so the
	// dagger command's own stdout is redirected to stderr (alongside its
	// stderr) to keep the protocol channel clean.
	if steps {
		cmd.Stdout = os.Stderr
	} else {
		cmd.Stdout = os.Stdout
	}

	cmd.Env = env
	if c.Bool("cli") {
		binDir, cleanup, err := provisionCLI(rootCtx, serverURL, token, c.String("cli-version"), c.String("cli-os"), c.String("cli-arch"))
		if err != nil {
			return fmt.Errorf("provision dagger cli: %w", err)
		}
		defer cleanup()
		cmd.Env = upsertEnv(cmd.Env, "PATH", fmt.Sprintf("%s%c%s", binDir, os.PathListSeparator, os.Getenv("PATH")))
	}

	var logBuf strings.Builder

	// The trace ID is discovered by polling the supervisor's trace list — the
	// dagger CLI never outputs its trace ID to stderr, and scanning for
	// arbitrary hex strings captures Docker digests and other OCI hashes.
	// Trace discovery always runs so the pipeline-view link carries the
	// correct trace ID; the step-event builder and NDJSON sink are only
	// created when --steps is enabled.
	var (
		stepsWG      sync.WaitGroup
		stepsCancel  context.CancelFunc
		stepsSrc     domain.TraceSnapshotSource
		stepsBuilder *service.StepEventBuilder
		stepsSink    domain.CIEventSink
		discoveredMu sync.Mutex
		discoveredID string
	)

	cmd.Stderr = io.MultiWriter(os.Stderr, &logBuf)

	timeoutDisplay := "none"
	if timeout > 0 {
		timeoutDisplay = timeout.String()
	}
	fmt.Fprintf(os.Stderr, "[dagger-kubernetes-ci] server=%s token=%t steps=%t version=%s timeout=%s\n",
		serverURL, token != "", steps, version, timeoutDisplay)

	ctx, cancel := context.WithCancel(rootCtx)
	stepsCancel = cancel
	stepsSrc = repository.NewSupervisorTraceClient(serverURL, token, ciStepsHTTPTimeout).WithOrg(org)

	if steps {
		stepsBuilder = service.NewStepEventBuilder(maxDepth)
		stepsSink = newCIEventSink(os.Stdout, c.String("steps-format"))

		// A panic anywhere below must not strand the consumer without a
		// terminal event: the Jenkins shared library polls the NDJSON stream
		// until pipeline_done, so finalize on the way out (idempotent — the
		// normal flush at the end of run() may already have emitted it) and
		// re-panic.
		defer func() {
			if r := recover(); r != nil {
				// Stop the poller first so the final flush cannot race a
				// concurrent Advance/Emit from the stream goroutine.
				if stepsCancel != nil {
					stepsCancel()
				}
				stepsWG.Wait()
				status := "failed"
				msg := fmt.Sprintf("wrapper panic: %v", r)
				for _, e := range stepsBuilder.Finalize(status, msg) {
					_ = stepsSink.Emit(&e)
				}
				_ = stepsSink.Flush()
				panic(r)
			}
		}()
	}

	stepsWG.Add(1)
	go func() {
		defer stepsWG.Done()
		ticker := time.NewTicker(traceDiscoveryInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				traces, err := stepsSrc.ListTraces(ctx, 1)
				if err != nil {
					logger.WithError(err).Debug("trace discovery poll failed")
					continue
				}
				if len(traces) > 0 && traces[0].TraceID != "" {
					id := traces[0].TraceID
					discoveredMu.Lock()
					discoveredID = id
					discoveredMu.Unlock()
					fmt.Fprintf(os.Stderr, "[dagger-kubernetes-ci] discovered trace %s from supervisor\n", id)
					// Live pipeline-view URL: emitted the moment the trace is
					// known (~1s after dagger starts) so the user can open the
					// pipeline view without waiting for the run to finish.
					// Non-fatal on error.
					if liveURL, uerr := domain.PipelineViewURL(uiURL, id); uerr != nil {
						logger.WithError(uerr).WithField("trace_id", id).Debug("live pipeline view url failed")
					} else {
						fmt.Fprintf(os.Stderr, "[dagger-kubernetes-ci] Pipeline View (live): %s\n", liveURL)
					}
					if werr := writeTraceIDFile(traceIDFile, id); werr != nil {
						logger.WithError(werr).WithField("trace_id", id).Debug("write trace-id file failed")
					}
					if steps {
						streamSteps(ctx, stepsSrc, stepsBuilder, stepsSink, id, pollInterval, logger)
					}
					return
				}
			}
		}
	}()

	err = cmd.Run()

	if stepsCancel != nil {
		stepsCancel()
	}
	stepsWG.Wait()

	// Final flush: capture terminal state + pipeline_done once the dagger
	// command has exited and the poller has stopped. Errors here are non-fatal.
	if stepsBuilder != nil {
		discoveredMu.Lock()
		id := discoveredID
		discoveredMu.Unlock()
		if id != "" {
			// No request context applies here (the discovery ctx is already
			// cancelled); bounded by the client's HTTP timeout.
			if perr := pollTraceOnce(context.Background(), stepsSrc, stepsBuilder, stepsSink, id, stepsBuilder.LogMark()); perr != nil {
				logger.WithError(perr).WithField("trace_id", id).Debug("final ci step flush failed")
			}
		}

		// Finalize guarantees a terminal event (closing any still-running nodes
		// and emitting exactly-one pipeline_done) even when no trace id was ever
		// captured, the root never resolved, or the final poll failed. It uses
		// the dagger exit status, which is authoritative for the build result.
		status := "success"
		var errMsg string
		if err != nil {
			status = "failed"
			errMsg = err.Error()
		}
		fmt.Fprintf(os.Stderr, "[dagger-kubernetes-ci] finalizing: status=%s err=%v\n", status, err)
		for _, e := range stepsBuilder.Finalize(status, errMsg) {
			if eerr := stepsSink.Emit(&e); eerr != nil {
				logger.WithError(eerr).Debug("final ci step event emit failed")
			}
		}
		if ferr := stepsSink.Flush(); ferr != nil {
			logger.WithError(ferr).Debug("final ci step sink flush failed")
		}
	}

	// Prefer the supervisor-discovered trace ID for the pipeline-view URL.
	// The discovered ID is authoritative because it comes from the
	// supervisor's trace-meta table (the source of truth). Fall back to the
	// regex extraction from stderr only when discovery failed (e.g. the
	// supervisor was unreachable).
	discoveredMu.Lock()
	traceID := discoveredID
	discoveredMu.Unlock()
	if traceID == "" {
		traceID = extractTraceID(logBuf.String())
	}

	if traceID != "" {
		// Idempotent final write: covers the regex-fallback path (discovery
		// never succeeded) and re-writes the same ID when discovery already did.
		if werr := writeTraceIDFile(traceIDFile, traceID); werr != nil {
			logger.WithError(werr).Debug("write trace-id file failed")
		}

		traceURL, err := domain.PipelineViewURL(uiURL, traceID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "\nPipeline View: <unavailable: %v>\n", err)
		} else {
			fmt.Fprintf(os.Stderr, "\nPipeline View: %s\n", traceURL)

			if !steps {
				switch ciMode {
				case "gha":
					emitGHAAnnotations(rootCtx, traceURL, traceID)
				case "jenkins":
					emitJenkinsStages(traceURL, traceID)
				case "drone":
					emitDroneAnnotations(traceURL)
				}
			}
		}
	}

	return err
}

// errInteractive is returned when an invocation needs a TTY but cannot get one.
var errInteractive = errors.New("dagger shell / check -i needs an interactive TTY; run it without --steps and from a terminal")

// stdinIsTerminal reports whether stdin is a terminal (a character device). It
// is a variable so tests can simulate both a TTY and a redirected stdin.
var stdinIsTerminal = func() bool {
	info, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

// guardInteractive rejects invocations that need a TTY but cannot get one: in
// --steps mode stdout is the NDJSON channel, and a TTY-less CI Job would hang
// until --timeout. Runners never pass -i, so Jobs are unaffected.
func guardInteractive(args []string, stepsMode bool) error {
	if !interactiveRequested(args) {
		return nil
	}
	if stepsMode || !stdinIsTerminal() {
		return errInteractive
	}
	return nil
}

// interactiveRequested reports whether args invoke `shell` or `check -i`.
func interactiveRequested(args []string) bool {
	subcommand := ""
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			subcommand = arg
			break
		}
	}
	if subcommand == "shell" {
		return true
	}
	if subcommand != "check" {
		return false
	}
	return hasFlag(args, "-i") || hasFlag(args, "--interactive")
}

// clampPollInterval enforces the minimum step-stream poll cadence so a
// misconfigured flag or config value (e.g. 1ns) cannot hot-loop the
// supervisor's REST API (CWE-400).
func clampPollInterval(d time.Duration) time.Duration {
	if d < minStepsPollInterval {
		return minStepsPollInterval
	}
	return d
}

// streamSteps runs the poller: it polls GetTrace + QueryTraceLogs at interval,
// feeding StepEventBuilder.Advance into sink until ctx is cancelled. Errors are
// logged (logrus) and retried; they never fail the CI build. Returns when ctx
// is done.
//
// NOTE: the supervisor's GET /api/v1/traces/:id/live SSE "re-fetch" ping is
// intentionally not subscribed to in v1 — the interval poll alone provides the
// snapshot cadence, and a long-lived SSE client would add failure modes with
// little gain at a ~2s poll. This is a documented simplification (ADR-024).
func streamSteps(ctx context.Context, src domain.TraceSnapshotSource,
	builder *service.StepEventBuilder, sink domain.CIEventSink,
	traceID string, interval time.Duration, logger *logrus.Logger) {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	interval = clampPollInterval(interval)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	poll := func() {
		if ctx.Err() != nil {
			return
		}
		if err := pollTraceOnce(ctx, src, builder, sink, traceID, builder.LogMark()); err != nil {
			logger.WithError(err).WithField("trace_id", traceID).Warn("ci step poll failed")
		}
	}

	poll()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			poll()
		}
	}
}

// pollTraceOnce performs a single snapshot poll and emits any new events.
// Extracted for unit testing and the final-flush path.
func pollTraceOnce(ctx context.Context, src domain.TraceSnapshotSource, builder *service.StepEventBuilder,
	sink domain.CIEventSink, traceID string, logFrom time.Time) error {
	trace, err := src.GetTrace(ctx, traceID)
	if err != nil {
		return fmt.Errorf("get trace: %w", err)
	}
	logs, err := src.QueryTraceLogs(ctx, traceID, logFrom, time.Now(), ciLogQueryLimit)
	if err != nil {
		return fmt.Errorf("query logs: %w", err)
	}
	events, err := builder.Advance(trace, logs)
	if err != nil {
		return fmt.Errorf("advance step snapshot: %w", err)
	}
	for _, e := range events {
		if err := sink.Emit(&e); err != nil {
			return fmt.Errorf("emit step event: %w", err)
		}
	}
	return nil
}

// resolveUIBase returns the effective pipeline-view base URL with the
// precedence: uiURLFlag > configPublicURL > serverURLFlag.
func resolveUIBase(uiURLFlag, serverURLFlag, configPublicURL string) string {
	if uiURLFlag != "" {
		return uiURLFlag
	}
	if configPublicURL != "" {
		return configPublicURL
	}
	return serverURLFlag
}

// fileExists reports whether path is an existing regular file (used to
// distinguish a real config file from config.LoadForCIWrapper's compiled-in
// defaults). Non-regular paths — /dev/null (the Jenkins shared library's
// --config value; os.Stat succeeds on the char device), directories and other
// device nodes — are treated as "no config file" so compiled-in defaults are
// never trusted as the wrapper's target.
func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

// resolveSteps resolves the nested-step streaming settings: --steps is a plain
// bool flag (default false); the poll interval and depth clamp fall back to the
// ci.jenkins.* config values when not set explicitly.
func resolveSteps(c *cli.Context, cfg *domain.Config) (steps bool, pollInterval time.Duration, maxDepth int) {
	steps = c.Bool("steps")
	pollInterval = c.Duration("steps-poll-interval")
	if !c.IsSet("steps-poll-interval") {
		pollInterval = cfg.CI.Jenkins.StepsPollInterval
	}
	maxDepth = c.Int("steps-max-depth")
	if !c.IsSet("steps-max-depth") {
		maxDepth = cfg.CI.Jenkins.StepsMaxDepth
	}
	return steps, pollInterval, maxDepth
}

func extractTraceID(output string) string {
	return traceIDRe.FindString(output)
}

// writeTraceIDFile writes the discovered trace ID to path (plain hex, no
// trailing newline, 0600). Non-fatal by contract: CI integrations treat an
// absent/empty file as "no trace ID" and fall back to /traces/latest.
func writeTraceIDFile(path, id string) error {
	if path == "" || id == "" {
		return nil
	}
	return os.WriteFile(path, []byte(id), 0o600)
}

// newCIEventSink creates the output sink for --steps mode. ndjson (default)
// emits one JSON object per line; plain emits human-readable lines suitable
// for streaming in Jenkins console output without requiring external tools.
func newCIEventSink(w io.Writer, format string) domain.CIEventSink {
	if format == "plain" {
		return service.NewPlaintextEventSink(w)
	}
	return service.NewNDJSONEventSink(w)
}

func emitGHAAnnotations(ctx context.Context, traceURL, traceID string) {
	fmt.Printf("::notice title=Dagger Pipeline::Pipeline View: %s\n", traceURL)

	summaryFile := os.Getenv("GITHUB_STEP_SUMMARY")
	if summaryFile != "" {
		//nolint:gosec // trusted env var set by GitHub Actions
		f, err := os.OpenFile(summaryFile, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
		if err == nil {
			defer func() { _ = f.Close() }()
			_, _ = fmt.Fprintf(f, "## Dagger Pipeline\n\n")
			_, _ = fmt.Fprintf(f, "[Live Pipeline View](%s)\n\n", traceURL)
			_, _ = fmt.Fprintf(f, "| Trace ID | Status |\n|---|---|\n")
			_, _ = fmt.Fprintf(f, "| `%s` | View |\n", traceID)
		}
	}

	if os.Getenv("GITHUB_REPOSITORY") != "" {
		pollSummary(ctx, traceURL)
	}
}

func emitJenkinsStages(traceURL, traceID string) {
	fmt.Printf("[dagger-kubernetes] Pipeline View: %s\n", traceURL)
	stageName := fmt.Sprintf("dagger: %s", traceID[:12])
	fmt.Printf("stage('%s') { sh 'true' }\n", stageName)
}

func emitDroneAnnotations(traceURL string) {
	fmt.Printf("[dagger-kubernetes] Pipeline View: %s\n", traceURL)
}

// pollSummary polls the supervisor until the trace reaches a terminal status
// (so the GHA job summary carries the final state). Bounded by ctx (SEC-010):
// wrapper shutdown cancels the root context and the poll returns immediately
// instead of sleeping out the remaining iterations.
func pollSummary(ctx context.Context, traceURL string) {
	client := &http.Client{Timeout: 10 * time.Second}
	for i := 0; i < 30; i++ {
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
		if traceFinished(client, traceURL) {
			return
		}
	}
}

// traceFinished reports whether the trace at traceURL has reached a terminal
// status.
func traceFinished(client *http.Client, traceURL string) bool {
	resp, err := client.Get(traceURL)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()

	var data map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return false
	}

	status, _ := data["status"].(string)
	return status == "success" || status == "failed" || status == "canceled"
}

// cliLatestResponse is the subset of the supervisor /cli/versions/latest
// payload the wrapper consumes.
type cliLatestResponse struct {
	Version string `json:"version"`
	URL     string `json:"url"`
}

// provisionCLI resolves (or pins) the Dagger CLI version, downloads the
// verified tarball from the supervisor, extracts `dagger`, and returns the
// directory to prepend to PATH plus a cleanup func.
func provisionCLI(ctx context.Context, serverURL, token, version, osName, arch string) (binDir string, cleanup func(), err error) {
	downloadURL := ""
	if version == "" {
		latestURL := fmt.Sprintf("%s/api/v1/cli/versions/latest?os=%s&arch=%s", serverURL, osName, arch)
		var latest cliLatestResponse
		if err := getJSON(ctx, latestURL, token, &latest); err != nil {
			return "", nil, fmt.Errorf("resolve latest cli version: %w", err)
		}
		if latest.Version == "" {
			return "", nil, fmt.Errorf("resolve latest cli version: empty version")
		}
		// Build the download URL from the server URL (not latest.URL) so the
		// runner dials the supervisor it already reaches, avoiding a hairpin
		// NAT round-trip through the public ingress.
		downloadURL = fmt.Sprintf("%s/api/v1/cli/%s?os=%s&arch=%s", serverURL, latest.Version, osName, arch)
	} else {
		downloadURL = fmt.Sprintf("%s/api/v1/cli/%s?os=%s&arch=%s", serverURL, version, osName, arch)
	}

	resp, err := doAuthenticatedGet(ctx, downloadURL, token)
	if err != nil {
		return "", nil, fmt.Errorf("download cli: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	binDir, err = os.MkdirTemp("", "dagger-cli-*")
	if err != nil {
		return "", nil, fmt.Errorf("create cli bin dir: %w", err)
	}
	cleanup = func() { _ = os.RemoveAll(binDir) }

	if err := extractDagger(resp.Body, binDir); err != nil {
		cleanup()
		return "", nil, err
	}
	return binDir, cleanup, nil
}

// doAuthenticatedGet performs an authenticated GET and returns the response
// body on 200, or an error on any failure (network, non-200 status).
func doAuthenticatedGet(ctx context.Context, url, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", token))
	resp, err := cliHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("server returned %d", resp.StatusCode)
	}
	return resp, nil
}

// getJSON performs an authenticated GET and decodes the JSON response into out.
func getJSON(ctx context.Context, url, token string, out any) error {
	resp, err := doAuthenticatedGet(ctx, url, token)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	return nil
}

// maxDaggerBinaryBytes caps the decompressed size of the extracted `dagger`
// binary. The real binary is ~100 MB; 1 GiB is far above any legitimate build
// but prevents a decompression bomb from filling the runner's disk if the
// tarball is malicious (CWE-409). A var (not const) so tests can lower it.
var maxDaggerBinaryBytes int64 = 1 << 30

// extractDagger extracts the `dagger` executable from a gzip'd tar stream into
// binDir and makes it executable.
func extractDagger(r io.Reader, binDir string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("gunzip cli tarball: %w", err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read cli tarball: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg || filepath.Base(hdr.Name) != "dagger" {
			continue
		}

		dst := filepath.Join(binDir, "dagger")
		// #nosec G304 G302 -- dst is a fixed "dagger" basename under the caller-owned binDir; 0750 limits execution to the wrapper's own user+group (CWE-732).
		f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o750)
		if err != nil {
			return fmt.Errorf("create dagger binary: %w", err)
		}
		n, err := io.Copy(f, io.LimitReader(tr, maxDaggerBinaryBytes+1))
		if err != nil {
			_ = f.Close()
			_ = os.Remove(dst)
			return fmt.Errorf("extract dagger: %w", err)
		}
		if n > maxDaggerBinaryBytes {
			_ = f.Close()
			_ = os.Remove(dst)
			return fmt.Errorf("dagger binary exceeds %d bytes", maxDaggerBinaryBytes)
		}
		if err := f.Close(); err != nil {
			return fmt.Errorf("close dagger binary: %w", err)
		}
		return nil
	}
	return fmt.Errorf("dagger binary not found in tarball")
}
