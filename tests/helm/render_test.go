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

// raftAdmissionAPIVersion is the admission API the Raft bootstrap-Secret guard
// requires; offline `helm template` runs must declare it explicitly.
const raftAdmissionAPIVersion = "admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy"

// renderErr runs `helm template` and returns the combined output of a failing
// render, so the chart's fail-closed contract can be asserted.
func renderErr(t *testing.T, extraArgs ...string) string {
	t.Helper()
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm not installed; skipping chart render assertions")
	}
	args := make([]string, 0, 7+len(extraArgs))
	args = append(args, "template", "test-release", chartPath(t), "--namespace", "test-ns",
		"--api-versions", raftAdmissionAPIVersion)
	args = append(args, extraArgs...)
	out, err := exec.Command(helm, args...).CombinedOutput()
	if err == nil {
		t.Fatalf("expected the render to fail, got success:\n%s", string(out))
	}
	return string(out)
}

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
	args := make([]string, 0, 7+len(extraArgs))
	args = append(args, "template", "test-release", chartPath(t), "--namespace", "test-ns",
		"--api-versions", raftAdmissionAPIVersion)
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
		{"performance_multiplier", []string{"raft", "performance_multiplier"}, 2.0},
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
	if grace != 65 {
		t.Fatalf("terminationGracePeriodSeconds = %v, want 65 (60s Raft grace + 5s preStop delay)", podSpec["terminationGracePeriodSeconds"])
	}

	containers, _ := podSpec["containers"].([]any)
	if len(containers) == 0 {
		t.Fatal("no containers rendered")
	}
	container, _ := containers[0].(map[string]any)

	preStop := nested(container, "lifecycle", "preStop", "exec", "command")
	preStopText := strings.Join(stringSlice(preStop), " ")
	if strings.Contains(preStopText, "leave") {
		t.Fatalf("preStop must never call LeaveCluster, got %q", preStopText)
	}
	if !strings.Contains(preStopText, "sleep 5") {
		t.Fatalf("preStop must wait 5s for endpoint removal before SIGTERM, got %q", preStopText)
	}
	if !strings.Contains(preStopText, "kill -TERM 1") {
		t.Fatalf("preStop must send SIGTERM to PID 1, got %q", preStopText)
	}

	assertProbe(t, container, "startupProbe", "/startup")
	assertProbe(t, container, "readinessProbe", "/readyz")
	// Liveness must never be membership-gated: a draining or removed pod would
	// otherwise be restarted mid-drain.
	assertProbe(t, container, "livenessProbe", "/livez")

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

