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

// engineTokenSubjectPrefix is the synthetic token subject of a dge_ engine
// token: the token belongs to an organization's engine fleet, not a user.
const engineTokenSubjectPrefix = "engine:"

// OrgMembershipChecker re-checks organization membership at resolve time. A
// service account pinned to an organization loses access the moment its
// membership is removed.
type OrgMembershipChecker interface {
	IsOrgMember(ctx context.Context, orgID, userID string) (bool, error)
}

// AuthService resolves bearer tokens to identities and handles login/refresh.
type AuthService struct {
	users       *UserService
	groups      domain.GroupRepository
	orgs        domain.OrgRepository
	tokens      *TokenService
	jwt         *JWTService
	legacy      domain.TokenValidator // nil when no tokens_file
	logger      *logrus.Logger
	revalidator *OAuthRevalidator // nil = revalidation disabled
	// scoped resolves short-lived per-run credentials (nil = disabled).
	scoped domain.ScopedCredentialRepository
	// membership re-checks org membership for service accounts (nil = deny).
	membership OrgMembershipChecker
}

// NewAuthService returns an AuthService. legacy may be nil when no tokens_file
// is configured.
func NewAuthService(
	users *UserService,
	groups domain.GroupRepository,
	tokens *TokenService,
	jwtSvc *JWTService,
	legacy domain.TokenValidator,
	logger *logrus.Logger,
) *AuthService {
	return &AuthService{
		users:  users,
		groups: groups,
		tokens: tokens,
		jwt:    jwtSvc,
		legacy: legacy,
		logger: logger,
	}
}

// SetOrgRepository wires organization lookups for org-scoped credentials.
func (a *AuthService) SetOrgRepository(orgs domain.OrgRepository) { a.orgs = orgs }

// SetScopedCredentialRepository wires the per-run credential store. Without it
// per-run credentials never resolve.
func (a *AuthService) SetScopedCredentialRepository(repo domain.ScopedCredentialRepository) {
	a.scoped = repo
}

// SetOrgMembership wires the membership re-check used by service accounts.
// Without it, service-account resolution fails closed.
func (a *AuthService) SetOrgMembership(checker OrgMembershipChecker) { a.membership = checker }

// SetOAuthRevalidator wires the OAuth membership revalidator. nil (default)
// disables revalidation; only wired when OAuth is the configured provider.
func (a *AuthService) SetOAuthRevalidator(r *OAuthRevalidator) { a.revalidator = r }

// Resolve maps a bearer token to an Identity. Resolution order:
//  1. empty bearer -> ErrUnauthenticated
//  2. dct_ prefix -> API token (human or service account)
//  3. dge_ prefix -> engine token (trusted engine pods only)
//  4. no known prefix -> per-run credential hash lookup
//  5. JWT access token
//  6. legacy flat-file fallback
//
// Prefix branches return immediately on failure so a malformed dct_/dge_
// bearer never falls through to another method. A dag_ bearer (removed org
// token, SEC-001) matches no branch and fails closed.
func (a *AuthService) Resolve(ctx context.Context, bearer string) (*domain.Identity, error) {
	if bearer == "" {
		return nil, domain.ErrUnauthenticated
	}

	if strings.HasPrefix(bearer, "dct_") {
		tok, err := a.tokens.Validate(ctx, bearer)
		if err != nil {
			a.logger.WithError(err).Debug("api token validate failed")
			return nil, domain.ErrUnauthenticated
		}
		return a.identityForUser(ctx, tok.UserID, domain.AuthAPIToken, 0)
	}

	if strings.HasPrefix(bearer, "dge_") {
		return a.resolveEngineToken(ctx, bearer)
	}

	// Per-run credentials carry no prefix. A JWT is dot-separated, so the
	// store lookup is skipped for anything that looks like one.
	if !strings.Contains(bearer, ".") {
		if id, err := a.resolveScopedCredential(ctx, bearer); err != nil {
			return nil, err
		} else if id != nil {
			return id, nil
		}
	}

	if claims, err := a.jwt.ParseAccess(bearer); err == nil {
		return a.identityForUser(ctx, claims.UserID, domain.AuthJWT, claims.TokenVersion)
	}

	if a.legacy != nil {
		if _, err := a.legacy.ValidateToken(bearer); err == nil {
			return &domain.Identity{
				UserID:   "legacy",
				Username: "legacy",
				Role:     domain.RoleAdmin,
				Method:   domain.AuthLegacyTok,
			}, nil
		}
	}

	a.logger.Debug("unauthenticated: no matching credential")
	return nil, domain.ErrUnauthenticated
}

