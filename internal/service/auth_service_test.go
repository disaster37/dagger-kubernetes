package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

func newAuthForTest(t *testing.T, legacy domain.TokenValidator) (*AuthService, *UserService, *stubUserRepo, *stubGroupRepo) {
	t.Helper()
	urepo := newStubUserRepo()
	grepo := newStubGroupRepo()
	trepo := newStubTokenRepo()
	logger := testLogger()
	usvc := NewUserService(urepo, grepo, logger)
	tsvc := NewTokenService(trepo, logger, nil)
	jwtSvc := NewJWTService([]byte("test-secret-32-bytes-long-enough!!"), 15*time.Minute, 168*time.Hour)
	asvc := NewAuthService(usvc, grepo, tsvc, jwtSvc, legacy, logger)
	return asvc, usvc, urepo, grepo
}

func TestAuthResolveEmpty(t *testing.T) {
	asvc, _, _, _ := newAuthForTest(t, nil)
	if _, err := asvc.Resolve(context.Background(), ""); !errors.Is(err, domain.ErrUnauthenticated) {
		t.Fatalf("empty bearer: %v", err)
	}
}

func TestAuthResolveAPIToken(t *testing.T) {
	asvc, usvc, _, grepo := newAuthForTest(t, nil)
	ctx := context.Background()
	u, _ := usvc.Create(ctx, CreateUserParams{Username: "alice", Password: "password123", Role: domain.RoleUser})
	g := &domain.Group{ID: "g1", Name: "G1", AgentAvailable: true}
	grepo.Create(ctx, g)
	grepo.SetMembers(ctx, g.ID, []string{u.ID})

	plaintext, _, _ := asvc.tokens.Generate(ctx, u.ID)
	id, err := asvc.Resolve(ctx, plaintext)
	if err != nil {
		t.Fatalf("Resolve api token: %v", err)
	}
	if id.UserID != u.ID || id.Method != domain.AuthAPIToken {
		t.Fatalf("identity = %+v", id)
	}
	if len(id.GroupIDs) != 1 || id.GroupIDs[0] != "g1" {
		t.Fatalf("groups = %v", id.GroupIDs)
	}
}

func TestAuthResolveJWT(t *testing.T) {
	asvc, usvc, _, grepo := newAuthForTest(t, nil)
	ctx := context.Background()
	u, _ := usvc.Create(ctx, CreateUserParams{Username: "alice", Password: "password123", Role: domain.RoleAdmin})
	g := &domain.Group{ID: "g1", Name: "G1"}
	grepo.Create(ctx, g)
	grepo.SetMembers(ctx, g.ID, []string{u.ID})

	access, _, _ := asvc.jwt.IssuePair(u, []string{"g1"})
	id, err := asvc.Resolve(ctx, access)
	if err != nil {
		t.Fatalf("Resolve jwt: %v", err)
	}
	if id.UserID != u.ID || id.Method != domain.AuthJWT || !id.IsAdmin() {
		t.Fatalf("identity = %+v", id)
	}
}

func TestAuthResolveLegacy(t *testing.T) {
	legacy := &stubLegacyValidator{valid: map[string]bool{"legacy-token": true}}
	asvc, _, _, _ := newAuthForTest(t, legacy)
	id, err := asvc.Resolve(context.Background(), "legacy-token")
	if err != nil {
		t.Fatalf("Resolve legacy: %v", err)
	}
	if id.UserID != "legacy" || id.Method != domain.AuthLegacyTok || !id.IsAdmin() {
		t.Fatalf("identity = %+v", id)
	}
}

func TestAuthResolveLegacyMiss(t *testing.T) {
	legacy := &stubLegacyValidator{valid: map[string]bool{"legacy-token": true}}
	asvc, _, _, _ := newAuthForTest(t, legacy)
	if _, err := asvc.Resolve(context.Background(), "not-a-token"); !errors.Is(err, domain.ErrUnauthenticated) {
		t.Fatalf("legacy miss: %v", err)
	}
}

func TestAuthResolveDeletedUserJWT(t *testing.T) {
	asvc, usvc, urepo, _ := newAuthForTest(t, nil)
	ctx := context.Background()
	u, _ := usvc.Create(ctx, CreateUserParams{Username: "alice", Password: "password123", Role: domain.RoleUser})
	access, _, _ := asvc.jwt.IssuePair(u, nil)
	// Delete the user; the JWT is still valid cryptographically but the user is gone.
	urepo.Delete(ctx, "", u.ID)
	if _, err := asvc.Resolve(ctx, access); !errors.Is(err, domain.ErrUnauthenticated) {
		t.Fatalf("deleted user jwt: %v", err)
	}
}