// TestRenderedGraceKubeletBudgetAndAppGraceAgree proves a non-default grace
// value reaches the application config unchanged, while the kubelet grace is
// the application drain budget plus the preStop endpoint-drain delay. That
// keeps the preStop wait, the Raft drain, and the SIGKILL deadline ordered.
func TestRenderedGraceKubeletBudgetAndAppGraceAgree(t *testing.T) {
	docs := render(t, "--set", "supervisor.config.raft.terminationGracePeriodSeconds=45")

	sts := findSupervisorStatefulSet(t, docs)
	spec, _ := sts["spec"].(map[string]any)
	template, _ := spec["template"].(map[string]any)
	podSpec, _ := template["spec"].(map[string]any)
	if grace, _ := podSpec["terminationGracePeriodSeconds"].(float64); grace != 50 {
		t.Fatalf("kubelet terminationGracePeriodSeconds = %v, want 50 (45s app grace + 5s preStop)", podSpec["terminationGracePeriodSeconds"])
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

	noWait := render(t, "--set", "supervisor.config.raft.terminationGracePeriodSeconds=45", "--set", "supervisor.preStopDelaySeconds=0")
	noWaitSTS := findSupervisorStatefulSet(t, noWait)
	noWaitSpec, _ := noWaitSTS["spec"].(map[string]any)
	noWaitTemplate, _ := noWaitSpec["template"].(map[string]any)
	noWaitPod, _ := noWaitTemplate["spec"].(map[string]any)
	if grace, _ := noWaitPod["terminationGracePeriodSeconds"].(float64); grace != 45 {
		t.Fatalf("kubelet grace with preStopDelaySeconds=0 = %v, want 45", noWaitPod["terminationGracePeriodSeconds"])
	}
	containers, _ := noWaitPod["containers"].([]any)
	container, _ := containers[0].(map[string]any)
	preStopText := strings.Join(stringSlice(nested(container, "lifecycle", "preStop", "exec", "command")), " ")
	if strings.Contains(preStopText, "sleep") {
		t.Fatalf("preStopDelaySeconds=0 must not render a sleep, got %q", preStopText)
	}
	if !strings.Contains(preStopText, "kill -TERM 1") {
		t.Fatalf("preStop must still send SIGTERM to PID 1, got %q", preStopText)
	}
}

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

// findDoc returns the first manifest of the given kind and name.
func findDoc(docs []map[string]any, kind, name string) map[string]any {
	for _, doc := range docs {
		if doc["kind"] != kind {
			continue
		}
		metadata, _ := doc["metadata"].(map[string]any)
		if metadata["name"] == name {
			return doc
		}
	}
	return nil
}

func TestRenderedRaftSecretAdmissionGuard(t *testing.T) {
	docs := render(t)
	const guard = "test-release-dagger-kubernetes-test-ns-raft-secret-create"

	policy := findDoc(docs, "ValidatingAdmissionPolicy", guard)
	if policy == nil {
		t.Fatal("ValidatingAdmissionPolicy not rendered by default")
	}
	spec, _ := policy["spec"].(map[string]any)
	if got := spec["failurePolicy"]; got != "Fail" {
		t.Fatalf("failurePolicy = %#v, want Fail (the guard must fail closed)", got)
	}

	// Only the managed bootstrap Secret is matched.
	conditions, _ := spec["matchConditions"].([]any)
	expressions := make([]string, 0, len(conditions))
	for _, raw := range conditions {
		condition, _ := raw.(map[string]any)
		expression, _ := condition["expression"].(string)
		expressions = append(expressions, expression)
	}
	if len(expressions) != 1 || !strings.Contains(expressions[0], `test-release-dagger-kubernetes-raft-ca`) {
		t.Fatalf("matchConditions = %#v, want a single match on the managed raft CA Secret", expressions)
	}
	// DELETE admission requests leave object null and carry the existing Secret
	// in oldObject. Reading object.metadata.name unconditionally makes the CEL
	// expression error, and failurePolicy=Fail then denies every DELETE,
	// including the documented break-glass recovery.
	if !strings.Contains(expressions[0], "oldObject.metadata.name") {
		t.Fatalf("matchConditions = %q, want DELETE to read oldObject.metadata.name (object is null on DELETE)", expressions[0])
	}

	rules, _ := nested(spec, "matchConstraints", "resourceRules").([]any)
	if len(rules) != 1 {
		t.Fatalf("matchConstraints.resourceRules = %#v, want one rule", rules)
	}
	rule, _ := rules[0].(map[string]any)
	if ops := strings.Join(stringSlice(rule["operations"]), ","); ops != "CREATE,UPDATE,DELETE" {
		t.Fatalf("operations = %q, want CREATE,UPDATE,DELETE (DELETE is the break-glass path)", ops)
	}
	if resources := strings.Join(stringSlice(rule["resources"]), ","); resources != "secrets" {
		t.Fatalf("resources = %q, want secrets", resources)
	}

	validations, _ := spec["validations"].([]any)
	if len(validations) != 3 {
		t.Fatalf("validations = %d, want 3 (origin + namespace/labels + DELETE break-glass)", len(validations))
	}
	origin, _ := validations[0].(map[string]any)
	originExpr, _ := origin["expression"].(string)
	if !strings.Contains(originExpr, "system:serviceaccount:test-ns:test-release-dagger-kubernetes") {
		t.Fatalf("origin validation = %q, want the supervisor ServiceAccount", originExpr)
	}
	// The SA check must not gate DELETE: validations are ANDed, so without the
	// operation gate a break-glass identity (never the supervisor SA) would be
	// denied by this rule even when the break-glass list names it, leaving the
	// documented quorum-loss recovery path unusable.
	if !strings.Contains(originExpr, `request.operation == "DELETE" ||`) {
		t.Fatalf("origin validation = %q, want the SA check gated on operation != DELETE so the break-glass rule can admit a DELETE", originExpr)
	}
	labels, _ := validations[1].(map[string]any)
	labelExpr, _ := labels["expression"].(string)
	for _, want := range []string{
		`object.metadata.namespace == "test-ns"`,
		"app.kubernetes.io/name",
		"app.kubernetes.io/instance",
		"app.kubernetes.io/managed-by",
		"helm.sh/chart",
	} {
		if !strings.Contains(labelExpr, want) {
			t.Fatalf("label validation %q missing %q", labelExpr, want)
		}
	}

	deleteGuard, _ := validations[2].(map[string]any)
	deleteExpr, _ := deleteGuard["expression"].(string)
	if !strings.Contains(deleteExpr, `request.operation != "DELETE"`) {
		t.Fatalf("DELETE validation = %q, want the operation guard", deleteExpr)
	}
	// Fail closed: an empty break-glass list denies DELETE for everyone.
	if !strings.Contains(deleteExpr, "request.userInfo.username in []") {
		t.Fatalf("DELETE validation = %q, want an empty (deny-all) break-glass list by default", deleteExpr)
	}

	binding := findDoc(docs, "ValidatingAdmissionPolicyBinding", guard)
	if binding == nil {
		t.Fatal("ValidatingAdmissionPolicyBinding not rendered by default")
	}
	bindingSpec, _ := binding["spec"].(map[string]any)
	if bindingSpec["policyName"] != guard {
		t.Fatalf("binding policyName = %#v, want %s", bindingSpec["policyName"], guard)
	}
	if actions := strings.Join(stringSlice(bindingSpec["validationActions"]), ","); actions != "Deny,Audit" {
		t.Fatalf("validationActions = %q, want Deny,Audit", actions)
	}
	nsSelector, _ := nested(bindingSpec, "matchResources", "namespaceSelector", "matchLabels").(map[string]any)
	if nsSelector["kubernetes.io/metadata.name"] != "test-ns" {
		t.Fatalf("binding namespace selector = %#v, want the release namespace", nsSelector)
	}
}

func TestRenderedRaftSecretAdmissionGuardOptOut(t *testing.T) {
	docs := render(t, "--set", "supervisor.config.raft.secretCreateGuard.enabled=false")
	for _, doc := range docs {
		switch doc["kind"] {
		case "ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding":
			t.Fatal("the admission guard must not render when explicitly disabled")
		}
	}
}

func TestRenderedRaftSecretAdmissionGuardRequiresAPI(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm not installed; skipping chart render assertions")
	}
	// Without the capability declaration the guard must fail closed rather
	// than deploy unprotected.
	out, err := exec.Command(helm, "template", "test-release", chartPath(t), "--namespace", "test-ns").CombinedOutput()
	if err == nil {
		t.Fatal("render must fail when the admission API capability is undeclared")
	}
	if !strings.Contains(string(out), "ValidatingAdmissionPolicy") {
		t.Fatalf("render error = %s, want the admission capability explanation", string(out))
	}
}

