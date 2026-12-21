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
// against a mock GitHub REST API: the Actions secret + variables are created,
// re-provisioning is an idempotent no-op, partial failures record LastError and
// the steps that succeeded, and deprovision removes everything again.
func TestTelemetryProvisioning(t *testing.T) {
	env := newIssue91Env(t, nil, nil)
	svc := service.NewTelemetryProvisioningService(
		env.repoSettings, env.forgeRepo, env.secrets, env.orgs, env.client,
		"https://supv.example.com", true, observ.NewTestLogger(),
	)
	ctx := context.Background()
	const repoName = "acme/logs-metrics"
	canonical := env.setSetting(t, repoName, domain.EnrollmentModeTelemetry)

	t.Run("provisions the org token secret and variables", func(t *testing.T) {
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
		if len(status.SecretsProvisioned) != 1 || status.SecretsProvisioned[0] != service.TelemetrySecretToken {
			t.Fatalf("secrets = %v, want [%s]", status.SecretsProvisioned, service.TelemetrySecretToken)
		}
		if len(status.VariablesProvisioned) != 2 {
			t.Fatalf("variables = %v, want the url and org variables", status.VariablesProvisioned)
		}

		if names := env.github.secretNames(); len(names) != 1 || names[0] != service.TelemetrySecretToken {
			t.Fatalf("mock secrets = %v", names)
		}
		vars := env.github.variableValues()
		if vars[service.TelemetryVarURL] != "https://supv.example.com" {
			t.Fatalf("url variable = %q", vars[service.TelemetryVarURL])
		}
		if vars[service.TelemetryVarOrg] != issue91Org {
			t.Fatalf("org variable = %q", vars[service.TelemetryVarOrg])
		}
		if env.github.countCalls("GET", "/actions/secrets/public-key") != 1 {
			t.Fatal("the repo public key must be fetched once per provision")
		}

		// The persisted status is what the UI reads back.
		persisted, err := svc.Status(ctx, issue91Org, canonical)
		if err != nil || persisted == nil {
			t.Fatalf("status: %v (%v)", persisted, err)
		}
		if len(persisted.SecretsProvisioned) != 1 || persisted.LastError != "" {
			t.Fatalf("persisted status = %+v", persisted)
		}
	})

	t.Run("never sends the org token in plaintext", func(t *testing.T) {
		orgToken, err := env.orgs.EnsureToken(ctx, issue91Org)
		if err != nil {
			t.Fatalf("ensure org token: %v", err)
		}
		if orgToken == "" {
			t.Fatal("org token must exist")
		}
		bodies := env.github.callBodies()
		if len(bodies) == 0 {
			t.Fatal("expected recorded request bodies")
		}
		for _, b := range bodies {
			if strings.Contains(b, orgToken) {
				t.Fatal("the plaintext org token leaked into a GitHub API request body")
			}
		}
	})

	t.Run("re-provision is an idempotent no-op", func(t *testing.T) {
		putsBefore := env.github.countCalls("PUT", "/actions/secrets/"+service.TelemetrySecretToken)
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
		// PUT is idempotent, and the variables are created then patched once
		// GitHub answers 422 for the already-existing names.
		if got := env.github.countCalls("PUT", "/actions/secrets/"+service.TelemetrySecretToken) - putsBefore; got != 1 {
			t.Fatalf("secret PUTs = %d, want 1", got)
		}
		if got := env.github.countCalls("POST", "/actions/variables") - postsBefore; got != 2 {
			t.Fatalf("variable POSTs = %d, want 2 (one per variable)", got)
		}
		if got := env.github.countCalls("PATCH", "/actions/variables/") - patchesBefore; got != 2 {
			t.Fatalf("variable PATCHes = %d, want 2 after the 422 conflicts", got)
		}
		if names := env.github.secretNames(); len(names) != 1 {
			t.Fatalf("mock secrets = %v, want one", names)
		}
	})

	t.Run("public key failure records the failing step", func(t *testing.T) {
		repo := "acme/telemetry-key-fail"
		canonical := env.setSetting(t, repo, domain.EnrollmentModeTelemetry)
		env.github.setFailure(true, false, false, false)
		t.Cleanup(func() { env.github.setFailure(false, false, false, false) })

		status, err := svc.Provision(ctx, issue91Org, canonical, "user-1")
		if err == nil {
			t.Fatal("provision must fail when the public key cannot be fetched")
		}
		if !strings.Contains(status.LastError, "get actions public key") {
			t.Fatalf("last error = %q, want the public key step", status.LastError)
		}
		if len(status.SecretsProvisioned) != 0 || len(status.VariablesProvisioned) != 0 {
			t.Fatalf("partial status = %+v, want nothing provisioned", status)
		}
		persisted, err := svc.Status(ctx, issue91Org, canonical)
		if err != nil || persisted == nil || !strings.Contains(persisted.LastError, "get actions public key") {
			t.Fatalf("persisted status = %+v err=%v", persisted, err)
		}
	})

	t.Run("secret failure records the failing step", func(t *testing.T) {
		repo := "acme/telemetry-secret-fail"
		canonical := env.setSetting(t, repo, domain.EnrollmentModeTelemetry)
		env.github.setFailure(false, true, false, false)
		t.Cleanup(func() { env.github.setFailure(false, false, false, false) })

		status, err := svc.Provision(ctx, issue91Org, canonical, "user-1")
		if err == nil {
			t.Fatal("provision must fail when the secret cannot be stored")
		}
		if !strings.Contains(status.LastError, "put secret") {
			t.Fatalf("last error = %q, want the secret step", status.LastError)
		}
		if len(status.SecretsProvisioned) != 0 || len(status.VariablesProvisioned) != 0 {
			t.Fatalf("partial status = %+v, want nothing provisioned", status)
		}
		if !status.ProvisionedAt.IsZero() {
			t.Fatal("a failed provision must not record provisioned_at")
		}
	})

	t.Run("variable failure records which step succeeded", func(t *testing.T) {
		repo := "acme/telemetry-var-fail"
		canonical := env.setSetting(t, repo, domain.EnrollmentModeTelemetry)
		env.github.setFailure(false, false, true, false)
		t.Cleanup(func() { env.github.setFailure(false, false, false, false) })

		status, err := svc.Provision(ctx, issue91Org, canonical, "user-1")
		if err == nil {
			t.Fatal("provision must fail when a variable cannot be created")
		}
		if !strings.Contains(status.LastError, "provision variable") {
			t.Fatalf("last error = %q, want the variable step", status.LastError)
		}
		if len(status.SecretsProvisioned) != 1 || status.SecretsProvisioned[0] != service.TelemetrySecretToken {
			t.Fatalf("secrets = %v, want the token secret recorded as provisioned", status.SecretsProvisioned)
		}
		if len(status.VariablesProvisioned) != 0 {
			t.Fatalf("variables = %v, want none", status.VariablesProvisioned)
		}
	})

	t.Run("deprovision removes secrets, variables and the status", func(t *testing.T) {
		// Re-provision so the persisted status lists every item, then tear down.
		if _, err := svc.Provision(ctx, issue91Org, canonical, "user-1"); err != nil {
			t.Fatalf("re-provision before deprovision: %v", err)
		}
		if err := svc.Deprovision(ctx, issue91Org, canonical); err != nil {
			t.Fatalf("deprovision: %v", err)
		}
		if names := env.github.secretNames(); len(names) != 0 {
			t.Fatalf("secrets = %v, want none", names)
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
		env.repoSettings, env.forgeRepo, env.secrets, env.orgs, env.client,
		"https://supv.example.com", false, observ.NewTestLogger(),
	)
	canonical := env.setSetting(t, "acme/telemetry-disabled", domain.EnrollmentModeTelemetry)
	if _, err := disabled.Provision(ctx, issue91Org, canonical, "user-1"); !errors.Is(err, domain.ErrTelemetryProvisioningDisabled) {
		t.Fatalf("disabled provision error = %v, want ErrTelemetryProvisioningDisabled", err)
	}

	enabled := service.NewTelemetryProvisioningService(
		env.repoSettings, env.forgeRepo, env.secrets, env.orgs, env.client,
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
	for _, want := range []string{service.TelemetryVarURL, service.TelemetrySecretToken, service.TelemetryVarOrg} {
		if !strings.Contains(snippet, want) {
			t.Fatalf("snippet missing %s:\n%s", want, snippet)
		}
	}
}
