package handler

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/observ"
	"github.com/disaster/dagger-kubernetes/internal/repository"
)

// guardTestDeadline bounds every "eventually consistent" assertion in this file.
// The shared 5s polling helper these assertions use is waitFor (data_conn_test.go).
const guardTestDeadline = 5 * time.Second

// guardDefaultTimeout is the control timeout used by the real-TLS test server
// when a test does not exercise timeout enforcement itself.
const guardDefaultTimeout = 10 * time.Second

// listenLoopback binds a loopback listener on an OS-assigned port.
func listenLoopback(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

// receiveAccepted returns the next server-side connection accepted in the
// background, or fails when none arrives before the deadline.
func receiveAccepted(t *testing.T, accepted <-chan net.Conn) net.Conn {
	t.Helper()
	select {
	case conn, ok := <-accepted:
		if !ok {
			t.Fatal("accept loop stopped unexpectedly")
		}
		return conn
	case <-time.After(guardTestDeadline):
		t.Fatal("timed out waiting for an accepted connection")
		return nil
	}
}

// acceptInBackground drains a listener's Accept loop into a channel.
func acceptInBackground(ln net.Listener) <-chan net.Conn {
	accepted := make(chan net.Conn, 256)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				close(accepted)
				return
			}
			accepted <- conn
		}
	}()
	return accepted
}

// assertClosedPromptly proves the peer closed the connection instead of leaving
// it open: the read must fail immediately and not by deadline.
func assertClosedPromptly(t *testing.T, conn net.Conn) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(guardTestDeadline)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("connection was not closed by the guard")
	} else if errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal("connection was still open after the deadline, want an immediate close")
	}
}

// dialLoopback dials addr with a bounded timeout.
func dialLoopback(t *testing.T, addr string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, guardTestDeadline)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// TestGuardListenerCapPlusFiftySequential admits and releases cap+50 sequential
// connections: every one is served, every slot is returned exactly once, and
// nothing is counted as dropped.
func TestGuardListenerCapPlusFiftySequential(t *testing.T) {
	env := newTestEnv(t)
	s := env.server
	dropped := s.metrics.ControlConnectionsDroppedTotal
	inUse := s.metrics.ControlConnectionsInUse.WithLabelValues("public")

	guard := newConnGuard(16, 0, 0, dropped, inUse)
	if guard == nil {
		t.Fatal("a positive cap must install a guard")
	}
	ln := listenLoopback(t)
	accepted := acceptInBackground(guard.wrapListener(ln))

	const total = 66 // cap (16) + 50
	before := testutil.ToFloat64(dropped)
	for i := 0; i < total; i++ {
		client := dialLoopback(t, ln.Addr().String())
		serverConn := receiveAccepted(t, accepted)
		if got := guard.len(); got != 1 {
			t.Fatalf("after accept %d the guard holds %d slots, want 1", i+1, got)
		}
		_ = serverConn.Close()
		_ = client.Close()
	}

	waitFor(t, "all slots released", func() bool { return guard.len() == 0 })
	if got := guard.releases.Load(); got != total {
		t.Fatalf("releases = %d, want %d (exactly one release per admitted connection)", got, total)
	}
	if got := testutil.ToFloat64(inUse); got != 0 {
		t.Fatalf("in-use gauge = %v, want 0", got)
	}
	if got := testutil.ToFloat64(dropped) - before; got != 0 {
		t.Fatalf("dropped counter delta = %v, want 0", got)
	}
}

// TestGuardConnDoubleCloseExactlyOnce proves the sync.Once release: closing an
// admitted connection twice frees its slot once.
func TestGuardConnDoubleCloseExactlyOnce(t *testing.T) {
	env := newTestEnv(t)
	guard := newConnGuard(4, 0, 0, env.server.metrics.ControlConnectionsDroppedTotal,
		env.server.metrics.ControlConnectionsInUse.WithLabelValues("public"))
	if guard == nil {
		t.Fatal("a positive cap must install a guard")
	}
	client, serverSide := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })

	if !guard.acquire() {
		t.Fatal("acquire below the cap must succeed")
	}
	conn := &guardConn{Conn: serverSide, guard: guard}
	if err := conn.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	_ = conn.Close() // further closes must not release another slot
	_ = conn.Close()

	if got := guard.releases.Load(); got != 1 {
		t.Fatalf("releases = %d, want 1", got)
	}
	if got := guard.len(); got != 0 {
		t.Fatalf("guard still holds %d slots, want 0", got)
	}
}

// TestGuardListenerOverCapDropsImmediately proves an over-cap connection is
// closed at accept time (no request is ever served), is counted, and does not
// stop the accept loop from admitting later connections.
func TestGuardListenerOverCapDropsImmediately(t *testing.T) {
	env := newTestEnv(t)
	s := env.server
	dropped := s.metrics.ControlConnectionsDroppedTotal
	guard := newConnGuard(2, 0, 0, dropped, s.metrics.ControlConnectionsInUse.WithLabelValues("public"))
	if guard == nil {
		t.Fatal("a positive cap must install a guard")
	}
	ln := listenLoopback(t)
	accepted := acceptInBackground(guard.wrapListener(ln))
	addr := ln.Addr().String()

	held := make([]net.Conn, 0, 2)
	for i := 0; i < 2; i++ {
		_ = dialLoopback(t, addr)
		held = append(held, receiveAccepted(t, accepted))
	}
	if got := guard.len(); got != 2 {
		t.Fatalf("guard holds %d slots, want 2", got)
	}

	before := testutil.ToFloat64(dropped)
	const overCap = 3
	for i := 0; i < overCap; i++ {
		assertClosedPromptly(t, dialLoopback(t, addr))
	}
	waitFor(t, "over-cap drops counted", func() bool {
		return testutil.ToFloat64(dropped)-before == overCap
	})
	if got := guard.len(); got != 2 {
		t.Fatalf("guard holds %d slots while 2 are held, want 2", got)
	}

	// The accept loop is still alive: releasing one slot admits a new client.
	_ = held[0].Close()
	waitFor(t, "released slot", func() bool { return guard.len() == 1 })
	_ = dialLoopback(t, addr)
	_ = receiveAccepted(t, accepted).Close()
}

