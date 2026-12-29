package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	goauthdomain "github.com/disaster37/go-auth/domain"
	gopassword "github.com/disaster37/go-auth/password"
	"github.com/sirupsen/logrus"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// UserService implements user CRUD and password logic.
type UserService struct {
	orgs   domain.OrgRepository
	users  domain.UserRepository
	groups domain.GroupRepository
	logger *logrus.Logger
}

// NewUserService returns a UserService.
func NewUserService(users domain.UserRepository, groups domain.GroupRepository, logger *logrus.Logger) *UserService {
	return &UserService{users: users, groups: groups, logger: logger}
}

// CreateUserParams is the account-creation payload. ServiceScope, ServiceRepos
// and AssignedOrgID are only meaningful for AccountType service.
type CreateUserParams struct {
	Username      string
	Password      string
	Role          domain.Role
	AccountType   string
	ServiceScope  string
	ServiceRepos  []string
	AssignedOrgID string
}

// Create creates a new account (human by default) with the given credentials,
// role and, for service accounts, scope/repository/org assignment.
//
//nolint:gocritic // CreateUserParams is value-semantic, mirroring the other service inputs
func (s *UserService) Create(ctx context.Context, in CreateUserParams) (*domain.User, error) {
	if err := validateUsername(in.Username); err != nil {
		return nil, err
	}
	if err := validatePassword(in.Password); err != nil {
		return nil, err
	}
	if _, err := domain.ParseRole(string(in.Role)); err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrValidation, err)
	}
	accountType, err := domain.ParseAccountType(in.AccountType)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrValidation, err)
	}
	u := &domain.User{
		ID:            newID(),
		Username:      in.Username,
		Role:          in.Role,
		AssignedOrgID: in.AssignedOrgID,
		ServiceRepos:  append([]string(nil), in.ServiceRepos...),
	}
	if err := applyAccountType(u, &in, accountType); err != nil {
		return nil, err
	}
	if err := u.ValidateAccountShape(); err != nil {
		return nil, err
	}
	if err := s.validateServiceAccountOrg(ctx, u); err != nil {
		return nil, err
	}
	hash, err := hashPassword(in.Password)
	if err != nil {
		return nil, err
	}
	u.PasswordHash = hash
	if err := s.users.Create(ctx, u); err != nil {
		return nil, err
	}
	s.logger.WithFields(logrus.Fields{
		"user_id":      u.ID,
		"username":     u.Username,
		"account_type": u.AccountType,
		"scope":        u.ServiceScope,
	}).Info("user created")

	// Service accounts are bound to exactly one organization and never join a
	// group: skip the bootstrap default-group auto-assign.
	if u.IsServiceAccount() {
		return u, nil
	}

	s.autoAssignDefaultGroup(ctx, u)
	return u, nil
}

// applyAccountType validates the requested account type onto u. A human account
// must not carry service-account fields, and a service account must name a
// valid scope.
func applyAccountType(u *domain.User, in *CreateUserParams, accountType domain.AccountType) error {
	if accountType != domain.AccountTypeService {
		if in.ServiceScope != "" || len(in.ServiceRepos) > 0 || in.AssignedOrgID != "" {
			return fmt.Errorf("%w: human accounts cannot carry a service scope, service repos or an assigned organization", domain.ErrValidation)
		}
		return nil
	}
	if _, err := domain.ParseServiceScope(in.ServiceScope); err != nil {
		return fmt.Errorf("%w: %v", domain.ErrValidation, err)
	}
	u.AccountType = string(domain.AccountTypeService)
	u.ServiceScope = in.ServiceScope
	return nil
}

// validateServiceAccountOrg requires a service account's assigned organization
// to exist; human accounts are skipped.
func (s *UserService) validateServiceAccountOrg(ctx context.Context, u *domain.User) error {
	if !u.IsServiceAccount() {
		return nil
	}
	if s.orgs == nil {
		return fmt.Errorf("%w: organization lookup unavailable", domain.ErrValidation)
	}
	if _, err := s.orgs.Get(ctx, u.AssignedOrgID); err != nil {
		if isNotFound(err) {
			return fmt.Errorf("%w: assigned organization %q does not exist", domain.ErrValidation, u.AssignedOrgID)
		}
		return err
	}
	return nil
}

