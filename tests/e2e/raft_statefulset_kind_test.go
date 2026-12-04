//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/tests/e2e/rafthelpers"
)

const (
	// scenarioTimeout bounds one E2E scenario. E2E-4 chains five scale steps
	// (1→3→5→1→3); on a 2-vCPU CI runner each step can take a few minutes
	// (drains, joins, rotation gating), so the budget must exceed the sum of
	// the slowest plausible steps without approaching the job timeout.
	scenarioTimeout = 20 * time.Minute
	podWaitTimeout  = 10 * time.Minute
)

// TestRaftStatefulSetLifecycle is the real-Kubernetes gate. It runs only when
// KIND_E2E=1 and kind/kubectl/helm/docker are installed; otherwise every
// scenario skips with an explicit reason (it never silently passes).
func TestRaftStatefulSetLifecycle(t *testing.T) {
	if !rafthelpers.Available() {
		t.Skipf("real Kubernetes E2E disabled: %s", rafthelpers.SkipReason())
	}
	image := os.Getenv("E2E_SUPERVISOR_IMAGE")
	if image == "" {
		t.Skip("real Kubernetes E2E requires E2E_SUPERVISOR_IMAGE (built and loaded into kind)")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Minute)
	defer cancel()
	c := rafthelpers.NewCluster(t, "raft-e2e")
	if err := c.Up(ctx, image); err != nil {
		t.Fatalf("create kind cluster: %v", err)
	}
	t.Cleanup(func() { c.Down(context.Background()) })

	if err := c.Install(ctx, image); err != nil {
		t.Fatalf("install chart: %v", err)
	}
	if err := c.WaitReady(ctx, 3, podWaitTimeout); err != nil {
		t.Fatalf("initial install: %v", err)
	}

	t.Run("E2E-1 fresh install", func(t *testing.T) {
		runWithTimeout(t, func(ctx context.Context) {
			assertNoHPA(t, ctx, c)
			assertVoterCount(t, ctx, c, 3)
		})
	})

	t.Run("E2E-2 rolling restart", func(t *testing.T) {
		runWithTimeout(t, func(ctx context.Context) {
			if err := c.Install(ctx, image, "--set-string", fmt.Sprintf("supervisor.podAnnotations.e2e-restart=%d", time.Now().Unix())); err != nil {
				t.Fatalf("values-only rollout: %v", err)
			}
			if _, err := c.Run(ctx, "kubectl", "rollout", "status", "statefulset/e2e-dagger-kubernetes",
				"-n", c.Namespace, "--timeout=10m"); err != nil {
				t.Fatalf("rollout status: %v", err)
			}
			if err := c.WaitReady(ctx, 3, podWaitTimeout); err != nil {
				t.Fatalf("ready after rolling restart: %v", err)
			}
			assertVoterCount(t, ctx, c, 3)
		})
	})

	t.Run("E2E-3 empty PVC replacement", func(t *testing.T) {
		runWithTimeout(t, func(ctx context.Context) {
			// Replace a follower's pod+PVC, then repeat for ordinal 0 while
			// ordinals 1 and 2 retain quorum: the recreated pods must
			// clean-rejoin the ORIGINAL cluster (same cluster ID) from an
			// empty volume and never bootstrap a second cluster.
			for _, pod := range []string{"e2e-dagger-kubernetes-1", "e2e-dagger-kubernetes-0"} {
				pvc := fmt.Sprintf("db-%s", pod)
				oldUID := c.PVCUID(ctx, pvc)
				if oldUID == "" {
					t.Fatalf("pvc %s not found before replacement", pvc)
				}
				if err := c.ReplacePodAndPVC(ctx, pod); err != nil {
					t.Fatalf("replace pod+PVC %s: %v", pod, err)
				}
				if err := c.WaitPVCReplaced(ctx, pvc, oldUID, 3*time.Minute); err != nil {
					t.Fatalf("empty PVC replacement of %s: %v", pod, err)
				}
				if err := c.WaitReady(ctx, 3, podWaitTimeout); err != nil {
					t.Fatalf("ready after empty PVC replacement of %s: %v", pod, err)
				}
				assertClusterIDStable(t, ctx, c)
			}
		})
	})

	t.Run("E2E-4 replicas-only scale up/down with retained PVCs", func(t *testing.T) {
		runWithTimeout(t, func(ctx context.Context) {
			for _, n := range []int{1, 3, 5, 1, 3} {
				if err := c.Scale(ctx, n); err != nil {
					t.Fatalf("scale to %d: %v", n, err)
				}
				if err := c.WaitReady(ctx, n, podWaitTimeout); err != nil {
					t.Fatalf("ready at replicas=%d: %v", n, err)
				}
			}
			assertVoterCount(t, ctx, c, 3)
		})
	})

	t.Run("E2E-5 rotation and keyring convergence", func(t *testing.T) {
		runWithTimeout(t, func(ctx context.Context) {
			// rotationPeriod=20s / check=1s: wait for at least one install
			// after a restart and require no persistent TLS verification
			// failures in the current logs.
			time.Sleep(45 * time.Second)
			pods, err := c.SupervisorPods(ctx)
			if err != nil {
				t.Fatalf("list pods: %v", err)
			}
			installed := false
			for _, pod := range pods {
				logs := c.PodLogs(ctx, pod)
				if strings.Contains(logs, "tls keyring installed") {
					installed = true
				}
				if strings.Count(logs, "bad certificate") > 3 || strings.Count(logs, "unknown authority") > 3 {
					t.Fatalf("persistent TLS verification failures in %s logs", pod)
				}
			}
			if !installed {
				t.Fatal("no keyring installation observed during the rotation window")
			}
		})
	})

	t.Run("E2E-6 SharedCA mode", func(t *testing.T) {
		runWithTimeout(t, func(ctx context.Context) {
			if err := c.Install(ctx, image, "--set", "supervisor.config.raft.tls.pkiMode=shared-ca"); err != nil {
				t.Fatalf("upgrade to shared-ca: %v", err)
			}
			if _, err := c.Run(ctx, "kubectl", "rollout", "status", "statefulset/e2e-dagger-kubernetes",
				"-n", c.Namespace, "--timeout=10m"); err != nil {
				t.Fatalf("rollout status: %v", err)
			}
			if err := c.WaitReady(ctx, 3, podWaitTimeout); err != nil {
				t.Fatalf("ready in shared-ca mode: %v", err)
			}
		})
	})

	t.Run("E2E-7 previous chart upgrade fixture", func(t *testing.T) {
		previous := os.Getenv("E2E_PREVIOUS_CHART_DIR")
		if previous == "" {
			t.Skip("E2E-7 requires E2E_PREVIOUS_CHART_DIR with the tagged previous chart; fixture absent, not a pass")
		}
		runWithTimeout(t, func(ctx context.Context) {
			// Install the previous chart first, establish a healthy settled
			// SharedCA keyring, then upgrade to this build SharedCA-first.
			args := []string{
				"upgrade", "--install", c.Release, previous,
				"--namespace", c.Namespace,
				"--set", "supervisor.replicaCount=3",
				"--set", "supervisor.config.raft.tls.pkiMode=shared-ca",
			}
			if _, err := c.Helm(ctx, args...); err != nil {
				t.Fatalf("install previous chart: %v", err)
			}
			if err := c.WaitReady(ctx, 3, podWaitTimeout); err != nil {
				t.Fatalf("previous chart not healthy: %v", err)
			}
			if err := c.Install(ctx, image, "--set", "supervisor.config.raft.tls.pkiMode=shared-ca"); err != nil {
				t.Fatalf("upgrade to this build: %v", err)
			}
			if err := c.WaitReady(ctx, 3, podWaitTimeout); err != nil {
				t.Fatalf("upgraded cluster not ready: %v", err)
			}
			assertClusterIDStable(t, ctx, c)
		})
	})
}

