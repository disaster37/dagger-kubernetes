package integration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/observ"
	"github.com/disaster/dagger-kubernetes/internal/repository"
	"github.com/disaster/dagger-kubernetes/internal/service"
)

// runCredentialHash is the stored hash for a per-run credential plaintext.
func runCredentialHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// postRunCallback posts a check-run callback using the credential the run pod
// receives, in exactly the shape the CI runner uses: the per-run credential as
// the bearer (dispatchCheckJob sets DAGGER_KUBERNETES_TOKEN to it) plus the
// X-Dagger-Run-Token header with the same plaintext.
func postRunCallback(t *testing.T, base, runToken, path string, body any) (status int, data []byte) {
	t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, base+path, bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", runToken))
	req.Header.Set("X-Dagger-Run-Token", runToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ = io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

// TestRunCredentialLoadThenCompleteLifecycle reproduces the deployed proof-A
// sequence end to end: dispatch -> load 200 -> complete 200 -> the same
// credential is 401 once the run is terminal. It also proves the credential is
// still live (and untouched) immediately after the load phase, which is the
// legacy credential-lifecycle regression this guards.
func TestRunCredentialLoadThenCompleteLifecycle(t *testing.T) {
	ctx := context.Background()
	runner := &recordingCheckRunner{}
	srv := newParityServer(t, domain.GraphQLConfig{MaxDepth: 15, MaxSelections: 250, MaxQueryBytes: 65536, MaxParallelism: 10}, nil, nil, runner, nil)
	scoped := repository.NewScopedCredentialRepo(srv.store)

	// Project + forge source with a sealed webhook secret (mirrors the parity
	// fixtures so the push webhook resolves a source and a project).
	orgID, _ := repository.NewOrgRepo(srv.store).BootstrapOrgID(ctx)
	if _, err := service.NewProjectService(repository.NewProjectRepo(srv.store), repository.NewGroupRepo(srv.store), observ.NewTestLogger()).GetOrCreateByName(ctx, orgID, "acme/repo"); err != nil {
		t.Fatal(err)
	}
	webhookSecret := "webhook-secret"
	tokenCT, _ := srv.secrets.SealRaw(domain.SecretScopeOrg, "acme", "forge-token")
	secretCT, _ := srv.secrets.SealRaw(domain.SecretScopeOrg, "acme", webhookSecret)
	if err := repository.NewForgeSourceRepo(srv.store).Upsert(ctx, &domain.ForgeSource{
		ID: "src-1", OrgID: "acme", Provider: domain.ForgeGitHub, Repo: "acme/repo",
		TokenCiphertext: tokenCT, WebhookSecretCiphertext: secretCT,
	}); err != nil {
		t.Fatal(err)
	}

	// Dispatch: a default-branch push starts one check job.
	pushBody := []byte(`{"ref":"refs/heads/main","after":"main-sha","repository":{"full_name":"acme/repo","default_branch":"main"}}`)
	req, _ := http.NewRequest(http.MethodPost, srv.base+"/v1/webhooks/github/src-1", bytes.NewReader(pushBody))
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-Hub-Signature-256", signGitHub(webhookSecret, pushBody))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("push webhook status = %d", resp.StatusCode)
	}
	if runner.count() != 1 {
		t.Fatalf("dispatched check runs = %d, want 1", runner.count())
	}
	spec := runner.last()
	runToken := spec.RunToken
	if runToken == "" {
		t.Fatal("dispatch did not mint a per-run credential")
	}
	if spec.Token != runToken {
		t.Fatal("the run pod's bearer must be the per-run credential")
	}
	if _, err := scoped.GetByHash(ctx, runCredentialHash(runToken)); err != nil {
		t.Fatalf("credential unresolvable after dispatch: %v", err)
	}

	// Load: the credential must survive its own load phase.
	if status, body := postRunCallback(t, srv.base, runToken, fmt.Sprintf("/api/v1/checks/runs/%s/load", spec.ID), map[string]any{ //nolint:bodyclose // helper closes the body
		"checks": []string{"test"},
	}); status != http.StatusOK {
		t.Fatalf("load status = %d body=%s", status, body)
	}
	if _, err := scoped.GetByHash(ctx, runCredentialHash(runToken)); err != nil {
		t.Fatalf("credential revoked by the load phase: %v", err)
	}

	// Complete: the same credential must still authorize the callback.
	if status, body := postRunCallback(t, srv.base, runToken, fmt.Sprintf("/api/v1/checks/runs/%s/complete", spec.ID), map[string]any{ //nolint:bodyclose // helper closes the body
		"checks": []map[string]any{{"name": "test", "state": "success", "trace_id": "trace-1"}},
	}); status != http.StatusOK {
		t.Fatalf("complete status = %d body=%s", status, body)
	}

	// Terminal: the credential is revoked, so any further use is unauthenticated
	// (401 from identity resolution), never a forbidden-with-valid-credential.
	if status, _ := postRunCallback(t, srv.base, runToken, fmt.Sprintf("/api/v1/checks/runs/%s/load", spec.ID), map[string]any{ //nolint:bodyclose // helper closes the body
		"checks": []string{"test"},
	}); status != http.StatusUnauthorized {
		t.Fatalf("terminal credential status = %d, want 401", status)
	}
	if _, err := scoped.GetByHash(ctx, runCredentialHash(runToken)); err == nil {
		t.Fatal("credential still resolvable after terminal completion")
	}

	// Terminal immutability: the persisted record must not retain the
	// callback-token hash, so no identity plus a leaked X-Dagger-Run-Token
	// can mutate the terminal record through the load/complete handlers.
	stored, err := srv.checks.Get(ctx, spec.ID)
	if err != nil {
		t.Fatalf("get terminal run: %v", err)
	}
	if stored.RunTokenHash != "" {
		t.Fatal("terminal record must not retain the callback-token hash")
	}

	// The run itself finished successfully; the revocation did not disturb it.
	record, err := srv.checks.Get(ctx, spec.ID)
	if err != nil {
		t.Fatalf("get run: %v", err)
	}
	if record.Status != "success" {
		t.Fatalf("run status = %s, want success", record.Status)
	}
}

// TestRunCredentialSurvivesRepeatedLoadCallback covers a runner that retries the
// load callback (slow scan, transient network): the credential must stay valid
// across retries, with no revocation before the terminal callback.
func TestRunCredentialSurvivesRepeatedLoadCallback(t *testing.T) {
	ctx := context.Background()
	runner := &recordingCheckRunner{}
	srv := newParityServer(t, domain.GraphQLConfig{MaxDepth: 15, MaxSelections: 250, MaxQueryBytes: 65536, MaxParallelism: 10}, nil, nil, runner, nil)
	scoped := repository.NewScopedCredentialRepo(srv.store)

	orgID, _ := repository.NewOrgRepo(srv.store).BootstrapOrgID(ctx)
	if _, err := service.NewProjectService(repository.NewProjectRepo(srv.store), repository.NewGroupRepo(srv.store), observ.NewTestLogger()).GetOrCreateByName(ctx, orgID, "acme/repo"); err != nil {
		t.Fatal(err)
	}
	webhookSecret := "webhook-secret"
	tokenCT, _ := srv.secrets.SealRaw(domain.SecretScopeOrg, "acme", "forge-token")
	secretCT, _ := srv.secrets.SealRaw(domain.SecretScopeOrg, "acme", webhookSecret)
	if err := repository.NewForgeSourceRepo(srv.store).Upsert(ctx, &domain.ForgeSource{
		ID: "src-1", OrgID: "acme", Provider: domain.ForgeGitHub, Repo: "acme/repo",
		TokenCiphertext: tokenCT, WebhookSecretCiphertext: secretCT,
	}); err != nil {
		t.Fatal(err)
	}
	pushBody := []byte(`{"ref":"refs/heads/main","after":"main-sha","repository":{"full_name":"acme/repo","default_branch":"main"}}`)
	req, _ := http.NewRequest(http.MethodPost, srv.base+"/v1/webhooks/github/src-1", bytes.NewReader(pushBody))
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-Hub-Signature-256", signGitHub(webhookSecret, pushBody))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if runner.count() != 1 {
		t.Fatalf("dispatched check runs = %d, want 1", runner.count())
	}
	spec := runner.last()
	loadPath := fmt.Sprintf("/api/v1/checks/runs/%s/load", spec.ID)
	for i := 0; i < 2; i++ {
		if status, body := postRunCallback(t, srv.base, spec.RunToken, loadPath, map[string]any{"checks": []string{"test"}}); status != http.StatusOK { //nolint:bodyclose // helper closes the body
			t.Fatalf("load %d status = %d body=%s", i+1, status, body)
		}
		if _, err := scoped.GetByHash(ctx, runCredentialHash(spec.RunToken)); err != nil {
			t.Fatalf("credential revoked by load %d: %v", i+1, err)
		}
	}
}