func TestRenderedRaftReapAfter(t *testing.T) {
	t.Run("default derives from the grace period", func(t *testing.T) {
		cfg := renderedRaftConfig(t, render(t))
		if got := nested(cfg, "raft", "autopilot", "desired_peer_reap_after"); got != "0s" {
			t.Fatalf("desired_peer_reap_after = %#v, want 0s (derive 2x grace)", got)
		}
		// The whole autopilot block (previously unrendered) must reach the app.
		if got := nested(cfg, "raft", "autopilot", "cleanup_dead_servers"); got != true {
			t.Fatalf("autopilot.cleanup_dead_servers = %#v, want true", got)
		}
		if got := nested(cfg, "raft", "join", "retry_interval"); got != "2s" {
			t.Fatalf("join.retry_interval = %#v, want 2s", got)
		}
	})

	t.Run("explicit value passes through", func(t *testing.T) {
		cfg := renderedRaftConfig(t, render(t, "--set", "supervisor.config.raft.autopilot.desiredPeerReapAfter=300s"))
		if got := nested(cfg, "raft", "autopilot", "desired_peer_reap_after"); got != "300s" {
			t.Fatalf("desired_peer_reap_after = %#v, want 300s", got)
		}
	})

	t.Run("below 2x grace fails the render", func(t *testing.T) {
		out := renderErr(t, "--set", "supervisor.config.raft.autopilot.desiredPeerReapAfter=30s")
		if !strings.Contains(out, "must be at least 2x") {
			t.Fatalf("render error = %s, want the 2x-grace message", out)
		}
	})
}

func TestRenderedRaftTLSMandatory(t *testing.T) {
	out := renderErr(t, "--set", "supervisor.config.raft.tls.enabled=false")
	if !strings.Contains(out, "raft.tls.enabled must be true") {
		t.Fatalf("render error = %s, want the TLS-mandatory message", out)
	}
}

func TestRenderedRaftGraceFloor(t *testing.T) {
	out := renderErr(t, "--set", "supervisor.config.raft.terminationGracePeriodSeconds=10")
	if !strings.Contains(out, "must be >= 15") {
		t.Fatalf("render error = %s, want the grace-floor message", out)
	}
}

