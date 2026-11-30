package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// ForgeService manages forge integrations and their encrypted credentials.
type ForgeService struct {
	sources       domain.ForgeSourceRepository
	secrets       *SecretService
	providers     map[domain.ForgeKind]domain.ForgeProvider
	accounts      domain.GitHubAccountSourceRepository
	repoSettings  domain.RepoSettingRepository
	publicURL     string
	defaultEvents domain.RepoTriggerDefaults
	// webhookBridgeURL is the org-channel template ("" = direct per-repo hooks).
	webhookBridgeURL string
	// orgNameResolver fills the {org} placeholder for the bridge template.
	orgNameResolver func(ctx context.Context, orgID string) (string, error)
	logger          *logrus.Logger
}

// NewForgeService returns a ForgeService.
func NewForgeService(sources domain.ForgeSourceRepository, secrets *SecretService, providers []domain.ForgeProvider, publicURL string, logger *logrus.Logger) *ForgeService {
	m := make(map[domain.ForgeKind]domain.ForgeProvider, len(providers))
	for _, p := range providers {
		m[p.Kind()] = p
	}
	return &ForgeService{sources: sources, secrets: secrets, providers: m, publicURL: strings.TrimSuffix(publicURL, "/"), logger: logger}
}

// WithGitHubSync enables the account-source + repo-setting mirroring used by
// the Cloud CLI integration model.
func (s *ForgeService) WithGitHubSync(accounts domain.GitHubAccountSourceRepository, repoSettings domain.RepoSettingRepository) *ForgeService {
	s.accounts = accounts
	s.repoSettings = repoSettings
	return s
}

// WithDefaultGitHubEvents sets the trigger defaults applied to the RepoSetting
// materialized alongside a new GitHub source (forge.github.default_events).
func (s *ForgeService) WithDefaultGitHubEvents(d domain.RepoTriggerDefaults) *ForgeService {
	s.defaultEvents = d
	return s
}

// WithWebhookBridge enables the org-channel bridge template for GitHub
// sources (forge.github.webhook_bridge.url; "" keeps direct per-repo hooks).
func (s *ForgeService) WithWebhookBridge(template string) *ForgeService {
	s.webhookBridgeURL = template
	return s
}

// WithOrgNameResolver supplies the org slug for the {org} bridge placeholder.
func (s *ForgeService) WithOrgNameResolver(fn func(ctx context.Context, orgID string) (string, error)) *ForgeService {
	s.orgNameResolver = fn
	return s
}

// desiredWebhookURL resolves the callback a new source registers.
func (s *ForgeService) desiredWebhookURL(ctx context.Context, orgID string, provider domain.ForgeKind, id string) (string, error) {
	if provider != domain.ForgeGitHub || s.webhookBridgeURL == "" {
		return fmt.Sprintf("%s/v1/webhooks/%s/%s", s.publicURL, provider, id), nil
	}
	orgName := ""
	if s.orgNameResolver != nil {
		name, err := s.orgNameResolver(ctx, orgID)
		if err != nil {
			return "", fmt.Errorf("resolve org name for webhook bridge: %w", err)
		}
		orgName = name
	}
	return domain.ExpandWebhookBridgeURL(s.webhookBridgeURL, orgID, orgName)
}

// orgBridgeSecret reveals the org-global secret when bridge mode applies.
func (s *ForgeService) orgBridgeSecret(ctx context.Context, orgID string) (string, error) {
	if s.webhookBridgeURL == "" {
		return "", nil
	}
	if s.secrets == nil {
		return "", fmt.Errorf("%w: secret storage is not configured", domain.ErrValidation)
	}
	secret, err := s.secrets.Reveal(ctx, domain.SecretScopeGitHubOrgWebhook, orgID, domain.GitHubOrgWebhookSecretName)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return "", domain.ErrGitHubOrgWebhookSecretMissing
		}
		return "", err
	}
	return secret, nil
}

// ForgeSourceInput is the create/update payload.
type ForgeSourceInput struct {
	ID            string
	OrgID         string
	ProjectID     string
	Provider      domain.ForgeKind
	BaseURL       string
	Repo          string
	Token         string
	WebhookSecret string
}

