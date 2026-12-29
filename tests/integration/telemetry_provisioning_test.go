package integration

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/observ"
	"github.com/disaster/dagger-kubernetes/internal/service"
)

// TestTelemetryProvisioning covers the issue #91 use case 3 provisioning flow
// against a mock GitHub REST API after SEC-001: only non-secret variables are
// provisioned, no credential is minted or distributed, re-provisioning is an
// idempotent no-op, partial failures record LastError, and deprovision removes
// the variables plus any legacy secret recorded in an old status.
func TestTelemetryProvisioning(t *testing.T) {
	env := newIssue91Env(t, nil, nil)
	svc := service.NewTelemetryProvisioningService(
		env.repoSettings, env.forgeRepo, env.secrets, env.client,
		"https://supv.example.com", true, observ.NewTestLogger(),
	)
	ctx := context.Background()
	const repoName = "acme/logs-metrics"
	canonical := env.setSetting(t, repoName, domain.EnrollmentModeTelemetry)

	t.Run("provisions only the non-secret variables", func(t *testing.T) {
		status, err := svc.Provision(ctx, issue91Org, canonical, "user-1")
		if err != nil {
			t.Fatalf("provision: %v", err)
		}
		if status.LastError != "" {
			t.Fatalf("last error = %q, want empty", status.LastError)
		}
		if status.ProvisionedBy != "user-1" {
			t.Fatalf("provisioned_by = %q, want user-1", status.ProvisionedBy)
		}
		if status.ProvisionedAt.IsZero() {
			t.Fatal("provisioned_at must be recorded")
		}
		if len(status.SecretsProvisioned) != 0 {
			t.Fatalf("secrets = %v, want none: no credential may be distributed", status.SecretsProvisioned)
		}
		if len(status.VariablesProvisioned) != 2 {
			t.Fatalf("variables = %v, want the url and org variables", status.VariablesProvisioned)
		}

		if names := env.github.secretNames(); len(names) != 0 {
			t.Fatalf("mock secrets = %v, want none", names)
		}
		vars := env.github.variableValues()
		if vars[service.TelemetryVarURL] != "https://supv.example.com" {
			t.Fatalf("url variable = %q", vars[service.TelemetryVarURL])
		}
		if vars[service.TelemetryVarOrg] != issue91Org {
			t.Fatalf("org variable = %q", vars[service.TelemetryVarOrg])
		}
		if got := env.github.countCalls("GET", "/actions/secrets/public-key"); got != 0 {
			t.Fatalf("public key fetches = %d, want 0", got)
		}
		if got := env.github.countCalls("PUT", "/actions/secrets/"); got != 0 {
			t.Fatalf("secret writes = %d, want 0", got)
		}

		// The persisted status is what the UI reads back.
		persisted, err := svc.Status(ctx, issue91Org, canonical)
		if err != nil || persisted == nil {
			t.Fatalf("status: %v (%v)", persisted, err)
		}
		if len(persisted.SecretsProvisioned) != 0 || persisted.LastError != "" {
			t.Fatalf("persisted status = %+v", persisted)
		}
	})

	t.Run("mints no credential for the org", func(t *testing.T) {
		// Provisioning must not touch the token service: a telemetry service
		// account's credential is placed manually by the operator (SEC-001).
		if _, err := env.orgs.EnsureEngineToken(ctx, issue91Org); err != nil {
			t.Fatalf("ensure engine token: %v", err)
		}
		bodies := env.github.callBodies()
		for _, b := range bodies {
			if strings.Contains(b, "dge_") || strings.Contains(b, "dag_") || strings.Contains(b, "dct_") {
				t.Fatalf("a credential leaked into a GitHub API request body: %q", b)
			}
		}
	})

	t.Run("re-provision is an idempotent no-op", func(t *testing.T) {
		postsBefore := env.github.countCalls("POST", "/actions/variables")
		patchesBefore := env.github.countCalls("PATCH", "/actions/variables/")

		status, err := svc.Provision(ctx, issue91Org, canonical, "user-2")
		if err != nil {
			t.Fatalf("re-provision: %v", err)
		}
		if status.LastError != "" {
			t.Fatalf("last error = %q, want empty", status.LastError)
		}
		if status.ProvisionedBy != "user-2" {
			t.Fatalf("provisioned_by = %q, want the latest provisioner", status.ProvisionedBy)
		}
		if got := env.github.countCalls("POST", "/actions/variables") - postsBefore; got != 2 {
			t.Fatalf("variable POSTs = %d, want 2 (one per variable)", got)
		}
		if got := env.github.countCalls("PATCH", "/actions/variables/") - patchesBefore; got != 2 {
			t.Fatalf("variable PATCHes = %d, want 2 after the 422 conflicts", got)
		}
		if names := env.github.secretNames(); len(names) != 0 {
			t.Fatalf("mock secrets = %v, want none", names)
		}
	})

	t.Run("variable failure records which step succeeded", func(t *testing.T) {
		repo := "acme/telemetry-var-fail"
		canonical := env.setSetting(t, repo, domain.EnrollmentModeTelemetry)
		env.github.setFailure(true, false)
		t.Cleanup(func() { env.github.setFailure(false, false) })

		status, err := svc.Provision(ctx, issue91Org, canonical, "user-1")
		if err == nil {
			t.Fatal("provision must fail when a variable cannot be created")
		}
		if !strings.Contains(status.LastError, "provision variable") {
			t.Fatalf("last error = %q, want the variable step", status.LastError)
		}
		if len(status.SecretsProvisioned) != 0 {
			t.Fatalf("secrets = %v, want none", status.SecretsProvisioned)
		}
		if len(status.VariablesProvisioned) != 0 {
			t.Fatalf("variables = %v, want none", status.VariablesProvisioned)
		}
		if !status.ProvisionedAt.IsZero() {
			t.Fatal("a failed provision must not record provisioned_at")
		}
	})

	t.Run("deprovision removes variables and legacy secrets", func(t *testing.T) {
		// Re-provision so the persisted status lists every item, then simulate
		// a status written by an older release that still recorded a secret.
		if _, err := svc.Provision(ctx, issue91Org, canonical, "user-1"); err != nil {
			t.Fatalf("re-provision before deprovision: %v", err)
		}
		setting, err := env.repoSettings.Get(ctx, issue91Org, canonical)
		if err != nil {
			t.Fatalf("load setting: %v", err)
		}
		setting.TelemetryProvisioning.SecretsProvisioned = []string{"DAGGER_KUBERNETES_TOKEN"}
		if err := env.repoSettings.BatchUpsert(ctx, issue91Org, []domain.RepoSettingWrite{{Setting: setting}}); err != nil {
			t.Fatalf("persist legacy status: %v", err)
		}
		if err := svc.Deprovision(ctx, issue91Org, canonical); err != nil {
			t.Fatalf("deprovision: %v", err)
		}
		if names := env.github.secretNames(); len(names) != 0 {
			t.Fatalf("secrets = %v, want the legacy secret removed", names)
		}
		if vars := env.github.variableValues(); len(vars) != 0 {
			t.Fatalf("variables = %v, want none", vars)
		}
		if status, err := svc.Status(ctx, issue91Org, canonical); err != nil || status != nil {
			t.Fatalf("status = %+v err=%v, want nil", status, err)
		}
	})
}

