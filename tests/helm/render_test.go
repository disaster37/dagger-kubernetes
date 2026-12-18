package helm_test

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// chartPath resolves the chart directory relative to this test file.
func chartPath(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "deploy", "helm", "dagger-kubernetes")
}

// render runs `helm template` and returns the decoded manifests. It skips
// cleanly when Helm is not installed so unit-only environments stay green.
func render(t *testing.T, extraArgs ...string) []map[string]any {
	t.Helper()
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm not installed; skipping chart render assertions")
	}
	args := make([]string, 0, 5+len(extraArgs))
	args = append(args, "template", "test-release", chartPath(t), "--namespace", "test-ns")
	args = append(args, extraArgs...)
	cmd := exec.Command(helm, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, stderr.String())
	}
	var docs []map[string]any
	for _, raw := range strings.Split(string(out), "\n---\n") {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var doc map[string]any
		if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatalf("decode rendered manifest: %v\n%s", err, raw)
		}
		if len(doc) > 0 {
			docs = append(docs, doc)
		}
	}
	if len(docs) == 0 {
		t.Fatal("helm template produced no manifests")
	}
	return docs
}

// findSupervisorStatefulSet picks the StatefulSet whose pod template carries
// the kill -TERM 1 preStop hook (the supervisor); dependency charts also render
// StatefulSets.
func findSupervisorStatefulSet(t *testing.T, docs []map[string]any) map[string]any {
	t.Helper()
	for _, doc := range docs {
		if doc["kind"] != "StatefulSet" {
			continue
		}
		if nested(doc, "spec", "template", "spec", "containers") == nil {
			continue
		}
		containers, _ := nested(doc, "spec", "template", "spec", "containers").([]any)
		for _, raw := range containers {
			container, _ := raw.(map[string]any)
			if container == nil {
				continue
			}
			command := strings.Join(stringSlice(nested(container, "lifecycle", "preStop", "exec", "command")), " ")
			if strings.Contains(command, "kill -TERM 1") {
				return doc
			}
		}
	}
	t.Fatal("supervisor StatefulSet not rendered")
	return nil
}

func findSupervisorConfigMap(t *testing.T, docs []map[string]any) map[string]any {
	t.Helper()
	for _, doc := range docs {
		if doc["kind"] != "ConfigMap" {
			continue
		}
		data, _ := doc["data"].(map[string]any)
		if _, ok := data["config.app.yaml"]; ok {
			return doc
		}
	}
	t.Fatal("supervisor ConfigMap not rendered")
	return nil
}

func nested(m map[string]any, keys ...string) any {
	var cur any = m
	for _, key := range keys {
		asMap, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = asMap[key]
	}
	return cur
}

func TestRenderedRaftConfiguration(t *testing.T) {
	docs := render(t)
	cm := findSupervisorConfigMap(t, docs)
	data, _ := cm["data"].(map[string]any)
	raw, _ := data["config.app.yaml"].(string)
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("decode config.app.yaml: %v", err)
	}

	cases := []struct {
		name string
		path []string
		want any
	}{
		{"pki_mode", []string{"raft", "tls", "pki_mode"}, "self-signed"},
		{"rotation_period", []string{"raft", "tls", "rotation_period"}, "24h"},
		{"rotation_check_interval", []string{"raft", "tls", "rotation_check_interval"}, "30s"},
		{"keyring_rotation_enabled", []string{"raft", "tls", "keyring_rotation_enabled"}, true},
		{"ca_validity", []string{"raft", "tls", "ca_validity"}, "262800h"},
		{"performance_multiplier", []string{"raft", "performance_multiplier"}, 5.0},
		{"raft_log_cache_size", []string{"raft", "raft_log_cache_size"}, 512.0},
		{"termination_grace_period", []string{"raft", "termination_grace_period"}, "60s"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := nested(cfg, tc.path...); got != tc.want {
				t.Fatalf("%s = %#v, want %#v", strings.Join(tc.path, "."), got, tc.want)
			}
		})
	}
}

func TestRenderedPKIModeOverride(t *testing.T) {
	docs := render(t, "--set", "supervisor.config.raft.tls.pkiMode=shared-ca")
	cm := findSupervisorConfigMap(t, docs)
	data, _ := cm["data"].(map[string]any)
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(data["config.app.yaml"].(string)), &cfg); err != nil {
		t.Fatalf("decode config.app.yaml: %v", err)
	}
	if got := nested(cfg, "raft", "tls", "pki_mode"); got != "shared-ca" {
		t.Fatalf("pki_mode = %#v, want shared-ca", got)
	}
}

