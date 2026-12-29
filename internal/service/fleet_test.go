package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/observ"
	"github.com/disaster/dagger-kubernetes/internal/repository"
)

func TestAcquireWithNoReplicas(t *testing.T) {
	provider := repository.NewStubProvider()
	sessions := NewStore(5 * time.Minute)

	m := NewManager(provider, sessions, ManagerConfig{
		MaxReplicasPerVersion: 3,
		MaxSessionsPerReplica: 8,
		ReplicaIdleTTL:        5 * time.Minute,
	}, observ.NewTestLogger(), observ.NewMetrics(nil))

	result, err := m.Acquire(context.Background(), "v0.21.4")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if result.PodName != "dagger-engine-v0-21-4-0" {
		t.Fatalf("expected pod-0, got %s", result.PodName)
	}
}

// recordingFleetProvider wraps StubProvider to script pending replicas and
// observe ScaleUp / WaitForReady calls.
type recordingFleetProvider struct {
	*repository.StubProvider
	replicas  []domain.Replica
	scaleUps  []int
	waitCalls []string
	waitCtx   context.Context
	waitErr   error
	ip        string
}

func (p *recordingFleetProvider) GetReplicas(version string) ([]domain.Replica, error) {
	if p.replicas != nil {
		return append([]domain.Replica(nil), p.replicas...), nil
	}
	return p.StubProvider.GetReplicas(version)
}

func (p *recordingFleetProvider) ScaleUp(version string, target int) error {
	p.scaleUps = append(p.scaleUps, target)
	return p.StubProvider.ScaleUp(version, target)
}

func (p *recordingFleetProvider) WaitForReady(ctx context.Context, version, podName string) error {
	p.waitCtx = ctx
	p.waitCalls = append(p.waitCalls, podName)
	if p.waitErr != nil {
		return p.waitErr
	}
	p.replicas = []domain.Replica{{
		Name: podName, Ordinal: 0, Version: version, PodIP: p.ip, Ready: true,
	}}
	return nil
}

func (p *recordingFleetProvider) GetReadyReplicaIP(version, podName string) (string, error) {
	if p.ip != "" {
		return p.ip, nil
	}
	return p.StubProvider.GetReadyReplicaIP(version, podName)
}

func TestAcquireForOrgWaitsForPendingReplica(t *testing.T) {
	base := repository.NewStubProvider()
	provider := &recordingFleetProvider{
		StubProvider: base,
		replicas: []domain.Replica{{
			Name: "dagger-engine-v0-21-4-0", Ordinal: 0, Version: "v0.21.4", Ready: false,
			StartedAt: time.Now().Add(-time.Minute),
		}},
		ip: "10.0.0.42",
	}
	sessions := NewStore(5 * time.Minute)
	m := NewManager(provider, sessions, ManagerConfig{
		MaxReplicasPerVersion: 3,
		MaxSessionsPerReplica: 8,
		ReplicaIdleTTL:        5 * time.Minute,
	}, observ.NewTestLogger(), observ.NewMetrics(nil))

	result, err := m.AcquireForOrg(context.Background(), "default", "v0.21.4")
	if err != nil {
		t.Fatalf("AcquireForOrg: %v", err)
	}
	if len(provider.scaleUps) != 0 {
		t.Fatalf("ScaleUp called %v, want none (pending replica must be waited on)", provider.scaleUps)
	}
	if len(provider.waitCalls) != 1 || provider.waitCalls[0] != "dagger-engine-v0-21-4-0" {
		t.Fatalf("WaitForReady calls = %v, want the pending pod", provider.waitCalls)
	}
	if result.PodName != "dagger-engine-v0-21-4-0" || result.PodIP != "10.0.0.42" {
		t.Fatalf("result = %+v, want the pending pod + IP", result)
	}
	if provider.waitCtx == nil {
		t.Fatal("WaitForReady did not receive the request context")
	}
}

func TestAcquireForOrgWaitsForOldestPendingReplica(t *testing.T) {
	base := repository.NewStubProvider()
	now := time.Now()
	provider := &recordingFleetProvider{
		StubProvider: base,
		replicas: []domain.Replica{
			{Name: "dagger-engine-v0-21-4-1", Ordinal: 1, Ready: false, StartedAt: now},
			{Name: "dagger-engine-v0-21-4-0", Ordinal: 0, Ready: false, StartedAt: now.Add(-time.Minute)},
		},
		ip: "10.0.0.7",
	}
	m := NewManager(provider, NewStore(5*time.Minute), ManagerConfig{
		MaxReplicasPerVersion: 3,
		MaxSessionsPerReplica: 8,
	}, observ.NewTestLogger(), observ.NewMetrics(nil))

	result, err := m.AcquireForOrg(context.Background(), "", "v0.21.4")
	if err != nil {
		t.Fatalf("AcquireForOrg: %v", err)
	}
	if result.PodName != "dagger-engine-v0-21-4-0" {
		t.Fatalf("PodName = %q, want the oldest pending pod", result.PodName)
	}
	if len(provider.scaleUps) != 0 {
		t.Fatalf("ScaleUp called %v, want none", provider.scaleUps)
	}
}

