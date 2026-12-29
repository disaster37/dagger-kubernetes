package service

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/repository"
)

// recordingActionsAPI records every GitHub Actions API call the provisioning
// service makes, so a test can prove which items are written.
type recordingActionsAPI struct {
	variables map[string]string
	secrets   []string
	varCalls  int
}

func (f *recordingActionsAPI) CreateActionsVariable(_ context.Context, _, _, _, _, name, value string) error {
	f.varCalls++
	f.variables[name] = value
	return nil
}
func (f *recordingActionsAPI) UpdateActionsVariable(_ context.Context, _, _, _, _, name, value string) error {
	f.varCalls++
	f.variables[name] = value
	return nil
}
func (f *recordingActionsAPI) DeleteActionsSecret(_ context.Context, _, _, _, _, name string) error {
	f.secrets = append(f.secrets, name)
	return nil
}
func (f *recordingActionsAPI) DeleteActionsVariable(_ context.Context, _, _, _, _, name string) error {
	delete(f.variables, name)
	return nil
}
func (f *recordingActionsAPI) GetCollaboratorPermission(context.Context, string, string, string, string, string) (string, error) {
	return "", nil
}
func (f *recordingActionsAPI) GetUserID(context.Context, string, string, string) (int64, error) {
	return 0, nil
}
func (f *recordingActionsAPI) GetRepoContents(context.Context, string, string, string, string, string, string) ([]byte, error) {
	return nil, nil
}
func (f *recordingActionsAPI) ListRepoTree(context.Context, string, string, string, string, string) ([]string, error) {
	return nil, nil
}

// newTelemetryProvisioningEnv wires the provisioning service over a telemetry-mode
// repo whose forge source carries a token.
func newTelemetryProvisioningEnv(t *testing.T) (*TelemetryProvisioningService, *recordingActionsAPI, *repository.RaftStore) {
	t.Helper()
	store := newServiceStore(t)
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	secrets := NewSecretService(repository.NewSecretRepo(store), []byte("0123456789abcdef0123456789abcdef"), logger)
	tokenCT, err := secrets.SealRaw(domain.SecretScopeOrg, "acme", "forge-token")
	if err != nil {
		t.Fatalf("seal forge token: %v", err)
	}
	sources := repository.NewForgeSourceRepo(store)
	if err := sources.Upsert(context.Background(), &domain.ForgeSource{
		ID: "src-1", OrgID: "acme", Provider: domain.ForgeGitHub, Repo: "acme/api",
		TokenCiphertext: tokenCT,
	}); err != nil {
		t.Fatalf("seed forge source: %v", err)
	}
	repoSettings := repository.NewRepoSettingRepo(store)
	if err := repoSettings.BatchUpsert(context.Background(), "acme", []domain.RepoSettingWrite{{Setting: &domain.RepoSetting{
		OrgID: "acme", Repo: "github.com/acme/api", Provider: domain.ForgeGitHub,
		EnrollmentMode: domain.EnrollmentModeTelemetry, ForgeSourceID: "src-1",
	}}}); err != nil {
		t.Fatalf("seed repo setting: %v", err)
	}
	api := &recordingActionsAPI{variables: map[string]string{}}
	svc := NewTelemetryProvisioningService(repoSettings, sources, secrets, api, "https://supv.example.com", true, logger)
	return svc, api, store
}

// TestTelemetryProvisioningMintsNoCredential proves the provisioning service
// writes only the two non-secret variables and never mints, reveals or writes a
// credential of any kind (SEC-001, decision 3).
func TestTelemetryProvisioningMintsNoCredential(t *testing.T) {
	svc, api, _ := newTelemetryProvisioningEnv(t)
	status, err := svc.Provision(context.Background(), "acme", "github.com/acme/api", "admin")
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if len(api.variables) != 2 {
		t.Fatalf("provisioned variables = %v, want exactly the two URL/org variables", api.variables)
	}
	if got := api.variables[TelemetryVarURL]; got != "https://supv.example.com" {
		t.Fatalf("%s = %q", TelemetryVarURL, got)
	}
	if got := api.variables[TelemetryVarOrg]; got != "acme" {
		t.Fatalf("%s = %q", TelemetryVarOrg, got)
	}
	if len(status.SecretsProvisioned) != 0 {
		t.Fatalf("SecretsProvisioned = %v, want empty (no credential is provisioned)", status.SecretsProvisioned)
	}
	for _, name := range status.VariablesProvisioned {
		if !strings.HasPrefix(name, "DAGGER_KUBERNETES_") {
			t.Fatalf("unexpected provisioned item %q", name)
		}
	}
}

// TestTelemetryWorkflowSnippetCarriesNoCredential proves the generated workflow
// references the manually managed secret by name only and contains no
// supervisor-minted credential.
func TestTelemetryWorkflowSnippetCarriesNoCredential(t *testing.T) {
	svc, _, _ := newTelemetryProvisioningEnv(t)
	snippet, err := svc.GenerateWorkflowSnippet(context.Background(), "acme", "github.com/acme/api")
	if err != nil {
		t.Fatalf("GenerateWorkflowSnippet: %v", err)
	}
	for _, forbidden := range []string{"dag_", "dge_", "DAGGER_CLOUD_TOKEN", "secrets.DAGGER_KUBERNETES_TOKEN", "dagger call -m"} {
		if strings.Contains(snippet, forbidden) {
			t.Fatalf("snippet must not contain %q:\n%s", forbidden, snippet)
		}
	}
	for _, required := range []string{"secrets." + TelemetryTokenSecretEnv, "vars." + TelemetryVarURL, "X-Dagger-Repo=", "OTEL_EXPORTER_OTLP_ENDPOINT"} {
		if !strings.Contains(snippet, required) {
			t.Fatalf("snippet must contain %q:\n%s", required, snippet)
		}
	}
}

// TestTelemetryDeprovisionRemovesLegacySecret proves deprovisioning still deletes
// the legacy provisioned secret recorded in an old status (migration cleanup).
func TestTelemetryDeprovisionRemovesLegacySecret(t *testing.T) {
	svc, api, store := newTelemetryProvisioningEnv(t)
	repoSettings := repository.NewRepoSettingRepo(store)
	setting, err := repoSettings.Get(context.Background(), "acme", "github.com/acme/api")
	if err != nil {
		t.Fatalf("load setting: %v", err)
	}
	setting.TelemetryProvisioning = &domain.TelemetryProvisioningStatus{
		SecretsProvisioned:   []string{"DAGGER_KUBERNETES_TOKEN"},
		VariablesProvisioned: []string{TelemetryVarURL, TelemetryVarOrg},
	}
	if err := repoSettings.BatchUpsert(context.Background(), "acme", []domain.RepoSettingWrite{{Setting: setting}}); err != nil {
		t.Fatalf("persist legacy status: %v", err)
	}
	if err := svc.Deprovision(context.Background(), "acme", "github.com/acme/api"); err != nil {
		t.Fatalf("Deprovision: %v", err)
	}
	if len(api.secrets) != 1 || api.secrets[0] != "DAGGER_KUBERNETES_TOKEN" {
		t.Fatalf("deleted secrets = %v, want the legacy DAGGER_KUBERNETES_TOKEN", api.secrets)
	}
	if len(api.variables) != 0 {
		t.Fatalf("remaining variables = %v, want none", api.variables)
	}
	after, err := repoSettings.Get(context.Background(), "acme", "github.com/acme/api")
	if err != nil {
		t.Fatalf("reload setting: %v", err)
	}
	if after.TelemetryProvisioning != nil {
		t.Fatalf("status = %+v, want cleared", after.TelemetryProvisioning)
	}
}
