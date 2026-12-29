package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/repository"
)

// dispatchPushRun drives one default-branch push webhook through dispatch and
// returns the check-run spec the runner received. Its RunToken is the
// credential minted for that run, and dispatchCheckJob also sets the pod's
// bearer (Token) to the same plaintext, so an early revocation locks the run
// out of its own callbacks.
func dispatchPushRun(t *testing.T, svc *ChecksService, runner *fakeCheckRunner) *domain.CheckRunSpec {
	t.Helper()
	body := []byte(`{"ref":"refs/heads/main","after":"abc123","repository":{"full_name":"acme/repo","default_branch":"main"}}`)
	if _, err := svc.HandleWebhook(context.Background(), domain.ForgeGitHub, "src-1", map[string]string{"X-GitHub-Event": "push"}, body); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if len(runner.runs) != 1 {
		t.Fatalf("dispatched %d runs, want 1", len(runner.runs))
	}
	return runner.runs[0]
}

// newCredentialLifecycleEnv builds a checks service with a shared in-memory
// per-run credential store and one dispatched run.
func newCredentialLifecycleEnv(t *testing.T) (*ChecksService, *domain.CheckRunSpec, *memScopedCreds) {
	t.Helper()
	svc, _, runner, store := newChecksServiceForTest(t)
	secretSvc := NewSecretService(repository.NewSecretRepo(store), []byte("0123456789abcdef0123456789abcdef"), logrus.New())
	seedForgeSource(t, store, secretSvc)
	scoped, ok := svc.scoped.(*memScopedCreds)
	if !ok {
		t.Fatalf("scoped credential store = %T, want *memScopedCreds", svc.scoped)
	}
	return svc, dispatchPushRun(t, svc, runner), scoped
}

// TestRunCredentialSurvivesLoadAndDiesAtCompletion is the proof-A regression
// guard: the credential minted at dispatch must still resolve after the load
// phase (the same token authorizes /complete), and must be gone once the run
// reaches its terminal state — with exactly one revocation for the run.
func TestRunCredentialSurvivesLoadAndDiesAtCompletion(t *testing.T) {
	ctx := context.Background()
	svc, spec, scoped := newCredentialLifecycleEnv(t)
	if spec.RunToken == "" {
		t.Fatal("dispatch must mint a per-run credential")
	}
	if spec.Token != spec.RunToken {
		t.Fatalf("run pod bearer must be the run credential, got distinct values")
	}
	if _, err := scoped.GetByHash(ctx, HashRunCredential(spec.RunToken)); err != nil {
		t.Fatalf("credential unresolvable right after dispatch: %v", err)
	}

	if _, err := svc.RecordLoad(ctx, "acme", spec.ID, LoadReportInput{Checks: []string{"test"}}); err != nil {
		t.Fatalf("load: %v", err)
	}
	// The defect: the load phase revoked the run's own credential.
	if _, err := scoped.GetByHash(ctx, HashRunCredential(spec.RunToken)); err != nil {
		t.Fatalf("credential revoked by the load phase: %v", err)
	}
	if n := scoped.deleteCalls(spec.ID); n != 0 {
		t.Fatalf("revocations during load = %d, want 0", n)
	}

	completed, err := svc.RecordComplete(ctx, "acme", spec.ID, CompleteReportInput{
		Checks: []domain.CheckItem{{Name: "test", State: domain.CheckSuccess, TraceID: "trace-1"}},
	})
	if err != nil {
		t.Fatalf("complete with the load-phase credential: %v", err)
	}
	if completed.Status != "success" {
		t.Fatalf("completed status = %s", completed.Status)
	}
	if _, err := scoped.GetByHash(ctx, HashRunCredential(spec.RunToken)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("credential still resolvable after terminal completion: %v", err)
	}
	if n := scoped.deleteCalls(spec.ID); n != 1 {
		t.Fatalf("revocations for the run = %d, want exactly 1 (terminal)", n)
	}
}

