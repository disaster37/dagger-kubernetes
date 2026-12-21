package service

import (
	"testing"
)

func TestWebhookRateLimiter(t *testing.T) {
	t.Run("disabled allows all", func(t *testing.T) {
		rl := NewWebhookRateLimiter(false, 1, 1, 0, testLogger())
		for i := 0; i < 100; i++ {
			if !rl.Allow("src-1", "org-1") {
				t.Fatal("disabled limiter should allow all")
			}
		}
	})

	t.Run("per-source limit", func(t *testing.T) {
		rl := NewWebhookRateLimiter(true, 3, 100, 0, testLogger())
		for i := 0; i < 3; i++ {
			if !rl.Allow("src-1", "org-1") {
				t.Fatalf("request %d should be allowed", i)
			}
		}
		if rl.Allow("src-1", "org-1") {
			t.Fatal("4th request should be rate limited")
		}
		// Different source is unaffected.
		if !rl.Allow("src-2", "org-1") {
			t.Fatal("different source should be allowed")
		}
	})

	t.Run("per-org limit", func(t *testing.T) {
		rl := NewWebhookRateLimiter(true, 100, 3, 0, testLogger())
		for i := 0; i < 3; i++ {
			if !rl.Allow("src-1", "org-1") {
				t.Fatalf("request %d should be allowed", i)
			}
		}
		if rl.Allow("src-2", "org-1") {
			t.Fatal("4th request to same org should be rate limited")
		}
		// Different org is unaffected.
		if !rl.Allow("src-1", "org-2") {
			t.Fatal("different org should be allowed")
		}
	})

	t.Run("burst allowance", func(t *testing.T) {
		rl := NewWebhookRateLimiter(true, 2, 100, 3, testLogger())
		// perSource(2) + burst(3) = 5 allowed.
		for i := 0; i < 5; i++ {
			if !rl.Allow("src-1", "org-1") {
				t.Fatalf("request %d should be allowed (burst)", i)
			}
		}
		if rl.Allow("src-1", "org-1") {
			t.Fatal("6th request should be rate limited")
		}
	})

	t.Run("empty key always allowed", func(t *testing.T) {
		rl := NewWebhookRateLimiter(true, 1, 1, 0, testLogger())
		for i := 0; i < 10; i++ {
			if !rl.Allow("", "") {
				t.Fatal("empty keys should always be allowed")
			}
		}
	})
}

func TestClassifyTraceOrigin(t *testing.T) {
	tests := []struct {
		name                   string
		ciProvider             string
		ciRepo                 string
		hasCheckCorrelation    bool
		hasWorkflowCorrelation bool
		telemetryRepos         map[string]bool
		wantOrigin             string
		wantRunKind            string
	}{
		{
			name:                "check correlation wins",
			hasCheckCorrelation: true,
			wantOrigin:          TraceOriginDaggerKubernetes,
			wantRunKind:         TraceRunKindChecks,
		},
		{
			name:                   "workflow correlation",
			hasWorkflowCorrelation: true,
			wantOrigin:             TraceOriginDaggerKubernetes,
			wantRunKind:            TraceRunKindWorkflow,
		},
		{
			name:           "remote-ci telemetry repo",
			ciProvider:     "github",
			ciRepo:         "acme/repo",
			telemetryRepos: map[string]bool{"acme/repo": true},
			wantOrigin:     TraceOriginRemoteCI,
			wantRunKind:    "",
		},
		{
			name:           "remote-ci case insensitive",
			ciProvider:     "github",
			ciRepo:         "ACME/REPO",
			telemetryRepos: map[string]bool{"acme/repo": true},
			wantOrigin:     TraceOriginRemoteCI,
			wantRunKind:    "",
		},
		{
			name:        "ci provider but not telemetry repo",
			ciProvider:  "github",
			ciRepo:      "acme/other",
			wantOrigin:  TraceOriginUser,
			wantRunKind: "",
		},
		{
			name:        "no ci provider",
			wantOrigin:  TraceOriginUser,
			wantRunKind: "",
		},
		{
			name:                "check correlation beats remote-ci",
			ciProvider:          "github",
			ciRepo:              "acme/repo",
			hasCheckCorrelation: true,
			telemetryRepos:      map[string]bool{"acme/repo": true},
			wantOrigin:          TraceOriginDaggerKubernetes,
			wantRunKind:         TraceRunKindChecks,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origin, runKind := ClassifyTraceOrigin(tt.ciProvider, tt.ciRepo, tt.hasCheckCorrelation, tt.hasWorkflowCorrelation, tt.telemetryRepos)
			if origin != tt.wantOrigin || runKind != tt.wantRunKind {
				t.Errorf("ClassifyTraceOrigin() = (%q, %q), want (%q, %q)",
					origin, runKind, tt.wantOrigin, tt.wantRunKind)
			}
		})
	}
}
