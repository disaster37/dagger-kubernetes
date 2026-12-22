package service

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// Verbatim dagger.io/dag.call values emitted by engine v0.21.8, extracted from
// live traces (base64 callpbv1.Call protobufs).
const (
	dagCallWithEnvVariable    = "ChV4eGgzOmI0M2Q2MWM2YWI0YTE5NDkSDQoJQ29udGFpbmVyGAEaD3dpdGhFbnZWYXJpYWJsZSINCgRuYW1lEgU6A0ZPTyIOCgV2YWx1ZRIFOgNiYXJKFXh4aDM6ZDE1YjFjYTJiYWZjNDhmMA=="
	dagCallWithSecretVariable = "ChV4eGgzOmI0M2Q2MWM2YWI0YTE5NDkSDQoJQ29udGFpbmVyGAEaEndpdGhTZWNyZXRWYXJpYWJsZSIUCgRuYW1lEgw6CkFQSV9TRUNSRVQiIQoGc2VjcmV0EhcKFXh4aDM6MTJhZjc0MTZiYmQxMWZhOUoVeHhoMzo5N2MzNTYxZTExZTdjMzU5"
	// Synthetic variant of dagCallWithEnvVariable with a secret-ish name and a
	// value, to prove defense-in-depth redaction.
	dagCallWithTokenVariable = "ChV4eGgzOmI0M2Q2MWM2YWI0YTE5NDkSDQoJQ29udGFpbmVyGAEaD3dpdGhFbnZWYXJpYWJsZSITCgRuYW1lEgs6CUFQSV9UT0tFTiIRCgV2YWx1ZRIIOgZsZWFrZWRKFXh4aDM6ZDE1YjFjYTJiYWZjNDhmMA=="

	// Verbatim dagger.io/dag.call captures emitted by the 1.0-beta.28 engine
	// CLI, extracted from live E2E traces (base64 callpbv1.Call protobufs).
	dagCallBetaFromAlpine    = "ChV4eGgzOmZkZDQ3ZjRmZGFlYTAxNTgSDQoJQ29udGFpbmVyGAEaBGZyb20iGAoHYWRkcmVzcxINOgthbHBpbmU6My4yMEoVeHhoMzo4MTIzZWFiNTRjNjJkM2JlekYKEGZyb21TZWNzc2lvblNjb3BlEjIwQjNPVlRMRU5OVk0yWVhaVkVDTkxYSFZRWEc6eHhoMzo4YmNmZjdkZGQzYjhiYmE0"
	dagCallBetaWithWorkdir   = "ChV4eGgzOjRmOTZmYzEyNTAwMmNiZjkSDQoJQ29udGFpbmVyGAEaC3dpdGhXb3JrZGlyIg4KBHBhdGgSBjoEL3NyY0oVeHhoMzo5M2U0MGI1OGI4NmFkZmZl"
	dagCallBetaWithExecExit3 = "ChV4eGgzOmVmY2I1YmFlOTMxYTIwZjYSDQoJQ29udGFpbmVyGAEaCHdpdGhFeGVjIiAKBGFyZ3MSGEIWCgQ6AnNoCgQ6Ai1jCgg6BmV4aXQgM0oVeHhoMzpjMDA5NDhjOTI3M2Q2YTkzUg52MS4wLjAtYmV0YS4yOA=="
	dagCallBetaWithExecEnv   = "ChV4eGgzOmVlYWZlZjFlY2I1Y2Y2MzESDQoJQ29udGFpbmVyGAEaCHdpdGhFeGVjIjAKBGFyZ3MSKEImCgQ6AnNoCgQ6Ai1jChg6FmVjaG8gRk9PPSRGT08gQkFaPSRCQVpKFXh4aDM6NDFlYTA4OThkN2E3MjAxZlIOdjEuMC4wLWJldGEuMjg="
)

