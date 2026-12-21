package integration

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/handler"
	"github.com/disaster/dagger-kubernetes/internal/observ"
	"github.com/disaster/dagger-kubernetes/internal/repository"
	"github.com/disaster/dagger-kubernetes/internal/service"
)

// Shared harness for the issue #91 (git webhook / CI use cases) integration
// tests. The parity harness (cloud_parity_residual_test.go) starts a real Hertz
// supervisor but does not wire the issue #91 collaborators on ChecksService, so
// these tests extend it with the repo-setting, workflow-catalog, rate-limiter,
// users and GitHub Actions API dependencies and a mock GitHub REST server.
const (
	issue91Org           = "acme"
	issue91SourceID      = "src-1"
	issue91Repo          = "acme/repo"
	issue91WebhookSecret = "webhook-secret"
	issue91ForgeToken    = "ghp_issue91_forge_token"
	issue91ApprovalTag   = "/dagger-approve"
)

// pushPayload builds a GitHub push webhook body for one repository/SHA.
func pushPayload(repoName, sha string) []byte {
	return []byte(fmt.Sprintf(
		`{"ref":"refs/heads/main","after":%q,"repository":{"full_name":%q,"default_branch":"main"}}`,
		sha, repoName))
}

// pullRequestPayload builds a same-repository (non-fork) pull_request webhook
// body for one repository/SHA/PR number.
func pullRequestPayload(repoName, sha string, prNumber int) []byte {
	return []byte(fmt.Sprintf(
		`{"action":"opened","pull_request":{"number":%d,"head":{"sha":%q,"ref":"feat","repo":{"id":1}},"base":{"ref":"main","repo":{"id":1}}},"repository":{"full_name":%q,"default_branch":"main"}}`,
		prNumber, sha, repoName))
}

// forkPullRequestPayload builds a fork pull_request webhook body (head repo id
// differs from base repo id, which is how the classifier detects forks).
func forkPullRequestPayload(repoName, sha string, prNumber int) []byte {
	return []byte(fmt.Sprintf(
		`{"action":"opened","pull_request":{"number":%d,"head":{"sha":%q,"ref":"feat","repo":{"id":11}},"base":{"ref":"main","repo":{"id":22}}},"repository":{"full_name":%q,"default_branch":"main"}}`,
		prNumber, sha, repoName))
}

// issueCommentPayload builds a GitHub issue_comment webhook body for a PR.
//
//nolint:unparam // repoName is a parameter for symmetry with the other payload builders
func issueCommentPayload(repoName, sha, login, association, commentBody string, prNumber int) []byte {
	body, err := json.Marshal(commentBody)
	if err != nil {
		panic(err)
	}
	return []byte(fmt.Sprintf(
		`{"action":"created","comment":{"body":%s,"author_association":%q,"user":{"login":%q}},"issue":{"number":%d,"pull_request":{"head":{"sha":%q,"repo":{"id":11}},"base":{"repo":{"id":22}}}},"repository":{"full_name":%q}}`,
		body, association, login, prNumber, sha, repoName))
}

// checksInclusiveWorkflow is a workflow whose checks root flag marks it as
// embedding the repository's checks (issue #91, D2).
func checksInclusiveWorkflow(name string) *domain.WorkflowDef {
	return &domain.WorkflowDef{
		Workflow: domain.Workflow{
			Name:   name,
			On:     domain.WorkflowTriggers{Push: true, PullRequest: true},
			Checks: true,
			Jobs:   map[string]domain.WorkflowJob{"lint": {Call: "checks:lint"}},
		},
	}
}

// plainWorkflow is a workflow with no checks-equivalent job.
func plainWorkflow(name string) *domain.WorkflowDef {
	return &domain.WorkflowDef{
		Workflow: domain.Workflow{
			Name: name,
			On:   domain.WorkflowTriggers{Push: true, PullRequest: true},
			Jobs: map[string]domain.WorkflowJob{"build": {Call: "build:image"}},
		},
	}
}

// issue91Env is a live supervisor plus the collaborators the issue #91 code
// paths need, backed by a mock GitHub REST API.
type issue91Env struct {
	*parityServer
	github       *mockGitHubAPI
	client       *repository.GitHubClient
	repoSettings *repository.RepoSettingRepo
	wfRepo       *repository.WorkflowRepo
	traceMeta    *repository.TraceMetaRepo
	userRepo     *repository.UserRepo
	forgeRepo    *repository.ForgeSourceRepo
	projects     *service.ProjectService
}

