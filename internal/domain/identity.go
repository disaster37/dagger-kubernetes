package domain

import "errors"

// AuthMethod records how an Identity was resolved from a request.
type AuthMethod string

const (
	AuthJWT       AuthMethod = "jwt"
	AuthAPIToken  AuthMethod = "api_token"
	AuthLegacyTok AuthMethod = "legacy_token"
)

// Identity is the resolved principal for an incoming request. GroupIDs are
// re-fetched from the DB at resolve time (JWT claims can be stale).
type Identity struct {
	UserID   string
	Username string
	Role     Role
	GroupIDs []string
	Method   AuthMethod
	// OrgID is set for org-scoped dag_<org>_ tokens (and X-Dagger-Org
	// resolution). Empty means the identity is not org-scoped.
	OrgID string
}

// IsAdmin reports whether the identity has the admin role (which bypasses
// quota and visibility checks).
func (i *Identity) IsAdmin() bool {
	return i != nil && i.Role == RoleAdmin
}

// HasGroup reports whether the identity belongs to the given group.
func (i *Identity) HasGroup(groupID string) bool {
	if i == nil || groupID == "" {
		return false
	}
	for _, g := range i.GroupIDs {
		if g == groupID {
			return true
		}
	}
	return false
}

// Sentinel errors matched with errors.Is in handlers/services.
var (
	ErrUnauthenticated     = errors.New("unauthenticated")
	ErrForbidden           = errors.New("forbidden")
	ErrNoGroups            = errors.New("user is not a member of any group")
	ErrAgentUnavailable    = errors.New("engines not available for any of the user's groups")
	ErrQuotaExhausted      = errors.New("group runner session quota exhausted")
	ErrTokenExists         = errors.New("api token already exists")
	ErrNotFound            = errors.New("not found")
	ErrInvalidCredential   = errors.New("invalid credentials")
	ErrValidation          = errors.New("validation error")
	ErrTokenNotRecoverable = errors.New("api token not recoverable")
	ErrNotLeader           = errors.New("not the raft leader")
	ErrConflict            = errors.New("resource already exists")
	ErrRaftTimeout         = errors.New("raft apply timeout")
	// Membership-operation sentinels mirrored from go-raft so services and
	// handlers can classify removal/reaping failures without importing the
	// library. They describe fail-closed refusals, never partial success.
	ErrCommittedConfigurationUnavailable = errors.New("raft committed configuration unavailable")
	ErrNotDesiredLeader                  = errors.New("raft leader is not in the desired peer set")
	ErrSelfRemovalForbidden              = errors.New("raft must not remove itself")
	ErrDesiredServerRemoval              = errors.New("raft refuses to remove a desired server")
	ErrRemovalTargetNotCaughtUp          = errors.New("raft removal target did not catch up to its committed removal")
	// ErrSessionRevoked indicates IdP revalidation determined the principal is no
	// longer authorized (removed from allowed groups, or deleted from the IdP).
	// Handlers map it to 401 with a distinct message so the SPA can force re-login.
	ErrSessionRevoked = errors.New("authorization revoked by identity provider")
)
