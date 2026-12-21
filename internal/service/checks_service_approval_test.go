package service

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/repository"
)

// fakeGitHubActionsAPI is a configurable in-test GitHubActionsAPI. Each method
// records its call and returns the configured response.
type fakeGitHubActionsAPI struct {
	permission    string
	permissionErr error
	userID        int64
	userIDErr     error

	collaboratorCalls []string
	userIDCalls       []string
}

func (f *fakeGitHubActionsAPI) GetActionsPublicKey(context.Context, string, string, string, string) (*domain.GitHubActionsPublicKey, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeGitHubActionsAPI) PutActionsSecret(context.Context, string, string, string, string, string, string, *domain.GitHubActionsPublicKey) error {
	return errors.New("not implemented")
}
func (f *fakeGitHubActionsAPI) CreateActionsVariable(context.Context, string, string, string, string, string, string) error {
	return errors.New("not implemented")
}
func (f *fakeGitHubActionsAPI) UpdateActionsVariable(context.Context, string, string, string, string, string, string) error {
	return errors.New("not implemented")
}
func (f *fakeGitHubActionsAPI) DeleteActionsSecret(context.Context, string, string, string, string, string) error {
	return errors.New("not implemented")
}
func (f *fakeGitHubActionsAPI) DeleteActionsVariable(context.Context, string, string, string, string, string) error {
	return errors.New("not implemented")
}
func (f *fakeGitHubActionsAPI) GetCollaboratorPermission(_ context.Context, _, _, owner, repo, username string) (string, error) {
	f.collaboratorCalls = append(f.collaboratorCalls, fmt.Sprintf("%s/%s/%s", owner, repo, username))
	return f.permission, f.permissionErr
}
func (f *fakeGitHubActionsAPI) GetUserID(_ context.Context, _, _, username string) (int64, error) {
	f.userIDCalls = append(f.userIDCalls, username)
	return f.userID, f.userIDErr
}
func (f *fakeGitHubActionsAPI) GetRepoContents(context.Context, string, string, string, string, string, string) ([]byte, error) {
	return nil, errors.New("not implemented")
}
func (f *fakeGitHubActionsAPI) ListRepoTree(context.Context, string, string, string, string, string) ([]string, error) {
	return nil, errors.New("not implemented")
}

// newApprovalTestService builds a ChecksService wired for approval-tag tests:
// fake GitHub API + real user/org repositories on the inmem store. When api is
// nil the GitHub API is left unwired (nil interface) to test fail-closed paths.
func newApprovalTestService(t *testing.T, api *fakeGitHubActionsAPI) (*ChecksService, *repository.RaftStore, *OrgService, *UserService) {
	t.Helper()
	svc, _, _, store := newChecksServiceForTest(t)
	logger := testLogger()
	userRepo := repository.NewUserRepo(store)
	orgRepo := repository.NewOrgRepo(store)
	groupRepo := repository.NewGroupRepo(store)
	tokensSvc := NewTokenService(repository.NewTokenRepo(store), logger, []byte("0123456789abcdef0123456789abcdef"))
	usersSvc := NewUserService(userRepo, groupRepo, logger)
	orgsSvc := NewOrgService(orgRepo, groupRepo, tokensSvc, logger)
	if api != nil {
		svc.WithGitHubAPI(api)
	}
	svc.WithUsers(userRepo)
	return svc, store, orgsSvc, usersSvc
}

// seedApprovalForgeSource seals a forge source whose repo is acme/repo.
func seedApprovalForgeSource(t *testing.T, store *repository.RaftStore) {
	t.Helper()
	secretSvc := NewSecretService(repository.NewSecretRepo(store), []byte("0123456789abcdef0123456789abcdef"), testLogger())
	seedForgeSource(t, store, secretSvc)
}

// issueCommentBody builds an issue_comment webhook payload for a PR comment.
func issueCommentBody(body, author, association, sha string) []byte {
	return []byte(fmt.Sprintf(`{
		"action": "created",
		"comment": {"body": %q, "user": {"login": %q}, "author_association": %q},
		"issue": {"number": 1, "pull_request": {"head": {"sha": %q, "repo": {"id": 1}}, "base": {"repo": {"id": 2}}}},
		"repository": {"full_name": "acme/repo"}
	}`, body, author, association, sha))
}