// resolveEngineToken maps a dge_ engine token to an org-scoped engine identity.
// Engine tokens belong to an organization's trusted engine fleet: they carry an
// OrgID but no user, and their route allowlist is limited to the engine cache
// and OTLP ingest endpoints.
func (a *AuthService) resolveEngineToken(ctx context.Context, bearer string) (*domain.Identity, error) {
	tok, err := a.tokens.Validate(ctx, bearer)
	if err != nil {
		a.logger.WithError(err).Debug("engine token validate failed")
		return nil, domain.ErrUnauthenticated
	}
	orgID, found := strings.CutPrefix(tok.UserID, engineTokenSubjectPrefix)
	if !found || orgID == "" || a.orgs == nil {
		return nil, domain.ErrUnauthenticated
	}
	org, err := a.orgs.Get(ctx, orgID)
	if err != nil {
		return nil, domain.ErrUnauthenticated
	}
	return &domain.Identity{
		Username: fmt.Sprintf("%s%s", engineTokenSubjectPrefix, org.Name),
		Role:     domain.RoleUser,
		Method:   domain.AuthEngineToken,
		OrgID:    org.ID,
		Repo:     "",
	}, nil
}

// resolveScopedCredential looks up a per-run credential by hash. Unknown or
// expired credentials return (nil, nil) so the caller can continue down the
// chain; an operational store failure is propagated.
func (a *AuthService) resolveScopedCredential(ctx context.Context, bearer string) (*domain.Identity, error) {
	if a.scoped == nil {
		return nil, nil
	}
	cred, err := a.scoped.GetByHash(ctx, HashRunCredential(bearer))
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("resolve run credential: %w", err)
	}
	return &domain.Identity{
		Username:  fmt.Sprintf("run:%s", cred.RunID),
		Role:      domain.RoleUser,
		Method:    domain.AuthRunCredential,
		OrgID:     cred.OrgID,
		RunID:     cred.RunID,
		RunKind:   cred.Kind,
		Repo:      cred.Repo,
		IsForkRun: cred.IsFork,
	}, nil
}

// identityForUser loads a fresh user + group membership from the DB (claims
// can be stale) and builds the Identity. A missing user yields
// ErrUnauthenticated. For OAuth users, IdP revalidation is enforced.
//
// tokenVersion is the version carried by a JWT claim and is enforced only for
// method == AuthJWT: a mismatch with the stored user.TokenVersion means the
// token was minted before the last logout/password change (ADR-045) and yields
// ErrSessionRevoked. API tokens and other methods pass 0 (no check).
func (a *AuthService) identityForUser(ctx context.Context, userID string, method domain.AuthMethod, tokenVersion int) (*domain.Identity, error) {
	u, err := a.users.Get(ctx, userID)
	if err != nil {
		if !isNotFound(err) {
			// Operational store failure: propagate so the handler can return
			// 500/503 rather than a misleading unauthenticated result.
			return nil, fmt.Errorf("resolve user %s: %w", userID, err)
		}
		a.logger.WithError(err).Debug("resolved user missing")
		return nil, domain.ErrUnauthenticated
	}
	if u.AccessBlocked() {
		a.logger.WithField("user_id", u.ID).Debug("resolved user is disabled/deleted/deactivated")
		return nil, domain.ErrUnauthenticated
	}
	if method == domain.AuthJWT && u.TokenVersion != tokenVersion {
		a.logger.WithFields(logrus.Fields{
			"user_id":       u.ID,
			"token_version": u.TokenVersion,
			"claim_version": tokenVersion,
		}).Debug("stale jwt token version; session revoked")
		return nil, domain.ErrSessionRevoked
	}
	if u.IsServiceAccount() {
		return a.serviceAccountIdentity(ctx, u, method)
	}
	gids, err := a.loadAuthorizedGroups(ctx, u)
	if err != nil {
		return nil, err
	}
	return &domain.Identity{
		UserID:   u.ID,
		Username: u.Username,
		Role:     u.Role,
		GroupIDs: gids,
		Method:   method,
	}, nil
}