func TestAcquireForOrgCapacityErrorWrapsSentinel(t *testing.T) {
	base := repository.NewStubProvider()
	provider := &recordingFleetProvider{
		StubProvider: base,
		replicas: []domain.Replica{
			{Name: "dagger-engine-v0-21-4-0", Ordinal: 0, Ready: true},
			{Name: "dagger-engine-v0-21-4-1", Ordinal: 1, Ready: true},
		},
	}
	m := NewManager(provider, NewStore(5*time.Minute), ManagerConfig{
		MaxReplicasPerVersion: 2,
		MaxSessionsPerReplica: 0,
	}, observ.NewTestLogger(), observ.NewMetrics(nil))

	_, err := m.AcquireForOrg(context.Background(), "", "v0.21.4")
	if !errors.Is(err, domain.ErrEngineCapacity) {
		t.Fatalf("error = %v, want ErrEngineCapacity", err)
	}
}

func TestAcquireForOrgPropagatesWaitError(t *testing.T) {
	base := repository.NewStubProvider()
	provider := &recordingFleetProvider{
		StubProvider: base,
		replicas:     []domain.Replica{},
		waitErr:      fmt.Errorf("%w: synthetic timeout", domain.ErrEngineProvisionTimeout),
	}
	m := NewManager(provider, NewStore(5*time.Minute), ManagerConfig{
		MaxReplicasPerVersion: 3,
		MaxSessionsPerReplica: 8,
	}, observ.NewTestLogger(), observ.NewMetrics(nil))

	_, err := m.AcquireForOrg(context.Background(), "", "v0.21.4")
	if !errors.Is(err, domain.ErrEngineProvisionTimeout) {
		t.Fatalf("error = %v, want ErrEngineProvisionTimeout through AcquireForOrg", err)
	}
}

func TestAcquireLeastPinned(t *testing.T) {
	provider := repository.NewStubProvider()
	sessions := NewStore(5 * time.Minute)

	m := NewManager(provider, sessions, ManagerConfig{
		MaxReplicasPerVersion: 3,
		MaxSessionsPerReplica: 8,
		ReplicaIdleTTL:        5 * time.Minute,
	}, observ.NewTestLogger(), observ.NewMetrics(nil))

	provider.EnsureStatefulSet("v0.21.4", "registry.dagger.io/engine:v0.21.4")
	provider.ScaleUp("v0.21.4", 2)

	sessions.Register("", "fp1", "v0.21.4", "dagger-engine-v0-21-4-0", "inst-1", "trace-1", "")

	result, err := m.Acquire(context.Background(), "v0.21.4")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if result.PodName != "dagger-engine-v0-21-4-1" {
		t.Fatalf("expected pod-1 (least pinned), got %s", result.PodName)
	}
}

func TestAcquireAtCapacity(t *testing.T) {
	provider := repository.NewStubProvider()
	sessions := NewStore(5 * time.Minute)

	m := NewManager(provider, sessions, ManagerConfig{
		MaxReplicasPerVersion: 2,
		MaxSessionsPerReplica: 1,
		ReplicaIdleTTL:        5 * time.Minute,
	}, observ.NewTestLogger(), observ.NewMetrics(nil))

	provider.EnsureStatefulSet("v0.21.4", "")
	provider.ScaleUp("v0.21.4", 2)
	sessions.Register("", "fp1", "v0.21.4", "dagger-engine-v0-21-4-0", "inst-1", "trace-1", "")
	sessions.Register("", "fp2", "v0.21.4", "dagger-engine-v0-21-4-1", "inst-2", "trace-2", "")

	_, err := m.Acquire(context.Background(), "v0.21.4")
	if err == nil {
		t.Fatal("expected at-capacity error")
	}
}

func TestAcquireMultipleVersions(t *testing.T) {
	provider := repository.NewStubProvider()
	sessions := NewStore(5 * time.Minute)

	m := NewManager(provider, sessions, ManagerConfig{
		MaxReplicasPerVersion: 3,
		MaxSessionsPerReplica: 8,
		ReplicaIdleTTL:        5 * time.Minute,
	}, observ.NewTestLogger(), observ.NewMetrics(nil))

	// Acquire for v0.21.4 (no existing replicas → creates first)
	result1, err := m.Acquire(context.Background(), "v0.21.4")
	if err != nil {
		t.Fatalf("Acquire v0.21.4: %v", err)
	}
	if result1.PodName != "dagger-engine-v0-21-4-0" {
		t.Fatalf("expected pod-0, got %s", result1.PodName)
	}

	// Acquire for v0.22.0 (different version → separate statefulset)
	result2, err := m.Acquire(context.Background(), "v0.22.0")
	if err != nil {
		t.Fatalf("Acquire v0.22.0: %v", err)
	}
	if result2.PodName != "dagger-engine-v0-22-0-0" {
		t.Fatalf("expected pod-0 for v0.22.0, got %s", result2.PodName)
	}

	// Acquire again for v0.21.4 (should use existing replica)
	result3, err := m.Acquire(context.Background(), "v0.21.4")
	if err != nil {
		t.Fatalf("Acquire v0.21.4 again: %v", err)
	}
	if result3.PodName != "dagger-engine-v0-21-4-0" {
		t.Fatalf("expected existing pod-0, got %s", result3.PodName)
	}

	// Fill up sessions on v0.21.4 pod-0 to max (maxSessionsPerReplica=8)
	for i := 0; i < 8; i++ {
		sessions.Register("", fmt.Sprintf("fp-fill-%d", i), "v0.21.4", "dagger-engine-v0-21-4-0", fmt.Sprintf("inst-fill-%d", i), fmt.Sprintf("trace-fill-%d", i), "")
	}

	// Next acquire should scale up a new replica (pod-1)
	result4, err := m.Acquire(context.Background(), "v0.21.4")
	if err != nil {
		t.Fatalf("Acquire after filling: %v", err)
	}
	if result4.PodName != "dagger-engine-v0-21-4-1" {
		t.Fatalf("expected new pod-1, got %s", result4.PodName)
	}

	// Fill pod-1 too
	for i := 0; i < 8; i++ {
		sessions.Register("", fmt.Sprintf("fp-fill2-%d", i), "v0.21.4", "dagger-engine-v0-21-4-1", fmt.Sprintf("inst-fill2-%d", i), fmt.Sprintf("trace-fill2-%d", i), "")
	}

	// Next acquire should scale up pod-2
	result5, err := m.Acquire(context.Background(), "v0.21.4")
	if err != nil {
		t.Fatalf("Acquire after filling second: %v", err)
	}
	if result5.PodName != "dagger-engine-v0-21-4-2" {
		t.Fatalf("expected new pod-2, got %s", result5.PodName)
	}
}

