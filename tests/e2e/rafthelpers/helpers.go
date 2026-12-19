//go:build e2e

// Package rafthelpers contains the shared harness for the real-Kubernetes
// Raft StatefulSet lifecycle matrix. It is compiled only with the `e2e` build
// tag so the normal unit suite never depends on kind, kubectl, Helm, or Docker.
package rafthelpers

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

// Available reports whether the E2E environment is enabled and all required
// tools are present. Scenarios must t.Skip (never silently pass) otherwise.
func Available() bool {
	if os.Getenv("KIND_E2E") != "1" {
		return false
	}
	for _, tool := range []string{"kind", "kubectl", "helm", "docker"} {
		if _, err := exec.LookPath(tool); err != nil {
			return false
		}
	}
	return true
}

// SkipReason returns a human-readable reason when Available is false.
func SkipReason() string {
	if os.Getenv("KIND_E2E") != "1" {
		return "KIND_E2E is not set to 1"
	}
	for _, tool := range []string{"kind", "kubectl", "helm", "docker"} {
		if _, err := exec.LookPath(tool); err != nil {
			return fmt.Sprintf("%s is not installed", tool)
		}
	}
	return ""
}

// Cluster is one disposable kind cluster.
type Cluster struct {
	Name       string
	Kubeconfig string
	ChartDir   string
	Release    string
	Namespace  string
}

// NewCluster returns a harness for a uniquely named kind cluster.
func NewCluster(t *testing.T, name string) *Cluster {
	t.Helper()
	dir := t.TempDir()
	return &Cluster{
		Name:       name,
		Kubeconfig: filepath.Join(dir, "kubeconfig"),
		ChartDir:   "../../deploy/helm/dagger-kubernetes",
		Release:    "e2e",
		Namespace:  "e2e",
	}
}

// Run executes a command with the cluster kubeconfig and returns stdout.
func (c *Cluster) Run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // the E2E harness intentionally runs cluster CLIs with test-supplied arguments
	cmd.Env = append(os.Environ(), fmt.Sprintf("KUBECONFIG=%s", c.Kubeconfig))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, stderr.String())
	}
	return string(out), nil
}

// Up creates the kind cluster and installs the chart.
func (c *Cluster) Up(ctx context.Context, image string) error {
	if _, err := c.Run(ctx, "kind", "create", "cluster", "--name", c.Name, "--kubeconfig", c.Kubeconfig, "--wait", "120s"); err != nil {
		return err
	}
	if image != "" {
		if _, err := c.Run(ctx, "kind", "load", "docker-image", "--name", c.Name, image); err != nil {
			return err
		}
	}
	if err := c.prepareChartDependencies(ctx); err != nil {
		return err
	}
	_, err := c.Run(ctx, "kubectl", "create", "namespace", c.Namespace)
	return err
}

// prepareChartDependencies makes the chart installable on a fresh checkout.
// The repository does not vendor the subchart tarballs
// (deploy/helm/**/charts/*.tgz is gitignored) and a clean machine has no
// chart repositories registered, so the declared dependencies are fetched
// after registering the repositories named in Chart.yaml itself (no
// duplicated URL list to keep in sync).
func (c *Cluster) prepareChartDependencies(ctx context.Context) error {
	repos, err := chartDependencyRepos(c.ChartDir)
	if err != nil {
		return err
	}
	for _, repo := range repos {
		if _, err := c.Run(ctx, "helm", "repo", "add", repo.name, repo.url, "--force-update"); err != nil {
			return fmt.Errorf("helm repo add %s (%s): %w", repo.name, repo.url, err)
		}
	}
	if _, err := c.Run(ctx, "helm", "dependency", "build", c.ChartDir); err != nil {
		return fmt.Errorf("helm dependency build %s: %w", c.ChartDir, err)
	}
	return nil
}

// chartRepository is one declared chart repository.
type chartRepository struct {
	name string
	url  string
}

// chartMeta is the Chart.yaml subset listing dependencies.
type chartMeta struct {
	Dependencies []struct {
		Name       string `yaml:"name"`
		Repository string `yaml:"repository"`
	} `yaml:"dependencies"`
}

