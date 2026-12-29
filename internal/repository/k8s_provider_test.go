package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

func defaultK8sProvider(extra ...func(*K8sProviderConfig)) (*K8sProvider, *fake.Clientset) {
	cfg := K8sProviderConfig{
		Namespace:           "dagger-kubernetes",
		ImageRegistry:       "registry.dagger.io/engine",
		StorageClass:        "fast-ssd",
		StorageSize:         "50Gi",
		CPURequest:          "500m",
		CPULimit:            "2000m",
		MemoryRequest:       "1Gi",
		MemoryLimit:         "8Gi",
		TerminationGraceSec: 120,
		Privileged:          true,
		PullPolicy:          corev1.PullIfNotPresent,
	}
	for _, fn := range extra {
		fn(&cfg)
	}
	cs := fake.NewSimpleClientset()
	return NewK8sProvider(cs, cfg), cs
}

const (
	testEngineVersion = "v0.20.0"
	testEngineImage   = "registry.dagger.io/engine:v0.20.0"
)

// ensureEngineSet runs EnsureStatefulSet for the standard test engine version
// and returns the resulting StatefulSet.
func ensureEngineSet(t *testing.T, p *K8sProvider, cs *fake.Clientset) *appsv1.StatefulSet {
	t.Helper()
	if err := p.EnsureStatefulSet(testEngineVersion, testEngineImage); err != nil {
		t.Fatalf("EnsureStatefulSet: %v", err)
	}
	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), domain.StsName(testEngineVersion), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}
	return sts
}

// engineConfigMap fetches the fleet-wide engine ConfigMap or fails the test.
func engineConfigMap(t *testing.T, cs *fake.Clientset) *corev1.ConfigMap {
	t.Helper()
	cm, err := cs.CoreV1().ConfigMaps("dagger-kubernetes").Get(context.Background(), engineConfigMapName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get configmap: %v", err)
	}
	return cm
}

// requireEnvNames asserts that the env var names appear in exactly the given
// order (and count).
func requireEnvNames(t *testing.T, envs []corev1.EnvVar, want []string) {
	t.Helper()
	if len(envs) != len(want) {
		names := make([]string, len(envs))
		for i, env := range envs {
			names[i] = env.Name
		}
		t.Fatalf("expected %d env vars, got %d: %v", len(want), len(envs), names)
	}
	for i, name := range want {
		if envs[i].Name != name {
			t.Errorf("env[%d] = %q, want %q", i, envs[i].Name, name)
		}
	}
}

// envByName returns the env var with the given name, or nil.
func envByName(envs []corev1.EnvVar, name string) *corev1.EnvVar {
	for i := range envs {
		if envs[i].Name == name {
			return &envs[i]
		}
	}
	return nil
}

// volumeByName returns the pod volume with the given name, or nil.
func volumeByName(sts *appsv1.StatefulSet, name string) *corev1.Volume {
	for i := range sts.Spec.Template.Spec.Volumes {
		if sts.Spec.Template.Spec.Volumes[i].Name == name {
			return &sts.Spec.Template.Spec.Volumes[i]
		}
	}
	return nil
}

// mountByName returns the container volume mount with the given name, or nil.
func mountByName(container *corev1.Container, name string) *corev1.VolumeMount {
	for i := range container.VolumeMounts {
		if container.VolumeMounts[i].Name == name {
			return &container.VolumeMounts[i]
		}
	}
	return nil
}

func TestK8sEnsureStatefulSet(t *testing.T) {
	p, cs := defaultK8sProvider()

	err := p.EnsureStatefulSet("v0.20.0", "registry.dagger.io/engine:v0.20.0")
	if err != nil {
		t.Fatalf("EnsureStatefulSet failed: %v", err)
	}

	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), "dagger-engine-v0-20-0", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset failed: %v", err)
	}

	if sts.Spec.ServiceName != "dagger-engine-v0-20-0" {
		t.Errorf("expected serviceName 'dagger-engine-v0-20-0', got %q", sts.Spec.ServiceName)
	}

	if sts.Spec.Template.Spec.TerminationGracePeriodSeconds == nil || *sts.Spec.Template.Spec.TerminationGracePeriodSeconds != 120 {
		t.Errorf("expected termination grace 120, got %v", sts.Spec.Template.Spec.TerminationGracePeriodSeconds)
	}

	if len(sts.Spec.Template.Spec.Containers) == 0 {
		t.Fatal("expected at least one container")
	}

	container := sts.Spec.Template.Spec.Containers[0]
	if container.Image != "registry.dagger.io/engine:v0.20.0" {
		t.Errorf("expected image 'registry.dagger.io/engine:v0.20.0', got %q", container.Image)
	}

	if container.SecurityContext == nil || !*container.SecurityContext.Privileged {
		t.Error("expected privileged security context")
	}

	cpuReq := container.Resources.Requests[corev1.ResourceCPU]
	if cpuReq.String() != "500m" {
		t.Errorf("expected CPU request 500m, got %s", cpuReq.String())
	}

	memLim := container.Resources.Limits[corev1.ResourceMemory]
	if memLim.String() != "8Gi" {
		t.Errorf("expected memory limit 8Gi, got %s", memLim.String())
	}

	found := false
	for _, arg := range container.Args {
		if strings.Contains(arg, "--addr=tcp://0.0.0.0:9999") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected --addr=tcp://0.0.0.0:9999 in args, got %v", container.Args)
	}

	if container.ReadinessProbe == nil || container.ReadinessProbe.TCPSocket.Port.String() != "9999" {
		t.Error("expected readiness probe on port 9999")
	}

	if len(sts.Spec.VolumeClaimTemplates) != 1 {
		t.Fatalf("expected 1 volume claim template, got %d", len(sts.Spec.VolumeClaimTemplates))
	}

	vct := sts.Spec.VolumeClaimTemplates[0]
	if vct.Name != "dagger-kubernetes" {
		t.Errorf("expected PVC name 'dagger-kubernetes', got %q", vct.Name)
	}
	if vct.Spec.StorageClassName == nil || *vct.Spec.StorageClassName != "fast-ssd" {
		t.Errorf("expected storage class 'fast-ssd', got %v", vct.Spec.StorageClassName)
	}

	storageReq := vct.Spec.Resources.Requests[corev1.ResourceStorage]
	if storageReq.String() != "50Gi" {
		t.Errorf("expected storage request 50Gi, got %s", storageReq.String())
	}

	if sts.Spec.PersistentVolumeClaimRetentionPolicy == nil {
		t.Fatal("expected PVC retention policy")
	}

	if sts.Labels[engineLabelApp] != engineLabelValue {
		t.Errorf("expected label app=dagger-engine, got %v", sts.Labels[engineLabelApp])
	}
	if sts.Labels[engineLabelVersion] != "v0.20.0" {
		t.Errorf("expected label version=v0.20.0, got %v", sts.Labels[engineLabelVersion])
	}
}

func TestK8sEnsureStatefulSetWithTolerations(t *testing.T) {
	p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.Tolerations = []corev1.Toleration{
			{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "dagger", Effect: corev1.TaintEffectNoSchedule},
		}
	})

	err := p.EnsureStatefulSet("v0.21.0", "registry.dagger.io/engine:v0.21.0")
	if err != nil {
		t.Fatalf("EnsureStatefulSet failed: %v", err)
	}

	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), "dagger-engine-v0-21-0", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}

	if len(sts.Spec.Template.Spec.Tolerations) != 1 {
		t.Fatalf("expected 1 toleration, got %d", len(sts.Spec.Template.Spec.Tolerations))
	}

	tol := sts.Spec.Template.Spec.Tolerations[0]
	if tol.Key != "dedicated" || tol.Effect != corev1.TaintEffectNoSchedule {
		t.Errorf("unexpected toleration: %+v", tol)
	}
}

func TestK8sEnsureStatefulSetPVCLabels(t *testing.T) {
	p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.PVCLabels = map[string]string{"backup": "weekly", "team": "platform"}
	})

	err := p.EnsureStatefulSet("v0.21.0", "registry.dagger.io/engine:v0.21.0")
	if err != nil {
		t.Fatalf("EnsureStatefulSet failed: %v", err)
	}

	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), "dagger-engine-v0-21-0", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}

	if len(sts.Spec.VolumeClaimTemplates) != 1 {
		t.Fatalf("expected 1 volume claim template, got %d", len(sts.Spec.VolumeClaimTemplates))
	}

	labels := sts.Spec.VolumeClaimTemplates[0].Labels
	if labels["backup"] != "weekly" {
		t.Errorf("expected PVC label backup=weekly, got %q", labels["backup"])
	}
	if labels["team"] != "platform" {
		t.Errorf("expected PVC label team=platform, got %q", labels["team"])
	}
	if labels[engineLabelApp] != engineLabelValue {
		t.Errorf("expected managed label app=dagger-engine, got %q", labels[engineLabelApp])
	}
	if labels[engineLabelVersion] != "v0.21.0" {
		t.Errorf("expected managed label version=v0.21.0, got %q", labels[engineLabelVersion])
	}
}

func TestK8sEnsureStatefulSetPVCManagedLabelsWin(t *testing.T) {
	p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.PVCLabels = map[string]string{engineLabelApp: "override", engineLabelVersion: "override"}
	})

	err := p.EnsureStatefulSet("v0.21.0", "registry.dagger.io/engine:v0.21.0")
	if err != nil {
		t.Fatalf("EnsureStatefulSet failed: %v", err)
	}

	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), "dagger-engine-v0-21-0", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}

	labels := sts.Spec.VolumeClaimTemplates[0].Labels
	if labels[engineLabelApp] != engineLabelValue {
		t.Errorf("expected managed label app=dagger-engine to win, got %q", labels[engineLabelApp])
	}
	if labels[engineLabelVersion] != "v0.21.0" {
		t.Errorf("expected managed label version=v0.21.0 to win, got %q", labels[engineLabelVersion])
	}
}

func TestK8sEnsureStatefulSetWithNodeSelector(t *testing.T) {
	p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.NodeSelector = map[string]string{
			"node-type": "dagger",
		}
	})

	err := p.EnsureStatefulSet("v0.21.0", "registry.dagger.io/engine:v0.21.0")
	if err != nil {
		t.Fatalf("EnsureStatefulSet failed: %v", err)
	}

	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), "dagger-engine-v0-21-0", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}

	if v, ok := sts.Spec.Template.Spec.NodeSelector["node-type"]; !ok || v != "dagger" {
		t.Errorf("expected node-selector node-type=dagger, got %v", sts.Spec.Template.Spec.NodeSelector)
	}
}

func TestK8sEnsureStatefulSetWithoutStorageClass(t *testing.T) {
	p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.StorageClass = ""
	})

	err := p.EnsureStatefulSet("v0.20.0", "registry.dagger.io/engine:v0.20.0")
	if err != nil {
		t.Fatalf("EnsureStatefulSet failed: %v", err)
	}

	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), "dagger-engine-v0-20-0", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}

	vct := sts.Spec.VolumeClaimTemplates[0]
	if vct.Spec.StorageClassName != nil && *vct.Spec.StorageClassName != "" {
		t.Errorf("expected empty storage class, got %q", *vct.Spec.StorageClassName)
	}
}

