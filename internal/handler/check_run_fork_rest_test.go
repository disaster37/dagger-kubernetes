package handler

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/common/config"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/route"
	"github.com/sirupsen/logrus"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/repository"
	"github.com/disaster/dagger-kubernetes/internal/service"
)

// newCheckRestEngine registers the check-run REST routes exercised by the fork
// approval tests.
func newCheckRestEngine(s *Server) *route.Engine {
	e := route.NewEngine(config.NewOptions(nil))
	e.POST("/api/v1/checks/runs/:id/approve", s.handleCheckRunApprove)
	e.POST("/api/v1/checks/runs/:id/rerun", s.handleCheckRunRerun)
	return e
}

// newCheckRestEnv wires a ChecksService backed by the env's Raft store and seeds
// one check run.
func newCheckRestEnv(t *testing.T, record *domain.CheckRunRecord) *testEnv {
	t.Helper()
	env := newTestEnv(t)
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	env.server.checks = service.NewChecksService(
		repository.NewForgeSourceRepo(env.store), nil, nil, nil, nil,
		repository.NewCheckRunRepo(env.store), nil, nil, "https://supv.example.com", "", logger,
	)
	record.OrgID = env.orgID
	if err := repository.NewCheckRunRepo(env.store).Upsert(context.Background(), record); err != nil {
		t.Fatalf("seed check run: %v", err)
	}
	return env
}

// TestForkCheckRunRestApproveAndRerunForbidden proves a fork run can never be
// released or re-dispatched over REST, even by an org admin: only the
// forge-verified PR comment tag releases it (SEC-003).
func TestForkCheckRunRestApproveAndRerunForbidden(t *testing.T) {
	env := newCheckRestEnv(t, &domain.CheckRunRecord{
		ID: "check-fork", Repo: "acme/repo", SHA: "sha1", Status: "waiting_approval",
		IsFork: true, PRNumber: 7, Provider: domain.ForgeGitHub,
	})
	token, user := env.createUserAndToken(t)
	if err := env.server.orgs.SetMember(context.Background(), env.orgID, user.ID, domain.OrgAdmin); err != nil {
		t.Fatalf("set member: %v", err)
	}
	e := newCheckRestEngine(env.server)

	const wantBody = "fork runs require a verified PR comment tag"
	for _, tc := range []struct {
		name string
		path string
		body string
	}{
		{name: "approve", path: "/api/v1/checks/runs/check-fork/approve", body: `{"include_secrets":true}`},
		{name: "rerun", path: "/api/v1/checks/runs/check-fork/rerun", body: `{"module": "go"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := ut.PerformRequest(e, http.MethodPost, tc.path,
				&ut.Body{Body: strings.NewReader(tc.body), Len: len(tc.body)},
				ut.Header{Key: "Authorization", Value: token},
				ut.Header{Key: "Content-Type", Value: "application/json"})
			if got := resp.Result().StatusCode(); got != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 (body=%s)", got, resp.Result().Body())
			}
			if body := string(resp.Result().Body()); !strings.Contains(body, wantBody) {
				t.Fatalf("body = %q, want %q", body, wantBody)
			}
		})
	}
	// The record is untouched: still waiting for a verified tag.
	rec, err := repository.NewCheckRunRepo(env.store).Get(context.Background(), "check-fork")
	if err != nil {
		t.Fatalf("reload record: %v", err)
	}
	if rec.Status != "waiting_approval" || rec.ApprovedAt != nil {
		t.Fatalf("record = %+v, want an untouched waiting_approval run", rec)
	}
}

// TestTrustedCheckRunRestRerunAllowed proves a trusted (non-fork) run still uses
// the REST rerun path: the fork prohibition is scoped to fork runs.
func TestTrustedCheckRunRestRerunAllowed(t *testing.T) {
	env := newCheckRestEnv(t, &domain.CheckRunRecord{
		ID: "check-trusted", Repo: "acme/repo", SHA: "sha2", Status: "failed",
		Provider: domain.ForgeGitHub,
	})
	token, user := env.createUserAndToken(t)
	if err := env.server.orgs.SetMember(context.Background(), env.orgID, user.ID, domain.OrgMember); err != nil {
		t.Fatalf("set member: %v", err)
	}
	e := newCheckRestEngine(env.server)
	resp := ut.PerformRequest(e, http.MethodPost, "/api/v1/checks/runs/check-trusted/rerun",
		&ut.Body{Body: strings.NewReader(`{}`), Len: 2},
		ut.Header{Key: "Authorization", Value: token},
		ut.Header{Key: "Content-Type", Value: "application/json"})
	// The rerun itself needs a configured runner, so the status only has to prove
	// the fork gate was not the reason for a rejection.
	if got := resp.Result().StatusCode(); got == http.StatusForbidden {
		t.Fatalf("trusted rerun = 403 (%s); the fork gate must not apply", resp.Result().Body())
	}
}
