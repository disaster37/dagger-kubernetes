package service

import (
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

// windowCounter is a fixed 1-minute window counter with TTL eviction.
type windowCounter struct {
	count       int
	windowStart time.Time
}

// WebhookRateLimiter is an in-memory, leader-local fixed-window (1-minute) rate limiter
// for forge webhooks (issue #91, D10). It bounds per-source and per-org delivery
// rates so a commit flood from one repo cannot exhaust the K8s Job queue.
// Bounded: max 4096 entries per map; oldest evicted on overflow.
type WebhookRateLimiter struct {
	mu        sync.Mutex
	sources   map[string]*windowCounter // key: sourceID
	orgs      map[string]*windowCounter // key: orgID
	perSource int
	perOrg    int
	burst     int
	enabled   bool
	logger    *logrus.Logger
}

const (
	webhookRateLimitWindow     = time.Minute
	webhookRateLimitMaxEntries = 4096
)

// NewWebhookRateLimiter returns a WebhookRateLimiter. When disabled, Allow
// always returns true.
func NewWebhookRateLimiter(enabled bool, perSource, perOrg, burst int, logger *logrus.Logger) *WebhookRateLimiter {
	return &WebhookRateLimiter{
		sources:   make(map[string]*windowCounter),
		orgs:      make(map[string]*windowCounter),
		perSource: perSource,
		perOrg:    perOrg,
		burst:     burst,
		enabled:   enabled,
		logger:    logger,
	}
}

// Allow reports whether one delivery for (sourceID, orgID) is within the
// configured limits. Returns false when either limit is exceeded.
func (l *WebhookRateLimiter) Allow(sourceID, orgID string) bool {
	if !l.enabled {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if !l.allowLocked(l.sources, sourceID, l.perSource+l.burst, now) {
		return false
	}
	return l.allowLocked(l.orgs, orgID, l.perOrg+l.burst, now)
}

// allowLocked checks and increments one window counter. The window resets when
// it expires. Oldest entries are evicted when the map overflows.
func (l *WebhookRateLimiter) allowLocked(m map[string]*windowCounter, key string, limit int, now time.Time) bool {
	if key == "" {
		return true
	}
	c, ok := m[key]
	if !ok || now.Sub(c.windowStart) >= webhookRateLimitWindow {
		if !ok && len(m) >= webhookRateLimitMaxEntries {
			l.evictOldest(m)
		}
		m[key] = &windowCounter{count: 1, windowStart: now}
		return true
	}
	if c.count >= limit {
		return false
	}
	c.count++
	return true
}

// evictOldest removes the entry with the oldest windowStart from m.
func (l *WebhookRateLimiter) evictOldest(m map[string]*windowCounter) {
	var oldestKey string
	var oldestTime time.Time
	for k, v := range m {
		if oldestKey == "" || v.windowStart.Before(oldestTime) {
			oldestKey = k
			oldestTime = v.windowStart
		}
	}
	if oldestKey != "" {
		delete(m, oldestKey)
	}
}