// renderedRaftConfig decodes raft.* from the rendered supervisor ConfigMap.
func renderedRaftConfig(t *testing.T, docs []map[string]any) map[string]any {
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

func TestRenderedRaftSecretAdmissionBreakGlass(t *testing.T) {
	docs := render(t,
		"--set-json", `supervisor.config.raft.secretCreateGuard.deleteBreakGlassUsers=["system:admin","kubernetes-admin"]`)
	policy := findDoc(docs, "ValidatingAdmissionPolicy", "test-release-dagger-kubernetes-test-ns-raft-secret-create")
	if policy == nil {
		t.Fatal("ValidatingAdmissionPolicy not rendered")
	}
	spec, _ := policy["spec"].(map[string]any)
	validations, _ := spec["validations"].([]any)
	if len(validations) != 3 {
		t.Fatalf("validations = %d, want 3", len(validations))
	}
	deleteGuard, _ := validations[2].(map[string]any)
	expr, _ := deleteGuard["expression"].(string)
	for _, want := range []string{`"system:admin"`, `"kubernetes-admin"`} {
		if !strings.Contains(expr, want) {
			t.Fatalf("DELETE validation %q missing %s", expr, want)
		}
	}
}

func TestRenderedTopologySpread(t *testing.T) {
	t.Run("default spreads hint across hostnames", func(t *testing.T) {
		docs := render(t)
		podSpec := supervisorPodSpec(t, docs)
		constraints, _ := podSpec["topologySpreadConstraints"].([]any)
		if len(constraints) != 1 {
			t.Fatalf("topologySpreadConstraints = %#v, want exactly one", constraints)
		}
		constraint, _ := constraints[0].(map[string]any)
		if got := constraint["whenUnsatisfiable"]; got != "ScheduleAnyway" {
			t.Fatalf("whenUnsatisfiable = %#v, want ScheduleAnyway (single-node clusters must still schedule)", got)
		}
		if got := constraint["topologyKey"]; got != "kubernetes.io/hostname" {
			t.Fatalf("topologyKey = %#v, want kubernetes.io/hostname", got)
		}
		if got, _ := constraint["maxSkew"].(float64); got != 1 {
			t.Fatalf("maxSkew = %#v, want 1", constraint["maxSkew"])
		}
		selector, _ := nested(constraint, "labelSelector", "matchLabels").(map[string]any)
		if selector["app.kubernetes.io/component"] != "supervisor" {
			t.Fatalf("labelSelector = %#v, want the supervisor selector labels", selector)
		}
		if _, ok := constraint["minDomains"]; ok {
			t.Fatal("minDomains must not be rendered: it would make a single-node cluster unschedulable")
		}
	})

	t.Run("disabled omits the constraint", func(t *testing.T) {
		docs := render(t, "--set", "supervisor.topologySpread.enabled=false")
		if constraints, ok := supervisorPodSpec(t, docs)["topologySpreadConstraints"]; ok {
			t.Fatalf("topologySpreadConstraints = %#v, want none when disabled", constraints)
		}
	})

	t.Run("strict opt-in renders DoNotSchedule", func(t *testing.T) {
		docs := render(t, "--set", "supervisor.topologySpread.whenUnsatisfiable=DoNotSchedule")
		constraints, _ := supervisorPodSpec(t, docs)["topologySpreadConstraints"].([]any)
		if len(constraints) != 1 {
			t.Fatalf("topologySpreadConstraints = %#v, want one", constraints)
		}
		constraint, _ := constraints[0].(map[string]any)
		if got := constraint["whenUnsatisfiable"]; got != "DoNotSchedule" {
			t.Fatalf("whenUnsatisfiable = %#v, want DoNotSchedule", got)
		}
	})

	t.Run("invalid whenUnsatisfiable fails the render", func(t *testing.T) {
		out := renderErr(t, "--set", "supervisor.topologySpread.whenUnsatisfiable=Sometimes")
		if !strings.Contains(out, "whenUnsatisfiable must be ScheduleAnyway or DoNotSchedule") {
			t.Fatalf("render error = %s, want the whenUnsatisfiable message", out)
		}
	})
}

func TestRenderedQuorumGuard(t *testing.T) {
	t.Run("replicas 2 fails the render", func(t *testing.T) {
		out := renderErr(t, "--set", "supervisor.replicaCount=2")
		if !strings.Contains(out, "must be an odd number >= 3") {
			t.Fatalf("render error = %s, want the quorum-guard message", out)
		}
	})

	t.Run("replicas 4 fails the render", func(t *testing.T) {
		out := renderErr(t, "--set", "supervisor.replicaCount=4")
		if !strings.Contains(out, "must be an odd number >= 3") {
			t.Fatalf("render error = %s, want the quorum-guard message", out)
		}
	})

	t.Run("explicit unsafe opt-in renders with a warning", func(t *testing.T) {
		docs := render(t, "--set", "supervisor.replicaCount=2", "--set", "supervisor.config.raft.allowUnsafeVoterCount=true")
		if findSupervisorStatefulSet(t, docs) == nil {
			t.Fatal("the StatefulSet must still render with the unsafe opt-in")
		}
		cfg := renderedRaftConfig(t, docs)
		if got := nested(cfg, "raft", "allow_unsafe_replicas"); got != true {
			t.Fatalf("allow_unsafe_replicas = %#v, want true (the loader mirrors the chart opt-in)", got)
		}
	})
}

func TestRenderedPodDisruptionBudget(t *testing.T) {
	t.Run("default renders the quorum", func(t *testing.T) {
		docs := render(t)
		pdb := findDoc(docs, "PodDisruptionBudget", "test-release-dagger-kubernetes")
		if pdb == nil {
			t.Fatal("PodDisruptionBudget not rendered")
		}
		spec, _ := pdb["spec"].(map[string]any)
		if got, _ := spec["minAvailable"].(float64); got != 2 {
			t.Fatalf("minAvailable = %#v, want 2 (quorum of 3)", spec["minAvailable"])
		}
		if _, ok := spec["maxUnavailable"]; ok {
			t.Fatalf("maxUnavailable = %#v, want unset when the quorum default is used", spec["maxUnavailable"])
		}
	})

	t.Run("quorum-loss maxUnavailable fails the render", func(t *testing.T) {
		out := renderErr(t, "--set", "podDisruptionBudget.maxUnavailable=2")
		if !strings.Contains(out, "permits quorum loss") {
			t.Fatalf("render error = %s, want the quorum-loss message", out)
		}
	})

	t.Run("safe maxUnavailable renders", func(t *testing.T) {
		docs := render(t, "--set", "podDisruptionBudget.maxUnavailable=1")
		spec, _ := findDoc(docs, "PodDisruptionBudget", "test-release-dagger-kubernetes")["spec"].(map[string]any)
		if got, _ := spec["maxUnavailable"].(float64); got != 1 {
			t.Fatalf("maxUnavailable = %#v, want 1", spec["maxUnavailable"])
		}
	})

	t.Run("quorum-loss minAvailable fails the render", func(t *testing.T) {
		out := renderErr(t, "--set", "podDisruptionBudget.minAvailable=1")
		if !strings.Contains(out, "permits quorum loss") {
			t.Fatalf("render error = %s, want the quorum-loss message", out)
		}
	})

	t.Run("explicit minAvailable wins", func(t *testing.T) {
		docs := render(t, "--set", "podDisruptionBudget.minAvailable=3")
		spec, _ := findDoc(docs, "PodDisruptionBudget", "test-release-dagger-kubernetes")["spec"].(map[string]any)
		if got, _ := spec["minAvailable"].(float64); got != 3 {
			t.Fatalf("minAvailable = %#v, want 3", spec["minAvailable"])
		}
	})

	t.Run("percent minAvailable is rejected", func(t *testing.T) {
		out := renderErr(t, "--set", "podDisruptionBudget.minAvailable=50%")
		if !strings.Contains(out, "must be an integer") {
			t.Fatalf("render error = %s, want the integer-required message", out)
		}
	})

	t.Run("percent maxUnavailable is rejected", func(t *testing.T) {
		out := renderErr(t, "--set", "podDisruptionBudget.maxUnavailable=50%")
		if !strings.Contains(out, "must be an integer") {
			t.Fatalf("render error = %s, want the integer-required message", out)
		}
	})
}

// supervisorPodSpec returns the supervisor StatefulSet pod spec.
func supervisorPodSpec(t *testing.T, docs []map[string]any) map[string]any {
	t.Helper()
	sts := findSupervisorStatefulSet(t, docs)
	spec, _ := sts["spec"].(map[string]any)
	template, _ := spec["template"].(map[string]any)
	podSpec, _ := template["spec"].(map[string]any)
	return podSpec
}

func TestRenderedRaftPerformanceMultiplierValidation(t *testing.T) {
	tests := []struct {
		name  string
		value string
	}{
		{name: "zero rejected", value: "0"},
		{name: "above ten rejected", value: "11"},
		{name: "negative rejected", value: "-1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out := renderErr(t, "--set", "supervisor.config.raft.performanceMultiplier="+tc.value)
			if !strings.Contains(out, "performanceMultiplier must be > 0 and <= 10") {
				t.Fatalf("render error = %s, want the multiplier-range message", out)
			}
		})
	}
}

