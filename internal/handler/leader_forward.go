package handler

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"github.com/disaster37/go-raft/httpext"
	rafttransport "github.com/disaster37/go-raft/transport"
	"github.com/sirupsen/logrus"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/repository"
)

// leaderForwardedHeader marks a request that has already been forwarded to the
// leader. A request carrying it is served locally to prevent a forwarding loop
// when it lands on a follower (e.g. a stale leader address mid-election).
const leaderForwardedHeader = "X-Dagger-Kubernetes-Leader-Forwarded"

// forwardedHostHeader carries the original request Host across the
// follower->leader forward hop. The forwarder rewrites Host to the leader's
// internal address, which would defeat host-based in-cluster discrimination in
// handlers like POST /v1/engines. It is honored only on the internal listener
// (see effectiveHost), the same spoof-proof pattern as forwardedClientIPHeader.
const forwardedHostHeader = "X-Dagger-Kubernetes-Forwarded-Host"

// leaderInfo is the subset of the Raft store the forward middleware needs.
// *repository.RaftStore implements it.
type leaderInfo interface {
	IsLeader() bool
	LeaderAddress() string
}

// serverLeaderInfo adapts the server's leaderInfo to httpext.LeaderInfo,
// reading the current leader dynamically on every call.
type serverLeaderInfo struct {
	s *Server
}

func (l *serverLeaderInfo) IsLeader() bool {
	return l.s.leaderInfo != nil && l.s.leaderInfo.IsLeader()
}

func (l *serverLeaderInfo) LeaderAddress() string {
	if l.s.leaderInfo == nil {
		return ""
	}
	return l.s.leaderInfo.LeaderAddress()
}

// isReadOnlyMethod reports whether a method is served locally by followers
// (stale reads, ADR-016 D6). Every other method is a Raft write or touches
// leader-local state and must run on the leader.
func isReadOnlyMethod(method string) bool {
	switch method {
	case "GET", "HEAD", "OPTIONS":
		return true
	default:
		return false
	}
}

// leaderPinnedRoute reports whether (method, path) must be served by the
// leader. All mutating methods are leader-pinned; three GET route families are
// also pinned because they read leader-local state or perform a Raft write
// despite being read-only by method:
//
//   - /api/v1/traces/:traceID/live and /api/v1/traces/live — SSE; the liveHub
//     is per-pod and events are produced only on the leader. The list-level
//     stream matches the same prefix/suffix rule automatically.
//   - /api/v1/fleet/:version/purge-cache — the purge-job status lives in the
//     in-memory EngineCachePurgeService of the pod that accepted the POST.
//   - /api/v1/auth/oauth/{github,oidc}/callback — a GET that runs the OAuth
//     exchange and then completeOAuthLogin → EnsureOAuthUser / group
//     reconciliation, all of which are Raft writes. A follower would return
//     503, so ~2/3 of OAuth logins would fail on a 3-pod cluster without this.
func leaderPinnedRoute(method, path string) bool {
	if !isReadOnlyMethod(method) {
		return true
	}
	if strings.HasPrefix(path, "/api/v1/traces/") && strings.HasSuffix(path, "/live") {
		return true
	}
	if strings.HasPrefix(path, "/api/v1/fleet/") && strings.HasSuffix(path, "/purge-cache") {
		return true
	}
	if strings.HasPrefix(path, "/api/v1/auth/oauth/") && strings.HasSuffix(path, "/callback") {
		return true
	}
	for _, signal := range []string{"/v1/traces/", "/v1/logs/", "/v1/metrics/"} {
		if strings.HasPrefix(path, signal) {
			return true
		}
	}
	return false
}

// effectiveForwardTLSProvider returns the dynamic mTLS provider for the
// follower->leader forward hop. When none was injected it builds a static
// provider trusting the minting CA pool (the internal listener always serves a
// minting-CA leaf in every provider mode).
func (s *Server) effectiveForwardTLSProvider() *rafttransport.DynamicTLSProvider {
	if s.cfg.ForwardTLSProvider != nil {
		return s.cfg.ForwardTLSProvider
	}
	if s.forwardTLSProvider != nil {
		return s.forwardTLSProvider
	}
	pool := s.mintingCA.CertPool()
	return rafttransport.NewDynamicTLSProvider(tls.Certificate{}, pool, pool, false)
}

