package helm_test

import (
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// supervisorAppConfig decodes the rendered supervisor config.app.yaml into a
// map, so assertions can address app-config keys instead of raw text.
func supervisorAppConfig(t *testing.T, docs []map[string]any) map[string]any {
	t.Helper()
	cm := findSupervisorConfigMap(t, docs)
	data, _ := cm["data"].(map[string]any)
	raw, _ := data["config.app.yaml"].(string)
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("decode config.app.yaml: %v", err)
	}
	return cfg
}

// supervisorAppConfigRaw returns the raw rendered config.app.yaml text.
func supervisorAppConfigRaw(t *testing.T, docs []map[string]any) string {
	t.Helper()
	cm := findSupervisorConfigMap(t, docs)
	data, _ := cm["data"].(map[string]any)
	raw, _ := data["config.app.yaml"].(string)
	return raw
}

// TestRenderedDeadValuesKeysRemoved proves the five deleted Helm values keys and
// their hardcoded render artifacts are gone from the supervisor ConfigMap, while
// the still-consumed app-config keys and the env/Secret credential path stay.
func TestRenderedDeadValuesKeysRemoved(t *testing.T) {
	raw := supervisorAppConfigRaw(t, render(t))
	for _, forbidden := range []string{"access_key", "secret_key", "github_token", "webhook_secret"} {
		// Match a YAML key, not a substring: engine_ca_secret_key is unrelated.
		pattern := regexp.MustCompile(`(?m)^\s+` + forbidden + `:`)
		if pattern.MatchString(raw) {
			t.Errorf("config.app.yaml still renders the %q key; it is supplied out of band", forbidden)
		}
	}

	docs := render(t)
	// The credentials still reach the supervisor: the engine-s3-auth Secret is
	// rendered from the MinIO root credentials and injected as env vars.
	secret := findByKindName(t, docs, "Secret", "engine-s3-auth")
	data, _ := secret["data"].(map[string]any)
	if data == nil {
		// stringData renders as data once applied; helm template keeps the
		// authored key, so accept either form.
		data, _ = secret["stringData"].(map[string]any)
	}
	for _, key := range []string{"accessKey", "secretKey"} {
		if _, ok := data[key]; !ok {
			t.Errorf("engine-s3-auth Secret is missing the %q key", key)
		}
	}
	envNames := supervisorEnvNames(t, docs)
	for _, want := range []string{"DAGGER_KUBERNETES_CACHE_S3_ACCESS_KEY", "DAGGER_KUBERNETES_CACHE_S3_SECRET_KEY"} {
		if !containsSubstring(envNames, want) {
			t.Errorf("supervisor container is missing the %s env var", want)
		}
	}

	// Setting a deleted key from a values file must render cleanly and leak
	// nothing: the key is a no-op, never a hidden credential path.
	legacy := render(t,
		"--set", "supervisor.config.cache.s3.accessKey=deadbeef",
		"--set", "supervisor.config.cache.s3.secretKey=deadsecret",
		"--set", "supervisor.config.raft.recoveryMode=true",
		"--set", "supervisor.config.cli.upstream.githubToken=deadgithub",
		"--set", "supervisor.config.forge.webhookSecret=deadhmac",
	)
	legacyRaw := supervisorAppConfigRaw(t, legacy)
	for _, forbidden := range []string{"deadbeef", "deadsecret", "deadgithub", "deadhmac", "recovery_mode"} {
		if strings.Contains(legacyRaw, forbidden) {
			t.Errorf("config.app.yaml leaks %q from a deleted values key", forbidden)
		}
	}
}

// supervisorEnvNames returns every env var name of the supervisor container.
func supervisorEnvNames(t *testing.T, docs []map[string]any) []string {
	t.Helper()
	containers, _ := supervisorPodSpec(t, docs)["containers"].([]any)
	if len(containers) == 0 {
		t.Fatal("supervisor StatefulSet has no containers")
	}
	container, _ := containers[0].(map[string]any)
	env, _ := container["env"].([]any)
	names := make([]string, 0, len(env))
	for _, raw := range env {
		entry, _ := raw.(map[string]any)
		if name, ok := entry["name"].(string); ok {
			names = append(names, name)
		}
	}
	return names
}

func containsSubstring(haystack []string, needle string) bool {
	for _, item := range haystack {
		if strings.Contains(item, needle) {
			return true
		}
	}
	return false
}

