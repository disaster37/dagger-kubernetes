package handler

import (
	"fmt"

	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// graphQLReadRootFields is the read-only root-selection allowlist a machine
// credential may reach (SEC-001). It is deny-default: any root field that is not
// listed here, any mutation, and any unparsable document is refused. The set is
// the candidate list from the approved plan; it is deliberately narrow and only
// grows when the pinned-CLI proof shows an operation is required AND it can be
// scoped safely.
var graphQLReadRootFields = map[string]struct{}{
	"user":         {},
	"org":          {},
	"trace":        {},
	"traces":       {},
	"checks":       {},
	"moduleChecks": {},
	"billingUsage": {},
}

// graphQLGateError describes why a machine credential was refused at /query.
type graphQLGateError struct {
	reason string
	// unknownOp is true when the document could not be parsed or the requested
	// operation does not exist: a fail-closed parse failure, not a policy
	// decision.
	unknownOp bool
}

func (e *graphQLGateError) Error() string { return e.reason }

// errGraphQLDenied builds a deny decision for a machine credential.
func errGraphQLDenied(format string, args ...any) *graphQLGateError {
	return &graphQLGateError{reason: fmt.Sprintf(format, args...)}
}

// authorizeGraphQLRequest applies the credential policy to a /query request.
// Human credentials (JWT session or personal dct_) are unaffected: their
// existing resolver-side org checks stay authoritative. Every machine
// credential — service account, trusted run, fork run, engine and legacy — must
// pass the read-only root-field gate, and the credential's own allowlist decided
// earlier in resolveIdentity whether /query was reachable at all.
//
// The gate inspects operation type AND every root selection (including the ones
// reached through root-level fragment spreads and inline fragments). It never
// gates on the operation NAME: an operation called "GetOrgCLINotice" is judged
// by its root selections (`org`), not by its name (ADR-053 revision).
func authorizeGraphQLRequest(id *domain.Identity, query, operationName string) *graphQLGateError {
	if id == nil || !id.IsMachineCredential() {
		return nil
	}
	roots, mutation, err := graphQLRootSelections(query, operationName)
	if err != nil {
		return &graphQLGateError{reason: err.Error(), unknownOp: true}
	}
	if mutation {
		return errGraphQLDenied("graphql mutations are not allowed for this credential")
	}
	for _, root := range roots {
		if _, ok := graphQLReadRootFields[root]; !ok {
			return errGraphQLDenied("graphql root field %q is not allowed for this credential", root)
		}
	}
	return nil
}

// graphQLRootSelections parses query and returns its root-level field names. It
// reports mutation=true for any non-query operation (mutation or subscription).
// Unknown operation names, ambiguous anonymous documents and unknown fragments
// are errors: the caller fails closed.
func graphQLRootSelections(query, operationName string) (roots []string, mutation bool, err error) {
	if query == "" {
		return nil, false, fmt.Errorf("empty graphql query")
	}
	doc, perr := parser.ParseQuery(&ast.Source{Input: query})
	if perr != nil {
		return nil, false, fmt.Errorf("invalid graphql document")
	}
	op, err := selectOperation(doc, operationName)
	if err != nil {
		return nil, false, err
	}
	if op.Operation != ast.Query {
		return nil, true, nil
	}
	fragments := make(map[string]*ast.FragmentDefinition, len(doc.Fragments))
	for _, f := range doc.Fragments {
		fragments[f.Name] = f
	}
	roots, err = rootFieldsOf(op.SelectionSet, fragments, 0)
	if err != nil {
		return nil, false, err
	}
	if len(roots) == 0 {
		return nil, false, fmt.Errorf("graphql operation selects no root field")
	}
	return roots, false, nil
}

// selectOperation picks the operation to inspect: by name when given, otherwise
// the single operation in the document. Ambiguity is an error (fail closed).
func selectOperation(doc *ast.QueryDocument, operationName string) (*ast.OperationDefinition, error) {
	if operationName != "" {
		for _, op := range doc.Operations {
			if op.Name == operationName {
				return op, nil
			}
		}
		return nil, fmt.Errorf("unknown graphql operation name")
	}
	if len(doc.Operations) != 1 {
		return nil, fmt.Errorf("graphql operation name is required")
	}
	return doc.Operations[0], nil
}

// maxGraphQLFragmentDepth bounds fragment nesting so a hostile document cannot
// drive unbounded recursion.
const maxGraphQLFragmentDepth = 16

// rootFieldsOf collects the field names selected at the root of set, expanding
// root-level fragments. Nested selection sets are not walked: only the root
// fields decide reachability.
func rootFieldsOf(set ast.SelectionSet, fragments map[string]*ast.FragmentDefinition, depth int) ([]string, error) {
	if depth > maxGraphQLFragmentDepth {
		return nil, fmt.Errorf("graphql fragment nesting too deep")
	}
	out := make([]string, 0, len(set))
	for _, sel := range set {
		switch s := sel.(type) {
		case *ast.Field:
			out = append(out, s.Name)
		case *ast.InlineFragment:
			nested, err := rootFieldsOf(s.SelectionSet, fragments, depth+1)
			if err != nil {
				return nil, err
			}
			out = append(out, nested...)
		case *ast.FragmentSpread:
			frag, ok := fragments[s.Name]
			if !ok {
				return nil, fmt.Errorf("unknown graphql fragment")
			}
			nested, err := rootFieldsOf(frag.SelectionSet, fragments, depth+1)
			if err != nil {
				return nil, err
			}
			out = append(out, nested...)
		default:
			return nil, fmt.Errorf("unsupported graphql selection")
		}
	}
	return out, nil
}
