package service

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/observ"
)

func openTCP(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	return "http://" + ln.Addr().String()
}

func closedTCP(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return "http://" + addr
}

func emptyFleet() *Manager {
	return NewManager(&stubFleetProvider{}, NewStore(2*time.Minute), ManagerConfig{}, observ.NewTestLogger(), observ.NewMetrics(nil))
}

func TestStatusAllOK(t *testing.T) {
	cfg := &domain.Config{
		Telemetry: domain.TelemetryConfig{
			CollectorURL: openTCP(t),
			TempoURL:     openTCP(t),
			LokiURL:      openTCP(t),
			VictoriaURL:  openTCP(t),
		},
	}
	svc := NewStatusService(cfg, emptyFleet(), observ.NewTestLogger(), nil)

	status, err := svc.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.State != domain.ServiceOK {
		t.Fatalf("rollup = %q, want ok", status.State)
	}
	if len(status.Services) != 6 {
		t.Fatalf("services = %d, want 6", len(status.Services))
	}
	for _, svc := range status.Services {
		if svc.State != domain.ServiceOK {
			t.Errorf("service %s state = %q, want ok", svc.Name, svc.State)
		}
	}
}

func TestStatusTelemetryDown(t *testing.T) {
	cfg := &domain.Config{
		Telemetry: domain.TelemetryConfig{
			CollectorURL: closedTCP(t),
		},
	}
	svc := NewStatusService(cfg, emptyFleet(), observ.NewTestLogger(), nil)

	status, err := svc.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.State != domain.ServiceDown {
		t.Fatalf("rollup = %q, want down", status.State)
	}
	for _, svc := range status.Services {
		if svc.Name == "collector" && svc.State != domain.ServiceDown {
			t.Errorf("collector state = %q, want down", svc.State)
		}
	}
}

func TestStatusUnconfiguredNoRollupImpact(t *testing.T) {
	cfg := &domain.Config{} // no telemetry URLs
	svc := NewStatusService(cfg, emptyFleet(), observ.NewTestLogger(), nil)

	status, err := svc.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.State != domain.ServiceOK {
		t.Fatalf("rollup = %q, want ok", status.State)
	}
	for _, svc := range status.Services {
		if svc.Category == "telemetry" {
			if svc.State != domain.ServiceUnknown {
				t.Errorf("telemetry %s state = %q, want unknown", svc.Name, svc.State)
			}
			if svc.Configured {
				t.Errorf("telemetry %s configured = true, want false", svc.Name)
			}
		}
	}
}

func TestStatusFleetDegraded(t *testing.T) {
	cfg := &domain.Config{}
	fleet := NewManager(&stubFleetProvider{
		versions: []string{"v0.21.4"},
		replicas: map[string][]domain.Replica{
			"v0.21.4": {
				{Name: "p0", Version: "v0.21.4", Ready: false},
				{Name: "p1", Version: "v0.21.4", Ready: true},
			},
		},
	}, NewStore(2*time.Minute), ManagerConfig{}, observ.NewTestLogger(), observ.NewMetrics(nil))

	svc := NewStatusService(cfg, fleet, observ.NewTestLogger(), nil)
	status, err := svc.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.State != domain.ServiceDegraded {
		t.Fatalf("rollup = %q, want degraded", status.State)
	}
	for _, svc := range status.Services {
		if svc.Name == "fleet" && svc.State != domain.ServiceDegraded {
			t.Errorf("fleet state = %q, want degraded", svc.State)
		}
	}
}

func TestStatusFleetDown(t *testing.T) {
	cfg := &domain.Config{}
	fleet := NewManager(&stubFleetProvider{allErr: errors.New("k8s down")}, NewStore(2*time.Minute), ManagerConfig{}, observ.NewTestLogger(), observ.NewMetrics(nil))

	svc := NewStatusService(cfg, fleet, observ.NewTestLogger(), nil)
	status, err := svc.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.State != domain.ServiceDown {
		t.Fatalf("rollup = %q, want down", status.State)
	}
}

func TestStatusFleetNilManager(t *testing.T) {
	svc := NewStatusService(&domain.Config{}, nil, observ.NewTestLogger(), nil)
	status, err := svc.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	for _, svc := range status.Services {
		if svc.Name == "fleet" && svc.State != domain.ServiceOK {
			t.Errorf("fleet state = %q, want ok (nil manager)", svc.State)
		}
	}
}

type stubRaftCleanState struct {
	clean bool
}

func (s *stubRaftCleanState) IsCleanState() bool { return s.clean }

func newStatusServiceWithRaft(t *testing.T, cfg *domain.Config, raft domain.RaftCleanState) *StatusService {
	t.Helper()
	return NewStatusService(cfg, emptyFleet(), observ.NewTestLogger(), raft)
}

func TestStatusRaftNotCleanSupervisorDown(t *testing.T) {
	svc := newStatusServiceWithRaft(t, &domain.Config{}, &stubRaftCleanState{clean: false})

	status, err := svc.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	for _, svc := range status.Services {
		if svc.Name == "supervisor" {
			if svc.State != domain.ServiceDown {
				t.Fatalf("supervisor state = %q, want down", svc.State)
			}
			if svc.Message != "raft consensus not clean" {
				t.Fatalf("supervisor message = %q, want 'raft consensus not clean'", svc.Message)
			}
		}
	}
}

