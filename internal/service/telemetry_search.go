package service

import "github.com/disaster/dagger-kubernetes/internal/domain"

// LevelSpanIDs returns the base64 span IDs whose logs belong to the level
// rooted at focus (focus itself included). INTERNAL spans
// (dagger.io/ui.internal or name-internal per ci_steps.go) are excluded UNLESS
// they carry user signal: a failed span, or one with a meaningful exec
// view-model (HasMeaningfulExec). Without that exception an internal span that
// actually ran the user's command would lose its logs while the UI tree shows
// it — the Go/TS divergence fixed in ADR-074. Non-internal descendants are
// always kept. dagger.io/ui.encapsulate is a RENDERING
// rule (the UI/CI tree collapses its children) and deliberately does not scope
// logs: an encapsulate span and its descendants are collected like any other
// span, whatever the nesting depth.
// focus == "" or focus == root.SpanID selects the whole trace: the returned
// slice is then every NON-INTERNAL span ID (non-nil, possibly empty), never
// nil — a nil slice would mean "no span filter" and leak internal-span logs.
// found=false when focus is not present.
func LevelSpanIDs(root *domain.SpanNode, focus string) (ids []string, found bool) {
	if root == nil {
		return nil, focus == ""
	}
	if focus == "" {
		focus = root.SpanID
	}
	if focus == root.SpanID {
		ids = []string{}
		collect(root, 0, &ids)
		return ids, true
	}

	var target *domain.SpanNode
	var walk func(n *domain.SpanNode, depth int)
	walk = func(n *domain.SpanNode, depth int) {
		if n == nil || target != nil || depth > ciMaxAbsoluteDepth {
			return
		}
		if n.SpanID == focus {
			target = n
			return
		}
		for _, c := range n.Children {
			walk(c, depth+1)
		}
	}
	walk(root, 0)
	if target == nil {
		return nil, false
	}

	ids = []string{}
	collect(target, 0, &ids)
	return ids, true
}

// collect walks n's subtree appending span IDs (depth-capped), skipping internal
// spans unless they carry user signal. Rendering attributes do not narrow the
// walk: dagger.io/ui.encapsulate only collapses the span in the tree, so its
// descendants keep their logs in scope.
func collect(n *domain.SpanNode, depth int, ids *[]string) {
	if n == nil || depth > ciMaxAbsoluteDepth {
		return
	}
	if n.SpanID != "" && (!isInternalSpanNode(n) || keepsInternalLogs(n)) {
		*ids = append(*ids, n.SpanID)
	}
	for _, c := range n.Children {
		collect(c, depth+1, ids)
	}
}

// keepsInternalLogs reports whether an internal span still carries user signal
// and therefore keeps its logs in scope: it failed, or it has a meaningful exec
// view-model. Callers must run DeriveExec first (the handler does), because
// HasMeaningfulExec reads the derived Exec and never re-derives it.
func keepsInternalLogs(n *domain.SpanNode) bool {
	if n == nil {
		return false
	}
	if n.Status == "failed" {
		return true
	}
	return HasMeaningfulExec(n)
}

// HasMeaningfulExec reports whether a span carries an exec view-model worth
// showing: a command line, a declared entrypoint, env vars, a workdir/user, or
// an exit code (non-zero, or zero on a failed span). The entrypoint case keeps
// an internal Container.withEntrypoint span visible and inside LevelSpanIDs, so
// its logs are not silently dropped. It reads ONLY the already-derived
// node.Exec and node.Status — it duplicates no derivation — and mirrors
// ui/app/utils/spanTree.ts hasMeaningfulExec one-for-one (parity test:
// telemetry_search_test.go + ui/tests/span-tree.mjs).
func HasMeaningfulExec(n *domain.SpanNode) bool {
	if n == nil || n.Exec == nil {
		return false
	}
	exec := n.Exec
	if len(exec.Args) > 0 {
		return true
	}
	if len(exec.Entrypoint) > 0 {
		return true
	}
	if len(exec.Env) > 0 {
		return true
	}
	if exec.Cwd != "" {
		return true
	}
	if exec.User != "" {
		return true
	}
	if exec.ExitCode != nil {
		return *exec.ExitCode != 0 || n.Status == "failed"
	}
	return false
}

// isEncapsulateSpanNode reports whether n carries dagger.io/ui.encapsulate=true.
// The attribute is a RENDERING rule — the CI step tree (ci_steps.go) folds the
// span's children into it and never promotes them — and deliberately has no say
// in log scoping.
func isEncapsulateSpanNode(n *domain.SpanNode) bool {
	if n == nil {
		return false
	}
	return n.Attributes["dagger.io/ui.encapsulate"] == "true"
}

// isInternalSpanNode reports whether n is internal noise (attribute or name).
func isInternalSpanNode(n *domain.SpanNode) bool {
	if n == nil {
		return false
	}
	if n.Attributes["dagger.io/ui.internal"] == "true" {
		return true
	}
	return isInternalSpanName(n.Name)
}