// createOAuthUser creates a dagger user linked to GitHub numeric ID 42.
func createOAuthUser(t *testing.T, usersSvc *UserService) *domain.User {
	t.Helper()
	u, _, err := usersSvc.EnsureOAuthUser(context.Background(), "github", "42", "alice")
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestCommenterIsOrgAdmin(t *testing.T) {
	ctx := context.Background()

	t.Run("nil users repository fails closed", func(t *testing.T) {
		svc, _, _, _ := newChecksServiceForTest(t)
		svc.WithGitHubAPI(&fakeGitHubActionsAPI{userID: 42})
		src := &domain.ForgeSource{ID: "src-1", OrgID: "acme", Repo: "acme/repo"}
		if svc.commenterIsOrgAdmin(ctx, src, "token", "alice") {
			t.Fatal("nil users repo must fail closed")
		}
	})

	t.Run("nil github api fails closed", func(t *testing.T) {
		svc, _, _, _ := newApprovalTestService(t, nil)
		src := &domain.ForgeSource{ID: "src-1", OrgID: "acme", Repo: "acme/repo"}
		if svc.commenterIsOrgAdmin(ctx, src, "token", "alice") {
			t.Fatal("nil github api must fail closed")
		}
	})

	t.Run("GetUserID error fails closed", func(t *testing.T) {
		api := &fakeGitHubActionsAPI{userIDErr: errors.New("api down")}
		svc, _, _, _ := newApprovalTestService(t, api)
		src := &domain.ForgeSource{ID: "src-1", OrgID: "acme", Repo: "acme/repo"}
		if svc.commenterIsOrgAdmin(ctx, src, "token", "alice") {
			t.Fatal("GetUserID error must fail closed")
		}
	})

	t.Run("unknown github login fails closed", func(t *testing.T) {
		api := &fakeGitHubActionsAPI{userID: 999}
		svc, _, _, _ := newApprovalTestService(t, api)
		src := &domain.ForgeSource{ID: "src-1", OrgID: "acme", Repo: "acme/repo"}
		if svc.commenterIsOrgAdmin(ctx, src, "token", "ghost") {
			t.Fatal("unknown login (no local user) must fail closed")
		}
	})

	t.Run("local user without org membership fails closed", func(t *testing.T) {
		api := &fakeGitHubActionsAPI{userID: 42}
		svc, _, _, usersSvc := newApprovalTestService(t, api)
		createOAuthUser(t, usersSvc)
		src := &domain.ForgeSource{ID: "src-1", OrgID: "acme", Repo: "acme/repo"}
		if svc.commenterIsOrgAdmin(ctx, src, "token", "alice") {
			t.Fatal("user without org membership must fail closed")
		}
	})

	t.Run("local user with member role fails closed", func(t *testing.T) {
		api := &fakeGitHubActionsAPI{userID: 42}
		svc, _, orgsSvc, usersSvc := newApprovalTestService(t, api)
		u := createOAuthUser(t, usersSvc)
		if err := orgsSvc.SetMember(ctx, "acme", u.ID, domain.OrgMember); err != nil {
			t.Fatal(err)
		}
		src := &domain.ForgeSource{ID: "src-1", OrgID: "acme", Repo: "acme/repo"}
		if svc.commenterIsOrgAdmin(ctx, src, "token", "alice") {
			t.Fatal("org member (not admin) must fail closed")
		}
	})

	t.Run("local user with org admin role passes", func(t *testing.T) {
		api := &fakeGitHubActionsAPI{userID: 42}
		svc, _, orgsSvc, usersSvc := newApprovalTestService(t, api)
		u := createOAuthUser(t, usersSvc)
		if err := orgsSvc.SetMember(ctx, "acme", u.ID, domain.OrgAdmin); err != nil {
			t.Fatal(err)
		}
		src := &domain.ForgeSource{ID: "src-1", OrgID: "acme", Repo: "acme/repo"}
		if !svc.commenterIsOrgAdmin(ctx, src, "token", "alice") {
			t.Fatal("org admin must pass")
		}
	})
}

func TestHandleIssueCommentIncludeSecretsAuthorization(t *testing.T) {
	ctx := context.Background()

	// approveForkPR seeds a fork PR CheckRunRecord in waiting_approval so the
	// approval tag has a record to act on.
	approveForkPR := func(t *testing.T, store *repository.RaftStore, sha string) {
		t.Helper()
		checkRuns := repository.NewCheckRunRepo(store)
		rec := &domain.CheckRunRecord{
			ID:     fmt.Sprintf("check-src-1-%s", sha),
			OrgID:  "acme",
			Repo:   "acme/repo",
			SHA:    sha,
			Status: "waiting_approval",
			IsFork: true,
		}
		if err := checkRuns.Upsert(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("include-secrets with write permission is rejected", func(t *testing.T) {
		api := &fakeGitHubActionsAPI{permission: "write", userID: 42}
		svc, store, orgsSvc, usersSvc := newApprovalTestService(t, api)
		seedApprovalForgeSource(t, store)
		u := createOAuthUser(t, usersSvc)
		if err := orgsSvc.SetMember(ctx, "acme", u.ID, domain.OrgAdmin); err != nil {
			t.Fatal(err)
		}
		approveForkPR(t, store, "sha-1")

		body := issueCommentBody("/dagger-approve include-secrets", "alice", "COLLABORATOR", "sha-1")
		res, err := svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", map[string]string{"X-GitHub-Event": "issue_comment"}, body)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Ignored || res.Reason != "approval_unauthorized" {
			t.Fatalf("expected approval_unauthorized, got %+v", res)
		}
	})

	t.Run("include-secrets with admin permission but not org admin is rejected", func(t *testing.T) {
		api := &fakeGitHubActionsAPI{permission: "admin", userID: 42}
		svc, store, orgsSvc, usersSvc := newApprovalTestService(t, api)
		seedApprovalForgeSource(t, store)
		u := createOAuthUser(t, usersSvc)
		// Org member, NOT org admin.
		if err := orgsSvc.SetMember(ctx, "acme", u.ID, domain.OrgMember); err != nil {
			t.Fatal(err)
		}
		approveForkPR(t, store, "sha-2")

		body := issueCommentBody("/dagger-approve include-secrets", "alice", "COLLABORATOR", "sha-2")
		res, err := svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", map[string]string{"X-GitHub-Event": "issue_comment"}, body)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Ignored || res.Reason != "approval_include_secrets_unverified" {
			t.Fatalf("expected approval_include_secrets_unverified, got %+v", res)
		}
	})

	t.Run("include-secrets with admin permission and org admin is approved with secrets", func(t *testing.T) {
		api := &fakeGitHubActionsAPI{permission: "admin", userID: 42}
		svc, store, orgsSvc, usersSvc := newApprovalTestService(t, api)
		seedApprovalForgeSource(t, store)
		u := createOAuthUser(t, usersSvc)
		if err := orgsSvc.SetMember(ctx, "acme", u.ID, domain.OrgAdmin); err != nil {
			t.Fatal(err)
		}
		approveForkPR(t, store, "sha-3")

		body := issueCommentBody("/dagger-approve include-secrets", "alice", "OWNER", "sha-3")
		res, err := svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", map[string]string{"X-GitHub-Event": "issue_comment"}, body)
		if err != nil {
			t.Fatal(err)
		}
		if res.Ignored {
			t.Fatalf("expected approval, got ignored: %+v", res)
		}
		record, err := repository.NewCheckRunRepo(store).Get(ctx, "check-src-1-sha-3")
		if err != nil {
			t.Fatal(err)
		}
		if !record.IncludeSecrets {
			t.Fatal("record must have IncludeSecrets=true")
		}
		if record.Status != "running" {
			t.Fatalf("record status = %q, want running", record.Status)
		}
	})

	t.Run("plain approve with write permission succeeds without secrets", func(t *testing.T) {
		api := &fakeGitHubActionsAPI{permission: "write", userID: 42}
		svc, store, _, usersSvc := newApprovalTestService(t, api)
		seedApprovalForgeSource(t, store)
		createOAuthUser(t, usersSvc)
		approveForkPR(t, store, "sha-4")

		body := issueCommentBody("/dagger-approve", "alice", "COLLABORATOR", "sha-4")
		res, err := svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", map[string]string{"X-GitHub-Event": "issue_comment"}, body)
		if err != nil {
			t.Fatal(err)
		}
		if res.Ignored {
			t.Fatalf("expected approval, got ignored: %+v", res)
		}
		record, err := repository.NewCheckRunRepo(store).Get(ctx, "check-src-1-sha-4")
		if err != nil {
			t.Fatal(err)
		}
		if record.IncludeSecrets {
			t.Fatal("plain approve must not include secrets")
		}
	})

	t.Run("external user with no permission is rejected", func(t *testing.T) {
		api := &fakeGitHubActionsAPI{permission: "none", userID: 42}
		svc, store, _, _ := newApprovalTestService(t, api)
		seedApprovalForgeSource(t, store)
		approveForkPR(t, store, "sha-5")

		body := issueCommentBody("/dagger-approve", "mallory", "NONE", "sha-5")
		res, err := svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", map[string]string{"X-GitHub-Event": "issue_comment"}, body)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Ignored || res.Reason != "approval_unauthorized" {
			t.Fatalf("expected approval_unauthorized, got %+v", res)
		}
	})

	t.Run("privileged association but low permission is rejected", func(t *testing.T) {
		api := &fakeGitHubActionsAPI{permission: "read", userID: 42}
		svc, store, _, _ := newApprovalTestService(t, api)
		seedApprovalForgeSource(t, store)
		approveForkPR(t, store, "sha-6")

		// Payload claims OWNER but the API says read — API wins (never trust payload).
		body := issueCommentBody("/dagger-approve", "alice", "OWNER", "sha-6")
		res, err := svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", map[string]string{"X-GitHub-Event": "issue_comment"}, body)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Ignored || res.Reason != "approval_unauthorized" {
			t.Fatalf("expected approval_unauthorized, got %+v", res)
		}
	})

	t.Run("low association but high permission is rejected", func(t *testing.T) {
		api := &fakeGitHubActionsAPI{permission: "admin", userID: 42}
		svc, store, _, _ := newApprovalTestService(t, api)
		seedApprovalForgeSource(t, store)
		approveForkPR(t, store, "sha-7")

		// API says admin but payload association is NONE — defense in depth rejects.
		body := issueCommentBody("/dagger-approve", "alice", "NONE", "sha-7")
		res, err := svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", map[string]string{"X-GitHub-Event": "issue_comment"}, body)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Ignored || res.Reason != "approval_unauthorized" {
			t.Fatalf("expected approval_unauthorized, got %+v", res)
		}
	})

	t.Run("non-tag comment is ignored", func(t *testing.T) {
		api := &fakeGitHubActionsAPI{permission: "admin", userID: 42}
		svc, store, _, _ := newApprovalTestService(t, api)
		seedApprovalForgeSource(t, store)

		body := issueCommentBody("looks good to me", "alice", "OWNER", "sha-8")
		res, err := svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", map[string]string{"X-GitHub-Event": "issue_comment"}, body)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Ignored || res.Reason != "not_approval_tag" {
			t.Fatalf("expected not_approval_tag, got %+v", res)
		}
	})

	t.Run("tag prefix bypass is rejected", func(t *testing.T) {
		api := &fakeGitHubActionsAPI{permission: "admin", userID: 42}
		svc, store, _, _ := newApprovalTestService(t, api)
		seedApprovalForgeSource(t, store)

		// "/dagger-approve-evil" must NOT match "/dagger-approve".
		body := issueCommentBody("/dagger-approve-evil", "alice", "OWNER", "sha-9")
		res, err := svc.HandleWebhook(ctx, domain.ForgeGitHub, "src-1", map[string]string{"X-GitHub-Event": "issue_comment"}, body)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Ignored || res.Reason != "not_approval_tag" {
			t.Fatalf("expected not_approval_tag, got %+v", res)
		}
	})
}
