package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// CheckDescriptorInput is one discovered check plus its typed-artifact columns.
type CheckDescriptorInput struct {
	Name    string            `json:"name"`
	Filters map[string]string `json:"filters,omitempty"`
}

// LoadReportInput is the check-runner load-phase report.
type LoadReportInput struct {
	Checks           []string               `json:"checks"`
	CheckDescriptors []CheckDescriptorInput `json:"check_descriptors,omitempty"`
	WorkflowFiles    map[string]string      `json:"workflow_files,omitempty"`
	ContextFiles     map[string][]byte      `json:"context_files,omitempty"`
}

// CompleteReportInput is the check-runner completion report.
type CompleteReportInput struct {
	Checks []domain.CheckItem `json:"checks"`
	Error  string             `json:"error,omitempty"`
}

// ChecksService verifies forge webhooks and dispatches Cloud Checks runs.
type ChecksService struct {
	sources       domain.ForgeSourceRepository
	secrets       *SecretService
	projects      *ProjectService
	orgs          *OrgService
	runner        domain.CheckJobRunner
	checkRuns     domain.CheckRunRepository
	traceMeta     domain.TraceMetaRepository
	repoSettings  domain.RepoSettingRepository
	workflows     *WorkflowService
	workflowDefs  domain.WorkflowRepository
	githubAPI     domain.GitHubActionsAPI
	users         domain.UserRepository
	providers     map[domain.ForgeKind]domain.ForgeProvider
	publicURL     string
	webhookSecret string
	approvalTag   string
	rateLimiter   atomic.Pointer[WebhookRateLimiter]
	enabled       atomic.Bool
	silent        atomic.Bool
	affectedOnly  atomic.Bool
	logger        *logrus.Logger
	// deliveries is the replicated delivery-dedup gate (SEC-007). nil disables
	// delivery de-duplication; the record guard keeps dispatch idempotent.
	deliveries domain.WebhookDeliveryRepository
	// webhookDedupProcessingTimeout overrides the stale-processing window.
	webhookDedupProcessingTimeout time.Duration
	// webhookDedupRetention bounds how long terminal delivery records are kept.
	webhookDedupRetention time.Duration
	// scoped mints and revokes per-run credentials (SEC-001/SEC-003). nil
	// disables dispatch, which never mints a long-lived credential instead.
	scoped domain.ScopedCredentialRepository
	// runCredentialTTL bounds a minted per-run credential.
	runCredentialTTL time.Duration

	// pendingApprovals holds out-of-order issue_comment approvals keyed by
	// (orgID, repo, prNumber, sha) until the matching pull_request event
	// arrives (issue #91, D6). Leader-local, bounded, TTL-evicted.
	pendingApprovalsMu sync.Mutex
	pendingApprovals   map[string]*pendingApproval
}

// pendingApproval is one out-of-order approval-tag record.
type pendingApproval struct {
	includeSecrets bool
	author         string
	association    string
	permission     string
	createdAt      time.Time
}

const (
	pendingApprovalTTL     = time.Hour
	pendingApprovalMaxSize = 1024
)

// checksEquivalentCallRe matches a workflow job call that embeds the repo's
// checks (issue #91, D2): "checks", "check", "test", or a prefixed form like
// "checks:lint", "test:unit", "check/lint".
var checksEquivalentCallRe = regexp.MustCompile(`(?i)^(checks?|test)([.:/_-]|$)`)

// WebhookResult is the outcome of one forge delivery. Ignored deliveries carry
// a reason and no event; accepted deliveries carry the parsed event.
type WebhookResult struct {
	Event    *domain.WebhookEvent
	Ignored  bool
	Reason   string
	RawEvent string
}

// NewChecksService returns a ChecksService. webhookSecret is the fallback HMAC
// secret used to verify deliveries for sources that have none.
func NewChecksService(sources domain.ForgeSourceRepository, secrets *SecretService, projects *ProjectService, orgs *OrgService, runner domain.CheckJobRunner, checkRuns domain.CheckRunRepository, workflows *WorkflowService, providers []domain.ForgeProvider, publicURL, webhookSecret string, logger *logrus.Logger) *ChecksService {
	m := make(map[domain.ForgeKind]domain.ForgeProvider, len(providers))
	for _, p := range providers {
		m[p.Kind()] = p
	}
	svc := &ChecksService{
		sources: sources, secrets: secrets, projects: projects, orgs: orgs, runner: runner,
		checkRuns: checkRuns, workflows: workflows, providers: m, publicURL: publicURL,
		webhookSecret: webhookSecret, logger: logger,
		approvalTag:      "/dagger-approve",
		pendingApprovals: make(map[string]*pendingApproval),
	}
	svc.enabled.Store(true)
	return svc
}

// WithEnabled gates check-run creation and dispatch. Reads always work.
func (s *ChecksService) WithEnabled(enabled bool) *ChecksService {
	s.enabled.Store(enabled)
	return s
}

// WithSilent records whether check-runner Jobs run with --silent (checks.silent)
// so dispatch logs state the effective mode.
func (s *ChecksService) WithSilent(silent bool) *ChecksService {
	s.silent.Store(silent)
	return s
}

// WithAffectedOnly records whether smart-checks affected-only dispatch is
// enabled (checks.affected_only). When true and a push webhook carried a
// before-SHA, dispatch appends the since=<before> filter so only affected
// checks run (dagger check --since, beta.33+).
func (s *ChecksService) WithAffectedOnly(affectedOnly bool) *ChecksService {
	s.affectedOnly.Store(affectedOnly)
	return s
}

// WithDeliveries wires the replicated webhook delivery-dedup store (SEC-007).
func (s *ChecksService) WithDeliveries(repo domain.WebhookDeliveryRepository) *ChecksService {
	s.deliveries = repo
	return s
}

// WithDedupWindow sets the delivery dedup processing timeout and retention.
// Non-positive values leave the built-in defaults in place.
func (s *ChecksService) WithDedupWindow(processingTimeout, retention time.Duration) *ChecksService {
	if processingTimeout > 0 {
		s.webhookDedupProcessingTimeout = processingTimeout
	}
	if retention > 0 {
		s.webhookDedupRetention = retention
	}
	return s
}

// WithScopedCredentials wires the per-run credential store used at dispatch.
// runTimeout bounds how long a minted credential stays valid.
func (s *ChecksService) WithScopedCredentials(repo domain.ScopedCredentialRepository, runTimeout time.Duration) *ChecksService {
	s.scoped = repo
	if runTimeout > 0 {
		s.runCredentialTTL = runTimeout + runCredentialTTLSlack
	}
	return s
}

// StartDeliverySweeper deletes terminal delivery records past the retention
// window on the leader so the dedup store stays bounded (SEC-007).
func (s *ChecksService) StartDeliverySweeper(ctx context.Context, isLeader func() bool) {
	if s.deliveries == nil {
		return
	}
	retention := s.webhookDedupRetention
	if retention <= 0 {
		retention = defaultWebhookDedupRetention
	}
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if isLeader != nil && !isLeader() {
				continue
			}
			removed, err := s.deliveries.DeleteExpired(ctx, time.Now().UTC(), retention)
			if err != nil {
				s.logger.WithError(err).Warn("webhook delivery retention sweep failed")
				continue
			}
			if removed > 0 {
				s.logger.WithField("removed", removed).Info("expired webhook deliveries purged")
			}
		}
	}
}

// WithRepoSettings enables the per-repo trigger gate.
func (s *ChecksService) WithRepoSettings(repoSettings domain.RepoSettingRepository) *ChecksService {
	s.repoSettings = repoSettings
	return s
}

// WithTraceMeta enables server-side check-trace correlation (OTLP ingest) and
// the completion backfill. Without it both paths are inert.
func (s *ChecksService) WithTraceMeta(tm domain.TraceMetaRepository) *ChecksService {
	s.traceMeta = tm
	return s
}

// WithRateLimiter sets the webhook rate limiter (issue #91, D10). The pointer
// is stored atomically so an in-flight webhook handler (and tests swapping the
// limiter between deliveries) never races with the setter.
func (s *ChecksService) WithRateLimiter(rl *WebhookRateLimiter) *ChecksService {
	s.rateLimiter.Store(rl)
	return s
}

// WithWorkflowDefs sets the workflow catalog repository for pre-dispatch
// workflow lookup (issue #91, D3).
func (s *ChecksService) WithWorkflowDefs(defs domain.WorkflowRepository) *ChecksService {
	s.workflowDefs = defs
	return s
}

// WithGitHubAPI sets the GitHub Actions API client for workflow content fetch
// and approval-tag permission checks (issue #91).
func (s *ChecksService) WithGitHubAPI(api domain.GitHubActionsAPI) *ChecksService {
	s.githubAPI = api
	return s
}

// WithUsers sets the user repository used to map a GitHub commenter to a
// local dagger user for the approval-tag include-secrets org-admin check
// (issue #91, D6). Without it, include-secrets approvals fail closed.
func (s *ChecksService) WithUsers(users domain.UserRepository) *ChecksService {
	s.users = users
	return s
}

// WithApprovalTag sets the PR approval tag (issue #91, D6).
func (s *ChecksService) WithApprovalTag(tag string) *ChecksService {
	if tag != "" {
		s.approvalTag = tag
	}
	return s
}

// Enabled reports whether Cloud Checks dispatch is enabled.
func (s *ChecksService) Enabled() bool { return s.enabled.Load() }