// newIssue91Env builds the standard issue #91 environment.
func newIssue91Env(t *testing.T, checkRunner domain.CheckJobRunner, flowRunner domain.WorkflowJobRunner) *issue91Env {
	t.Helper()
	return newIssue91EnvWith(t, checkRunner, flowRunner, nil)
}

// newIssue91EnvWith is newIssue91Env with a handler-config hook (e.g. a shorter
// shutdown grace period).
func newIssue91EnvWith(t *testing.T, checkRunner domain.CheckJobRunner, flowRunner domain.WorkflowJobRunner, mutate func(*handler.ServerConfig)) *issue91Env {
	t.Helper()
	github := newMockGitHubAPI(t)
	// The OTLP ingest path proxies to a collector after persisting trace rows;
	// a stub keeps the origin-classification test hermetic.
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(collector.Close)

	srv := newParityServerWith(t, domain.GraphQLConfig{
		MaxDepth: 15, MaxSelections: 250, MaxQueryBytes: 65536, MaxParallelism: 10,
	}, nil, nil, checkRunner, flowRunner, func(cfg *handler.ServerConfig) {
		cfg.CollectorURL = collector.URL
		if mutate != nil {
			mutate(cfg)
		}
	})

	client, err := repository.NewGitHubClient(repository.GitHubClientConfig{
		DefaultAPIURL: github.URL,
		HTTPTimeout:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("new github client: %v", err)
	}

	env := &issue91Env{
		parityServer: srv,
		github:       github,
		client:       client,
		repoSettings: repository.NewRepoSettingRepo(srv.store),
		wfRepo:       repository.NewWorkflowRepo(srv.store),
		traceMeta:    repository.NewTraceMetaRepo(srv.store),
		userRepo:     repository.NewUserRepo(srv.store),
		forgeRepo:    repository.NewForgeSourceRepo(srv.store),
		projects:     service.NewProjectService(repository.NewProjectRepo(srv.store), repository.NewGroupRepo(srv.store), observ.NewTestLogger()),
	}
	srv.checks.
		WithRepoSettings(env.repoSettings).
		WithWorkflowDefs(env.wfRepo).
		WithGitHubAPI(client).
		WithUsers(env.userRepo).
		WithApprovalTag(issue91ApprovalTag)
	env.seedSource(t)
	return env
}

// seedSource seals the webhook secret and forge token onto the GitHub source and
// points it at the mock API base URL.
func (e *issue91Env) seedSource(t *testing.T) {
	t.Helper()
	tokenCT, err := e.secrets.SealRaw(domain.SecretScopeOrg, issue91Org, issue91ForgeToken)
	if err != nil {
		t.Fatalf("seal forge token: %v", err)
	}
	secretCT, err := e.secrets.SealRaw(domain.SecretScopeOrg, issue91Org, issue91WebhookSecret)
	if err != nil {
		t.Fatalf("seal webhook secret: %v", err)
	}
	src := &domain.ForgeSource{
		ID: issue91SourceID, OrgID: issue91Org, Provider: domain.ForgeGitHub,
		BaseURL: e.github.URL, Repo: issue91Repo,
		TokenCiphertext: tokenCT, WebhookSecretCiphertext: secretCT,
	}
	if err := e.forgeRepo.Upsert(context.Background(), src); err != nil {
		t.Fatalf("seed forge source: %v", err)
	}
}

// repoFor returns the canonical repo key for one repository name.
func (e *issue91Env) repoFor(name string) string {
	return domain.CanonicalForgeRepo(domain.ForgeGitHub, e.github.URL, name)
}

// setSetting upserts the RepoSetting claim for one repository with all check
// triggers enabled and the given enrollment mode.
func (e *issue91Env) setSetting(t *testing.T, repoName, mode string) string {
	t.Helper()
	canonical := e.repoFor(repoName)
	setting := &domain.RepoSetting{
		OrgID: issue91Org, Repo: canonical, Provider: domain.ForgeGitHub,
		SourceID: "ghacct-issue91", ForgeSourceID: issue91SourceID,
		RunChecksOnDefaultBranch: true, RunChecksOnPullRequest: true, RunChecksOnBranchPush: true,
		EnrollmentMode: mode,
	}
	if err := e.repoSettings.BatchUpsert(context.Background(), issue91Org, []domain.RepoSettingWrite{{Setting: setting}}); err != nil {
		t.Fatalf("upsert repo setting: %v", err)
	}
	return canonical
}

// post delivers one HMAC-signed webhook for the issue #91 source.
func (e *issue91Env) post(t *testing.T, event string, body []byte) (resp *http.Response, data []byte) {
	t.Helper()
	return e.postTo(t, issue91SourceID, event, issue91WebhookSecret, body)
}

// postTo delivers one HMAC-signed webhook for an explicit source.
func (e *issue91Env) postTo(t *testing.T, sourceID, event, secret string, body []byte) (resp *http.Response, data []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/v1/webhooks/github/%s", e.base, sourceID), bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build webhook request: %v", err)
	}
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-Hub-Signature-256", signGitHub(secret, body))
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post webhook: %v", err)
	}
	data, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, data
}