// CreateSource seals credentials, stores the source, and registers a webhook.
//
//nolint:gocyclo // create + GitHub sync branches
func (s *ForgeService) CreateSource(ctx context.Context, in *ForgeSourceInput) (*domain.ForgeSource, error) {
	if in.OrgID == "" || in.Repo == "" {
		return nil, fmt.Errorf("%w: org and repo are required", domain.ErrValidation)
	}
	if _, ok := s.providers[in.Provider]; !ok {
		return nil, fmt.Errorf("%w: unsupported forge %q", domain.ErrValidation, in.Provider)
	}
	id := in.ID
	if id == "" {
		id = fmt.Sprintf("%s-%s", in.Provider, strings.ReplaceAll(in.Repo, "/", "-"))
	}
	repo := in.Repo
	if in.Provider == domain.ForgeGitHub {
		repo = repoTail(in.Repo)
	}
	baseURL := in.BaseURL
	accountBase := baseURL
	if in.Provider == domain.ForgeGitHub && accountBase == "" {
		accountBase = "https://api.github.com"
	}
	bridge := in.Provider == domain.ForgeGitHub && s.webhookBridgeURL != ""
	var bridgeSecret string
	if bridge {
		// Fail closed before any source/account write when the org secret is
		// not generated yet. The UI shows it only on explicit generate/rotate.
		var berr error
		bridgeSecret, berr = s.orgBridgeSecret(ctx, in.OrgID)
		if berr != nil {
			return nil, berr
		}
	}
	callback, err := s.desiredWebhookURL(ctx, in.OrgID, in.Provider, id)
	if err != nil {
		return nil, err
	}
	tokenCT, err := s.secrets.SealRaw(domain.SecretScopeOrg, in.OrgID, in.Token)
	if err != nil {
		return nil, err
	}
	var acct *domain.GitHubAccountSource
	if in.Provider == domain.ForgeGitHub && in.Token != "" && s.accounts != nil {
		owner, _ := splitOwnerRepo(repo)
		if owner != "" {
			acct, err = s.upsertAccountForSource(ctx, in.OrgID, accountBase, owner, in.Token)
			if err != nil {
				return nil, err
			}
		}
	}
	// Registering a webhook with an empty secret makes the forge send unsigned
	// deliveries, which fail closed on verification. Auto-generate one so the
	// remote webhook and the sealed value always agree. In bridge mode the
	// single org-global secret is used and no per-source secret is stored.
	var webhookSecret, secretCT string
	if bridge {
		webhookSecret = bridgeSecret
	} else {
		webhookSecret = in.WebhookSecret
		if webhookSecret == "" {
			webhookSecret, err = forgeRandomHex(32)
			if err != nil {
				return nil, fmt.Errorf("generate webhook secret: %w", err)
			}
			s.logger.WithField("source_id", id).Info("generated webhook secret for forge source")
		}
		secretCT, err = s.secrets.SealRaw(domain.SecretScopeOrg, in.OrgID, webhookSecret)
		if err != nil {
			return nil, err
		}
	}
	now := time.Now().UTC()
	src := &domain.ForgeSource{
		ID: id, OrgID: in.OrgID, ProjectID: in.ProjectID, Provider: in.Provider,
		BaseURL: baseURL, Repo: repo, TokenCiphertext: tokenCT,
		WebhookSecretCiphertext: secretCT, CreatedAt: now, UpdatedAt: now,
	}
	if acct != nil {
		src.AccountSourceID = acct.ID
	}
	if err := s.sources.Upsert(ctx, src); err != nil {
		return nil, err
	}
	if acct != nil && s.repoSettings != nil {
		canonical := domain.CanonicalForgeRepo(domain.ForgeGitHub, accountBase, repo)
		setting := &domain.RepoSetting{
			OrgID: in.OrgID, Repo: canonical, Provider: domain.ForgeGitHub,
			SourceID: acct.ID, ForgeSourceID: id,
			RunChecksOnDefaultBranch: s.defaultEvents.DefaultBranch,
			RunChecksOnPullRequest:   s.defaultEvents.PullRequest,
			RunChecksOnBranchPush:    s.defaultEvents.BranchPush,
			CreatedAt:                now, UpdatedAt: now,
		}
		if existing, err := s.repoSettings.Get(ctx, in.OrgID, canonical); err == nil {
			setting.CreatedAt = existing.CreatedAt
			setting.ClaimedByUserID = existing.ClaimedByUserID
		}
		if err := s.repoSettings.BatchUpsert(ctx, in.OrgID, []domain.RepoSettingWrite{{Setting: setting}}); err != nil {
			return nil, err
		}
	}
	// Clear any stale direct-mode hook with the same callback URL before
	// registering. Bridge mode must never suffix-clean: every repo of the org
	// shares one channel URL.
	if !bridge {
		if err := s.providers[in.Provider].DeleteWebhook(ctx, src, in.Token, ""); err != nil {
			s.logger.WithError(err).WithField("source_id", id).Warn("forge webhook pre-clean failed")
		}
	}
	if hookID, err := s.providers[in.Provider].RegisterWebhook(ctx, src, in.Token, callback, webhookSecret); err != nil {
		s.logger.WithError(err).WithField("source_id", id).Warn("forge webhook registration failed")
	} else {
		src.WebhookID = hookID
		src.WebhookCallbackURL = callback
		if err := s.sources.Upsert(ctx, src); err != nil {
			s.logger.WithError(err).WithField("source_id", id).Warn("forge webhook id persist failed; reconciler will backfill")
		}
	}
	return src, nil
}