// TestWorkflowRunCredentialSurvivesCheckCompletion proves the workflow lifecycle
// has no premature revocation and no cross-run collateral: a workflow run
// credential stays resolvable while a check run in the same repository
// completes and revokes its own credential.
func TestWorkflowRunCredentialSurvivesCheckCompletion(t *testing.T) {
	ctx := context.Background()
	scoped := repository.NewScopedCredentialRepo(newIntegrationStore(t))
	now := time.Now().UTC()
	checkCred := &domain.ScopedCredential{
		Hash: runCredentialHash("check-run-token"), RunID: "check-run-a", Kind: service.RunKindCheck,
		OrgID: "acme", Repo: "acme/repo", CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	workflowCred := &domain.ScopedCredential{
		Hash: runCredentialHash("workflow-run-token"), RunID: "wf-run-a", Kind: service.RunKindWorkflow,
		OrgID: "acme", Repo: "acme/repo", CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	for _, cred := range []*domain.ScopedCredential{checkCred, workflowCred} {
		if err := scoped.Put(ctx, cred); err != nil {
			t.Fatalf("put credential: %v", err)
		}
	}
	if err := scoped.DeleteByRun(ctx, checkCred.RunID); err != nil {
		t.Fatalf("DeleteByRun: %v", err)
	}
	if _, err := scoped.GetByHash(ctx, checkCred.Hash); err == nil {
		t.Fatal("check credential survived its own run revocation")
	}
	if _, err := scoped.GetByHash(ctx, workflowCred.Hash); err != nil {
		t.Fatalf("workflow credential deleted by a check-run revocation: %v", err)
	}
}