// autoAssignDefaultGroup adds u to the bootstrap org's default group
// (best-effort: it never blocks user creation).
func (s *UserService) autoAssignDefaultGroup(ctx context.Context, u *domain.User) {
	orgID := s.bootstrapOrgID(ctx)
	g, err := s.groups.GetByName(ctx, orgID, "default")
	if err != nil {
		return
	}
	if orgID == "" {
		_ = addGroupMember(ctx, s.groups, g.ID, u.ID)
		return
	}
	if err := addGroupMember(ctx, s.groups, g.ID, u.ID); err != nil {
		s.logger.WithError(err).WithFields(logrus.Fields{
			"user_id":  u.ID,
			"username": u.Username,
		}).Warn("auto-assign to default group failed")
	}
}

// UpdateServiceAccount re-scopes an existing service account. The account type is
// immutable: converting a human account to a service account (or back) is
// rejected instead of silently changing a live credential's capabilities.
func (s *UserService) UpdateServiceAccount(ctx context.Context, id, scope string, repos []string, orgID string) (*domain.User, error) {
	u, err := s.users.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if !u.IsServiceAccount() {
		return nil, fmt.Errorf("%w: account %s is not a service account", domain.ErrValidation, id)
	}
	if _, err := domain.ParseServiceScope(scope); err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrValidation, err)
	}
	if orgID != "" && orgID != u.AssignedOrgID {
		return nil, fmt.Errorf("%w: a service account cannot be reassigned to another organization", domain.ErrValidation)
	}
	if s.orgs == nil {
		return nil, fmt.Errorf("%w: organization lookup unavailable", domain.ErrValidation)
	}
	if _, err := s.orgs.Get(ctx, u.AssignedOrgID); err != nil {
		return nil, err
	}
	u.ServiceScope = scope
	u.ServiceRepos = append([]string(nil), repos...)
	if err := u.ValidateAccountShape(); err != nil {
		return nil, err
	}
	if err := s.users.Update(ctx, u); err != nil {
		return nil, err
	}
	return u, nil
}

// SetOrgRepository wires organization lookups for default-group assignment.
func (s *UserService) SetOrgRepository(orgs domain.OrgRepository) { s.orgs = orgs }

func (s *UserService) bootstrapOrgID(ctx context.Context) string {
	if s.orgs == nil {
		return ""
	}
	id, err := s.orgs.BootstrapOrgID(ctx)
	if err != nil {
		return ""
	}
	return id
}

// Authenticate validates the username/password and returns the user. It never
// reveals which part failed, and performs a bcrypt comparison even for
// unknown users so timing does not leak username existence (CWE-208).
func (s *UserService) Authenticate(ctx context.Context, username, password string) (*domain.User, error) {
	u, err := s.users.GetByUsername(ctx, username)
	if err != nil {
		if !isNotFound(err) {
			// An operational store failure must not be laundered into a
			// credential failure (which would hide outages and lock users out).
			return nil, fmt.Errorf("load user for authentication: %w", err)
		}
		gopassword.EqualizeTiming(password)
		return nil, domain.ErrInvalidCredential
	}
	if u.PasswordHash == "" || u.AccessBlocked() {
		// A blocked (disabled/deleted/IdP-revoked) account is indistinguishable
		// from an unknown one: generic credential failure, same bcrypt timing.
		gopassword.EqualizeTiming(password)
		return nil, domain.ErrInvalidCredential
	}
	if !gopassword.Verify(u.PasswordHash, password) {
		return nil, domain.ErrInvalidCredential
	}
	return u, nil
}

// Get returns a user by id.
func (s *UserService) Get(ctx context.Context, id string) (*domain.User, error) {
	return s.users.Get(ctx, id)
}

// GetByUsername returns a user by username.
func (s *UserService) GetByUsername(ctx context.Context, username string) (*domain.User, error) {
	return s.users.GetByUsername(ctx, username)
}

// List returns all users.
func (s *UserService) List(ctx context.Context) ([]*domain.User, error) {
	return s.users.List(ctx)
}