// chartDependencyRepos reads Chart.yaml and returns the dependency
// repositories, deduplicated by URL (several dependencies often share one
// repository).
func chartDependencyRepos(chartDir string) ([]chartRepository, error) {
	raw, err := os.ReadFile(filepath.Join(chartDir, "Chart.yaml")) //nolint:gosec // chartDir is the repository chart path supplied by the test harness
	if err != nil {
		return nil, fmt.Errorf("read Chart.yaml: %w", err)
	}
	var meta chartMeta
	if err := yaml.Unmarshal(raw, &meta); err != nil {
		return nil, fmt.Errorf("decode Chart.yaml: %w", err)
	}
	seen := map[string]bool{}
	var repos []chartRepository
	for _, dep := range meta.Dependencies {
		if dep.Repository == "" || seen[dep.Repository] {
			continue
		}
		seen[dep.Repository] = true
		repos = append(repos, chartRepository{name: dep.Name, url: dep.Repository})
	}
	return repos, nil
}

// Down deletes the kind cluster.
func (c *Cluster) Down(ctx context.Context) {
	_, _ = c.Run(ctx, "kind", "delete", "cluster", "--name", c.Name)
}

// Helm runs helm against the cluster.
func (c *Cluster) Helm(ctx context.Context, args ...string) (string, error) {
	base := []string{"--kubeconfig", c.Kubeconfig}
	return c.Run(ctx, "helm", append(args, base...)...)
}

// dnsArgs returns the supervisor.dns overrides for this cluster. The chart
// default nameserver is the k3s kube-dns ClusterIP (10.43.0.10); other
// clusters (kind/kubeadm) must pass their own CoreDNS ClusterIP, otherwise
// peer FQDN resolution fails and Raft peers can never join.
func (c *Cluster) dnsArgs(ctx context.Context) []string {
	out, err := c.Run(ctx, "kubectl", "-n", "kube-system", "get", "service", "kube-dns",
		"-o", "jsonpath={.spec.clusterIP}")
	if err != nil || strings.TrimSpace(out) == "" {
		// Unknown cluster: fall back to the node resolver rather than a
		// wrong nameserver.
		return []string{"--set", "supervisor.dns.enabled=false"}
	}
	return []string{"--set", fmt.Sprintf("supervisor.dns.nameserver=%s", strings.TrimSpace(out))}
}

// Install renders and installs the chart with the supplied extra --set args.
func (c *Cluster) Install(ctx context.Context, image string, extra ...string) error {
	args := []string{
		"upgrade", "--install", c.Release, c.ChartDir,
		"--namespace", c.Namespace,
		"--create-namespace",
		"--set", "supervisor.replicaCount=3",
		"--set", "supervisor.persistence.enabled=true",
		"--set", "supervisor.config.raft.tls.rotationPeriod=20s",
		"--set", "supervisor.config.raft.tls.rotationCheckInterval=1s",
		// The CLI provisioning addon requires an S3 backend; with minio
		// disabled there is none, and the supervisor fail-fast config
		// validation would crash-loop the pods. It is unrelated to the Raft
		// lifecycle matrix.
		"--set", "supervisor.config.cli.enabled=false",
		"--set", "minio.enabled=false",
		"--set", "opentelemetry-collector.enabled=false",
		"--set", "tempo.enabled=false",
		"--set", "loki.enabled=false",
		"--set", "victoria.enabled=false",
		"--set", "grafana.enabled=false",
	}
	args = append(args, c.dnsArgs(ctx)...)
	if image != "" {
		parts := strings.SplitN(image, ":", 2)
		args = append(args, "--set", fmt.Sprintf("supervisor.image.repository=%s", parts[0]))
		if len(parts) == 2 {
			args = append(args, "--set", fmt.Sprintf("supervisor.image.tag=%s", parts[1]))
		}
	}
	args = append(args, extra...)
	_, err := c.Helm(ctx, args...)
	return err
}