func TestRenderedStatefulSetLifecycle(t *testing.T) {
	docs := render(t)
	sts := findSupervisorStatefulSet(t, docs)
	spec, _ := sts["spec"].(map[string]any)
	if got := spec["podManagementPolicy"]; got != "Parallel" {
		t.Fatalf("podManagementPolicy = %#v, want Parallel", got)
	}
	if strategy, ok := spec["updateStrategy"].(map[string]any); ok {
		if typ, ok := strategy["type"]; ok && typ != "RollingUpdate" {
			t.Fatalf("updateStrategy.type = %#v, want RollingUpdate or unset", typ)
		}
	}

	template, _ := spec["template"].(map[string]any)
	podSpec, _ := template["spec"].(map[string]any)
	grace, _ := podSpec["terminationGracePeriodSeconds"].(float64)
	if grace != 60 {
		t.Fatalf("terminationGracePeriodSeconds = %v, want 60", podSpec["terminationGracePeriodSeconds"])
	}

	containers, _ := podSpec["containers"].([]any)
	if len(containers) == 0 {
		t.Fatal("no containers rendered")
	}
	container, _ := containers[0].(map[string]any)

	preStop := nested(container, "lifecycle", "preStop", "exec", "command")
	preStopText := strings.Join(stringSlice(preStop), " ")
	if strings.Contains(preStopText, "leave") || strings.Contains(preStopText, "sleep") {
		t.Fatalf("preStop must only send SIGTERM, got %q", preStopText)
	}
	if !strings.Contains(preStopText, "kill -TERM 1") {
		t.Fatalf("preStop must send SIGTERM to PID 1, got %q", preStopText)
	}

	assertProbe(t, container, "startupProbe", "/startup")
	assertProbe(t, container, "readinessProbe", "/readyz")
	assertProbe(t, container, "livenessProbe", "/healthz")

	pvcs, _ := spec["volumeClaimTemplates"].([]any)
	if len(pvcs) == 0 {
		t.Fatal("persistence must render per-pod volumeClaimTemplates")
	}
	pvc, _ := pvcs[0].(map[string]any)
	pvcSpec, _ := pvc["spec"].(map[string]any)
	modes, _ := pvcSpec["accessModes"].([]any)
	if len(modes) == 0 || modes[0] != "ReadWriteOnce" {
		t.Fatalf("volumeClaimTemplates accessModes = %#v, want ReadWriteOnce", pvcSpec["accessModes"])
	}
}

func assertProbe(t *testing.T, container map[string]any, name, path string) {
	t.Helper()
	probe, _ := container[name].(map[string]any)
	if probe == nil {
		t.Fatalf("%s not rendered", name)
	}
	httpGet, _ := probe["httpGet"].(map[string]any)
	if httpGet["path"] != path {
		t.Fatalf("%s path = %#v, want %s", name, httpGet["path"], path)
	}
}

func stringSlice(v any) []string {
	items, _ := v.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, _ := item.(string)
		out = append(out, s)
	}
	return out
}

func TestNoHPA(t *testing.T) {
	for _, doc := range render(t) {
		if doc["kind"] == "HorizontalPodAutoscaler" {
			t.Fatal("a Raft quorum cluster must not be HPA-scaled")
		}
	}
}

// TestRenderedPersistenceDisabledIsDevOnly proves persistence.enabled=false
// drops the per-pod volumeClaimTemplates (emptyDir dev-only mode, documented in
// values.yaml — never a production Raft deployment).
func TestRenderedPersistenceDisabledIsDevOnly(t *testing.T) {
	docs := render(t, "--set", "supervisor.persistence.enabled=false")
	sts := findSupervisorStatefulSet(t, docs)
	spec, _ := sts["spec"].(map[string]any)
	if pvcs, _ := spec["volumeClaimTemplates"].([]any); len(pvcs) != 0 {
		t.Fatalf("persistence disabled must not render volumeClaimTemplates, got %d", len(pvcs))
	}
}