// TestRenderedChecksWorkflowsDefaultEnabled proves checks AND workflows render
// enabled from the chart defaults, and that each stays independently
// overridable (the documented kill switches).
func TestRenderedChecksWorkflowsDefaultEnabled(t *testing.T) {
	cases := []struct {
		name          string
		args          []string
		wantChecks    bool
		wantWorkflows bool
	}{
		{name: "defaults", wantChecks: true, wantWorkflows: true},
		{name: "checks off", args: []string{"--set", "supervisor.config.checks.enabled=false"}, wantChecks: false, wantWorkflows: true},
		{name: "workflows off", args: []string{"--set", "supervisor.config.workflows.enabled=false"}, wantChecks: true, wantWorkflows: false},
		{
			name:          "both off",
			args:          []string{"--set", "supervisor.config.checks.enabled=false", "--set", "supervisor.config.workflows.enabled=false"},
			wantChecks:    false,
			wantWorkflows: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := supervisorAppConfig(t, render(t, tc.args...))
			checks, _ := nested(cfg, "checks", "enabled").(bool)
			workflows, _ := nested(cfg, "workflows", "enabled").(bool)
			if checks != tc.wantChecks {
				t.Errorf("checks.enabled = %v, want %v", checks, tc.wantChecks)
			}
			if workflows != tc.wantWorkflows {
				t.Errorf("workflows.enabled = %v, want %v", workflows, tc.wantWorkflows)
			}
			// Both blocks always render their runner settings, so enabling
			// either feature needs no extra values.
			for _, feature := range []string{"checks", "workflows"} {
				if image, _ := nested(cfg, feature, "job_image").(string); image == "" {
					t.Errorf("%s.job_image is empty", feature)
				}
				if namespace, _ := nested(cfg, feature, "namespace").(string); namespace != "test-ns" {
					t.Errorf("%s.namespace = %q, want test-ns", feature, namespace)
				}
			}
		})
	}
}

