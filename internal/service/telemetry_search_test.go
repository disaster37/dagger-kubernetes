package service

import (
	"fmt"
	"testing"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// assertIDs compares the collected span IDs with the expected DFS order.
func assertIDs(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("ids = %v, want %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("ids = %v, want %v", got, want)
		}
	}
}

func TestLevelSpanIDs(t *testing.T) {
	// root
	//  ├── build (visible)
	//  │    ├── GET /query (internal by name)
	//  │    │    └── compile (visible, kept)
	//  │    └── test (visible)
	//  └── passthrough (transparent, kept)
	//       └── lint (visible)
	compile := span("compile", "internal", "compile", "success", nil)
	internal := span("internal", "build", "GET /query", "success", nil, compile)
	test := span("test", "build", "test", "success", nil)
	build := span("build", "root", "build", "success", nil, internal, test)
	lint := span("lint", "pass", "lint", "success", nil)
	passthrough := span("pass", "root", "passthrough", "success", map[string]string{"dagger.io/ui.passthrough": "true"}, lint)
	root := span("root", "", "root", "success", nil, build, passthrough)

	tests := []struct {
		name      string
		root      *domain.SpanNode
		focus     string
		wantIDs   []string
		wantFound bool
	}{
		{
			name:      "empty focus selects whole trace",
			root:      root,
			focus:     "",
			wantIDs:   []string{"root", "build", "compile", "test", "pass", "lint"},
			wantFound: true,
		},
		{
			name:      "root focus selects whole trace",
			root:      root,
			focus:     "root",
			wantIDs:   []string{"root", "build", "compile", "test", "pass", "lint"},
			wantFound: true,
		},
		{
			name:      "leaf focus",
			root:      root,
			focus:     "test",
			wantIDs:   []string{"test"},
			wantFound: true,
		},
		{
			name:      "subtree focus includes descendants",
			root:      root,
			focus:     "build",
			wantIDs:   []string{"build", "compile", "test"},
			wantFound: true,
		},
		{
			name:      "internal span excluded but non-internal child kept",
			root:      root,
			focus:     "internal",
			wantIDs:   []string{"compile"},
			wantFound: true,
		},
		{
			name:      "passthrough span kept",
			root:      root,
			focus:     "pass",
			wantIDs:   []string{"pass", "lint"},
			wantFound: true,
		},
		{
			name:      "missing focus",
			root:      root,
			focus:     "nope",
			wantIDs:   nil,
			wantFound: false,
		},
		{
			name:      "nil root with empty focus",
			root:      nil,
			focus:     "",
			wantIDs:   nil,
			wantFound: true,
		},
		{
			name:      "nil root with focus",
			root:      nil,
			focus:     "root",
			wantIDs:   nil,
			wantFound: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ids, found := LevelSpanIDs(tc.root, tc.focus)
			if found != tc.wantFound {
				t.Fatalf("found = %v, want %v", found, tc.wantFound)
			}
			if len(ids) != len(tc.wantIDs) {
				t.Fatalf("ids = %v, want %v", ids, tc.wantIDs)
			}
			for i := range ids {
				if ids[i] != tc.wantIDs[i] {
					t.Fatalf("ids = %v, want %v", ids, tc.wantIDs)
				}
			}
		})
	}
}

func TestLevelSpanIDsInternalAttribute(t *testing.T) {
	child := span("child", "internal", "child", "success", nil)
	internal := span("internal", "root", "some-name", "success", map[string]string{"dagger.io/ui.internal": "true"}, child)
	root := span("root", "", "root", "success", nil, internal)

	ids, found := LevelSpanIDs(root, "internal")
	if !found {
		t.Fatal("found = false, want true")
	}
	if len(ids) != 1 || ids[0] != "child" {
		t.Fatalf("ids = %v, want [child]", ids)
	}
}

func TestLevelSpanIDsSkipsEmptySpanID(t *testing.T) {
	child := span("child", "", "child", "success", nil)
	empty := span("", "parent", "empty", "success", nil, child)
	parent := span("parent", "root", "parent", "success", nil, empty)
	root := span("root", "", "root", "success", nil, parent)

	ids, found := LevelSpanIDs(root, "parent")
	if !found {
		t.Fatal("found = false, want true")
	}
	// The empty-ID node is skipped but its child is still collected.
	if len(ids) != 2 || ids[0] != "parent" || ids[1] != "child" {
		t.Fatalf("ids = %v, want [parent child]", ids)
	}
}