// UpdateRole changes a user's role.
func (s *UserService) UpdateRole(ctx context.Context, id string, role domain.Role) (*domain.User, error) {
	if _, err := domain.ParseRole(string(role)); err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrValidation, err)
	}
	u, err := s.users.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	u.Role = role
	if err := s.users.Update(ctx, u); err != nil {
		return nil, err
	}
	return u, nil
}

// Delete soft-deletes a user (tombstone: reserves identity, removes tokens and
// memberships). actorID records the administrator performing the action.
func (s *UserService) Delete(ctx context.Context, actorID, id string) error {
	u, err := s.users.Get(ctx, id)
	if err != nil {
		return err
	}
	if err := s.users.Delete(ctx, actorID, id); err != nil {
		s.logger.WithError(err).WithFields(logrus.Fields{
			"actor_id": actorID,
			"user_id":  id,
		}).Warn("user delete rejected")
		return err
	}
	s.logger.WithFields(logrus.Fields{
		"actor_id": actorID,
		"user_id":  u.ID,
		"username": u.Username,
	}).Info("user soft-deleted")
	return nil
}

// SetState applies an administrator disable/enable/restore lifecycle action.
func (s *UserService) SetState(ctx context.Context, actorID, id string, action domain.UserStateAction) (*domain.User, error) {
	switch action {
	case domain.UserDisable, domain.UserEnable, domain.UserRestore:
	default:
		return nil, fmt.Errorf("invalid action %q: %w", action, domain.ErrValidation)
	}
	u, err := s.users.SetState(ctx, actorID, id, action)
	if err != nil {
		s.logger.WithError(err).WithFields(logrus.Fields{
			"actor_id": actorID,
			"user_id":  id,
			"action":   action,
		}).Warn("user state change rejected")
		return nil, err
	}
	s.logger.WithFields(logrus.Fields{
		"actor_id":    actorID,
		"user_id":     u.ID,
		"action":      action,
		"revision":    u.Revision,
		"disabled_at": u.DisabledAt != nil,
		"deleted_at":  u.DeletedAt != nil,
	}).Info("user state changed")
	return u, nil
}

// CommitOAuth applies a revision-checked atomic OAuth account mutation.
func (s *UserService) CommitOAuth(ctx context.Context, mutation domain.OAuthUserMutation) (*domain.OAuthUserResult, error) {
	if mutation.User == nil {
		return nil, fmt.Errorf("oauth mutation: missing user: %w", domain.ErrValidation)
	}
	switch mutation.Kind {
	case domain.OAuthLoginCommit, domain.OAuthMembershipCommit, domain.OAuthCredentialCommit, domain.OAuthRevocationCommit:
	default:
		return nil, fmt.Errorf("oauth mutation: invalid kind %q: %w", mutation.Kind, domain.ErrValidation)
	}
	return s.users.CommitOAuth(ctx, mutation)
}

// ResetPassword sets a new password for a user (admin-set; no current pw
// check). The password change also bumps token_version (in the same persisted
// update as the new hash) so every outstanding JWT is revoked (ADR-045).
func (s *UserService) ResetPassword(ctx context.Context, id, newPassword string) error {
	if err := validatePassword(newPassword); err != nil {
		return err
	}
	u, err := s.users.Get(ctx, id)
	if err != nil {
		return err
	}
	u.TokenVersion++
	return s.setPassword(ctx, u, newPassword)
}

// ChangePassword verifies the current password before setting a new one. The
// password change also bumps token_version (in the same persisted update as
// the new hash) so every outstanding JWT is revoked (ADR-045). A failed bump
// fails the whole change (the new password is never persisted without it).
func (s *UserService) ChangePassword(ctx context.Context, id, current, newPassword string) error {
	if err := validatePassword(newPassword); err != nil {
		return err
	}
	u, err := s.users.Get(ctx, id)
	if err != nil {
		return err
	}
	if u.PasswordHash == "" || !gopassword.Verify(u.PasswordHash, current) {
		return domain.ErrInvalidCredential
	}
	u.TokenVersion++
	return s.setPassword(ctx, u, newPassword)
}

// IncrementTokenVersion bumps the user's token_version, revoking every JWT
// issued before the bump (logout; ADR-045). API tokens (dct_) are unaffected —
// they carry their own revocation.
func (s *UserService) IncrementTokenVersion(ctx context.Context, id string) error {
	u, err := s.users.Get(ctx, id)
	if err != nil {
		return fmt.Errorf("load user for token version bump: %w", err)
	}
	u.TokenVersion++
	return s.users.Update(ctx, u)
}