// ignoredReason decodes an ignored webhook acknowledgement, failing when the
// response was accepted instead.
func ignoredReason(t *testing.T, status int, body []byte) string {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("webhook status = %d body=%s", status, body)
	}
	var res map[string]string
	if err := json.Unmarshal(body, &res); err != nil {
		t.Fatalf("decode webhook ack: %v body=%s", err, body)
	}
	if res["status"] != "ignored" {
		t.Fatalf("webhook not ignored: %s", body)
	}
	return res["reason"]
}

// checkRun fetches one check run record.
func (e *issue91Env) checkRun(t *testing.T, id string) *domain.CheckRunRecord {
	t.Helper()
	resp, body := e.do(t, http.MethodGet, "/api/v1/checks/runs/"+id, nil) //nolint:bodyclose // do closes the body
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get check run %s status = %d body=%s", id, resp.StatusCode, body)
	}
	var record domain.CheckRunRecord
	if err := json.Unmarshal(body, &record); err != nil {
		t.Fatalf("decode check run: %v", err)
	}
	return &record
}

// checkRunExists reports whether a check run record exists.
func (e *issue91Env) checkRunExists(t *testing.T, id string) bool {
	t.Helper()
	resp, _ := e.do(t, http.MethodGet, "/api/v1/checks/runs/"+id, nil) //nolint:bodyclose // do closes the body
	return resp.StatusCode == http.StatusOK
}

// checkRunID mirrors the ChecksService record ID convention.
func checkRunID(sha string) string { return "check-" + issue91SourceID + "-" + sha }

// projectID resolves (or creates) the project for a repository name.
func (e *issue91Env) projectID(t *testing.T, repoName string) string {
	t.Helper()
	proj, err := e.projects.GetOrCreateByName(context.Background(), issue91Org, repoName)
	if err != nil {
		t.Fatalf("project for %s: %v", repoName, err)
	}
	return proj.ID
}

// syncWorkflows seeds the indexed workflow catalog for one project. It stamps
// the ownership fields the catalog read path filters on, exactly like
// WorkflowService.parseWorkflowFiles does for real commits.
func (e *issue91Env) syncWorkflows(t *testing.T, projectID string, defs ...*domain.WorkflowDef) {
	t.Helper()
	now := time.Now().UTC()
	for _, def := range defs {
		if def == nil {
			continue
		}
		if def.OrgID == "" {
			def.OrgID = issue91Org
		}
		if def.ProjectID == "" {
			def.ProjectID = projectID
		}
		if def.ID == "" {
			def.ID = fmt.Sprintf("%s/%s/%s", def.OrgID, def.ProjectID, def.Workflow.Name)
		}
		if def.Repo == "" {
			def.Repo = issue91Repo
		}
		if def.UpdatedAt.IsZero() {
			def.UpdatedAt = now
		}
	}
	if err := e.wfRepo.SyncProjectCatalog(context.Background(), issue91Org, projectID, defs); err != nil {
		t.Fatalf("sync workflow catalog: %v", err)
	}
}

// workflowRuns lists workflow runs for a project.
func (e *issue91Env) workflowRuns(t *testing.T, projectID string) []*domain.WorkflowRun {
	t.Helper()
	runs, err := e.wfRepo.ListRuns(context.Background(), &domain.WorkflowRunFilter{OrgID: issue91Org, ProjectID: projectID})
	if err != nil {
		t.Fatalf("list workflow runs: %v", err)
	}
	return runs
}

// traceRows lists traces as the admin through the REST surface with the given
// raw query.
func (e *issue91Env) traceRows(t *testing.T, query string) []*domain.TraceListResult {
	t.Helper()
	return e.traceRowsAs(t, e.admin, query)
}