func TestAuthResolveOrphanedTokenHash(t *testing.T) {
	asvc, usvc, urepo, _ := newAuthForTest(t, nil)
	ctx := context.Background()
	u, _ := usvc.Create(ctx, CreateUserParams{Username: "alice", Password: "password123", Role: domain.RoleUser})
	plaintext, _, _ := asvc.tokens.Generate(ctx, u.ID)
	// Delete the user but leave the token hash in place (orphaned token).
	urepo.Delete(ctx, "", u.ID)
	if _, err := asvc.Resolve(ctx, plaintext); !errors.Is(err, domain.ErrUnauthenticated) {
		t.Fatalf("orphaned token: %v", err)
	}
}

func TestAuthLogin(t *testing.T) {
	asvc, usvc, _, _ := newAuthForTest(t, nil)
	ctx := context.Background()
	usvc.Create(ctx, CreateUserParams{Username: "alice", Password: "password123", Role: domain.RoleUser})

	access, refresh, u, err := asvc.Login(ctx, "alice", "password123")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if access == "" || refresh == "" || u == nil {
		t.Fatal("bad login result")
	}
	if _, _, _, err := asvc.Login(ctx, "alice", "wrong"); err != domain.ErrInvalidCredential {
		t.Fatalf("login wrong pw: %v", err)
	}
	if _, _, _, err := asvc.Login(ctx, "nobody", "x"); err != domain.ErrInvalidCredential {
		t.Fatalf("login nobody: %v", err)
	}
}

func TestAuthRefresh(t *testing.T) {
	asvc, usvc, _, _ := newAuthForTest(t, nil)
	ctx := context.Background()
	u, _ := usvc.Create(ctx, CreateUserParams{Username: "alice", Password: "password123", Role: domain.RoleUser})
	_, refresh, _, _ := asvc.Login(ctx, "alice", "password123")
	_ = u

	newAccess, newRefresh, err := asvc.Refresh(ctx, refresh)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if newAccess == "" || newRefresh == "" {
		t.Fatal("bad refresh result")
	}
	// Old refresh still cryptographically valid (stateless) but rotation issues new.
	_ = u
	// Bad refresh token.
	if _, _, err := asvc.Refresh(ctx, "not-a-jwt"); !errors.Is(err, domain.ErrUnauthenticated) {
		t.Fatalf("bad refresh: %v", err)
	}
}

func TestAuthResolveDeactivatedUser(t *testing.T) {
	asvc, usvc, urepo, grepo := newAuthForTest(t, nil)
	ctx := context.Background()
	u, _ := usvc.Create(ctx, CreateUserParams{Username: "bob", Password: "password123", Role: domain.RoleUser})
	grepo.memberships["g1"] = map[string]bool{u.ID: true}

	access, _, _, _ := asvc.Login(ctx, "bob", "password123")

	// Deactivate the user.
	now := time.Now()
	dbUser, _ := urepo.Get(ctx, u.ID)
	dbUser.DeactivatedAt = &now
	urepo.users[dbUser.ID] = dbUser

	// Resolve with access JWT should fail.
	if _, err := asvc.Resolve(ctx, access); !errors.Is(err, domain.ErrUnauthenticated) {
		t.Fatalf("resolve deactivated: %v", err)
	}
}

func TestAuthRefreshDeactivated(t *testing.T) {
	asvc, usvc, urepo, _ := newAuthForTest(t, nil)
	ctx := context.Background()
	u, _ := usvc.Create(ctx, CreateUserParams{Username: "carol", Password: "password123", Role: domain.RoleUser})
	_, refresh, _, _ := asvc.Login(ctx, "carol", "password123")

	// Deactivate the user.
	now := time.Now()
	dbUser, _ := urepo.Get(ctx, u.ID)
	dbUser.DeactivatedAt = &now
	urepo.users[dbUser.ID] = dbUser

	// Refresh should fail.
	if _, _, err := asvc.Refresh(ctx, refresh); !errors.Is(err, domain.ErrUnauthenticated) {
		t.Fatalf("refresh deactivated: %v", err)
	}
}

func TestAuthRefreshSessionMaxAge(t *testing.T) {
	asvc, usvc, _, grepo := newAuthForTest(t, nil)
	ctx := context.Background()
	u, _ := usvc.Create(ctx, CreateUserParams{Username: "dave", Password: "password123", Role: domain.RoleUser})
	grepo.memberships["g1"] = map[string]bool{u.ID: true}

	// Set up a revalidator with max age.
	fakeProv := &fakeRevalidateProvider{groups: []string{"g1"}}
	rv := NewOAuthRevalidator(fakeProv, nil, nil, 0, usvc, grepo, testLogger(), OAuthRevalidatorConfig{
		SessionMaxAge: 5 * time.Minute,
	})
	rv.clock = func() time.Time { return time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC) }
	asvc.SetOAuthRevalidator(rv)

	// Login to get a fresh token.
	_, refresh, _, _ := asvc.Login(ctx, "dave", "password123")

	// Simulate an old issued-at by parsing and checking.
	// The refresh was just minted so it should be within max age.
	_, _, err := asvc.Refresh(ctx, refresh)
	if err != nil {
		t.Fatalf("fresh refresh should succeed: %v", err)
	}
}

