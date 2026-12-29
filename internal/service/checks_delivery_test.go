package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/repository"
)

// deliveryPushBody is a minimal signed push payload for acme/repo.
const deliveryPushBody = `{"ref":"refs/heads/main","after":"abc123","repository":{"full_name":"acme/repo","default_branch":"main"}}`

// pushHeaders returns the headers of one GitHub push delivery. An empty id
// omits X-GitHub-Delivery (the delivery then cannot be de-duplicated).
func pushHeaders(id string) map[string]string {
	h := map[string]string{"X-GitHub-Event": "push"}
	if id != "" {
		h["X-GitHub-Delivery"] = id
	}
	return h
}

// scriptedCheckRunner is a CheckJobRunner whose Run can fail on demand and whose
// JobStatus reports a configured state per run ID.
type scriptedCheckRunner struct {
	fakeCheckRunner
	runErr    error
	jobStates map[string]domain.JobState
}

func (r *scriptedCheckRunner) Run(ctx context.Context, spec *domain.CheckRunSpec) error {
	r.runs = append(r.runs, spec)
	return r.runErr
}

func (r *scriptedCheckRunner) JobStatus(_ context.Context, runID string) (domain.JobState, error) {
	if state, ok := r.jobStates[runID]; ok {
		return state, nil
	}
	return "", nil
}

// deliveryTestEnv is a ChecksService wired with the replicated delivery store and
// a scripted runner.
type deliveryTestEnv struct {
	svc        *ChecksService
	runner     *scriptedCheckRunner
	deliveries *repository.WebhookDeliveryRepo
	store      *repository.RaftStore
	provider   *fakeForgeProvider
}

// deliveryProcessingTimeout tightens the stale-"received" window so the reclaim
// path is testable without sleeping.
const deliveryProcessingTimeout = time.Minute

// newDeliveryTestEnv builds the environment.
func newDeliveryTestEnv(t *testing.T) *deliveryTestEnv {
	t.Helper()
	svc, provider, _, store := newChecksServiceForTest(t)
	scripted := &scriptedCheckRunner{fakeCheckRunner: fakeCheckRunner{}, jobStates: map[string]domain.JobState{}}
	svc.runner = scripted
	secretSvc := NewSecretService(repository.NewSecretRepo(store), []byte("0123456789abcdef0123456789abcdef"), testLogger())
	seedForgeSource(t, store, secretSvc)
	deliveries := repository.NewWebhookDeliveryRepo(store)
	svc.WithDeliveries(deliveries).WithDedupWindow(deliveryProcessingTimeout, 72*time.Hour)
	return &deliveryTestEnv{svc: svc, runner: scripted, deliveries: deliveries, store: store, provider: provider}
}

// delivery returns the stored delivery record.
func (e *deliveryTestEnv) delivery(t *testing.T, id string) *domain.WebhookDelivery {
	t.Helper()
	rec, err := e.deliveries.Get(context.Background(), string(domain.ForgeGitHub), "src-1", id)
	if err != nil {
		t.Fatalf("delivery %s: %v", id, err)
	}
	return rec
}

// TestWebhookDeliveryDuplicateIsIgnored proves a replay of a terminal delivery
// dispatches nothing.
func TestWebhookDeliveryDuplicateIsIgnored(t *testing.T) {
	e := newDeliveryTestEnv(t)
	ctx := context.Background()

	if _, err := e.svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", pushHeaders("delivery-1"), []byte(deliveryPushBody)); err != nil {
		t.Fatalf("first delivery: %v", err)
	}
	if len(e.runner.runs) != 1 {
		t.Fatalf("runs after first delivery = %d, want 1", len(e.runner.runs))
	}
	if got := e.delivery(t, "delivery-1").State; got != domain.WebhookStateDispatched {
		t.Fatalf("state after first delivery = %q, want dispatched", got)
	}

	res, err := e.svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", pushHeaders("delivery-1"), []byte(deliveryPushBody))
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !res.Ignored || res.Reason != "duplicate_delivery" {
		t.Fatalf("replay result = %+v, want duplicate_delivery", res)
	}
	if len(e.runner.runs) != 1 {
		t.Fatalf("replay dispatched a second run (%d runs)", len(e.runner.runs))
	}
}