// TestConcurrentOverCap proves 64 concurrent over-cap dials against a cap of 8
// are all dropped and counted, that the held slots stay held, and that the
// listener recovers once the slots are released.
func TestConcurrentOverCap(t *testing.T) {
	env := newTestEnv(t)
	s := env.server
	dropped := s.metrics.ControlConnectionsDroppedTotal
	guard := newConnGuard(8, 0, 0, dropped, s.metrics.ControlConnectionsInUse.WithLabelValues("public"))
	if guard == nil {
		t.Fatal("a positive cap must install a guard")
	}
	ln := listenLoopback(t)
	accepted := acceptInBackground(guard.wrapListener(ln))
	addr := ln.Addr().String()

	held := make([]net.Conn, 0, 8)
	for i := 0; i < 8; i++ {
		_ = dialLoopback(t, addr)
		held = append(held, receiveAccepted(t, accepted))
	}

	before := testutil.ToFloat64(dropped)
	const burst = 64
	var wg sync.WaitGroup
	closed := make(chan bool, burst)
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := net.DialTimeout("tcp", addr, guardTestDeadline)
			if err != nil {
				closed <- false
				return
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetReadDeadline(time.Now().Add(guardTestDeadline))
			_, err = conn.Read(make([]byte, 1))
			closed <- err != nil && !errors.Is(err, os.ErrDeadlineExceeded)
		}()
	}
	wg.Wait()
	close(closed)
	droppedConns := 0
	for wasClosed := range closed {
		if wasClosed {
			droppedConns++
		}
	}
	if droppedConns != burst {
		t.Fatalf("%d/%d over-cap connections were closed, want all of them", droppedConns, burst)
	}
	waitFor(t, "burst drops counted", func() bool {
		return testutil.ToFloat64(dropped)-before == burst
	})
	if got := guard.len(); got != 8 {
		t.Fatalf("guard holds %d slots, want the cap of 8", got)
	}

	for _, conn := range held {
		_ = conn.Close()
	}
	waitFor(t, "all held slots released", func() bool { return guard.len() == 0 })
	_ = dialLoopback(t, addr)
	_ = receiveAccepted(t, accepted).Close()
}

// TestIndependentInternalGuard proves the public and internal listeners keep
// independent semaphores and independent in-use gauge series.
func TestIndependentInternalGuard(t *testing.T) {
	env := newTestEnv(t)
	s := env.server
	dropped := s.metrics.ControlConnectionsDroppedTotal
	publicGauge := s.metrics.ControlConnectionsInUse.WithLabelValues("public")
	internalGauge := s.metrics.ControlConnectionsInUse.WithLabelValues("internal")

	publicGuard := newConnGuard(2, 0, 0, dropped, publicGauge)
	internalGuard := newConnGuard(2, 0, 0, dropped, internalGauge)
	if publicGuard == nil || internalGuard == nil {
		t.Fatal("a positive cap must install a guard on both listeners")
	}

	for i := 0; i < 2; i++ {
		if !publicGuard.acquire() {
			t.Fatal("the public guard must admit up to its cap")
		}
		if !internalGuard.acquire() {
			t.Fatal("the internal guard must admit up to its cap independently of the public one")
		}
	}
	if publicGuard.acquire() {
		t.Fatal("the public guard must reject above its cap")
	}
	if internalGuard.acquire() {
		t.Fatal("the internal guard must reject above its cap")
	}

	publicGuard.release()
	internalGuard.release()
	if got := testutil.ToFloat64(publicGauge); got != 1 {
		t.Fatalf("public in-use gauge = %v, want 1", got)
	}
	if got := testutil.ToFloat64(internalGauge); got != 1 {
		t.Fatalf("internal in-use gauge = %v, want 1", got)
	}
}

