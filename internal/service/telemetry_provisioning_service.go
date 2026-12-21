package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// Telemetry provisioning env/secret names (issue #91, D5).
const (
	TelemetrySecretToken = "DAGGER_KUBERNETES_TOKEN" // #nosec G101 -- env var NAME, not a credential value
	TelemetryVarURL      = "DAGGER_KUBERNETES_URL"
	TelemetryVarOrg      = "DAGGER_KUBERNETES_ORG"
)

// TelemetryProvisioningService provisions GitHub Actions secrets/variables on
// enrolled telemetry-mode repos so remote-CI traces/logs/metrics flow to
// dagger-kubernetes out of the box (issue #91 use case 3, D4/D5).
type TelemetryProvisioningService struct {
	repoSettings domain.RepoSettingRepository
	sources      domain.ForgeSourceRepository
	secrets      *SecretService
	orgs         *OrgService
	github       domain.GitHubActionsAPI
	publicURL    string
	enabled      bool
	logger       *logrus.Logger
}

// NewTelemetryProvisioningService returns a TelemetryProvisioningService.
func NewTelemetryProvisioningService(
	repoSettings domain.RepoSettingRepository,
	sources domain.ForgeSourceRepository,
	secrets *SecretService,
	orgs *OrgService,
	github domain.GitHubActionsAPI,
	publicURL string,
	enabled bool,
	logger *logrus.Logger,
) *TelemetryProvisioningService {
	return &TelemetryProvisioningService{
		repoSettings: repoSettings,
		sources:      sources,
		secrets:      secrets,
		orgs:         orgs,
		github:       github,
		publicURL:    publicURL,
		enabled:      enabled,
		logger:       logger,
	}
}

// Provision provisions the GitHub Actions secret + variables on the repo.
// Idempotent: re-running retries only missing items (PUT/PATCH semantics).
func (s *TelemetryProvisioningService) Provision(ctx context.Context, orgID, canonicalRepo, provisionedBy string) (*domain.TelemetryProvisioningStatus, error) {
	if !s.enabled {
		return nil, domain.ErrTelemetryProvisioningDisabled
	}
	setting, err := s.repoSettings.Get(ctx, orgID, canonicalRepo)
	if err != nil {
		return nil, err
	}
	if setting.Mode() != domain.EnrollmentModeTelemetry {
		return nil, fmt.Errorf("%w: repo is not in telemetry mode", domain.ErrValidation)
	}
	src, err := s.sources.Get(ctx, setting.ForgeSourceID)
	if err != nil {
		return nil, fmt.Errorf("load forge source: %w", err)
	}
	token, err := s.secrets.OpenRaw(domain.SecretScopeOrg, orgID, src.TokenCiphertext)
	if err != nil {
		return nil, fmt.Errorf("open forge token: %w", err)
	}
	orgToken, err := s.orgs.EnsureToken(ctx, orgID)
	if err != nil {
		return nil, fmt.Errorf("ensure org token: %w", err)
	}
	owner, repo := splitOwnerRepo(setting.Repo)
	if owner == "" || repo == "" {
		return nil, fmt.Errorf("%w: invalid repo slug %q", domain.ErrValidation, setting.Repo)
	}
	apiBase := src.BaseURL

	status := &domain.TelemetryProvisioningStatus{
		ProvisionedBy: provisionedBy,
	}
	if existing := setting.TelemetryProvisioning; existing != nil {
		status.SecretsProvisioned = existing.SecretsProvisioned
		status.VariablesProvisioned = existing.VariablesProvisioned
	}

	// Step 1: fetch the repo's Actions public key.
	key, err := s.github.GetActionsPublicKey(ctx, apiBase, token, owner, repo)
	if err != nil {
		status.LastError = fmt.Sprintf("get actions public key: %v", err)
		_ = s.persistStatus(ctx, orgID, canonicalRepo, status) // best-effort: the provisioning error is the primary signal
		return status, fmt.Errorf("get actions public key: %w", err)
	}

	// Step 2: provision the DAGGER_KUBERNETES_TOKEN secret.
	if err := s.github.PutActionsSecret(ctx, apiBase, token, owner, repo, TelemetrySecretToken, orgToken, key); err != nil {
		status.LastError = fmt.Sprintf("put secret %s: %v", TelemetrySecretToken, err)
		_ = s.persistStatus(ctx, orgID, canonicalRepo, status) // best-effort: the provisioning error is the primary signal
		return status, fmt.Errorf("put secret %s: %w", TelemetrySecretToken, err)
	}
	status.SecretsProvisioned = []string{TelemetrySecretToken}

	// Step 3: provision the variables (create, fall back to update on conflict).
	vars := map[string]string{
		TelemetryVarURL: s.publicURL,
		TelemetryVarOrg: orgID,
	}
	provisionedVars := make([]string, 0, len(vars))
	for name, value := range vars {
		err := s.github.CreateActionsVariable(ctx, apiBase, token, owner, repo, name, value)
		if errors.Is(err, domain.ErrConflict) {
			err = s.github.UpdateActionsVariable(ctx, apiBase, token, owner, repo, name, value)
		}
		if err != nil {
			status.LastError = fmt.Sprintf("provision variable %s: %v", name, err)
			status.VariablesProvisioned = provisionedVars
			_ = s.persistStatus(ctx, orgID, canonicalRepo, status) // best-effort: the provisioning error is the primary signal
			return status, fmt.Errorf("provision variable %s: %w", name, err)
		}
		provisionedVars = append(provisionedVars, name)
	}
	status.VariablesProvisioned = provisionedVars
	status.ProvisionedAt = time.Now().UTC()
	status.LastError = ""
	if err := s.persistStatus(ctx, orgID, canonicalRepo, status); err != nil {
		return status, err
	}
	s.logger.WithFields(logrus.Fields{
		"org_id": orgID,
		"repo":   canonicalRepo,
		"by":     provisionedBy,
	}).Info("telemetry provisioning completed")
	return status, nil
}

