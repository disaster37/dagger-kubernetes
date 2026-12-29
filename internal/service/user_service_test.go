package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	gopassword "github.com/disaster37/go-auth/password"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

func newUserService(t *testing.T) *UserService {
	t.Helper()
	r := newServiceDB(t)
	svc := NewUserService(r.users, r.groups, testLogger())
	return svc
}

func TestUserServiceCreateAndAuthenticate(t *testing.T) {
	svc := newUserService(t)
	ctx := context.Background()

	u, err := svc.Create(ctx, CreateUserParams{Username: "alice", Password: "password123", Role: domain.RoleUser})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if u.ID == "" || u.Role != domain.RoleUser {
		t.Fatalf("bad user: %+v", u)
	}
	if u.PasswordHash == "" || u.PasswordHash == "password123" {
		t.Fatal("password should be hashed")
	}

	got, err := svc.Authenticate(ctx, "alice", "password123")
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if got.ID != u.ID {
		t.Fatalf("id mismatch")
	}
}

func TestUserServiceAuthenticateFailures(t *testing.T) {
	svc := newUserService(t)
	ctx := context.Background()

	if _, err := svc.Authenticate(ctx, "nobody", "x"); err != domain.ErrInvalidCredential {
		t.Fatalf("unknown user: %v, want ErrInvalidCredential", err)
	}

	svc.Create(ctx, CreateUserParams{Username: "bob", Password: "password123", Role: domain.RoleUser})
	if _, err := svc.Authenticate(ctx, "bob", "wrong"); err != domain.ErrInvalidCredential {
		t.Fatalf("wrong password: %v, want ErrInvalidCredential", err)
	}

	// OAuth user with empty password hash cannot authenticate.
	oauth, _, _ := svc.EnsureOAuthUser(ctx, "github", "1", "ghuser")
	if _, err := svc.Authenticate(ctx, oauth.Username, ""); err != domain.ErrInvalidCredential {
		t.Fatalf("oauth user pw: %v, want ErrInvalidCredential", err)
	}
}