// TestWebhookDeliveryRetryMustDispatch proves a transiently failed delivery is
// retried (and dispatched) on redelivery instead of being dropped.
func TestWebhookDeliveryRetryMustDispatch(t *testing.T) {
	e := newDeliveryTestEnv(t)
	ctx := context.Background()

	e.runner.runErr = errors.New("runner unavailable")
	if _, err := e.svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", pushHeaders("delivery-retry"), []byte(deliveryPushBody)); err == nil {
		t.Fatal("a dispatch error must surface")
	}
	rec := e.delivery(t, "delivery-retry")
	if rec.State != domain.WebhookStateFailed || rec.Attempts != 1 {
		t.Fatalf("after failure: state=%q attempts=%d, want failed/1", rec.State, rec.Attempts)
	}

	e.runner.runErr = nil
	if _, err := e.svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", pushHeaders("delivery-retry"), []byte(deliveryPushBody)); err != nil {
		t.Fatalf("retry: %v", err)
	}
	rec = e.delivery(t, "delivery-retry")
	if rec.State != domain.WebhookStateDispatched || rec.Attempts != 2 {
		t.Fatalf("after retry: state=%q attempts=%d, want dispatched/2", rec.State, rec.Attempts)
	}
	if len(e.runner.runs) != 2 {
		t.Fatalf("runs = %d, want 2 (failed attempt plus retry)", len(e.runner.runs))
	}
}

// TestWebhookDeliveryAttemptsExhausted proves a delivery that keeps failing stops
// being retried after maxWebhookDeliveryAttempts and becomes permanent.
func TestWebhookDeliveryAttemptsExhausted(t *testing.T) {
	e := newDeliveryTestEnv(t)
	ctx := context.Background()
	e.runner.runErr = errors.New("runner unavailable")

	for i := 0; i < maxWebhookDeliveryAttempts; i++ {
		if _, err := e.svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", pushHeaders("delivery-bad"), []byte(deliveryPushBody)); err == nil {
			t.Fatalf("attempt %d must report the dispatch error", i+1)
		}
	}
	rec := e.delivery(t, "delivery-bad")
	if rec.State != domain.WebhookStateFailed || rec.Attempts != maxWebhookDeliveryAttempts {
		t.Fatalf("after %d attempts: state=%q attempts=%d, want failed/%d", maxWebhookDeliveryAttempts, rec.State, rec.Attempts, maxWebhookDeliveryAttempts)
	}

	runs := len(e.runner.runs)
	res, err := e.svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", pushHeaders("delivery-bad"), []byte(deliveryPushBody))
	if err != nil {
		t.Fatalf("exhausted replay: %v", err)
	}
	if !res.Ignored || res.Reason != "duplicate_delivery" {
		t.Fatalf("exhausted replay = %+v, want duplicate_delivery", res)
	}
	if len(e.runner.runs) != runs {
		t.Fatalf("exhausted delivery dispatched again (%d -> %d runs)", runs, len(e.runner.runs))
	}
	// The exhausted delivery is now permanent: a further replay stays a no-op.
	if got := e.delivery(t, "delivery-bad").State; got != domain.WebhookStateFailedPermanent {
		t.Fatalf("state = %q, want failed_permanent", got)
	}
	if _, err := e.svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", pushHeaders("delivery-bad"), []byte(deliveryPushBody)); err != nil {
		t.Fatalf("permanent replay: %v", err)
	}
	if len(e.runner.runs) != runs {
		t.Fatalf("permanent delivery dispatched again (%d -> %d runs)", runs, len(e.runner.runs))
	}
}

// TestWebhookDeliveryStaleReceivedIsReclaimed proves a delivery stuck in
// "received" past the processing window is retried rather than lost.
func TestWebhookDeliveryStaleReceivedIsReclaimed(t *testing.T) {
	e := newDeliveryTestEnv(t)
	ctx := context.Background()
	// Simulate a crash after the delivery was admitted but before any outcome was
	// recorded: the record stays "received" and grows old.
	stale := &domain.WebhookDelivery{
		Provider: string(domain.ForgeGitHub), SourceID: "src-1", DeliveryID: "delivery-stale",
		OrgID: "acme", State: domain.WebhookStateReceived, Attempts: 1,
		ReceivedAt: time.Now().UTC().Add(-10 * time.Minute),
		UpdatedAt:  time.Now().UTC().Add(-10 * time.Minute),
	}
	if stored, err := e.deliveries.PutIfAbsent(ctx, stale); err != nil || !stored {
		t.Fatalf("seed stale delivery: stored=%v err=%v", stored, err)
	}

	if _, err := e.svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", pushHeaders("delivery-stale"), []byte(deliveryPushBody)); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if len(e.runner.runs) != 1 {
		t.Fatalf("reclaimed delivery runs = %d, want 1", len(e.runner.runs))
	}
	if got := e.delivery(t, "delivery-stale").State; got != domain.WebhookStateDispatched {
		t.Fatalf("state = %q, want dispatched", got)
	}
}