func TestSweepScaleDown(t *testing.T) {
	provider := repository.NewStubProvider()
	sessions := NewStore(5 * time.Minute)

	m := NewManager(provider, sessions, ManagerConfig{
		MaxReplicasPerVersion: 3,
		MaxSessionsPerReplica: 8,
		ReplicaIdleTTL:        0,
	}, observ.NewTestLogger(), observ.NewMetrics(nil))

	provider.EnsureStatefulSet("v0.21.4", "")
	provider.ScaleUp("v0.21.4", 2)

	if err := m.Sweep(context.Background()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	replicas, _ := provider.GetReplicas("v0.21.4")
	if len(replicas) != 1 {
		t.Fatalf("expected 1 replica after first sweep (one removed), got %d", len(replicas))
	}

	if err := m.Sweep(context.Background()); err != nil {
		t.Fatalf("Sweep 2: %v", err)
	}

	replicas, _ = provider.GetReplicas("v0.21.4")
	if len(replicas) != 0 {
		t.Fatalf("expected 0 replicas after second sweep, got %d", len(replicas))
	}
}

// TestIdleScaleDownSkipsActiveSessions locks in the "never suspend a replica
// with a live session" guard (changelog 0.21.9, entry 21; ADR-061 V2). Idle
// time alone is never sufficient: a pinned session — at any count up to
// MaxSessionsPerReplica — blocks the scale-down of its replica.
func TestIdleScaleDownSkipsActiveSessions(t *testing.T) {
	cases := []struct {
		name         string
		pinned       int
		wantReplicas int
	}{
		{name: "one active session blocks scale-down", pinned: 1, wantReplicas: 1},
		{name: "full replica of sessions blocks scale-down", pinned: 8, wantReplicas: 1},
		{name: "no sessions scales down", pinned: 0, wantReplicas: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := repository.NewStubProvider()
			sessions := NewStore(5 * time.Minute)
			m := NewManager(provider, sessions, ManagerConfig{
				MaxReplicasPerVersion: 3,
				MaxSessionsPerReplica: 8,
				ReplicaIdleTTL:        0,
			}, observ.NewTestLogger(), observ.NewMetrics(nil))

			provider.EnsureStatefulSet("v0.21.8", "")
			if err := provider.ScaleUp("v0.21.8", 1); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < tc.pinned; i++ {
				sessions.Register("", fmt.Sprintf("fp-%d", i), "v0.21.8", "dagger-engine-v0-21-8-0", fmt.Sprintf("inst-%d", i), fmt.Sprintf("trace-%d", i), "")
			}
			if err := m.Sweep(context.Background()); err != nil {
				t.Fatalf("Sweep: %v", err)
			}
			replicas, err := provider.GetReplicas("v0.21.8")
			if err != nil {
				t.Fatal(err)
			}
			if len(replicas) != tc.wantReplicas {
				t.Fatalf("replicas after sweep = %d, want %d", len(replicas), tc.wantReplicas)
			}
			if tc.pinned > 0 && replicas[0].Name != "dagger-engine-v0-21-8-0" {
				t.Fatalf("wrong replica survived: %+v", replicas)
			}
		})
	}
}

func TestAllFleetInfoEmptyReturnsEmptySlice(t *testing.T) {
	provider := repository.NewStubProvider()
	sessions := NewStore(5 * time.Minute)

	m := NewManager(provider, sessions, ManagerConfig{
		MaxReplicasPerVersion: 3,
		MaxSessionsPerReplica: 8,
		ReplicaIdleTTL:        5 * time.Minute,
	}, observ.NewTestLogger(), observ.NewMetrics(nil))

	infos, err := m.AllFleetInfo()
	if err != nil {
		t.Fatalf("AllFleetInfo: %v", err)
	}
	if infos == nil {
		t.Fatal("infos must not be nil (JSON must marshal to [], not null)")
	}
	if len(infos) != 0 {
		t.Fatalf("expected empty slice, got %d entries", len(infos))
	}

	raw, err := json.Marshal(infos)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(raw) != "[]" {
		t.Fatalf("empty fleet must marshal to [], got %s", string(raw))
	}
}