func TestK8sEnsureService(t *testing.T) {
	p, cs := defaultK8sProvider()

	err := p.EnsureService("v0.20.0")
	if err != nil {
		t.Fatalf("EnsureService failed: %v", err)
	}

	svc, err := cs.CoreV1().Services("dagger-kubernetes").Get(context.Background(), "dagger-engine-v0-20-0", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get service failed: %v", err)
	}

	if svc.Spec.ClusterIP != "None" {
		t.Errorf("expected headless service (ClusterIP=None), got %q", svc.Spec.ClusterIP)
	}

	if len(svc.Spec.Ports) != 1 {
		t.Fatalf("expected 1 port, got %d", len(svc.Spec.Ports))
	}

	if svc.Spec.Ports[0].Port != 9999 {
		t.Errorf("expected port 9999, got %d", svc.Spec.Ports[0].Port)
	}
}

func TestK8sGetReplicas(t *testing.T) {
	p, cs := defaultK8sProvider()

	labels := p.engineLabels("v0.20.0")
	now := metav1.Now()

	pods := []*corev1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "dagger-engine-v0-20-0-0",
				Namespace: "dagger-kubernetes",
				Labels:    labels,
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "engine", Image: "e"}}},
			Status: corev1.PodStatus{
				PodIP: "10.0.0.1",
				Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{
					{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				},
				StartTime: &now,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "dagger-engine-v0-20-0-1",
				Namespace: "dagger-kubernetes",
				Labels:    labels,
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "engine", Image: "e"}}},
			Status: corev1.PodStatus{
				PodIP: "10.0.0.2",
				Phase: corev1.PodPending,
				Conditions: []corev1.PodCondition{
					{Type: corev1.PodReady, Status: corev1.ConditionFalse},
				},
			},
		},
	}

	for _, pod := range pods {
		_, err := cs.CoreV1().Pods("dagger-kubernetes").Create(context.Background(), pod, metav1.CreateOptions{})
		if err != nil {
			t.Fatalf("create pod: %v", err)
		}
	}

	replicas, err := p.GetReplicas("v0.20.0")
	if err != nil {
		t.Fatalf("GetReplicas failed: %v", err)
	}

	if len(replicas) != 2 {
		t.Fatalf("expected 2 replicas, got %d", len(replicas))
	}

	if replicas[0].Ordinal == 0 {
		if !replicas[0].Ready {
			t.Error("expected replica 0 to be ready")
		}
		if replicas[0].PodIP != "10.0.0.1" {
			t.Errorf("expected IP 10.0.0.1, got %s", replicas[0].PodIP)
		}
	}

	if replicas[1].Ordinal == 1 {
		if replicas[1].Ready {
			t.Error("expected replica 1 to be not ready")
		}
	}
}

func TestK8sScaleUp(t *testing.T) {
	p, cs := defaultK8sProvider()

	err := p.EnsureStatefulSet("v0.20.0", "registry.dagger.io/engine:v0.20.0")
	if err != nil {
		t.Fatalf("EnsureStatefulSet failed: %v", err)
	}

	err = p.ScaleUp("v0.20.0", 3)
	if err != nil {
		t.Fatalf("ScaleUp failed: %v", err)
	}

	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), "dagger-engine-v0-20-0", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}

	if sts.Spec.Replicas == nil || *sts.Spec.Replicas != 3 {
		t.Errorf("expected 3 replicas, got %v", sts.Spec.Replicas)
	}
}

func TestK8sScaleDown(t *testing.T) {
	p, cs := defaultK8sProvider()

	err := p.EnsureStatefulSet("v0.20.0", "registry.dagger.io/engine:v0.20.0")
	if err != nil {
		t.Fatalf("EnsureStatefulSet failed: %v", err)
	}

	err = p.ScaleUp("v0.20.0", 3)
	if err != nil {
		t.Fatalf("ScaleUp failed: %v", err)
	}

	err = p.ScaleDown("v0.20.0", 2)
	if err != nil {
		t.Fatalf("ScaleDown failed: %v", err)
	}

	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), "dagger-engine-v0-20-0", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}

	if sts.Spec.Replicas == nil || *sts.Spec.Replicas != 2 {
		t.Errorf("expected 2 replicas after scale-down, got %v", sts.Spec.Replicas)
	}
}

func TestK8sScaleDownToZero(t *testing.T) {
	p, cs := defaultK8sProvider()

	err := p.EnsureStatefulSet("v0.20.0", "registry.dagger.io/engine:v0.20.0")
	if err != nil {
		t.Fatalf("EnsureStatefulSet failed: %v", err)
	}

	err = p.ScaleUp("v0.20.0", 1)
	if err != nil {
		t.Fatalf("ScaleUp failed: %v", err)
	}

	err = p.ScaleDown("v0.20.0", 0)
	if err != nil {
		t.Fatalf("ScaleDown failed: %v", err)
	}

	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), "dagger-engine-v0-20-0", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}

	if sts.Spec.Replicas != nil && *sts.Spec.Replicas != 0 {
		t.Errorf("expected 0 replicas, got %v", sts.Spec.Replicas)
	}
}

func TestK8sScaleDownAlreadyZero(t *testing.T) {
	p, _ := defaultK8sProvider()

	err := p.EnsureStatefulSet("v0.20.0", "registry.dagger.io/engine:v0.20.0")
	if err != nil {
		t.Fatalf("EnsureStatefulSet failed: %v", err)
	}

	err = p.ScaleDown("v0.20.0", 0)
	if err != nil {
		t.Fatalf("ScaleDown below zero should not error: %v", err)
	}
}

func TestK8sWaitForReadyTimesOutOnMissingPod(t *testing.T) {
	p, _ := defaultK8sProvider(func(c *K8sProviderConfig) {
		c.WaitReadyTimeout = 100 * time.Millisecond
	})
	p.waitPollInterval = 10 * time.Millisecond

	start := time.Now()
	err := p.WaitForReady(context.Background(), "v0.20.0", "nonexistent-pod")
	if !errors.Is(err, domain.ErrEngineProvisionTimeout) {
		t.Fatalf("WaitForReady error = %v, want ErrEngineProvisionTimeout", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("WaitForReady took %s, want prompt timeout (~100ms)", elapsed)
	}
}

func TestK8sWaitForReady(t *testing.T) {
	now := time.Now()
	ns := "dagger-kubernetes"
	readyCond := func(at time.Time) []corev1.PodCondition {
		return []corev1.PodCondition{{
			Type:               corev1.PodReady,
			Status:             corev1.ConditionFalse,
			LastTransitionTime: metav1.NewTime(at),
		}}
	}
	waiting := func(reason string) []corev1.ContainerStatus {
		return []corev1.ContainerStatus{{
			Name:  "engine",
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: `back-off pulling image "10.0.0.5:5000/internal/engine:v0.20.0"`}},
		}}
	}

	tests := []struct {
		name       string
		pod        *corev1.Pod
		wantErr    error
		wantMsg    string
		wantDetail string
		wantFast   bool
	}{
		{
			name: "ready pod",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "engine-0", Namespace: ns},
				Status: corev1.PodStatus{
					PodIP: "10.0.0.2",
					Conditions: []corev1.PodCondition{{
						Type: corev1.PodReady, Status: corev1.ConditionTrue,
					}},
				},
			},
		},
		{
			name: "ImagePullBackOff fails immediately",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "engine-0", Namespace: ns},
				Status: corev1.PodStatus{
					Phase: corev1.PodPending, Conditions: readyCond(now), ContainerStatuses: waiting("ImagePullBackOff"),
				},
			},
			wantErr:    domain.ErrEngineImagePull,
			wantMsg:    "ImagePullBackOff",
			wantDetail: `back-off pulling image "10.0.0.5:5000/internal/engine:v0.20.0"`,
			wantFast:   true,
		},
		{
			name: "InvalidImageName fails immediately",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "engine-0", Namespace: ns},
				Status: corev1.PodStatus{
					Phase: corev1.PodPending, Conditions: readyCond(now), ContainerStatuses: waiting("InvalidImageName"),
				},
			},
			wantErr:    domain.ErrEngineImagePull,
			wantMsg:    "InvalidImageName",
			wantDetail: `back-off pulling image "10.0.0.5:5000/internal/engine:v0.20.0"`,
			wantFast:   true,
		},
		{
			name: "fresh ErrImagePull keeps waiting until timeout",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "engine-0", Namespace: ns},
				Status: corev1.PodStatus{
					Phase: corev1.PodPending, Conditions: readyCond(now), ContainerStatuses: waiting("ErrImagePull"),
				},
			},
			wantErr:  domain.ErrEngineProvisionTimeout,
			wantFast: true,
		},
		{
			name: "stale ErrImagePull fails on image pull",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "engine-0", Namespace: ns},
				Status: corev1.PodStatus{
					Phase: corev1.PodPending, Conditions: readyCond(now.Add(-imagePullGracePeriod - time.Second)), ContainerStatuses: waiting("ErrImagePull"),
				},
			},
			wantErr:    domain.ErrEngineImagePull,
			wantMsg:    "ErrImagePull",
			wantDetail: `back-off pulling image "10.0.0.5:5000/internal/engine:v0.20.0"`,
			wantFast:   true,
		},
		{
			name: "failed pod fails on image pull",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "engine-0", Namespace: ns},
				Status: corev1.PodStatus{
					Phase: corev1.PodFailed, Reason: "Evicted",
				},
			},
			wantErr:  domain.ErrEngineImagePull,
			wantMsg:  "Evicted",
			wantFast: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, cs := defaultK8sProvider(func(c *K8sProviderConfig) {
				c.WaitReadyTimeout = 100 * time.Millisecond
			})
			p.waitPollInterval = 10 * time.Millisecond
			if _, err := cs.CoreV1().Pods(ns).Create(context.Background(), tc.pod, metav1.CreateOptions{}); err != nil {
				t.Fatalf("create pod: %v", err)
			}
			start := time.Now()
			err := p.WaitForReady(context.Background(), "v0.20.0", tc.pod.Name)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("WaitForReady: %v", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("WaitForReady error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantMsg != "" && !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("error = %v, want message containing %q", err, tc.wantMsg)
			}
			// The client-visible error must carry only the safe reason token;
			// the raw k8s waiting message stays in the typed error's Detail.
			if errors.Is(err, domain.ErrEngineImagePull) {
				if strings.Contains(err.Error(), "10.0.0.5:5000") {
					t.Fatalf("error = %v leaks the raw waiting message", err)
				}
				var pullErr *domain.EngineImagePullError
				if !errors.As(err, &pullErr) || pullErr.Detail != tc.wantDetail {
					t.Fatalf("Detail = %+v, want %q preserved for logs", pullErr, tc.wantDetail)
				}
			}
			if tc.wantFast && time.Since(start) > 2*time.Second {
				t.Fatalf("WaitForReady took %s, want fast failure bounded by short timeout", time.Since(start))
			}
		})
	}
}