// traceRowsAs lists traces with an explicit bearer token (non-admin scoping).
func (e *issue91Env) traceRowsAs(t *testing.T, token, query string) []*domain.TraceListResult {
	t.Helper()
	path := "/api/v1/traces?" + query
	req, err := http.NewRequest(http.MethodGet, e.base+path, http.NoBody)
	if err != nil {
		t.Fatalf("build traces request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d body=%s", path, resp.StatusCode, body)
	}
	var rows []*domain.TraceListResult
	if err := json.Unmarshal(body, &rows); err != nil {
		t.Fatalf("decode traces: %v body=%s", err, body)
	}
	return rows
}

const (
	mockGitHubActionsPublicKeyID = "issue91-key-id"
	// mockGitHubActionsPublicKey is a fixed 32-byte NaCl box public key (any
	// 32 bytes box.SealAnonymous accepts; the mock never opens the box).
	mockGitHubActionsPublicKey = "BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc="
)

// mockGitHubAPI is a hermetic stand-in for the GitHub REST endpoints
// repository.GitHubClient calls: Actions secrets/variables, collaborator
// permissions, user lookup, repo tree and repo contents.
type mockGitHubAPI struct {
	*httptest.Server

	mu          sync.Mutex
	permissions map[string]string // login -> permission
	userIDs     map[string]int64  // login -> numeric id
	secrets     map[string]string // secret name -> encrypted_value
	variables   map[string]string // variable name -> value
	treePaths   []string
	contents    map[string]string // repo path -> file text
	calls       []string
	bodies      []string // request bodies, in order

	failPublicKey    bool
	failPutSecret    bool
	failVariables    bool
	failCollaborator bool
}

// newMockGitHubAPI starts the mock GitHub API server.
func newMockGitHubAPI(t *testing.T) *mockGitHubAPI {
	t.Helper()
	m := &mockGitHubAPI{
		permissions: make(map[string]string),
		userIDs:     make(map[string]int64),
		secrets:     make(map[string]string),
		variables:   make(map[string]string),
		contents:    make(map[string]string),
	}
	m.Server = httptest.NewServer(http.HandlerFunc(m.serveHTTP))
	t.Cleanup(m.Close)
	return m
}

// setPermission records the collaborator permission for one login.
func (m *mockGitHubAPI) setPermission(login, permission string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.permissions[login] = permission
}

// setUserID records the numeric GitHub user id for one login.
func (m *mockGitHubAPI) setUserID(login string, id int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.userIDs[login] = id
}

// setRepoFiles configures the git tree and file contents served to the client.
func (m *mockGitHubAPI) setRepoFiles(paths []string, contents map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.treePaths = paths
	m.contents = contents
}

// setFailure toggles one failure mode.
func (m *mockGitHubAPI) setFailure(publicKey, putSecret, variables, collaborator bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failPublicKey, m.failPutSecret, m.failVariables, m.failCollaborator = publicKey, putSecret, variables, collaborator
}

// countCalls reports how many requests used method on a path containing
// pathFragment.
func (m *mockGitHubAPI) countCalls(method, pathFragment string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, c := range m.calls {
		parts := strings.SplitN(c, " ", 2)
		if len(parts) == 2 && parts[0] == method && strings.Contains(parts[1], pathFragment) {
			n++
		}
	}
	return n
}

// callBodies returns the recorded request bodies (copies).
func (m *mockGitHubAPI) callBodies() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.bodies...)
}

// variableValues returns a copy of the provisioned variables.
func (m *mockGitHubAPI) variableValues() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]string, len(m.variables))
	for k, v := range m.variables {
		out[k] = v
	}
	return out
}

// secretNames returns the provisioned secret names.
func (m *mockGitHubAPI) secretNames() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.secrets))
	for name := range m.secrets {
		out = append(out, name)
	}
	return out
}

func (m *mockGitHubAPI) record(method, path string, body []byte) {
	m.calls = append(m.calls, method+" "+path)
	if len(body) > 0 {
		m.bodies = append(m.bodies, string(body))
	}
}

func writeMockJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(v)
}