// TestRenderedGraceKubeletAndAppAgree proves a non-default grace value reaches
// BOTH the kubelet (terminationGracePeriodSeconds) and the application config
// (raft.termination_grace_period), so the drain bound and the SIGKILL deadline
// can never diverge (companion plan Task 5: kubelet and application grace
// durations agree).
// TestRenderedPersistenceLabels proves supervisor.persistence.labels is merged
// into the db volumeClaimTemplate (and therefore every new Raft PVC) alongside
// the chart selector labels, and stays absent from the default render. Keys
// with dots (Longhorn recurring-job labels) must survive verbatim.
func TestRenderedPersistenceLabels(t *testing.T) {
	t.Parallel()

	const labelsJSON = `{"recurring-job-group.longhorn.io/nobackup":"enabled","recurring-job.longhorn.io/source":"enabled"}`
	docs := render(t, "--set-json", "supervisor.persistence.labels="+labelsJSON)
	sts := findSupervisorStatefulSet(t, docs)
	spec, _ := sts["spec"].(map[string]any)
	pvcs, _ := spec["volumeClaimTemplates"].([]any)
	if len(pvcs) == 0 {
		t.Fatal("persistence must render per-pod volumeClaimTemplates")
	}
	pvc, _ := pvcs[0].(map[string]any)
	labels, _ := nested(pvc, "metadata", "labels").(map[string]any)

	want := map[string]string{
		"app.kubernetes.io/name":                   "dagger-kubernetes",
		"app.kubernetes.io/instance":               "test-release",
		"recurring-job-group.longhorn.io/nobackup": "enabled",
		"recurring-job.longhorn.io/source":         "enabled",
	}
	for key, value := range want {
		if got, _ := labels[key].(string); got != value {
			t.Fatalf("volumeClaimTemplates[0].metadata.labels[%q] = %#v, want %q (labels: %#v)", key, labels[key], value, labels)
		}
	}

	defaultDocs := render(t)
	defaultSTS := findSupervisorStatefulSet(t, defaultDocs)
	defaultSpec, _ := defaultSTS["spec"].(map[string]any)
	defaultPVCs, _ := defaultSpec["volumeClaimTemplates"].([]any)
	if len(defaultPVCs) == 0 {
		t.Fatal("persistence must render per-pod volumeClaimTemplates")
	}
	defaultPVC, _ := defaultPVCs[0].(map[string]any)
	defaultLabels, _ := nested(defaultPVC, "metadata", "labels").(map[string]any)
	for _, key := range []string{"recurring-job-group.longhorn.io/nobackup", "recurring-job.longhorn.io/source"} {
		if _, ok := defaultLabels[key]; ok {
			t.Fatalf("default render must not carry %q, got %#v", key, defaultLabels)
		}
	}
}

func TestRenderedGraceKubeletAndAppAgree(t *testing.T) {
	docs := render(t, "--set", "supervisor.config.raft.terminationGracePeriodSeconds=45")

	sts := findSupervisorStatefulSet(t, docs)
	spec, _ := sts["spec"].(map[string]any)
	template, _ := spec["template"].(map[string]any)
	podSpec, _ := template["spec"].(map[string]any)
	if grace, _ := podSpec["terminationGracePeriodSeconds"].(float64); grace != 45 {
		t.Fatalf("kubelet terminationGracePeriodSeconds = %v, want 45", podSpec["terminationGracePeriodSeconds"])
	}

	cm := findSupervisorConfigMap(t, docs)
	data, _ := cm["data"].(map[string]any)
	raw, _ := data["config.app.yaml"].(string)
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("decode config.app.yaml: %v", err)
	}
	if got := nested(cfg, "raft", "termination_grace_period"); got != "45s" {
		t.Fatalf("app raft.termination_grace_period = %#v, want \"45s\"", got)
	}
}

func TestRenderedForwardRetryKeys(t *testing.T) {
	cm := findSupervisorConfigMap(t, render(t))
	data, _ := cm["data"].(map[string]any)
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(data["config.app.yaml"].(string)), &cfg); err != nil {
		t.Fatalf("decode config.app.yaml: %v", err)
	}
	tests := []struct {
		path []string
		want any
	}{
		{[]string{"server", "forward_retry", "enabled"}, true},
		{[]string{"server", "forward_retry", "max_attempts"}, 3.0},
		{[]string{"server", "forward_retry", "per_attempt_timeout"}, "2s"},
		{[]string{"server", "forward_retry", "total_budget"}, "5s"},
		{[]string{"server", "forward_retry", "retry_after_seconds"}, 1.0},
		{[]string{"server", "forward_retry", "response_header_timeout"}, "15m"},
		{[]string{"fleet", "engine_wait_ready_timeout"}, "10m"},
	}
	for _, tc := range tests {
		if got := nested(cfg, tc.path...); got != tc.want {
			t.Fatalf("%s = %#v, want %#v", strings.Join(tc.path, "."), got, tc.want)
		}
	}
}