func TestRenderedDurationParser(t *testing.T) {
	// terminationGracePeriodSeconds is pinned to 3000 so the 2x-grace floor is
	// 6000s: whether the parsed reap value passes or fails makes the parser's
	// result observable.
	tests := []struct {
		name      string
		reapAfter string
		grace     string
		wantErr   string
	}{
		{name: "1.5h parses to 5400 and fails the 2x-grace floor", reapAfter: "1.5h", grace: "3000", wantErr: "must be at least 2x"},
		{name: "unitless 90 is rejected", reapAfter: "90", grace: "3000", wantErr: "is not a valid Go duration"},
		{name: "negative value is rejected", reapAfter: "-300s", grace: "3000", wantErr: "must not be negative"},
		{name: "2d parses to 172800 and passes", reapAfter: "2d", grace: "3000"},
		{name: "100s with the default grace fails", reapAfter: "100s", wantErr: "must be at least 2x"},
		{name: "120s with the default grace passes", reapAfter: "120s"},
		{name: "0s derives from the grace", reapAfter: "0s"},
		{name: "1h30m parses to 5400 and fails", reapAfter: "1h30m", grace: "3000", wantErr: "must be at least 2x"},
		{name: "garbage is rejected", reapAfter: "abc", grace: "3000", wantErr: "is not a valid Go duration"},
		{name: "bare hour passes with a large grace", reapAfter: "7d", grace: "300"},
		// Regression: the old parser truncated float seconds with int, so
		// "999ms" became 0 and bypassed the 2x-grace check entirely. The
		// untruncated float (0.999s) is below the 120s floor and must fail.
		{name: "999ms is below the 2x-grace floor and fails (no int truncation bypass)", reapAfter: "999ms", wantErr: "must be at least 2x"},
		{name: "1500ms parses to 1.5s and fails the 2x-grace floor", reapAfter: "1500ms", grace: "3000", wantErr: "must be at least 2x"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"--set", "supervisor.config.raft.autopilot.desiredPeerReapAfter=" + tc.reapAfter}
			if tc.grace != "" {
				args = append(args, "--set", "supervisor.config.raft.terminationGracePeriodSeconds="+tc.grace)
			}
			if tc.wantErr == "" {
				render(t, args...)
				return
			}
			out := renderErr(t, args...)
			if !strings.Contains(out, tc.wantErr) {
				t.Fatalf("render error = %s, want %q", out, tc.wantErr)
			}
		})
	}
}

func TestRenderedLivezWatchdogKeys(t *testing.T) {
	cfg := renderedRaftConfig(t, render(t))
	if got := nested(cfg, "raft", "livez_watchdog_interval"); got != "10s" {
		t.Fatalf("livez_watchdog_interval = %#v, want 10s", got)
	}
	if got := nested(cfg, "raft", "livez_watchdog_threshold"); got != "5m" {
		t.Fatalf("livez_watchdog_threshold = %#v, want 5m", got)
	}
	if got := nested(cfg, "raft", "allow_unsafe_replicas"); got != false {
		t.Fatalf("allow_unsafe_replicas = %#v, want false", got)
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

// findLokiConfigMap picks the Loki ConfigMap generated by the loki subchart
// (generatedConfigObjectName resolves to "loki", data carries config.yaml).
func findLokiConfigMap(t *testing.T, docs []map[string]any) map[string]any {
	t.Helper()
	for _, doc := range docs {
		if doc["kind"] != "ConfigMap" {
			continue
		}
		meta, _ := doc["metadata"].(map[string]any)
		if meta["name"] != "loki" {
			continue
		}
		data, _ := doc["data"].(map[string]any)
		if _, ok := data["config.yaml"]; ok {
			return doc
		}
	}
	t.Fatal("loki ConfigMap not rendered")
	return nil
}

// TestRenderedLokiIngestSizeBounds pins the settings that keep a large log
// burst flowing collector -> Loki without drops. The large-batch incident: the
// collector assembled a 5 127 162-byte batch of 3 581 small log records
// (largest single record 65 586 B — stdout chunks, NOT one oversized record),
// Loki's default 4 MiB gRPC recv limit rejected it with
// "grpc: received message larger than max" for ~4.5 min of retries, and the
// collector dropped all 3 581 records. The bounds here form one ladder, each
// step sized against the largest record the engine emits (65 586 B, measured
// on the filtered AND baseline OTLP archives):
//
//   - collector batch cap 512 items  -> pushes <= ~32 MiB (512 x 65 586 B)
//   - Loki gRPC recv 64 MiB           -> every push (and any single record
//     under the supervisor's 64 MiB OTLP body cap) passes
//   - Loki tenant + per-stream burst 64 MiB -> the token buckets can bank
//     enough tokens for any push the gRPC limit admits (a push above the
//     burst bucket can NEVER pass: it 429-retries until the ~5 min retry
//     budget is exhausted and the whole batch is dropped — the same
//     permanent-loss class as the gRPC error, one threshold up)
//   - max_line_size 64 MiB -> the ladder has ONE ceiling: any record the
//     supervisor's 64 MiB OTLP body cap can relay is ingestible (the 256KB
//     default fails the whole push on one long line).
//
// The ladder was proven end-to-end against grafana/loki:3.6.11 and
// otel/opentelemetry-collector-contrib:0.108.0 (see ADR-074).
func TestRenderedLokiIngestSizeBounds(t *testing.T) {
	docs := render(t)

	cm := findLokiConfigMap(t, docs)
	data, _ := cm["data"].(map[string]any)
	raw, _ := data["config.yaml"].(string)
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("decode loki config.yaml: %v\n%s", err, raw)
	}

	// sigs.k8s.io/yaml decodes integers as float64; compare numerically.
	if got, ok := nested(cfg, "server", "grpc_server_max_recv_msg_size").(float64); !ok || got != 67108864 {
		t.Fatalf("loki server.grpc_server_max_recv_msg_size = %#v, want 67108864 (64 MiB)", nested(cfg, "server", "grpc_server_max_recv_msg_size"))
	}
	// The override must merge over the subchart defaults, not clobber them:
	// a lost http_listen_port would silently break the collector endpoint.
	if got, ok := nested(cfg, "server", "http_listen_port").(float64); !ok || got != 3100 {
		t.Fatalf("loki server.http_listen_port = %#v, want 3100 (subchart default must survive the merge)", nested(cfg, "server", "http_listen_port"))
	}
	if got, ok := nested(cfg, "limits_config", "ingestion_rate_mb").(float64); !ok || got != 16 {
		t.Fatalf("loki limits_config.ingestion_rate_mb = %#v, want 16", nested(cfg, "limits_config", "ingestion_rate_mb"))
	}
	if got, ok := nested(cfg, "limits_config", "ingestion_burst_size_mb").(float64); !ok || got != 64 {
		t.Fatalf("loki limits_config.ingestion_burst_size_mb = %#v, want 64", nested(cfg, "limits_config", "ingestion_burst_size_mb"))
	}
	if got, ok := nested(cfg, "limits_config", "max_line_size").(float64); !ok || got != 67108864 {
		t.Fatalf("loki limits_config.max_line_size = %#v, want 67108864", nested(cfg, "limits_config", "max_line_size"))
	}
	if got, ok := nested(cfg, "limits_config", "per_stream_rate_limit").(string); !ok || got != "16MB" {
		t.Fatalf("loki limits_config.per_stream_rate_limit = %#v, want 16MB", nested(cfg, "limits_config", "per_stream_rate_limit"))
	}
	if got, ok := nested(cfg, "limits_config", "per_stream_rate_limit_burst").(string); !ok || got != "64MB" {
		t.Fatalf("loki limits_config.per_stream_rate_limit_burst = %#v, want 64MB", nested(cfg, "limits_config", "per_stream_rate_limit_burst"))
	}

	// Collector side: the batch processor bounds batches in ITEMS only
	// (0.108 has no byte-based batching), so the cap is what keeps the loki
	// exporter's push inside the ladder above.
	relay := relayConfig(t, docs)
	if got, ok := nested(relay, "processors", "batch", "send_batch_size").(float64); !ok || got != 512 {
		t.Fatalf("relay batch send_batch_size = %#v, want 512", nested(relay, "processors", "batch", "send_batch_size"))
	}
	if got, ok := nested(relay, "processors", "batch", "send_batch_max_size").(float64); !ok || got != 512 {
		t.Fatalf("relay batch send_batch_max_size = %#v, want 512", nested(relay, "processors", "batch", "send_batch_max_size"))
	}
}

// findOtelCollectorConfigMap picks the parent-rendered collector ConfigMap
// (data carries relay.yaml, the file the deployment mounts).
func findOtelCollectorConfigMap(t *testing.T, docs []map[string]any) map[string]any {
	t.Helper()
	for _, doc := range docs {
		if doc["kind"] != "ConfigMap" {
			continue
		}
		meta, _ := doc["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		if !strings.HasSuffix(name, "-otel-collector-config") {
			continue
		}
		data, _ := doc["data"].(map[string]any)
		if _, ok := data["relay"]; ok {
			return doc
		}
	}
	t.Fatal("otel collector ConfigMap not rendered")
	return nil
}

// relayConfig decodes the rendered relay.yaml into a generic map.
func relayConfig(t *testing.T, docs []map[string]any) map[string]any {
	t.Helper()
	cm := findOtelCollectorConfigMap(t, docs)
	data, _ := cm["data"].(map[string]any)
	raw, _ := data["relay"].(string)
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("decode relay.yaml: %v\n%s", err, raw)
	}
	return cfg
}