// TestInternalControlListenerGuardIsIndependent proves the wiring (not just the
// guard type): the internal control listener's wrapped Accept drops above its
// own cap while the public guard stays untouched.
func TestInternalControlListenerGuardIsIndependent(t *testing.T) {
	ca, err := repository.NewMintingCA(time.Hour)
	if err != nil {
		t.Fatalf("NewMintingCA: %v", err)
	}
	certPEM, keyPEM, err := ca.IssueServerCertificate(
		"supervisor-internal", "dagger-kubernetes",
		[]string{"internal-control.test"}, time.Hour,
	)
	if err != nil {
		t.Fatalf("IssueServerCertificate: %v", err)
	}
	leaf, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("X509KeyPair: %v", err)
	}

	env := newTestEnv(t)
	s := env.server
	s.cfg.ControlAddr = ":8080"
	s.cfg.InternalTLSCert = &leaf
	s.cfg.MaxControlConns = 2
	s.cfg.InternalListener = listenLoopback(t)

	s.startInternalControlListener()
	if s.internalListener == nil {
		t.Fatal("internal listener not bound")
	}
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), guardTestDeadline)
		defer cancel()
		_ = s.Shutdown(shutdownCtx)
	})

	internalGuard := s.guardFor(true)
	if internalGuard == nil {
		t.Fatal("the internal listener must install a guard when a cap is configured")
	}
	addr := s.internalListener.Addr().String()

	// These connections stay in the TLS handshake (no client hello), so each
	// one holds its slot.
	before := testutil.ToFloat64(s.metrics.ControlConnectionsDroppedTotal)
	held := make([]net.Conn, 0, 2)
	for i := 0; i < 2; i++ {
		held = append(held, dialLoopback(t, addr))
	}
	waitFor(t, "internal slots held", func() bool { return internalGuard.len() == 2 })

	assertClosedPromptly(t, dialLoopback(t, addr))
	waitFor(t, "internal over-cap drop counted", func() bool {
		return testutil.ToFloat64(s.metrics.ControlConnectionsDroppedTotal)-before == 1
	})
	if got := s.guardFor(false).len(); got != 0 {
		t.Fatalf("public guard holds %d slots, want 0 (independent of the internal cap)", got)
	}
	if got := testutil.ToFloat64(s.metrics.ControlConnectionsInUse.WithLabelValues("public")); got != 0 {
		t.Fatalf("public in-use gauge = %v, want 0", got)
	}
	for _, conn := range held {
		_ = conn.Close()
	}
}

// tlsControlServer is a real Hertz server on a real TLS listener whose control
// path is built exactly as production builds it: the guard wraps the listener
// below tls.Server and the standard transporter is pinned.
type tlsControlServer struct {
	srv        *Server
	hertz      *server.Hertz
	ln         net.Listener
	guard      *connGuard
	url        string
	baselineGo int
	stopOnce   sync.Once
}

// startTLSControlServer boots the TLS control server with the given cap; all
// four control timeouts are set to timeout. extraRoutes registers additional
// routes before the server starts.
func startTLSControlServer(t *testing.T, limit int, timeout time.Duration, extraRoutes ...func(h *server.Hertz, s *Server)) *tlsControlServer {
	t.Helper()
	return startTLSControlServerTuned(t, nil, limit, timeout, extraRoutes...)
}

// startTLSControlServerTuned is startTLSControlServer with a hook that runs
// after the test env is built but BEFORE the guard is created, so a test can
// swap s.metrics (the guard binds its gauges at creation time).
func startTLSControlServerTuned(t *testing.T, tune func(s *Server), limit int, timeout time.Duration, extraRoutes ...func(h *server.Hertz, s *Server)) *tlsControlServer {
	t.Helper()
	s := newTestEnv(t).server
	if tune != nil {
		tune(s)
	}
	s.cfg.MaxControlConns = limit
	s.cfg.LivezWatchdogThreshold = 0
	s.cfg.ControlReadTimeout = timeout
	s.cfg.ControlWriteTimeout = timeout
	s.cfg.ControlIdleTimeout = timeout
	s.cfg.ControlKeepAliveTimeout = timeout

	leaf := selfSignedLeaf(t, "control.test")
	ln := listenLoopback(t)
	guard := s.guardFor(false)
	if guard == nil {
		t.Fatalf("cap %d must install a guard", limit)
	}
	opts, err := s.controlServerOptions(guard.wrapListener(ln))
	if err != nil {
		t.Fatalf("controlServerOptions: %v", err)
	}
	opts = append(opts, server.WithTLS(&tls.Config{
		Certificates: []tls.Certificate{leaf},
		MinVersion:   tls.VersionTLS12,
	}))
	h := server.Default(opts...)
	h.GET("/livez", s.handleLivez)
	for _, register := range extraRoutes {
		register(h, s)
	}

	srv := &tlsControlServer{
		srv:        s,
		hertz:      h,
		ln:         ln,
		guard:      guard,
		url:        fmt.Sprintf("https://%s/livez", ln.Addr().String()),
		baselineGo: runtime.NumGoroutine(),
	}
	t.Cleanup(func() { srv.stop(t) })
	go func() { _ = h.Run() }()

	// A served request implies Init() ran, so the transporter is observable now.
	client := srv.client(false)
	defer client.CloseIdleConnections()
	deadline := time.Now().Add(guardTestDeadline)
	for {
		resp, reqErr := client.Get(srv.url)
		if reqErr == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("TLS control server never served /livez: %v", reqErr)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := h.GetTransporterName(); got != "standard" {
		t.Fatalf("transporter = %q, want \"standard\" (netpoll cannot serve a wrapped listener)", got)
	}
	waitFor(t, "readiness connections released", func() bool { return guard.len() == 0 })
	return srv
}

// client builds an HTTPS client; keepAlive=false uses a fresh connection per
// request (the production /livez probe shape).
func (h *tlsControlServer) client(keepAlive bool) *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			// #nosec G402 -- throwaway self-signed leaf on a loopback listener.
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12},
			DisableKeepAlives: !keepAlive,
			MaxConnsPerHost:   1,
		},
	}
}

// stop shuts the server down once with a timed context.
func (h *tlsControlServer) stop(t *testing.T) {
	t.Helper()
	h.stopOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), guardTestDeadline)
		defer cancel()
		if err := h.hertz.Shutdown(ctx); err != nil {
			t.Logf("control server shutdown: %v", err)
		}
	})
}