// HandleWebhook verifies and dispatches a forge webhook. HMAC failures return
// ErrForbidden and must never be recorded as token failures (shared NAT IPs).
// The ordering is fail-closed: load source, verify signature, honour the
// enabled gate, then classify before any project/record/dispatch/forge write.
//
//nolint:gocyclo // fail-closed webhook pipeline
func (s *ChecksService) HandleWebhook(ctx context.Context, provider domain.ForgeKind, sourceID string, headers map[string]string, body []byte) (*WebhookResult, error) {
	src, err := s.sources.Get(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	if src.Provider != provider {
		return nil, fmt.Errorf("%w: provider mismatch", domain.ErrValidation)
	}
	p, ok := s.providers[provider]
	if !ok {
		return nil, fmt.Errorf("%w: unsupported forge %q", domain.ErrValidation, provider)
	}
	secret, err := s.secrets.OpenRaw(domain.SecretScopeOrg, src.OrgID, src.WebhookSecretCiphertext)
	if err != nil {
		return nil, fmt.Errorf("open webhook secret: %w", err)
	}
	// A non-empty per-source secret always wins; then the org-global bridge
	// secret (ADR-062: bridge-mode sources store no per-source secret), then
	// the configured deployment fallback. All empty stays fail-closed.
	if secret == "" {
		secret, err = s.secrets.Reveal(ctx, domain.SecretScopeGitHubOrgWebhook, src.OrgID, domain.GitHubOrgWebhookSecretName)
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return nil, err
		}
	}
	if secret == "" {
		secret = s.webhookSecret
	}
	if !p.VerifyWebhook(src, secret, headers, body) {
		return nil, fmt.Errorf("%w: invalid webhook signature", domain.ErrForbidden)
	}
	rawEvent := forgeEventName(provider, headers)
	if !s.enabled.Load() {
		return &WebhookResult{Ignored: true, Reason: "checks_disabled", RawEvent: rawEvent}, nil
	}
	// Issue #91 D10: application-level rate limiting (after HMAC verify, before
	// any classification or dispatch work).
	if rl := s.rateLimiter.Load(); rl != nil && !rl.Allow(sourceID, src.OrgID) {
		return nil, domain.ErrRateLimited
	}
	disposition, err := domain.ClassifyAndParseForgeWebhook(provider, rawEvent, body)
	if err != nil {
		return nil, err
	}
	if !disposition.Accepted {
		// Purely informational: nothing is written for an unclassified or
		// unsupported delivery.
		return &WebhookResult{Ignored: true, Reason: disposition.Reason, RawEvent: disposition.RawEvent}, nil
	}
	ev := disposition.Event
	if ev.Repo == "" {
		ev.Repo = src.Repo
	}

	// SEC-007: the delivery gate runs BEFORE every side effect. It is keyed on
	// the provider delivery ID, so a replay of a terminal delivery is a no-op
	// and a replay of a transiently failed delivery is retried at most
	// maxWebhookDeliveryAttempts times.
	gate, err := s.admitDelivery(ctx, provider, src, headers)
	if err != nil {
		return nil, err
	}
	if gate.decision == admitDuplicate {
		s.logger.WithFields(logrus.Fields{
			"source_id":   src.ID,
			"delivery_id": gate.deliveryID,
			"state":       gate.state,
			"outcome":     gate.result,
		}).Info("duplicate webhook delivery ignored")
		return &WebhookResult{Ignored: true, Reason: "duplicate_delivery", RawEvent: rawEvent}, nil
	}

	var setting *domain.RepoSetting
	if s.repoSettings != nil {
		canonical := domain.CanonicalForgeRepo(provider, src.BaseURL, ev.Repo)
		setting, err = s.repoSettings.Get(ctx, src.OrgID, canonical)
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return nil, err
		}
		// issue_comment is not a dispatch event: the trigger flags do not gate
		// it, but the enrollment mode below does.
		if err == nil && ev.Event != "issue_comment" && !setting.AllowsWebhookEvent(ev) {
			s.finishDelivery(ctx, &gate, domain.WebhookStateIgnored, "trigger_disabled")
			return &WebhookResult{Ignored: true, Reason: "trigger_disabled", RawEvent: disposition.RawEvent}, nil
		}
		if errors.Is(err, domain.ErrNotFound) {
			setting = nil
		}
	}
	// Issue #91 D3: enrollment mode gate. Telemetry-mode repos never dispatch
	// anything locally — they only receive remote-CI telemetry. This also gates
	// issue_comment approvals: a stale waiting_approval record in a
	// telemetry-mode repo must not become dispatchable via a comment tag.
	mode := domain.EnrollmentModeChecks
	if setting != nil {
		mode = setting.Mode()
	}
	if mode == domain.EnrollmentModeTelemetry {
		s.finishDelivery(ctx, &gate, domain.WebhookStateIgnored, "telemetry_only")
		return &WebhookResult{Ignored: true, Reason: "telemetry_only", RawEvent: rawEvent}, nil
	}
	// Issue #91 D7: issue_comment events carry PR approval tags. They are
	// handled separately from the checks/workflows dispatch path.
	if ev.Event == "issue_comment" {
		res, ierr := s.handleIssueComment(ctx, src, ev, rawEvent)
		s.finishDeliveryOutcome(ctx, &gate, res, ierr)
		return res, ierr
	}
	proj, err := s.projects.GetOrCreateByName(ctx, src.OrgID, ev.Repo)
	if err != nil {
		s.finishDelivery(ctx, &gate, domain.WebhookStateFailed, "project:"+err.Error())
		return nil, err
	}
	// Issue #91 D3: workflow-first orchestration. In workflows mode, resolve
	// applicable workflows BEFORE creating a CheckRunRecord; a checks-inclusive
	// workflow suppresses the separate checks dispatch.
	if mode == domain.EnrollmentModeWorkflows && s.workflows != nil {
		workflows, werr := s.resolveWorkflowsForEvent(ctx, src, ev, proj)
		if werr != nil {
			// Fail closed in workflows mode: the user explicitly chose
			// workflow-driven CI; silently falling back to checks would run
			// the wrong thing.
			s.finishDelivery(ctx, &gate, domain.WebhookStateFailed, "resolve_workflows")
			return nil, fmt.Errorf("resolve workflows: %w", werr)
		}
		applicable := filterWorkflowsForEvent(workflows, ev)
		if len(applicable) > 0 && anyWorkflowHasChecks(applicable) {
			// Use case 2: run ONLY the workflows. No CheckRunRecord, no check Job.
			if ev.IsFork && !s.hasValidApproval(ctx, src, ev) {
				// An out-of-order approval tag (D6) may already be pending for
				// this exact SHA; apply it instead of holding the run.
				if pa := s.consumePendingApproval(src.OrgID, ev.Repo, ev.PRNumber, ev.SHA); pa != nil {
					s.logger.WithFields(logrus.Fields{
						"repo": ev.Repo, "pr": ev.PRNumber, "sha": ev.SHA,
						"commenter": pa.author, "association": pa.association,
						"permission": pa.permission, "result": "pending_approval_applied",
					}).Info("pr approval tag processed")
				} else {
					// Fork PRs still hold for approval. Create a minimal
					// CheckRunRecord in waiting_approval purely as the approval
					// vehicle (it carries WorkflowFiles for the eventual run).
					res, herr := s.holdForkForApproval(ctx, src, proj, ev, rawEvent)
					s.finishDeliveryOutcome(ctx, &gate, res, herr)
					return res, herr
				}
			}
			s.startApplicableWorkflows(ctx, src, proj, ev, workflows)
			s.finishDelivery(ctx, &gate, domain.WebhookStateDispatched, "workflows")
			return &WebhookResult{Event: ev, RawEvent: rawEvent}, nil
		}
		// Workflows exist but none is checks-inclusive: start them alongside
		// checks (complementary, not duplicative), then fall through to the
		// checks dispatch below.
		s.startApplicableWorkflows(ctx, src, proj, ev, workflows)
	}
	now := time.Now().UTC()
	record := &domain.CheckRunRecord{
		ID:            fmt.Sprintf("check-%s-%s", sourceID, ev.SHA),
		OrgID:         src.OrgID,
		ProjectID:     proj.ID,
		SourceID:      src.ID,
		Provider:      provider,
		Repo:          ev.Repo,
		Event:         ev.Event,
		SHA:           ev.SHA,
		BeforeSHA:     ev.BeforeSHA,
		Ref:           ev.Ref,
		DefaultBranch: ev.DefaultBranch,
		TargetBranch:  ev.TargetBranch,
		Tag:           ev.Tag,
		PRNumber:      ev.PRNumber,
		IsFork:        ev.IsFork,
		HeadCloneURL:  ev.HeadCloneURL,
		IsRelease:     ev.Event == "release",
		Status:        "running",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if ev.IsFork {
		record.Status = "waiting_approval"
		// Issue #91 D6: check for an out-of-order approval tag that arrived
		// before this pull_request event. It is bound to this exact SHA and PR.
		if pa := s.consumePendingApproval(src.OrgID, ev.Repo, ev.PRNumber, ev.SHA); pa != nil {
			record.Status = "running"
			record.ApprovedBy = "tag:" + pa.author
			record.ApprovalTagSHA = ev.SHA
			record.ApprovalTagBy = pa.author
			now := time.Now().UTC()
			record.ApprovedAt = &now
			record.ApprovalTagAt = &now
			record.IncludeSecrets = pa.includeSecrets
			s.logger.WithFields(logrus.Fields{
				"repo": ev.Repo, "pr": ev.PRNumber, "sha": ev.SHA,
				"commenter": pa.author, "association": pa.association,
				"permission": pa.permission, "result": "pending_approval_applied",
			}).Info("pr approval tag processed")
		}
	}
	// Record guard (SEC-007 step 4): only a FRESH delivery consults the guard.
	// An active or terminal record means this SHA is already handled: the
	// delivery is acknowledged and never re-dispatched. A retry (admitRetry)
	// skips the guard and is reset to running with a fresh credential.
	if s.checkRuns != nil && gate.decision == admitFresh {
		existing, gerr := s.checkRuns.Get(ctx, record.ID)
		switch {
		case gerr == nil && (existing.Status == "running" || checkRunTerminal(existing.Status)):
			s.finishDelivery(ctx, &gate, domain.WebhookStateIgnored, "already_"+existing.Status)
			return &WebhookResult{Event: ev, RawEvent: rawEvent}, nil
		case gerr != nil && !errors.Is(gerr, domain.ErrNotFound):
			s.finishDelivery(ctx, &gate, domain.WebhookStateFailed, "load_record")
			return nil, gerr
		}
	}
	// SEC-003 (decision 4): a retry resets the record to running with a fresh
	// credential — but a fork run never restarts on a delivery retry unless
	// the stored record carries approval-tag evidence bound to this exact SHA
	// and PR. Resetting an unapproved fork record would dispatch it
	// automatically, which the approval gate exists to prevent.
	if gate.decision == admitRetry && (!ev.IsFork || s.hasValidApproval(ctx, src, ev)) {
		record.Status = "running"
		record.Error = ""
		// The retry re-dispatches with a fresh credential, so the
		// superseded attempt's credential must die now — the locally-built
		// record carries no stored hash for the dispatchCheckJob guard, and
		// a superseded job pod must not keep own-run route access until its
		// TTL. (A waiting_approval fork record was never dispatched, so
		// this is a no-op there.)
		s.revokeRunCredential(ctx, record.ID)
	}
	if s.checkRuns != nil {
		if err := s.checkRuns.Upsert(ctx, record); err != nil {
			s.finishDelivery(ctx, &gate, domain.WebhookStateFailed, "persist_record")
			return nil, err
		}
	}
	s.reportToForge(ctx, src, &domain.CheckRun{
		Name: "dagger/checks", HeadSHA: ev.SHA, State: domain.CheckPending,
		Title: "Dagger checks queued", DetailsURL: fmt.Sprintf("%s/checks", s.publicURL),
	})
	// A fork PR holds here only while it is still waiting for approval: an
	// out-of-order approval tag (D6) may already have flipped the record to
	// running above, in which case the run dispatches now instead of being
	// stranded.
	if ev.IsFork && record.Status == "waiting_approval" {
		s.logger.WithFields(logrus.Fields{
			"source_id": src.ID,
			"sha":       ev.SHA,
			"pr":        ev.PRNumber,
		}).Info("fork PR check run held for approval")
		s.finishDelivery(ctx, &gate, domain.WebhookStateIgnored, "waiting_approval")
		return &WebhookResult{Event: ev, RawEvent: rawEvent}, nil
	}
	if err := s.dispatchCheckJob(ctx, src, record, false); err != nil {
		s.failDispatch(ctx, src, record, err)
		s.finishDelivery(ctx, &gate, domain.WebhookStateFailed, "dispatch:"+err.Error())
		return &WebhookResult{Event: ev, RawEvent: rawEvent}, err
	}
	s.finishDelivery(ctx, &gate, domain.WebhookStateDispatched, "checks")
	return &WebhookResult{Event: ev, RawEvent: rawEvent}, nil
}