// pipelineProcessors returns the processor list of a collector pipeline.
func pipelineProcessors(cfg map[string]any, pipeline string) []string {
	list, _ := nested(cfg, "service", "pipelines", pipeline, "processors").([]any)
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// TestRenderedCollectorFilteringDefaultsOff pins the shipping default: the
// filtering rules are OFF, so no drop processor is rendered at all, and
// memory_limiter runs first in every pipeline with explicit mib values.
func TestRenderedCollectorFilteringDefaultsOff(t *testing.T) {
	cfg := relayConfig(t, render(t))

	processors, _ := nested(cfg, "processors").(map[string]any)
	if _, ok := processors["transform/traces_filter"]; ok {
		t.Fatal("transform/traces_filter rendered although filtering.spanAttributeDenylist is empty (default OFF)")
	}
	if _, ok := processors["filter/empty_eof_logs"]; ok {
		t.Fatal("filter/empty_eof_logs rendered although filtering.dropEmptyEofLogs is false (default OFF)")
	}

	for _, pipeline := range []string{"traces", "logs", "metrics"} {
		got := pipelineProcessors(cfg, pipeline)
		if len(got) == 0 || got[0] != "memory_limiter" {
			t.Fatalf("%s processors = %v, want memory_limiter first", pipeline, got)
		}
		last := got[len(got)-1]
		if pipeline == "traces" && last != "batch" {
			t.Fatalf("traces processors = %v, want batch last", got)
		}
	}

	// The knobs must never leak into the collector's own configuration.
	if _, ok := cfg["filtering"]; ok {
		t.Fatal("chart-level filtering knobs leaked into relay.yaml")
	}

	// Explicit memory_limiter values, not percentages.
	cases := map[string]float64{
		"limit_mib":       400,
		"spike_limit_mib": 64,
	}
	for key, want := range cases {
		got := nested(cfg, "processors", "memory_limiter", key)
		gotF, ok := got.(float64)
		if !ok || gotF != want {
			t.Fatalf("memory_limiter.%s = %#v, want %v", key, got, want)
		}
	}
}

// TestRenderedCollectorFilteringEnabled pins the wiring when both flags are on:
// the drop processors exist, run before batch (so after memory_limiter), and the
// traces filter carries the error guard and never guards on ui.*/wcprof.op.kind.
func TestRenderedCollectorFilteringEnabled(t *testing.T) {
	cfg := relayConfig(t, render(t,
		"--set", "opentelemetry-collector.config.filtering.spanAttributeDenylist={dagger.io/cache.parts,dagger.io/cache.deps,dagger.io/cache.value.,wcprof.parent,wcprof.wait.,dagger.io/link}",
		"--set", "opentelemetry-collector.config.filtering.dropEmptyEofLogs=true",
	))

	traces := pipelineProcessors(cfg, "traces")
	wantTraces := []string{"memory_limiter", "transform/traces_filter", "batch"}
	if strings.Join(traces, ",") != strings.Join(wantTraces, ",") {
		t.Fatalf("traces processors = %v, want %v", traces, wantTraces)
	}
	logs := pipelineProcessors(cfg, "logs")
	wantLogs := []string{"memory_limiter", "transform/logs", "filter/empty_eof_logs", "batch"}
	if strings.Join(logs, ",") != strings.Join(wantLogs, ",") {
		t.Fatalf("logs processors = %v, want %v", logs, wantLogs)
	}

	statements, _ := nested(cfg, "processors", "transform/traces_filter", "trace_statements").([]any)
	if len(statements) != 1 {
		t.Fatalf("trace_statements = %v, want one statement group", statements)
	}
	group, _ := statements[0].(map[string]any)
	conditions, _ := group["conditions"].([]any)
	// The 0.108 transform processor ORs the conditions of a statement group
	// (verified live against otel/opentelemetry-collector-contrib 0.108.1: a
	// STATUS_CODE_ERROR span lost its denylisted attributes when the clauses
	// were three separate list entries). The guard MUST therefore be ONE
	// condition with the clauses ANDed inside it.
	if len(conditions) != 1 {
		t.Fatalf("conditions = %v, want exactly one ANDed guard condition", conditions)
	}
	cond, _ := conditions[0].(string)
	for _, want := range []string{
		"status.code != STATUS_CODE_ERROR and ",
		`attributes["dagger.io/exec.exitCode"] == nil`,
		`attributes["exit.code"] == nil`,
		// Every errored span of the witness trace carries an exception event
		// and NO span-level exit-code attribute, so the event check is what
		// actually protects them.
		"Len(events) == 0",
	} {
		if !strings.Contains(cond, want) {
			t.Fatalf("error guard %q missing from\n%s", want, cond)
		}
	}
	for _, forbidden := range []string{"dagger.io/ui.", "wcprof.op.kind"} {
		if strings.Contains(cond, forbidden) {
			t.Fatalf("error guard must not depend on %q (present on nearly every span):\n%s", forbidden, cond)
		}
	}

	// A prefix entry becomes an anchored delete_matching_keys with single
	// character classes ([.] for a dot, [(] for a paren): every regex
	// metacharacter of the entry is escaped so an operator-supplied entry can
	// only match its literal form.
	stmts, _ := group["statements"].([]any)
	body := ""
	for _, s := range stmts {
		if str, ok := s.(string); ok {
			body += str + "\n"
		}
	}
	for _, want := range []string{
		`delete_key(attributes, "dagger.io/cache.parts")`,
		`delete_matching_keys(attributes, "^dagger[.]io/cache[.]value[.]")`,
		`delete_key(attributes, "wcprof.parent")`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("statement %q missing from\n%s", want, body)
		}
	}

	// The empty+EOF log filter DROPS matching records (the 0.108 filter
	// processor semantics: a record is dropped when its condition matches), so
	// the condition must be the drop predicate itself — never its negation,
	// which would invert the rule and drop every useful log line while
	// keeping the zero-information ones (proven live with a debug exporter).
	logRecord, _ := nested(cfg, "processors", "filter/empty_eof_logs", "logs", "log_record").([]any)
	if len(logRecord) != 1 {
		t.Fatalf("filter conditions = %v, want one", logRecord)
	}
	logCond, _ := logRecord[0].(string)
	for _, want := range []string{"IsMatch(body", `attributes["stdio.eof"] == true`} {
		if !strings.Contains(logCond, want) {
			t.Fatalf("log filter condition %q missing from %q", want, logCond)
		}
	}
	if strings.HasPrefix(strings.TrimSpace(logCond), "not (") {
		t.Fatalf("log filter condition must be the DROP predicate, not its negation (0.108 filter drops on match): %q", logCond)
	}

	// A denylisted attribute set is allowed even on a span carrying dag.call: the
	// template never preserves an attribute just because dagger.io/dag.call is
	// present (only dag.call itself is protected).
	if strings.Contains(body, "dagger.io/dag.call") {
		t.Fatalf("dag.call must never be in the drop statements:\n%s", body)
	}
}