// TestRunCredentialSurvivesRepeatedLoad proves the load phase stays idempotent
// for a slow runner that retries the load callback before completing.
func TestRunCredentialSurvivesRepeatedLoad(t *testing.T) {
	ctx := context.Background()
	svc, spec, scoped := newCredentialLifecycleEnv(t)
	for i := 0; i < 2; i++ {
		if _, err := svc.RecordLoad(ctx, "acme", spec.ID, LoadReportInput{Checks: []string{"test"}}); err != nil {
			t.Fatalf("load %d: %v", i+1, err)
		}
		if _, err := scoped.GetByHash(ctx, HashRunCredential(spec.RunToken)); err != nil {
			t.Fatalf("credential revoked by load %d: %v", i+1, err)
		}
	}
	if n := scoped.deleteCalls(spec.ID); n != 0 {
		t.Fatalf("revocations during repeated load = %d, want 0", n)
	}
}

// TestTerminalRevocationIsScopedToTheRun proves the terminal revocation never
// touches another principal's credential: a workflow run credential (a
// different key space, same repository) survives a check-run completion.
func TestTerminalRevocationIsScopedToTheRun(t *testing.T) {
	ctx := context.Background()
	svc, spec, scoped := newCredentialLifecycleEnv(t)
	now := time.Now().UTC()
	workflowRunID := "wf-run-1"
	workflowToken := "workflow-run-token"
	if err := scoped.Put(ctx, &domain.ScopedCredential{
		Hash:      HashRunCredential(workflowToken),
		RunID:     workflowRunID,
		Kind:      RunKindWorkflow,
		OrgID:     "acme",
		Repo:      "acme/repo",
		CreatedAt: now,
		ExpiresAt: now.Add(defaultRunCredentialTTL),
	}); err != nil {
		t.Fatalf("seed workflow credential: %v", err)
	}
	if _, err := svc.RecordComplete(ctx, "acme", spec.ID, CompleteReportInput{
		Checks: []domain.CheckItem{{Name: "test", State: domain.CheckSuccess}},
	}); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if _, err := scoped.GetByHash(ctx, HashRunCredential(workflowToken)); err != nil {
		t.Fatalf("workflow credential deleted by a check-run completion: %v", err)
	}
	if n := scoped.deleteCalls(workflowRunID); n != 0 {
		t.Fatalf("workflow credential revoked %d times, want 0", n)
	}
}