// orgWebhookRepository is the minimal payload needed to resolve a bridge
// delivery to a per-repo source. It is decoded ONLY after the HMAC verifies.
type orgWebhookRepository struct {
	Repository *struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

// HandleOrgWebhook verifies an org-channel bridge delivery and dispatches it
// through the existing per-source path. The :org from the URL is authoritative:
// it selects the verification secret and the repo lookup namespace, and
// repository.full_name is trusted only after the org-global HMAC verifies and
// only to pick a source INSIDE that org. No store read or side effect happens
// before verification.
func (s *ChecksService) HandleOrgWebhook(ctx context.Context, provider domain.ForgeKind, orgID string, headers map[string]string, body []byte) (*WebhookResult, error) {
	p, ok := s.providers[provider]
	if !ok {
		return nil, fmt.Errorf("%w: unsupported forge %q", domain.ErrValidation, provider)
	}
	if s.secrets == nil {
		return nil, fmt.Errorf("%w: secret storage is not configured", domain.ErrValidation)
	}
	secret, err := s.secrets.Reveal(ctx, domain.SecretScopeGitHubOrgWebhook, orgID, domain.GitHubOrgWebhookSecretName)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			// An org with no bridge secret cannot be authenticated. Return 401
			// (not 404) so an unauthenticated caller cannot distinguish "org
			// exists with a secret" from "org has no secret" (or "org does not
			// exist"): a bad signature and a missing secret must be
			// indistinguishable. 404 is reserved for a *verified* delivery whose
			// repository is not claimed here. (CWE-204)
			return nil, fmt.Errorf("%w: invalid webhook signature", domain.ErrForbidden)
		}
		return nil, err
	}
	if secret == "" || !p.VerifyWebhook(nil, secret, headers, body) {
		return nil, fmt.Errorf("%w: invalid webhook signature", domain.ErrForbidden)
	}
	var payload orgWebhookRepository
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("%w: invalid webhook payload", domain.ErrValidation)
	}
	if payload.Repository == nil || strings.TrimSpace(payload.Repository.FullName) == "" {
		return nil, fmt.Errorf("%w: webhook payload has no repository.full_name", domain.ErrValidation)
	}
	sources, err := s.sources.ListByOrg(ctx, orgID)
	if err != nil {
		return nil, err
	}
	var match *domain.ForgeSource
	for _, src := range sources {
		if src.Provider != provider || !sameRepo(src.Repo, payload.Repository.FullName) {
			continue
		}
		if match != nil {
			// Never guess between two sources that claim the same owner/name.
			return nil, fmt.Errorf("%w: repository matches more than one source in this organization", domain.ErrNotFound)
		}
		match = src
	}
	if match == nil {
		return nil, fmt.Errorf("%w: repository is not claimed in this organization", domain.ErrNotFound)
	}
	return s.HandleWebhook(ctx, provider, match.ID, headers, body)
}

// failDispatch transitions a run to "failed" after a dispatch error so it is
// never stranded in "running", and reports the failure to the forge.
func (s *ChecksService) failDispatch(ctx context.Context, src *domain.ForgeSource, record *domain.CheckRunRecord, cause error) {
	record.Status = "failed"
	record.Error = cause.Error()
	record.UpdatedAt = time.Now().UTC()
	// Terminal: the callback-token hash dies with the run so no callback
	// auth path can revive the record (a rerun mints a fresh hash).
	record.RunTokenHash = ""
	if s.checkRuns != nil {
		if err := s.checkRuns.Upsert(ctx, record); err != nil {
			s.logger.WithError(err).Warn("persist failed dispatch state failed")
		}
	}
	s.revokeRunCredential(ctx, record.ID)
	s.reportToForge(ctx, src, &domain.CheckRun{
		Name: "dagger/checks", HeadSHA: record.SHA, State: domain.CheckFailure,
		Title: "Dagger checks failed to dispatch", DetailsURL: fmt.Sprintf("%s/checks", s.publicURL),
	})
}

// dispatchCheckJob resolves credentials/secrets and launches the check Job.
// explicit marks a user-initiated dispatch (approval release or REST/GraphQL
// rerun). Those calls intentionally replace the existing Job; only a webhook
// dispatch consults the job-exists guard, which exists to absorb a replay that
// crashed after runner.Run but before the delivery outcome was recorded.
func (s *ChecksService) dispatchCheckJob(ctx context.Context, src *domain.ForgeSource, record *domain.CheckRunRecord, explicit bool) error {
	if s.runner == nil {
		return nil
	}
	// Per-run credential (SEC-003): the job receives a short-lived bearer
	// scoped to this run instead of a long-lived org credential. The same
	// plaintext is the X-Dagger-Run-Token callback secret.
	//
	// A re-dispatch (delivery retry, rerun, approval release) supersedes the
	// previous attempt's credential: the record's RunTokenHash is about to be
	// replaced by the fresh mint, so the old bearer must die here too —
	// otherwise a superseded job pod would keep own-run route access
	// (artifacts, engines, telemetry, GraphQL gate) until its TTL. The guard
	// on the existing hash keeps a FRESH dispatch at exactly zero revocations
	// (a new record carries no hash), and terminal records have both their
	// hash cleared and their credential revoked already, so nothing is left
	// behind. (Approved model: fresh credential on every re-dispatch;
	// ApproveForkRun's explicit revoke stays as the pre-mint cleanup.)
	if record.RunTokenHash != "" {
		s.revokeRunCredential(ctx, record.ID)
	}
	cred := &domain.ScopedCredential{
		RunID:  record.ID,
		Kind:   RunKindCheck,
		OrgID:  record.OrgID,
		Repo:   record.Repo,
		IsFork: record.IsFork,
	}
	runToken, err := mintRunCredential(ctx, s.scoped, s.runCredentialTTL, cred)
	if err != nil {
		return err
	}
	token := runToken
	cloneToken, cloneURL, err := s.resolveCloneCoordinates(src, record)
	if err != nil {
		return err
	}
	secrets := map[string]string{}
	if !record.IsFork || record.IncludeSecrets {
		secrets, err = s.secrets.ResolveAllForCheck(ctx, src.OrgID, record.ProjectID)
		if err != nil {
			return fmt.Errorf("resolve check secrets: %w", err)
		}
	}
	if err := s.runner.CancelSuperseded(ctx, record.ProjectID, record.Ref); err != nil {
		s.logger.WithError(err).Warn("cancel superseded check runs failed")
	}
	record.RunTokenHash = cred.Hash
	if err := s.checkRuns.Upsert(ctx, record); err != nil {
		return fmt.Errorf("persist check run token: %w", err)
	}
	// Dispatch idempotency (SEC-007 step 6): the job name is deterministic
	// (check-<refHash(record.ID)>), so an existing Job means this run was
	// already dispatched — for example a replay that crashed after
	// runner.Run but before the outcome was recorded. Never start a second
	// Job for the same webhook dispatch. An explicit rerun/approval replaces
	// the Job on purpose and skips this guard.
	if state, jerr := s.runner.JobStatus(ctx, record.ID); !explicit && jerr == nil && state.Known() {
		s.logger.WithFields(logrus.Fields{
			"check_run_id": record.ID,
			"job_state":    string(state),
		}).Info("check job already exists; skipping dispatch")
		return nil
	} else if jerr != nil {
		s.logger.WithError(jerr).WithField("check_run_id", record.ID).Warn("check job status unavailable; dispatching")
	}
	s.logger.WithFields(logrus.Fields{
		"check_run_id": record.ID,
		"silent":       s.silent.Load(),
	}).Info("dispatching check run")
	filters := record.Filters
	if s.affectedOnly.Load() && record.BeforeSHA != "" {
		// Smart checks (beta.33+): dispatch only the checks the push affects.
		// The since=<sha> filter passes domain.CheckFilterArgv validation
		// unchanged; the runner appends it to both `dagger check -l` and each
		// `dagger check <name>` invocation.
		sinceFilter := fmt.Sprintf("--since=%s", record.BeforeSHA)
		filters = append(append([]string(nil), filters...), sinceFilter)
		s.logger.WithFields(logrus.Fields{
			"check_run_id": record.ID,
			"before_sha":   record.BeforeSHA,
		}).Info("affected-only dispatch: since filter appended")
	}
	spec := &domain.CheckRunSpec{
		ID: record.ID, OrgID: record.OrgID, ProjectID: record.ProjectID, SourceID: record.SourceID,
		Provider: record.Provider, Repo: record.Repo, SHA: record.SHA, Ref: record.Ref,
		DefaultBranch: record.DefaultBranch, TargetBranch: record.TargetBranch, Tag: record.Tag,
		PRNumber: record.PRNumber, IsFork: record.IsFork, IsRelease: record.IsRelease,
		Event: record.Event, Token: token, RunToken: runToken, CloneToken: cloneToken, Secrets: secrets,
		// CloneURL comes from resolveCloneCoordinates (fork head URL, never a
		// credential) and Filters carries the affected-only since filter.
		CloneURL: cloneURL, Filters: filters,
	}
	return s.runner.Run(ctx, spec)
}