// TestRenderedCollectorRejectsProtectedKeys pins the fail-closed contract: the
// chart refuses to render when the denylist names an attribute the read path
// consumes (or a retained debug indicator). Whole prefixes dagger.io/cache.* and
// wcprof.* stay allowed — the remote cache reads them before the collector.
func TestRenderedCollectorRejectsProtectedKeys(t *testing.T) {
	protected := []string{
		"dagger.io/dag.call",
		"dagger.io/exec.env",
		"dagger.io/exec.secret.env",
		"process.environment_variable.FOO",
		"process.command_args",
		"wcprof.op.kind",
		"wcprof.exec.argv",
		"dagger.io/ui.internal",
		"dagger.io/module.name",
		"dagger.io/check.name",
		"dagger.io/telemetry.x",
		"dagger.io/cache.outcome",
		"dagger.io/cache.type",
		"dagger.io/cache.hit.route",
		"dagger.io/cache.hit.remote",
		"dagger.io/cache.retained",
		"dagger.io/cache.contract",
		"dagger.io/dag.digest",
	}
	for _, key := range protected {
		out := renderErr(t, "--set", "opentelemetry-collector.config.filtering.spanAttributeDenylist={"+key+"}")
		if !strings.Contains(out, "spanAttributeDenylist") {
			t.Fatalf("failure for %q does not name spanAttributeDenylist:\n%s", key, out)
		}
	}

	// The candidate denylist from the plan must render.
	render(t, "--set", "opentelemetry-collector.config.filtering.spanAttributeDenylist={dagger.io/cache.parts,dagger.io/cache.parts.sizes,dagger.io/cache.deps,dagger.io/cache.structural_inputs,dagger.io/cache.result.id,dagger.io/cache.pairing_digest,dagger.io/cache.self_digest,dagger.io/cache.output.content_digest,dagger.io/cache.hit.merged_at_unix_ns,dagger.io/cache.value.,dagger.io/cache.lookup.,dagger.io/cache.offer.,dagger.io/dag.content_preferred_digest,dagger.io/dag.inputs,dagger.io/dag.output,dagger.io/dag.pending,wcprof.parent,wcprof.wait.,dagger.io/link}")
}