// TestLevelSpanIDsKeepsInternalEntrypoint proves the entrypoint exception: an
// internal Container.withEntrypoint span whose derived exec carries an entrypoint
// stays in scope (so its logs are not dropped) and, being meaningful, also stays
// visible in the UI tree (hasMeaningfulExec parity). A bare internal span with no
// user signal stays excluded.
func TestLevelSpanIDsKeepsInternalEntrypoint(t *testing.T) {
	leaf := span("leaf", "entry", "Container.withExec", "success", nil)
	entrypoint := span("entry", "root", "Container.withEntrypoint", "success",
		map[string]string{"dagger.io/ui.internal": "true"}, leaf)
	entrypoint.Exec = &domain.ExecInfo{Kind: "entrypoint", Entrypoint: []string{"/runtime"}}
	bare := span("bare", "root", "internal-noise", "success",
		map[string]string{"dagger.io/ui.internal": "true"})
	bare.Exec = &domain.ExecInfo{Kind: "other"}
	root := span("root", "", "root", "success", nil, entrypoint, bare)

	ids, found := LevelSpanIDs(root, "")
	if !found {
		t.Fatal("found = false, want true")
	}
	// root + the entrypoint span + its non-internal child; the bare internal span
	// is excluded.
	assertIDs(t, ids, []string{"root", "entry", "leaf"})
	if !HasMeaningfulExec(entrypoint) {
		t.Fatal("HasMeaningfulExec = false for the internal entrypoint span, want true")
	}
}

func TestLevelSpanIDsDeepTree(t *testing.T) {
	// A chain just under the depth cap is fully walkable.
	leaf := span("leaf", "n", "leaf", "success", nil)
	node := leaf
	for i := 0; i < ciMaxAbsoluteDepth-2; i++ {
		node = span("n", "n", "n", "success", nil, node)
	}
	root := span("root", "", "root", "success", nil, node)

	ids, found := LevelSpanIDs(root, "leaf")
	if !found {
		t.Fatal("found = false for deep leaf, want true")
	}
	if len(ids) != 1 || ids[0] != "leaf" {
		t.Fatalf("ids = %v, want [leaf]", ids)
	}

	// A chain deeper than the cap must terminate without finding the leaf
	// (the walk is depth-capped to bound recursion).
	deepLeaf := span("deep-leaf", "n", "deep-leaf", "success", nil)
	deepNode := deepLeaf
	for i := 0; i < ciMaxAbsoluteDepth+10; i++ {
		deepNode = span("n", "n", "n", "success", nil, deepNode)
	}
	deepRoot := span("root", "", "root", "success", nil, deepNode)

	if _, found := LevelSpanIDs(deepRoot, "deep-leaf"); found {
		t.Fatal("found = true for leaf beyond the depth cap, want false")
	}
}

// TestLevelSpanIDsEncapsulate proves dagger.io/ui.encapsulate is a RENDERING
// rule only: it collapses a span's children in the tree and has no say in log
// scoping. The encapsulate span and its non-internal descendants stay in the
// span set at every focus, and a name-internal / ui.internal encapsulate span is
// excluded by the internal rule regardless of the attribute.
func TestLevelSpanIDsEncapsulate(t *testing.T) {
	filesync := span("filesync", "parsing", "filesync", "running", nil)
	parsing := span("parsing", "root", "moduleCall", "running",
		map[string]string{"dagger.io/ui.encapsulate": "true"}, filesync)
	build := span("build", "root", "build", "success", nil)
	root := span("root", "", "root", "success", nil, build, parsing)

	tests := []struct {
		name    string
		focus   string
		wantIDs []string
	}{
		{
			name:    "root focus keeps the encapsulate span and its descendants",
			focus:   "root",
			wantIDs: []string{"root", "build", "parsing", "filesync"},
		},
		{
			name:    "empty focus behaves like root focus",
			focus:   "",
			wantIDs: []string{"root", "build", "parsing", "filesync"},
		},
		{
			name:    "explicit focus on the encapsulate span collects its subtree",
			focus:   "parsing",
			wantIDs: []string{"parsing", "filesync"},
		},
		{
			name:    "focus below an encapsulate span still works",
			focus:   "filesync",
			wantIDs: []string{"filesync"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ids, found := LevelSpanIDs(root, tc.focus)
			if !found {
				t.Fatal("found = false, want true")
			}
			assertIDs(t, ids, tc.wantIDs)
		})
	}

	// The issue-#87 fixture: `parsing command line arguments` is name-internal
	// AND encapsulate. The internal rule — not the attribute — decides: the
	// internal span is dropped, its non-internal filesync child is kept.
	issueFilesync := span("ifilesync", "iparsing", "filesync", "running", nil)
	issueParsing := span("iparsing", "root", "parsing command line arguments", "running",
		map[string]string{"dagger.io/ui.encapsulate": "true"}, issueFilesync)
	issueRoot := span("iroot", "", "dagger call ci", "success", nil, issueParsing)

	ids, found := LevelSpanIDs(issueRoot, "")
	if !found {
		t.Fatal("found = false, want true")
	}
	assertIDs(t, ids, []string{"iroot", "ifilesync"})

	// Same for an attribute-internal encapsulate span.
	attrChild := span("achild", "ainternal", "visible-op", "success", nil)
	attrInternal := span("ainternal", "aroot", "some-op", "success",
		map[string]string{"dagger.io/ui.internal": "true", "dagger.io/ui.encapsulate": "true"}, attrChild)
	attrRoot := span("aroot", "", "dagger call ci", "success", nil, attrInternal)

	ids, found = LevelSpanIDs(attrRoot, "")
	if !found {
		t.Fatal("found = false, want true")
	}
	assertIDs(t, ids, []string{"aroot", "achild"})
}