// TestFailDispatchStillRevokesRunCredential keeps the other half of the model
// honest: a run that can never complete because dispatch failed is terminal and
// must lose its credential immediately.
func TestFailDispatchStillRevokesRunCredential(t *testing.T) {
	ctx := context.Background()
	svc, spec, scoped := newCredentialLifecycleEnv(t)
	src, err := svc.sources.Get(ctx, "src-1")
	if err != nil {
		t.Fatalf("get source: %v", err)
	}
	record, err := svc.Get(ctx, spec.ID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	svc.failDispatch(ctx, src, record, errors.New("boom"))
	if _, err := scoped.GetByHash(ctx, HashRunCredential(spec.RunToken)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("credential survived a failed dispatch: %v", err)
	}
	if n := scoped.deleteCalls(spec.ID); n != 1 {
		t.Fatalf("revocations after failed dispatch = %d, want 1", n)
	}
}

// TestRerunRevokesSupersededRunCredential pins the "fresh credential on
// re-dispatch" half of the model: a rerun mints a new credential and the
// superseded one must be revoked at the re-mint, so an old job pod cannot keep
// using own-run routes (artifacts, engines, telemetry) against the newer
// attempt until its TTL. Re-adding a dispatch without the revoke fails this.
func TestRerunRevokesSupersededRunCredential(t *testing.T) {
	ctx := context.Background()
	svc, first, scoped := newCredentialLifecycleEnv(t)

	rerun, err := svc.RerunWithFilters(ctx, first.ID, domain.CheckRunFilters{})
	if err != nil {
		t.Fatalf("rerun: %v", err)
	}
	runner, ok := svc.runner.(*fakeCheckRunner)
	if !ok {
		t.Fatalf("runner = %T, want *fakeCheckRunner", svc.runner)
	}
	if len(runner.runs) != 2 {
		t.Fatalf("dispatched runs = %d, want 2", len(runner.runs))
	}
	second := runner.runs[1]
	if second.RunToken == "" || second.RunToken == first.RunToken {
		t.Fatal("rerun must mint a fresh run credential")
	}
	// The superseded credential must be dead; the fresh one alive.
	if _, err := scoped.GetByHash(ctx, HashRunCredential(first.RunToken)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("superseded credential still resolvable after rerun: %v", err)
	}
	if _, err := scoped.GetByHash(ctx, HashRunCredential(second.RunToken)); err != nil {
		t.Fatalf("fresh credential unresolvable after rerun: %v", err)
	}
	// The record carries only the fresh hash; a completed run clears it.
	if rerun.RunTokenHash != HashRunCredential(second.RunToken) {
		t.Fatal("record must carry the fresh credential's hash after rerun")
	}
}

// TestDeliveryRetryRevokesSupersededRunCredential pins the same contract on
// the webhook admitRetry path: a transiently failed delivery replay re-mints,
// and the credential of the superseded attempt must not survive it.
func TestDeliveryRetryRevokesSupersededRunCredential(t *testing.T) {
	e := newDeliveryTestEnv(t)
	ctx := context.Background()
	scoped, ok := e.svc.scoped.(*memScopedCreds)
	if !ok {
		t.Fatalf("scoped credential store = %T, want *memScopedCreds", e.svc.scoped)
	}

	// First delivery dispatches attempt 1.
	if _, err := e.svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", pushHeaders("retry-cred-1"), []byte(deliveryPushBody)); err != nil {
		t.Fatalf("first delivery: %v", err)
	}
	if len(e.runner.runs) != 1 {
		t.Fatalf("first delivery dispatched %d runs, want 1", len(e.runner.runs))
	}
	first := e.runner.runs[0]

	// A replay of a transiently failed delivery takes the admitRetry path and
	// re-dispatches with a fresh credential.
	e.seedFailedDelivery(t, "retry-cred-2")
	if _, err := e.svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", pushHeaders("retry-cred-2"), []byte(deliveryPushBody)); err != nil {
		t.Fatalf("retry delivery: %v", err)
	}
	if len(e.runner.runs) != 2 {
		t.Fatalf("retry dispatched %d runs, want 2", len(e.runner.runs))
	}
	second := e.runner.runs[1]
	if second.RunToken == "" || second.RunToken == first.RunToken {
		t.Fatal("delivery retry must mint a fresh run credential")
	}
	if _, err := scoped.GetByHash(ctx, HashRunCredential(first.RunToken)); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("superseded credential still resolvable after delivery retry: %v", err)
	}
	if _, err := scoped.GetByHash(ctx, HashRunCredential(second.RunToken)); err != nil {
		t.Fatalf("fresh credential unresolvable after delivery retry: %v", err)
	}
}

// TestTerminalRunClearsCallbackTokenHash pins the terminal-immutability half:
// once a run reaches a terminal state, the stored callback-token hash is
// cleared, so no identity plus a leaked X-Dagger-Run-Token can mutate the
// terminal record through the load/complete handlers (VerifyRunToken rejects
// an empty hash). Re-introducing a retained hash fails this.
func TestTerminalRunClearsCallbackTokenHash(t *testing.T) {
	ctx := context.Background()
	svc, spec, _ := newCredentialLifecycleEnv(t)

	completed, err := svc.RecordComplete(ctx, "acme", spec.ID, CompleteReportInput{
		Checks: []domain.CheckItem{{Name: "test", State: domain.CheckSuccess}},
	})
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if completed.RunTokenHash != "" {
		t.Fatal("terminal record must not retain the callback-token hash")
	}
	stored, err := svc.Get(ctx, spec.ID)
	if err != nil {
		t.Fatalf("get terminal run: %v", err)
	}
	if stored.Status != "success" {
		t.Fatalf("terminal status = %s", stored.Status)
	}
	if stored.RunTokenHash != "" {
		t.Fatal("persisted terminal record must not retain the callback-token hash")
	}
	if VerifyRunToken(stored.RunTokenHash, spec.RunToken) {
		t.Fatal("terminal record must not verify any run token")
	}
}