// serviceAccountIdentity builds the identity of an explicit least-privilege
// service account. ResolveForIdentity pins id.OrgID without a membership check,
// so membership is re-checked here: removing the account from its assigned
// organization revokes access immediately. Every failure is a deny.
func (a *AuthService) serviceAccountIdentity(ctx context.Context, u *domain.User, method domain.AuthMethod) (*domain.Identity, error) {
	if u.AssignedOrgID == "" || a.orgs == nil || a.membership == nil {
		a.logger.WithField("user_id", u.ID).Warn("service account has no assigned organization or resolver")
		return nil, domain.ErrUnauthenticated
	}
	if _, err := domain.ParseServiceScope(u.ServiceScope); err != nil {
		a.logger.WithError(err).WithField("user_id", u.ID).Warn("service account has an invalid scope")
		return nil, domain.ErrUnauthenticated
	}
	org, err := a.orgs.Get(ctx, u.AssignedOrgID)
	if err != nil {
		a.logger.WithError(err).WithField("user_id", u.ID).Debug("service account organization missing")
		return nil, domain.ErrUnauthenticated
	}
	member, err := a.membership.IsOrgMember(ctx, org.ID, u.ID)
	if err != nil {
		return nil, fmt.Errorf("service account membership %s: %w", u.ID, err)
	}
	if !member {
		a.logger.WithFields(logrus.Fields{
			"user_id": u.ID,
			"org_id":  org.ID,
		}).Debug("service account is no longer an organization member")
		return nil, domain.ErrUnauthenticated
	}
	// Scope enforcement is flag-based, so a JWT session of a service account
	// carries the same flags and is restricted to the self-service allowlist.
	resolved := method
	if method == domain.AuthAPIToken {
		resolved = domain.AuthServiceAccountToken
	}
	return &domain.Identity{
		UserID:       u.ID,
		Username:     u.Username,
		Role:         u.Role,
		Method:       resolved,
		OrgID:        org.ID,
		AccountType:  u.AccountType,
		ServiceScope: u.ServiceScope,
		ServiceRepos: append([]string(nil), u.ServiceRepos...),
	}, nil
}

// loadAuthorizedGroups returns the user's current effective supervisor group
// IDs, enforcing deactivation and (for OAuth users) IdP revalidation. A
// non-nil error means DENY (unauthenticated).
func (a *AuthService) loadAuthorizedGroups(ctx context.Context, u *domain.User) ([]string, error) {
	if u.AccessBlocked() {
		a.logger.WithField("user_id", u.ID).Debug("user disabled/deleted/deactivated; access denied")
		return nil, domain.ErrUnauthenticated
	}
	if u.OAuthProvider != "" && a.revalidator != nil {
		gids, err := a.revalidator.Check(ctx, u)
		if err != nil {
			// Denials map to unauthenticated; operational failures propagate.
			if errors.Is(err, domain.ErrUnauthenticated) || errors.Is(err, domain.ErrSessionRevoked) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				a.logger.WithError(err).WithFields(logrus.Fields{
					"user_id": u.ID, "oauth_provider": u.OAuthProvider,
				}).Warn("oauth revalidation denied")
				return nil, domain.ErrUnauthenticated
			}
			return nil, fmt.Errorf("oauth revalidation: %w", err)
		}
		return gids, nil
	}
	gids, err := a.groups.GroupsForUser(ctx, u.ID)
	if err != nil {
		if isNotFound(err) {
			return nil, domain.ErrUnauthenticated
		}
		// Never collapse an operational membership failure into a successful
		// empty membership (which would silently drop group authorization).
		return nil, fmt.Errorf("load groups for %s: %w", u.ID, err)
	}
	return groupIDs(gids), nil
}