// resolveCloneCoordinates returns the clone token and URL for record. Fork runs
// never receive a forge clone token: the public head repo is cloned
// unauthenticated and a private head repo fails fast in the engine (SEC-003).
func (s *ChecksService) resolveCloneCoordinates(src *domain.ForgeSource, record *domain.CheckRunRecord) (token, cloneURL string, err error) {
	if record.IsFork {
		if record.HeadCloneURL != "" {
			return "", record.HeadCloneURL, nil
		}
		return "", domain.ForgeCloneURL(src.Provider, src.BaseURL, record.Repo), nil
	}
	token, err = s.secrets.OpenRaw(domain.SecretScopeOrg, src.OrgID, src.TokenCiphertext)
	if err != nil {
		return "", "", fmt.Errorf("open clone token: %w", err)
	}
	return token, domain.ForgeCloneURL(src.Provider, src.BaseURL, record.Repo), nil
}

// RecordLoad stores the discovered checks/workflows and starts pre-check workflows.
func (s *ChecksService) RecordLoad(ctx context.Context, callerOrgID, runID string, in LoadReportInput) (*domain.CheckRunRecord, error) {
	record, err := s.checkRuns.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	if record.OrgID != callerOrgID {
		return nil, fmt.Errorf("%w: check run belongs to another org", domain.ErrForbidden)
	}
	now := time.Now().UTC()
	descriptors := make(map[string]map[string]string, len(in.CheckDescriptors))
	for _, d := range in.CheckDescriptors {
		name := domain.StripControl(d.Name)
		if name == "" || len(d.Filters) == 0 {
			continue
		}
		descriptors[name] = sanitizeCheckFilters(d.Filters)
	}
	record.Checks = make([]domain.CheckItem, 0, len(in.Checks))
	record.Artifacts = make([]domain.ArtifactRef, 0, len(in.Checks))
	seen := make(map[string]struct{}, len(in.Checks))
	for _, raw := range in.Checks {
		name := domain.StripControl(raw)
		if name == "" {
			continue
		}
		// Sanitization can merge two styled spellings of one name; keep one row.
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		filters := descriptors[name]
		record.Checks = append(record.Checks, domain.CheckItem{Name: name, State: domain.CheckPending, UpdatedAt: now, Filters: filters})
		if len(filters) > 0 {
			record.Artifacts = append(record.Artifacts, artifactFromFilters(name, filters))
		}
	}
	record.WorkflowFiles = in.WorkflowFiles
	record.ContextFiles = in.ContextFiles
	record.UpdatedAt = now
	if err := s.checkRuns.Upsert(ctx, record); err != nil {
		return nil, err
	}
	// The per-run credential MUST survive the load phase: the same token
	// authenticates the later /complete callback. Revocation happens only on
	// terminal paths (RecordComplete, failDispatch, failReconciled) so a run
	// can never be locked out of its own completion (proof A regression).
	src, err := s.sources.Get(ctx, record.SourceID)
	if err == nil {
		for _, item := range record.Checks {
			s.reportToForge(ctx, src, &domain.CheckRun{
				Name: item.Name, HeadSHA: record.SHA, State: domain.CheckPending,
				Title: "Dagger check pending", DetailsURL: fmt.Sprintf("%s/checks", s.publicURL),
			})
		}
	}
	if s.workflows != nil {
		if err := s.workflows.OnCommitLoaded(ctx, record); err != nil {
			s.logger.WithError(err).Warn("workflow catalog sync failed")
		}
	}
	return record, nil
}

// checkCandidate is one (record, item) pair a trace's check identity matched.
type checkCandidate struct {
	record   *domain.CheckRunRecord
	itemName string
}

// AttributeCheckTrace best-effort correlates one ingested check trace with the
// check item it belongs to and stores the trace ID server-side. The trace ID is
// the OTLP trace's own hex id; checkName/moduleCommit are client-influenced
// lookup keys only. Any failure leaves the item's TraceID empty (never guessed).
// Returns true when a matching check item was found and updated.
func (s *ChecksService) AttributeCheckTrace(ctx context.Context, orgID, traceID, checkName, moduleCommit string) bool {
	if s.checkRuns == nil || s.traceMeta == nil {
		return false
	}
	checkName = domain.StripControl(strings.TrimSpace(checkName))
	if checkName == "" || !domain.ValidTraceIDKey(traceID) {
		return false
	}
	checkName = clampIngestField(checkName)
	moduleCommit = clampIngestField(domain.StripControl(strings.TrimSpace(moduleCommit)))

	if err := s.persistCheckTraceIdentity(ctx, orgID, traceID, checkName, moduleCommit); err != nil {
		s.logger.WithError(err).WithFields(logrus.Fields{
			"org_id":   orgID,
			"trace_id": traceID,
		}).Warn("persist check trace identity failed")
	}

	cand, ok := s.findCheckForTrace(ctx, orgID, checkName, moduleCommit)
	if !ok {
		return false
	}
	// Re-read before writing: skip the write entirely when the item already
	// carries a trace ID, so a live check's repeated batches don't churn Raft.
	record, err := s.checkRuns.Get(ctx, cand.record.ID)
	if err != nil {
		s.logger.WithError(err).WithFields(logrus.Fields{
			"org_id":       orgID,
			"check_run_id": cand.record.ID,
		}).Warn("reload check run for trace attribution failed")
		return false
	}
	idx := checkItemIndex(record, cand.itemName)
	if idx < 0 || record.Checks[idx].TraceID != "" {
		return true // already correlated
	}
	// Apply the trace id to the in-memory snapshot (for older-node full-replace
	// compatibility) and request a surgical merge: only the named item's
	// TraceID is written and only when still empty, so a concurrent
	// RecordComplete can never be reverted by this stale snapshot.
	record.Checks[idx].TraceID = traceID
	if err := s.checkRuns.SetCheckTraceID(ctx, record, cand.itemName, traceID); err != nil {
		s.logger.WithError(err).WithFields(logrus.Fields{
			"org_id":       orgID,
			"check_run_id": record.ID,
			"trace_id":     traceID,
		}).Warn("persist check trace id failed")
		return false
	}
	return true
}

// persistCheckTraceIdentity stores the check name/commit a trace reports so a
// later batch can complete correlation. The write is skipped when the stored
// row already carries the same identity, bounding Raft churn from the many
// batches a live check emits.
func (s *ChecksService) persistCheckTraceIdentity(ctx context.Context, orgID, traceID, checkName, moduleCommit string) error {
	existing, err := s.traceMeta.Get(ctx, traceID)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	if err == nil {
		nameChanged := checkName != "" && existing.CheckName != checkName
		commitChanged := moduleCommit != "" && existing.ModuleCommit != moduleCommit
		if !nameChanged && !commitChanged {
			return nil
		}
	}
	return s.traceMeta.UpsertIngest(ctx, &domain.TraceMeta{
		TraceID:      traceID,
		OrgID:        orgID,
		CheckName:    checkName,
		ModuleCommit: moduleCommit,
		UpdatedAt:    time.Now().UTC(),
	})
}

// findCheckForTrace resolves the unique (record, item) a trace belongs to.
// Ordering is deliberate: a SHA-based match is precise; the runtime fallback
// (A1) is narrow and used only when the trace reports no commit at all.
func (s *ChecksService) findCheckForTrace(ctx context.Context, orgID, checkName, moduleCommit string) (checkCandidate, bool) {
	if moduleCommit != "" {
		// A present commit is authoritative. An unmatched commit must never
		// degrade to runtime matching: that could link a foreign or incorrect
		// commit to a running check.
		records, err := s.checkRuns.List(ctx, &domain.CheckRunFilter{OrgID: orgID, SHA: moduleCommit})
		if err != nil {
			s.logger.WithError(err).Warn("list check runs by sha failed")
			return checkCandidate{}, false
		}
		cands := resolveCheckCandidates(records, checkName, moduleCommit, false)
		if len(cands) == 1 {
			return cands[0], true
		}
		if len(cands) > 1 {
			return checkCandidate{}, false
		}
		// No exact match: try the short-commit prefix fallback below.
		if len(moduleCommit) < 7 {
			return checkCandidate{}, false
		}
		records, err = s.checkRuns.List(ctx, &domain.CheckRunFilter{OrgID: orgID})
		if err != nil {
			s.logger.WithError(err).Warn("list check runs for prefix match failed")
			return checkCandidate{}, false
		}
		if cands := resolveCheckCandidates(records, checkName, moduleCommit, false); len(cands) == 1 {
			return cands[0], true
		}
		return checkCandidate{}, false
	}

	// A1 degradation path: the trace carries no commit attribute. Only check
	// runs currently in flight are eligible, and exactly one must match.
	records, err := s.checkRuns.List(ctx, &domain.CheckRunFilter{OrgID: orgID, Status: "running"})
	if err != nil {
		s.logger.WithError(err).Warn("list running check runs failed")
		return checkCandidate{}, false
	}
	cands := resolveCheckCandidates(records, checkName, "", true)
	if len(cands) != 1 {
		return checkCandidate{}, false
	}
	return cands[0], true
}