func TestStatusRaftCleanSupervisorOK(t *testing.T) {
	svc := newStatusServiceWithRaft(t, &domain.Config{}, &stubRaftCleanState{clean: true})

	status, err := svc.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.State != domain.ServiceOK {
		t.Fatalf("rollup = %q, want ok", status.State)
	}
	for _, svc := range status.Services {
		if svc.Name == "supervisor" {
			if svc.State != domain.ServiceOK {
				t.Fatalf("supervisor state = %q, want ok", svc.State)
			}
		}
	}
}

func TestStatusRaftNilCleanStateSupervisorOK(t *testing.T) {
	svc := newStatusServiceWithRaft(t, &domain.Config{}, nil)

	status, err := svc.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.State != domain.ServiceOK {
		t.Fatalf("rollup = %q, want ok (nil raft = assume clean)", status.State)
	}
	for _, svc := range status.Services {
		if svc.Name == "supervisor" {
			if svc.State != domain.ServiceOK {
				t.Fatalf("supervisor state = %q, want ok", svc.State)
			}
		}
	}
}

func TestProbeTCP(t *testing.T) {
	ctx := context.Background()

	if err := probeTCP(ctx, openTCP(t)); err != nil {
		t.Fatalf("probeTCP(open) = %v", err)
	}
	if err := probeTCP(ctx, closedTCP(t)); err == nil {
		t.Fatal("probeTCP(closed) should fail")
	}
	if err := probeTCP(ctx, "://bad-url"); err == nil {
		t.Fatal("probeTCP(bad url) should fail")
	}
	// Missing port defaults to 80 (refused in this test environment).
	if err := probeTCP(ctx, "http://127.0.0.1"); err == nil {
		t.Fatal("probeTCP(missing port) should fail against port 80")
	}
}

func TestRollup(t *testing.T) {
	tests := []struct {
		name     string
		services []domain.ServiceStatus
		want     domain.ServiceState
	}{
		{"all-ok", []domain.ServiceStatus{
			{Name: "a", Configured: true, State: domain.ServiceOK},
			{Name: "b", Configured: true, State: domain.ServiceOK},
		}, domain.ServiceOK},
		{"one-down", []domain.ServiceStatus{
			{Name: "a", Configured: true, State: domain.ServiceOK},
			{Name: "b", Configured: true, State: domain.ServiceDown},
		}, domain.ServiceDown},
		{"one-degraded", []domain.ServiceStatus{
			{Name: "a", Configured: true, State: domain.ServiceOK},
			{Name: "b", Configured: true, State: domain.ServiceDegraded},
		}, domain.ServiceDegraded},
		{"down-wins-over-degraded", []domain.ServiceStatus{
			{Name: "a", Configured: true, State: domain.ServiceDegraded},
			{Name: "b", Configured: true, State: domain.ServiceDown},
		}, domain.ServiceDown},
		{"unknown-ignored", []domain.ServiceStatus{
			{Name: "a", Configured: true, State: domain.ServiceOK},
			{Name: "b", Configured: false, State: domain.ServiceUnknown},
		}, domain.ServiceOK},
		{"empty", []domain.ServiceStatus{}, domain.ServiceOK},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := rollup(tc.services); got != tc.want {
				t.Fatalf("rollup = %q, want %q", got, tc.want)
			}
		})
	}
}

// stubRaftDiagnostics is a RaftCleanState that also implements the optional
// domain.RaftDiagnosticsProvider, like the real RaftStore.
type stubRaftDiagnostics struct {
	stubRaftCleanState
	diag *domain.RaftDiagnostics
	err  error
}

func (s *stubRaftDiagnostics) RaftDiagnostics(context.Context) (*domain.RaftDiagnostics, error) {
	return s.diag, s.err
}

func TestStatusAttachesRaftDiagnostics(t *testing.T) {
	diag := &domain.RaftDiagnostics{
		NodeID:          "supervisor-0",
		ClusterID:       "cluster-1",
		DesiredReplicas: 3,
		Voter:           true,
		Started:         true,
		Clean:           true,
	}
	svc := newStatusServiceWithRaft(t, &domain.Config{}, &stubRaftDiagnostics{stubRaftCleanState{clean: true}, diag, nil})

	status, err := svc.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.Raft == nil {
		t.Fatal("status must attach the Raft diagnostics snapshot")
	}
	if status.Raft.NodeID != "supervisor-0" || status.Raft.ClusterID != "cluster-1" || status.Raft.DesiredReplicas != 3 {
		t.Fatalf("attached diagnostics = %+v", status.Raft)
	}
}

func TestStatusRaftDiagnosticsErrorOmitted(t *testing.T) {
	svc := newStatusServiceWithRaft(t, &domain.Config{}, &stubRaftDiagnostics{stubRaftCleanState{clean: true}, nil, errors.New("boom")})

	status, err := svc.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.Raft != nil {
		t.Fatalf("diagnostics probe failure must omit the snapshot, got %+v", status.Raft)
	}
}

func TestStatusNoDiagnosticsProviderOmitted(t *testing.T) {
	svc := newStatusServiceWithRaft(t, &domain.Config{}, &stubRaftCleanState{clean: true})

	status, err := svc.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.Raft != nil {
		t.Fatalf("a clean-state provider without diagnostics must omit the snapshot, got %+v", status.Raft)
	}
}
