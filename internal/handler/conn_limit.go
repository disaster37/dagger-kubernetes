package handler

import (
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/config"
	"github.com/cloudwego/hertz/pkg/network/standard"
	"github.com/prometheus/client_golang/prometheus"
)

// errControlListenerRequired is returned when no control listener is available:
// the caller binds it (or receives it pre-bound) and wraps it before handing it
// to Hertz.
var errControlListenerRequired = errors.New("control listener is required")

// connGuard bounds the number of concurrently served control-plane connections
// with a counting semaphore (SEC-004). A connection that arrives while the cap
// is already reached is closed immediately (and counted) instead of consuming
// per-connection buffers and a request slot, so a connection flood cannot pin
// control-plane resources. The accept loop itself is never blocked.
//
// The guard is applied by guardListener, a net.Listener wrapper installed BELOW
// tls.Server, and every slot is released from guardConn.Close. It is
// deliberately NOT a Hertz OnConnect hook: release through the per-connection
// context requires SenseClientDisconnection, whose connstate registration fails
// for TLS connections (`*crypto/tls.Conn` is not a syscall.Conn), so the context
// was never cancelled and one slot leaked per closed TLS connection until the
// cap was exhausted. Close(), by contrast, fires on client disconnect
// (read error -> Serve returns -> conn.Close), on server-side timeout close,
// and on shutdown — with the same path for plaintext and TLS.
type connGuard struct {
	sem chan struct{} // nil when only timeouts are configured (cap disabled)
	// firstReadTimeout bounds the whole pre-first-response phase of an
	// admitted connection (SEC-004); writeTimeout bounds each write to a
	// stalled response reader. See newConnGuard.
	firstReadTimeout time.Duration
	writeTimeout     time.Duration
	dropped          prometheus.Counter // optional
	inUse            prometheus.Gauge   // optional
	// releases counts successful slot releases; it is the exactly-once
	// assertion hook for the guard tests.
	releases atomic.Int64
}

// newConnGuard returns a guard admitting limit concurrent connections and
// bounding admitted connections by firstReadTimeout/writeTimeout, or nil when
// nothing is configured (limit <= 0 and both timeouts <= 0). dropped and inUse
// are optional.
func newConnGuard(limit int, firstReadTimeout, writeTimeout time.Duration, dropped prometheus.Counter, inUse prometheus.Gauge) *connGuard {
	if limit <= 0 && firstReadTimeout <= 0 && writeTimeout <= 0 {
		return nil
	}
	g := &connGuard{
		firstReadTimeout: firstReadTimeout,
		writeTimeout:     writeTimeout,
		dropped:          dropped,
		inUse:            inUse,
	}
	if limit > 0 {
		g.sem = make(chan struct{}, limit)
	}
	return g
}

// acquire reserves one connection slot without blocking. The caller counts and
// closes the connection when it reports false.
func (g *connGuard) acquire() bool {
	if g.sem == nil {
		// Cap disabled: admit, but still track in-use.
		if g.inUse != nil {
			g.inUse.Inc()
		}
		return true
	}
	select {
	case g.sem <- struct{}{}:
		if g.inUse != nil {
			g.inUse.Inc()
		}
		return true
	default:
		if g.dropped != nil {
			g.dropped.Inc()
		}
		return false
	}
}

// release frees one slot. guardConn guards it with a sync.Once so a connection
// releases exactly one slot however often it is closed.
func (g *connGuard) release() {
	if g.sem == nil {
		if g.inUse != nil {
			g.inUse.Dec()
		}
		return
	}
	select {
	case <-g.sem:
		if g.inUse != nil {
			g.inUse.Dec()
		}
		g.releases.Add(1)
	default:
	}
}

// len reports the number of slots currently held (test observability).
func (g *connGuard) len() int {
	if g.sem == nil {
		return 0
	}
	return len(g.sem)
}

// wrapListener returns ln wrapped so that at most len(sem) connections are
// served concurrently. It returns ln unchanged when the guard is nil (cap
// disabled) or ln is nil.
func (g *connGuard) wrapListener(ln net.Listener) net.Listener {
	if g == nil || ln == nil {
		return ln
	}
	return &guardListener{Listener: ln, guard: g}
}