// WaitReady waits until exactly n supervisor pods are Ready.
func (c *Cluster) WaitReady(ctx context.Context, n int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		out, err := c.Run(ctx, "kubectl", "get", "pods", "-n", c.Namespace,
			"-l", "app.kubernetes.io/component=supervisor",
			"-o", "jsonpath={range .items[*]}{.status.conditions[?(@.type==\"Ready\")].status}{'\\n'}{end}")
		if err == nil {
			ready := 0
			for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
				if line == "True" {
					ready++
				}
			}
			if ready == n {
				return nil
			}
		}
		time.Sleep(2 * time.Second)
	}
	return fmt.Errorf("timed out waiting for %d ready supervisor pods", n)
}

// Scale sets the live StatefulSet replica count (never a Helm values change).
func (c *Cluster) Scale(ctx context.Context, n int) error {
	_, err := c.Run(ctx, "kubectl", "scale", "statefulset", fmt.Sprintf("%s-dagger-kubernetes", c.Release),
		"-n", c.Namespace, fmt.Sprintf("--replicas=%d", n))
	return err
}

// PVCUID returns the current UID of a PVC, or "" when it does not exist.
func (c *Cluster) PVCUID(ctx context.Context, name string) string {
	out, err := c.Run(ctx, "kubectl", "get", "pvc", name, "-n", c.Namespace,
		"-o", "jsonpath={.metadata.uid}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// WaitPVCReplaced blocks until the PVC's UID differs from oldUID (deleted and
// recreated), proving the replacement pod started on a fresh empty volume
// rather than the terminating one. It fails loudly when the old PVC survives:
// the StatefulSet's replacement pod then mounted the old volume and the
// empty-PVC scenario silently did not happen.
func (c *Cluster) WaitPVCReplaced(ctx context.Context, name, oldUID string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if uid := c.PVCUID(ctx, name); uid != "" && uid != oldUID {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return fmt.Errorf("pvc %s was not replaced within %v; the empty-PVC scenario did not happen (old UID %q still mounted)", name, timeout, oldUID)
}

// ReplacePodAndPVC deletes a pod and its per-pod PVC non-blockingly so the
// pvc-protection finalizer clears while the old pod unmounts and the
// StatefulSet recreates the pod on a freshly created (empty) PVC. Blocking
// deletes deadlock here: the replacement pod re-mounts the terminating PVC
// and the deletion can never complete.
func (c *Cluster) ReplacePodAndPVC(ctx context.Context, pod string) error {
	pvc := fmt.Sprintf("db-%s", pod)
	if _, err := c.Run(ctx, "kubectl", "delete", "pod", pod, "-n", c.Namespace, "--wait=false"); err != nil {
		return fmt.Errorf("delete pod %s: %w", pod, err)
	}
	if _, err := c.Run(ctx, "kubectl", "delete", "pvc", pvc, "-n", c.Namespace, "--ignore-not-found", "--wait=false"); err != nil {
		return fmt.Errorf("delete pvc %s: %w", pvc, err)
	}
	return nil
}

// PodLogs returns current logs for one pod.
func (c *Cluster) PodLogs(ctx context.Context, pod string) string {
	out, _ := c.Run(ctx, "kubectl", "logs", "-n", c.Namespace, pod, "--tail=500")
	return out
}

// PodLogsSince returns only the logs emitted within the last `since`
// duration for one pod, used to separate persistent TLS verification
// failures from bounded phase-switch blips.
func (c *Cluster) PodLogsSince(ctx context.Context, pod string, since time.Duration) string {
	out, _ := c.Run(ctx, "kubectl", "logs", "-n", c.Namespace, pod,
		"--since", since.Round(time.Second).String(), "--tail=1000")
	return out
}

// SupervisorPods lists supervisor pod names.
func (c *Cluster) SupervisorPods(ctx context.Context) ([]string, error) {
	out, err := c.Run(ctx, "kubectl", "get", "pods", "-n", c.Namespace,
		"-l", "app.kubernetes.io/component=supervisor",
		"-o", "jsonpath={range .items[*]}{.metadata.name}{'\\n'}{end}")
	if err != nil {
		return nil, err
	}
	var pods []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line != "" {
			pods = append(pods, line)
		}
	}
	return pods, nil
}