// TestTelemetryProvisioningGuards covers the refusal paths: the kill switch, a
// non-telemetry repo, and an unknown repo.
func TestTelemetryProvisioningGuards(t *testing.T) {
	env := newIssue91Env(t, nil, nil)
	ctx := context.Background()

	disabled := service.NewTelemetryProvisioningService(
		env.repoSettings, env.forgeRepo, env.secrets, env.client,
		"https://supv.example.com", false, observ.NewTestLogger(),
	)
	canonical := env.setSetting(t, "acme/telemetry-disabled", domain.EnrollmentModeTelemetry)
	if _, err := disabled.Provision(ctx, issue91Org, canonical, "user-1"); !errors.Is(err, domain.ErrTelemetryProvisioningDisabled) {
		t.Fatalf("disabled provision error = %v, want ErrTelemetryProvisioningDisabled", err)
	}

	enabled := service.NewTelemetryProvisioningService(
		env.repoSettings, env.forgeRepo, env.secrets, env.client,
		"https://supv.example.com", true, observ.NewTestLogger(),
	)
	checksRepo := env.setSetting(t, "acme/checks-only", domain.EnrollmentModeChecks)
	if _, err := enabled.Provision(ctx, issue91Org, checksRepo, "user-1"); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("non-telemetry provision error = %v, want ErrValidation", err)
	}
	if _, err := enabled.Provision(ctx, issue91Org, env.repoFor("acme/unclaimed"), "user-1"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unclaimed repo error = %v, want ErrNotFound", err)
	}
	if _, err := enabled.GenerateWorkflowSnippet(ctx, issue91Org, checksRepo); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("snippet for a checks repo = %v, want ErrValidation", err)
	}
	snippet, err := enabled.GenerateWorkflowSnippet(ctx, issue91Org, canonical)
	if err != nil {
		t.Fatalf("workflow snippet: %v", err)
	}
	for _, want := range []string{service.TelemetryVarURL, service.TelemetryTokenSecretEnv, "X-Dagger-Repo"} {
		if !strings.Contains(snippet, want) {
			t.Fatalf("snippet missing %s:\n%s", want, snippet)
		}
	}
	for _, unwanted := range []string{"DAGGER_CLOUD_TOKEN", "DAGGER_KUBERNETES_TOKEN", "_EXPERIMENTAL_DAGGER_RUNNER_HOST"} {
		if strings.Contains(snippet, unwanted) {
			t.Fatalf("snippet must not offer the remote-CI flow (%s):\n%s", unwanted, snippet)
		}
	}
}
