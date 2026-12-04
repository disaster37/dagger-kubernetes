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
	cmd := exec.CommandContext(ctx, name, args...)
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
	_, err := c.Run(ctx, "kubectl", "create", "namespace", c.Namespace)
	return err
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
		"--set", "minio.enabled=false",
		"--set", "opentelemetry-collector.enabled=false",
		"--set", "tempo.enabled=false",
		"--set", "loki.enabled=false",
		"--set", "victoria.enabled=false",
	}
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

// PodLogs returns current logs for one pod.
func (c *Cluster) PodLogs(ctx context.Context, pod string) string {
	out, _ := c.Run(ctx, "kubectl", "logs", "-n", c.Namespace, pod, "--tail=500")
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