// waitBelowCap blocks until at least one slot is free, so a slot leak surfaces
// as a clear failure instead of a request being dropped as over-cap.
func (h *tlsControlServer) waitBelowCap(t *testing.T, limit int) {
	t.Helper()
	waitFor(t, "a free connection slot", func() bool { return h.guard.len() < limit })
}

// probeSequential issues n sequential fresh-connection GETs and requires 200.
func (h *tlsControlServer) probeSequential(t *testing.T, limit, n int) {
	t.Helper()
	client := h.client(false)
	defer client.CloseIdleConnections()
	for i := 0; i < n; i++ {
		h.waitBelowCap(t, limit)
		resp, err := client.Get(h.url)
		if err != nil {
			t.Fatalf("request %d/%d: %v", i+1, n, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d/%d status = %d, want 200", i+1, n, resp.StatusCode)
		}
	}
}

// TestControlServerRealTLSSequentialOverCap is the regression that catches the
// slot leak: a real TLS control server with a small cap serves cap+200
// sequential fresh-connection requests with zero drops and returns to zero
// in-use connections afterwards.
func TestControlServerRealTLSSequentialOverCap(t *testing.T) {
	const limit = 32
	srv := startTLSControlServer(t, limit, guardDefaultTimeout)
	dropped := srv.srv.metrics.ControlConnectionsDroppedTotal
	inUse := srv.srv.metrics.ControlConnectionsInUse.WithLabelValues("public")

	before := testutil.ToFloat64(dropped)
	srv.probeSequential(t, limit, limit+200)

	waitFor(t, "slots released after the sequential probe", func() bool { return srv.guard.len() == 0 })
	if got := testutil.ToFloat64(inUse); got != 0 {
		t.Fatalf("in-use gauge = %v after the probe, want 0", got)
	}
	if got := testutil.ToFloat64(dropped) - before; got != 0 {
		t.Fatalf("dropped counter delta = %v, want 0 (a leak would drop the excess)", got)
	}

	// Goroutine-leak check: shutting the server down must release the accept
	// loop and every per-connection goroutine. The regression this guards
	// against leaks one goroutine and one slot per connection.
	srv.stop(t)
	waitFor(t, "server goroutines to exit", func() bool {
		// A small tolerance covers runtime/http bookkeeping goroutines.
		return runtime.NumGoroutine() <= srv.baselineGo+4
	})
}

// TestControlServerRealTLSFullCap4096 runs the same probe at the production cap
// (4096): 4096+200 sequential fresh TLS connections on one server.
func TestControlServerRealTLSFullCap4096(t *testing.T) {
	if testing.Short() {
		t.Skip("full 4096 sequential TLS probe runs in non-short mode (CI runs go test -race without -short)")
	}
	const limit = 4096
	srv := startTLSControlServer(t, limit, guardDefaultTimeout)
	dropped := srv.srv.metrics.ControlConnectionsDroppedTotal
	inUse := srv.srv.metrics.ControlConnectionsInUse.WithLabelValues("public")

	before := testutil.ToFloat64(dropped)
	srv.probeSequential(t, limit, limit+200)

	waitFor(t, "production-cap slots released", func() bool { return srv.guard.len() == 0 })
	if got := testutil.ToFloat64(inUse); got != 0 {
		t.Fatalf("in-use gauge = %v after the probe, want 0", got)
	}
	if got := testutil.ToFloat64(dropped) - before; got != 0 {
		t.Fatalf("dropped counter delta = %v, want 0", got)
	}
}

// TestKeepAliveConnectionHoldsOneSlot proves 500 requests on a single
// keep-alive connection hold exactly one slot for the whole connection.
func TestKeepAliveConnectionHoldsOneSlot(t *testing.T) {
	const limit = 8
	srv := startTLSControlServer(t, limit, guardDefaultTimeout)
	inUse := srv.srv.metrics.ControlConnectionsInUse.WithLabelValues("public")

	client := srv.client(true)
	for i := 0; i < 500; i++ {
		resp, err := client.Get(srv.url)
		if err != nil {
			t.Fatalf("request %d: %v", i+1, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200", i+1, resp.StatusCode)
		}
		if i == 0 || i == 250 || i == 499 {
			if got := srv.guard.len(); got != 1 {
				t.Fatalf("guard holds %d slots after request %d, want exactly 1", got, i+1)
			}
			if got := testutil.ToFloat64(inUse); got != 1 {
				t.Fatalf("in-use gauge = %v after request %d, want 1", got, i+1)
			}
		}
	}
	client.CloseIdleConnections()
	waitFor(t, "keep-alive slot released on client close", func() bool {
		return srv.guard.len() == 0 && testutil.ToFloat64(inUse) == 0
	})
}

// TestClientAndServerShutdownRelease proves both a client disconnect and a
// server shutdown release the slots they held.
func TestClientAndServerShutdownRelease(t *testing.T) {
	const limit = 16
	srv := startTLSControlServer(t, limit, guardDefaultTimeout)
	inUse := srv.srv.metrics.ControlConnectionsInUse.WithLabelValues("public")
	addr := srv.ln.Addr().String()

	clients := make([]net.Conn, 0, 4)
	for i := 0; i < 4; i++ {
		clients = append(clients, dialLoopback(t, addr))
	}
	waitFor(t, "client slots held", func() bool { return srv.guard.len() == 4 })
	for _, conn := range clients {
		_ = conn.Close()
	}
	waitFor(t, "client slots released", func() bool { return srv.guard.len() == 0 })

	// Shutdown closes the listener; the still-open connections release their
	// slots when their clients go away.
	again := make([]net.Conn, 0, 4)
	for i := 0; i < 4; i++ {
		again = append(again, dialLoopback(t, addr))
	}
	waitFor(t, "shutdown slots held", func() bool { return srv.guard.len() == 4 })
	for _, conn := range again {
		_ = conn.Close()
	}
	srv.stop(t)
	waitFor(t, "slots released after shutdown", func() bool {
		return srv.guard.len() == 0 && testutil.ToFloat64(inUse) == 0
	})
}

// tlsDialLoopback dials addr and completes the TLS handshake against the
// self-signed test leaf.
func tlsDialLoopback(t *testing.T, addr string) *tls.Conn {
	t.Helper()
	conn, err := tls.Dial("tcp", addr, &tls.Config{
		// #nosec G402 -- throwaway self-signed leaf on a loopback listener.
		InsecureSkipVerify: true,
		MinVersion:         tls.VersionTLS12,
	})
	if err != nil {
		t.Fatalf("tls dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// assertClosedByServerWithin proves the server (not the client deadline)
// closed the connection: reads must fail (after draining any buffered bytes)
// before clientDeadline elapses and must not fail with os.ErrDeadlineExceeded.
func assertClosedByServerWithin(t *testing.T, conn net.Conn, clientDeadline, wantBound time.Duration) {
	t.Helper()
	start := time.Now()
	if err := conn.SetReadDeadline(time.Now().Add(clientDeadline)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	buf := make([]byte, 4096)
	for {
		_, err := conn.Read(buf)
		if err == nil {
			continue // buffered response bytes; keep draining
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("connection still open after %v, want the server to close it within %v", clientDeadline, wantBound)
		}
		break // EOF or reset: the server closed the connection
	}
	if elapsed := time.Since(start); elapsed > wantBound {
		t.Fatalf("server closed the connection after %v, want within %v", elapsed, wantBound)
	}
}

// TestFirstRequestMidHeaderStallReleased is the SEC-004 first-request
// slowloris regression: a client that completes the TLS handshake, sends an
// incomplete first request and then stalls must not hold its connection slot
// forever. Hertz's pinned standard transporter applies ReadTimeout/IdleTimeout
// only from the SECOND request on a connection (pkg/protocol/http1/server.go,
// "if connRequestNum > 1"), and ALPN is disabled by default so the TLS
// handshake is unbounded too — the listener wrapper must supply the bound.
func TestFirstRequestMidHeaderStallReleased(t *testing.T) {
	const limit = 8
	const stallBound = 500 * time.Millisecond
	srv := startTLSControlServer(t, limit, stallBound)
	inUse := srv.srv.metrics.ControlConnectionsInUse.WithLabelValues("public")

	conn := tlsDialLoopback(t, srv.ln.Addr().String())
	// Incomplete first request: headers never terminated, then stall.
	if _, err := conn.Write([]byte("GET /livez HTTP/1.1\r\nHost: control\r\n")); err != nil {
		t.Fatalf("write partial headers: %v", err)
	}
	waitFor(t, "stalled first request to hold its slot", func() bool { return srv.guard.len() == 1 })

	assertClosedByServerWithin(t, conn, 5*stallBound, 4*stallBound)
	waitFor(t, "stalled first request slot released", func() bool { return srv.guard.len() == 0 })
	if got := testutil.ToFloat64(inUse); got != 0 {
		t.Fatalf("in-use gauge = %v after the stalled first request, want 0", got)
	}
}

// TestFirstRequestPreHandshakeStallReleased proves a client that connects and
// never sends a TLS ClientHello cannot hold its slot forever: the accept-time
// read deadline bounds the pre-handshake phase too.
func TestFirstRequestPreHandshakeStallReleased(t *testing.T) {
	const limit = 8
	const stallBound = 500 * time.Millisecond
	srv := startTLSControlServer(t, limit, stallBound)

	conn := dialLoopback(t, srv.ln.Addr().String())
	waitFor(t, "pre-handshake connection to hold its slot", func() bool { return srv.guard.len() == 1 })

	assertClosedByServerWithin(t, conn, 5*stallBound, 4*stallBound)
	waitFor(t, "pre-handshake slot released", func() bool { return srv.guard.len() == 0 })
}

// TestStalledResponseReaderReleased proves the other half of the slow-client
// hole: a client that sends a complete request and then never reads the
// (unbounded streamed) response cannot pin its slot either — the wrapper
// enforces the configured write timeout per write, because Hertz v0.10.5 never
// applies WriteTimeout on the server side (only its client does).
func TestStalledResponseReaderReleased(t *testing.T) {
	const limit = 8
	const stallBound = 500 * time.Millisecond
	srv := startTLSControlServer(t, limit, stallBound, func(h *server.Hertz, _ *Server) {
		h.GET("/flood", func(_ context.Context, c *app.RequestContext) {
			c.SetStatusCode(http.StatusOK)
			c.Response.Header.Set("Content-Type", "application/octet-stream")
			c.Response.ImmediateHeaderFlush = true
			pr, pw := io.Pipe()
			c.SetBodyStream(pr, -1)
			go func() {
				defer pw.Close()
				chunk := make([]byte, 64*1024)
				for {
					if _, err := pw.Write(chunk); err != nil {
						return
					}
				}
			}()
		})
	})

	conn := tlsDialLoopback(t, srv.ln.Addr().String())
	if _, err := conn.Write([]byte("GET /flood HTTP/1.1\r\nHost: control\r\n\r\n")); err != nil {
		t.Fatalf("write request: %v", err)
	}
	waitFor(t, "flooded response to hold its slot", func() bool { return srv.guard.len() == 1 })

	// Never read the response while the server fills the socket buffers: its
	// writes must hit the write timeout and close the connection, releasing
	// the slot. Only then does the client drain what was buffered.
	time.Sleep(3 * stallBound)
	assertClosedByServerWithin(t, conn, 6*stallBound, 5*stallBound)
	waitFor(t, "flooded slot released", func() bool { return srv.guard.len() == 0 })
}

// TestFirstReadDeadlineSparesSlowFirstResponses proves the accept-time read
// deadline does not cut legitimate first responses that legitimately take
// longer than the deadline to stream: the deadline only bounds reads, so a
// slow streamed response (SSE/OTLP-stream shape) outliving it completes.
func TestFirstReadDeadlineSparesSlowFirstResponses(t *testing.T) {
	const limit = 8
	const stallBound = 300 * time.Millisecond
	srv := startTLSControlServer(t, limit, stallBound, func(h *server.Hertz, _ *Server) {
		h.GET("/slow", func(_ context.Context, c *app.RequestContext) {
			c.SetStatusCode(http.StatusOK)
			c.Response.Header.Set("Content-Type", "text/plain")
			c.Response.ImmediateHeaderFlush = true
			pr, pw := io.Pipe()
			c.SetBodyStream(pr, -1)
			go func() {
				defer pw.Close()
				for i := 0; i < 4; i++ {
					time.Sleep(stallBound)
					if _, err := pw.Write([]byte("chunk\n")); err != nil {
						return
					}
				}
			}()
		})
	})

	client := srv.client(false)
	defer client.CloseIdleConnections()
	start := time.Now()
	resp, err := client.Get(fmt.Sprintf("https://%s/slow", srv.ln.Addr().String()))
	if err != nil {
		t.Fatalf("GET /slow: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read streamed body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /slow status = %d, want 200", resp.StatusCode)
	}
	if string(body) != "chunk\nchunk\nchunk\nchunk\n" {
		t.Fatalf("streamed body = %q, want four chunks", body)
	}
	if elapsed := time.Since(start); elapsed < 3*stallBound {
		t.Fatalf("streamed response finished in %v, want it to outlive the %v read deadline", elapsed, stallBound)
	}
	waitFor(t, "slow-stream slot released", func() bool { return srv.guard.len() == 0 })
}

// TestGuardConnDeadlineDelegation pins that guardConn forwards deadline
// changes to the underlying connection: Hertz clears read/write deadlines for
// hijacked connections (e.g. the remote-cache WebSocket upgrade, which calls
// SetDeadline(time.Time{}) on the hijacked conn), and per-request deadline
// management from the second request on must reach the real socket.
func TestGuardConnDeadlineDelegation(t *testing.T) {
	env := newTestEnv(t)
	guard := newConnGuard(1, 0, 0, env.server.metrics.ControlConnectionsDroppedTotal, nil)
	if guard == nil {
		t.Fatal("a positive cap must install a guard")
	}
	ln := listenLoopback(t)
	accepted := acceptInBackground(guard.wrapListener(ln))

	client := dialLoopback(t, ln.Addr().String())
	serverConn := receiveAccepted(t, accepted)

	// A write deadline set through the wrapper bounds the underlying write:
	// writes into a non-reading peer keep going until one blocks and the
	// deadline fires.
	if err := serverConn.SetWriteDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatalf("set write deadline: %v", err)
	}
	errCh := make(chan error, 1)
	go func() {
		chunk := make([]byte, 64*1024)
		for {
			if _, werr := serverConn.Write(chunk); werr != nil {
				errCh <- werr
				return
			}
		}
	}()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("write loop ended without an error, want a deadline error")
		}
	case <-time.After(guardTestDeadline):
		t.Fatal("write never returned under the write deadline")
	}

	// Clearing deadlines through the wrapper clears them on the socket: a
	// subsequent write with the client draining succeeds.
	if err := serverConn.SetDeadline(time.Time{}); err != nil {
		t.Fatalf("clear deadline: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, werr := serverConn.Write([]byte("ok"))
		done <- werr
	}()
	buf := make([]byte, 2)
	if _, err := io.ReadFull(client, buf); err != nil {
		t.Fatalf("client read: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("write after clearing deadlines: %v", err)
	}
	_ = serverConn.Close()
}

// TestMetricsScrapeCountsItselfInUse pins the live-proof semantics of the
// in-use gauge (SEC-004): a scrape of the PUBLIC /metrics endpoint is itself a
// public control connection, so an otherwise-idle pod reports
// dagger_kubernetes_control_connections_in_use{listener="public"} == 1 —
// never 0 — for as long as the scrape response is being rendered. Repeated
// sequential scrapes must keep reporting exactly 1 (a slot leak would make
// the value grow without returning), and every scrape must release its slot.
// The listener="public" == 0 assertion is only observable from a scrape of the
// OTHER (internal, mTLS) listener, which holds an internal slot instead.
func TestMetricsScrapeCountsItselfInUse(t *testing.T) {
	const limit = 8
	srv := startTLSControlServerTuned(t, func(s *Server) {
		// handleMetrics serves the process-wide default registry
		// (promhttp.Handler()), exactly as production wires it
		// (cmd/api/main.go registers the metrics there), so make this
		// server's guard gauges observable in the exposition.
		s.metrics = observ.NewMetrics(prometheus.DefaultRegisterer)
	}, limit, guardDefaultTimeout, func(h *server.Hertz, s *Server) {
		h.GET("/metrics", s.handleMetrics)
	})
	dropped := srv.srv.metrics.ControlConnectionsDroppedTotal
	metricsURL := fmt.Sprintf("https://%s/metrics", srv.ln.Addr().String())

	scrapeInUse := func(t *testing.T) float64 {
		t.Helper()
		client := srv.client(false)
		defer client.CloseIdleConnections()
		resp, err := client.Get(metricsURL)
		if err != nil {
			t.Fatalf("GET /metrics: %v", err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("read /metrics body: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /metrics status = %d, want 200", resp.StatusCode)
		}
		const prefix = `dagger_kubernetes_control_connections_in_use{listener="public"}`
		for _, line := range strings.Split(string(body), "\n") {
			if after, ok := strings.CutPrefix(line, prefix); ok {
				v, perr := strconv.ParseFloat(strings.TrimSpace(after), 64)
				if perr != nil {
					t.Fatalf("parse in-use gauge line %q: %v", line, perr)
				}
				return v
			}
		}
		t.Fatalf("in-use gauge missing from /metrics exposition:\n%s", body)
		return -1
	}

	before := testutil.ToFloat64(dropped)
	for i := 0; i < 3; i++ {
		if got := scrapeInUse(t); got != 1 {
			t.Fatalf("scrape %d reported in_use{public} = %v, want exactly 1 (the scrape's own connection)", i+1, got)
		}
		waitFor(t, "scrape slot released", func() bool { return srv.guard.len() == 0 })
	}
	if got := testutil.ToFloat64(dropped) - before; got != 0 {
		t.Fatalf("dropped counter delta = %v across scrapes, want 0", got)
	}
}

// TestDirectLiteralServerStillCapped is the fail-closed regression: a Server
// built without NewServer (direct struct literal, as tests and future callers
// do) still installs the cap on the listener path.
func TestDirectLiteralServerStillCapped(t *testing.T) {
	s := &Server{
		cfg: &ServerConfig{
			MaxControlConns: 4,
			ControlAddr:     ":0",
		},
		metrics: observ.NewMetrics(nil),
		logger:  observ.NewTestLogger(),
	}

	ln := listenLoopback(t)
	guard := s.guardFor(false)
	if guard == nil {
		t.Fatal("a direct-literal Server must still install the connection cap")
	}
	opts, err := s.controlServerOptions(guard.wrapListener(ln))
	if err != nil {
		t.Fatalf("controlServerOptions: %v", err)
	}
	h := server.Default(opts...)
	h.GET("/livez", s.handleLivez)
	go func() { _ = h.Run() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), guardTestDeadline)
		defer cancel()
		_ = h.Shutdown(ctx)
	})

	addr := ln.Addr().String()
	deadline := time.Now().Add(guardTestDeadline)
	for {
		conn, dialErr := net.DialTimeout("tcp", addr, time.Second)
		if dialErr == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server never accepted: %v", dialErr)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// A successful dial only proves the kernel queued the probe; wait for Hertz
	// to accept and release it before taking the dropped-counter baseline.
	waitFor(t, "probe connection released", func() bool {
		return guard.releases.Load() == 1 && guard.len() == 0
	})

	dropped := s.metrics.ControlConnectionsDroppedTotal
	inUse := s.metrics.ControlConnectionsInUse.WithLabelValues("public")
	before := testutil.ToFloat64(dropped)
	held := make([]net.Conn, 0, 4)
	for i := 0; i < 4; i++ {
		held = append(held, dialLoopback(t, addr))
	}
	waitFor(t, "direct-literal cap saturated", func() bool { return guard.len() == 4 })

	assertClosedPromptly(t, dialLoopback(t, addr))
	waitFor(t, "direct-literal over-cap drop counted", func() bool {
		return testutil.ToFloat64(dropped)-before == 1
	})
	if got := testutil.ToFloat64(inUse); got != 4 {
		t.Fatalf("in-use gauge = %v, want 4", got)
	}
	for _, conn := range held {
		_ = conn.Close()
	}
	waitFor(t, "direct-literal slots released", func() bool { return guard.len() == 0 })
}

// TestStreamingSSEConnectionHoldsOneSlot proves a long-lived streaming
// connection (SSE `GET /api/v1/traces/live`) holds exactly one slot for its
// lifetime and releases it once the client goes away — the case a
// request-counting limiter would miss.
func TestStreamingSSEConnectionHoldsOneSlot(t *testing.T) {
	env := newTestEnv(t)
	s := env.server
	s.cfg.MaxControlConns = 8
	s.cfg.LivezWatchdogThreshold = 0
	// A short first-read deadline proves the accept-time bound does not cut a
	// long-lived stream: the SSE connection below stays open for far longer
	// than the deadline because the wrapper's deadline only bounds reads.
	s.cfg.ControlReadTimeout = 250 * time.Millisecond
	s.cfg.ControlListener = listenLoopback(t)
	s.cfg.DataListener = listenLoopback(t)

	ca, err := repository.NewMintingCA(2 * time.Hour)
	if err != nil {
		t.Fatalf("NewMintingCA: %v", err)
	}
	certPEM, keyPEM, err := ca.IssueServerCertificate("localhost", "dagger-kubernetes", []string{"localhost"}, time.Hour)
	if err != nil {
		t.Fatalf("IssueServerCertificate: %v", err)
	}
	dataCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("X509KeyPair: %v", err)
	}

	startCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.Start(startCtx, dataCert); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), guardTestDeadline)
		defer shutdownCancel()
		_ = s.Shutdown(shutdownCtx)
	})

	guard := s.guardFor(false)
	if guard == nil {
		t.Fatal("a positive cap must install a guard")
	}
	inUse := s.metrics.ControlConnectionsInUse.WithLabelValues("public")
	base := fmt.Sprintf("http://%s", s.cfg.ControlListener.Addr().String())
	bearer := env.loginAsAdmin(t)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, base+"/api/v1/traces/live", http.NoBody)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", bearer)

	// The SSE response headers are flushed by the first stream write, so the
	// request is issued in the background while the hub is nudged.
	sseClient := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	type sseResult struct {
		resp *http.Response
		err  error
	}
	results := make(chan sseResult, 1)
	go func() {
		//nolint:bodyclose // the response body is closed by the test after the assertions.
		resp, doErr := sseClient.Do(req)
		results <- sseResult{resp: resp, err: doErr}
	}()

	var resp *http.Response
	deadline := time.Now().Add(guardTestDeadline)
	for resp == nil {
		s.liveHub.Broadcast(domain.PipelinesTopic, map[string]string{"type": "pipelines_update"})
		select {
		case r := <-results:
			if r.err != nil {
				t.Fatalf("GET /api/v1/traces/live: %v", r.err)
			}
			resp = r.resp
		case <-time.After(20 * time.Millisecond):
		}
		if resp == nil && time.Now().After(deadline) {
			t.Fatal("the SSE stream never started")
		}
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		t.Fatalf("SSE status = %d, want 200", resp.StatusCode)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })

	waitFor(t, "the SSE stream to hold exactly one slot", func() bool { return guard.len() == 1 })
	if got := testutil.ToFloat64(inUse); got != 1 {
		t.Fatalf("in-use gauge = %v with one open SSE stream, want 1", got)
	}

	// The stream must outlive the first-read deadline (reads only happen for
	// the request head, which completed long ago) and keep its slot.
	time.Sleep(3 * s.cfg.ControlReadTimeout)
	if got := guard.len(); got != 1 {
		t.Fatalf("guard holds %d slots after outliving the read deadline, want 1 (stream must not be cut)", got)
	}

	// The stream must not consume the remaining capacity: ordinary requests are
	// still served while it is open.
	plain := &http.Client{Timeout: guardTestDeadline, Transport: &http.Transport{DisableKeepAlives: true}}
	healthResp, err := plain.Get(base + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz with an open SSE stream: %v", err)
	}
	_, _ = io.Copy(io.Discard, healthResp.Body)
	_ = healthResp.Body.Close()
	if healthResp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz status = %d with an open SSE stream, want 200", healthResp.StatusCode)
	}
	plain.CloseIdleConnections()

	// Closing the client ends the stream: the SSE write pump fails, the handler
	// returns, and the slot is released.
	_ = resp.Body.Close()
	deadline = time.Now().Add(guardTestDeadline)
	for {
		s.liveHub.Broadcast(domain.PipelinesTopic, map[string]string{"type": "pipelines_update"})
		if guard.len() == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the SSE slot was never released after the client closed")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := testutil.ToFloat64(inUse); got != 0 {
		t.Fatalf("in-use gauge = %v after the SSE stream closed, want 0", got)
	}
}