// TestRenderedCollectorRetentionUnchanged documents that the three 48h
// retentions stay independent knobs of the chart defaults (720h generic
// defaults untouched) and are rendered when overridden.
func TestRenderedCollectorRetentionUnchanged(t *testing.T) {
	docs := render(t,
		"--set", "tempo.tempo.retention=48h",
		"--set", "loki.limits_config.retention_period=48h",
		"--set", "supervisor.config.history.gc.maxAge=48h",
	)
	cfg := relayConfig(t, docs)
	if len(cfg) == 0 {
		t.Fatal("relay config missing")
	}
	raw, _ := yaml.Marshal(cfg)
	for _, want := range []string{"loki", "otlphttp/tempo"} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("exporter %q missing from relay.yaml", want)
		}
	}
	// The chart defaults keep the generic 720h value for any component that
	// does not override it; only the wired values file changes retention.
	if strings.Contains(string(raw), "retention") {
		t.Fatal("collector relay config must not carry retention keys")
	}
}

// supervisorGomemlimit returns the supervisor container's GOMEMLIMIT value, or
// "" and false when the variable is not rendered.
func supervisorGomemlimit(t *testing.T, docs []map[string]any) (string, bool) {
	t.Helper()
	sts := findSupervisorStatefulSet(t, docs)
	containers, _ := nested(sts, "spec", "template", "spec", "containers").([]any)
	if len(containers) == 0 {
		t.Fatal("supervisor StatefulSet has no containers")
	}
	container, _ := containers[0].(map[string]any)
	env, _ := container["env"].([]any)
	for _, raw := range env {
		e, _ := raw.(map[string]any)
		if e["name"] == "GOMEMLIMIT" {
			v, _ := e["value"].(string)
			return v, true
		}
	}
	return "", false
}

// TestRenderedSupervisorGomemlimit pins the supervisor's GOMEMLIMIT wiring:
// the Go runtime's soft memory limit is the backstop that turns transient
// large-trace allocation spikes into GC pressure instead of OOMKills, so it
// must be set by default (just under the default 1Gi pod limit) and stay
// overridable/disablable through supervisor.gomemlimit. The unit MUST be one Go
// accepts: the runtime rejects "900Mi"/"3Gi" at startup with `fatal error:
// malformed GOMEMLIMIT` (the rev-207 CrashLoopBackOff), so the default is
// "900MiB" and the override example "3GiB".
func TestRenderedSupervisorGomemlimit(t *testing.T) {
	docs := render(t)
	got, ok := supervisorGomemlimit(t, docs)
	if !ok || got != "900MiB" {
		t.Fatalf("GOMEMLIMIT = %q (rendered=%v), want the 900MiB default", got, ok)
	}

	// Explicit override wins, in the GiB unit Go accepts.
	docs = render(t, "--set", "supervisor.gomemlimit=3GiB")
	if got, _ := supervisorGomemlimit(t, docs); got != "3GiB" {
		t.Fatalf("GOMEMLIMIT = %q, want 3GiB override", got)
	}

	// Plain bytes are a Go-accepted form too (no suffix, no decimal point).
	docs = render(t, "--set", "supervisor.gomemlimit=1073741824")
	if got, _ := supervisorGomemlimit(t, docs); got != "1073741824" {
		t.Fatalf("GOMEMLIMIT = %q, want the plain-byte override", got)
	}

	// Empty value removes the env entirely (Go runtime default: no soft limit).
	docs = render(t, "--set", "supervisor.gomemlimit=")
	if _, ok := supervisorGomemlimit(t, docs); ok {
		t.Fatal("GOMEMLIMIT must not be rendered when supervisor.gomemlimit is empty")
	}
}

// TestRenderedSupervisorGomemlimitRejectsInvalidUnit proves the chart fails the
// render (fail-closed) on every unit the Go runtime refuses, so an invalid unit
// can never reach a pod and CrashLoopBackOff again. The accepted/rejected split
// mirrors the runtime: an integer with a B/KiB/MiB/GiB/TiB suffix, or plain
// bytes; IEC/SI shortcuts ("900Mi", "3Gi") and fractions ("1.5GiB") are fatal.
func TestRenderedSupervisorGomemlimitRejectsInvalidUnit(t *testing.T) {
	for _, value := range []string{"900Mi", "3Gi", "1000M", "1.5GiB", "900 MiB", "900mb", "-1GiB", "OFF", "Off", "0off", "offB", "1PiB", "1KB"} {
		t.Run(value, func(t *testing.T) {
			out := renderErr(t, "--set", "supervisor.gomemlimit="+value)
			if !strings.Contains(out, "supervisor.gomemlimit") || !strings.Contains(out, "Go runtime accepts") {
				t.Fatalf("render error = %s, want the GOMEMLIMIT unit explanation", out)
			}
		})
	}

	// The accepted set matches the Go runtime exactly (verified against
	// go1.27): integers with an optional leading '+', the five IEC suffixes or
	// plain bytes, and the lowercase keyword "off" (disable).
	// Note: "+1073741824" is intentionally absent here — helm --set parses it
	// as an int and re-renders it without the '+'; the string form "+900MiB"
	// covers the leading-plus grammar.
	for _, value := range []string{"900MiB", "3GiB", "1KiB", "512B", "1073741824", "off", "+900MiB", "0900MiB"} {
		t.Run("accepts/"+value, func(t *testing.T) {
			docs := render(t, "--set", "supervisor.gomemlimit="+value)
			if got, ok := supervisorGomemlimit(t, docs); !ok || got != value {
				t.Fatalf("GOMEMLIMIT = %q (rendered=%v), want %q", got, ok, value)
			}
		})
	}
}