func TestParseArgv(t *testing.T) {
	tests := []struct {
		name  string
		attrs map[string]string
		want  []string
	}{
		{
			name:  "dagger exec args array",
			attrs: map[string]string{"dagger.io/exec.args": `["go","build","./..."]`},
			want:  []string{"go", "build", "./..."},
		},
		{
			name:  "process command args",
			attrs: map[string]string{"process.command_args": `["sh","-c","echo hi"]`},
			want:  []string{"sh", "-c", "echo hi"},
		},
		{
			name:  "wcprof exec argv",
			attrs: map[string]string{"wcprof.exec.argv": `["docker","push","img"]`},
			want:  []string{"docker", "push", "img"},
		},
		{
			name:  "legacy dagger argv",
			attrs: map[string]string{"dagger.io/exec.argv": `["ls"]`},
			want:  []string{"ls"},
		},
		{
			name: "priority order",
			attrs: map[string]string{
				"dagger.io/exec.args":  `["first"]`,
				"process.command_args": `["second"]`,
			},
			want: []string{"first"},
		},
		{
			name:  "non-json skipped",
			attrs: map[string]string{"dagger.io/exec.args": "go build"},
			want:  nil,
		},
		{
			name:  "empty array skipped",
			attrs: map[string]string{"dagger.io/exec.args": `[]`},
			want:  nil,
		},
		{
			name:  "no keys",
			attrs: map[string]string{},
			want:  nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseArgv(tc.attrs)
			if len(got) != len(tc.want) {
				t.Fatalf("parseArgv = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("parseArgv = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestParseEnv(t *testing.T) {
	tests := []struct {
		name  string
		attrs map[string]string
		want  []domain.ExecEnvVar
	}{
		{
			name:  "non-secret split",
			attrs: map[string]string{"dagger.io/exec.env": `["FOO=bar","BAZ=qux"]`},
			want: []domain.ExecEnvVar{
				{Name: "FOO", Value: "bar"},
				{Name: "BAZ", Value: "qux"},
			},
		},
		{
			name: "secret name redacted",
			attrs: map[string]string{
				"dagger.io/exec.env":        `["API_TOKEN=leaked"]`,
				"dagger.io/exec.secret.env": `["DB_PASSWORD"]`,
			},
			want: []domain.ExecEnvVar{
				{Name: "API_TOKEN", Value: "<redacted>"},
				{Name: "DB_PASSWORD", IsSecret: true},
			},
		},
		{
			name: "secret entry has no value",
			attrs: map[string]string{
				"dagger.io/exec.env":        `["DB_PASSWORD=leaked"]`,
				"dagger.io/exec.secret.env": `["DB_PASSWORD"]`,
			},
			want: []domain.ExecEnvVar{
				{Name: "DB_PASSWORD", IsSecret: true},
			},
		},
		{
			name: "semconv variables sorted",
			attrs: map[string]string{
				"process.environment_variable.ZED": "z",
				"process.environment_variable.ABC": "a",
			},
			want: []domain.ExecEnvVar{
				{Name: "ABC", Value: "a"},
				{Name: "ZED", Value: "z"},
			},
		},
		{
			name:  "malformed entries skipped",
			attrs: map[string]string{"dagger.io/exec.env": `["NOEQUALS","=novalue","OK=1"]`},
			want:  []domain.ExecEnvVar{{Name: "OK", Value: "1"}},
		},
		{
			name:  "none",
			attrs: map[string]string{},
			want:  nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseEnv(tc.attrs)
			if len(got) != len(tc.want) {
				t.Fatalf("parseEnv = %+v, want %+v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("parseEnv[%d] = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestCallEnv(t *testing.T) {
	tests := []struct {
		name  string
		attrs map[string]string
		want  []domain.ExecEnvVar
	}{
		{
			name:  "withEnvVariable",
			attrs: map[string]string{"dagger.io/dag.call": dagCallWithEnvVariable},
			want:  []domain.ExecEnvVar{{Name: "FOO", Value: "bar"}},
		},
		{
			name:  "withSecretVariable",
			attrs: map[string]string{"dagger.io/dag.call": dagCallWithSecretVariable},
			want:  []domain.ExecEnvVar{{Name: "API_SECRET", IsSecret: true}},
		},
		{
			name:  "non-env call",
			attrs: map[string]string{"dagger.io/dag.call": dagCallWithExec},
			want:  nil,
		},
		{
			name:  "secret-ish name redacted",
			attrs: map[string]string{"dagger.io/dag.call": dagCallWithTokenVariable},
			want:  []domain.ExecEnvVar{{Name: "API_TOKEN", Value: "<redacted>"}},
		},
		{
			name:  "no call",
			attrs: map[string]string{},
			want:  nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := callEnv(tc.attrs)
			if len(got) != len(tc.want) {
				t.Fatalf("callEnv = %+v, want %+v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("callEnv[%d] = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
			// The secret id must never surface in the derived env.
			for _, e := range got {
				if strings.Contains(e.Value, "xxh3:") {
					t.Fatalf("secret id leaked into env value: %+v", e)
				}
			}
		})
	}
}

func TestParseExitCode(t *testing.T) {
	code := func(n int) *int { return &n }

	tests := []struct {
		name string
		node *domain.SpanNode
		want *int
	}{
		{
			name: "from event",
			node: &domain.SpanNode{
				Events: []domain.SpanEvent{
					{Name: "Container exited", Attributes: map[string]string{"exit.code": "1"}},
				},
			},
			want: code(1),
		},
		{
			name: "event wins over attribute",
			node: &domain.SpanNode{
				Attributes: map[string]string{"exit.code": "9"},
				Events: []domain.SpanEvent{
					{Name: "Container exited", Attributes: map[string]string{"exit.code": "2"}},
				},
			},
			want: code(2),
		},
		{
			name: "from attribute",
			node: &domain.SpanNode{Attributes: map[string]string{"dagger.io/exec.exitCode": "0"}},
			want: code(0),
		},
		{
			name: "absent",
			node: &domain.SpanNode{},
			want: nil,
		},
		{
			name: "non-numeric ignored",
			node: &domain.SpanNode{Attributes: map[string]string{"exit.code": "boom"}},
			want: nil,
		},
		{
			name: "event without exit code falls through",
			node: &domain.SpanNode{
				Attributes: map[string]string{"exit.code": "3"},
				Events:     []domain.SpanEvent{{Name: "Container exited"}},
			},
			want: code(3),
		},
		{
			name: "unrelated event skipped",
			node: &domain.SpanNode{
				Attributes: map[string]string{"exit.code": "5"},
				Events:     []domain.SpanEvent{{Name: "something else"}},
			},
			want: code(5),
		},
		{
			name: "nil node",
			node: nil,
			want: nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseExitCode(tc.node)
			if (got == nil) != (tc.want == nil) {
				t.Fatalf("parseExitCode = %v, want %v", got, tc.want)
			}
			if got != nil && *got != *tc.want {
				t.Fatalf("parseExitCode = %d, want %d", *got, *tc.want)
			}
		})
	}
}

func TestExecFromSpan(t *testing.T) {
	tests := []struct {
		name string
		node *domain.SpanNode
		want *domain.ExecInfo
	}{
		{
			name: "nil for plain span",
			node: &domain.SpanNode{Name: "compile", Attributes: map[string]string{"foo": "bar"}},
			want: nil,
		},
		{
			name: "nil node",
			node: nil,
			want: nil,
		},
		{
			name: "full exec",
			node: &domain.SpanNode{
				Name: "exec.run",
				Attributes: map[string]string{
					"dagger.io/exec.args": `["go","build"]`,
					"dagger.io/exec.cwd":  "/src",
					"dagger.io/exec.user": "root",
					"dagger.io/exec.env":  `["FOO=bar"]`,
				},
				Events: []domain.SpanEvent{
					{Name: "Container exited", Attributes: map[string]string{"exit.code": "0"}},
				},
			},
			want: &domain.ExecInfo{
				Command:  "go",
				Args:     []string{"go", "build"},
				Cwd:      "/src",
				User:     "root",
				Env:      []domain.ExecEnvVar{{Name: "FOO", Value: "bar"}},
				ExitCode: intPtr(0),
				Kind:     "exec",
			},
		},
		{
			name: "name-only exec-like span",
			node: &domain.SpanNode{Name: "Container.publish"},
			want: &domain.ExecInfo{Kind: "io"},
		},
		{
			name: "cwd only",
			node: &domain.SpanNode{Name: "compile", Attributes: map[string]string{"process.cwd": "/work"}},
			want: &domain.ExecInfo{Cwd: "/work", Kind: "other"},
		},
		{
			name: "withEnvVariable call",
			node: &domain.SpanNode{
				Name:       "Container.withEnvVariable",
				Attributes: map[string]string{"dagger.io/dag.call": dagCallWithEnvVariable},
			},
			want: &domain.ExecInfo{
				Env:  []domain.ExecEnvVar{{Name: "FOO", Value: "bar"}},
				Kind: "env",
			},
		},
		{
			name: "withSecretVariable call",
			node: &domain.SpanNode{
				Name:       "Container.withSecretVariable",
				Attributes: map[string]string{"dagger.io/dag.call": dagCallWithSecretVariable},
			},
			want: &domain.ExecInfo{
				Env:  []domain.ExecEnvVar{{Name: "API_SECRET", IsSecret: true}},
				Kind: "env",
			},
		},
		{
			// 1.0-beta: dagger.io/cache.type = "Container" must NOT be read as an
			// op kind, so the withExec call is classified as exec from its argv.
			name: "beta cache.type container withExec",
			node: &domain.SpanNode{
				Name: "Container.withExec",
				Attributes: map[string]string{
					"dagger.io/cache.type": "Container",
					"dagger.io/dag.call":   dagCallBetaWithExecEnv,
				},
			},
			want: &domain.ExecInfo{
				Command: "sh",
				Args:    []string{"sh", "-c", "echo FOO=$FOO BAZ=$BAZ"},
				Kind:    "exec",
			},
		},
		{
			name: "beta from",
			node: &domain.SpanNode{
				Name: "Container.from",
				Attributes: map[string]string{
					"dagger.io/cache.type": "Container",
					"dagger.io/dag.call":   dagCallBetaFromAlpine,
				},
			},
			want: &domain.ExecInfo{
				Command: "from",
				Args:    []string{"from", "alpine:3.20"},
				Kind:    "image",
			},
		},
		{
			name: "beta withWorkdir",
			node: &domain.SpanNode{
				Name:       "Container.withWorkdir",
				Attributes: map[string]string{"dagger.io/dag.call": dagCallBetaWithWorkdir},
			},
			want: &domain.ExecInfo{Cwd: "/src", Kind: "config"},
		},
		{
			name: "withUser call",
			node: &domain.SpanNode{
				Name:       "Container.withUser",
				Attributes: map[string]string{"dagger.io/dag.call": encodeDagCall(t, "withUser", "name", "root")},
			},
			want: &domain.ExecInfo{User: "root", Kind: "config"},
		},
		{
			// dagql.publishResult with wcprof.op.kind=internal and no argv/env/exit
			// must NOT fabricate an empty ExecInfo.
			name: "beta internal bookkeeping suppressed",
			node: &domain.SpanNode{
				Name: "dagql.publishResult",
				Attributes: map[string]string{
					"dagger.io/ui.internal":    "true",
					"dagger.io/ui.passthrough": "true",
					"wcprof.op.kind":           "internal",
				},
			},
			want: nil,
		},
		{
			name: "beta exec.containerStart suppressed",
			node: &domain.SpanNode{
				Name: "exec.containerStart",
				Attributes: map[string]string{
					"dagger.io/ui.passthrough": "true",
					"wcprof.op.kind":           "internal",
				},
			},
			want: nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := execFromSpan(tc.node)
			if (got == nil) != (tc.want == nil) {
				t.Fatalf("execFromSpan = %+v, want %+v", got, tc.want)
			}
			if got == nil {
				return
			}
			if got.Command != tc.want.Command || got.Cwd != tc.want.Cwd || got.User != tc.want.User || got.Kind != tc.want.Kind {
				t.Fatalf("execFromSpan = %+v, want %+v", got, tc.want)
			}
			if len(got.Args) != len(tc.want.Args) {
				t.Fatalf("args = %v, want %v", got.Args, tc.want.Args)
			}
			if len(got.Env) != len(tc.want.Env) {
				t.Fatalf("env = %v, want %v", got.Env, tc.want.Env)
			}
			for i := range got.Env {
				if got.Env[i] != tc.want.Env[i] {
					t.Fatalf("env[%d] = %+v, want %+v", i, got.Env[i], tc.want.Env[i])
				}
			}
			if (got.ExitCode == nil) != (tc.want.ExitCode == nil) {
				t.Fatalf("exit = %v, want %v", got.ExitCode, tc.want.ExitCode)
			}
			if got.ExitCode != nil && *got.ExitCode != *tc.want.ExitCode {
				t.Fatalf("exit = %d, want %d", *got.ExitCode, *tc.want.ExitCode)
			}
		})
	}
}

func TestDeriveExec(t *testing.T) {
	child := &domain.SpanNode{Name: "exec.run", Attributes: map[string]string{"dagger.io/exec.args": `["ls"]`}}
	plain := &domain.SpanNode{Name: "compile"}
	root := &domain.SpanNode{Name: "build", Children: []*domain.SpanNode{child, plain}}

	got := DeriveExec(root)
	if got != root {
		t.Fatal("DeriveExec should return the same node")
	}
	if root.Exec != nil {
		t.Fatalf("root exec = %+v, want nil", root.Exec)
	}
	if child.Exec == nil || child.Exec.Command != "ls" {
		t.Fatalf("child exec = %+v, want ls", child.Exec)
	}
	if plain.Exec != nil {
		t.Fatalf("plain exec = %+v, want nil", plain.Exec)
	}
	if DeriveExec(nil) != nil {
		t.Fatal("DeriveExec(nil) should be nil")
	}
}

// TestDeriveExecMergesProcessRun covers the 1.0-beta exec.run -> exec.processRun
// split: the argv lives on the child while the exit code lives on the parent.
func TestDeriveExecMergesProcessRun(t *testing.T) {
	code := 3
	run := &domain.SpanNode{
		Name: "exec.run",
		Attributes: map[string]string{
			"dagger.io/ui.passthrough": "true",
			"wcprof.op.kind":           "exec",
		},
		Events: []domain.SpanEvent{
			{Name: "Container exited", Attributes: map[string]string{"exit.code": "3"}},
		},
	}
	processRun := &domain.SpanNode{
		Name: "exec.processRun",
		Attributes: map[string]string{
			"dagger.io/ui.passthrough": "true",
			"wcprof.exec.argv":         `["sh","-c","exit 3"]`,
			"wcprof.op.kind":           "exec_phase",
		},
	}
	run.Children = []*domain.SpanNode{processRun}
	// Mirror the real trace nesting: E2E.fail -> exec.run -> exec.processRun.
	scope := &domain.SpanNode{Name: "E2E.fail", Attributes: map[string]string{"dagger.io/cache.type": "Container"}, Children: []*domain.SpanNode{run}}

	DeriveExec(scope)

	if run.Exec == nil {
		t.Fatal("exec.run Exec = nil, want merged exec")
	}
	if len(run.Exec.Args) != 3 || run.Exec.Args[2] != "exit 3" {
		t.Fatalf("exec.run args = %v, want [sh -c exit 3]", run.Exec.Args)
	}
	if run.Exec.Command != "sh" {
		t.Fatalf("exec.run command = %q, want sh", run.Exec.Command)
	}
	if run.Exec.ExitCode == nil || *run.Exec.ExitCode != code {
		t.Fatalf("exec.run exit = %v, want %d", run.Exec.ExitCode, code)
	}
	// The processRun child keeps its own args so the UI can dedupe it.
	if processRun.Exec == nil || len(processRun.Exec.Args) != 3 {
		t.Fatalf("exec.processRun args = %+v, want kept", processRun.Exec)
	}
	// The wrapping E2E.fail span must not fabricate an exec from cache.type.
	if scope.Exec != nil {
		t.Fatalf("scope exec = %+v, want nil", scope.Exec)
	}
}

// TestDeriveExecPropagatesExitCode covers the 0.21 sibling split: a lazy
// Container.withExec definition plus a resolved exec.run sibling.
func TestDeriveExecPropagatesExitCode(t *testing.T) {
	withExec := &domain.SpanNode{
		Name: "Container.withExec",
		Attributes: map[string]string{
			"dagger.io/cache.type": "Container",
			"dagger.io/dag.call":   dagCallBetaWithExecExit3,
		},
	}
	execRun := &domain.SpanNode{
		Name: "resume withExec",
		Attributes: map[string]string{
			"dagger.io/ui.passthrough": "true",
			"wcprof.op.kind":           "exec",
		},
		Events: []domain.SpanEvent{
			{Name: "Container exited", Attributes: map[string]string{"exit.code": "3"}},
		},
	}
	scope := &domain.SpanNode{Name: "E2E.fail", Children: []*domain.SpanNode{withExec, execRun}}

	DeriveExec(scope)

	if withExec.Exec == nil || withExec.Exec.ExitCode == nil {
		t.Fatalf("withExec exit = %+v, want propagated 3", withExec.Exec)
	}
	if *withExec.Exec.ExitCode != 3 {
		t.Fatalf("withExec exit = %d, want 3", *withExec.Exec.ExitCode)
	}
	// The resolved exec keeps its own exit code and args.
	if execRun.Exec == nil || execRun.Exec.ExitCode == nil || *execRun.Exec.ExitCode != 3 {
		t.Fatalf("execRun exit = %+v, want 3", execRun.Exec)
	}
}

// TestDeriveExecNoPropagationWhenAmbiguous ensures the exit code is not copied
// when a scope holds more than one withExec or more than one resolved exec.
func TestDeriveExecNoPropagationWhenAmbiguous(t *testing.T) {
	def := func() *domain.SpanNode {
		return &domain.SpanNode{Name: "Container.withExec", Attributes: map[string]string{"dagger.io/exec.args": `["sh"]`}}
	}
	execRun := func() *domain.SpanNode {
		return &domain.SpanNode{
			Name:       "exec.run",
			Attributes: map[string]string{"wcprof.op.kind": "exec"},
			Events:     []domain.SpanEvent{{Name: "Container exited", Attributes: map[string]string{"exit.code": "3"}}},
		}
	}
	scope := &domain.SpanNode{Name: "E2E", Children: []*domain.SpanNode{def(), def(), execRun()}}
	DeriveExec(scope)
	for i, c := range scope.Children {
		if i < 2 && c.Exec.ExitCode != nil {
			t.Fatalf("ambiguous withExec[%d] exit = %v, want nil", i, c.Exec.ExitCode)
		}
	}
}

// TestDeriveExecOlderTracesUnchanged ensures traces with no exec signal keep
// exec nil (backward compatibility).
func TestDeriveExecOlderTracesUnchanged(t *testing.T) {
	root := &domain.SpanNode{
		Name: "build",
		Children: []*domain.SpanNode{
			{Name: "compile", Attributes: map[string]string{"process.command_args": `["go","build"]`}},
			{Name: "test", Attributes: map[string]string{"service.name": "x"}},
		},
	}
	DeriveExec(root)
	if root.Children[0].Exec == nil || root.Children[0].Exec.Command != "go" {
		t.Fatalf("compile exec = %+v, want go", root.Children[0].Exec)
	}
	if root.Children[1].Exec != nil {
		t.Fatalf("test exec = %+v, want nil", root.Children[1].Exec)
	}
}

func TestCapArgv(t *testing.T) {
	short := []string{"a", "b"}
	if got := capArgv(short); len(got) != 2 {
		t.Fatalf("short argv changed: %v", got)
	}
	long := make([]string, maxExecArgv+10)
	for i := range long {
		long[i] = "x"
	}
	got := capArgv(long)
	if len(got) != maxExecArgv {
		t.Fatalf("capped argv len = %d, want %d", len(got), maxExecArgv)
	}
	if got[len(got)-1] != "…" {
		t.Fatalf("last argv = %q, want truncation marker", got[len(got)-1])
	}
}

func TestCapEnv(t *testing.T) {
	short := []domain.ExecEnvVar{{Name: "A"}}
	if got := capEnv(short); len(got) != 1 {
		t.Fatalf("short env changed: %v", got)
	}
	long := make([]domain.ExecEnvVar, maxExecEnv+5)
	for i := range long {
		long[i] = domain.ExecEnvVar{Name: "X"}
	}
	got := capEnv(long)
	if len(got) != maxExecEnv {
		t.Fatalf("capped env len = %d, want %d", len(got), maxExecEnv)
	}
	if got[len(got)-1].Name != "…" {
		t.Fatalf("last env = %+v, want truncation marker", got[len(got)-1])
	}
}

func TestCapValue(t *testing.T) {
	short := "hello"
	if got := capValue(short); got != short {
		t.Fatalf("short value changed: %q", got)
	}
	long := strings.Repeat("a", maxExecValueLen+100)
	got := capValue(long)
	if len(got) != maxExecValueLen+len("…") {
		t.Fatalf("capped value len = %d, want %d", len(got), maxExecValueLen+len("…"))
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("capped value = %q, want truncation marker", got)
	}
	// A multibyte rune straddling the cap must not be split.
	multi := strings.Repeat("a", maxExecValueLen-1) + "é" + "b"
	got = capValue(multi)
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("multibyte capped value = %q, want truncation marker", got)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("capped value is not valid UTF-8: %q", got)
	}
}

func TestIsSecretName(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"API_TOKEN", true},
		{"db_password", true},
		{"MY_SECRET", true},
		{"SSH_KEY", true},
		{"AUTH_HEADER", true},
		{"FOO", false},
		{"", false},
	}
	for _, tc := range tests {
		if got := isSecretName(tc.name); got != tc.want {
			t.Fatalf("isSecretName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestClassifyExecKind(t *testing.T) {
	tests := []struct {
		name string
		node *domain.SpanNode
		want string
	}{
		{"nil", nil, ""},
		{"op kind exec", &domain.SpanNode{Attributes: map[string]string{"wcprof.op.kind": "exec"}}, "exec"},
		{"op kind call_exec", &domain.SpanNode{Attributes: map[string]string{"wcprof.op.kind": "call_exec"}}, "other"},
		{"op kind service_start", &domain.SpanNode{Attributes: map[string]string{"wcprof.op.kind": "service_start"}}, "service_start"},
		{"op kind io", &domain.SpanNode{Attributes: map[string]string{"wcprof.op.kind": "io"}}, "io"},
		{"op kind call", &domain.SpanNode{Attributes: map[string]string{"wcprof.op.kind": "call"}}, "call"},
		{"op kind unknown", &domain.SpanNode{Attributes: map[string]string{"wcprof.op.kind": "weird"}}, "other"},
		{"op kind internal", &domain.SpanNode{Attributes: map[string]string{"wcprof.op.kind": "internal"}}, "other"},
		{"op kind lazy", &domain.SpanNode{Attributes: map[string]string{"wcprof.op.kind": "lazy"}}, "other"},
		{"op kind exec_phase", &domain.SpanNode{Attributes: map[string]string{"wcprof.op.kind": "exec_phase"}}, "other"},
		// dagger.io/cache.type is a GraphQL return type, never an op kind.
		{"cache type ignored", &domain.SpanNode{Attributes: map[string]string{"dagger.io/cache.type": "Container"}}, "other"},
		{"name publish", &domain.SpanNode{Name: "Container.publish"}, "io"},
		{"name push", &domain.SpanNode{Name: "docker push"}, "io"},
		{"name export", &domain.SpanNode{Name: "Export"}, "io"},
		{"name import", &domain.SpanNode{Name: "Import"}, "io"},
		{"name service", &domain.SpanNode{Name: "Service.Up"}, "service_start"},
		{"name tunnel", &domain.SpanNode{Name: "host.tunnel"}, "service_start"},
		{"name exec", &domain.SpanNode{Name: "exec.run"}, "exec"},
		{"name processRun", &domain.SpanNode{Name: "processRun"}, "exec"},
		{"name call", &domain.SpanNode{Name: "Container.call"}, "call"},
		{"name other", &domain.SpanNode{Name: "compile"}, "other"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyExecKind(tc.node); got != tc.want {
				t.Fatalf("classifyExecKind = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDecodeArgv(t *testing.T) {
	if got := decodeArgv(`["a","b"]`); len(got) != 2 {
		t.Fatalf("decodeArgv = %v, want 2 elements", got)
	}
	if got := decodeArgv("not json"); got != nil {
		t.Fatalf("decodeArgv = %v, want nil", got)
	}
}

func TestFirstAttr(t *testing.T) {
	attrs := map[string]string{"b": "2", "a": "1"}
	if got := firstAttr(attrs, []string{"missing", "a", "b"}); got != "1" {
		t.Fatalf("firstAttr = %q, want 1", got)
	}
	if got := firstAttr(attrs, []string{"missing"}); got != "" {
		t.Fatalf("firstAttr = %q, want empty", got)
	}
}

func intPtr(n int) *int { return &n }

// Verbatim dagger.io/dag.call emitted by the 1.0-beta.30 engine for
// Container.withMountedCache(path: "/go/pkg/mod", cache: <object ref>), captured
// from the live witness trace. The cache argument carries no literal: this is
// the proof that only the MOUNT POINT (and the sharing mode) is derivable,
// never the cache name.
const dagCallBetaWithMountedCache = "ChV4eGgzOjMwZTEzNDg4MGNlMGM0NzgSDQoJQ29udGFpbmVyGAEaEHdpdGhNb3VudGVkQ2FjaGUiFQoEcGF0aBINOgsvZ28vcGtnL21vZCIgCgVjYWNoZRIXChV4eGgzOmNjMDVlNDg5MDNlOWJmYzYiIQoGc291cmNlEhcKFXh4aDM6YzcxMWFhNzg4ZTZhYmU1MyITCgdzaGFyaW5nEggiBlNIQVJFREoVeHhoMzo2NGNiMWIwMWVmMzA4NzMw"

// Verbatim dagger.io/dag.call emitted by the 1.0-beta.30 engine for
// Container.withMountedCache(path: "/cache", cache: <object ref>), captured from
// the live canary trace. The call declares no sharing argument, so the derived
// Sharing stays empty (LOCKED is the engine default and is not written into
// the call).
const dagCallBetaWithMountedCacheNoSharing = "ChV4eGgzOjJjYjM1YTZjZTFiYjYzMWISDQoJQ29udGFpbmVyGAEaEHdpdGhNb3VudGVkQ2FjaGUiEAoEcGF0aBIIOgYvY2FjaGUiIAoFY2FjaGUSFwoVeHhoMzphYzM4YTY0ZDgzMDNjNWFmShV4eGgzOjgyY2M2YWZhMDEwYmU5OTM="

// Verbatim dagger.io/dag.call emitted by the 1.0-beta.30 engine for
// Container.withEntrypoint(["/runtime"]), captured from the live witness trace.
// The declared argv rides the call's "args" list, which is exactly what the
// entrypoint view-model surfaces.
const dagCallBetaWithEntrypoint = "ChV4eGgzOjVkNzFmMmY3OWNmNzg5MjISDQoJQ29udGFpbmVyGAEaDndpdGhFbnRyeXBvaW50IhYKBGFyZ3MSDkIMCgo6CC9ydW50aW1lShV4eGgzOjdiY2ZkYzI2Y2FiZmZkYjY="

// Verbatim dagger.io/dag.call emitted by the 1.0-beta.30 engine for
// Container.withSecretVariable(name: "CANARY_SECRET_ENV", secret: <object ref>),
// captured from the canary trace. The secret VALUE is never in telemetry.
const dagCallBetaWithSecretVariable = "ChV4eGgzOmU2ZWIzOTRhZmUwNzhhODUSDQoJQ29udGFpbmVyGAEaEndpdGhTZWNyZXRWYXJpYWJsZSIbCgRuYW1lEhM6EUNBTkFSWV9TRUNSRVRfRU5WIiEKBnNlY3JldBIXChV4eGgzOmJjYTkxMDY4NDgzNWRhOTFKFXh4aDM6MmNiMzVhNmNlMWJiNjMxYg=="

func TestCallMounts(t *testing.T) {
	tests := []struct {
		name  string
		attrs map[string]string
		want  []domain.MountInfo
	}{
		{
			name:  "real beta.30 withMountedCache yields the mount point and the SHARED enum",
			attrs: map[string]string{"dagger.io/dag.call": dagCallBetaWithMountedCache},
			want:  []domain.MountInfo{{Path: "/go/pkg/mod", Sharing: "SHARED"}},
		},
		{
			name:  "a call without a sharing argument keeps the sharing empty",
			attrs: map[string]string{"dagger.io/dag.call": dagCallBetaWithMountedCacheNoSharing},
			want:  []domain.MountInfo{{Path: "/cache"}},
		},
		{name: "no call attribute", attrs: map[string]string{}},
		{name: "invalid base64", attrs: map[string]string{"dagger.io/dag.call": "!!!not-base64!!!"}},
		{
			name:  "other call fields are not mounts",
			attrs: map[string]string{"dagger.io/dag.call": dagCallWithEnvVariable},
		},
		{
			name:  "withMountedCache without a path is skipped",
			attrs: map[string]string{"dagger.io/dag.call": dagCallBetaWithWorkdir},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := callMounts(tc.attrs)
			if len(got) != len(tc.want) {
				t.Fatalf("callMounts = %+v, want %+v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("callMounts[%d] = %+v, want %+v", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestExecFromSpanMounts(t *testing.T) {
	// A span whose only signal is a cache mount still gets a view-model: the
	// mount point is user-visible information (where the cache is mounted).
	node := &domain.SpanNode{
		SpanID:     "s",
		Name:       "Container.withMountedCache",
		Attributes: map[string]string{"dagger.io/dag.call": dagCallBetaWithMountedCache},
	}
	spec := execFromSpan(node)
	if spec == nil {
		t.Fatal("execFromSpan = nil, want a view-model carrying the mount")
	}
	if len(spec.Mounts) != 1 || spec.Mounts[0].Path != "/go/pkg/mod" {
		t.Fatalf("mounts = %+v, want the /go/pkg/mod mount", spec.Mounts)
	}
	if spec.Mounts[0].Name != "" {
		t.Fatalf("mount name = %q, want empty (not derivable from telemetry)", spec.Mounts[0].Name)
	}
}

// TestCallEntrypoint pins the entrypoint derivation against the real beta.30
// capture: the declared argv is carried by the dagql call, so the view-model
// never has to guess it.
func TestCallEntrypoint(t *testing.T) {
	tests := []struct {
		name  string
		attrs map[string]string
		want  []string
	}{
		{
			name:  "real beta.30 withEntrypoint yields the declared argv",
			attrs: map[string]string{"dagger.io/dag.call": dagCallBetaWithEntrypoint},
			want:  []string{"/runtime"},
		},
		{name: "no call attribute", attrs: map[string]string{}},
		{name: "invalid base64", attrs: map[string]string{"dagger.io/dag.call": "!!!not-base64!!!"}},
		{
			name:  "another call field is not an entrypoint",
			attrs: map[string]string{"dagger.io/dag.call": dagCallBetaWithMountedCache},
		},
		{
			name:  "withSecretVariable is not an entrypoint",
			attrs: map[string]string{"dagger.io/dag.call": dagCallBetaWithSecretVariable},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := callEntrypoint(tc.attrs)
			if len(got) != len(tc.want) {
				t.Fatalf("callEntrypoint = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("callEntrypoint[%d] = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

// TestExecFromSpanEntrypoint proves an internal Container.withEntrypoint span
// still yields a view-model carrying the entrypoint (and the entrypoint kind),
// which is what keeps it visible in the UI and inside LevelSpanIDs.
func TestExecFromSpanEntrypoint(t *testing.T) {
	node := &domain.SpanNode{
		SpanID: "s",
		Name:   "Container.withEntrypoint",
		Attributes: map[string]string{
			"dagger.io/dag.call":    dagCallBetaWithEntrypoint,
			"dagger.io/ui.internal": "true",
			"dagger.io/cache.type":  "Container",
		},
	}
	spec := execFromSpan(node)
	if spec == nil {
		t.Fatal("execFromSpan = nil, want a view-model carrying the entrypoint")
	}
	if len(spec.Entrypoint) != 1 || spec.Entrypoint[0] != "/runtime" {
		t.Fatalf("entrypoint = %v, want [/runtime]", spec.Entrypoint)
	}
	if spec.Kind != "entrypoint" {
		t.Fatalf("kind = %q, want entrypoint", spec.Kind)
	}
	if len(spec.Args) != 0 || spec.Command != "" {
		t.Fatalf("args = %v / command = %q, want an entrypoint-only view-model", spec.Args, spec.Command)
	}
	// HasMeaningfulExec reads the derived Exec, exactly like the handler after
	// DeriveExec.
	node.Exec = spec
	if !HasMeaningfulExec(node) {
		t.Fatal("HasMeaningfulExec = false, want true for a span with an entrypoint")
	}
}

// TestExecEntrypointCap proves the entrypoint argv is bounded like every other
// derived argv.
func TestExecEntrypointCap(t *testing.T) {
	long := make([]string, maxExecArgv+10)
	for i := range long {
		long[i] = "arg"
	}
	capped := capArgv(long)
	if len(capped) != maxExecArgv {
		t.Fatalf("len(capped) = %d, want %d", len(capped), maxExecArgv)
	}
	if capped[len(capped)-1] != "…" {
		t.Fatalf("last capped arg = %q, want the truncation marker", capped[len(capped)-1])
	}
}

// TestHasMeaningfulExec pins the Go side of the Go/TS parity contract: the same
// vectors are asserted by ui/tests/span-tree.mjs, so a change on either side
// breaks a test.
func TestHasMeaningfulExec(t *testing.T) {
	zero, one := 0, 1
	tests := []struct {
		name string
		node *domain.SpanNode
		want bool
	}{
		{name: "nil node", node: nil, want: false},
		{name: "no exec", node: &domain.SpanNode{Status: "success"}, want: false},
		{name: "empty exec", node: &domain.SpanNode{Exec: &domain.ExecInfo{}, Status: "success"}, want: false},
		{name: "args", node: &domain.SpanNode{Exec: &domain.ExecInfo{Command: "go", Args: []string{"go", "build"}}}, want: true},
		{name: "entrypoint", node: &domain.SpanNode{Exec: &domain.ExecInfo{Kind: "entrypoint", Entrypoint: []string{"/runtime"}}}, want: true},
		{name: "mount only", node: &domain.SpanNode{Exec: &domain.ExecInfo{Mounts: []domain.MountInfo{{Path: "/cache"}}}}, want: false},
		{name: "env", node: &domain.SpanNode{Exec: &domain.ExecInfo{Env: []domain.ExecEnvVar{{Name: "A", Value: "B"}}}}, want: true},
		{name: "cwd", node: &domain.SpanNode{Exec: &domain.ExecInfo{Cwd: "/src"}}, want: true},
		{name: "user", node: &domain.SpanNode{Exec: &domain.ExecInfo{User: "root"}}, want: true},
		{name: "internal cwd only", node: &domain.SpanNode{Name: "Container.withWorkdir", Status: "success", Attributes: map[string]string{"dagger.io/ui.internal": "true"}, Exec: &domain.ExecInfo{Kind: "config", Cwd: "/scratch"}}, want: false},
		{name: "internal user only", node: &domain.SpanNode{Name: "Container.withUser", Status: "success", Attributes: map[string]string{"dagger.io/ui.internal": "true"}, Exec: &domain.ExecInfo{Kind: "config", User: "root"}}, want: false},
		{name: "non-zero exit", node: &domain.SpanNode{Exec: &domain.ExecInfo{ExitCode: &one}, Status: "success"}, want: true},
		{name: "zero exit on failed span", node: &domain.SpanNode{Exec: &domain.ExecInfo{ExitCode: &zero}, Status: "failed"}, want: true},
		{name: "zero exit on success", node: &domain.SpanNode{Exec: &domain.ExecInfo{ExitCode: &zero}, Status: "success"}, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := HasMeaningfulExec(tc.node); got != tc.want {
				t.Fatalf("HasMeaningfulExec = %v, want %v", got, tc.want)
			}
		})
	}
}
