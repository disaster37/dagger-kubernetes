package integration

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/observ"
	"github.com/disaster/dagger-kubernetes/internal/service"
)

// seedRateLimitSource seals a second GitHub source in the same organization so
// the per-org limit can be exercised across sources.
func seedRateLimitSource(t *testing.T, env *issue91Env, id, repoName, secret string) {
	t.Helper()
	ctx := context.Background()
	tokenCT, err := env.secrets.SealRaw(domain.SecretScopeOrg, issue91Org, issue91ForgeToken)
	if err != nil {
		t.Fatalf("seal forge token: %v", err)
	}
	secretCT, err := env.secrets.SealRaw(domain.SecretScopeOrg, issue91Org, secret)
	if err != nil {
		t.Fatalf("seal webhook secret: %v", err)
	}
	src := &domain.ForgeSource{
		ID: id, OrgID: issue91Org, Provider: domain.ForgeGitHub,
		BaseURL: env.github.URL, Repo: repoName,
		TokenCiphertext: tokenCT, WebhookSecretCiphertext: secretCT,
	}
	if err := env.forgeRepo.Upsert(ctx, src); err != nil {
		t.Fatalf("seed source %s: %v", id, err)
	}
}

// TestWebhookRateLimit covers the issue #91 D10 application-level webhook rate
// limiter at the HTTP boundary: per-source and per-org sliding-window counters,
// independent keys, the disabled switch, and the 429 + Retry-After mapping.
//
// The 60s window expiry itself is covered by the service unit test
// (internal/service/webhook_ratelimit_test.go); the limiter has no injectable
// clock, so an integration test would have to sleep a full window.
func TestWebhookRateLimit(t *testing.T) {
	checkRunner := &recordingCheckRunner{}
	env := newIssue91Env(t, checkRunner, nil)
	seedRateLimitSource(t, env, "src-2", "acme/repo2", "webhook-secret-2")
	env.setSetting(t, issue91Repo, domain.EnrollmentModeChecks)

	t.Run("per source limit returns 429 with retry-after", func(t *testing.T) {
		env.checks.WithRateLimiter(service.NewWebhookRateLimiter(true, 2, 100, 0, observ.NewTestLogger()))

		for i := 0; i < 2; i++ {
			sha := fmt.Sprintf("ratelimit%02dsha", i)
			resp, body := env.post(t, "push", pushPayload(issue91Repo, sha)) //nolint:bodyclose // post closes the body
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("delivery %d status = %d body=%s", i+1, resp.StatusCode, body)
			}
		}
		resp, body := env.post(t, "push", pushPayload(issue91Repo, "ratelimit99sha")) //nolint:bodyclose // post closes the body
		if resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("third delivery status = %d, want 429 (body=%s)", resp.StatusCode, body)
		}
		if got := resp.Header.Get("Retry-After"); got != "60" {
			t.Fatalf("Retry-After = %q, want 60", got)
		}
		if got := checkRunner.count(); got != 2 {
			t.Fatalf("dispatched jobs = %d, want 2: a rate-limited delivery must not dispatch", got)
		}
		if env.checkRunExists(t, checkRunID("ratelimit99sha")) {
			t.Fatal("a rate-limited delivery must not create a check run record")
		}
	})

	t.Run("per org limit spans sources", func(t *testing.T) {
		// Generous per-source limit, tight per-org limit.
		env.checks.WithRateLimiter(service.NewWebhookRateLimiter(true, 100, 2, 0, observ.NewTestLogger()))
		before := checkRunner.count()

		if resp, body := env.post(t, "push", pushPayload(issue91Repo, "orglimit01sha")); resp.StatusCode != http.StatusOK { //nolint:bodyclose // post closes the body
			t.Fatalf("delivery 1 status = %d body=%s", resp.StatusCode, body)
		}
		if resp, body := env.postTo(t, "src-2", "push", "webhook-secret-2", pushPayload("acme/repo2", "orglimit02sha")); resp.StatusCode != http.StatusOK { //nolint:bodyclose // post closes the body
			t.Fatalf("delivery 2 status = %d body=%s", resp.StatusCode, body)
		}
		resp, body := env.postTo(t, "src-2", "push", "webhook-secret-2", pushPayload("acme/repo2", "orglimit03sha")) //nolint:bodyclose // post closes the body
		if resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("delivery 3 status = %d, want 429 across sources in one org (body=%s)", resp.StatusCode, body)
		}
		if got := resp.Header.Get("Retry-After"); got != "60" {
			t.Fatalf("Retry-After = %q, want 60", got)
		}
		if got := checkRunner.count() - before; got != 2 {
			t.Fatalf("dispatched jobs = %d, want 2", got)
		}
	})

	t.Run("sources have independent windows", func(t *testing.T) {
		env.checks.WithRateLimiter(service.NewWebhookRateLimiter(true, 1, 100, 0, observ.NewTestLogger()))
		before := checkRunner.count()

		if resp, _ := env.post(t, "push", pushPayload(issue91Repo, "isolation1sha")); resp.StatusCode != http.StatusOK { //nolint:bodyclose // post closes the body
			t.Fatalf("first src-1 delivery status = %d", resp.StatusCode)
		}
		if resp, _ := env.post(t, "push", pushPayload(issue91Repo, "isolation2sha")); resp.StatusCode != http.StatusTooManyRequests { //nolint:bodyclose // post closes the body
			t.Fatalf("second src-1 delivery status = %d, want 429", resp.StatusCode)
		}
		// src-2 has its own window, so it is unaffected.
		if resp, body := env.postTo(t, "src-2", "push", "webhook-secret-2", pushPayload("acme/repo2", "isolation3sha")); resp.StatusCode != http.StatusOK { //nolint:bodyclose // post closes the body
			t.Fatalf("src-2 delivery status = %d body=%s", resp.StatusCode, body)
		}
		if got := checkRunner.count() - before; got != 2 {
			t.Fatalf("dispatched jobs = %d, want 2", got)
		}
	})

	t.Run("disabled limiter never rejects", func(t *testing.T) {
		env.checks.WithRateLimiter(service.NewWebhookRateLimiter(false, 1, 1, 0, observ.NewTestLogger()))
		before := checkRunner.count()

		for i := 0; i < 3; i++ {
			sha := fmt.Sprintf("disabled%02dsha", i)
			resp, body := env.post(t, "push", pushPayload(issue91Repo, sha)) //nolint:bodyclose // post closes the body
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("delivery %d status = %d body=%s", i+1, resp.StatusCode, body)
			}
		}
		if got := checkRunner.count() - before; got != 3 {
			t.Fatalf("dispatched jobs = %d, want 3", got)
		}
	})

	t.Run("rejected deliveries stay unauthenticated first", func(t *testing.T) {
		env.checks.WithRateLimiter(service.NewWebhookRateLimiter(true, 1, 1, 0, observ.NewTestLogger()))

		// A bad signature is rejected before the limiter consumes a slot, so a
		// flood of forged deliveries cannot exhaust a repo's budget.
		for i := 0; i < 3; i++ {
			resp, _ := env.postTo(t, issue91SourceID, "push", "wrong-secret", pushPayload(issue91Repo, "forgedsha")) //nolint:bodyclose // post closes the body
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("forged delivery %d status = %d, want 401", i+1, resp.StatusCode)
			}
		}
		if resp, body := env.post(t, "push", pushPayload(issue91Repo, "legitsha")); resp.StatusCode != http.StatusOK { //nolint:bodyclose // post closes the body
			t.Fatalf("legitimate delivery status = %d body=%s", resp.StatusCode, body)
		}
	})
}
