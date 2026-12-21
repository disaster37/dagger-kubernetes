package service

import (
	"strings"
)

// Trace origin / run-kind constants (issue #91, D9).
const (
	TraceOriginUser             = "user"
	TraceOriginDaggerKubernetes = "dagger-kubernetes"
	TraceOriginRemoteCI         = "remote-ci"

	TraceRunKindChecks   = "checks"
	TraceRunKindWorkflow = "workflow"
)

// ClassifyTraceOrigin determines the Origin and RunKind for an ingested trace
// (issue #91, D9). Precedence: check correlation > workflow correlation >
// remote-CI (telemetry-mode repo) > user.
//
//   - hasCheckCorrelation: AttributeCheckTrace found a matching CheckRunRecord.
//   - hasWorkflowCorrelation: the trace ID matches a WorkflowJobRun.TraceID.
//   - telemetryRepos: set of lowercased canonical repo names for the org with
//     Mode() == "telemetry".
func ClassifyTraceOrigin(ciProvider, ciRepo string, hasCheckCorrelation, hasWorkflowCorrelation bool, telemetryRepos map[string]bool) (origin, runKind string) {
	if hasCheckCorrelation {
		return TraceOriginDaggerKubernetes, TraceRunKindChecks
	}
	if hasWorkflowCorrelation {
		return TraceOriginDaggerKubernetes, TraceRunKindWorkflow
	}
	if ciProvider != "" && ciRepo != "" && telemetryRepos[strings.ToLower(ciRepo)] {
		return TraceOriginRemoteCI, ""
	}
	return TraceOriginUser, ""
}