// TestRenderedRemoteCacheEngineEndpoint proves the engine-presign host is
// auto-computed (previously it was always empty), that explicit values win in
// the documented precedence order, and that an unresolvable endpoint fails the
// render only when the remote cache is enabled.
func TestRenderedRemoteCacheEngineEndpoint(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{name: "defaults to the bundled minio service", want: "test-release-minio.test-ns.svc:9000"},
		{
			name: "explicit engineEndpoint",
			args: []string{"--set", "supervisor.config.cache.remote.engineEndpoint=engine.example.com:9000"},
			want: "engine.example.com:9000",
		},
		{
			name: "legacy s3EngineEndpoint",
			args: []string{"--set", "supervisor.config.cache.remote.s3EngineEndpoint=legacy.example.com:9000"},
			want: "legacy.example.com:9000",
		},
		{
			name: "legacy wins over the canonical key",
			args: []string{
				"--set", "supervisor.config.cache.remote.s3EngineEndpoint=legacy.example.com:9000",
				"--set", "supervisor.config.cache.remote.engineEndpoint=engine.example.com:9000",
			},
			want: "legacy.example.com:9000",
		},
		{
			name: "explicit cache.s3.endpoint without minio",
			args: []string{
				"--set", "minio.enabled=false",
				"--set", "supervisor.config.cache.s3.endpoint=s3.example.com:9000",
			},
			want: "s3.example.com:9000",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := supervisorAppConfig(t, render(t, tc.args...))
			got, _ := nested(cfg, "cache", "remote", "s3_engine_endpoint").(string)
			if got != tc.want {
				t.Fatalf("cache.remote.s3_engine_endpoint = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestRenderedRemoteCacheEndpointFailFast proves the render fails closed when
// the remote cache is enabled but no endpoint resolves, and that disabling the
// remote cache keeps the empty case valid.
func TestRenderedRemoteCacheEndpointFailFast(t *testing.T) {
	out := renderErr(t,
		"--set", "minio.enabled=false",
		"--set", "supervisor.config.cache.remote.enabled=true",
	)
	if !strings.Contains(out, "cache.remote.enabled requires an S3 endpoint") {
		t.Fatalf("render error does not explain the missing endpoint:\n%s", out)
	}

	// The same values render once an endpoint exists.
	cfg := supervisorAppConfig(t, render(t,
		"--set", "minio.enabled=false",
		"--set", "supervisor.config.cache.remote.enabled=true",
		"--set", "supervisor.config.cache.remote.engineEndpoint=engine.example.com:9000",
	))
	if got, _ := nested(cfg, "cache", "remote", "s3_engine_endpoint").(string); got != "engine.example.com:9000" {
		t.Fatalf("s3_engine_endpoint = %q, want engine.example.com:9000", got)
	}

	// No endpoint and no minio stays valid while the remote cache is disabled.
	cfg = supervisorAppConfig(t, render(t, "--set", "minio.enabled=false"))
	if got, _ := nested(cfg, "cache", "remote", "s3_engine_endpoint").(string); got != "" {
		t.Fatalf("s3_engine_endpoint = %q, want \"\" when nothing resolves and the remote cache is off", got)
	}
}

// TestRenderedImageCacheTTLGC proves the TTL tag pruner moved to
// imageCache.ttlGc, keeps its rendered shape, and still honors the deprecated
// supervisor.config.imageCache.gc per field (legacy wins).
func TestRenderedImageCacheTTLGC(t *testing.T) {
	type gc struct {
		enabled  bool
		maxAge   string
		schedule string
		dryRun   bool
	}
	cases := []struct {
		name string
		args []string
		want gc
	}{
		{
			name: "canonical defaults",
			args: []string{"--set", "imageCache.enabled=true"},
			want: gc{enabled: false, maxAge: "168h", schedule: "1h", dryRun: false},
		},
		{
			name: "canonical override",
			args: []string{
				"--set", "imageCache.enabled=true",
				"--set", "imageCache.ttlGc.enabled=true",
				"--set", "imageCache.ttlGc.maxAge=24h",
				"--set", "imageCache.ttlGc.schedule=30m",
				"--set", "imageCache.ttlGc.dryRun=true",
			},
			want: gc{enabled: true, maxAge: "24h", schedule: "30m", dryRun: true},
		},
		{
			name: "legacy key wins",
			args: []string{
				"--set", "imageCache.enabled=true",
				"--set", "imageCache.ttlGc.maxAge=24h",
				"--set", "supervisor.config.imageCache.gc.maxAge=48h",
			},
			want: gc{enabled: false, maxAge: "48h", schedule: "1h", dryRun: false},
		},
		{
			name: "legacy key alone",
			args: []string{
				"--set", "imageCache.enabled=true",
				"--set", "supervisor.config.imageCache.gc.enabled=true",
				"--set", "supervisor.config.imageCache.gc.dryRun=true",
			},
			want: gc{enabled: true, maxAge: "168h", schedule: "1h", dryRun: true},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := supervisorAppConfig(t, render(t, tc.args...))
			got, _ := nested(cfg, "image_cache", "gc").(map[string]any)
			if got == nil {
				if tc.want != (gc{}) {
					t.Fatalf("image_cache.gc is not rendered")
				}
				return
			}
			enabled, _ := got["enabled"].(bool)
			maxAge, _ := got["max_age"].(string)
			schedule, _ := got["schedule"].(string)
			dryRun, _ := got["dry_run"].(bool)
			if (gc{enabled: enabled, maxAge: maxAge, schedule: schedule, dryRun: dryRun}) != tc.want {
				t.Fatalf("image_cache.gc = %+v, want %+v", got, tc.want)
			}
		})
	}

	// Without the image cache the supervisor gets no image_cache block at all.
	cfg := supervisorAppConfig(t, render(t))
	if block, _ := nested(cfg, "image_cache").(map[string]any); block != nil {
		t.Fatalf("image_cache must not render while imageCache.enabled=false: %v", block)
	}
}

// TestRenderedForeignRunnerNamespaceFails proves a check/workflow Job namespace
// that the namespaced Role cannot reach fails the render, and that
// clusterScope=true (a ClusterRole) permits it.
func TestRenderedForeignRunnerNamespaceFails(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "checks namespace",
			args: []string{"--set", "supervisor.config.checks.namespace=other-ns"},
			want: `supervisor.config.checks.namespace="other-ns" must equal the release namespace "test-ns"`,
		},
		{
			name: "workflows namespace",
			args: []string{"--set", "supervisor.config.workflows.namespace=other-ns"},
			want: `supervisor.config.workflows.namespace="other-ns" must equal the release namespace "test-ns"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := renderErr(t, tc.args...)
			if !strings.Contains(out, tc.want) {
				t.Fatalf("render error does not mention the namespaced-Role constraint:\n%s", out)
			}
		})
	}

	// clusterScope=true renders a ClusterRole, so the namespace is reachable.
	cfg := supervisorAppConfig(t, render(t,
		"--set", "supervisor.serviceAccount.clusterScope=true",
		"--set", "supervisor.config.checks.namespace=other-ns",
		"--set", "supervisor.config.workflows.namespace=other-ns",
	))
	if got, _ := nested(cfg, "checks", "namespace").(string); got != "other-ns" {
		t.Fatalf("checks.namespace = %q, want other-ns", got)
	}

	// A disabled feature may name any namespace: nothing is dispatched.
	cfg = supervisorAppConfig(t, render(t,
		"--set", "supervisor.config.checks.enabled=false",
		"--set", "supervisor.config.checks.namespace=other-ns",
	))
	if got, _ := nested(cfg, "checks", "enabled").(bool); got {
		t.Fatal("checks.enabled = true, want false")
	}
}