// resolveCheckCandidates applies the exact-name rule first and only falls back
// to the module-qualified suffix when no exact name matched. The returned set is
// never narrowed to one: callers enforce the exactly-one rule.
func resolveCheckCandidates(records []*domain.CheckRunRecord, checkName, commitSHA string, runningOnly bool) []checkCandidate {
	if cands := collectCheckCandidates(records, checkName, commitSHA, runningOnly, false); len(cands) > 0 {
		return cands
	}
	return collectCheckCandidates(records, checkName, commitSHA, runningOnly, true)
}

func collectCheckCandidates(records []*domain.CheckRunRecord, checkName, commitSHA string, runningOnly, suffix bool) []checkCandidate {
	var out []checkCandidate
	for _, rec := range records {
		if rec == nil || (runningOnly && rec.Status != "running") {
			continue
		}
		if commitSHA != "" && !domain.CommitMatchesSHA(commitSHA, rec.SHA) {
			continue
		}
		for i := range rec.Checks {
			if checkItemNameMatches(rec.Checks[i].Name, checkName, suffix) {
				out = append(out, checkCandidate{record: rec, itemName: domain.StripControl(rec.Checks[i].Name)})
			}
		}
	}
	return out
}

// checkItemNameMatches compares a stored check name with the OTLP check name.
// Exact names win; the suffix pass accepts a module-qualified spelling
// ("build:lint" vs "lint") in either direction.
func checkItemNameMatches(itemName, checkName string, suffix bool) bool {
	itemName = domain.StripControl(itemName)
	if !suffix {
		return itemName == checkName
	}
	if itemName == "" {
		return false
	}
	return checkNameSuffix(itemName) == checkName || checkNameSuffix(checkName) == itemName
}

func checkNameSuffix(name string) string {
	if i := strings.LastIndexByte(name, ':'); i >= 0 && i < len(name)-1 {
		return name[i+1:]
	}
	return ""
}

// checkItemIndex returns the index of the item with the given sanitized name.
func checkItemIndex(record *domain.CheckRunRecord, itemName string) int {
	for i := range record.Checks {
		if domain.StripControl(record.Checks[i].Name) == itemName {
			return i
		}
	}
	return -1
}

// resolveCheckTraceIDs backfills still-empty trace IDs from traces already
// ingested under the exact (org, check name, commit) key. Exactly one candidate
// trace is required; zero or several leave the item unanswered.
func (s *ChecksService) resolveCheckTraceIDs(ctx context.Context, record *domain.CheckRunRecord) {
	if s.traceMeta == nil {
		return
	}
	var orgRecords []*domain.CheckRunRecord
	for i := range record.Checks {
		if record.Checks[i].TraceID != "" {
			continue
		}
		name := domain.StripControl(record.Checks[i].Name)
		if name == "" {
			continue
		}
		traces, err := s.traceMeta.ListByCheck(ctx, record.OrgID, name, record.SHA)
		if err != nil {
			s.logger.WithError(err).Warn("list traces for check backfill failed")
			continue
		}
		if len(traces) != 1 || !domain.ValidTraceIDKey(traces[0].TraceID) {
			continue
		}
		// A short module.commit is a prefix of many full SHAs. The ingest path
		// already rejects a commit that collides across records; the backfill
		// must not resurrect such an ambiguous match, or one check's trace
		// would link to a different run. Re-run the cross-record uniqueness
		// rule against the whole org before trusting the single stored row.
		if orgRecords == nil {
			orgRecords, err = s.checkRuns.List(ctx, &domain.CheckRunFilter{OrgID: record.OrgID})
			if err != nil {
				s.logger.WithError(err).Warn("list check runs for backfill uniqueness failed")
				continue
			}
		}
		if cands := collectCheckCandidates(orgRecords, name, traces[0].ModuleCommit, false, false); len(cands) != 1 || cands[0].record.ID != record.ID {
			continue
		}
		record.Checks[i].TraceID = traces[0].TraceID
	}
}

// sanitizeCheckFilters normalizes CLI-derived typed-artifact filters: header
// names and cell values come from `dagger check -l`, whose styled cells can
// carry ANSI escapes.
func sanitizeCheckFilters(filters map[string]string) map[string]string {
	if len(filters) == 0 {
		return nil
	}
	out := make(map[string]string, len(filters))
	for key, value := range filters {
		key = domain.StripControl(key)
		value = domain.StripControl(value)
		if key == "" || value == "" {
			continue
		}
		out[key] = value
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// artifactFromFilters names the typed artifact one check covers: the module
// column (e.g. "go", "vitest") is the kind, every column is kept as a filter,
// and a dag:// link supplied by the CLI is passed through verbatim.
func artifactFromFilters(name string, filters map[string]string) domain.ArtifactRef {
	ref := domain.ArtifactRef{Name: name, Filters: filters}
	for key, value := range filters {
		switch strings.ToUpper(key) {
		case "MODULE":
			ref.Kind = strings.ToLower(value)
		case "LINK", "DAG-LINK":
			if strings.HasPrefix(value, "dag://") {
				ref.Link = value
			}
		}
	}
	return ref
}

// RecordComplete stores terminal check states and starts after_checks workflows.
func (s *ChecksService) RecordComplete(ctx context.Context, callerOrgID, runID string, in CompleteReportInput) (*domain.CheckRunRecord, error) {
	record, err := s.checkRuns.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	if record.OrgID != callerOrgID {
		return nil, fmt.Errorf("%w: check run belongs to another org", domain.ErrForbidden)
	}
	now := time.Now().UTC()
	// Server-resolved trace IDs must survive the runner-payload overwrite. The
	// runner payload is client-supplied, so its own TraceID is never trusted:
	// only IDs already stored server-side are re-applied by sanitized name.
	existingTraceIDs := make(map[string]string, len(record.Checks))
	for _, item := range record.Checks {
		name := domain.StripControl(item.Name)
		if name != "" && domain.ValidTraceIDKey(item.TraceID) {
			existingTraceIDs[name] = item.TraceID
		}
	}
	record.Checks = make([]domain.CheckItem, 0, len(in.Checks))
	for _, item := range in.Checks {
		// Names reach the GraphQL ID scalar; summary/description is displayed.
		// Both originate in CLI output, which can carry ANSI styling.
		item.Name = domain.StripControl(item.Name)
		item.Summary = domain.StripControl(item.Summary)
		if item.Name == "" {
			continue
		}
		item.TraceID = existingTraceIDs[item.Name]
		item.Filters = sanitizeCheckFilters(item.Filters)
		record.Checks = append(record.Checks, item)
	}
	s.resolveCheckTraceIDs(ctx, record)
	record.Error = domain.StripANSI(in.Error)
	record.Status = "success"
	for _, item := range record.Checks {
		if item.State != domain.CheckSuccess {
			record.Status = "failed"
			break
		}
	}
	record.UpdatedAt = now
	// The run is terminal: no callback may mutate this record again. The
	// per-run credential is revoked below, and the stored callback-token
	// hash is cleared as well so the X-Dagger-Run-Token fallback in the
	// load/complete handlers can never re-authorize against a terminal
	// record (VerifyRunToken rejects an empty hash). A rerun mints a fresh
	// hash, so nothing legitimate reads it after this point.
	record.RunTokenHash = ""
	if err := s.checkRuns.Upsert(ctx, record); err != nil {
		return nil, err
	}
	s.revokeRunCredential(ctx, record.ID)
	src, err := s.sources.Get(ctx, record.SourceID)
	if err == nil {
		for _, item := range record.Checks {
			s.reportToForge(ctx, src, &domain.CheckRun{
				Name: item.Name, HeadSHA: record.SHA, State: item.State,
				Title: item.Summary, DetailsURL: pipelineURL(s.publicURL, item.TraceID),
			})
		}
		if len(record.Checks) == 0 {
			state := domain.CheckSuccess
			if record.Status != "success" {
				state = domain.CheckFailure
			}
			s.reportToForge(ctx, src, &domain.CheckRun{
				Name: "dagger/checks", HeadSHA: record.SHA, State: state,
				Title: "Dagger checks completed", DetailsURL: fmt.Sprintf("%s/checks", s.publicURL),
			})
		}
	}
	if record.Status == "success" && s.workflows != nil {
		if err := s.workflows.OnChecksSucceeded(ctx, record); err != nil {
			s.logger.WithError(err).Warn("after_checks workflow start failed")
		}
	}
	return record, nil
}

// ApproveForkRun releases a fork-PR hold and launches the Job.
func (s *ChecksService) ApproveForkRun(ctx context.Context, runID, approverUserID string, includeSecrets, callerIsOrgAdmin bool) (*domain.CheckRunRecord, error) {
	if !s.enabled.Load() {
		return nil, fmt.Errorf("%w: cloud checks are disabled (checks.enabled is false)", domain.ErrValidation)
	}
	record, err := s.checkRuns.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	if record.Status != "waiting_approval" {
		return nil, fmt.Errorf("%w: check run is not waiting for approval", domain.ErrValidation)
	}
	if includeSecrets && !callerIsOrgAdmin {
		return nil, fmt.Errorf("%w: only org admins may expose secrets to a fork PR", domain.ErrForbidden)
	}
	now := time.Now().UTC()
	record.Status = "running"
	record.ApprovedBy = approverUserID
	record.ApprovedAt = &now
	record.IncludeSecrets = includeSecrets
	record.UpdatedAt = now
	if err := s.checkRuns.Upsert(ctx, record); err != nil {
		return nil, err
	}
	s.revokeRunCredential(ctx, record.ID)
	src, err := s.sources.Get(ctx, record.SourceID)
	if err != nil {
		return nil, err
	}
	if err := s.dispatchAfterApproval(ctx, src, record); err != nil {
		return nil, err
	}
	return record, nil
}

// Rerun resets a run and re-dispatches it with the filters it already carries.
func (s *ChecksService) Rerun(ctx context.Context, runID string) (*domain.CheckRunRecord, error) {
	return s.RerunWithFilters(ctx, runID, domain.CheckRunFilters{})
}

// RerunWithFilters resets a run, merges the requested typed filters into the
// record, re-validates them, and re-dispatches. Invalid filters fail with
// ErrValidation before the record is mutated. Fork runs still require approval.
//
//nolint:gocritic // CheckRunFilters is value-semantic; the Since field pushed it over the hugeParam threshold
func (s *ChecksService) RerunWithFilters(ctx context.Context, runID string, f domain.CheckRunFilters) (*domain.CheckRunRecord, error) {
	if !s.enabled.Load() {
		return nil, fmt.Errorf("%w: cloud checks are disabled (checks.enabled is false)", domain.ErrValidation)
	}
	record, err := s.checkRuns.Get(ctx, runID)
	if err != nil {
		return nil, err
	}
	if record.IsFork && record.ApprovedAt == nil {
		return nil, fmt.Errorf("%w: fork PR run requires approval", domain.ErrForbidden)
	}
	filters, err := domain.MergeCheckFilters(record.Filters, f)
	if err != nil {
		return nil, err
	}
	record.Filters = filters
	record.Status = "running"
	record.Error = ""
	record.UpdatedAt = time.Now().UTC()
	if err := s.checkRuns.Upsert(ctx, record); err != nil {
		return nil, err
	}
	src, err := s.sources.Get(ctx, record.SourceID)
	if err != nil {
		return nil, err
	}
	if err := s.dispatchAfterApproval(ctx, src, record); err != nil {
		return nil, err
	}
	return record, nil
}

// StartReconciler marks crashed/timed-out Jobs failed on the leader.
func (s *ChecksService) StartReconciler(ctx context.Context, isLeader func() bool) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if isLeader != nil && !isLeader() {
				continue
			}
			s.reconcile(ctx)
		}
	}
}