func TestK8sWaitForReadyReturnsPromptlyOnCancel(t *testing.T) {
	p, _ := defaultK8sProvider(func(c *K8sProviderConfig) {
		c.WaitReadyTimeout = time.Minute
	})
	p.waitPollInterval = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	err := p.WaitForReady(ctx, "v0.20.0", "nonexistent-pod")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitForReady error = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("WaitForReady took %s, want prompt return on cancel", elapsed)
	}
}

func TestK8sGetReadyReplicaIP(t *testing.T) {
	p, cs := defaultK8sProvider()

	labels := p.engineLabels("v0.20.0")
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dagger-engine-v0-20-0-0",
			Namespace: "dagger-kubernetes",
			Labels:    labels,
		},
		Status: corev1.PodStatus{
			PodIP: "10.0.0.10",
		},
	}

	_, err := cs.CoreV1().Pods("dagger-kubernetes").Create(context.Background(), pod, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("create pod: %v", err)
	}

	ip, err := p.GetReadyReplicaIP("v0.20.0", "dagger-engine-v0-20-0-0")
	if err != nil {
		t.Fatalf("GetReadyReplicaIP failed: %v", err)
	}

	if ip != "10.0.0.10" {
		t.Errorf("expected IP 10.0.0.10, got %s", ip)
	}
}

func TestK8sGetEngineImage(t *testing.T) {
	p, _ := defaultK8sProvider()

	img := p.GetEngineImage("v0.20.0")
	if img != "registry.dagger.io/engine:v0.20.0" {
		t.Errorf("expected 'registry.dagger.io/engine:v0.20.0', got %q", img)
	}

	p2, _ := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.ImageRegistry = "my-registry.io/dagger"
	})
	img2 := p2.GetEngineImage("v0.21.0")
	if img2 != "my-registry.io/dagger:v0.21.0" {
		t.Errorf("expected 'my-registry.io/dagger:v0.21.0', got %q", img2)
	}
}

func TestK8sGetEngineImageViaMirror(t *testing.T) {
	tests := []struct {
		name   string
		mirror domain.ImageCacheMirror
		want   string
	}{
		{
			name: "external addr mirror rewrites the engine image",
			mirror: domain.ImageCacheMirror{
				Host:         "registry.dagger.io",
				ExternalAddr: "mirror.example.com",
			},
			want: "mirror.example.com/engine:v0.21.4",
		},
		{
			name: "TLS mirror rewrites the engine image",
			mirror: domain.ImageCacheMirror{
				Host:         "registry.dagger.io",
				InternalAddr: "rel-registry-dagger-io-mirror.dagger.svc:5000",
				TLS:          true,
			},
			want: "rel-registry-dagger-io-mirror.dagger.svc:5000/engine:v0.21.4",
		},
		{
			name: "plaintext mirror leaves the engine image unchanged",
			mirror: domain.ImageCacheMirror{
				Host:         "registry.dagger.io",
				InternalAddr: "rel-registry-dagger-io-mirror.dagger.svc:5000",
				TLS:          false,
			},
			want: "registry.dagger.io/engine:v0.21.4",
		},
		{
			name: "TLS mirror for another host leaves the engine image unchanged",
			mirror: domain.ImageCacheMirror{
				Host:         "ghcr.io",
				InternalAddr: "rel-ghcr-io-mirror.dagger.svc:5000",
				TLS:          true,
			},
			want: "registry.dagger.io/engine:v0.21.4",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, _ := defaultK8sProvider(func(cfg *K8sProviderConfig) {
				cfg.ImageCacheMirrors = []domain.ImageCacheMirror{tt.mirror}
			})
			if got := p.GetEngineImage("v0.21.4"); got != tt.want {
				t.Errorf("GetEngineImage = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestK8sStatefulSetImageViaMirror proves the resolved (possibly rewritten)
// engine image reaches the deployed StatefulSet's container spec: the mirror
// rewrite in GetEngineImage is what EnsureStatefulSet stores verbatim.
func TestK8sStatefulSetImageViaMirror(t *testing.T) {
	tests := []struct {
		name   string
		mirror domain.ImageCacheMirror
		want   string
	}{
		{
			name: "external addr image reaches the StatefulSet verbatim",
			mirror: domain.ImageCacheMirror{
				Host:         "registry.dagger.io",
				ExternalAddr: "mirror.example.com",
			},
			want: "mirror.example.com/engine:v0.20.0",
		},
		{
			name: "legacy TLS internal image reaches the StatefulSet verbatim",
			mirror: domain.ImageCacheMirror{
				Host:         "registry.dagger.io",
				InternalAddr: "rel-registry-dagger-io-mirror.dagger.svc:5000",
				TLS:          true,
			},
			want: "rel-registry-dagger-io-mirror.dagger.svc:5000/engine:v0.20.0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
				cfg.ImageCacheMirrors = []domain.ImageCacheMirror{tt.mirror}
			})

			image := p.GetEngineImage(testEngineVersion)
			if image != tt.want {
				t.Fatalf("GetEngineImage = %q, want %q", image, tt.want)
			}
			if err := p.EnsureStatefulSet(testEngineVersion, image); err != nil {
				t.Fatalf("EnsureStatefulSet: %v", err)
			}

			sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), domain.StsName(testEngineVersion), metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get statefulset: %v", err)
			}
			if got := sts.Spec.Template.Spec.Containers[0].Image; got != tt.want {
				t.Errorf("container image = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestK8sAllVersions(t *testing.T) {
	p, cs := defaultK8sProvider()

	for _, v := range []string{"v0.20.0", "v0.21.0", "v0.22.0"} {
		labels := p.engineLabels(v)
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      domain.StsName(v),
				Namespace: "dagger-kubernetes",
				Labels:    labels,
			},
		}
		_, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Create(context.Background(), sts, metav1.CreateOptions{})
		if err != nil {
			t.Fatalf("create sts: %v", err)
		}
	}

	versions, err := p.AllVersions()
	if err != nil {
		t.Fatalf("AllVersions failed: %v", err)
	}

	if len(versions) != 3 {
		t.Fatalf("expected 3 versions, got %d: %v", len(versions), versions)
	}

	found := map[string]bool{}
	for _, v := range versions {
		found[v] = true
	}
	for _, expected := range []string{"v0.20.0", "v0.21.0", "v0.22.0"} {
		if !found[expected] {
			t.Errorf("expected version %s not found", expected)
		}
	}
}

func TestK8sAllVersionsEmpty(t *testing.T) {
	p, _ := defaultK8sProvider()

	versions, err := p.AllVersions()
	if err != nil {
		t.Fatalf("AllVersions failed: %v", err)
	}

	if len(versions) != 0 {
		t.Errorf("expected 0 versions, got %d", len(versions))
	}
}

func TestK8sDeleteStatefulSet(t *testing.T) {
	p, cs := defaultK8sProvider()

	err := p.EnsureStatefulSet("v0.20.0", "registry.dagger.io/engine:v0.20.0")
	if err != nil {
		t.Fatalf("EnsureStatefulSet failed: %v", err)
	}

	err = p.DeleteStatefulSet("v0.20.0")
	if err != nil {
		t.Fatalf("DeleteStatefulSet failed: %v", err)
	}

	_, err = cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), "dagger-engine-v0-20-0", metav1.GetOptions{})
	if err == nil {
		t.Fatal("expected statefulset to be deleted")
	}
}

func TestK8sDeleteService(t *testing.T) {
	p, cs := defaultK8sProvider()

	err := p.EnsureService("v0.20.0")
	if err != nil {
		t.Fatalf("EnsureService failed: %v", err)
	}

	err = p.DeleteService("v0.20.0")
	if err != nil {
		t.Fatalf("DeleteService failed: %v", err)
	}

	_, err = cs.CoreV1().Services("dagger-kubernetes").Get(context.Background(), "dagger-engine-v0-20-0", metav1.GetOptions{})
	if err == nil {
		t.Fatal("expected service to be deleted")
	}
}

func TestK8sExtraArgs(t *testing.T) {
	p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.ExtraArgs = []string{"--debug", "--cache-exporter=type=registry,ref=cache.reg/dagger:latest"}
	})

	err := p.EnsureStatefulSet("v0.20.0", "registry.dagger.io/engine:v0.20.0")
	if err != nil {
		t.Fatalf("EnsureStatefulSet failed: %v", err)
	}

	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), "dagger-engine-v0-20-0", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}

	container := sts.Spec.Template.Spec.Containers[0]
	hasDebug := false
	hasCache := false
	for _, arg := range container.Args {
		if arg == "--debug" {
			hasDebug = true
		}
		if strings.Contains(arg, "--cache-exporter") {
			hasCache = true
		}
	}

	if !hasDebug {
		t.Error("expected --debug in args")
	}
	if !hasCache {
		t.Error("expected --cache-exporter in args")
	}
}

func TestK8sProviderDefaults(t *testing.T) {
	cs := fake.NewSimpleClientset()
	p := NewK8sProvider(cs, K8sProviderConfig{})

	if p.cfg.Namespace != "dagger-kubernetes" {
		t.Errorf("expected default namespace 'dagger-kubernetes', got %q", p.cfg.Namespace)
	}
	if p.cfg.StorageSize != "50Gi" {
		t.Errorf("expected default storage '50Gi', got %q", p.cfg.StorageSize)
	}
	if p.cfg.CPURequest != "500m" {
		t.Errorf("expected default CPU request '500m', got %q", p.cfg.CPURequest)
	}
	if p.cfg.MemoryLimit != "8Gi" {
		t.Errorf("expected default memory limit '8Gi', got %q", p.cfg.MemoryLimit)
	}
	if p.cfg.TerminationGraceSec != 420 {
		t.Errorf("expected default termination grace 420, got %d", p.cfg.TerminationGraceSec)
	}
	if p.cfg.PullPolicy != corev1.PullIfNotPresent {
		t.Errorf("expected default pull policy IfNotPresent, got %v", p.cfg.PullPolicy)
	}
}

func TestK8sEnsureStatefulSetPreservesReplicaCountOnUpdate(t *testing.T) {
	p, cs := defaultK8sProvider()

	err := p.EnsureStatefulSet("v0.20.0", "registry.dagger.io/engine:v0.20.0")
	if err != nil {
		t.Fatalf("first EnsureStatefulSet: %v", err)
	}

	// Simulate Acquire scaling the set up to 1 replica.
	if err := p.ScaleUp("v0.20.0", 1); err != nil {
		t.Fatalf("ScaleUp: %v", err)
	}

	// Second EnsureStatefulSet takes the update path and must NOT reset
	// replicas back to 0.
	if err := p.EnsureStatefulSet("v0.20.0", "registry.dagger.io/engine:v0.20.0"); err != nil {
		t.Fatalf("second EnsureStatefulSet: %v", err)
	}

	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), "dagger-engine-v0-20-0", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}

	if sts.Spec.Replicas == nil || *sts.Spec.Replicas != 1 {
		t.Errorf("expected 1 replica preserved on update, got %v", sts.Spec.Replicas)
	}
}

