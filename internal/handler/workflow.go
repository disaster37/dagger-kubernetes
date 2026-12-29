package handler

import (
	"context"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/protocol/consts"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// handleOrgWorkflowsList lists the indexed workflow catalog.
func (s *Server) handleOrgWorkflowsList(ctx context.Context, c *app.RequestContext) {
	id, ok := s.resolveIdentity(ctx, c)
	if !ok {
		return
	}
	if s.workflows == nil {
		writeJSON(c, []*domain.WorkflowDef{})
		return
	}
	if !s.orgAllowed(ctx, id, c.Param("org")) {
		writeError(c, consts.StatusForbidden, "forbidden")
		return
	}
	defs, err := s.workflows.ListDefs(ctx, c.Param("org"), c.Query("project"))
	if err != nil {
		s.writeServiceError(c, err)
		return
	}
	writeJSON(c, defs)
}

type dispatchWorkflowRequest struct {
	ProjectID string         `json:"project_id"`
	Workflow  string         `json:"workflow"`
	Ref       string         `json:"ref"`
	Inputs    map[string]any `json:"inputs"`
}

// handleWorkflowDispatch manually triggers a workflow_dispatch run.
func (s *Server) handleWorkflowDispatch(ctx context.Context, c *app.RequestContext) {
	id, ok := s.resolveIdentity(ctx, c)
	if !ok {
		return
	}
	if s.workflows == nil {
		writeError(c, consts.StatusNotFound, "workflows disabled")
		return
	}
	if !s.orgAllowed(ctx, id, c.Param("org")) {
		writeError(c, consts.StatusForbidden, "forbidden")
		return
	}
	var req dispatchWorkflowRequest
	if !decodeBody(c, &req) {
		return
	}
	run, err := s.workflows.Dispatch(ctx, c.Param("org"), req.ProjectID, req.Workflow, req.Ref, req.Inputs, id)
	if err != nil {
		s.writeServiceError(c, err)
		return
	}
	c.JSON(consts.StatusCreated, run)
}

// handleOrgWorkflowRunsList lists workflow runs for an org.
func (s *Server) handleOrgWorkflowRunsList(ctx context.Context, c *app.RequestContext) {
	id, ok := s.resolveIdentity(ctx, c)
	if !ok {
		return
	}
	if s.workflows == nil {
		writeJSON(c, []*domain.WorkflowRun{})
		return
	}
	if !s.orgAllowed(ctx, id, c.Param("org")) {
		writeError(c, consts.StatusForbidden, "forbidden")
		return
	}
	runs, err := s.workflows.ListRuns(ctx, &domain.WorkflowRunFilter{
		OrgID: c.Param("org"), ProjectID: c.Query("project"), Status: c.Query("status"), Limit: queryLimit(c),
	})
	if err != nil {
		s.writeServiceError(c, err)
		return
	}
	writeJSON(c, runs)
}

// handleWorkflowRunGet returns a workflow run by id, scoped to its org.
func (s *Server) handleWorkflowRunGet(ctx context.Context, c *app.RequestContext) {
	id, ok := s.resolveIdentity(ctx, c)
	if !ok {
		return
	}
	if s.workflows == nil {
		writeError(c, consts.StatusNotFound, "workflows disabled")
		return
	}
	run, err := s.workflows.GetRun(ctx, c.Param("runID"))
	if err != nil {
		s.writeServiceError(c, err)
		return
	}
	if !s.orgAllowed(ctx, id, run.OrgID) {
		writeError(c, consts.StatusForbidden, "forbidden")
		return
	}
	writeJSON(c, run)
}

// handleWorkflowApprove approves a waiting workflow job.
func (s *Server) handleWorkflowApprove(ctx context.Context, c *app.RequestContext) {
	id, ok := s.resolveIdentity(ctx, c)
	if !ok {
		return
	}
	if s.workflows == nil {
		writeError(c, consts.StatusNotFound, "workflows disabled")
		return
	}
	run, err := s.workflows.Approve(ctx, c.Param("runID"), c.Param("job"), id)
	if err != nil {
		s.writeServiceError(c, err)
		return
	}
	writeJSON(c, run)
}

type rejectWorkflowRequest struct {
	Reason string `json:"reason"`
}

// handleWorkflowReject rejects a waiting workflow job.
func (s *Server) handleWorkflowReject(ctx context.Context, c *app.RequestContext) {
	id, ok := s.resolveIdentity(ctx, c)
	if !ok {
		return
	}
	if s.workflows == nil {
		writeError(c, consts.StatusNotFound, "workflows disabled")
		return
	}
	var req rejectWorkflowRequest
	if !decodeBody(c, &req) {
		return
	}
	run, err := s.workflows.Reject(ctx, c.Param("runID"), c.Param("job"), id, req.Reason)
	if err != nil {
		s.writeServiceError(c, err)
		return
	}
	writeJSON(c, run)
}

// handleArtifactsList lists artifacts for a run, scoped to the caller's org.
func (s *Server) handleArtifactsList(ctx context.Context, c *app.RequestContext) {
	id, ok := s.resolveIdentity(ctx, c)
	if !ok {
		return
	}
	if s.artifacts == nil {
		writeJSON(c, []string{})
		return
	}
	org := c.Query("org")
	if !s.orgAllowed(ctx, id, org) {
		writeError(c, consts.StatusForbidden, "forbidden")
		return
	}
	keys, err := s.artifacts.List(ctx, org, c.Query("project"), c.Query("run"))
	if err != nil {
		s.writeServiceError(c, err)
		return
	}
	writeJSON(c, keys)
}

// handleArtifactDownload streams an artifact by key, scoped to the caller's
// org (CWE-862).
func (s *Server) handleArtifactDownload(ctx context.Context, c *app.RequestContext) {
	id, ok := s.resolveIdentity(ctx, c)
	if !ok {
		return
	}
	if s.artifacts == nil {
		writeError(c, consts.StatusNotFound, "artifacts disabled")
		return
	}
	key := c.Query("key")
	if !s.artifactKeyAllowed(ctx, id, key) {
		writeError(c, consts.StatusForbidden, "forbidden")
		return
	}
	data, err := s.artifacts.Get(ctx, key)
	if err != nil {
		s.writeServiceError(c, err)
		return
	}
	c.Response.Header.Set("Content-Type", "application/octet-stream")
	c.SetStatusCode(consts.StatusOK)
	c.Response.SetBody(data)
}

// orgAllowed reports whether the caller may access resources scoped to org.
func (s *Server) orgAllowed(ctx context.Context, id *domain.Identity, org string) bool {
	if id == nil {
		return false
	}
	if id.Role == domain.RoleAdmin {
		return true
	}
	if org == "" || s.orgs == nil {
		return false
	}
	o, err := s.orgs.Resolve(ctx, org)
	if err != nil {
		return false
	}
	if id.OrgID != "" {
		return o.ID == id.OrgID
	}
	if id.UserID == "" {
		return false
	}
	member, err := s.orgs.IsOrgMember(ctx, o.ID, id.UserID)
	return err == nil && member
}

// artifactKeyAllowed reports whether the caller may read an artifact key.
// Keys are "artifacts/<org>/<project>/<run>/<name>"; the org segment must
// match the caller's org scope unless the caller is a global admin.
func (s *Server) artifactKeyAllowed(ctx context.Context, id *domain.Identity, key string) bool {
	if id == nil {
		return false
	}
	if id.Role == domain.RoleAdmin {
		return true
	}
	parts := strings.Split(key, "/")
	for i := 0; i+2 < len(parts); i++ {
		if parts[i] == "orgs" && parts[i+2] == "artifacts" {
			if !s.orgAllowed(ctx, id, parts[i+1]) {
				return false
			}
			// SEC-003: a per-run credential is confined to its own run's
			// artifacts. The key layout is
			// [prefix/]orgs/<org>/artifacts/<project>/<run>/<name>, so the
			// run segment must match the credential's RunID; an unparsable
			// key is denied.
			if id.Method == domain.AuthRunCredential {
				if i+4 >= len(parts) || parts[i+4] != id.RunID {
					return false
				}
			}
			return true
		}
	}
	return false
}

// runCredentialOwnRun enforces the own-run artifact binding for a per-run
// credential (SEC-003): a machine run credential may only write artifacts
// for the run it was minted for, so fork code can never poison another run's
// artifact keys or trigger its artifact-published workflows.
func runCredentialOwnRun(id *domain.Identity, runID string) bool {
	if id == nil {
		return false
	}
	if id.Method != domain.AuthRunCredential {
		return true
	}
	return runID != "" && runID == id.RunID
}

type completeWorkflowJobRequest struct {
	Outputs   map[string]string `json:"outputs"`
	Artifacts []string          `json:"artifacts"`
	Error     string            `json:"error"`
}

// handleWorkflowJobComplete records a runner-reported job completion.
func (s *Server) handleWorkflowJobComplete(ctx context.Context, c *app.RequestContext) {
	id, ok := s.resolveIdentity(ctx, c)
	if !ok {
		return
	}
	if s.workflows == nil {
		writeError(c, consts.StatusNotFound, "workflows disabled")
		return
	}
	run, err := s.workflows.GetRun(ctx, c.Param("runID"))
	if err != nil {
		s.writeServiceError(c, err)
		return
	}
	if !s.orgAllowed(ctx, id, run.OrgID) {
		writeError(c, consts.StatusForbidden, "forbidden")
		return
	}
	if !runTokenAllowed(c, run.RunTokenHash, run.PreviousRunTokenHash) {
		writeError(c, consts.StatusForbidden, "invalid run token")
		return
	}
	var req completeWorkflowJobRequest
	if !decodeBody(c, &req) {
		return
	}
	updated, err := s.workflows.CompleteJob(ctx, run.ID, c.Param("job"), req.Outputs, req.Artifacts, req.Error)
	if err != nil {
		s.writeServiceError(c, err)
		return
	}
	writeJSON(c, updated)
}

type artifactUploadRequest struct {
	Org       string `json:"org"`
	ProjectID string `json:"project_id"`
	RunID     string `json:"run_id"`
	Name      string `json:"name"`
	Data      []byte `json:"data"`
}

// handleArtifactUpload stores a workflow artifact (org member/admin).
func (s *Server) handleArtifactUpload(ctx context.Context, c *app.RequestContext) {
	id, ok := s.resolveIdentity(ctx, c)
	if !ok {
		return
	}
	if s.artifacts == nil {
		writeError(c, consts.StatusServiceUnavailable, "artifacts disabled")
		return
	}
	var req artifactUploadRequest
	if !decodeBody(c, &req) {
		return
	}
	if !s.orgAllowed(ctx, id, req.Org) {
		writeError(c, consts.StatusForbidden, "forbidden")
		return
	}
	// SEC-003: a per-run credential may only write artifacts for its own run.
	if !runCredentialOwnRun(id, req.RunID) {
		writeError(c, consts.StatusForbidden, "run credentials may only access their own run")
		return
	}
	key, err := s.artifacts.Put(ctx, req.Org, req.ProjectID, req.RunID, req.Name, req.Data)
	if err != nil {
		s.writeServiceError(c, err)
		return
	}
	if s.workflows != nil {
		if err := s.workflows.OnArtifactPublished(ctx, req.Org, req.ProjectID, req.RunID, req.Name, key); err != nil {
			s.logger.WithError(err).Warn("artifact workflow trigger failed")
		}
	}
	c.JSON(consts.StatusCreated, map[string]string{"key": key})
}