// reconcileTimeout bounds how long a record may stay "running" with an unknown
// Job before the reconciler marks it failed (a Job that never appeared, or a
// lost Job after a crash).
const reconcileTimeout = 5 * time.Minute

func (s *ChecksService) reconcile(ctx context.Context) {
	if s.runner == nil || s.checkRuns == nil {
		return
	}
	records, err := s.checkRuns.List(ctx, &domain.CheckRunFilter{Status: "running"})
	if err != nil {
		s.logger.WithError(err).Warn("check reconciler list failed")
		return
	}
	now := time.Now().UTC()
	for _, record := range records {
		state, err := s.runner.JobStatus(ctx, record.ID)
		if err != nil {
			continue
		}
		switch {
		case state == domain.JobStateFailed:
			s.failReconciled(ctx, record, "check job failed or timed out")
		case state == domain.JobStateUnknown && now.Sub(record.UpdatedAt) > reconcileTimeout:
			// A record stuck "running" with no Job is a lost dispatch (or a
			// Job that never appeared); fail it so it is never stranded.
			s.failReconciled(ctx, record, "check job not found (reconciler timeout)")
		}
	}
}

// failReconciled transitions a run to failed and reports CheckFailure.
func (s *ChecksService) failReconciled(ctx context.Context, record *domain.CheckRunRecord, reason string) {
	record.Status = "failed"
	record.Error = reason
	record.UpdatedAt = time.Now().UTC()
	// Terminal: the callback-token hash dies with the run (see failDispatch).
	record.RunTokenHash = ""
	if err := s.checkRuns.Upsert(ctx, record); err != nil {
		s.logger.WithError(err).Warn("check reconciler update failed")
		return
	}
	s.revokeRunCredential(ctx, record.ID)
	if src, err := s.sources.Get(ctx, record.SourceID); err == nil {
		s.reportToForge(ctx, src, &domain.CheckRun{
			Name: "dagger/checks", HeadSHA: record.SHA, State: domain.CheckFailure,
			Title: "Dagger checks failed", DetailsURL: fmt.Sprintf("%s/checks", s.publicURL),
		})
	}
}

// revokeRunCredential drops the per-run credential minted for a run that has
// reached a terminal state, so the secret dies with the run instead of relying
// on its TTL. Best effort: the sweeper and the TTL are the backstop.
func (s *ChecksService) revokeRunCredential(ctx context.Context, runID string) {
	if err := revokeRunCredentials(ctx, s.scoped, runID); err != nil {
		s.logger.WithError(err).WithField("run_id", runID).Warn("revoke run credential failed")
	}
}

// reportToForge posts a check status, logging (never failing) outbound errors.
func (s *ChecksService) reportToForge(ctx context.Context, src *domain.ForgeSource, run *domain.CheckRun) {
	p, ok := s.providers[src.Provider]
	if !ok {
		return
	}
	token, err := s.secrets.OpenRaw(domain.SecretScopeOrg, src.OrgID, src.TokenCiphertext)
	if err != nil {
		s.logger.WithError(err).Warn("open forge token failed")
		return
	}
	if src.AppID != "" {
		err = p.CreateCheckRun(ctx, src, token, run)
	} else {
		err = p.SetCommitStatus(ctx, src, token, run)
	}
	if err != nil {
		s.logger.WithError(err).WithFields(logrus.Fields{"source_id": src.ID, "check": run.Name}).Warn("forge status report failed")
	}
}

// forgeEventName extracts the provider event name from headers.
func forgeEventName(provider domain.ForgeKind, headers map[string]string) string {
	switch provider {
	case domain.ForgeGitHub:
		return headers["X-GitHub-Event"]
	case domain.ForgeGitLab:
		return headers["X-Gitlab-Event"]
	case domain.ForgeGitea:
		return headers["X-Gitea-Event"]
	default:
		return ""
	}
}

// pipelineURL builds a pipeline-view link, returning "" when the trace ID is
// empty or the base URL is invalid.
func pipelineURL(base, traceID string) string {
	if traceID == "" {
		return ""
	}
	u, err := domain.PipelineViewURL(base, traceID)
	if err != nil {
		return ""
	}
	return u
}

// List returns check runs matching the filter.
func (s *ChecksService) List(ctx context.Context, f *domain.CheckRunFilter) ([]*domain.CheckRunRecord, error) {
	return s.checkRuns.List(ctx, f)
}

// Get returns one check run.
func (s *ChecksService) Get(ctx context.Context, id string) (*domain.CheckRunRecord, error) {
	return s.checkRuns.Get(ctx, id)
}

// Delete removes one check run. It is idempotent: deleting an already-absent
// run is not an error.
func (s *ChecksService) Delete(ctx context.Context, id string) error {
	if err := s.checkRuns.Delete(ctx, id); err != nil && !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	// The record is gone, so its callback credential must go with it: a
	// deleted run must not leave a usable own-run credential behind.
	s.revokeRunCredential(ctx, id)
	return nil
}

// ---------------------------------------------------------------------------
// Issue #91: enrollment modes, workflow precedence, approval tags
// ---------------------------------------------------------------------------

// resolveWorkflowsForEvent loads and parses workflow definitions applicable to
// this event, using the indexed catalog first and falling back to a bounded
// forge API fetch (issue #91, D3).
func (s *ChecksService) resolveWorkflowsForEvent(ctx context.Context, src *domain.ForgeSource, ev *domain.WebhookEvent, proj *domain.Project) ([]*domain.Workflow, error) {
	// Fast path: indexed catalog synced by OnCommitLoaded on default-branch pushes.
	if s.workflowDefs != nil {
		defs, err := s.workflowDefs.ListDefs(ctx, src.OrgID, proj.ID)
		if err == nil && len(defs) > 0 {
			workflows := make([]*domain.Workflow, 0, len(defs))
			for _, d := range defs {
				wf := d.Workflow
				workflows = append(workflows, &wf)
			}
			return workflows, nil
		}
	}
	// Slow path: fetch .dagger/workflows/*.yaml from the forge API at the event SHA.
	if s.githubAPI == nil || src.Provider != domain.ForgeGitHub {
		return nil, nil
	}
	owner, repo := splitOwnerRepo(src.Repo)
	if owner == "" || repo == "" {
		return nil, nil
	}
	token, err := s.secrets.OpenRaw(domain.SecretScopeOrg, src.OrgID, src.TokenCiphertext)
	if err != nil {
		return nil, fmt.Errorf("open forge token: %w", err)
	}
	fetchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	paths, err := s.githubAPI.ListRepoTree(fetchCtx, src.BaseURL, token, owner, repo, ev.SHA)
	if err != nil {
		return nil, fmt.Errorf("list repo tree: %w", err)
	}
	var workflows []*domain.Workflow
	fileCount := 0
	for _, path := range paths {
		if !strings.HasPrefix(path, ".dagger/workflows/") || (!strings.HasSuffix(path, ".yaml") && !strings.HasSuffix(path, ".yml")) {
			continue
		}
		if fileCount >= 20 {
			break
		}
		fileCount++
		raw, err := s.githubAPI.GetRepoContents(fetchCtx, src.BaseURL, token, owner, repo, path, ev.SHA)
		if err != nil {
			return nil, fmt.Errorf("fetch %s: %w", path, err)
		}
		wf, err := s.workflows.ParseWorkflow(path, raw)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		workflows = append(workflows, wf)
	}
	return workflows, nil
}

// filterWorkflowsForEvent returns workflows matching the event that are not
// after_checks (those start from OnChecksSucceeded).
func filterWorkflowsForEvent(workflows []*domain.Workflow, ev *domain.WebhookEvent) []*domain.Workflow {
	var out []*domain.Workflow
	for _, wf := range workflows {
		if wf.AfterChecks {
			continue
		}
		if workflowMatchesEvent(wf, ev.Event) {
			out = append(out, wf)
		}
	}
	return out
}

// anyWorkflowHasChecks reports whether any workflow is checks-inclusive
// (issue #91, D2): either the workflow root has checks: true, or any job's
// call matches the checks-equivalent pattern.
func anyWorkflowHasChecks(workflows []*domain.Workflow) bool {
	for _, wf := range workflows {
		if wf.Checks {
			return true
		}
		for name := range wf.Jobs {
			if checksEquivalentCallRe.MatchString(wf.Jobs[name].Call) {
				return true
			}
		}
	}
	return false
}