func TestK8sEnsureStatefulSetIdempotent(t *testing.T) {
	p, _ := defaultK8sProvider()

	err := p.EnsureStatefulSet("v0.20.0", "registry.dagger.io/engine:v0.20.0")
	if err != nil {
		t.Fatalf("first EnsureStatefulSet: %v", err)
	}

	err = p.EnsureStatefulSet("v0.20.0", "registry.dagger.io/engine:v0.20.0")
	if err != nil {
		t.Fatalf("second EnsureStatefulSet should be idempotent: %v", err)
	}
}

func TestVersionSlug(t *testing.T) {
	tests := []struct {
		version string
		slug    string
	}{
		{"v0.20.0", "v0-20-0"},
		{"v0.21.4", "v0-21-4"},
		{"1.2.3", "1-2-3"},
		{"latest", "latest"},
	}
	for _, tc := range tests {
		if got := domain.VersionSlug(tc.version); got != tc.slug {
			t.Errorf("VersionSlug(%q) = %q, want %q", tc.version, got, tc.slug)
		}
	}
}

func TestStsName(t *testing.T) {
	name := domain.StsName("v0.20.0")
	if name != "dagger-engine-v0-20-0" {
		t.Errorf("expected 'dagger-engine-v0-20-0', got %q", name)
	}
}

func TestPodName(t *testing.T) {
	name := domain.PodName("v0.20.0", 3)
	if name != "dagger-engine-v0-20-0-3" {
		t.Errorf("expected 'dagger-engine-v0-20-0-3', got %q", name)
	}
}

// TestK8sAllScopes verifies AllScopes reports each deployed engine StatefulSet's
// (org, version) pair by reading the pod labels, so the sweeper can address
// per-org fleets by their real names.
func TestK8sAllScopes(t *testing.T) {
	p, cs := defaultK8sProvider()

	// Shared fleet (no org label).
	if err := p.EnsureStatefulSet("v0.20.0", "registry.dagger.io/engine:v0.20.0"); err != nil {
		t.Fatalf("EnsureStatefulSet shared: %v", err)
	}
	// Per-org fleets.
	for _, org := range []string{"default", "acme"} {
		if err := p.WithScope(org).EnsureStatefulSet("v0.21.8", "registry.dagger.io/engine:v0.21.8"); err != nil {
			t.Fatalf("EnsureStatefulSet %s: %v", org, err)
		}
	}
	_ = cs

	scopes, err := p.AllScopes()
	if err != nil {
		t.Fatalf("AllScopes: %v", err)
	}
	if len(scopes) != 3 {
		t.Fatalf("scopes = %d, want 3: %+v", len(scopes), scopes)
	}
	got := map[string]string{}
	for _, s := range scopes {
		got[s.OrgID] = s.Version
	}
	if got[""] != "v0.20.0" || got["default"] != "v0.21.8" || got["acme"] != "v0.21.8" {
		t.Fatalf("scopes = %+v, want shared v0.20.0 + default/acme v0.21.8", scopes)
	}
}

func TestK8sExtractOrdinal(t *testing.T) {
	p, _ := defaultK8sProvider()

	tests := []struct {
		podName string
		want    int
	}{
		{"dagger-engine-v0-20-0-0", 0},
		{"dagger-engine-v0-20-0-5", 5},
		{"dagger-engine-v0-20-0-99", 99},
		{"wrong-prefix-0", -1},
		{"dagger-engine-v0-20-0-abc", -1},
	}

	for _, tc := range tests {
		got := p.extractOrdinal(tc.podName, "v0.20.0")
		if got != tc.want {
			t.Errorf("extractOrdinal(%q, v0.20.0) = %d, want %d", tc.podName, got, tc.want)
		}
	}
}

func TestK8sExtractPVCOrdinal(t *testing.T) {
	tests := []struct {
		pvcName string
		want    int
	}{
		{"dagger-kubernetes-dagger-engine-v0-20-0-0", 0},
		{"dagger-kubernetes-dagger-engine-v0-20-0-5", 5},
		{"dagger-kubernetes-dagger-engine-v0-20-0-99", 99},
		{"wrong-prefix-0", -1},
		{"dagger-engine-v0-20-0-0", -1}, // pod-name prefix only
		{"dagger-kubernetes-dagger-engine-v0-20-0-abc", -1},
		{"dagger-kubernetes-dagger-engine-v0-20-0--1", -1},                   // negative suffix
		{"dagger-kubernetes-dagger-engine-v0-20-0-99999999999999999999", -1}, // Atoi overflow
		{"dagger-kubernetes-dagger-engine-v0-20-0-", -1},                     // empty suffix
		{"dagger-kubernetes-dagger-engine-v0-21-0-0", -1},                    // other version
	}

	for _, tc := range tests {
		got := extractPVCOrdinal(tc.pvcName, "v0.20.0")
		if got != tc.want {
			t.Errorf("extractPVCOrdinal(%q, v0.20.0) = %d, want %d", tc.pvcName, got, tc.want)
		}
	}
}

func TestK8sListPVCs(t *testing.T) {
	p, cs := defaultK8sProvider()
	labelsV20 := p.engineLabels("v0.20.0")
	labelsV21 := p.engineLabels("v0.21.0")

	pvcs := []*corev1.PersistentVolumeClaim{
		{ObjectMeta: metav1.ObjectMeta{
			Name: "dagger-kubernetes-dagger-engine-v0-20-0-0", Namespace: "dagger-kubernetes", Labels: labelsV20,
		}},
		{ObjectMeta: metav1.ObjectMeta{
			Name: "dagger-kubernetes-dagger-engine-v0-20-0-2", Namespace: "dagger-kubernetes", Labels: labelsV20,
		}},
		// Not matching the naming convention → omitted even with the label.
		{ObjectMeta: metav1.ObjectMeta{
			Name: "unexpected-name", Namespace: "dagger-kubernetes", Labels: labelsV20,
		}},
		// Other version → excluded by the label selector.
		{ObjectMeta: metav1.ObjectMeta{
			Name: "dagger-kubernetes-dagger-engine-v0-21-0-1", Namespace: "dagger-kubernetes", Labels: labelsV21,
		}},
	}
	for _, pvc := range pvcs {
		if _, err := cs.CoreV1().PersistentVolumeClaims("dagger-kubernetes").Create(context.Background(), pvc, metav1.CreateOptions{}); err != nil {
			t.Fatalf("create pvc: %v", err)
		}
	}

	got, err := p.ListPVCs("v0.20.0")
	if err != nil {
		t.Fatalf("ListPVCs: %v", err)
	}
	want := map[string]int{
		"dagger-kubernetes-dagger-engine-v0-20-0-0": 0,
		"dagger-kubernetes-dagger-engine-v0-20-0-2": 2,
	}
	if len(got) != len(want) {
		t.Fatalf("ListPVCs = %+v, want %d entries", got, len(want))
	}
	for _, info := range got {
		if wantOrdinal, ok := want[info.Name]; !ok || wantOrdinal != info.Ordinal {
			t.Errorf("pvc = %+v, want ordinal %d", info, wantOrdinal)
		}
	}
}

func TestK8sListPVCsEmpty(t *testing.T) {
	p, _ := defaultK8sProvider()

	got, err := p.ListPVCs("v0.20.0")
	if err != nil {
		t.Fatalf("ListPVCs: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("ListPVCs = %+v, want empty", got)
	}
}

func TestK8sListPVCsError(t *testing.T) {
	p, cs := defaultK8sProvider()
	cs.PrependReactor("list", "persistentvolumeclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("list boom")
	})

	if _, err := p.ListPVCs("v0.20.0"); err == nil {
		t.Fatal("expected ListPVCs error")
	}
}

func TestK8sDeletePVC(t *testing.T) {
	p, cs := defaultK8sProvider()
	name := "dagger-kubernetes-dagger-engine-v0-20-0-0"
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "dagger-kubernetes", Labels: p.engineLabels("v0.20.0"),
		},
	}
	if _, err := cs.CoreV1().PersistentVolumeClaims("dagger-kubernetes").Create(context.Background(), pvc, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create pvc: %v", err)
	}

	if err := p.DeletePVC(name); err != nil {
		t.Fatalf("DeletePVC: %v", err)
	}
	if _, err := cs.CoreV1().PersistentVolumeClaims("dagger-kubernetes").Get(context.Background(), name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("pvc still present after delete (err = %v)", err)
	}
}

func TestK8sDeletePVCNotFound(t *testing.T) {
	p, _ := defaultK8sProvider()

	if err := p.DeletePVC("dagger-kubernetes-dagger-engine-v0-20-0-9"); err != nil {
		t.Fatalf("DeletePVC of a missing PVC must be a no-op, got %v", err)
	}
}

func TestK8sDeletePVCError(t *testing.T) {
	p, cs := defaultK8sProvider()
	cs.PrependReactor("delete", "persistentvolumeclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("delete boom")
	})

	name := "dagger-kubernetes-dagger-engine-v0-20-0-0"
	err := p.DeletePVC(name)
	if err == nil {
		t.Fatal("expected DeletePVC error")
	}
	if !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "delete boom") {
		t.Fatalf("err = %v, want the PVC name and the underlying error", err)
	}
}

func TestK8sGetReplicasSkipsTerminatingPods(t *testing.T) {
	p, cs := defaultK8sProvider()

	labels := p.engineLabels("v0.20.0")
	now := metav1.Now()
	terminating := metav1.Now()

	pods := []*corev1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "dagger-engine-v0-20-0-0",
				Namespace: "dagger-kubernetes",
				Labels:    labels,
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "engine", Image: "e"}}},
			Status: corev1.PodStatus{
				PodIP:     "10.0.0.1",
				Phase:     corev1.PodRunning,
				StartTime: &now,
				Conditions: []corev1.PodCondition{
					{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "dagger-engine-v0-20-0-1",
				Namespace:         "dagger-kubernetes",
				Labels:            labels,
				DeletionTimestamp: &terminating,
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "engine", Image: "e"}}},
			Status: corev1.PodStatus{
				PodIP:     "10.0.0.2",
				Phase:     corev1.PodRunning,
				StartTime: &now,
				Conditions: []corev1.PodCondition{
					{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				},
			},
		},
	}

	for _, pod := range pods {
		_, err := cs.CoreV1().Pods("dagger-kubernetes").Create(context.Background(), pod, metav1.CreateOptions{})
		if err != nil {
			t.Fatalf("create pod: %v", err)
		}
	}

	replicas, err := p.GetReplicas("v0.20.0")
	if err != nil {
		t.Fatalf("GetReplicas: %v", err)
	}

	if len(replicas) != 1 {
		t.Fatalf("expected 1 replica (terminating pod excluded), got %d", len(replicas))
	}
	if replicas[0].Name != "dagger-engine-v0-20-0-0" {
		t.Errorf("expected pod 'dagger-engine-v0-20-0-0', got %q", replicas[0].Name)
	}
}