// TestLevelSpanIDsLiveEncapsulateShape reproduces the shape that the live
// verification of issue #87 caught: one non-internal encapsulate span directly
// under the root wraps almost the whole trace (8013 of 8025 spans, 47 nested
// encapsulate spans), so treating the attribute as a log-scope boundary
// collapsed the root-focus span set from ~4565 IDs to ~12 and the panel to 4
// log entries. Every non-internal span must be collected.
func TestLevelSpanIDsLiveEncapsulateShape(t *testing.T) {
	en := func() map[string]string { return map[string]string{"dagger.io/ui.encapsulate": "true"} }

	// 30 visible leaves under the wrapping `load workspace: .` span, plus a
	// nested encapsulate chain inside it (the real trace nests them).
	var leaves []*domain.SpanNode
	for i := 0; i < 30; i++ {
		leaves = append(leaves, span(fmt.Sprintf("leaf-%d", i), "load", fmt.Sprintf("Container.withExec %d", i), "success", nil))
	}
	inner := span("inner", "load", "moduleCall", "success", en(),
		span("inner-child", "inner", "deep-op", "success", nil,
			span("inner-leaf", "inner-child", "deeper-op", "success", nil)))
	load := span("load", "root", "load workspace: .", "success", en(), append(leaves, inner)...)

	// Engine internals interleaved with the visible work stay excluded (the
	// name rule drops `POST /query` and the exact name `connect`), while a
	// non-internal descendant of an internal span is still kept.
	internal := span("http", "root", "POST /query", "success", nil,
		span("http-child", "http", "kept-op", "success", nil))
	connect := span("connect", "root", "connect", "success", nil)
	root := span("root", "", "dagger call ci", "success", nil, load, internal, connect)

	var loadWant []string
	for i := 0; i < 30; i++ {
		loadWant = append(loadWant, fmt.Sprintf("leaf-%d", i))
	}
	loadWant = append(loadWant, "inner", "inner-child", "inner-leaf")

	rootWant := append([]string{"root", "load"}, loadWant...)
	rootWant = append(rootWant, "http-child")

	ids, found := LevelSpanIDs(root, "")
	if !found {
		t.Fatal("found = false, want true")
	}
	assertIDs(t, ids, rootWant)

	// An explicit zoom onto the wrapping span sees its whole (wrapped) subtree.
	ids, found = LevelSpanIDs(root, "load")
	if !found {
		t.Fatal("found = false for the encapsulate span, want true")
	}
	assertIDs(t, ids, append([]string{"load"}, loadWant...))
}