func TestAllFleetInfoJSONTags(t *testing.T) {
	provider := repository.NewStubProvider()
	sessions := NewStore(5 * time.Minute)

	m := NewManager(provider, sessions, ManagerConfig{
		MaxReplicasPerVersion: 3,
		MaxSessionsPerReplica: 8,
		ReplicaIdleTTL:        5 * time.Minute,
	}, observ.NewTestLogger(), observ.NewMetrics(nil))

	ctx := context.Background()
	_, err := m.Acquire(ctx, "v0.21.4")
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	infos, err := m.AllFleetInfo()
	if err != nil {
		t.Fatalf("AllFleetInfo: %v", err)
	}
	if len(infos) != 1 {
		t.Fatalf("expected 1 version, got %d", len(infos))
	}

	raw, err := json.Marshal(infos)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var decoded []map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(decoded) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(decoded))
	}

	info := decoded[0]

	// Assert camelCase keys exist.
	for _, key := range []string{"version", "stsName", "replicas", "readyReplicas", "ordinals"} {
		if _, ok := info[key]; !ok {
			t.Errorf("missing key %q in %s", key, string(raw))
		}
	}

	// Assert PascalCase keys are absent.
	for _, key := range []string{"Version", "STSName", "Replicas", "ReadyReplicas", "Ordinals"} {
		if _, ok := info[key]; ok {
			t.Errorf("PascalCase key %q should be absent in %s", key, string(raw))
		}
	}

	// Assert nested replica keys.
	ordinals, ok := info["ordinals"].([]any)
	if !ok || len(ordinals) == 0 {
		t.Fatal("expected non-empty ordinals array")
	}
	replica := ordinals[0].(map[string]any)
	for _, key := range []string{"name", "ordinal", "version", "podIP", "ready", "startedAt", "pinnedSessions"} {
		if _, ok := replica[key]; !ok {
			t.Errorf("missing replica key %q in %s", key, string(raw))
		}
	}
	for _, key := range []string{"Name", "Ordinal", "PodIP", "Ready", "StartedAt", "PinnedSessions"} {
		if _, ok := replica[key]; ok {
			t.Errorf("PascalCase replica key %q should be absent in %s", key, string(raw))
		}
	}
}

// newGCManager builds a Manager wired for idle-version GC testing with the
// given version_retention.
func newGCManager(t *testing.T, provider domain.FleetProvider, sessions *Store, retention time.Duration) *Manager {
	t.Helper()
	return NewManager(provider, sessions, ManagerConfig{
		MaxReplicasPerVersion: 3,
		MaxSessionsPerReplica: 8,
		ReplicaIdleTTL:        5 * time.Minute,
		VersionRetention:      retention,
	}, observ.NewTestLogger(), observ.NewMetrics(nil))
}