func TestK8sGetReplicasFiltersOtherVersions(t *testing.T) {
	p, cs := defaultK8sProvider()

	labelsV20 := p.engineLabels("v0.20.0")
	labelsV21 := p.engineLabels("v0.21.0")

	now := metav1.Now()
	podV20 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dagger-engine-v0-20-0-0",
			Namespace: "dagger-kubernetes",
			Labels:    labelsV20,
		},
		Status: corev1.PodStatus{
			PodIP:     "10.0.0.1",
			Phase:     corev1.PodRunning,
			StartTime: &now,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}
	podV21 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dagger-engine-v0-21-0-0",
			Namespace: "dagger-kubernetes",
			Labels:    labelsV21,
		},
		Status: corev1.PodStatus{
			PodIP:     "10.0.0.2",
			Phase:     corev1.PodRunning,
			StartTime: &now,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}

	_, _ = cs.CoreV1().Pods("dagger-kubernetes").Create(context.Background(), podV20, metav1.CreateOptions{})
	_, _ = cs.CoreV1().Pods("dagger-kubernetes").Create(context.Background(), podV21, metav1.CreateOptions{})

	replicas, err := p.GetReplicas("v0.20.0")
	if err != nil {
		t.Fatalf("GetReplicas: %v", err)
	}

	if len(replicas) != 1 {
		t.Fatalf("expected 1 replica for v0.20.0, got %d", len(replicas))
	}
	if replicas[0].Name != "dagger-engine-v0-20-0-0" {
		t.Errorf("expected pod 'dagger-engine-v0-20-0-0', got %q", replicas[0].Name)
	}
}

func TestK8sSetReplicas(t *testing.T) {
	p, cs := defaultK8sProvider()

	err := p.EnsureStatefulSet("v0.20.0", "registry.dagger.io/engine:v0.20.0")
	if err != nil {
		t.Fatalf("EnsureStatefulSet: %v", err)
	}

	err = p.setReplicas(context.Background(), "v0.20.0", 5)
	if err != nil {
		t.Fatalf("setReplicas: %v", err)
	}

	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), "dagger-engine-v0-20-0", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}

	if sts.Spec.Replicas == nil || *sts.Spec.Replicas != 5 {
		t.Errorf("expected 5 replicas, got %v", sts.Spec.Replicas)
	}
}

func TestK8sEnsureStatefulSetWithCustomResourceRequirements(t *testing.T) {
	p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.CPURequest = "100m"
		cfg.CPULimit = "500m"
		cfg.MemoryRequest = "128Mi"
		cfg.MemoryLimit = "512Mi"
	})

	err := p.EnsureStatefulSet("v0.20.0", "registry.dagger.io/engine:v0.20.0")
	if err != nil {
		t.Fatalf("EnsureStatefulSet: %v", err)
	}

	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), "dagger-engine-v0-20-0", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}

	container := sts.Spec.Template.Spec.Containers[0]

	cpuReq := container.Resources.Requests[corev1.ResourceCPU]
	memReq := container.Resources.Requests[corev1.ResourceMemory]
	cpuLim := container.Resources.Limits[corev1.ResourceCPU]
	memLim := container.Resources.Limits[corev1.ResourceMemory]

	if cpuReq.String() != "100m" {
		t.Errorf("CPU request: expected 100m, got %s", cpuReq.String())
	}
	if cpuLim.String() != "500m" {
		t.Errorf("CPU limit: expected 500m, got %s", cpuLim.String())
	}
	if memReq.String() != "128Mi" {
		t.Errorf("memory request: expected 128Mi, got %s", memReq.String())
	}
	if memLim.String() != "512Mi" {
		t.Errorf("memory limit: expected 512Mi, got %s", memLim.String())
	}
}

func TestK8sVolumeClaimTemplatesRetentionPolicy(t *testing.T) {
	p, cs := defaultK8sProvider()

	err := p.EnsureStatefulSet("v0.20.0", "registry.dagger.io/engine:v0.20.0")
	if err != nil {
		t.Fatalf("EnsureStatefulSet: %v", err)
	}

	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), "dagger-engine-v0-20-0", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}

	if sts.Spec.PersistentVolumeClaimRetentionPolicy == nil {
		t.Fatal("expected retention policy to be set")
	}

	policy := sts.Spec.PersistentVolumeClaimRetentionPolicy
	if policy.WhenScaled != appsv1.RetainPersistentVolumeClaimRetentionPolicyType {
		t.Errorf("expected WhenScaled=Retain, got %v", policy.WhenScaled)
	}
	if policy.WhenDeleted != appsv1.DeletePersistentVolumeClaimRetentionPolicyType {
		t.Errorf("expected WhenDeleted=Delete, got %v", policy.WhenDeleted)
	}
}

func TestK8sEnsureServiceIdempotent(t *testing.T) {
	p, _ := defaultK8sProvider()

	err := p.EnsureService("v0.20.0")
	if err != nil {
		t.Fatalf("first EnsureService: %v", err)
	}

	err = p.EnsureService("v0.20.0")
	if err != nil {
		t.Fatalf("second EnsureService should be idempotent: %v", err)
	}
}

func TestK8sEngineEnvironVariables(t *testing.T) {
	p, cs := defaultK8sProvider()

	err := p.EnsureStatefulSet("v0.20.0", "registry.dagger.io/engine:v0.20.0")
	if err != nil {
		t.Fatalf("EnsureStatefulSet: %v", err)
	}

	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), "dagger-engine-v0-20-0", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}

	container := sts.Spec.Template.Spec.Containers[0]

	hasConfigMount := false
	for _, vm := range container.VolumeMounts {
		if vm.Name == "engine-config" {
			hasConfigMount = true
			if vm.MountPath != "/etc/dagger" {
				t.Errorf("engine-config mount path = %q, want /etc/dagger", vm.MountPath)
			}
		}
	}
	if !hasConfigMount {
		t.Error("expected engine-config volume mount")
	}

	vol := volumeByName(sts, volumeEngineConfig)
	if vol == nil || vol.Secret == nil || vol.Secret.SecretName != "engine-image-auth" {
		t.Errorf("engine-config volume = %+v, want secret engine-image-auth", vol)
	}
}

func TestK8sEngineExtraEnv(t *testing.T) {
	const proxyURL = "http://proxy.corp.example:3128"
	p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.ExtraEnv = map[string]string{
			"HTTPS_PROXY": proxyURL,
			"https_proxy": proxyURL,
		}
	})

	container := ensureEngineSet(t, p, cs).Spec.Template.Spec.Containers[0]

	// Operator literal env sorted by name (HTTPS_PROXY before https_proxy:
	// uppercase sorts first).
	requireEnvNames(t, container.Env, []string{"HTTPS_PROXY", "https_proxy"})
	for _, name := range []string{"HTTPS_PROXY", "https_proxy"} {
		if env := envByName(container.Env, name); env == nil || env.Value != proxyURL {
			t.Errorf("%s = %+v, want literal value %q", name, env, proxyURL)
		}
	}
}

func TestK8sEngineExtraEnvFrom(t *testing.T) {
	p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.ExtraEnvFrom = map[string]domain.EnvVarSource{
			"HTTP_PROXY":  {SecretName: "proxy-credentials", Key: "http_proxy"},
			"HTTPS_PROXY": {SecretName: "proxy-credentials", Key: "https_proxy"},
		}
	})

	container := ensureEngineSet(t, p, cs).Spec.Template.Spec.Containers[0]

	// Secret-sourced env sorted by name
	// (HTTPS_PROXY before HTTP_PROXY: "S" 0x53 < "_" 0x5f).
	requireEnvNames(t, container.Env, []string{"HTTPS_PROXY", "HTTP_PROXY"})
	for name, wantKey := range map[string]string{"HTTP_PROXY": "http_proxy", "HTTPS_PROXY": "https_proxy"} {
		env := envByName(container.Env, name)
		if env == nil {
			t.Fatalf("missing env %s", name)
		}
		if env.Value != "" {
			t.Errorf("%s Value should be empty, got %q", name, env.Value)
		}
		if env.ValueFrom == nil || env.ValueFrom.SecretKeyRef == nil {
			t.Fatalf("%s must be secret-sourced", name)
		}
		if ref := env.ValueFrom.SecretKeyRef; ref.Name != "proxy-credentials" || ref.Key != wantKey {
			t.Errorf("%s ref = %+v, want secret proxy-credentials key %s", name, ref, wantKey)
		}
	}
}

func TestK8sEngineExtraEnvCombinedOrder(t *testing.T) {
	p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.ExtraEnv = map[string]string{
			"NO_PROXY": "localhost,127.0.0.1",
		}
		cfg.ExtraEnvFrom = map[string]domain.EnvVarSource{
			"HTTP_PROXY": {SecretName: "proxy-credentials", Key: "http_proxy"},
		}
		cfg.CASecret = "custom-ca-bundle"
	})

	container := ensureEngineSet(t, p, cs).Spec.Template.Spec.Containers[0]

	// Deterministic order: sorted literal envs → sorted secret-sourced envs.
	requireEnvNames(t, container.Env, []string{
		"NO_PROXY",
		"HTTP_PROXY",
	})
}