// TestRenderedForwardRetryOverrides proves the configured forward retry and
// provisioning wait knobs render into the supervisor ConfigMap.
func TestRenderedForwardRetryOverrides(t *testing.T) {
	cm := findSupervisorConfigMap(t, render(t,
		"--set", "supervisor.config.server.forwardRetry.perAttemptTimeout=7s",
		"--set", "supervisor.config.server.forwardRetry.responseHeaderTimeout=20m",
		"--set", "supervisor.config.fleet.engineWaitReadyTimeout=12m",
	))
	data, _ := cm["data"].(map[string]any)
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(data["config.app.yaml"].(string)), &cfg); err != nil {
		t.Fatalf("decode config.app.yaml: %v", err)
	}
	if got := nested(cfg, "server", "forward_retry", "per_attempt_timeout"); got != "7s" {
		t.Fatalf("per_attempt_timeout = %#v, want 7s", got)
	}
	if got := nested(cfg, "server", "forward_retry", "response_header_timeout"); got != "20m" {
		t.Fatalf("response_header_timeout = %#v, want 20m", got)
	}
	if got := nested(cfg, "fleet", "engine_wait_ready_timeout"); got != "12m" {
		t.Fatalf("engine_wait_ready_timeout = %#v, want 12m", got)
	}
}

// findTempoConfigMap picks the Tempo ConfigMap (data carries tempo.yaml).
func findTempoConfigMap(t *testing.T, docs []map[string]any) map[string]any {
	t.Helper()
	for _, doc := range docs {
		if doc["kind"] != "ConfigMap" {
			continue
		}
		data, _ := doc["data"].(map[string]any)
		if _, ok := data["tempo.yaml"]; ok {
			return doc
		}
	}
	t.Fatal("tempo ConfigMap not rendered")
	return nil
}

// TestRenderedTempoLargeTraceQueryConfig pins the Tempo settings that let a
// large Dagger run's trace-by-ID response through: the gRPC message limits on
// both the server and the querier's frontend-worker client (the 16 MiB default
// made the query-frontend answer "response larger than the max" and the
// pipeline view render no steps), the ingest bound they must cover, and the
// memory limit that scales with it.
func TestRenderedTempoLargeTraceQueryConfig(t *testing.T) {
	docs := render(t)

	cm := findTempoConfigMap(t, docs)
	data, _ := cm["data"].(map[string]any)
	raw, _ := data["tempo.yaml"].(string)
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("decode tempo.yaml: %v", err)
	}

	const wantMsgSize = 67108864 // 64 MiB
	cases := []struct {
		path []string
		want float64
	}{
		{[]string{"server", "grpc_server_max_recv_msg_size"}, wantMsgSize},
		{[]string{"server", "grpc_server_max_send_msg_size"}, wantMsgSize},
		{[]string{"server", "http_listen_port"}, 3200},
		{[]string{"querier", "frontend_worker", "grpc_client_config", "max_recv_msg_size"}, wantMsgSize},
		{[]string{"querier", "frontend_worker", "grpc_client_config", "max_send_msg_size"}, wantMsgSize},
		{[]string{"overrides", "defaults", "global", "max_bytes_per_trace"}, 32000000},
	}
	for _, tc := range cases {
		got := nested(cfg, tc.path...)
		// sigs.k8s.io/yaml decodes integers as float64; compare numerically.
		gotF, gotOK := got.(float64)
		if !gotOK || gotF != tc.want {
			t.Fatalf("%s = %#v, want %v", strings.Join(tc.path, "."), got, tc.want)
		}
	}

	// Inline lookup: findDoc is not available on every base this test compiles
	// against, and a same-named helper would collide with it.
	var sts map[string]any
	for _, doc := range docs {
		if doc["kind"] != "StatefulSet" {
			continue
		}
		meta, _ := doc["metadata"].(map[string]any)
		if meta["name"] == "test-release-tempo" {
			sts = doc
			break
		}
	}
	if sts == nil {
		t.Fatal("tempo StatefulSet not rendered")
	}
	containers, _ := nested(sts, "spec", "template", "spec", "containers").([]any)
	if len(containers) == 0 {
		t.Fatal("tempo StatefulSet has no containers")
	}
	container, _ := containers[0].(map[string]any)
	memory, _ := nested(container, "resources", "limits", "memory").(string)
	if memory != "4Gi" {
		t.Fatalf("tempo memory limit = %q, want 4Gi (scales with max_bytes_per_trace)", memory)
	}
}
