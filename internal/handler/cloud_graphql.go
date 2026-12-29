package handler

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"github.com/sirupsen/logrus"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/repository"
)

// handleCloudGraphQL implements POST /query using graphql-go's schema.Exec
// directly from the Hertz request body (no net/http in this package).
func (s *Server) handleCloudGraphQL(ctx context.Context, c *app.RequestContext) {
	if s.cloudGraphQL == nil {
		writeError(c, consts.StatusNotFound, "graphql disabled")
		return
	}
	id, ok := s.resolveIdentity(ctx, c)
	if !ok {
		return
	}
	var req struct {
		Query         string         `json:"query"`
		OperationName string         `json:"operationName"`
		Variables     map[string]any `json:"variables"`
	}
	if !decodeBody(c, &req) {
		return
	}
	// SEC-001: machine credentials are limited to a read-only root-field
	// allowlist; the request is refused before any resolver runs.
	if gateErr := authorizeGraphQLRequest(id, req.Query, req.OperationName); gateErr != nil {
		s.logger.WithFields(logrus.Fields{
			"auth_method":    id.Method,
			"service_scope":  id.ServiceScope,
			"is_fork_run":    id.IsForkRun,
			"operation_name": req.OperationName,
			"reason":         gateErr.reason,
			"parse_failure":  gateErr.unknownOp,
		}).Warn("graphql request denied by credential policy")
		writeError(c, consts.StatusForbidden, gateErr.reason)
		return
	}
	execCtx := repository.WithGraphQLIdentity(ctx, repository.GraphQLIdentity{
		UserID: id.UserID,
		OrgID:  id.OrgID,
		RunID:  id.RunID,
		Repo:   id.Repo,
		IsFork: id.IsForkRun,
	})
	started := time.Now()
	out := runCloudGraphQL(s, execCtx, req.Query, req.OperationName, req.Variables)
	if s.cfg != nil && s.cfg.GraphQLLogQueries {
		// Never log the query text: it can contain repository names and tokens.
		// The hash plus the byte length identify a repeated query across a
		// capture session.
		s.logger.WithFields(logrus.Fields{
			"operation_name": req.OperationName,
			"query_bytes":    len(req.Query),
			"query_sha256":   fmt.Sprintf("%x", sha256.Sum256([]byte(req.Query))),
			"exec_ms":        time.Since(started).Milliseconds(),
			"errors":         graphqlResponseHasErrors(out),
		}).Debug("cloud graphql query")
	}
	c.Response.Header.SetContentTypeBytes([]byte("application/json"))
	c.SetStatusCode(consts.StatusOK)
	c.Response.SetBody(out)
}

// graphQLPanicResponse is returned when execution panics outside the library's
// own recover: a well-formed GraphQL error, never a broken or partial body.
var graphQLPanicResponse = []byte(`{"data":null,"errors":[{"message":"internal error"}]}`)

// runCloudGraphQL executes the query behind a recover. A panic must not take
// down the Hertz handler; it becomes a GraphQL error response and a log line
// (control characters stripped so a crafted name cannot inject log lines).
func runCloudGraphQL(s *Server, ctx context.Context, query, operationName string, variables map[string]any) (out []byte) {
	defer func() {
		if r := recover(); r != nil {
			s.logger.WithField("panic", domain.StripControl(fmt.Sprint(r))).Error("cloud graphql request panicked")
			out = graphQLPanicResponse
		}
	}()
	return s.cloudGraphQL.Exec(ctx, query, operationName, variables)
}

// graphqlResponseHasErrors reports whether a GraphQL response body carries an
// "errors" member (a validation or resolver failure).
func graphqlResponseHasErrors(body []byte) bool {
	var resp struct {
		Errors []json.RawMessage `json:"errors"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return true
	}
	return len(resp.Errors) > 0
}