func (m *mockGitHubAPI) serveHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	_ = r.Body.Close()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.record(r.Method, r.URL.Path, body)

	segs := strings.Split(strings.Trim(r.URL.Path, "/"), "/")

	// GET /users/{username}
	if r.Method == http.MethodGet && len(segs) == 2 && segs[0] == "users" {
		id, ok := m.userIDs[segs[1]]
		if !ok {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		writeMockJSON(w, map[string]any{"id": id, "login": segs[1]})
		return
	}

	// Repository-scoped endpoints: /repos/{owner}/{repo}/...
	if len(segs) >= 4 && segs[0] == "repos" {
		switch segs[3] {
		case "actions":
			m.serveActions(w, r, segs, body)
			return
		case "collaborators":
			if len(segs) == 6 && segs[5] == "permission" && r.Method == http.MethodGet {
				if m.failCollaborator {
					http.Error(w, `{"message":"boom"}`, http.StatusForbidden)
					return
				}
				perm, ok := m.permissions[segs[4]]
				if !ok {
					http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
					return
				}
				writeMockJSON(w, map[string]any{
					"permission": perm,
					"user":       map[string]any{"login": segs[4]},
				})
				return
			}
		case "git":
			if len(segs) == 6 && segs[4] == "trees" && r.Method == http.MethodGet {
				tree := make([]map[string]string, 0, len(m.treePaths))
				for _, p := range m.treePaths {
					tree = append(tree, map[string]string{"path": p, "type": "blob"})
				}
				writeMockJSON(w, map[string]any{"tree": tree, "truncated": false})
				return
			}
		case "contents":
			if r.Method == http.MethodGet && len(segs) > 4 {
				path := strings.Join(segs[4:], "/")
				content, ok := m.contents[path]
				if !ok {
					http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
					return
				}
				writeMockJSON(w, map[string]any{
					"content":  base64.StdEncoding.EncodeToString([]byte(content)),
					"encoding": "base64",
				})
				return
			}
		}
	}
	http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
}

// serveActions serves /repos/{owner}/{repo}/actions/{secrets,variables}...
func (m *mockGitHubAPI) serveActions(w http.ResponseWriter, r *http.Request, segs []string, body []byte) {
	switch segs[4] {
	case "secrets":
		if len(segs) == 6 && segs[5] == "public-key" && r.Method == http.MethodGet {
			if m.failPublicKey {
				http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
				return
			}
			writeMockJSON(w, map[string]string{
				"key_id": mockGitHubActionsPublicKeyID,
				"key":    mockGitHubActionsPublicKey,
			})
			return
		}
		if len(segs) == 6 && r.Method == http.MethodPut {
			if m.failPutSecret {
				http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
				return
			}
			var payload struct {
				EncryptedValue string `json:"encrypted_value"`
				KeyID          string `json:"key_id"`
			}
			if err := json.Unmarshal(body, &payload); err != nil || payload.EncryptedValue == "" || payload.KeyID == "" {
				http.Error(w, `{"message":"invalid payload"}`, http.StatusUnprocessableEntity)
				return
			}
			m.secrets[segs[5]] = payload.EncryptedValue
			w.WriteHeader(http.StatusCreated)
			return
		}
		if len(segs) == 6 && r.Method == http.MethodDelete {
			delete(m.secrets, segs[5])
			w.WriteHeader(http.StatusNoContent)
			return
		}
	case "variables":
		if len(segs) == 5 && r.Method == http.MethodPost {
			if m.failVariables {
				http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
				return
			}
			var payload struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			}
			if err := json.Unmarshal(body, &payload); err != nil || payload.Name == "" {
				http.Error(w, `{"message":"invalid payload"}`, http.StatusUnprocessableEntity)
				return
			}
			if _, exists := m.variables[payload.Name]; exists {
				// GitHub answers 422 when the variable already exists; the
				// client maps that to ErrConflict so the caller PATCHes.
				http.Error(w, `{"message":"already exists"}`, http.StatusUnprocessableEntity)
				return
			}
			m.variables[payload.Name] = payload.Value
			w.WriteHeader(http.StatusCreated)
			return
		}
		if len(segs) == 6 {
			switch r.Method {
			case http.MethodPatch:
				if m.failVariables {
					http.Error(w, `{"message":"boom"}`, http.StatusInternalServerError)
					return
				}
				var payload struct {
					Value string `json:"value"`
				}
				if err := json.Unmarshal(body, &payload); err != nil {
					http.Error(w, `{"message":"invalid payload"}`, http.StatusUnprocessableEntity)
					return
				}
				m.variables[segs[5]] = payload.Value
				w.WriteHeader(http.StatusNoContent)
				return
			case http.MethodDelete:
				delete(m.variables, segs[5])
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
	}
	http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
}
