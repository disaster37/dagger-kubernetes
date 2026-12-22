package service

import (
	"strings"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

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

	var target, targetParent *domain.SpanNode
	var walk func(n, parent *domain.SpanNode, depth int)
	walk = func(n, parent *domain.SpanNode, depth int) {
		if n == nil || target != nil || depth > ciMaxAbsoluteDepth {
			return
		}
		if n.SpanID == focus {
			target = n
			targetParent = parent
			return
		}
		for _, c := range n.Children {
			walk(c, n, depth+1)
		}
	}
	walk(root, nil, 0)
	if target == nil {
		return nil, false
	}

	ids = []string{}
	collect(target, 0, &ids)
	// The 1.0-beta engine logs exec stdout/stderr on the enclosing
	// Container.withExec span while the user clicks/focuses the exec.run child.
	// Keep the paired parent in scope too so focusing exec.run shows its output.
	if pair := execLogPairParent(target, targetParent); pair != nil &&
		pair.SpanID != "" && spanInLogScope(pair) && !spanIDsContain(ids, pair.SpanID) {
		ids = append(ids, pair.SpanID)
	}
	return ids, true
}

// spanIDsContain reports whether ids already holds spanID.
func spanIDsContain(ids []string, spanID string) bool {
	for _, id := range ids {
		if id == spanID {
			return true
		}
	}
	return false
}

// collect walks n's subtree appending span IDs (depth-capped), skipping internal
// spans unless they carry user signal. Rendering attributes do not narrow the
// walk: dagger.io/ui.encapsulate only collapses the span in the tree, so its
// descendants keep their logs in scope.
func collect(n *domain.SpanNode, depth int, ids *[]string) {
	if n == nil || depth > ciMaxAbsoluteDepth {
		return
	}
	if n.SpanID != "" && spanInLogScope(n) {
		*ids = append(*ids, n.SpanID)
	}
	for _, c := range n.Children {
		collect(c, depth+1, ids)
	}
}

// spanInLogScope reports whether a span's logs belong in the search span set:
// non-internal spans always, internal spans only when they carry user signal.
func spanInLogScope(n *domain.SpanNode) bool {
	return n != nil && (!isInternalSpanNode(n) || keepsInternalLogs(n))
}

// execLogPairParent returns the parent span whose log records belong to focus
// when the engine splits an exec into a definition span and a run span. In the
// 1.0-beta engine exec.run (dagger.io/ui.passthrough=true) carries the run
// outcome while stdout/stderr are logged on the enclosing Container.withExec
// span with the same dagger.io/dag.digest (or the same command line). Returns
// nil when focus is not such a run span. Mirrors execLogPairParent in
// ui/app/utils/spanTree.ts.
func execLogPairParent(focus, parent *domain.SpanNode) *domain.SpanNode {
	if focus == nil || parent == nil {
		return nil
	}
	if !isExecRunSpan(focus) || !isContainerWithExecSpan(parent) {
		return nil
	}
	if !sameExecOperation(focus, parent) {
		return nil
	}
	return parent
}

// isExecRunSpan reports whether n is the engine's inner exec.run span.
func isExecRunSpan(n *domain.SpanNode) bool {
	return n != nil && strings.EqualFold(strings.TrimSpace(n.Name), "exec.run")
}

// isContainerWithExecSpan reports whether n is a Container.withExec definition
// span (excluding the "resume withExec" metadata spans).
func isContainerWithExecSpan(n *domain.SpanNode) bool {
	if n == nil {
		return false
	}
	lower := strings.ToLower(n.Name)
	return strings.Contains(lower, "withexec") && !strings.Contains(lower, "resume")
}

// sameExecOperation reports whether two spans describe the same exec operation:
// same non-empty dagger.io/dag.digest when either carries one, otherwise the
// same derived argv.
func sameExecOperation(a, b *domain.SpanNode) bool {
	da := strings.TrimSpace(a.Attributes["dagger.io/dag.digest"])
	db := strings.TrimSpace(b.Attributes["dagger.io/dag.digest"])
	if da != "" || db != "" {
		return da != "" && da == db
	}
	aa, bb := execCommandArgs(a.Exec), execCommandArgs(b.Exec)
	if len(aa) == 0 || len(aa) != len(bb) {
		return false
	}
	for i := range aa {
		if aa[i] != bb[i] {
			return false
		}
	}
	return true
}

// execCommandArgs returns the command line of an exec view-model.
func execCommandArgs(e *domain.ExecInfo) []string {
	if e == nil {
		return nil
	}
	if len(e.Args) > 0 {
		return e.Args
	}
	if e.Command != "" {
		return []string{e.Command}
	}
	return nil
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
// showing: a command line, a declared entrypoint, env vars, a workdir/user (on
// a non-internal span only), or an exit code (non-zero, or zero on a failed
// span). The entrypoint case keeps an internal Container.withEntrypoint span
// visible and inside LevelSpanIDs, so its logs are not silently dropped, while
// a hidden config-only span (internal Container.withWorkdir/withUser carrying
// only cwd/user) is NOT meaningful and stays folded with its content logs out
// of scope. It reads ONLY the already-derived node.Exec and node.Status — it
// duplicates no derivation — and mirrors ui/app/utils/spanTree.ts
// hasMeaningfulExec one-for-one (parity test: telemetry_search_test.go +
// ui/tests/span-tree.mjs).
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
	if !isInternalSpanNode(n) && (exec.Cwd != "" || exec.User != "") {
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
