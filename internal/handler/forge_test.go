package handler

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/sirupsen/logrus"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/repository"
	"github.com/disaster/dagger-kubernetes/internal/service"
)

// handlerVerifyProvider is a ForgeProvider whose webhook verification is
// controlled by the test.
type handlerVerifyProvider struct {
	accept bool
}

func (p *handlerVerifyProvider) Kind() domain.ForgeKind { return domain.ForgeGitHub }
func (p *handlerVerifyProvider) RegisterWebhook(context.Context, *domain.ForgeSource, string, string, string) (string, error) {
	return "1", nil
}
func (p *handlerVerifyProvider) DeleteWebhook(context.Context, *domain.ForgeSource, string, string) error {
	return nil
}
func (p *handlerVerifyProvider) VerifyWebhook(*domain.ForgeSource, string, map[string]string, []byte) bool {
	return p.accept
}
func (p *handlerVerifyProvider) SetCommitStatus(context.Context, *domain.ForgeSource, string, *domain.CheckRun) error {
	return nil
}
func (p *handlerVerifyProvider) CreateCheckRun(context.Context, *domain.ForgeSource, string, *domain.CheckRun) error {
	return nil
}

func newOrgWebhookHandlerEnv(t *testing.T, accept bool) *testEnv {
	t.Helper()
	env := newTestEnv(t)
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	secrets := service.NewSecretService(repository.NewSecretRepo(env.store), testTokenEncKey(), logger)
	if _, err := secrets.Put(context.Background(), domain.SecretScopeGitHubOrgWebhook, env.orgID, domain.GitHubOrgWebhookSecretName, "org-secret"); err != nil {
		t.Fatal(err)
	}
	provider := &handlerVerifyProvider{accept: accept}
	env.server.checks = service.NewChecksService(
		repository.NewForgeSourceRepo(env.store), secrets, nil, nil, nil, nil, nil,
		[]domain.ForgeProvider{provider}, "https://supv.example.com", "", logger,
	)
	return env
}

func TestHandleOrgWebhookRejectsOversizedBody(t *testing.T) {
	env := newOrgWebhookHandlerEnv(t, true)
	e := newAuthEngine(env.server)
	body := strings.Repeat("a", maxControlBody+1)
	resp := ut.PerformRequest(e, http.MethodPost, "/v1/webhooks/github/org/"+env.orgID,
		&ut.Body{Body: strings.NewReader(body), Len: len(body)})
	if got := resp.Result().StatusCode(); got != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", got)
	}
}

func TestHandleOrgWebhookRejectsBadSignature(t *testing.T) {
	env := newOrgWebhookHandlerEnv(t, false)
	e := newAuthEngine(env.server)
	body := `{"repository":{"full_name":"acme/api"}}`
	resp := ut.PerformRequest(e, http.MethodPost, "/v1/webhooks/github/org/"+env.orgID,
		&ut.Body{Body: strings.NewReader(body), Len: len(body)},
		ut.Header{Key: "X-GitHub-Event", Value: "push"},
		ut.Header{Key: "X-Hub-Signature-256", Value: "sha256=deadbeef"})
	if got := resp.Result().StatusCode(); got != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 body=%s", got, resp.Result().Body())
	}
}