func TestK8sEngineCAInjection(t *testing.T) {
	p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.CASecret = "custom-ca-bundle"
		cfg.CAKey = "tls-ca.crt"
	})

	sts := ensureEngineSet(t, p, cs)
	podSpec := sts.Spec.Template.Spec

	// Init container ca-init copies CA from secret volume into writable emptyDir.
	initContainers := podSpec.InitContainers
	if len(initContainers) != 1 {
		t.Fatalf("expected 1 init container, got %d", len(initContainers))
	}
	ic := initContainers[0]
	if ic.Name != "ca-init" {
		t.Errorf("init container name = %q, want ca-init", ic.Name)
	}
	hasCASecret := false
	hasCABundle := false
	for _, m := range ic.VolumeMounts {
		if m.Name == volumeCASecret {
			hasCASecret = true
			if m.MountPath != "/tmp/ca-secret" || !m.ReadOnly {
				t.Errorf("ca-secret mount in init container = %+v, want path /tmp/ca-secret, readOnly", m)
			}
		}
		if m.Name == volumeCABundle {
			hasCABundle = true
			if m.MountPath != "/usr/local/share/ca-certificates" {
				t.Errorf("ca-bundle mount in init container = %+v, want path /usr/local/share/ca-certificates", m)
			}
		}
	}
	if !hasCASecret || !hasCABundle {
		t.Errorf("init container missing mounts: hasCASecret=%v hasCABundle=%v", hasCASecret, hasCABundle)
	}

	// Volume ca-bundle is now an emptyDir (writable).
	caVol := volumeByName(sts, volumeCABundle)
	if caVol == nil {
		t.Fatalf("expected %s volume, got %+v", volumeCABundle, podSpec.Volumes)
	}
	if caVol.EmptyDir == nil {
		t.Errorf("expected emptyDir for %s, got %+v", volumeCABundle, caVol.VolumeSource)
	}

	// Separate ca-secret volume holds the K8s Secret (mounted only in init container).
	caSecVol := volumeByName(sts, volumeCASecret)
	if caSecVol == nil {
		t.Fatalf("expected %s volume, got %+v", volumeCASecret, podSpec.Volumes)
	}
	if caSecVol.Secret == nil || caSecVol.Secret.SecretName != "custom-ca-bundle" {
		t.Errorf("expected secret custom-ca-bundle, got %+v", caSecVol.Secret)
	}

	// Mounted at /usr/local/share/ca-certificates (NOT read-only — emptyDir is writable).
	container := sts.Spec.Template.Spec.Containers[0]
	caMount := mountByName(&container, volumeCABundle)
	if caMount == nil {
		t.Fatalf("expected %s mount, got %+v", volumeCABundle, container.VolumeMounts)
	}
	if caMount.MountPath != engineCAMountPath || caMount.SubPath != "" || caMount.ReadOnly {
		t.Errorf("CA mount = %+v, want path %s, no subPath, writable", caMount, engineCAMountPath)
	}

	// No SSL_CERT_FILE or NODE_EXTRA_CA_CERTS env vars (Dagger auto-detects CAs).
	for _, name := range []string{"SSL_CERT_FILE", "NODE_EXTRA_CA_CERTS"} {
		if env := envByName(container.Env, name); env != nil {
			t.Errorf("%s should not be set, got %+v", name, env)
		}
	}
}

func TestK8sEngineCAInjectionDisabled(t *testing.T) {
	p, cs := defaultK8sProvider()
	sts := ensureEngineSet(t, p, cs)

	if len(sts.Spec.Template.Spec.InitContainers) != 0 {
		t.Errorf("expected no init containers, got %d", len(sts.Spec.Template.Spec.InitContainers))
	}
	if vol := volumeByName(sts, volumeCABundle); vol != nil {
		t.Errorf("expected no %s volume, got %+v", volumeCABundle, vol)
	}
	if vol := volumeByName(sts, volumeCASecret); vol != nil {
		t.Errorf("expected no %s volume, got %+v", volumeCASecret, vol)
	}
	container := sts.Spec.Template.Spec.Containers[0]
	if mount := mountByName(&container, volumeCABundle); mount != nil {
		t.Errorf("expected no %s mount, got %+v", volumeCABundle, mount)
	}
	if env := envByName(container.Env, "SSL_CERT_FILE"); env != nil {
		t.Errorf("expected no SSL_CERT_FILE env, got %+v", env)
	}
	if env := envByName(container.Env, "NODE_EXTRA_CA_CERTS"); env != nil {
		t.Errorf("expected no NODE_EXTRA_CA_CERTS env, got %+v", env)
	}
}

func TestK8sEngineConfigMap(t *testing.T) {
	p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.Debug = true
		cfg.LogFormat = "json"
		cfg.RegistryMirrors = map[string][]string{
			"docker.io": {"mirror.gcr.io"},
		}
	})

	sts := ensureEngineSet(t, p, cs)

	want := `{"logLevel":"debug","registries":{"docker.io":{"mirrors":["mirror.gcr.io"]}}}`
	wantKey := engineConfigKeyForVersion(testEngineVersion)
	if got := engineConfigMap(t, cs).Data[wantKey]; got != want {
		t.Errorf("configmap %s = %q, want %q", wantKey, got, want)
	}

	// STS has a single projected engine-config volume carrying the image-auth
	// secret plus this version's engine.json ConfigMap key.
	authVol := volumeByName(sts, volumeEngineConfig)
	if authVol == nil || authVol.Projected == nil {
		t.Fatalf("expected projected %s volume, got %+v", volumeEngineConfig, sts.Spec.Template.Spec.Volumes)
	}
	if len(authVol.Projected.Sources) != 2 {
		t.Fatalf("projected sources = %+v, want secret + configmap", authVol.Projected.Sources)
	}
	if s := authVol.Projected.Sources[0].Secret; s == nil || s.Name != engineImageAuthSecretName {
		t.Errorf("first projection = %+v, want secret %s", authVol.Projected.Sources[0], engineImageAuthSecretName)
	}
	cm := authVol.Projected.Sources[1].ConfigMap
	if cm == nil || cm.Name != engineConfigMapName {
		t.Fatalf("second projection = %+v, want configmap %s", authVol.Projected.Sources[1], engineConfigMapName)
	}
	if len(cm.Items) != 1 || cm.Items[0].Key != wantKey || cm.Items[0].Path != engineConfigFileName {
		t.Errorf("configmap items = %+v, want key %s / path %s", cm.Items, wantKey, engineConfigFileName)
	}

	// The projected volume is mounted at /etc/dagger, so the ConfigMap key
	// lands at /etc/dagger/engine.json — the path the engine's
	// config.LoadDefault() reads. Assert the literal end path (not just the
	// constant) so a wrong mount path that the engine would silently ignore
	// fails the test.
	container := sts.Spec.Template.Spec.Containers[0]
	authMount := mountByName(&container, volumeEngineConfig)
	if authMount == nil || authMount.MountPath != "/etc/dagger" || authMount.SubPath != "" {
		t.Fatalf("engine-config mount = %+v, want path /etc/dagger with no subPath", authMount)
	}
	if got := authMount.MountPath + "/" + cm.Items[0].Path; got != "/etc/dagger/engine.json" {
		t.Errorf("engine.json lands at %s, want /etc/dagger/engine.json", got)
	}
}

func TestK8sEngineConfigMirrorHTTP(t *testing.T) {
	p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.RegistryMirrors = map[string][]string{
			"docker.io": {"docker-io-mirror.dagger-kubernetes.svc:5000"},
		}
		cfg.MirrorHTTP = []string{"docker-io-mirror.dagger-kubernetes.svc:5000"}
	})

	ensureEngineSet(t, p, cs)

	want := `{"registries":{"docker-io-mirror.dagger-kubernetes.svc:5000":{"http":true},` +
		`"docker.io":{"mirrors":["docker-io-mirror.dagger-kubernetes.svc:5000"]}}}`
	wantKey := engineConfigKeyForVersion(testEngineVersion)
	if got := engineConfigMap(t, cs).Data[wantKey]; got != want {
		t.Errorf("configmap %s = %q, want %q", wantKey, got, want)
	}
}

func TestK8sEngineConfigLogFormatNotRendered(t *testing.T) {
	// The engine hardcodes its text log formatter: engine_log_format has no
	// engine.json equivalent, so a format-only config renders no file (and
	// leaves the engine defaults intact).
	p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.LogFormat = "json"
	})
	sts := ensureEngineSet(t, p, cs)

	if _, err := cs.CoreV1().ConfigMaps("dagger-kubernetes").Get(context.Background(), engineConfigMapName, metav1.GetOptions{}); err == nil {
		t.Errorf("expected no %s ConfigMap for a log-format-only config", engineConfigMapName)
	}
	vol := volumeByName(sts, volumeEngineConfig)
	if vol == nil || vol.Secret == nil || vol.Projected != nil {
		t.Errorf("engine-config volume = %+v, want secret-only", vol)
	}
}

func TestK8sEngineConfigEmpty(t *testing.T) {
	p, cs := defaultK8sProvider()

	// Pre-create the ConfigMap with a legacy shared engine.json key to verify
	// an empty render neither creates a per-version key nor disturbs (prunes)
	// anything: an older StatefulSet may still project the legacy key.
	_, err := cs.CoreV1().ConfigMaps("dagger-kubernetes").Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      engineConfigMapName,
			Namespace: "dagger-kubernetes",
		},
		Data: map[string]string{engineConfigFileName: "stale"},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("pre-create configmap: %v", err)
	}

	sts := ensureEngineSet(t, p, cs)

	// The empty render writes no key and leaves the existing Data untouched.
	cm, err := cs.CoreV1().ConfigMaps("dagger-kubernetes").Get(context.Background(), engineConfigMapName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get configmap: %v", err)
	}
	if _, ok := cm.Data[engineConfigKeyForVersion(testEngineVersion)]; ok {
		t.Errorf("unexpected per-version key for an empty render: %v", cm.Data)
	}
	if cm.Data[engineConfigFileName] != "stale" {
		t.Errorf("legacy key = %q, want untouched %q", cm.Data[engineConfigFileName], "stale")
	}

	// No engine.json projection: the engine-config volume stays a plain
	// secret-only volume (no projected source, no file mount).
	vol := volumeByName(sts, volumeEngineConfig)
	if vol == nil || vol.Secret == nil || vol.Secret.SecretName != engineImageAuthSecretName || vol.Projected != nil {
		t.Errorf("engine-config volume = %+v, want secret-only %s", vol, engineImageAuthSecretName)
	}
	container := sts.Spec.Template.Spec.Containers[0]
	for _, m := range container.VolumeMounts {
		if m.MountPath == "/etc/dagger/engine.json" {
			t.Errorf("expected no engine.json file mount, got %+v", m)
		}
	}
}

func TestK8sEngineConfigRemoteCacheVersionGate(t *testing.T) {
	tests := []struct {
		version string
		want    bool
	}{
		{"v0.19.0", false},
		{"v0.20.0", false},
		{"v0.21.12", false},
		{"v1.0.0-beta.10", false},
		{"v1.0.0-beta.15", false},
		{"v1.0.0-beta.19", false},
		{"v1.0.0-beta.20", false},
		{"v1.0.0-beta.28", true},
		{"v1.0.0", true},
		{"dev", false},
		{"latest", false},
	}
	for _, tt := range tests {
		t.Run(tt.version, func(t *testing.T) {
			p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
				cfg.Debug = true
				cfg.RemoteCacheURL = "https://control.example.test/v1/engine"
			})
			if err := p.EnsureStatefulSet(tt.version, "registry.dagger.io/engine:"+tt.version); err != nil {
				t.Fatalf("EnsureStatefulSet: %v", err)
			}
			raw := engineConfigMap(t, cs).Data[engineConfigKeyForVersion(tt.version)]
			var decoded map[string]json.RawMessage
			if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
				t.Fatalf("decode engine.json %q: %v", raw, err)
			}
			_, got := decoded["remoteCache"]
			if got != tt.want {
				t.Errorf("remoteCache rendered = %v, want %v (config %s)", got, tt.want, raw)
			}
		})
	}
}

