package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/handler"
)

// TestLivezProgressWatchdog proves /livez reports a wedged process (503) when
// the progress watchdog's last successful local Raft read is older than the
// threshold, and stays 200 otherwise. Liveness is never membership-gated, so
// the Raft clean-state view stays false throughout.
func TestLivezProgressWatchdog(t *testing.T) {
	tests := []struct {
		name      string
		progress  func() time.Time
		threshold time.Duration
		wantCode  int
		wantState string
	}{
		{
			name:      "fresh progress is live",
			progress:  time.Now,
			threshold: 5 * time.Minute,
			wantCode:  http.StatusOK,
			wantState: "ok",
		},
		{
			name:      "stale progress is wedged",
			progress:  func() time.Time { return time.Now().Add(-time.Hour) },
			threshold: 5 * time.Minute,
			wantCode:  http.StatusServiceUnavailable,
			wantState: "wedged",
		},
		{
			name:      "zero threshold disables the check",
			progress:  func() time.Time { return time.Now().Add(-time.Hour) },
			threshold: 0,
			wantCode:  http.StatusOK,
			wantState: "ok",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newProbeTestEnv(t, &stubRaftCleanState{clean: false}, nil, &stubLeaderInfo{leader: true},
				func(c *handler.ServerConfig) {
					c.ProgressOK = tc.progress
					c.LivezWatchdogThreshold = tc.threshold
				})

			status, body := env.get(t, "/livez")
			if status != tc.wantCode {
				t.Fatalf("/livez status = %d, want %d (body %s)", status, tc.wantCode, body)
			}
			var payload map[string]string
			if err := json.Unmarshal([]byte(body), &payload); err != nil {
				t.Fatalf("decode /livez: %v", err)
			}
			if payload["status"] != tc.wantState {
				t.Fatalf("/livez status field = %q, want %q", payload["status"], tc.wantState)
			}
		})
	}
}

// TestForwardRetryExhaustionOnFollower proves a follower with no reachable
// leader answers the bounded retry window with 503 + Retry-After rather than an
// immediate 502, and that a public client cannot shorten that path by
// presenting the forward marker.
func TestForwardRetryExhaustionOnFollower(t *testing.T) {
	env := newProbeTestEnv(t, &stubRaftCleanState{clean: true}, nil, &stubLeaderInfo{leader: false},
		func(c *handler.ServerConfig) {
			c.ForwardRetry = domain.ForwardRetryConfig{
				Enabled:           true,
				MaxAttempts:       3,
				PerAttemptTimeout: 200 * time.Millisecond,
				TotalBudget:       500 * time.Millisecond,
				RetryAfterSeconds: 2,
			}
		})

	start := time.Now()
	req, err := http.NewRequest("GET", fmt.Sprintf("%s/api/v1/traces/live", env.base), http.NoBody)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set(loopPreventionHeader, "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET live stream: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	elapsed := time.Since(start)

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 with no reachable leader", resp.StatusCode)
	}
	if got := resp.Header.Get("Retry-After"); got != "2" {
		t.Fatalf("Retry-After = %q, want 2", got)
	}
	// The retry loop is bounded by the total budget: a follower must never hang
	// the client past it.
	if elapsed > 5*time.Second {
		t.Fatalf("forward attempt took %v, want it bounded by the retry budget", elapsed)
	}
}
