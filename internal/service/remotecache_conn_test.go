package service

import (
	"context"
	"testing"
	"time"

	"github.com/disaster/dagger-kubernetes/internal/domain"
)

// TestUnknownRCTypeTolerated verifies that the remote cache connection
// survives an unknown message type: the conn replies with an error (or logs
// and continues) without dropping the connection (WS-4, plan §4).
func TestUnknownRCTypeTolerated(t *testing.T) {
	svc := NewRemoteCacheService(nil, nil, time.Hour, 0, 1, 0, time.Hour, nil, testLogger())
	replies := make(chan domain.RCEnvelope, 4)
	conn := newRemoteCacheConn(svc, "org-a", false, func(raw []byte) error {
		env, err := domain.DecodeRCEnvelope(raw)
		if err != nil {
			return err
		}
		replies <- env
		return nil
	})
	t.Cleanup(conn.Close)

	// Feed an unknown request type (Re=0, not a reply).
	unknown, err := domain.NewRCEnvelope(1, 0, "futureType_from_beta33", map[string]string{"key": "value"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := unknown.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	conn.HandleFrame(context.Background(), raw)

	// The conn must reply with an error (not drop the connection).
	select {
	case reply := <-replies:
		if reply.Type != domain.RCTypeError {
			t.Fatalf("reply type = %s, want error", reply.Type)
		}
		if reply.Re != 1 {
			t.Fatalf("reply Re = %d, want 1", reply.Re)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no reply within 2s; conn may have dropped the unknown type silently")
	}

	// The conn must still be usable: a hello after the unknown type works.
	hello, err := domain.NewRCEnvelope(2, 0, domain.RCTypeHello, domain.Hello{CacheID: "cache-1", Generation: 1})
	if err != nil {
		t.Fatal(err)
	}
	rawHello, err := hello.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	conn.HandleFrame(context.Background(), rawHello)

	select {
	case reply := <-replies:
		if reply.Type != domain.RCTypeWelcome {
			t.Fatalf("hello reply type = %s, want welcome", reply.Type)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no welcome reply; conn was dropped by the unknown type")
	}
}