func TestK8sEngineConfigDeterministic(t *testing.T) {
	cfg := K8sProviderConfig{
		Debug: true,
		RegistryMirrors: map[string][]string{
			"ghcr.io":            {"ghcr-mirror.example:5000"},
			"docker.io":          {"docker-mirror.example:5000"},
			"public.ecr.aws":     {"ecr-mirror.example:5000"},
			"quay.io":            {"quay-mirror.example:5000"},
			"registry.dagger.io": {"dagger-mirror.example:5000"},
		},
		MirrorHTTP:     []string{"docker-mirror.example:5000", "quay-mirror.example:5000"},
		RemoteCacheURL: "https://control.example.test/v1/engine",
	}
	first, err := buildEngineConfig(&cfg, "v1.0.0-beta.28").render()
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for i := 0; i < 20; i++ {
		next, err := buildEngineConfig(&cfg, "v1.0.0-beta.28").render()
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		if !bytes.Equal(next, first) {
			t.Fatalf("non-deterministic render:\n%s\n%s", first, next)
		}
	}
}

func TestK8sEngineConfigMapIdempotent(t *testing.T) {
	p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.Debug = true
	})

	ensureEngineSet(t, p, cs)
	ensureEngineSet(t, p, cs) // second ensure takes the update path

	want := `{"logLevel":"debug"}`
	wantKey := engineConfigKeyForVersion(testEngineVersion)
	if got := engineConfigMap(t, cs).Data[wantKey]; got != want {
		t.Errorf("configmap %s = %q, want %q", wantKey, got, want)
	}
}

// TestK8sEngineConfigMapConcurrentRetry is the regression proof for the
// fleet-wide engine ConfigMap read-modify-write: two EnsureStatefulSet calls
// for different versions race on one shared ConfigMap, and a stale
// resourceVersion must not lose the other version's key. The fake clientset
// does not simulate optimistic-concurrency conflicts, so a reactor injects one
// conflict on the first update; mutateEngineConfigMap must re-Get (picking up
// the other writer's key) and re-apply its own on the next attempt.
func TestK8sEngineConfigMapConcurrentRetry(t *testing.T) {
	p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.Debug = true
	})

	// The "other writer": a second version's key already present in the shared
	// ConfigMap. Its render must survive our version's read-modify-write.
	otherKey := engineConfigKeyForVersion("v0.21.12")
	if _, err := cs.CoreV1().ConfigMaps("dagger-kubernetes").Create(context.Background(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: engineConfigMapName, Namespace: "dagger-kubernetes"},
		Data:       map[string]string{otherKey: "other-version-config"},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("pre-create configmap: %v", err)
	}

	// Simulate a concurrent writer bumping the resourceVersion between our Get
	// and Update: the first update conflicts, later ones pass through. The CAS
	// counts injected conflicts (one), not update attempts.
	var conflicts int32
	cs.PrependReactor("update", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if atomic.CompareAndSwapInt32(&conflicts, 0, 1) {
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, engineConfigMapName, errors.New("the object has been modified; please apply your changes to the latest version and try again"))
		}
		return false, nil, nil
	})

	if err := p.EnsureStatefulSet(testEngineVersion, testEngineImage); err != nil {
		t.Fatalf("EnsureStatefulSet: %v", err)
	}
	if atomic.LoadInt32(&conflicts) != 1 {
		t.Fatalf("conflicts = %d, want exactly one injected conflict", conflicts)
	}

	data := engineConfigMap(t, cs).Data
	wantKey := engineConfigKeyForVersion(testEngineVersion)
	if data[wantKey] != `{"logLevel":"debug"}` {
		t.Errorf("own key %s = %q, want the rendered config", wantKey, data[wantKey])
	}
	if data[otherKey] != "other-version-config" {
		t.Errorf("other version's key %s = %q, want it preserved across the conflict retry", otherKey, data[otherKey])
	}
}

// engineConfigProjection returns the engine ConfigMap projection of a rendered
// StatefulSet, failing when the volume is not the expected projected shape.
func engineConfigProjection(t *testing.T, sts *appsv1.StatefulSet) *corev1.ConfigMapProjection {
	t.Helper()
	vol := volumeByName(sts, volumeEngineConfig)
	if vol == nil || vol.Projected == nil || len(vol.Projected.Sources) != 2 {
		t.Fatalf("engine-config volume = %+v, want two projected sources", vol)
	}
	cm := vol.Projected.Sources[1].ConfigMap
	if cm == nil {
		t.Fatalf("second projection = %+v, want configmap", vol.Projected.Sources[1])
	}
	return cm
}

// TestK8sEngineConfigPerVersionKey proves the regression that motivated the
// per-version ConfigMap keys: provisioning a beta.28 engine (whose render has
// remoteCache) must not change the render a 0.21.x StatefulSet projects, in
// either provision order. A shared engine.json key used to make the last
// provisioned version win, so a restarted 0.21.x pod mounted remoteCache and
// exited fatally on the unknown field.
func TestK8sEngineConfigPerVersionKey(t *testing.T) {
	const (
		oldVersion = "v0.21.12"
		newVersion = "v1.0.0-beta.28"
	)
	for _, order := range [][]string{
		{oldVersion, newVersion},
		{newVersion, oldVersion},
	} {
		t.Run(strings.Join(order, "_then_"), func(t *testing.T) {
			p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
				cfg.Debug = true
				cfg.RemoteCacheURL = "https://control.example.test/v1/engine"
			})
			for _, version := range order {
				if err := p.EnsureStatefulSet(version, "registry.dagger.io/engine:"+version); err != nil {
					t.Fatalf("EnsureStatefulSet(%s): %v", version, err)
				}
			}

			oldKey := engineConfigKeyForVersion(oldVersion)
			newKey := engineConfigKeyForVersion(newVersion)
			if oldKey == newKey {
				t.Fatalf("version keys collide: %q", oldKey)
			}

			for _, tc := range []struct {
				version string
				key     string
			}{
				{oldVersion, oldKey},
				{newVersion, newKey},
			} {
				sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(
					context.Background(), domain.StsName(tc.version), metav1.GetOptions{})
				if err != nil {
					t.Fatalf("get statefulset for %s: %v", tc.version, err)
				}
				cm := engineConfigProjection(t, sts)
				if cm.Name != engineConfigMapName {
					t.Errorf("%s projects configmap %q, want %q", tc.version, cm.Name, engineConfigMapName)
				}
				if len(cm.Items) != 1 || cm.Items[0].Key != tc.key || cm.Items[0].Path != engineConfigFileName {
					t.Errorf("%s projects %+v, want only key %q at path %q", tc.version, cm.Items, tc.key, engineConfigFileName)
				}
			}

			data := engineConfigMap(t, cs).Data
			if len(data) != 2 {
				t.Errorf("configmap keys = %v, want one key per version and no shared engine.json", sortedKeys(data))
			}
			if _, ok := data[engineConfigFileName]; ok {
				t.Errorf("configmap still carries the shared %q key", engineConfigFileName)
			}
			if bytes.Contains([]byte(data[oldKey]), []byte(`"remoteCache"`)) {
				t.Errorf("0.21 render must not carry remoteCache: %s", data[oldKey])
			}
			if !bytes.Contains([]byte(data[newKey]), []byte(`"remoteCache"`)) {
				t.Errorf("beta.28 render must carry remoteCache: %s", data[newKey])
			}
		})
	}
}

// TestEngineConfigKeyForVersion pins the sanitization: keys must be valid
// ConfigMap keys and distinct versions must never share one (a collision would
// mount the wrong render).
func TestEngineConfigKeyForVersion(t *testing.T) {
	seen := map[string]string{}
	tests := []string{
		"v0.21.12",
		"v1.0.0-beta.28",
		"v1.0.0-beta.28+856a3dac",
		"v1.0.0-beta.28-856a3dac",
		"dev",
		"latest",
		"registry.dagger.io/engine:v0.21.12",
		"",
	}
	for _, version := range tests {
		key := engineConfigKeyForVersion(version)
		if !validConfigMapKey(key) {
			t.Errorf("%q -> invalid ConfigMap key %q", version, key)
		}
		if prev, ok := seen[key]; ok {
			t.Errorf("%q and %q collide on key %q", prev, version, key)
		}
		seen[key] = version
		if again := engineConfigKeyForVersion(version); again != key {
			t.Errorf("%q not deterministic: %q != %q", version, again, key)
		}
	}
	// Readable when the version already fits the alphabet.
	if got := engineConfigKeyForVersion("v0.21.12"); got != "engine-v0.21.12.json" {
		t.Errorf("key = %q, want engine-v0.21.12.json", got)
	}
}

// validConfigMapKey mirrors the API server's ConfigMap key validation.
func validConfigMapKey(key string) bool {
	if key == "" || len(key) > 253 {
		return false
	}
	for _, r := range key {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

// TestK8sEngineConfigKeyRetained covers the retention rule: engine.json keys
// are never pruned, even after every StatefulSet for the version is gone. A
// prune would race a concurrent acquire (which writes the key before creating
// the StatefulSet) and a missing projected key leaves a pod unmountable; the
// leak is one small key per version ever provisioned.
func TestK8sEngineConfigKeyRetained(t *testing.T) {
	p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.Debug = true
		cfg.RemoteCacheURL = "https://control.example.test/v1/engine"
	})
	orgA := p.WithScope("org-a").(*K8sProvider)
	orgB := p.WithScope("org-b").(*K8sProvider)
	for _, provider := range []*K8sProvider{orgA, orgB} {
		if err := provider.EnsureStatefulSet("v0.21.12", "registry.dagger.io/engine:v0.21.12"); err != nil {
			t.Fatalf("EnsureStatefulSet: %v", err)
		}
	}

	key := engineConfigKeyForVersion("v0.21.12")
	for _, provider := range []*K8sProvider{orgA, orgB} {
		if err := provider.DeleteStatefulSet("v0.21.12"); err != nil {
			t.Fatalf("DeleteStatefulSet: %v", err)
		}
		if _, ok := engineConfigMap(t, cs).Data[key]; !ok {
			t.Fatalf("key %q pruned after DeleteStatefulSet; keys must be retained", key)
		}
	}
	if _, ok := engineConfigMap(t, cs).Data[key]; !ok {
		t.Fatalf("key %q disappeared", key)
	}
}

func TestK8sVersionIdleSinceAbsent(t *testing.T) {
	p, _ := defaultK8sProvider()
	if err := p.EnsureStatefulSet(testEngineVersion, testEngineImage); err != nil {
		t.Fatalf("EnsureStatefulSet: %v", err)
	}

	got, ok, err := p.VersionIdleSince(testEngineVersion)
	if err != nil {
		t.Fatalf("VersionIdleSince: %v", err)
	}
	if ok {
		t.Fatalf("ok = true, want false for absent annotation")
	}
	if !got.IsZero() {
		t.Fatalf("idle since = %v, want zero time", got)
	}
}