func TestAuthRefreshRevalidatesOAuth(t *testing.T) {
	asvc, usvc, urepo, grepo := newAuthForTest(t, nil)
	ctx := context.Background()
	u, _ := usvc.Create(ctx, CreateUserParams{Username: "eve", Password: "password123", Role: domain.RoleUser})
	grepo.memberships["g1"] = map[string]bool{u.ID: true}

	// Set up OAuth user with revalidator that returns ErrForbidden.
	fakeProv := &fakeRevalidateProvider{err: domain.ErrForbidden}
	rv := NewOAuthRevalidator(fakeProv, nil, nil, 0, usvc, grepo, testLogger(), OAuthRevalidatorConfig{
		Interval: 5 * time.Minute,
		Grace:    time.Hour,
	})
	rv.clock = func() time.Time { return time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC) }
	asvc.SetOAuthRevalidator(rv)

	// Make the user look like an OAuth user.
	dbUser, _ := urepo.Get(ctx, u.ID)
	dbUser.OAuthProvider = "github"
	dbUser.OAuthTokenCiphertext = "some-ciphertext"
	urepo.users[dbUser.ID] = dbUser

	// Login to get tokens.
	_, refresh, _, _ := asvc.Login(ctx, "eve", "password123")

	// Refresh should trigger revalidation which denies.
	if _, _, err := asvc.Refresh(ctx, refresh); !errors.Is(err, domain.ErrUnauthenticated) {
		t.Fatalf("refresh with revoked OAuth: %v", err)
	}
}

// TestAuthResolveRejectsStaleTokenVersion covers SEC-006 (ADR-045): a session
// JWT minted before a token_version bump stops resolving; a freshly minted
// pair resolves again; API tokens keep their own revocation and ignore the
// bump.
func TestAuthResolveRejectsStaleTokenVersion(t *testing.T) {
	asvc, usvc, _, _ := newAuthForTest(t, nil)
	ctx := context.Background()
	u, err := usvc.Create(ctx, CreateUserParams{Username: "alice", Password: "password123", Role: domain.RoleUser})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	access, _, _ := asvc.jwt.IssuePair(u, nil)
	if _, err := asvc.Resolve(ctx, access); err != nil {
		t.Fatalf("Resolve before bump: %v", err)
	}
	apiToken, _, err := asvc.tokens.Generate(ctx, u.ID)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	if err := usvc.IncrementTokenVersion(ctx, u.ID); err != nil {
		t.Fatalf("IncrementTokenVersion: %v", err)
	}
	if _, err := asvc.Resolve(ctx, access); !errors.Is(err, domain.ErrSessionRevoked) {
		t.Fatalf("stale jwt Resolve = %v, want ErrSessionRevoked", err)
	}
	if _, err := asvc.Resolve(ctx, apiToken); err != nil {
		t.Fatalf("api token Resolve after bump: %v", err)
	}

	fresh, err := usvc.Get(ctx, u.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	access2, _, _ := asvc.jwt.IssuePair(fresh, nil)
	if _, err := asvc.Resolve(ctx, access2); err != nil {
		t.Fatalf("Resolve fresh jwt: %v", err)
	}
}

// TestAuthRefreshRejectsStaleTokenVersion covers SEC-006 (ADR-045) on the
// refresh path: a refresh token minted before the bump cannot rotate, while a
// token from a fresh login can.
func TestAuthRefreshRejectsStaleTokenVersion(t *testing.T) {
	asvc, usvc, _, _ := newAuthForTest(t, nil)
	ctx := context.Background()
	if _, err := usvc.Create(ctx, CreateUserParams{Username: "alice", Password: "password123", Role: domain.RoleUser}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	_, refresh, u, err := asvc.Login(ctx, "alice", "password123")
	if err != nil {
		t.Fatalf("Login: %v", err)
	}

	if err := usvc.IncrementTokenVersion(ctx, u.ID); err != nil {
		t.Fatalf("IncrementTokenVersion: %v", err)
	}
	if _, _, err := asvc.Refresh(ctx, refresh); !errors.Is(err, domain.ErrSessionRevoked) {
		t.Fatalf("stale refresh = %v, want ErrSessionRevoked", err)
	}

	_, refresh2, _, err := asvc.Login(ctx, "alice", "password123")
	if err != nil {
		t.Fatalf("Login after bump: %v", err)
	}
	if _, _, err := asvc.Refresh(ctx, refresh2); err != nil {
		t.Fatalf("fresh refresh: %v", err)
	}
}
