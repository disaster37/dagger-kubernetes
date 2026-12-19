package handler

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hertz-contrib/websocket"
)

func TestRunRemoteCachePingWaitsForInflightBeat(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	stop := make(chan struct{})
	done := make(chan struct{})
	var calls atomic.Int32

	go runRemoteCachePing(time.Millisecond, stop, done, func() bool {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return true
	})

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("ping did not start")
	}
	close(stop)
	select {
	case <-done:
		t.Fatal("ping stopped while a beat was still writing")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("ping did not stop after the inflight beat finished")
	}
	callsAtDone := calls.Load()
	time.Sleep(5 * time.Millisecond)
	if got := calls.Load(); got != callsAtDone {
		t.Fatalf("ping wrote after done: calls %d -> %d", callsAtDone, got)
	}
}

func TestRunRemoteCachePingStopsAfterFailedBeat(t *testing.T) {
	stop := make(chan struct{})
	done := make(chan struct{})
	var calls atomic.Int32

	go runRemoteCachePing(time.Millisecond, stop, done, func() bool {
		calls.Add(1)
		return false
	})

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("ping did not stop after a failed beat")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("beat calls = %d, want 1", got)
	}
}

type blockingRemoteCacheControlConn struct {
	writeStarted     chan struct{}
	releaseWrite     chan struct{}
	closed           chan struct{}
	writeOnce        sync.Once
	closeOnce        sync.Once
	activeWrites     atomic.Int32
	closeDuringWrite atomic.Bool
	closeCalls       atomic.Int32
	messageTypes     []int
}

func newBlockingRemoteCacheControlConn() *blockingRemoteCacheControlConn {
	return &blockingRemoteCacheControlConn{
		writeStarted: make(chan struct{}),
		releaseWrite: make(chan struct{}),
		closed:       make(chan struct{}),
	}
}

func (c *blockingRemoteCacheControlConn) WriteControl(messageType int, _ []byte, _ time.Time) error {
	c.activeWrites.Add(1)
	defer c.activeWrites.Add(-1)
	c.messageTypes = append(c.messageTypes, messageType)
	c.writeOnce.Do(func() { close(c.writeStarted) })
	<-c.releaseWrite
	return nil
}

func (c *blockingRemoteCacheControlConn) Close() error {
	if c.activeWrites.Load() != 0 {
		c.closeDuringWrite.Store(true)
	}
	c.closeCalls.Add(1)
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}

func TestRemoteCacheCloseWaitsForWriter(t *testing.T) {
	conn := newBlockingRemoteCacheControlConn()
	var writeMu sync.Mutex
	writeDone := make(chan error, 1)
	go func() {
		writeDone <- writeRemoteCacheControl(conn, &writeMu, websocket.PingMessage, nil)
	}()

	select {
	case <-conn.writeStarted:
	case <-time.After(time.Second):
		t.Fatal("control write did not start")
	}
	closeReturned := make(chan struct{})
	go func() {
		closeRemoteCacheConn(conn, &writeMu, websocket.FormatCloseMessage(remoteCacheCloseRevoked, "test"))
		close(closeReturned)
	}()
	select {
	case <-closeReturned:
		t.Fatal("connection closed while a control write was in flight")
	case <-time.After(20 * time.Millisecond):
	}
	if got := conn.closeCalls.Load(); got != 0 {
		t.Fatalf("Close calls during write = %d, want 0", got)
	}

	close(conn.releaseWrite)
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("control write: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("control write did not finish")
	}
	select {
	case <-closeReturned:
	case <-time.After(time.Second):
		t.Fatal("connection close did not finish")
	}
	if conn.closeDuringWrite.Load() {
		t.Fatal("Close raced with WriteControl")
	}
	if got := conn.closeCalls.Load(); got != 1 {
		t.Fatalf("Close calls = %d, want 1", got)
	}
	if len(conn.messageTypes) != 2 || conn.messageTypes[0] != websocket.PingMessage || conn.messageTypes[1] != websocket.CloseMessage {
		t.Fatalf("control frames = %v, want [ping close]", conn.messageTypes)
	}
}