// getOrBuildForwarder returns the cached httpext.Forwarder for the current
// internal control port, rebuilding it when the port changes. It returns
// (nil, false) when no leader info is injected or the internal port is unknown.
func (s *Server) getOrBuildForwarder() (*httpext.Forwarder, bool) {
	if s.leaderInfo == nil || s.internalControlPort <= 0 {
		return nil, false
	}
	s.forwarderMu.Lock()
	defer s.forwarderMu.Unlock()
	if s.forwarder != nil && s.forwarderPort == s.internalControlPort {
		return s.forwarder, true
	}
	headerTimeout := s.cfg.ForwardRetry.ResponseHeaderTimeout
	if headerTimeout <= 0 {
		headerTimeout = 2 * time.Minute
	}
	s.forwarder = httpext.NewForwarder(httpext.LeaderForwardConfig{
		LeaderInfo:            &serverLeaderInfo{s: s},
		TargetPort:            s.internalControlPort,
		Scheme:                "https",
		HeaderName:            leaderForwardedHeader,
		TLSProvider:           s.effectiveForwardTLSProvider(),
		PinnedRouteFn:         leaderPinnedRoute,
		DialTimeout:           2 * time.Second,
		ResponseHeaderTimeout: headerTimeout,
	})
	// A reverse proxy must pass redirects through unchanged: following them
	// would drop the Set-Cookie headers on the OAuth callback's 302 and hand
	// the browser the redirect target's body instead of the redirect.
	repository.DisableForwarderRedirects(s.forwarder)
	s.forwarderPort = s.internalControlPort
	return s.forwarder, true
}

// shouldRelayRemoteCacheWS reports whether this is a remote-cache WebSocket
// request that must be relayed to the leader by a follower (loop-prevention
// marker absent).
func (s *Server) shouldRelayRemoteCacheWS(c *app.RequestContext, marker string) bool {
	return string(c.Path()) == "/v1/engine" && s.leaderInfo != nil && !s.leaderInfo.IsLeader() && marker == ""
}

// serveLocally reports whether the request must be served by this pod rather
// than forwarded: no leader info, this pod is the leader, the route is not
// leader-pinned, or the request already carries the loop-prevention marker.
// The marker is honored only on the internal listener (trustMarker): a public
// client must never be able to pin a leader-pinned request to a follower by
// sending the header itself (the public boundary strips it first, and this flag
// is the second line of defense).
func (s *Server) serveLocally(c *app.RequestContext, marker string, trustMarker bool) bool {
	return s.leaderInfo == nil ||
		s.leaderInfo.IsLeader() ||
		!leaderPinnedRoute(string(c.Method()), string(c.Path())) ||
		(trustMarker && marker != "")
}

var errRaftCleanStateTimeout = errors.New("raft clean-state wait timed out")

// localServeReady prevents a leader or a trusted internal forward from reading
// a stale FSM while the node is catching up. Follower-safe reads never wait.
// The clean check is repeated before serving; a subsequent leadership change
// is still resolved by serveLocally or rejected by the Raft write itself.
func (s *Server) localServeReady(ctx context.Context, c *app.RequestContext, marker string, trustMarker bool) (bool, error) {
	local := s.serveLocally(c, marker, trustMarker)
	if !local || !leaderPinnedRoute(string(c.Method()), string(c.Path())) {
		return local, nil
	}
	clean, ok := s.leaderInfo.(domain.RaftCleanState)
	if !ok || clean.IsCleanState() {
		return true, nil
	}
	policy := s.forwardRetryPolicy()
	if policy.TotalBudget <= 0 {
		return false, fmt.Errorf("%w: %w", errRaftCleanStateTimeout, httpext.ErrNoLeader)
	}
	timer := time.NewTimer(policy.TotalBudget)
	defer timer.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-timer.C:
			return false, fmt.Errorf("%w: %w", errRaftCleanStateTimeout, httpext.ErrNoLeader)
		case <-ticker.C:
			if !s.serveLocally(c, marker, trustMarker) {
				return false, nil
			}
			if clean.IsCleanState() {
				return true, nil
			}
		}
	}
}