// Login authenticates a user and issues a fresh JWT pair.
func (a *AuthService) Login(ctx context.Context, username, password string) (access, refresh string, u *domain.User, err error) {
	u, err = a.users.Authenticate(ctx, username, password)
	if err != nil {
		a.logger.WithField("username", username).Debug("login failed")
		return "", "", nil, err
	}
	gids, _ := a.groups.GroupsForUser(ctx, u.ID)
	access, refresh, err = a.jwt.IssuePair(u, groupIDs(gids))
	if err != nil {
		return "", "", nil, err
	}
	a.logger.WithField("username", username).Info("login succeeded")
	return access, refresh, u, nil
}

// Refresh validates a refresh token, reloads the user, enforces session max age
// (for OAuth users), revalidates IdP membership, and issues a new pair
// (rotation).
func (a *AuthService) Refresh(ctx context.Context, refreshToken string) (access, refresh string, err error) {
	claims, err := a.jwt.ParseRefresh(refreshToken)
	if err != nil {
		return "", "", domain.ErrUnauthenticated
	}
	u, err := a.users.Get(ctx, claims.UserID)
	if err != nil {
		if !isNotFound(err) {
			return "", "", fmt.Errorf("refresh load user: %w", err)
		}
		return "", "", domain.ErrUnauthenticated
	}
	if u.AccessBlocked() {
		return "", "", domain.ErrUnauthenticated
	}

	// Reject refresh tokens minted before the last logout/password change
	// (ADR-045): the refresh path is a session too.
	if claims.TokenVersion != u.TokenVersion {
		a.logger.WithFields(logrus.Fields{
			"user_id":       u.ID,
			"token_version": u.TokenVersion,
			"claim_version": claims.TokenVersion,
		}).Debug("stale refresh token version; session revoked")
		return "", "", domain.ErrSessionRevoked
	}

	// Session max-age backstop for OAuth users.
	if a.revalidator != nil && u.OAuthProvider != "" {
		if maxAge := a.revalidator.SessionMaxAge(); maxAge > 0 {
			if age := time.Since(claims.IssuedAt.Time); age > maxAge {
				a.logger.WithFields(logrus.Fields{
					"user_id": u.ID, "age": age, "max_age": maxAge,
				}).Warn("oauth session exceeded max age; re-login required")
				return "", "", domain.ErrSessionRevoked
			}
		}
	}

	gids, err := a.loadAuthorizedGroups(ctx, u)
	if err != nil {
		return "", "", err
	}
	// Post-revalidation fresh read: a concurrent ban or token-version bump
	// (from a race or another pod) must not be overwritten by a new pair
	// minted from the stale snapshot.
	fresh, err := a.users.Get(ctx, claims.UserID)
	if err != nil {
		if isNotFound(err) {
			return "", "", domain.ErrUnauthenticated
		}
		return "", "", fmt.Errorf("refresh reload user: %w", err)
	}
	if fresh.AccessBlocked() || fresh.TokenVersion != claims.TokenVersion {
		a.logger.WithField("user_id", fresh.ID).Debug("session changed during refresh; refusing new pair")
		return "", "", domain.ErrSessionRevoked
	}
	return a.jwt.IssuePair(fresh, gids)
}

func groupIDs(gs []*domain.Group) []string {
	if len(gs) == 0 {
		return nil
	}
	out := make([]string, 0, len(gs))
	for _, g := range gs {
		out = append(out, g.ID)
	}
	return out
}