// forgeRandomHex returns n random bytes hex-encoded.
func forgeRandomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// upsertAccountForSource mirrors a per-repo GitHub PAT into the parent
// org-account model so CLI integration/checks commands see it.
func (s *ForgeService) upsertAccountForSource(ctx context.Context, orgID, baseURL, owner, token string) (*domain.GitHubAccountSource, error) {
	acctID := domain.GitHubAccountSourceID(orgID, baseURL, owner)
	scopeID, err := domain.GitHubOrgAccountScopeID(orgID, acctID)
	if err != nil {
		return nil, err
	}
	ct, err := s.secrets.SealRaw(domain.SecretScopeGitHubOrgAccount, scopeID, token)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	acct := &domain.GitHubAccountSource{
		ID: acctID, OrgID: orgID, Owner: owner, OwnerType: "PAT", BaseURL: baseURL,
		TokenCiphertext: ct, Status: domain.GitHubConnectionActive, CreatedAt: now, UpdatedAt: now,
	}
	if existing, err := s.accounts.Get(ctx, acctID); err == nil {
		acct.CreatedAt = existing.CreatedAt
		acct.ConnectedByUserID = existing.ConnectedByUserID
	}
	if err := s.accounts.Upsert(ctx, acct); err != nil {
		return nil, err
	}
	return acct, nil
}

// List returns an org's forge sources.
func (s *ForgeService) List(ctx context.Context, orgID string) ([]*domain.ForgeSource, error) {
	return s.sources.ListByOrg(ctx, orgID)
}

// Delete removes a source and best-effort removes its remote webhook.
func (s *ForgeService) Delete(ctx context.Context, id string) error {
	src, err := s.sources.Get(ctx, id)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			// Already gone: keep delete idempotent (nothing to clean up).
			return nil
		}
		return err
	}
	if p, ok := s.providers[src.Provider]; ok {
		webhookID := ""
		skip := false
		if s.webhookBridgeURL != "" && src.Provider == domain.ForgeGitHub {
			// Every repo of an org shares the bridge channel URL; deleting by
			// suffix would remove other repos' hooks. Use the stored id only.
			webhookID = src.WebhookID
			skip = webhookID == ""
		}
		if !skip {
			token, err := s.secrets.OpenRaw(domain.SecretScopeOrg, src.OrgID, src.TokenCiphertext)
			if err != nil {
				s.logger.WithError(err).WithField("source_id", id).Warn("forge webhook cleanup failed")
			} else if err := p.DeleteWebhook(ctx, src, token, webhookID); err != nil {
				s.logger.WithError(err).WithField("source_id", id).Warn("forge webhook cleanup failed")
			}
		}
	}
	if s.repoSettings != nil {
		settings, err := s.repoSettings.ListBySource(ctx, id)
		if err != nil {
			return err
		}
		for _, setting := range settings {
			if setting.ForgeSourceID != id {
				continue
			}
			if err := s.repoSettings.Delete(ctx, setting.OrgID, setting.Repo, id); err != nil && !errors.Is(err, domain.ErrNotFound) {
				return err
			}
		}
	}
	return s.sources.Delete(ctx, id)
}