// holdForkForApproval creates a minimal CheckRunRecord in waiting_approval as
// the approval vehicle for a fork PR in workflows mode (issue #91, 4.5).
func (s *ChecksService) holdForkForApproval(ctx context.Context, src *domain.ForgeSource, proj *domain.Project, ev *domain.WebhookEvent, rawEvent string) (*WebhookResult, error) {
	now := time.Now().UTC()
	record := &domain.CheckRunRecord{
		ID:            fmt.Sprintf("check-%s-%s", src.ID, ev.SHA),
		OrgID:         src.OrgID,
		ProjectID:     proj.ID,
		SourceID:      src.ID,
		Provider:      src.Provider,
		Repo:          ev.Repo,
		Event:         ev.Event,
		SHA:           ev.SHA,
		BeforeSHA:     ev.BeforeSHA,
		Ref:           ev.Ref,
		DefaultBranch: ev.DefaultBranch,
		TargetBranch:  ev.TargetBranch,
		Tag:           ev.Tag,
		PRNumber:      ev.PRNumber,
		IsFork:        true,
		IsRelease:     ev.Event == "release",
		Status:        "waiting_approval",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if s.checkRuns != nil {
		if err := s.checkRuns.Upsert(ctx, record); err != nil {
			return nil, err
		}
	}
	s.logger.WithFields(logrus.Fields{
		"source_id": src.ID,
		"sha":       ev.SHA,
		"pr":        ev.PRNumber,
	}).Info("fork PR workflow run held for approval")
	return &WebhookResult{Event: ev, RawEvent: rawEvent}, nil
}

// recordApprovedByTag reports whether a record carries approval-tag evidence
// bound to this exact head SHA and PR number (SEC-003). Status alone is never
// enough: without the tag SHA and PR binding a replayed or cross-PR record
// could release a fork run.
func recordApprovedByTag(record *domain.CheckRunRecord, sha string, prNumber int) bool {
	if record == nil || sha == "" || prNumber == 0 {
		return false
	}
	return record.Status != "waiting_approval" &&
		record.ApprovedAt != nil &&
		record.ApprovalTagSHA == sha &&
		record.PRNumber == prNumber
}

// hasValidApproval checks whether a fork PR event for this SHA was already
// approved (via tag or REST). The record ID itself binds the SHA
// ("check-<sourceID>-<SHA>"), so any non-waiting_approval record for the ID
// counts as approved (issue #91, D6).
func (s *ChecksService) hasValidApproval(ctx context.Context, src *domain.ForgeSource, ev *domain.WebhookEvent) bool {
	if s.checkRuns == nil {
		return false
	}
	recordID := fmt.Sprintf("check-%s-%s", src.ID, ev.SHA)
	record, err := s.checkRuns.Get(ctx, recordID)
	if err != nil {
		return false
	}
	return recordApprovedByTag(record, ev.SHA, ev.PRNumber)
}

// startApplicableWorkflows starts every event-matching, non-after_checks
// workflow that does not already have a non-terminal run for this SHA
// (duplicate webhook deliveries are idempotent, issue #91 D3).
func (s *ChecksService) startApplicableWorkflows(ctx context.Context, src *domain.ForgeSource, proj *domain.Project, ev *domain.WebhookEvent, workflows []*domain.Workflow) {
	applicable := filterWorkflowsForEvent(workflows, ev)
	if len(applicable) == 0 {
		return
	}
	existingRuns, _ := s.workflows.FindRunsBySHA(ctx, src.OrgID, proj.ID, ev.SHA)
	existingNames := make(map[string]bool, len(existingRuns))
	for _, r := range existingRuns {
		existingNames[r.Workflow] = true
	}
	for _, wf := range applicable {
		if existingNames[wf.Name] {
			continue
		}
		if _, serr := s.workflows.Start(ctx, StartWorkflowInput{
			Workflow: wf, OrgID: src.OrgID, ProjectID: proj.ID, Repo: ev.Repo,
			SHA: ev.SHA, Ref: ev.Ref, DefaultBranch: ev.DefaultBranch,
			TargetBranch: ev.TargetBranch, Tag: ev.Tag, PRNumber: ev.PRNumber,
			IsFork: ev.IsFork, IsRelease: ev.Event == "release",
			TriggeredBy: "webhook",
		}); serr != nil {
			s.logger.WithError(serr).WithField("workflow", wf.Name).Warn("workflow start failed")
		}
	}
}

// dispatchAfterApproval runs the correct post-approval action for the run's
// repo mode (issue #91): in workflows mode with a checks-inclusive workflow,
// start ONLY the workflows (never a separate check Job); otherwise dispatch the
// check Job as before. The caller is always user-initiated (an approval tag or
// an explicit rerun), so the dispatch replaces an existing Job instead of being
// skipped by the SEC-007 replay guard.
func (s *ChecksService) dispatchAfterApproval(ctx context.Context, src *domain.ForgeSource, record *domain.CheckRunRecord) error {
	if s.repoSettings != nil && s.workflows != nil {
		canonical := domain.CanonicalForgeRepo(src.Provider, src.BaseURL, record.Repo)
		if setting, err := s.repoSettings.Get(ctx, src.OrgID, canonical); err == nil && setting.Mode() == domain.EnrollmentModeWorkflows {
			if proj, perr := s.projects.GetOrCreateByName(ctx, src.OrgID, record.Repo); perr == nil {
				ev := &domain.WebhookEvent{
					Provider: src.Provider, Event: record.Event, Repo: record.Repo,
					SHA: record.SHA, Ref: record.Ref, DefaultBranch: record.DefaultBranch,
					TargetBranch: record.TargetBranch, Tag: record.Tag, PRNumber: record.PRNumber,
					IsFork: record.IsFork,
				}
				if workflows, werr := s.resolveWorkflowsForEvent(ctx, src, ev, proj); werr == nil {
					applicable := filterWorkflowsForEvent(workflows, ev)
					if len(applicable) > 0 && anyWorkflowHasChecks(applicable) {
						s.startApplicableWorkflows(ctx, src, proj, ev, workflows)
						return nil
					}
				}
			}
		}
	}
	return s.dispatchCheckJob(ctx, src, record, true)
}

// handleIssueComment processes an issue_comment webhook for the PR approval
// tag flow (issue #91, D6/D7).
func (s *ChecksService) handleIssueComment(ctx context.Context, src *domain.ForgeSource, ev *domain.WebhookEvent, rawEvent string) (*WebhookResult, error) {
	includeSecrets, ok := domain.ParseApprovalTag(ev.CommentBody, s.approvalTag)
	if !ok {
		return &WebhookResult{Ignored: true, Reason: "not_approval_tag", RawEvent: rawEvent}, nil
	}
	// SEC-003: the tag only counts on a pull request. The parser fills
	// PRNumber and SHA solely when the commented issue is a PR, so an empty
	// number or SHA means a plain issue comment and is ignored before any
	// permission lookup.
	if !ev.IsPullRequestComment() {
		s.logger.WithFields(logrus.Fields{
			"repo": ev.Repo, "pr": ev.PRNumber, "commenter": ev.CommentAuthor,
		}).Info("approval tag ignored: not a pull request comment")
		return &WebhookResult{Ignored: true, Reason: "not_pull_request", RawEvent: rawEvent}, nil
	}
	permission, reason := s.authorizeApprovalTag(ctx, src, ev, includeSecrets)
	if reason != "" {
		return &WebhookResult{Ignored: true, Reason: reason, RawEvent: rawEvent}, nil
	}
	return s.applyApprovalTag(ctx, src, ev, includeSecrets, permission, rawEvent)
}

// authorizeApprovalTag verifies that the commenter may approve a fork run for
// this PR. It returns the verified forge permission and "" when the tag is
// authorized, or a WebhookResult reason when it is not. Every denial is logged
// with the observed evidence; nothing is ever downgraded silently.
func (s *ChecksService) authorizeApprovalTag(ctx context.Context, src *domain.ForgeSource, ev *domain.WebhookEvent, includeSecrets bool) (permission, rejection string) {
	// Authorization: verify via the GitHub collaborator permission API (never
	// trust the payload alone) AND cross-check author_association.
	if s.githubAPI == nil {
		s.logger.WithFields(logrus.Fields{
			"repo": ev.Repo, "pr": ev.PRNumber, "commenter": ev.CommentAuthor,
		}).Warn("approval tag ignored: github api not configured")
		return "", "approval_unauthorized"
	}
	owner, repo := splitOwnerRepo(src.Repo)
	if owner == "" || repo == "" {
		return "", "approval_unauthorized"
	}
	token, err := s.secrets.OpenRaw(domain.SecretScopeOrg, src.OrgID, src.TokenCiphertext)
	if err != nil {
		s.logger.WithError(err).Warn("approval tag: open forge token failed")
		return "", "approval_unauthorized"
	}
	permission, err = s.githubAPI.GetCollaboratorPermission(ctx, src.BaseURL, token, owner, repo, ev.CommentAuthor)
	if err != nil {
		// Fail closed: GitHub API unavailable or token lacks scope.
		s.logger.WithError(err).WithFields(logrus.Fields{
			"repo": ev.Repo, "pr": ev.PRNumber, "commenter": ev.CommentAuthor,
		}).Warn("approval tag: collaborator permission check failed")
		return "", "approval_unauthorized"
	}
	// Defense in depth: payload author_association must also be privileged.
	switch ev.CommentAssociation {
	case "OWNER", "MEMBER", "COLLABORATOR":
	default:
		s.logRejection(ev, permission, "rejected_association")
		return "", "approval_unauthorized"
	}
	// SEC-003: only forge admin/owner and write/developer may tag a fork run.
	// "maintain" is deliberately EXCLUDED (ADR-077 revision).
	switch permission {
	case "admin", "write":
	default:
		s.logRejection(ev, permission, "rejected_permission")
		return "", "approval_unauthorized"
	}
	// include-secrets requires BOTH GitHub admin permission on the repo AND the
	// dagger org-admin role (issue #91, D6) — mirroring ApproveForkRun, which
	// rejects includeSecrets for non-org-admins instead of downgrading. The
	// commenter is a GitHub login, not an authenticated dagger identity, so
	// the org-admin role is verified by mapping the login to a local user:
	// GitHub OAuth identities are keyed by numeric user ID
	// (service/oauth_github.go), resolved here via GET /users/{login} over
	// the forge token (never trusting the webhook payload). Any failure
	// denies the WHOLE approval tag — fail closed, never a silent downgrade
	// to a secrets-less approval the approver believes exposed secrets.
	if includeSecrets {
		if permission != "admin" {
			s.logRejection(ev, permission, "rejected_include_secrets_not_admin")
			return "", "approval_unauthorized"
		}
		if !s.commenterIsOrgAdmin(ctx, src, token, ev.CommentAuthor) {
			s.logRejection(ev, permission, "rejected_include_secrets_not_org_admin")
			return permission, "approval_include_secrets_unverified"
		}
	}
	s.logger.WithFields(logrus.Fields{
		"repo": ev.Repo, "pr": ev.PRNumber, "sha": ev.SHA,
		"commenter": ev.CommentAuthor, "association": ev.CommentAssociation,
		"permission": permission, "include_secrets": includeSecrets, "result": "approved",
	}).Info("pr approval tag processed")
	return permission, ""
}

// logRejection records a denied approval tag with the observed evidence.
func (s *ChecksService) logRejection(ev *domain.WebhookEvent, permission, result string) {
	s.logger.WithFields(logrus.Fields{
		"repo": ev.Repo, "pr": ev.PRNumber, "sha": ev.SHA,
		"commenter": ev.CommentAuthor, "association": ev.CommentAssociation,
		"permission": permission, "result": result,
	}).Info("pr approval tag processed")
}

// applyApprovalTag releases the held check run (or records a pending approval
// when the pull_request event has not arrived yet).
func (s *ChecksService) applyApprovalTag(ctx context.Context, src *domain.ForgeSource, ev *domain.WebhookEvent, includeSecrets bool, permission, rawEvent string) (*WebhookResult, error) {
	if s.checkRuns == nil {
		return &WebhookResult{Event: ev, RawEvent: rawEvent}, nil
	}
	recordID := fmt.Sprintf("check-%s-%s", src.ID, ev.SHA)
	record, err := s.checkRuns.Get(ctx, recordID)
	if err == nil && record.PRNumber != ev.PRNumber {
		// The tag must bind to the PR it was written on: a same-SHA record
		// for another PR is never approved by this comment.
		s.logger.WithFields(logrus.Fields{
			"repo": ev.Repo, "pr": ev.PRNumber, "record_pr": record.PRNumber,
			"sha": ev.SHA, "result": "rejected_pr_mismatch",
		}).Info("pr approval tag processed")
		return &WebhookResult{Ignored: true, Reason: "approval_pr_mismatch", RawEvent: rawEvent}, nil
	}
	if err == nil && record.Status == "waiting_approval" {
		return s.releaseApprovedRun(ctx, src, record, ev, includeSecrets, rawEvent)
	}
	// Out-of-order delivery: the pull_request event hasn't arrived yet.
	// Store the approval as pending (bounded, TTL-evicted).
	if errors.Is(err, domain.ErrNotFound) {
		s.storePendingApproval(src.OrgID, ev.Repo, ev.PRNumber, ev.SHA, &pendingApproval{
			includeSecrets: includeSecrets,
			author:         ev.CommentAuthor,
			association:    ev.CommentAssociation,
			permission:     permission,
			createdAt:      time.Now().UTC(),
		})
	} else if err != nil {
		s.logger.WithError(err).WithFields(logrus.Fields{
			"repo": ev.Repo, "pr": ev.PRNumber, "sha": ev.SHA,
			"commenter": ev.CommentAuthor,
		}).Warn("approval tag: check run lookup failed; approval not recorded")
	}
	return &WebhookResult{Event: ev, RawEvent: rawEvent}, nil
}

// releaseApprovedRun marks the held run approved and dispatches it.
func (s *ChecksService) releaseApprovedRun(ctx context.Context, src *domain.ForgeSource, record *domain.CheckRunRecord, ev *domain.WebhookEvent, includeSecrets bool, rawEvent string) (*WebhookResult, error) {
	now := time.Now().UTC()
	record.Status = "running"
	record.ApprovedBy = "tag:" + ev.CommentAuthor
	record.ApprovedAt = &now
	record.ApprovalTagSHA = ev.SHA
	record.ApprovalTagBy = ev.CommentAuthor
	record.ApprovalTagAt = &now
	record.IncludeSecrets = includeSecrets
	record.UpdatedAt = now
	if err := s.checkRuns.Upsert(ctx, record); err != nil {
		return nil, err
	}
	// In workflows mode the approved fork PR starts the workflow, not a
	// separate check Job (issue #91 use case 2).
	if err := s.dispatchAfterApproval(ctx, src, record); err != nil {
		s.failDispatch(ctx, src, record, err)
		return &WebhookResult{Event: ev, RawEvent: rawEvent}, err
	}
	return &WebhookResult{Event: ev, RawEvent: rawEvent}, nil
}

// commenterIsOrgAdmin reports whether the GitHub commenter maps to a local
// dagger user holding the org-admin role in src.OrgID (issue #91, D6). The
// mapping resolves the login to the numeric GitHub user ID via the forge
// token (GET /users/{login}), then looks up the local OAuth identity
// ("github", numeric ID) and the direct org membership role. Every failure
// mode — API error, unknown login, no local user, missing membership,
// users repository not wired — returns false: include-secrets fails closed.
func (s *ChecksService) commenterIsOrgAdmin(ctx context.Context, src *domain.ForgeSource, token, login string) bool {
	if s.users == nil || s.githubAPI == nil || s.orgs == nil {
		return false
	}
	numericID, err := s.githubAPI.GetUserID(ctx, src.BaseURL, token, login)
	if err != nil {
		s.logger.WithError(err).WithField("commenter", login).Warn("approval tag: resolve commenter numeric id failed")
		return false
	}
	u, err := s.users.GetByOAuth(ctx, "github", strconv.FormatInt(numericID, 10))
	if err != nil {
		s.logger.WithError(err).WithField("commenter", login).Warn("approval tag: no local dagger user for commenter")
		return false
	}
	return s.orgs.IsOrgAdmin(ctx, src.OrgID, u.ID)
}

// storePendingApproval stores an out-of-order approval (issue #91, D6).
func (s *ChecksService) storePendingApproval(orgID, repo string, prNumber int, sha string, pa *pendingApproval) {
	s.pendingApprovalsMu.Lock()
	defer s.pendingApprovalsMu.Unlock()
	key := fmt.Sprintf("%s\x00%s\x00%d\x00%s", orgID, repo, prNumber, sha)
	if len(s.pendingApprovals) >= pendingApprovalMaxSize {
		// Evict oldest.
		var oldestKey string
		var oldestTime time.Time
		for k, v := range s.pendingApprovals {
			if oldestKey == "" || v.createdAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.createdAt
			}
		}
		if oldestKey != "" {
			delete(s.pendingApprovals, oldestKey)
		}
	}
	s.pendingApprovals[key] = pa
}