// stripForwardMarkers removes the forward markers a request must never carry
// when it enters from the public listener: a client could otherwise present
// itself as an already-forwarded request (served stale by a follower) or forge
// the original client IP/Host attribution that the internal hop sets.
func stripForwardMarkers(c *app.RequestContext) {
	c.Request.Header.Del(leaderForwardedHeader)
	c.Request.Header.Del(forwardedHostHeader)
	c.Request.Header.Del(forwardedClientIPHeader)
}

// leaderForward is the global middleware that forwards leader-pinned requests
// to the current Raft leader via go-raft's httpext.Forwarder. It is a no-op on
// the leader, when no leader info is injected, for follower-safe routes, and
// when the request already carries the loop-prevention header; otherwise it
// streams the request to the leader's internal control plane and streams the
// response back (preserving incremental SSE and 64 MiB OTLP bodies).
//
// trustMarker is true only for the internal (pod-to-pod mTLS) listener, which
// is the only hop allowed to send the loop-prevention marker.
func (s *Server) leaderForward(trustMarker bool) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		marker := string(c.Request.Header.Peek(leaderForwardedHeader))
		if s.shouldRelayRemoteCacheWS(c, marker) {
			s.relayRemoteCacheWS(ctx, c)
			c.Abort()
			return
		}
		local, err := s.localServeReady(ctx, c, marker, trustMarker)
		if err != nil {
			s.mapForwardError(ctx, c, err)
			c.Abort()
			return
		}
		if local {
			c.Request.Header.Del(leaderForwardedHeader)
			c.Next(ctx)
			return
		}

		if _, ok := s.getOrBuildForwarder(); !ok {
			s.metrics.LeaderForwardTotal.WithLabelValues(string(c.Method()), "no_leader").Inc()
			s.setForwardRetryAfter(c)
			s.leaderForwardFailure(c, consts.StatusServiceUnavailable, "no raft leader available")
			c.Abort()
			return
		}

		hdr := make(map[string][]string)
		c.Request.Header.VisitAll(func(k, v []byte) {
			name := textproto.CanonicalMIMEHeaderKey(string(k))
			if httpext.IsHopByHopHeader(name) {
				return
			}
			hdr[name] = append(hdr[name], string(v))
		})
		hdr[forwardedClientIPHeader] = []string{s.clientIP(c)}
		// Preserve the original Host across the hop (set once, so a chained
		// forward keeps the client's Host rather than the leader's).
		if _, ok := hdr[forwardedHostHeader]; !ok {
			hdr[forwardedHostHeader] = []string{string(c.Host())}
		}

		var (
			bodyBytes  []byte
			bodyStream io.Reader
		)
		if c.Request.IsBodyStream() {
			bodyStream = c.Request.BodyStream()
		} else if raw := c.Request.Body(); len(raw) > 0 {
			bodyBytes = raw
		}

		resp, err := s.forwardWithRetry(ctx, string(c.Method()), string(c.Request.URI().RequestURI()), hdr, bodyBytes, bodyStream)
		if err != nil {
			s.mapForwardError(ctx, c, err)
			c.Abort()
			return
		}
		s.metrics.LeaderForwardTotal.WithLabelValues(string(c.Method()), "success").Inc()

		for k, values := range resp.Header {
			if httpext.IsHopByHopHeader(k) {
				continue
			}
			for _, v := range values {
				c.Response.Header.Add(k, v)
			}
		}
		c.SetStatusCode(resp.StatusCode)
		if ct := resp.Header.Get("Content-Type"); strings.HasPrefix(ct, "text/event-stream") || strings.HasPrefix(ct, "application/vnd.dagger.otlp.stream") {
			c.Response.ImmediateHeaderFlush = true
		}
		// Hand the upstream body to Hertz. Do NOT defer resp.Body.Close():
		// Hertz's writeBodyStream flushes every chunk incrementally and closes
		// resp.Body when streaming finishes.
		c.SetBodyStream(resp.Body, -1)
		c.Abort()
	}
}