// TestWebhookDispatchIdempotentAfterCrashBeforeOutcome proves a crash between
// runner.Run and the outcome CAS never produces a second job: the deterministic
// job name already exists, so the runner is not called again.
func TestWebhookDispatchIdempotentAfterCrashBeforeOutcome(t *testing.T) {
	e := newDeliveryTestEnv(t)
	ctx := context.Background()
	// The job for this run already exists (previous attempt dispatched it).
	e.runner.jobStates["check-src-1-abc123"] = domain.JobStateActive

	if _, err := e.svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", pushHeaders("delivery-crash"), []byte(deliveryPushBody)); err != nil {
		t.Fatalf("delivery: %v", err)
	}
	if len(e.runner.runs) != 0 {
		t.Fatalf("runner.Run called %d times for an existing job, want 0", len(e.runner.runs))
	}
	if got := e.delivery(t, "delivery-crash").State; got != domain.WebhookStateDispatched {
		t.Fatalf("state = %q, want dispatched", got)
	}
}

// TestWebhookDeliveryConcurrentDuplicate proves two simultaneous copies of one
// delivery dispatch at most one run.
func TestWebhookDeliveryConcurrentDuplicate(t *testing.T) {
	e := newDeliveryTestEnv(t)
	ctx := context.Background()

	done := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			_, err := e.svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", pushHeaders("delivery-race"), []byte(deliveryPushBody))
			done <- err
		}()
	}
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatalf("concurrent delivery: %v", err)
		}
	}
	if len(e.runner.runs) != 1 {
		t.Fatalf("concurrent duplicate dispatched %d runs, want 1", len(e.runner.runs))
	}
	if got := e.delivery(t, "delivery-race").State; got != domain.WebhookStateDispatched {
		t.Fatalf("state = %q, want dispatched", got)
	}
}

// TestWebhookClassificationFailureHasNoSideEffects proves a delivery that cannot
// be classified writes nothing at all: no delivery record, no project, no forge
// status.
func TestWebhookClassificationFailureHasNoSideEffects(t *testing.T) {
	e := newDeliveryTestEnv(t)
	ctx := context.Background()
	projects := repository.NewProjectRepo(e.store)
	reports := len(e.provider.statuses)

	if _, err := e.svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", pushHeaders("delivery-invalid"), []byte(`{"ref":`)); err == nil {
		t.Fatal("an unparsable payload must fail")
	}
	if _, err := e.deliveries.Get(ctx, string(domain.ForgeGitHub), "src-1", "delivery-invalid"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("a classification failure must not create a delivery record (err=%v)", err)
	}
	if _, err := projects.GetByName(ctx, "acme", "acme/repo"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("a classification failure must not create a project (err=%v)", err)
	}
	if len(e.provider.statuses) != reports {
		t.Fatalf("a classification failure reported %d forge statuses, want 0", len(e.provider.statuses)-reports)
	}
	if len(e.runner.runs) != 0 {
		t.Fatalf("a classification failure dispatched %d runs, want 0", len(e.runner.runs))
	}
}

// TestWebhookWithoutDeliveryIDUsesRecordGuard proves a delivery with no
// delivery-ID header cannot be de-duplicated by the delivery store: the check-run
// record guard is what keeps it idempotent, and the runner already dispatched the
// run for that SHA.
func TestWebhookWithoutDeliveryIDIsNotDeduplicated(t *testing.T) {
	e := newDeliveryTestEnv(t)
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		if _, err := e.svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", pushHeaders(""), []byte(deliveryPushBody)); err != nil {
			t.Fatalf("delivery %d: %v", i+1, err)
		}
	}
	// No delivery ID means admitFresh for both copies, so the record guard runs:
	// the first delivery left the run "running", which makes the replay a no-op.
	if len(e.runner.runs) != 1 {
		t.Fatalf("runs = %d, want 1 (the check-run record guard absorbs the replay)", len(e.runner.runs))
	}
}

// forkPRBody is a fork pull_request payload for acme/repo (head repo differs
// from the base repo, so the event classifies as a fork).
const forkPRBody = `{"ref":"refs/pull/7/head","after":"forksha","repository":{"full_name":"acme/repo"},"pull_request":{"number":7,"head":{"sha":"forksha","repo":{"id":11}},"base":{"repo":{"id":2}}}}`

