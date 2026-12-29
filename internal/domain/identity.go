package domain

import "errors"

// AuthMethod records how an Identity was resolved from a request.
type AuthMethod string

const (
	// AuthJWT is a browser/CLI session JWT.
	AuthJWT AuthMethod = "jwt"
	// AuthAPIToken is a human personal dct_ API token.
	AuthAPIToken AuthMethod = "api_token"
	// AuthServiceAccountToken is a dct_ API token belonging to an explicit
	// least-privilege service account (AccountType "service").
	AuthServiceAccountToken AuthMethod = "service_account_token"
	// AuthEngineToken is a dge_ token: trusted engine pods only.
	AuthEngineToken AuthMethod = "engine_token"
	// AuthRunCredential is a short-lived per-run credential minted for exactly
	// one check/workflow run. Its plaintext is stored hashed server-side and is
	// only ever present in that run's own job environment.
	AuthRunCredential AuthMethod = "run_credential" // #nosec G101 -- auth method name, not a credential
	// AuthLegacyTok is the flat-file legacy token (tokens_file).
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
	// OrgID is set for org-scoped credentials (dge_ engine tokens, per-run
	// credentials and service accounts) and for X-Dagger-Org resolution. Empty
	// means the identity is not org-scoped.
	OrgID string

	// AccountType mirrors User.AccountType ("human" or "service"). Empty is
	// treated as human so pre-upgrade snapshots keep their old behaviour.
	AccountType string
	// ServiceScope is the least-privilege scope of a service account
	// ("ci" or "telemetry").
	ServiceScope string
	// ServiceRepos is the owner/repo allowlist of a telemetry service account.
	ServiceRepos []string

	// RunID is the check/workflow run a per-run credential was minted for.
	RunID string
	// RunKind is the per-run credential kind ("check" or "workflow").
	RunKind string
	// Repo is the owner/repo the credential is scoped to (resolver-level fork
	// scoping).
	Repo string
	// IsForkRun marks a per-run credential minted for a fork pull request.
	IsForkRun bool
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

// IsMachineCredential reports whether the identity is a non-human credential:
// an engine token, a per-run credential, a service-account API token, or a JWT
// session belonging to a service account. Machine credentials are subject to
// the deny-default route allowlists and can never approve, rerun or delete
// runs.
func (i *Identity) IsMachineCredential() bool {
	if i == nil {
		return false
	}
	switch i.Method {
	case AuthEngineToken, AuthRunCredential, AuthServiceAccountToken:
		return true
	}
	return i.AccountType == string(AccountTypeService)
}

// IsServiceAccount reports whether the identity belongs to a service account.
func (i *Identity) IsServiceAccount() bool {
	return i != nil && i.AccountType == string(AccountTypeService)
}

// HasServiceRepo reports whether repo is in the identity's service repo
// allowlist. Comparison is case-insensitive on the owner/repo slug.
func (i *Identity) HasServiceRepo(repo string) bool {
	if i == nil || repo == "" {
		return false
	}
	for _, allowed := range i.ServiceRepos {
		if EqualRepoSlug(allowed, repo) {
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
	// ErrCredentialRouteDenied is returned when a machine credential reaches a
	// route outside its deny-default allowlist. It maps to 403, never 401: the
	// credential is valid, it is simply not permitted here.
	ErrCredentialRouteDenied = errors.New("credential not permitted on this route")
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