// guardConn wraps an admitted connection and releases its slot exactly once when
// the connection closes. It also enforces the two SEC-004 timeouts the pinned
// Hertz standard transporter does not apply by itself:
//
//   - firstReadTimeout is installed as an absolute read deadline when the
//     connection is admitted (see guardListener.Accept). Hertz's standard
//     transporter applies ReadTimeout/IdleTimeout only from the SECOND request
//     on a connection (`if connRequestNum > 1` in pkg/protocol/http1/server.go)
//     and only around the ALPN handshake (disabled by default), so without this
//     deadline a client could hold a slot forever by never completing the TLS
//     handshake or by stalling mid-first-request (slowloris). Hertz replaces
//     this deadline itself from the second request on, and hijacked connections
//     clear it, so long-lived streams are unaffected.
//   - writeTimeout is applied per write until an upper layer takes over
//     deadline management (a SetWriteDeadline/SetDeadline call, e.g. the
//     remote-cache WebSocket upgrade clearing deadlines on its hijacked
//     connection). Hertz v0.10.5 never applies WriteTimeout on the server
//     side, so without this a client could pin a slot by sending a request and
//     never reading the (streamed) response.
type guardConn struct {
	net.Conn
	once         sync.Once
	guard        *connGuard
	writeManaged atomic.Bool
}

// Close closes the underlying connection and releases the slot exactly once.
func (c *guardConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.guard.release)
	return err
}

// Write bounds each write by the configured write timeout while no upper layer
// manages deadlines, so a stalled response reader cannot pin the slot forever.
func (c *guardConn) Write(b []byte) (int, error) {
	if d := c.guard.writeTimeout; d > 0 && !c.writeManaged.Load() {
		if err := c.Conn.SetWriteDeadline(time.Now().Add(d)); err != nil {
			return 0, err
		}
	}
	return c.Conn.Write(b)
}

// SetWriteDeadline delegates and marks deadline management as taken over by an
// upper layer (e.g. a hijacked WebSocket connection), disabling the wrapper's
// own per-write bound.
func (c *guardConn) SetWriteDeadline(t time.Time) error {
	c.writeManaged.Store(true)
	return c.Conn.SetWriteDeadline(t)
}

// SetDeadline delegates and marks deadline management as taken over by an upper
// layer; see SetWriteDeadline.
func (c *guardConn) SetDeadline(t time.Time) error {
	c.writeManaged.Store(true)
	return c.Conn.SetDeadline(t)
}

// SyscallConn forwards to the underlying connection when it is a syscall.Conn so
// that fd-based consumers (e.g. gopkg net/connstate) keep working for plaintext
// connections. It reports an error otherwise instead of pretending to support it.
func (c *guardConn) SyscallConn() (syscall.RawConn, error) {
	if sc, ok := c.Conn.(syscall.Conn); ok {
		return sc.SyscallConn()
	}
	return nil, errors.New("guardConn: underlying conn is not syscall.Conn")
}

// guardListener admits at most cap connections at a time. Over-cap connections
// are closed immediately and counted, and the accept loop keeps running: it never
// blocks on the cap and never surfaces a temporary accept error (the standard
// transport treats any Accept error as fatal).
type guardListener struct {
	net.Listener
	guard *connGuard
}

// Accept accepts the next admissible connection.
func (l *guardListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			// Retry only the concrete, non-deprecated transient syscall errors
			// (net.Error.Temporary is deprecated and staticcheck flags it).
			// Everything else — including "use of closed network connection" on
			// listener Close — is permanent and returned so the transport fails
			// fast (or shuts down cleanly).
			if errors.Is(err, syscall.ECONNABORTED) ||
				errors.Is(err, syscall.EAGAIN) ||
				errors.Is(err, syscall.EINTR) {
				continue
			}
			return nil, err
		}
		if !l.guard.acquire() {
			// Over cap: closed immediately, counted by acquire, and the accept
			// loop continues without blocking.
			_ = conn.Close()
			continue
		}
		if d := l.guard.firstReadTimeout; d > 0 {
			// SEC-004: bound the whole pre-first-response phase (TLS
			// handshake + first request head/body reads). Hertz applies its
			// own ReadTimeout/IdleTimeout only from the second request on,
			// so the wrapper must supply this bound for the first one.
			if err := conn.SetReadDeadline(time.Now().Add(d)); err != nil {
				// Unusable connection (e.g. already closed): release the
				// slot and keep accepting.
				_ = conn.Close()
				l.guard.release()
				continue
			}
		}
		return &guardConn{Conn: conn, guard: l.guard}, nil
	}
}