// forkPRHeaders returns the headers of one GitHub fork pull_request delivery.
func forkPRHeaders(id string) map[string]string {
	h := map[string]string{"X-GitHub-Event": "pull_request"}
	if id != "" {
		h["X-GitHub-Delivery"] = id
	}
	return h
}

// seedFailedDelivery stores a delivery record already in the failed state so a
// replay takes the admitRetry path without needing a real transient failure.
func (e *deliveryTestEnv) seedFailedDelivery(t *testing.T, id string) {
	t.Helper()
	now := time.Now().UTC()
	d := &domain.WebhookDelivery{
		Provider: string(domain.ForgeGitHub), SourceID: "src-1", DeliveryID: id,
		OrgID: "acme", State: domain.WebhookStateFailed, Attempts: 1,
		ReceivedAt: now, UpdatedAt: now,
	}
	if _, err := e.deliveries.PutIfAbsent(context.Background(), d); err != nil {
		t.Fatalf("seed delivery: %v", err)
	}
}

// TestForkDeliveryRetryNeverDispatchesUnapproved proves the SEC-003 approval
// gate survives a delivery retry: a fork pull_request whose prior delivery
// failed transiently (or was reclaimed after a crash) is held for approval
// again, never auto-dispatched (decision 4: fork pipelines never start
// automatically).
func TestForkDeliveryRetryNeverDispatchesUnapproved(t *testing.T) {
	e := newDeliveryTestEnv(t)
	ctx := context.Background()

	// The first delivery holds the fork run for approval: the webhook result
	// carries the event, the delivery record is terminal "ignored".
	if _, err := e.svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", forkPRHeaders("fork-dup"), []byte(forkPRBody)); err != nil {
		t.Fatalf("first fork delivery: %v", err)
	}
	if got := e.delivery(t, "fork-dup").State; got != domain.WebhookStateIgnored {
		t.Fatalf("first fork delivery state = %q, want ignored", got)
	}
	if len(e.runner.runs) != 0 {
		t.Fatal("fork PR must not launch a job before approval")
	}

	// Simulate a prior attempt of the same delivery that failed transiently
	// (or was reclaimed after a crash): replaying it must NOT dispatch.
	e.seedFailedDelivery(t, "fork-retry")
	if _, err := e.svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", forkPRHeaders("fork-retry"), []byte(forkPRBody)); err != nil {
		t.Fatalf("fork retry: %v", err)
	}
	if len(e.runner.runs) != 0 {
		t.Fatalf("unapproved fork retry dispatched %d runs, want 0", len(e.runner.runs))
	}
	rec, err := e.svc.Get(ctx, "check-src-1-forksha")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Status != "waiting_approval" {
		t.Fatalf("fork record after retry = %q, want waiting_approval", rec.Status)
	}
	if got := e.delivery(t, "fork-retry").State; got != domain.WebhookStateIgnored {
		t.Fatalf("delivery state after retry = %q, want ignored", got)
	}
}

// TestForkDeliveryRetryDispatchesApprovedRun proves an APPROVED fork run whose
// dispatch failed transiently is re-dispatched by a delivery retry: the
// approval-tag evidence bound to the SHA and PR survives the retry.
func TestForkDeliveryRetryDispatchesApprovedRun(t *testing.T) {
	e := newDeliveryTestEnv(t)
	ctx := context.Background()

	// Hold the fork run, then approve it out-of-band with tag evidence bound
	// to this SHA and PR (the status a verified approval tag leaves behind).
	now := time.Now().UTC()
	if err := e.svc.checkRuns.Upsert(ctx, &domain.CheckRunRecord{
		ID: "check-src-1-forksha", OrgID: "acme", ProjectID: "p1", SourceID: "src-1",
		Repo: "acme/repo", SHA: "forksha", PRNumber: 7, IsFork: true,
		Status: "running", ApprovedAt: &now, ApprovalTagSHA: "forksha", ApprovalTagBy: "approver",
		UpdatedAt: now, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	e.seedFailedDelivery(t, "fork-approved-retry")
	if _, err := e.svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", forkPRHeaders("fork-approved-retry"), []byte(forkPRBody)); err != nil {
		t.Fatalf("approved fork retry: %v", err)
	}
	if len(e.runner.runs) != 1 {
		t.Fatalf("approved fork retry dispatched %d runs, want 1", len(e.runner.runs))
	}
	if got := e.delivery(t, "fork-approved-retry").State; got != domain.WebhookStateDispatched {
		t.Fatalf("delivery state = %q, want dispatched", got)
	}
}