// TestLevelSpanIDsEmptyIsNonNil proves the nil-vs-empty contract: an
// all-internal tree at root focus yields a NON-NIL empty slice (which the
// repository treats as "filter to nothing"), never nil ("no span filter") —
// returning nil there is exactly the internal-log leak of issue #87.
func TestLevelSpanIDsEmptyIsNonNil(t *testing.T) {
	internal := span("internal", "root", "GET /query", "success", nil)
	root := span("root", "", "connect", "success", nil, internal)

	ids, found := LevelSpanIDs(root, "")
	if !found {
		t.Fatal("found = false, want true")
	}
	if ids == nil {
		t.Fatal("ids = nil, want a non-nil empty slice (nil means no span filter)")
	}
	if len(ids) != 0 {
		t.Fatalf("ids = %v, want []", ids)
	}

	// A focus on the internal leaf itself is empty too, and also non-nil.
	leafIDs, found := LevelSpanIDs(root, "internal")
	if !found {
		t.Fatal("found = false for the internal leaf, want true")
	}
	if leafIDs == nil || len(leafIDs) != 0 {
		t.Fatalf("ids = %v, want a non-nil empty slice", leafIDs)
	}
}

// TestLevelSpanIDsKeepsInternalUserSignal pins the Go half of the Go/TS parity
// contract: an internal span is normally dropped from the log scope, but one
// that FAILED or carries a meaningful exec view-model keeps its logs, exactly
// like ui/app/utils/spanTree.ts hasMeaningfulExec (vectors mirrored in
// ui/tests/span-tree.mjs).
func TestLevelSpanIDsKeepsInternalUserSignal(t *testing.T) {
	tests := []struct {
		name string
		node *domain.SpanNode
		want []string
	}{
		{
			name: "internal plain span is excluded",
			node: &domain.SpanNode{SpanID: "internal", Attributes: map[string]string{"dagger.io/ui.internal": "true"}},
			want: []string{},
		},
		{
			name: "internal failed span keeps its logs",
			node: &domain.SpanNode{SpanID: "internal", Status: "failed", Attributes: map[string]string{"dagger.io/ui.internal": "true"}},
			want: []string{"internal"},
		},
		{
			name: "internal span with a meaningful exec keeps its logs",
			node: func() *domain.SpanNode {
				n := &domain.SpanNode{SpanID: "internal", Attributes: map[string]string{
					"dagger.io/ui.internal": "true",
					"dagger.io/exec.args":   `["go","build"]`,
				}}
				DeriveExec(n)
				return n
			}(),
			want: []string{"internal"},
		},
		{
			name: "internal span with a zero exit code on a successful span is excluded",
			node: func() *domain.SpanNode {
				n := &domain.SpanNode{SpanID: "internal", Status: "success", Attributes: map[string]string{
					"dagger.io/ui.internal":   "true",
					"dagger.io/exec.exitCode": "0",
				}, Events: []domain.SpanEvent{{Name: "Container exited", Attributes: map[string]string{"exit.code": "0"}}}}
				DeriveExec(n)
				return n
			}(),
			want: []string{},
		},
		{
			name: "internal span with a non-zero exit keeps its logs",
			node: func() *domain.SpanNode {
				n := &domain.SpanNode{SpanID: "internal", Status: "success", Attributes: map[string]string{
					"dagger.io/ui.internal":   "true",
					"dagger.io/exec.exitCode": "1",
				}}
				DeriveExec(n)
				return n
			}(),
			want: []string{"internal"},
		},
		{
			name: "internal span with only env keeps its logs",
			node: func() *domain.SpanNode {
				n := &domain.SpanNode{SpanID: "internal", Attributes: map[string]string{
					"dagger.io/ui.internal": "true",
					"dagger.io/exec.env":    `["FOO=bar"]`,
				}}
				DeriveExec(n)
				return n
			}(),
			want: []string{"internal"},
		},
		{
			name: "internal config-only span (workdir cwd) is excluded",
			node: &domain.SpanNode{
				SpanID:     "internal",
				Status:     "success",
				Attributes: map[string]string{"dagger.io/ui.internal": "true"},
				Exec:       &domain.ExecInfo{Kind: "config", Cwd: "/scratch"},
			},
			want: []string{},
		},
		{
			name: "internal config-only span (user) is excluded",
			node: &domain.SpanNode{
				SpanID:     "internal",
				Status:     "success",
				Attributes: map[string]string{"dagger.io/ui.internal": "true"},
				Exec:       &domain.ExecInfo{Kind: "config", User: "root"},
			},
			want: []string{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ids, found := LevelSpanIDs(tc.node, "")
			if !found {
				t.Fatal("focus not found")
			}
			if len(ids) != len(tc.want) {
				t.Fatalf("ids = %v, want %v", ids, tc.want)
			}
			for i := range ids {
				if ids[i] != tc.want[i] {
					t.Fatalf("ids = %v, want %v", ids, tc.want)
				}
			}
		})
	}
}

