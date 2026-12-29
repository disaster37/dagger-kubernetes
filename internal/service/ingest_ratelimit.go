package service

import (
	"sync"
	"time"
)

// IngestRateLimiter bounds OTLP ingest per account and repository with a fixed
// 1-minute window (SEC-001). It reuses the window counter of the webhook rate
// limiter so both limits behave the same way and evict the same way: at most
// maxEntries keys are tracked, the oldest window is dropped on overflow.
//
// The key is "accountID|repo": one noisy repository cannot exhaust the ingest
// budget of its neighbours in the same account, and a credential cannot spread
// its writes across repositories to bypass the account budget.
type IngestRateLimiter struct {
	mu         sync.Mutex
	windows    map[string]*windowCounter
	perAccount int
	maxEntries int
}

// ingestRateLimitWindow / ingestRateLimitMaxEntries mirror the webhook limiter.
const (
	ingestRateLimitWindow     = time.Minute
	ingestRateLimitMaxEntries = 4096
)

// NewIngestRateLimiter returns an IngestRateLimiter allowing perAccount
// requests per minute per (account, repo) key. A non-positive perAccount
// disables the limiter (Allow always returns true).
func NewIngestRateLimiter(perAccount int) *IngestRateLimiter {
	return &IngestRateLimiter{
		windows:    make(map[string]*windowCounter),
		perAccount: perAccount,
		maxEntries: ingestRateLimitMaxEntries,
	}
}

// Allow reports whether one ingest request for (accountID, repo) fits in the
// current window. An empty key is always allowed so a caller that cannot bind a
// repository is rejected by the repo-binding checks, not silently throttled.
func (l *IngestRateLimiter) Allow(accountID, repo string) bool {
	if l == nil || l.perAccount <= 0 {
		return true
	}
	key := accountID
	if repo != "" {
		key = accountID + "|" + repo
	}
	if key == "" {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	c, ok := l.windows[key]
	if !ok || now.Sub(c.windowStart) >= ingestRateLimitWindow {
		if !ok && len(l.windows) >= l.maxEntries {
			evictOldestWindow(l.windows)
		}
		l.windows[key] = &windowCounter{count: 1, windowStart: now}
		return true
	}
	if c.count >= l.perAccount {
		return false
	}
	c.count++
	return true
}

// evictOldestWindow removes the entry with the oldest windowStart from m.
func evictOldestWindow(m map[string]*windowCounter) {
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