// maxReplayableForwardBody caps the buffered body size that may be replayed on
// a retry. Larger bodies are streamed, which makes them single-attempt.
const maxReplayableForwardBody = 1 << 20

// forwardFunc is the injectable forward primitive; (*httpext.Forwarder).Forward
// satisfies it and tests substitute a fake.
type forwardFunc func(ctx context.Context, req *httpext.ForwardRequest) (*httpext.ForwardResponse, error)

// replaySafeMethod reports whether a method may be replayed after an ambiguous
// failure, i.e. when the request may have reached the leader. GET/HEAD/OPTIONS
// are read-only, and DELETE is idempotent by contract (removing an already
// absent resource is a no-op). Every other method is a non-idempotent write and
// is never replayed after a transport error: the client sees 502/503 and must
// reconcile by re-reading state (at-least-once semantics, ADR-072).
func replaySafeMethod(method string) bool {
	switch method {
	case "GET", "HEAD", "OPTIONS", "DELETE":
		return true
	default:
		return false
	}
}

// retryableForwardError reports whether err may be retried for method.
// httpext.ErrNoLeader is retryable for every method because it is returned
// before any request is sent (no leader is known), so the request was provably
// never applied. Every other failure (a transport error, a dead connection, or
// a malformed leader address) may have reached the leader, so it is retryable
// only when the method itself is replay-safe.
func retryableForwardError(method string, err error) bool {
	if errors.Is(err, httpext.ErrNoLeader) {
		return true
	}
	return replaySafeMethod(method)
}

// mapForwardError turns a failed follower->leader forward into an honest
// client response and records the outcome metric (ADR-073 D3/D8):
//
//   - clean-state timeout: 503 "raft state is catching up" + Retry-After;
//   - ErrNoLeader: 503 "no raft leader available" + Retry-After;
//   - parent context gone (client disconnect): nothing written;
//   - timeout class: 504 "leader forward timed out; the request may have been
//     applied on the leader" + Retry-After;
//   - ErrInvalidLeaderAddr: 502 "leader address unavailable";
//   - anything else: 502 "leader unreachable".
func (s *Server) mapForwardError(ctx context.Context, c *app.RequestContext, err error) {
	method, path := string(c.Method()), string(c.Path())
	if ctx.Err() != nil {
		s.metrics.LeaderForwardTotal.WithLabelValues(method, "client_canceled").Inc()
		s.logger.WithError(err).WithFields(logrus.Fields{
			"method": method,
			"path":   path,
		}).Info("client disconnected during leader forward")
		return
	}
	if errors.Is(err, errRaftCleanStateTimeout) {
		s.metrics.LeaderForwardTotal.WithLabelValues(method, "catching_up").Inc()
		s.setForwardRetryAfter(c)
		s.logger.WithError(err).WithFields(logrus.Fields{
			"method": method,
			"path":   path,
		}).Warn("raft clean-state wait timed out")
		s.leaderForwardFailure(c, consts.StatusServiceUnavailable, "raft state is catching up")
		return
	}
	if errors.Is(err, httpext.ErrNoLeader) {
		s.metrics.LeaderForwardTotal.WithLabelValues(method, "no_leader").Inc()
		s.setForwardRetryAfter(c)
		s.leaderForwardFailure(c, consts.StatusServiceUnavailable, "no raft leader available")
		return
	}
	if isForwardTimeoutError(err) {
		s.metrics.LeaderForwardTotal.WithLabelValues(method, "timeout").Inc()
		s.setForwardRetryAfter(c)
		s.logger.WithError(err).WithFields(logrus.Fields{
			"method": method,
			"path":   path,
		}).Warn("leader forward timed out; the request may have been applied on the leader")
		s.leaderForwardFailure(c, consts.StatusGatewayTimeout, "leader forward timed out; the request may have been applied on the leader")
		return
	}
	s.metrics.LeaderForwardTotal.WithLabelValues(method, "unreachable").Inc()
	if errors.Is(err, httpext.ErrInvalidLeaderAddr) {
		s.logger.WithError(err).WithFields(logrus.Fields{
			"method": method,
			"path":   path,
		}).Error("leader forward failed: invalid leader address")
		s.leaderForwardFailure(c, consts.StatusBadGateway, "leader address unavailable")
		return
	}
	s.logger.WithError(err).WithFields(logrus.Fields{
		"method": method,
		"path":   path,
	}).Error("leader forward failed")
	s.leaderForwardFailure(c, consts.StatusBadGateway, "leader unreachable")
}