// setPassword hashes newPassword and persists it on u.
func (s *UserService) setPassword(ctx context.Context, u *domain.User, newPassword string) error {
	hash, err := hashPassword(newPassword)
	if err != nil {
		return err
	}
	u.PasswordHash = hash
	return s.users.Update(ctx, u)
}

// EnsureOAuthUser returns the existing OAuth user, or creates a new one with a
// unique username (suffixing on collision). The bool is true when a new user
// was created.
func (s *UserService) EnsureOAuthUser(ctx context.Context, provider, oauthID, username string) (*domain.User, bool, error) {
	if existing, err := s.users.GetByOAuth(ctx, provider, oauthID); err == nil {
		if err := oauthExistingBlocked(existing); err != nil {
			return nil, false, err
		}
		return existing, false, nil
	} else if !isNotFound(err) {
		return nil, false, err
	}

	// Pick a unique username (suffix -2, -3, ... on collision).
	candidate := username
	for i := 2; ; i++ {
		_, err := s.users.GetByUsername(ctx, candidate)
		if isNotFound(err) {
			break
		}
		if err != nil {
			return nil, false, err
		}
		if i > 1000 {
			return nil, false, fmt.Errorf("could not find unique username for %s", username)
		}
		candidate = fmt.Sprintf("%s-%d", username, i)
	}

	u := &domain.User{
		ID:            newID(),
		Username:      candidate,
		Role:          domain.RoleUser,
		OAuthProvider: provider,
		OAuthID:       oauthID,
	}
	if err := s.users.Create(ctx, u); err != nil {
		// A concurrent first login may have created the same identity. Re-fetch
		// by provider+subject exactly once (never by username/email) so the
		// loser of the race adopts the winner rather than failing login.
		existing, ferr := s.users.GetByOAuth(ctx, provider, oauthID)
		if ferr == nil {
			if berr := oauthExistingBlocked(existing); berr != nil {
				return nil, false, berr
			}
			return existing, false, nil
		}
		return nil, false, err
	}
	s.logger.WithFields(logrus.Fields{
		"user_id":        u.ID,
		"username":       u.Username,
		"oauth_provider": provider,
	}).Info("oauth user created")
	return u, true, nil
}

// oauthExistingBlocked maps an existing OAuth row to a login decision: a
// disabled or tombstoned account is blocked, while an IdP-deactivated row is
// returned so a fresh, IdP-verified login can clear only the deactivation.
func oauthExistingBlocked(u *domain.User) error {
	if u.DisabledAt != nil || u.DeletedAt != nil {
		return domain.ErrAccountBlocked
	}
	return nil
}

// Count returns the total number of users.
func (s *UserService) Count(ctx context.Context) (int, error) {
	return s.users.Count(ctx)
}

// Update persists a modified user (OAuth credential, OAuth-managed groups,
// deactivation flag). Mirrors UpdateRole's shape.
func (s *UserService) Update(ctx context.Context, u *domain.User) error {
	return s.users.Update(ctx, u)
}

// validateUsername delegates to go-auth's username validator, translating the
// go-auth validation sentinel to the supervisor's domain sentinel while
// preserving the message.
func validateUsername(username string) error {
	return mapValidation(gopassword.ValidateUsername(username))
}

// validatePassword delegates to go-auth's password validator.
func validatePassword(password string) error {
	return mapValidation(gopassword.ValidatePassword(password))
}

// hashPassword returns the bcrypt hash of password.
func hashPassword(password string) (string, error) {
	return gopassword.Hash(password)
}

// mapValidation rewrites a go-auth validation error so errors.Is matches the
// supervisor's domain.ErrValidation, keeping the human-readable prefix.
func mapValidation(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, goauthdomain.ErrValidation) {
		msg := strings.TrimSuffix(err.Error(), goauthdomain.ErrValidation.Error())
		msg = strings.TrimSuffix(msg, ": ")
		return fmt.Errorf("%s: %w", msg, domain.ErrValidation)
	}
	return err
}

func isNotFound(err error) bool {
	return errors.Is(err, domain.ErrNotFound)
}