// TestControlServerOptionsRequiresListenerAndPinsTransporter pins the two
// contract points of controlServerOptions that the guard depends on: a listener
// is mandatory and the standard transporter is always selected.
func TestControlServerOptionsRequiresListenerAndPinsTransporter(t *testing.T) {
	env := newTestEnv(t)
	if _, err := env.server.controlServerOptions(nil); err == nil {
		t.Fatal("controlServerOptions(nil) must fail")
	}

	ln := listenLoopback(t)
	opts, err := env.server.controlServerOptions(env.server.guardFor(false).wrapListener(ln))
	if err != nil {
		t.Fatalf("controlServerOptions: %v", err)
	}
	h := server.Default(opts...)
	h.GET("/livez", env.server.handleLivez)
	go func() { _ = h.Run() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), guardTestDeadline)
		defer cancel()
		_ = h.Shutdown(ctx)
	})

	deadline := time.Now().Add(guardTestDeadline)
	for {
		conn, dialErr := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
		if dialErr == nil {
			if _, writeErr := conn.Write([]byte("GET /livez HTTP/1.1\r\nHost: control\r\nConnection: close\r\n\r\n")); writeErr == nil {
				_ = conn.SetReadDeadline(time.Now().Add(guardTestDeadline))
				resp, readErr := http.ReadResponse(bufio.NewReader(conn), nil)
				if readErr == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					_ = conn.Close()
					if resp.StatusCode == http.StatusOK {
						break
					}
				}
			}
			_ = conn.Close()
		}
		if time.Now().After(deadline) {
			t.Fatalf("plaintext control listener never served /livez: %v", dialErr)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := h.GetTransporterName(); got != "standard" {
		t.Fatalf("transporter = %q, want \"standard\"", got)
	}
}