func TestUserServiceValidation(t *testing.T) {
	svc := newUserService(t)
	ctx := context.Background()

	cases := []struct {
		name     string
		username string
		password string
		role     domain.Role
	}{
		{"bad username short", "a", "password123", domain.RoleUser},
		{"bad username chars", "ab cd", "password123", domain.RoleUser},
		{"short password", "alice", "short", domain.RoleUser},
		{"long password", "alice", strings.Repeat("x", gopassword.MaxPasswordLength+1), domain.RoleUser},
		{"bad role", "alice", "password123", "superadmin"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := svc.Create(ctx, CreateUserParams{Username: tc.username, Password: tc.password, Role: tc.role}); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestUserServiceDuplicateUsername(t *testing.T) {
	svc := newUserService(t)
	ctx := context.Background()
	svc.Create(ctx, CreateUserParams{Username: "alice", Password: "password123", Role: domain.RoleUser})
	if _, err := svc.Create(ctx, CreateUserParams{Username: "Alice", Password: "password123", Role: domain.RoleUser}); err == nil {
		t.Fatal("expected duplicate error")
	}
}

func TestUserServiceCRUD(t *testing.T) {
	svc := newUserService(t)
	ctx := context.Background()

	u, _ := svc.Create(ctx, CreateUserParams{Username: "alice", Password: "password123", Role: domain.RoleUser})

	updated, err := svc.UpdateRole(ctx, u.ID, domain.RoleAdmin)
	if err != nil {
		t.Fatalf("UpdateRole: %v", err)
	}
	if updated.Role != domain.RoleAdmin {
		t.Fatalf("role = %s", updated.Role)
	}

	if _, err := svc.UpdateRole(ctx, "nope", domain.RoleAdmin); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("UpdateRole missing: %v", err)
	}

	list, err := svc.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("list = %d", len(list))
	}

	if n, _ := svc.Count(ctx); n != 1 {
		t.Fatalf("count = %d, want 1", n)
	}

	if err := svc.ResetPassword(ctx, u.ID, "newpassword123"); err != nil {
		t.Fatalf("ResetPassword: %v", err)
	}
	if _, err := svc.Authenticate(ctx, "alice", "newpassword123"); err != nil {
		t.Fatalf("Authenticate after reset: %v", err)
	}

	if err := svc.ChangePassword(ctx, u.ID, "newpassword123", "anotherpw1"); err != nil {
		t.Fatalf("ChangePassword: %v", err)
	}
	if _, err := svc.Authenticate(ctx, "alice", "anotherpw1"); err != nil {
		t.Fatalf("Authenticate after change: %v", err)
	}
	if err := svc.ChangePassword(ctx, u.ID, "wrong", "x"); err == nil {
		t.Fatal("ChangePassword with short new pw should fail validation")
	}
	if err := svc.ChangePassword(ctx, u.ID, "wrongcurrent", "tooshort"); err == nil {
		t.Fatal("ChangePassword with short new pw should fail validation")
	}
	if err := svc.ChangePassword(ctx, u.ID, "wrongcurrent", "validnewpassword"); err != domain.ErrInvalidCredential {
		t.Fatalf("ChangePassword wrong current: %v, want ErrInvalidCredential", err)
	}

	// Add a second active administrator so the last-admin guard does not reject
	// the delete (u was promoted above).
	if _, err := svc.Create(ctx, CreateUserParams{Username: "root", Password: "password123", Role: domain.RoleAdmin}); err != nil {
		t.Fatalf("create second admin: %v", err)
	}
	if err := svc.Delete(ctx, "", u.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	deleted, err := svc.Get(ctx, u.ID)
	if err != nil {
		t.Fatalf("Get after delete: %v", err)
	}
	if deleted.DeletedAt == nil {
		t.Fatalf("expected a soft-deleted tombstone, got %+v", deleted)
	}
}

func TestUserServiceEnsureOAuthUserCollision(t *testing.T) {
	svc := newUserService(t)
	ctx := context.Background()

	// Pre-create a user named "ghuser" so the OAuth user must suffix.
	svc.Create(ctx, CreateUserParams{Username: "ghuser", Password: "password123", Role: domain.RoleUser})

	u1, created1, err := svc.EnsureOAuthUser(ctx, "github", "1", "ghuser")
	if err != nil {
		t.Fatalf("EnsureOAuthUser 1: %v", err)
	}
	if !created1 {
		t.Fatal("should be created")
	}
	if u1.Username != "ghuser-2" {
		t.Fatalf("username = %q, want ghuser-2", u1.Username)
	}

	// Same OAuth id -> returns existing, not created.
	u2, created2, err := svc.EnsureOAuthUser(ctx, "github", "1", "ghuser")
	if err != nil {
		t.Fatalf("EnsureOAuthUser 2: %v", err)
	}
	if created2 {
		t.Fatal("should not be created again")
	}
	if u2.ID != u1.ID {
		t.Fatalf("id mismatch")
	}

	// Different OAuth id, same username collision -> suffix -3.
	u3, created3, err := svc.EnsureOAuthUser(ctx, "github", "2", "ghuser")
	if err != nil {
		t.Fatalf("EnsureOAuthUser 3: %v", err)
	}
	if !created3 {
		t.Fatal("should be created")
	}
	if u3.Username != "ghuser-3" {
		t.Fatalf("username = %q, want ghuser-3", u3.Username)
	}
}

func TestUserServiceCreateAutoAssignDefault(t *testing.T) {
	r := newServiceDB(t)
	usvc := NewUserService(r.users, r.groups, testLogger())
	gsvc := NewGroupService(r.groups, r.users, testLogger())
	ctx := context.Background()

	// Create the "default" group first.
	g, err := gsvc.Create(ctx, "", GroupInput{Name: "default", AgentAvailable: true})
	if err != nil {
		t.Fatalf("create default group: %v", err)
	}

	u, err := usvc.Create(ctx, CreateUserParams{Username: "alice", Password: "password123", Role: domain.RoleUser})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	members, _ := gsvc.Members(ctx, g.ID)
	found := false
	for _, m := range members {
		if m.ID == u.ID {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("user should be auto-assigned to default group")
	}

	userGroups, _ := gsvc.GroupsForUser(ctx, u.ID)
	if len(userGroups) != 1 {
		t.Fatalf("user should have exactly 1 membership, got %d", len(userGroups))
	}
}

func TestUserServiceCreateNoDefaultGroup(t *testing.T) {
	r := newServiceDB(t)
	usvc := NewUserService(r.users, r.groups, testLogger())
	gsvc := NewGroupService(r.groups, r.users, testLogger())
	ctx := context.Background()

	// Do NOT create a "default" group.
	u, err := usvc.Create(ctx, CreateUserParams{Username: "alice", Password: "password123", Role: domain.RoleUser})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	userGroups, _ := gsvc.GroupsForUser(ctx, u.ID)
	if len(userGroups) != 0 {
		t.Fatalf("user should have 0 memberships, got %d", len(userGroups))
	}
}

func TestValidateUsername(t *testing.T) {
	cases := []struct {
		name string
		ok   bool
	}{
		{"alice", true},
		{"a", false}, // too short (needs 2+ chars total)
		{"ab", true}, // 2 chars ok
		{"1-_.ok", true},
		{"-bad", false},                  // starts with non-alnum
		{strings.Repeat("a", 65), false}, // too long (max 64)
		{"has space", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateUsername(tc.name)
			if tc.ok && err != nil {
				t.Fatalf("expected ok, got %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

// TestUserServiceIncrementTokenVersion covers SEC-006 (ADR-045): the counter
// starts at 0, increments once per call, and fails closed for missing users.
func TestUserServiceIncrementTokenVersion(t *testing.T) {
	svc := newUserService(t)
	ctx := context.Background()

	u, err := svc.Create(ctx, CreateUserParams{Username: "alice", Password: "password123", Role: domain.RoleUser})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	got, err := svc.Get(ctx, u.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.TokenVersion != 0 {
		t.Fatalf("TokenVersion = %d, want 0", got.TokenVersion)
	}

	for want := 1; want <= 3; want++ {
		if err := svc.IncrementTokenVersion(ctx, u.ID); err != nil {
			t.Fatalf("IncrementTokenVersion: %v", err)
		}
		got, err := svc.Get(ctx, u.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.TokenVersion != want {
			t.Fatalf("TokenVersion = %d, want %d", got.TokenVersion, want)
		}
	}

	if err := svc.IncrementTokenVersion(ctx, "missing"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing user = %v, want ErrNotFound", err)
	}
}

// TestUserServicePasswordChangeBumpsTokenVersion covers SEC-006 (ADR-045):
// reset and change bump token_version in the same persisted update as the new
// hash; a rejected change leaves the version untouched.
func TestUserServicePasswordChangeBumpsTokenVersion(t *testing.T) {
	svc := newUserService(t)
	ctx := context.Background()

	u, err := svc.Create(ctx, CreateUserParams{Username: "alice", Password: "password123", Role: domain.RoleUser})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	version := func() int {
		got, err := svc.Get(ctx, u.ID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		return got.TokenVersion
	}

	if err := svc.ResetPassword(ctx, u.ID, "newpassword123"); err != nil {
		t.Fatalf("ResetPassword: %v", err)
	}
	if v := version(); v != 1 {
		t.Fatalf("after reset TokenVersion = %d, want 1", v)
	}

	if err := svc.ChangePassword(ctx, u.ID, "newpassword123", "anotherpw1"); err != nil {
		t.Fatalf("ChangePassword: %v", err)
	}
	if v := version(); v != 2 {
		t.Fatalf("after change TokenVersion = %d, want 2", v)
	}

	// Wrong current password: rejected before any bump.
	if err := svc.ChangePassword(ctx, u.ID, "wrong", "anotherpw2"); !errors.Is(err, domain.ErrInvalidCredential) {
		t.Fatalf("wrong current = %v, want ErrInvalidCredential", err)
	}
	if v := version(); v != 2 {
		t.Fatalf("after failed change TokenVersion = %d, want 2", v)
	}
}

// TestUserServiceBlockedAuthentication covers the generic rejection of a
// disabled/tombstoned internal login and the blocked OAuth re-provisioning
// guard (ADR-049).
func TestUserServiceBlockedAuthentication(t *testing.T) {
	ctx := context.Background()
	r := newServiceDB(t)
	svc := NewUserService(r.users, r.groups, testLogger())

	hash, err := hashPassword("password123")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	u := &domain.User{ID: "u1", Username: "alice", Role: domain.RoleUser, PasswordHash: hash, OAuthProvider: "oidc", OAuthID: "s1"}
	if err := r.users.Create(ctx, u); err != nil {
		t.Fatalf("create: %v", err)
	}

	if _, err := svc.SetState(ctx, "admin", u.ID, domain.UserDisable); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if _, err := svc.Authenticate(ctx, "alice", "password123"); !errors.Is(err, domain.ErrInvalidCredential) {
		t.Fatalf("disabled login = %v, want generic ErrInvalidCredential", err)
	}
	// EnsureOAuthUser refuses a disabled account (never clears an admin ban).
	if _, _, err := svc.EnsureOAuthUser(ctx, "oidc", "s1", "alice"); !errors.Is(err, domain.ErrAccountBlocked) {
		t.Fatalf("EnsureOAuthUser disabled = %v, want ErrAccountBlocked", err)
	}

	// A tombstone reserves the identity and is also refused.
	if err := svc.Delete(ctx, "admin", u.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, _, err := svc.EnsureOAuthUser(ctx, "oidc", "s1", "alice"); !errors.Is(err, domain.ErrAccountBlocked) {
		t.Fatalf("EnsureOAuthUser tombstone = %v, want ErrAccountBlocked", err)
	}
	if _, err := svc.Authenticate(ctx, "alice", "password123"); !errors.Is(err, domain.ErrInvalidCredential) {
		t.Fatalf("tombstone login = %v, want generic ErrInvalidCredential", err)
	}
}