func TestK8sSetAndGetVersionIdleSince(t *testing.T) {
	p, cs := defaultK8sProvider()
	if err := p.EnsureStatefulSet(testEngineVersion, testEngineImage); err != nil {
		t.Fatalf("EnsureStatefulSet: %v", err)
	}

	stamp := time.Date(2026, 8, 21, 14, 0, 0, 0, time.FixedZone("CEST", 2*3600))
	if err := p.SetVersionIdleSince(testEngineVersion, stamp); err != nil {
		t.Fatalf("SetVersionIdleSince: %v", err)
	}

	got, ok, err := p.VersionIdleSince(testEngineVersion)
	if err != nil {
		t.Fatalf("VersionIdleSince: %v", err)
	}
	if !ok {
		t.Fatal("ok = false, want true")
	}
	want := stamp.UTC()
	if !got.Equal(want) {
		t.Fatalf("idle since = %v, want %v (UTC)", got, want)
	}

	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), domain.StsName(testEngineVersion), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}
	if got := sts.Annotations[engineIdleSinceAnnotation]; got != want.Format(time.RFC3339) {
		t.Fatalf("annotation = %q, want %q", got, want.Format(time.RFC3339))
	}
}

func TestK8sClearVersionIdleSince(t *testing.T) {
	p, cs := defaultK8sProvider()
	if err := p.EnsureStatefulSet(testEngineVersion, testEngineImage); err != nil {
		t.Fatalf("EnsureStatefulSet: %v", err)
	}

	stamp := time.Now().Add(-time.Hour)
	if err := p.SetVersionIdleSince(testEngineVersion, stamp); err != nil {
		t.Fatalf("SetVersionIdleSince: %v", err)
	}
	if err := p.SetVersionIdleSince(testEngineVersion, time.Time{}); err != nil {
		t.Fatalf("SetVersionIdleSince clear: %v", err)
	}

	got, ok, err := p.VersionIdleSince(testEngineVersion)
	if err != nil {
		t.Fatalf("VersionIdleSince: %v", err)
	}
	if ok {
		t.Fatal("ok = true, want false after clear")
	}
	if !got.IsZero() {
		t.Fatalf("idle since = %v, want zero time", got)
	}

	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), domain.StsName(testEngineVersion), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}
	if _, exists := sts.Annotations[engineIdleSinceAnnotation]; exists {
		t.Fatalf("annotation %s should be absent after clear", engineIdleSinceAnnotation)
	}
}

func TestK8sVersionIdleSinceMalformed(t *testing.T) {
	p, cs := defaultK8sProvider()
	if err := p.EnsureStatefulSet(testEngineVersion, testEngineImage); err != nil {
		t.Fatalf("EnsureStatefulSet: %v", err)
	}

	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), domain.StsName(testEngineVersion), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}
	if sts.Annotations == nil {
		sts.Annotations = map[string]string{}
	}
	sts.Annotations[engineIdleSinceAnnotation] = "not-a-time"
	if _, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Update(context.Background(), sts, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update statefulset: %v", err)
	}

	got, ok, err := p.VersionIdleSince(testEngineVersion)
	if err == nil {
		t.Fatal("VersionIdleSince = nil, want parse error")
	}
	if !ok {
		t.Fatal("ok = false, want true for malformed annotation")
	}
	if !got.IsZero() {
		t.Fatalf("idle since = %v, want zero time", got)
	}
}

func TestK8sVersionIdleSinceMissingSTS(t *testing.T) {
	p, _ := defaultK8sProvider()

	got, ok, err := p.VersionIdleSince("v9.9.9")
	if err != nil {
		t.Fatalf("VersionIdleSince: %v", err)
	}
	if ok {
		t.Fatal("ok = true, want false for missing STS")
	}
	if !got.IsZero() {
		t.Fatalf("idle since = %v, want zero time", got)
	}
}

func TestK8sSetVersionIdleSinceMissingSTSNoop(t *testing.T) {
	p, _ := defaultK8sProvider()

	if err := p.SetVersionIdleSince("v9.9.9", time.Now()); err != nil {
		t.Fatalf("SetVersionIdleSince on missing STS = %v, want nil", err)
	}
}

func TestK8sSetVersionIdleSincePreservesLabels(t *testing.T) {
	p, cs := defaultK8sProvider()
	if err := p.EnsureStatefulSet(testEngineVersion, testEngineImage); err != nil {
		t.Fatalf("EnsureStatefulSet: %v", err)
	}

	stamp := time.Now().Add(-time.Hour)
	if err := p.SetVersionIdleSince(testEngineVersion, stamp); err != nil {
		t.Fatalf("SetVersionIdleSince: %v", err)
	}
	if err := p.SetVersionIdleSince(testEngineVersion, time.Time{}); err != nil {
		t.Fatalf("SetVersionIdleSince clear: %v", err)
	}

	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), domain.StsName(testEngineVersion), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}
	if sts.Labels[engineLabelApp] != engineLabelValue {
		t.Errorf("label app = %q, want %q", sts.Labels[engineLabelApp], engineLabelValue)
	}
	if sts.Labels[engineLabelVersion] != testEngineVersion {
		t.Errorf("label version = %q, want %q", sts.Labels[engineLabelVersion], testEngineVersion)
	}
}

// TestK8sEngineCloudURLFallback proves an engine pod still gets a pinned
// DAGGER_CLOUD_URL when server.public_url is empty: it falls back to the
// remote-cache base URL so the org token is never sent to the engine's
// api.dagger.cloud default.
func TestK8sEngineCloudURLFallback(t *testing.T) {
	p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.RemoteCacheURL = "https://control.internal.example.test"
	})
	container := ensureEngineSet(t, p, cs).Spec.Template.Spec.Containers[0]
	env := envByName(container.Env, "DAGGER_CLOUD_URL")
	if env == nil || env.Value != "https://control.internal.example.test" {
		t.Fatalf("DAGGER_CLOUD_URL = %+v, want https://control.internal.example.test", env)
	}

	// No public URL and no remote-cache base: the key is left unset (no
	// pinning to a made-up host), never defaulted to api.dagger.cloud by us.
	p, cs = defaultK8sProvider()
	container = ensureEngineSet(t, p, cs).Spec.Template.Spec.Containers[0]
	if env := envByName(container.Env, "DAGGER_CLOUD_URL"); env != nil {
		t.Fatalf("DAGGER_CLOUD_URL = %+v, want absent when no base URL is configured", env)
	}
}

// TestK8sEngineCloudURL proves engine pods get DAGGER_CLOUD_URL pointing at
// this platform, so the engine's cache events (the remote cache's export
// roots) reach the supervisor instead of api.dagger.cloud. An operator's
// explicit engine_extra_env value wins.
func TestK8sEngineCloudURL(t *testing.T) {
	p, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.PublicURL = "https://dagger.example.test"
	})
	container := ensureEngineSet(t, p, cs).Spec.Template.Spec.Containers[0]
	env := envByName(container.Env, "DAGGER_CLOUD_URL")
	if env == nil || env.Value != "https://dagger.example.test" {
		t.Fatalf("DAGGER_CLOUD_URL = %+v, want https://dagger.example.test", env)
	}

	p, cs = defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.PublicURL = "https://dagger.example.test"
		cfg.ExtraEnv = map[string]string{"DAGGER_CLOUD_URL": "https://override.example.test"}
	})
	container = ensureEngineSet(t, p, cs).Spec.Template.Spec.Containers[0]
	count := 0
	for _, e := range container.Env {
		if e.Name == "DAGGER_CLOUD_URL" {
			count++
			if e.Value != "https://override.example.test" {
				t.Errorf("DAGGER_CLOUD_URL = %q, want the operator override", e.Value)
			}
		}
	}
	if count != 1 {
		t.Errorf("DAGGER_CLOUD_URL appears %d times, want 1", count)
	}
}

// TestK8sForkScopeRendersCredentialFreeFleet proves SEC-003's credential scrub
// at the pod-spec level: a fork-scoped provider renders no engine bearer token,
// no remote-cache token, no remoteCache.url in the engine config, and no engine
// token Secret — so a fork engine pod is credential-free and cannot reach the
// org cache.
func TestK8sForkScopeRendersCredentialFreeFleet(t *testing.T) {
	base, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.RemoteCacheURL = "https://cache.example.com"
		cfg.RemoteCacheToken = "shared-cache-secret"
		cfg.PublicURL = "https://supv.example.com"
	})
	p := base.WithScope(domain.ForkScope("acme")).(*K8sProvider)
	calls := 0
	p.SetEngineTokenProvider(func(context.Context, string) (string, error) {
		calls++
		return "dge_acme_bearer", nil
	})

	if err := p.EnsureStatefulSet(testEngineVersion, testEngineImage); err != nil {
		t.Fatalf("EnsureStatefulSet: %v", err)
	}

	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), p.stsName(testEngineVersion), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}
	env := sts.Spec.Template.Spec.Containers[0].Env
	for _, v := range env {
		if v.Name == "DAGGER_CLOUD_TOKEN" {
			t.Fatalf("a fork engine pod must carry no bearer credential: %+v", v)
		}
	}

	cfgMaps, err := cs.CoreV1().ConfigMaps("dagger-kubernetes").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list configmaps: %v", err)
	}
	for _, cm := range cfgMaps.Items {
		rendered := ""
		for _, v := range cm.Data {
			rendered += v
		}
		if strings.Contains(rendered, "cache.example.com") || strings.Contains(rendered, "shared-cache-secret") {
			t.Fatalf("fork engine config must not contain a remote cache: %s", rendered)
		}
	}

	secrets, err := cs.CoreV1().Secrets("dagger-kubernetes").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list secrets: %v", err)
	}
	for _, s := range secrets.Items {
		if strings.HasSuffix(s.Name, "-engine-token") {
			t.Fatalf("a fork fleet must not provision an engine token secret: %s", s.Name)
		}
	}
	if calls != 0 {
		t.Fatalf("a fork provider must never resolve an engine token, got %d lookups", calls)
	}
}

// TestK8sTrustedScopeKeepsEngineToken is the positive control: a trusted
// (non-fork) provider still injects the engine bearer token and the remote
// cache configuration.
func TestK8sTrustedScopeKeepsEngineToken(t *testing.T) {
	base, cs := defaultK8sProvider(func(cfg *K8sProviderConfig) {
		cfg.RemoteCacheURL = "https://cache.example.com"
		cfg.PublicURL = "https://supv.example.com"
	})
	p := base.WithScope("acme").(*K8sProvider)
	p.SetEngineTokenProvider(func(context.Context, string) (string, error) { return "dge_acme_bearer", nil })

	if err := p.EnsureStatefulSet(testEngineVersion, testEngineImage); err != nil {
		t.Fatalf("EnsureStatefulSet: %v", err)
	}
	sts, err := cs.AppsV1().StatefulSets("dagger-kubernetes").Get(context.Background(), p.stsName(testEngineVersion), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get statefulset: %v", err)
	}
	found := false
	for _, v := range sts.Spec.Template.Spec.Containers[0].Env {
		if v.Name == "DAGGER_CLOUD_TOKEN" && v.ValueFrom != nil && v.ValueFrom.SecretKeyRef != nil {
			found = true
		}
	}
	if !found {
		t.Fatal("a trusted engine pod must receive the engine bearer token from its Secret")
	}
}