// TestExecLogPairParent pins the pairing rule that keeps an exec.run focus
// connected to the enclosing Container.withExec span that carries stdout/stderr
// in the 1.0-beta engine.
func TestExecLogPairParent(t *testing.T) {
	withExec := func(digest string) *domain.SpanNode {
		return &domain.SpanNode{
			SpanID:     "with",
			Name:       "Container.withExec",
			Attributes: map[string]string{"dagger.io/dag.digest": digest},
		}
	}
	execRun := func(digest string) *domain.SpanNode {
		return &domain.SpanNode{
			SpanID:     "run",
			Name:       "exec.run",
			Attributes: map[string]string{"dagger.io/dag.digest": digest, "dagger.io/ui.passthrough": "true"},
		}
	}
	tests := []struct {
		name   string
		focus  *domain.SpanNode
		parent *domain.SpanNode
		want   bool
	}{
		{name: "nil focus", focus: nil, parent: withExec("xxh3:a"), want: false},
		{name: "nil parent", focus: execRun("xxh3:a"), parent: nil, want: false},
		{name: "matching digest", focus: execRun("xxh3:a"), parent: withExec("xxh3:a"), want: true},
		{name: "different digest", focus: execRun("xxh3:a"), parent: withExec("xxh3:b"), want: false},
		{name: "parent is not withExec", focus: execRun("xxh3:a"), parent: &domain.SpanNode{Name: "E2E.envVar"}, want: false},
		{name: "resume withExec is not a pairing parent", focus: execRun("xxh3:a"), parent: &domain.SpanNode{Name: "resume withExec (metadata)"}, want: false},
		{name: "focus is not exec.run", focus: &domain.SpanNode{Name: "exec.processRun"}, parent: withExec("xxh3:a"), want: false},
		{
			name:   "same command fallback when no digest",
			focus:  &domain.SpanNode{Name: "exec.run", Exec: &domain.ExecInfo{Command: "go", Args: []string{"go", "test"}}},
			parent: &domain.SpanNode{Name: "Container.withExec", Exec: &domain.ExecInfo{Command: "go", Args: []string{"go", "test"}}},
			want:   true,
		},
		{
			name:   "different command without digest",
			focus:  &domain.SpanNode{Name: "exec.run", Exec: &domain.ExecInfo{Command: "go", Args: []string{"go", "test"}}},
			parent: &domain.SpanNode{Name: "Container.withExec", Exec: &domain.ExecInfo{Command: "go", Args: []string{"go", "build"}}},
			want:   false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := execLogPairParent(tc.focus, tc.parent)
			if (got != nil) != tc.want {
				t.Fatalf("execLogPairParent = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestLevelSpanIDsExecRunIncludesWithExecParent proves that focusing exec.run
// also scopes the paired Container.withExec span, where the engine emits the
// exec's stdout/stderr, while leaving unrelated parents alone.
func TestLevelSpanIDsExecRunIncludesWithExecParent(t *testing.T) {
	execRun := span("run", "with", "exec.run", "failed", map[string]string{
		"dagger.io/ui.passthrough": "true",
		"dagger.io/dag.digest":     "xxh3:same",
	})
	withExec := span("with", "root", "Container.withExec", "success", map[string]string{
		"dagger.io/dag.digest": "xxh3:same",
	}, execRun)
	root := span("root", "", "ci export --path out", "failed", nil, withExec)

	ids, found := LevelSpanIDs(root, "run")
	if !found {
		t.Fatal("found = false for exec.run, want true")
	}
	assertIDs(t, ids, []string{"run", "with"})

	// A sibling/different op must not be dragged in by the pairing.
	otherRun := span("run2", "with2", "exec.run", "failed", map[string]string{
		"dagger.io/ui.passthrough": "true",
		"dagger.io/dag.digest":     "xxh3:other",
	})
	withExec2 := span("with2", "root2", "Container.withExec", "success", map[string]string{
		"dagger.io/dag.digest": "xxh3:different",
	}, otherRun)
	root2 := span("root2", "", "ci export --path out", "failed", nil, withExec2)
	ids, found = LevelSpanIDs(root2, "run2")
	if !found {
		t.Fatal("found = false for exec.run (mismatched digest), want true")
	}
	assertIDs(t, ids, []string{"run2"})
}