// Deprovision removes the provisioned GitHub Actions secret + variables
// (best-effort, collects errors) and clears the persisted status.
func (s *TelemetryProvisioningService) Deprovision(ctx context.Context, orgID, canonicalRepo string) error {
	setting, err := s.repoSettings.Get(ctx, orgID, canonicalRepo)
	if err != nil {
		return err
	}
	if setting.TelemetryProvisioning == nil {
		return nil
	}
	src, err := s.sources.Get(ctx, setting.ForgeSourceID)
	if err != nil {
		return fmt.Errorf("load forge source: %w", err)
	}
	token, err := s.secrets.OpenRaw(domain.SecretScopeOrg, orgID, src.TokenCiphertext)
	if err != nil {
		return fmt.Errorf("open forge token: %w", err)
	}
	owner, repo := splitOwnerRepo(setting.Repo)
	if owner == "" || repo == "" {
		return fmt.Errorf("%w: invalid repo slug %q", domain.ErrValidation, setting.Repo)
	}
	apiBase := src.BaseURL
	status := setting.TelemetryProvisioning

	var errs []string
	for _, name := range status.SecretsProvisioned {
		if err := s.github.DeleteActionsSecret(ctx, apiBase, token, owner, repo, name); err != nil {
			errs = append(errs, fmt.Sprintf("delete secret %s: %v", name, err))
		}
	}
	for _, name := range status.VariablesProvisioned {
		if err := s.github.DeleteActionsVariable(ctx, apiBase, token, owner, repo, name); err != nil {
			errs = append(errs, fmt.Sprintf("delete variable %s: %v", name, err))
		}
	}
	// Clear the persisted status regardless of partial failures.
	if err := s.persistStatus(ctx, orgID, canonicalRepo, nil); err != nil {
		errs = append(errs, fmt.Sprintf("clear status: %v", err))
	}
	if len(errs) > 0 {
		return fmt.Errorf("deprovision: %s", strings.Join(errs, "; "))
	}
	s.logger.WithFields(logrus.Fields{
		"org_id": orgID,
		"repo":   canonicalRepo,
	}).Info("telemetry deprovisioning completed")
	return nil
}

// Status returns the current provisioning status for the repo.
func (s *TelemetryProvisioningService) Status(ctx context.Context, orgID, canonicalRepo string) (*domain.TelemetryProvisioningStatus, error) {
	setting, err := s.repoSettings.Get(ctx, orgID, canonicalRepo)
	if err != nil {
		return nil, err
	}
	return setting.TelemetryProvisioning, nil
}

// GenerateWorkflowSnippet returns a ready-to-commit .github/workflows/dagger-telemetry.yaml.
func (s *TelemetryProvisioningService) GenerateWorkflowSnippet(ctx context.Context, orgID, canonicalRepo string) (string, error) {
	setting, err := s.repoSettings.Get(ctx, orgID, canonicalRepo)
	if err != nil {
		return "", err
	}
	if setting.Mode() != domain.EnrollmentModeTelemetry {
		return "", fmt.Errorf("%w: repo is not in telemetry mode", domain.ErrValidation)
	}
	return fmt.Sprintf(`name: dagger-telemetry
on:
  push:
    branches: [main]
  pull_request:
    branches: [main]
jobs:
  dagger:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - name: Install Dagger CLI
        run: curl -fsSL https://dl.dagger.io/dagger/install.sh | BIN_DIR=/usr/local/bin sh
      - name: Run Dagger pipeline
        env:
          DAGGER_CLOUD_URL: ${{ vars.%s }}
          DAGGER_CLOUD_TOKEN: ${{ secrets.%s }}
          DAGGER_ORG: ${{ vars.%s }}
          _EXPERIMENTAL_DAGGER_RUNNER_HOST: dagger-cloud://self
        run: dagger call -m . <pipeline-target>
`, TelemetryVarURL, TelemetrySecretToken, TelemetryVarOrg), nil
}

// persistStatus writes the provisioning status back to the RepoSetting.
func (s *TelemetryProvisioningService) persistStatus(ctx context.Context, orgID, canonicalRepo string, status *domain.TelemetryProvisioningStatus) error {
	setting, err := s.repoSettings.Get(ctx, orgID, canonicalRepo)
	if err != nil {
		return err
	}
	setting.TelemetryProvisioning = status
	setting.UpdatedAt = time.Now().UTC()
	return s.repoSettings.BatchUpsert(ctx, orgID, []domain.RepoSettingWrite{{Setting: setting}})
}