// isForwardTimeoutError reports whether err is the timeout class: a context
// deadline, a context cancel while the parent request is still alive (the
// per-attempt timer fired), or a net/http timeout such as the forwarder's
// ResponseHeaderTimeout.
func isForwardTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Timeout() {
		return true
	}
	return false
}

// forwardRetryPolicy returns the effective retry policy. A zero-value config
// (tests, single-node dev) means a single attempt.
func (s *Server) forwardRetryPolicy() domain.ForwardRetryConfig {
	policy := s.cfg.ForwardRetry
	if policy.MaxAttempts < 1 {
		policy.MaxAttempts = 1
	}
	return policy
}

// forwarderFunc resolves the forward primitive: the injected test double when
// set, otherwise the cached httpext.Forwarder. It returns false when no leader
// info or internal port is available (nothing can be forwarded).
func (s *Server) forwarderFunc() (forwardFunc, bool) {
	if s.forwardFn != nil {
		return s.forwardFn, true
	}
	fwd, ok := s.getOrBuildForwarder()
	if !ok {
		return nil, false
	}
	return fwd.Forward, true
}

// waitForwardNoLeaderRetry spaces attempts that failed before sending across
// the remaining retry budget. Without this wait, an immediately returned
// ErrNoLeader exhausts max_attempts in microseconds instead of covering an
// election. attemptsLeft counts the attempts after the one that just failed.
func waitForwardNoLeaderRetry(ctx context.Context, deadline time.Time, attemptsLeft int) error {
	if attemptsLeft <= 0 {
		return nil
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return nil
	}
	timer := time.NewTimer(remaining / time.Duration(attemptsLeft))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// forwardWithRetry forwards a leader-pinned request to the leader, retrying
// within the configured budget when (and only when) the failure is provably
// safe to replay. A response — any status — is returned as-is and never
// retried. See replaySafeMethod for the idempotency contract.
func (s *Server) forwardWithRetry(ctx context.Context, method, requestURI string, hdr map[string][]string, body []byte, stream io.Reader) (*httpext.ForwardResponse, error) {
	fwd, ok := s.forwarderFunc()
	if !ok {
		return nil, httpext.ErrNoLeader
	}
	policy := s.forwardRetryPolicy()
	// A streamed body cannot be rewound, and an oversized buffered body is not
	// kept in memory for a replay: both get a single attempt.
	replayable := stream == nil && len(body) <= maxReplayableForwardBody
	deadline := time.Now().Add(policy.TotalBudget)
	for attempt := 1; ; attempt++ {
		var bodyReader io.Reader
		switch {
		case stream != nil:
			bodyReader = stream
		case len(body) > 0:
			bodyReader = bytes.NewReader(body)
		}
		// D1: only arm the per-attempt timer when another attempt can
		// actually follow. On the final attempt, or for a body/method that
		// cannot be replayed, the transport ResponseHeaderTimeout and the
		// parent request context bound the attempt instead — a slow
		// leader-pinned write must not be cut just because it exceeds the
		// retry per-attempt timeout (ADR-073).
		timeout := time.Duration(0)
		if policy.Enabled && replayable && attempt < policy.MaxAttempts && replaySafeMethod(method) {
			timeout = policy.PerAttemptTimeout
		}
		resp, err := forwardOnce(ctx, fwd, &httpext.ForwardRequest{
			Method:     method,
			RequestURI: requestURI,
			Header:     hdr,
			Body:       bodyReader,
		}, timeout)
		if err == nil {
			return resp, nil
		}
		if !policy.Enabled || !replayable || attempt >= policy.MaxAttempts ||
			!retryableForwardError(method, err) || time.Now().After(deadline) {
			return nil, err
		}
		if errors.Is(err, httpext.ErrNoLeader) {
			if err := waitForwardNoLeaderRetry(ctx, deadline, policy.MaxAttempts-attempt); err != nil {
				return nil, err
			}
		}
		s.logger.WithError(err).WithFields(logrus.Fields{
			"method":  method,
			"path":    requestURI,
			"attempt": attempt,
		}).Debug("leader forward interrupted by a leader change; retrying")
	}
}

// forwardOnce runs one forward attempt. The per-attempt timeout bounds only the
// time until the leader's response HEADERS arrive: httpext.Forward returns as
// soon as the headers are in, but the response body stays tied to the request
// context for its whole lifetime, so a deadline (or an eager cancel) on the
// attempt context would abort every forwarded body — including the SSE and
// streamed OTLP routes this hop exists to preserve. On success the attempt
// context is therefore released only when the caller closes the body (Hertz
// closes it when response streaming finishes); on failure it is cancelled
// immediately so a hung dial cannot leak.
func forwardOnce(ctx context.Context, fwd forwardFunc, req *httpext.ForwardRequest, timeout time.Duration) (*httpext.ForwardResponse, error) {
	if timeout <= 0 {
		return fwd(ctx, req)
	}
	attemptCtx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(timeout, cancel)
	resp, err := fwd(attemptCtx, req)
	if err != nil {
		timer.Stop()
		cancel()
		return nil, err
	}
	timer.Stop()
	// Lost race: the timeout fired just as the headers arrived, so the body is
	// already aborted — surface it as a retriable failure instead of a
	// truncated 200.
	if attemptCtx.Err() != nil {
		cancel()
		return nil, fmt.Errorf("forward attempt: %w", attemptCtx.Err())
	}
	if resp == nil {
		cancel()
		return resp, nil
	}
	if resp.Body != nil {
		resp.Body = &releaseOnCloseBody{ReadCloser: resp.Body, cancel: cancel}
	} else {
		cancel()
	}
	return resp, nil
}

// releaseOnCloseBody ties the per-attempt context's release to the response
// body's lifetime, so a successful forward keeps its context alive for the
// entire response stream instead of being cut off at the per-attempt timeout.
type releaseOnCloseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *releaseOnCloseBody) Close() error {
	b.cancel()
	return b.ReadCloser.Close()
}

// setForwardRetryAfter advertises how long a client should wait before
// retrying when no leader is reachable (503 only).
func (s *Server) setForwardRetryAfter(c *app.RequestContext) {
	if seconds := s.forwardRetryPolicy().RetryAfterSeconds; seconds > 0 {
		c.Response.Header.Set("Retry-After", strconv.Itoa(seconds))
	}
}

// leaderForwardFailure returns the fixed OAuth error screen for browser OAuth
// GETs so an infrastructure failure never renders a raw body or bounces the
// user back into the authorize endpoint. Every other route keeps the existing
// writeError behavior.
func (s *Server) leaderForwardFailure(c *app.RequestContext, status int, message string) {
	if isOAuthBrowserRoute(string(c.Method()), string(c.Path())) {
		c.Response.Header.Set("Cache-Control", "no-store")
		c.Redirect(consts.StatusFound, []byte(fmt.Sprintf("%s?error=oauth", oauthErrorRedirectBase)))
		return
	}
	writeError(c, status, message)
}

// isOAuthBrowserRoute reports whether (method, path) is a browser OAuth
// login/callback GET.
func isOAuthBrowserRoute(method, path string) bool {
	return method == "GET" && strings.HasPrefix(path, "/api/v1/auth/oauth/")
}