// consumePendingApproval retrieves and removes a pending approval.
func (s *ChecksService) consumePendingApproval(orgID, repo string, prNumber int, sha string) *pendingApproval {
	s.pendingApprovalsMu.Lock()
	defer s.pendingApprovalsMu.Unlock()
	key := fmt.Sprintf("%s\x00%s\x00%d\x00%s", orgID, repo, prNumber, sha)
	pa, ok := s.pendingApprovals[key]
	if !ok {
		return nil
	}
	if time.Since(pa.createdAt) > pendingApprovalTTL {
		delete(s.pendingApprovals, key)
		return nil
	}
	delete(s.pendingApprovals, key)
	return pa
}

// ClassifyAndPersistOrigin determines the Origin/RunKind for an ingested trace
// and persists them on the TraceMeta (issue #91, D9). Best-effort: failures are
// logged and never block ingest.
//
//   - hasCheckCorrelation: AttributeCheckTrace matched a CheckRunRecord.
//   - ciProvider/ciRepo: from the OTLP resource attributes.
//   - telemetry-mode repos in the org classify as "remote-ci".
func (s *ChecksService) ClassifyAndPersistOrigin(ctx context.Context, orgID, traceID, ciProvider, ciRepo string, hasCheckCorrelation bool) {
	if s.traceMeta == nil || s.repoSettings == nil {
		return
	}
	telemetryRepos := make(map[string]bool)
	settings, err := s.repoSettings.ListByOrg(ctx, orgID)
	if err == nil {
		for _, st := range settings {
			if st.Mode() == domain.EnrollmentModeTelemetry {
				telemetryRepos[strings.ToLower(st.Repo)] = true
				// Also index the owner/name form (without host).
				parts := strings.Split(st.Repo, "/")
				if len(parts) >= 2 {
					telemetryRepos[strings.ToLower(strings.Join(parts[len(parts)-2:], "/"))] = true
				}
			}
		}
	}
	// Workflow-run correlation (D9): a trace whose ID matches a WorkflowJobRun
	// classifies as dagger-kubernetes/workflow. Only looked up for non-CI
	// traces without a check correlation, to keep the ingest path cheap.
	hasWorkflowCorrelation := false
	if !hasCheckCorrelation && ciProvider == "" && s.workflows != nil {
		hasWorkflowCorrelation = s.workflows.HasTraceRun(ctx, orgID, traceID)
	}
	origin, runKind := ClassifyTraceOrigin(ciProvider, ciRepo, hasCheckCorrelation, hasWorkflowCorrelation, telemetryRepos)
	if origin == TraceOriginUser && runKind == "" {
		return // default; nothing to persist
	}
	existing, err := s.traceMeta.Get(ctx, traceID)
	if err != nil {
		return
	}
	if existing.Origin == origin && existing.RunKind == runKind {
		return
	}
	existing.Origin = origin
	existing.RunKind = runKind
	existing.UpdatedAt = time.Now().UTC()
	if err := s.traceMeta.UpsertIngest(ctx, existing); err != nil {
		s.logger.WithError(err).WithField("trace_id", traceID).Debug("persist trace origin failed")
	}
}
