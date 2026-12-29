package handler

import (
	"strconv"
	"testing"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// TestAuthorizeGraphQLRequest covers the SEC-001 credential gate: machine
// credentials reach only read-only root fields, and the decision is made on the
// operation type plus every root selection — never on the operation name.
func TestAuthorizeGraphQLRequest(t *testing.T) {
	human := &domain.Identity{Method: domain.AuthAPIToken, UserID: "u-1"}
	personalJWT := &domain.Identity{Method: domain.AuthJWT, UserID: "u-1"}
	ci := &domain.Identity{Method: domain.AuthServiceAccountToken, ServiceScope: string(domain.ServiceScopeCI), OrgID: "org-1"}
	trustedRun := &domain.Identity{Method: domain.AuthRunCredential, RunID: "check-1", OrgID: "org-1", Repo: "acme/repo"}
	forkRun := &domain.Identity{Method: domain.AuthRunCredential, RunID: "check-fork-1", OrgID: "org-1", Repo: "acme/repo", IsForkRun: true}
	engine := &domain.Identity{Method: domain.AuthEngineToken, OrgID: "org-1"}

	cases := []struct {
		name      string
		id        *domain.Identity
		query     string
		opName    string
		wantDeny  bool
		wantParse bool
	}{
		{
			name:  "human credentials are not gated here",
			id:    human,
			query: `{ sources { nodes { id } } }`,
		},
		{
			name:  "personal token mutations keep their resolver checks",
			id:    personalJWT,
			query: `mutation { rerunChecks(id: "x") { id } }`,
		},
		{
			name:  "machine read root field is allowed",
			id:    ci,
			query: `query GetUser { user { id username } }`,
		},
		{
			// The gate judges root selections, not the operation name: the
			// operation called GetOrgCLINotice selects org, which is allowed.
			name:  "operation name is not the gate",
			id:    trustedRun,
			query: `query GetOrgCLINotice { org { cliNotice { message } } }`,
		},
		{
			name:     "machine mutation is denied",
			id:       ci,
			query:    `mutation { createQuickstartOrg(name: "x") { id } }`,
			wantDeny: true,
		},
		{
			name:     "org-wide integration metadata is denied",
			id:       trustedRun,
			query:    `{ sources { nodes { id } } }`,
			wantDeny: true,
		},
		{
			name:     "denied root field hidden inside a fragment",
			id:       forkRun,
			query:    `query { ...F } fragment F on Query { sourceRepositories { id } }`,
			wantDeny: true,
		},
		{
			name:     "denied root field hidden inside an inline fragment",
			id:       forkRun,
			query:    `{ ... on Query { githubConnection { id } } }`,
			wantDeny: true,
		},
		{
			name:     "mixed roots are denied when any root is denied",
			id:       forkRun,
			query:    `{ trace(id: "abc") { id } repo { id } }`,
			wantDeny: true,
		},
		{
			name:  "fork credential may read its own traces",
			id:    forkRun,
			query: `{ traces { nodes { id } } }`,
		},
		{
			name:     "engine credential is denied entirely",
			id:       engine,
			query:    `mutation { rerunChecks(id: "x") { id } }`,
			wantDeny: true,
		},
		{
			name:     "unparsable document fails closed",
			id:       ci,
			query:    `{ user { `,
			wantDeny: true, wantParse: true,
		},
		{
			name:     "empty document fails closed",
			id:       ci,
			query:    ``,
			wantDeny: true, wantParse: true,
		},
		{
			name:     "unknown operation name fails closed",
			id:       ci,
			query:    `query A { user { id } }`,
			opName:   "B",
			wantDeny: true, wantParse: true,
		},
		{
			name:     "ambiguous anonymous document fails closed",
			id:       ci,
			query:    `query A { user { id } } query B { user { id } }`,
			wantDeny: true, wantParse: true,
		},
		{
			name:     "unknown fragment fails closed",
			id:       ci,
			query:    `{ ...Missing }`,
			wantDeny: true, wantParse: true,
		},
		{
			// Deny-default: a root field outside the allowlist is refused even
			// when it is only the introspection typename.
			name:     "root field outside the allowlist is denied",
			id:       ci,
			query:    `query Empty { __typename }`,
			wantDeny: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := authorizeGraphQLRequest(tc.id, tc.query, tc.opName)
			if tc.wantDeny && err == nil {
				t.Fatalf("query %q must be denied", tc.query)
			}
			if !tc.wantDeny && err != nil {
				t.Fatalf("query %q must be allowed, got %q", tc.query, err.reason)
			}
			if tc.wantParse && (err == nil || !err.unknownOp) {
				t.Fatalf("a parse/operation failure must fail closed as unknownOp, got %+v", err)
			}
		})
	}
}

// TestGraphQLRootSelectionDepthIsBounded proves a hostile fragment chain cannot
// drive unbounded recursion.
func TestGraphQLRootSelectionDepthIsBounded(t *testing.T) {
	query := `{ ...F0 }`
	for i := 0; i < maxGraphQLFragmentDepth+2; i++ {
		query += " fragment F" + strconv.Itoa(i) + " on Query { ...F" + strconv.Itoa(i+1) + " }"
	}
	query += " fragment F" + strconv.Itoa(maxGraphQLFragmentDepth+2) + " on Query { user { id } }"

	err := authorizeGraphQLRequest(&domain.Identity{Method: domain.AuthRunCredential, RunID: "check-1"}, query, "")
	if err == nil || !err.unknownOp {
		t.Fatalf("a too-deep fragment chain must fail closed, got %+v", err)
	}
}