func TestSweepGCDisabled(t *testing.T) {
	provider := repository.NewStubProvider()
	sessions := NewStore(5 * time.Minute)

	m := newGCManager(t, provider, sessions, 0)

	if err := provider.EnsureStatefulSet("v0.21.4", ""); err != nil {
		t.Fatalf("EnsureStatefulSet: %v", err)
	}

	if err := m.Sweep(context.Background()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if _, ok, err := provider.VersionIdleSince("v0.21.4"); err != nil {
		t.Fatalf("VersionIdleSince: %v", err)
	} else if ok {
		t.Fatal("idle-since should not be stamped when GC is disabled")
	}

	versions, err := provider.AllVersions()
	if err != nil {
		t.Fatalf("AllVersions: %v", err)
	}
	if len(versions) != 1 || versions[0] != "v0.21.4" {
		t.Fatalf("versions = %v, want [v0.21.4]", versions)
	}
}

// TestSweepGCDisabledActiveVersionKeepsIdleSince guards the semantics-table §1
// rule "version_retention <= 0 ⇒ no idle-since reads/writes": an active version
// (replicas > 0) must NOT have its idle-since annotation cleared when GC is
// disabled.
func TestSweepGCDisabledActiveVersionKeepsIdleSince(t *testing.T) {
	provider := repository.NewStubProvider()
	sessions := NewStore(5 * time.Minute)

	m := newGCManager(t, provider, sessions, 0)

	if err := provider.EnsureStatefulSet("v0.21.4", ""); err != nil {
		t.Fatalf("EnsureStatefulSet: %v", err)
	}
	stamp := time.Now().Add(-time.Hour)
	if err := provider.SetVersionIdleSince("v0.21.4", stamp); err != nil {
		t.Fatalf("SetVersionIdleSince: %v", err)
	}
	if err := provider.ScaleUp("v0.21.4", 1); err != nil {
		t.Fatalf("ScaleUp: %v", err)
	}

	if err := m.Sweep(context.Background()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	got, ok, err := provider.VersionIdleSince("v0.21.4")
	if err != nil {
		t.Fatalf("VersionIdleSince: %v", err)
	}
	if !ok {
		t.Fatal("idle-since should be preserved (not cleared) when GC is disabled")
	}
	if !got.Equal(stamp) {
		t.Fatalf("idle-since = %v, want %v (unchanged)", got, stamp)
	}
}

func TestSweepGCStampsFirstThenDeletes(t *testing.T) {
	provider := repository.NewStubProvider()
	sessions := NewStore(5 * time.Minute)

	m := newGCManager(t, provider, sessions, 30*time.Minute)

	if err := provider.EnsureStatefulSet("v0.21.4", ""); err != nil {
		t.Fatalf("EnsureStatefulSet: %v", err)
	}

	// First sweep: no idle-since yet -> stamp, do not delete.
	if err := m.Sweep(context.Background()); err != nil {
		t.Fatalf("Sweep 1: %v", err)
	}
	if _, ok, err := provider.VersionIdleSince("v0.21.4"); err != nil {
		t.Fatalf("VersionIdleSince: %v", err)
	} else if !ok {
		t.Fatal("idle-since should be stamped on first idle observation")
	}
	versions, err := provider.AllVersions()
	if err != nil {
		t.Fatalf("AllVersions: %v", err)
	}
	if len(versions) != 1 {
		t.Fatalf("versions = %v, want 1 (still present after stamp)", versions)
	}

	// Second sweep with a fresh stamp: retention not yet elapsed -> no-op.
	if err := m.Sweep(context.Background()); err != nil {
		t.Fatalf("Sweep 2 (waiting): %v", err)
	}
	if _, ok, err := provider.VersionIdleSince("v0.21.4"); err != nil {
		t.Fatalf("VersionIdleSince after waiting sweep: %v", err)
	} else if !ok {
		t.Fatal("idle-since should still be stamped while retention is pending")
	}
	versions, err = provider.AllVersions()
	if err != nil {
		t.Fatalf("AllVersions after waiting sweep: %v", err)
	}
	if len(versions) != 1 {
		t.Fatalf("versions = %v, want 1 (still waiting)", versions)
	}

	// Backdate the idle-since beyond retention, then sweep -> delete.
	if err := provider.SetVersionIdleSince("v0.21.4", time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("SetVersionIdleSince: %v", err)
	}
	if err := m.Sweep(context.Background()); err != nil {
		t.Fatalf("Sweep 3: %v", err)
	}

	versions, err = provider.AllVersions()
	if err != nil {
		t.Fatalf("AllVersions after GC: %v", err)
	}
	if len(versions) != 0 {
		t.Fatalf("versions = %v, want empty after GC", versions)
	}
	replicas, _ := provider.GetReplicas("v0.21.4")
	if len(replicas) != 0 {
		t.Fatalf("replicas = %d, want 0", len(replicas))
	}
}

func TestSweepGCSkipsWhenPinnedSessionsExist(t *testing.T) {
	provider := repository.NewStubProvider()
	sessions := NewStore(5 * time.Minute)

	m := newGCManager(t, provider, sessions, 30*time.Minute)

	if err := provider.EnsureStatefulSet("v0.21.4", ""); err != nil {
		t.Fatalf("EnsureStatefulSet: %v", err)
	}
	if err := provider.SetVersionIdleSince("v0.21.4", time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("SetVersionIdleSince: %v", err)
	}
	sessions.Register("", "fp", "v0.21.4", "pod-0", "inst-1", "trace-1", "")

	if err := m.Sweep(context.Background()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	versions, err := provider.AllVersions()
	if err != nil {
		t.Fatalf("AllVersions: %v", err)
	}
	if len(versions) != 1 {
		t.Fatalf("versions = %v, want 1 (pinned sessions protect version)", versions)
	}
	if _, ok, err := provider.VersionIdleSince("v0.21.4"); err != nil {
		t.Fatalf("VersionIdleSince: %v", err)
	} else if ok {
		t.Fatal("idle-since should be cleared while pinned sessions exist")
	}
}

func TestSweepGCClearsIdleSinceWhenActive(t *testing.T) {
	provider := repository.NewStubProvider()
	sessions := NewStore(5 * time.Minute)

	m := newGCManager(t, provider, sessions, 30*time.Minute)

	if err := provider.EnsureStatefulSet("v0.21.4", ""); err != nil {
		t.Fatalf("EnsureStatefulSet: %v", err)
	}
	if err := provider.SetVersionIdleSince("v0.21.4", time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("SetVersionIdleSince: %v", err)
	}
	if err := provider.ScaleUp("v0.21.4", 1); err != nil {
		t.Fatalf("ScaleUp: %v", err)
	}

	if err := m.Sweep(context.Background()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	versions, err := provider.AllVersions()
	if err != nil {
		t.Fatalf("AllVersions: %v", err)
	}
	if len(versions) != 1 {
		t.Fatalf("versions = %v, want 1 (active version not deleted)", versions)
	}
	if _, ok, err := provider.VersionIdleSince("v0.21.4"); err != nil {
		t.Fatalf("VersionIdleSince: %v", err)
	} else if ok {
		t.Fatal("idle-since should be cleared once the version is active again")
	}
}

type malformedIdleProvider struct {
	*repository.StubProvider
	setCalls int
	lastSet  time.Time
}

func (p *malformedIdleProvider) VersionIdleSince(string) (time.Time, bool, error) {
	return time.Time{}, true, errors.New("parse idle-since annotation: bad value")
}

func (p *malformedIdleProvider) SetVersionIdleSince(version string, idleSince time.Time) error {
	p.setCalls++
	p.lastSet = idleSince
	return p.StubProvider.SetVersionIdleSince(version, idleSince)
}

func TestSweepGCMalformedAnnotationResets(t *testing.T) {
	provider := &malformedIdleProvider{StubProvider: repository.NewStubProvider()}
	sessions := NewStore(5 * time.Minute)

	m := newGCManager(t, provider, sessions, 30*time.Minute)

	if err := provider.EnsureStatefulSet("v0.21.4", ""); err != nil {
		t.Fatalf("EnsureStatefulSet: %v", err)
	}

	if err := m.Sweep(context.Background()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	versions, err := provider.AllVersions()
	if err != nil {
		t.Fatalf("AllVersions: %v", err)
	}
	if len(versions) != 1 {
		t.Fatalf("versions = %v, want 1 (no delete on malformed annotation)", versions)
	}
	if provider.setCalls == 0 {
		t.Fatal("SetVersionIdleSince should have been called to reset the malformed annotation")
	}
	if provider.lastSet.IsZero() {
		t.Fatal("SetVersionIdleSince should have been called with a non-zero time")
	}
}

type recordingProvider struct {
	*repository.StubProvider
	calls []string
}

func (p *recordingProvider) DeleteService(version string) error {
	p.calls = append(p.calls, "DeleteService")
	return p.StubProvider.DeleteService(version)
}

func (p *recordingProvider) DeleteStatefulSet(version string) error {
	p.calls = append(p.calls, "DeleteStatefulSet")
	return p.StubProvider.DeleteStatefulSet(version)
}

// newPerOrgManager builds a Manager in per_org isolation mode.
func newPerOrgManager(t *testing.T, provider domain.FleetProvider, sessions *Store, retention time.Duration) *Manager {
	t.Helper()
	return NewManager(provider, sessions, ManagerConfig{
		MaxReplicasPerVersion: 3,
		MaxSessionsPerReplica: 8,
		ReplicaIdleTTL:        0,
		VersionRetention:      retention,
		Isolation:             "per_org",
	}, observ.NewTestLogger(), observ.NewMetrics(nil))
}

// TestPerOrgAcquireNames verifies per_org provisioning creates the org-scoped
// StatefulSet/pod names.
func TestPerOrgAcquireNames(t *testing.T) {
	provider := repository.NewStubProvider()
	sessions := NewStore(5 * time.Minute)
	m := newPerOrgManager(t, provider, sessions, 0)

	result, err := m.AcquireForOrg(context.Background(), "default", "v0.21.8")
	if err != nil {
		t.Fatalf("AcquireForOrg: %v", err)
	}
	if result.PodName != "dagger-engine-default-v0-21-8-0" {
		t.Fatalf("pod = %q, want dagger-engine-default-v0-21-8-0", result.PodName)
	}
	infos, err := m.AllFleetInfo()
	if err != nil {
		t.Fatalf("AllFleetInfo: %v", err)
	}
	if len(infos) != 1 {
		t.Fatalf("infos = %d, want 1", len(infos))
	}
	if infos[0].STSName != "dagger-engine-default-v0-21-8" || infos[0].Org != "default" {
		t.Fatalf("info = %+v, want org-scoped STS name", infos[0])
	}
}

// TestPerOrgSweepScalesDownScopedFleet mirrors the exact cmd/api/main.go call
// path (unscoped Sweep) and asserts the per-org StatefulSet is addressed by its
// real name, not the unscoped one.
func TestPerOrgSweepScalesDownScopedFleet(t *testing.T) {
	provider := repository.NewStubProvider()
	sessions := NewStore(5 * time.Minute)
	m := newPerOrgManager(t, provider, sessions, 0)

	if _, err := m.AcquireForOrg(context.Background(), "default", "v0.21.8"); err != nil {
		t.Fatalf("AcquireForOrg: %v", err)
	}
	// Scale up a second replica so the sweep has something to remove.
	scoped := provider.WithScope("default")
	if err := scoped.ScaleUp("v0.21.8", 2); err != nil {
		t.Fatalf("ScaleUp: %v", err)
	}

	if err := m.Sweep(context.Background()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	replicas, _ := scoped.GetReplicas("v0.21.8")
	if len(replicas) != 1 {
		t.Fatalf("scoped replicas = %d, want 1 after one sweep", len(replicas))
	}
	// The unscoped provider must see nothing (no shared fleet for this version).
	unscoped, _ := provider.GetReplicas("v0.21.8")
	if len(unscoped) != 0 {
		t.Fatalf("unscoped replicas = %d, want 0 (no shared fleet)", len(unscoped))
	}
}

// TestPerOrgSweepGCDeletesScopedFleet verifies idle GC deletes the org-scoped
// fleet once version_retention elapses.
func TestPerOrgSweepGCDeletesScopedFleet(t *testing.T) {
	provider := repository.NewStubProvider()
	sessions := NewStore(5 * time.Minute)
	m := newPerOrgManager(t, provider, sessions, 30*time.Minute)
	scoped := provider.WithScope("default")

	if err := scoped.EnsureStatefulSet("v0.21.8", ""); err != nil {
		t.Fatalf("EnsureStatefulSet: %v", err)
	}
	// First sweep stamps idle-since; backdate past retention; second deletes.
	if err := m.Sweep(context.Background()); err != nil {
		t.Fatalf("Sweep 1: %v", err)
	}
	if _, ok, _ := scoped.VersionIdleSince("v0.21.8"); !ok {
		t.Fatal("idle-since should be stamped on first idle sweep")
	}
	if err := scoped.SetVersionIdleSince("v0.21.8", time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("SetVersionIdleSince: %v", err)
	}
	if err := m.Sweep(context.Background()); err != nil {
		t.Fatalf("Sweep 2: %v", err)
	}
	versions, _ := scoped.AllVersions()
	if len(versions) != 0 {
		t.Fatalf("scoped versions = %v, want empty after GC", versions)
	}
}

// TestPerOrgSweepMultiOrgPinnedOnlyBlocksItsOwnOrg verifies an active session in
// one org does not block idle GC of another org's fleet.
func TestPerOrgSweepMultiOrgPinnedOnlyBlocksItsOwnOrg(t *testing.T) {
	provider := repository.NewStubProvider()
	sessions := NewStore(5 * time.Minute)
	m := newPerOrgManager(t, provider, sessions, time.Hour)

	defaultScoped := provider.WithScope("default")
	acmeScoped := provider.WithScope("acme")
	if err := defaultScoped.EnsureStatefulSet("v0.21.8", ""); err != nil {
		t.Fatalf("EnsureStatefulSet default: %v", err)
	}
	if err := acmeScoped.EnsureStatefulSet("v0.21.8", ""); err != nil {
		t.Fatalf("EnsureStatefulSet acme: %v", err)
	}

	// Pin a session in acme; default stays idle.
	sessions.Register("", "fp-acme", "v0.21.8", "dagger-engine-acme-v0-21-8-0", "inst", "trace", "")

	// Stamp default idle beyond retention, then sweep.
	if err := defaultScoped.SetVersionIdleSince("v0.21.8", time.Now().Add(-2*time.Hour)); err != nil {
		t.Fatalf("SetVersionIdleSince default: %v", err)
	}
	if err := m.Sweep(context.Background()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	// default has no pinned sessions -> GC'd.
	defaultVersions, _ := defaultScoped.AllVersions()
	if len(defaultVersions) != 0 {
		t.Fatalf("default versions = %v, want empty (idle, no pinned sessions)", defaultVersions)
	}
	// acme is pinned -> retained.
	acmeVersions, _ := acmeScoped.AllVersions()
	if len(acmeVersions) != 1 {
		t.Fatalf("acme versions = %v, want 1 (pinned session protects)", acmeVersions)
	}
}

func TestSweepGCDeletesServiceThenStatefulSet(t *testing.T) {
	provider := &recordingProvider{StubProvider: repository.NewStubProvider()}
	sessions := NewStore(5 * time.Minute)

	m := newGCManager(t, provider, sessions, 30*time.Minute)

	if err := provider.EnsureStatefulSet("v0.21.4", ""); err != nil {
		t.Fatalf("EnsureStatefulSet: %v", err)
	}
	if err := provider.SetVersionIdleSince("v0.21.4", time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("SetVersionIdleSince: %v", err)
	}

	if err := m.Sweep(context.Background()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	if len(provider.calls) != 2 || provider.calls[0] != "DeleteService" || provider.calls[1] != "DeleteStatefulSet" {
		t.Fatalf("calls = %v, want [DeleteService DeleteStatefulSet]", provider.calls)
	}
}

// TestSweepForOrgAggregatesErrors verifies per-version sweep failures are
// logged and returned as a joined error instead of being swallowed.
func TestSweepForOrgAggregatesErrors(t *testing.T) {
	boomA := errors.New("boom-a")
	boomB := errors.New("boom-b")
	provider := &stubFleetProvider{
		versions:    []string{"v0.21.4", "v0.22.0", "v0.23.0"},
		replicasErr: map[string]error{"v0.21.4": boomA, "v0.22.0": boomB},
	}
	m := NewManager(provider, NewStore(5*time.Minute), ManagerConfig{}, observ.NewTestLogger(), observ.NewMetrics(nil))

	err := m.SweepForOrg(context.Background(), "")
	if err == nil {
		t.Fatal("SweepForOrg = nil error, want joined error")
	}
	if !errors.Is(err, boomA) || !errors.Is(err, boomB) {
		t.Fatalf("SweepForOrg error = %v, want it to wrap both boom-a and boom-b", err)
	}
}

// TestSweepForOrgNoErrorsReturnsNil verifies a clean sweep still returns nil.
func TestSweepForOrgNoErrorsReturnsNil(t *testing.T) {
	provider := &stubFleetProvider{
		versions: []string{"v0.21.4"},
		replicas: map[string][]domain.Replica{"v0.21.4": {}},
	}
	m := NewManager(provider, NewStore(5*time.Minute), ManagerConfig{}, observ.NewTestLogger(), observ.NewMetrics(nil))
	if err := m.SweepForOrg(context.Background(), ""); err != nil {
		t.Fatalf("SweepForOrg = %v, want nil", err)
	}
}

// TestAcquireForScopeForkUsesForkFleet proves SEC-003's fleet split: a fork run
// credential provisions onto the dedicated fork scope only, while the quota and
// session accounting keep using the real organization ID.
func TestAcquireForScopeForkUsesForkFleet(t *testing.T) {
	provider := repository.NewStubProvider()
	sessions := NewStore(5 * time.Minute)

	var quotaOrgs []string
	m := NewManager(provider, sessions, ManagerConfig{
		MaxReplicasPerVersion: 3,
		MaxSessionsPerReplica: 8,
		ReplicaIdleTTL:        5 * time.Minute,
		Isolation:             "per_org",
	}, observ.NewTestLogger(), observ.NewMetrics(nil)).
		WithEngineQuota(func(_ context.Context, orgID string) (int64, error) {
			quotaOrgs = append(quotaOrgs, orgID)
			return 0, nil
		})

	const orgID = "org-0123456789abcdef"
	const version = "v0.21.4"

	result, err := m.AcquireForScope(context.Background(), orgID, version, true)
	if err != nil {
		t.Fatalf("AcquireForScope(fork): %v", err)
	}
	if !strings.HasPrefix(result.PodName, domain.EnginePodName(domain.ForkScope(orgID), version, 0)) {
		t.Fatalf("fork acquire returned pod %q, want the fork fleet pod name", result.PodName)
	}

	scopes, err := provider.AllScopes()
	if err != nil {
		t.Fatalf("AllScopes: %v", err)
	}
	if len(scopes) != 1 {
		t.Fatalf("scopes = %+v, want exactly the fork scope", scopes)
	}
	if scopes[0].OrgID != domain.ForkScope(orgID) {
		t.Fatalf("fork acquire provisioned scope %q, want %q", scopes[0].OrgID, domain.ForkScope(orgID))
	}
	if parsed, fork := domain.ParseForkScope(scopes[0].OrgID); !fork || parsed != orgID {
		t.Fatalf("fork scope %q must parse back to org %q", scopes[0].OrgID, orgID)
	}
	if len(quotaOrgs) != 1 || quotaOrgs[0] != orgID {
		t.Fatalf("engine quota must be evaluated against the real org, got %v", quotaOrgs)
	}

	// A trusted acquire must not reuse the fork fleet.
	trusted, err := m.AcquireForScope(context.Background(), orgID, version, false)
	if err != nil {
		t.Fatalf("AcquireForScope(trusted): %v", err)
	}
	if !strings.HasPrefix(trusted.PodName, domain.EnginePodName(orgID, version, 0)) {
		t.Fatalf("trusted acquire returned pod %q, want the trusted fleet pod name", trusted.PodName)
	}
	scopes, err = provider.AllScopes()
	if err != nil {
		t.Fatalf("AllScopes: %v", err)
	}
	if len(scopes) != 2 {
		t.Fatalf("scopes = %+v, want the fork and trusted scopes", scopes)
	}
}

// TestAcquireForScopeForkNeverSharesTheTrustedFleet proves a fork acquire stays
// on a dedicated fork StatefulSet even when fleet.isolation is "shared": fork
// pods are credential-free, so they must never join the trusted shared fleet.
func TestAcquireForScopeForkNeverSharesTheTrustedFleet(t *testing.T) {
	provider := repository.NewStubProvider()
	m := NewManager(provider, NewStore(5*time.Minute), ManagerConfig{
		MaxReplicasPerVersion: 3,
		MaxSessionsPerReplica: 8,
		ReplicaIdleTTL:        5 * time.Minute,
		Isolation:             "shared",
	}, observ.NewTestLogger(), observ.NewMetrics(nil))

	const orgID = "org-0123456789abcdef"
	const version = "v0.21.4"

	if _, err := m.AcquireForScope(context.Background(), orgID, version, true); err != nil {
		t.Fatalf("AcquireForScope(fork): %v", err)
	}
	scopes, err := provider.AllScopes()
	if err != nil {
		t.Fatalf("AllScopes: %v", err)
	}
	if len(scopes) != 1 || scopes[0].OrgID != domain.ForkScope(orgID) {
		t.Fatalf("scopes = %+v, want the dedicated fork scope %q", scopes, domain.ForkScope(orgID))
	}

	if _, err := m.AcquireForScope(context.Background(), orgID, version, false); err != nil {
		t.Fatalf("AcquireForScope(trusted): %v", err)
	}
	scopes, err = provider.AllScopes()
	if err != nil {
		t.Fatalf("AllScopes: %v", err)
	}
	if len(scopes) != 2 {
		t.Fatalf("scopes = %+v, want the trusted shared scope plus the fork scope", scopes)
	}
}

// TestAcquireForScopeSharedIsolationQuotaAccounting pins the quota accounting
// split (plan §6.2): under fleet.isolation=shared a TRUSTED acquire keeps its
// pre-existing behavior and consults the engine quota with the effective
// (isolation-collapsed, i.e. "") org, while a FORK acquire is charged to the
// real organization that owns the PR.
func TestAcquireForScopeSharedIsolationQuotaAccounting(t *testing.T) {
	provider := repository.NewStubProvider()
	sessions := NewStore(5 * time.Minute)

	var quotaOrgs []string
	m := NewManager(provider, sessions, ManagerConfig{
		MaxReplicasPerVersion: 3,
		MaxSessionsPerReplica: 8,
		ReplicaIdleTTL:        5 * time.Minute,
		Isolation:             "shared",
	}, observ.NewTestLogger(), observ.NewMetrics(nil)).
		WithEngineQuota(func(_ context.Context, orgID string) (int64, error) {
			quotaOrgs = append(quotaOrgs, orgID)
			return 0, nil
		})

	const orgA = "org-aaaaaaaaaaaaaaaa"
	const version = "v0.21.4"

	// Trusted acquire from org A: quota stays keyed on the effective shared
	// scope (""), exactly as before the fork-scope change.
	if _, err := m.AcquireForScope(context.Background(), orgA, version, false); err != nil {
		t.Fatalf("trusted AcquireForScope: %v", err)
	}
	if len(quotaOrgs) != 1 || quotaOrgs[0] != "" {
		t.Fatalf("trusted engine quota must be evaluated against the effective shared org %q, got %v", "", quotaOrgs)
	}

	// Fork acquire from org A: the dedicated fork fleet is charged to the real
	// organization that owns the PR.
	if _, err := m.AcquireForScope(context.Background(), orgA, version, true); err != nil {
		t.Fatalf("fork AcquireForScope: %v", err)
	}
	if len(quotaOrgs) != 2 || quotaOrgs[1] != orgA {
		t.Fatalf("fork engine quota must be evaluated against the real org %q, got %v", orgA, quotaOrgs)
	}

	// The fork fleet never joins the shared trusted fleet.
	scopes, err := provider.AllScopes()
	if err != nil {
		t.Fatalf("AllScopes: %v", err)
	}
	want := map[string]bool{"": false, domain.ForkScope(orgA): false}
	for _, sc := range scopes {
		if _, ok := want[sc.OrgID]; ok {
			want[sc.OrgID] = true
		}
	}
	for scope, seen := range want {
		if !seen {
			t.Fatalf("scope %q was not provisioned; scopes = %+v", scope, scopes)
		}
	}
}