// guardFor returns the connection guard for the public or the internal control
// listener, creating it lazily under guardMu.
//
// Laziness is a security property, not an optimization: NewServer is not the
// only construction path (tests and future callers build &Server{cfg: ...}
// literals directly), so the cap must be installed by the listener path itself.
// A guard exists whenever a cap OR one of the enforced SEC-004 timeouts is
// configured, so with cfg.MaxControlConns > 0 every caller of
// controlServerOptions gets a cap, and with cfg.ControlReadTimeout /
// ControlWriteTimeout > 0 every caller gets the first-request/per-write bounds
// Hertz does not apply itself. The two listeners get independent semaphores
// with the same cap and their own in-use gauge series.
func (s *Server) guardFor(internal bool) *connGuard {
	s.guardMu.Lock()
	defer s.guardMu.Unlock()

	var dropped prometheus.Counter
	var inUse prometheus.Gauge
	if s.metrics != nil {
		dropped = s.metrics.ControlConnectionsDroppedTotal
		label := "public"
		if internal {
			label = "internal"
		}
		inUse = s.metrics.ControlConnectionsInUse.WithLabelValues(label)
	}
	if internal {
		if s.internalConnGuard == nil {
			s.internalConnGuard = newConnGuard(s.cfg.MaxControlConns, s.cfg.ControlReadTimeout, s.cfg.ControlWriteTimeout, dropped, inUse)
		}
		return s.internalConnGuard
	}
	if s.publicConnGuard == nil {
		s.publicConnGuard = newConnGuard(s.cfg.MaxControlConns, s.cfg.ControlReadTimeout, s.cfg.ControlWriteTimeout, dropped, inUse)
	}
	return s.publicConnGuard
}

// controlServerOptions builds the Hertz options shared by the public and
// internal control listeners: bounded connection timeouts (SEC-004), streamed
// request bodies, and the pinned standard transporter.
//
// ln must already be wrapped by the caller (guardFor(...).wrapListener(ln)) and
// is passed to Hertz as-is: the wrapper sits below tls.Server, where TLS is
// applied per connection. The standard transporter is pinned unconditionally
// because the default netpoll transporter cannot serve a wrapped listener (it
// requires a real *net.TCPListener) — pinning it also keeps plaintext
// dev/test listeners from silently falling back to netpoll.
func (s *Server) controlServerOptions(ln net.Listener) ([]config.Option, error) {
	if ln == nil {
		return nil, errControlListenerRequired
	}
	opts := make([]config.Option, 0, 7)
	opts = append(opts, server.WithListener(ln), server.WithTransport(standard.NewTransporter))
	// SEC-004 timeout semantics under the pinned standard transporter, kept
	// honest about what Hertz applies itself:
	//   - ReadTimeout bounds a request only from the SECOND request on a
	//     connection; IdleTimeout bounds the keep-alive gap between requests.
	//     The FIRST request (and the TLS handshake) is bounded by the
	//     accept-time read deadline the guard wrapper installs (guardConn).
	//   - WriteTimeout is not applied by Hertz's server at all; the guard
	//     wrapper enforces it per write instead (guardConn.Write).
	//   - KeepAliveTimeout is the TCP keep-alive probe interval.
	// Large OTLP bodies are streamed, per-handler byte caps
	// (readBoundedBody / OTelMaxBodyBytes) still bound the payload itself,
	// and long-lived SSE/OTLP-stream/WebSocket connections still release
	// their single slot: hijacked connections clear the wrapper deadlines
	// and manage their own.
	if s.cfg.ControlReadTimeout > 0 {
		opts = append(opts, server.WithReadTimeout(s.cfg.ControlReadTimeout))
	}
	if s.cfg.ControlWriteTimeout > 0 {
		opts = append(opts, server.WithWriteTimeout(s.cfg.ControlWriteTimeout))
	}
	if s.cfg.ControlIdleTimeout > 0 {
		opts = append(opts, server.WithIdleTimeout(s.cfg.ControlIdleTimeout))
	}
	if s.cfg.ControlKeepAliveTimeout > 0 {
		opts = append(opts, server.WithKeepAliveTimeout(s.cfg.ControlKeepAliveTimeout))
	}
	// Stream request bodies so large OTLP payloads are not buffered (or
	// rejected by the 4 MiB MaxRequestBodySize default) before the handler
	// reads them. Small control-API bodies are still read eagerly and capped
	// per-handler.
	opts = append(opts, server.WithStreamBody(true))
	return opts, nil
}