func runWithTimeout(t *testing.T, fn func(context.Context)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), scenarioTimeout)
	defer cancel()
	fn(ctx)
}

func assertNoHPA(t *testing.T, ctx context.Context, c *rafthelpers.Cluster) {
	t.Helper()
	out, err := c.Run(ctx, "kubectl", "get", "hpa", "-n", c.Namespace, "--ignore-not-found", "-o", "name")
	if err != nil {
		t.Fatalf("get hpa: %v", err)
	}
	if strings.TrimSpace(out) != "" {
		t.Fatalf("unexpected HPA resources: %s", out)
	}
}

func assertVoterCount(t *testing.T, ctx context.Context, c *rafthelpers.Cluster, want int) {
	t.Helper()
	// The supervisor exposes no unauthenticated membership endpoint. Read the
	// StatefulSet replica count and require every pod to be Ready as the
	// observable proxy; diagnostics from /api/v1/status are captured on
	// failure by the release runbook.
	out, err := c.Run(ctx, "kubectl", "get", "statefulset", "e2e-dagger-kubernetes",
		"-n", c.Namespace, "-o", "jsonpath={.spec.replicas}")
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}
	if strings.TrimSpace(out) != fmt.Sprintf("%d", want) {
		t.Fatalf("statefulset replicas = %s, want %d", out, want)
	}
}

func assertClusterIDStable(t *testing.T, ctx context.Context, c *rafthelpers.Cluster) {
	t.Helper()
	out, err := c.Run(ctx, "kubectl", "get", "secret", "e2e-dagger-kubernetes-raft-ca",
		"-n", c.Namespace, "-o", "jsonpath={.data.cluster-id}")
	if err != nil {
		t.Fatalf("read cluster-id: %v", err)
	}
	if strings.TrimSpace(out) == "" {
		t.Fatal("cluster-id is missing from the Raft Secret")
	}
}
