package handler

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"

	"github.com/disaster/dagger-kubernetes/internal/domain"
	"github.com/disaster/dagger-kubernetes/internal/repository"
)

func TestInternalControlPortFromControlAddr(t *testing.T) {
	tests := []struct {
		name        string
		controlAddr string
		wantPort    int
		wantErr     bool
	}{
		{name: "bare port", controlAddr: ":8080", wantPort: 8082},
		{name: "wildcard host", controlAddr: "0.0.0.0:8080", wantPort: 8082},
		{name: "custom port", controlAddr: ":8443", wantPort: 8445},
		{name: "host and port", controlAddr: "127.0.0.1:8443", wantPort: 8445},
		{name: "unparsable address", controlAddr: "not-a-hostport", wantErr: true},
		{name: "port out of range", controlAddr: ":65533", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			port, err := internalControlPortFromControlAddr(tc.controlAddr)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for control_addr %q, got port %d", tc.controlAddr, port)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if port != tc.wantPort {
				t.Fatalf("port = %d, want %d", port, tc.wantPort)
			}
		})
	}
}

// TestInternalControlListenerServesMintingCALeaf proves the internal listener
// presents the minted leaf: a client trusting only the minting-CA pool
// completes a handshake when the ServerName matches a leaf SAN and fails when
// it does not.
func TestInternalControlListenerServesMintingCALeaf(t *testing.T) {
	ca, err := repository.NewMintingCA(time.Hour)
	if err != nil {
		t.Fatalf("NewMintingCA: %v", err)
	}
	certPEM, keyPEM, err := ca.IssueServerCertificate(
		"supervisor-internal", "dagger-kubernetes",
		[]string{"internal-control.test"},
		time.Hour,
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
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s.cfg.InternalListener = ln

	s.startInternalControlListener()
	if s.internalListener == nil {
		t.Fatal("internal listener not bound")
	}
	if s.internalControlPort != 8082 {
		t.Fatalf("internalControlPort = %d, want 8082", s.internalControlPort)
	}
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(shutdownCtx)
	})

	dial := func(serverName string) error {
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp",
			s.internalListener.Addr().String(),
			&tls.Config{
				RootCAs:    ca.CertPool(),
				ServerName: serverName,
				MinVersion: tls.VersionTLS12,
			})
		if err != nil {
			return err
		}
		_ = conn.Close()
		return nil
	}

	if err := dial("internal-control.test"); err != nil {
		t.Fatalf("handshake with a matching ServerName: %v", err)
	}
	if err := dial("wrong.internal-control.test"); err == nil {
		t.Fatal("handshake with a non-matching ServerName must fail verification")
	}
}

// TestInternalControlListenerRequiresClientCert proves the internal listener
// enforces mTLS with no optional mode: a cert-less handshake is rejected, a leaf
// minted by the minting CA is accepted, and a leaf from a foreign CA is rejected
// (SEC-006).
func TestInternalControlListenerRequiresClientCert(t *testing.T) {
	ca, err := repository.NewMintingCA(time.Hour)
	if err != nil {
		t.Fatalf("NewMintingCA: %v", err)
	}
	foreignCA, err := repository.NewMintingCA(time.Hour)
	if err != nil {
		t.Fatalf("foreign NewMintingCA: %v", err)
	}
	certPEM, keyPEM, err := ca.IssueServerCertificate(
		"supervisor-internal", "dagger-kubernetes", []string{"internal-control.test"}, time.Hour,
	)
	if err != nil {
		t.Fatalf("IssueServerCertificate: %v", err)
	}
	leaf, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("X509KeyPair: %v", err)
	}

	clientLeaf := func(source domain.MintingCA) tls.Certificate {
		t.Helper()
		sc, err := source.MintClientCert("follower")
		if err != nil {
			t.Fatalf("MintClientCert: %v", err)
		}
		key, err := x509.ParsePKCS8PrivateKey(sc.PrivateKey)
		if err != nil {
			t.Fatalf("parse client key: %v", err)
		}
		return tls.Certificate{Certificate: sc.CertificateChain, PrivateKey: key}
	}

	env := newTestEnv(t)
	s := env.server
	s.cfg.ControlAddr = ":8080"
	s.cfg.InternalTLSCert = &leaf
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s.cfg.InternalListener = ln
	s.startInternalControlListener()
	if s.internalListener == nil {
		t.Fatal("internal listener not bound")
	}
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(shutdownCtx)
	})

	// The listener trusts the server's own minting CA, so the accepted leaf must
	// be minted by that CA (not by an unrelated one).
	trustedCA := s.mintingCA

	// TLS 1.3 reports a missing client certificate only when the first
	// application byte is written, so the probe is a real request, not a dial.
	get := func(certs []tls.Certificate) (int, error) {
		cfg := &tls.Config{
			RootCAs:    ca.CertPool(),
			ServerName: "internal-control.test",
			MinVersion: tls.VersionTLS12,
		}
		if len(certs) > 0 {
			cfg.Certificates = certs
		}
		client := &http.Client{
			Timeout: 3 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: cfg,
				DialContext:     (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
			},
		}
		resp, err := client.Get("https://" + s.internalListener.Addr().String() + "/metrics")
		if err != nil {
			return 0, err
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.StatusCode, nil
	}

	if _, err := get(nil); err == nil {
		t.Fatal("a cert-less request must be rejected")
	}
	if _, err := get([]tls.Certificate{clientLeaf(foreignCA)}); err == nil {
		t.Fatal("a request signed by a foreign CA must be rejected")
	}
	code, err := get([]tls.Certificate{clientLeaf(trustedCA)})
	if err != nil {
		t.Fatalf("a minting-CA leaf must be accepted: %v", err)
	}
	// The internal listener bypasses /metrics auth, so a served request proves
	// the client certificate was verified.
	if code != http.StatusOK {
		t.Fatalf("internal /metrics status = %d, want 200", code)
	}
}

// TestInternalControlListenerDisabledWithoutCert proves a nil InternalTLSCert
// disables the listener (log-only, no bind, no crash).
func TestInternalControlListenerDisabledWithoutCert(t *testing.T) {
	env := newTestEnv(t)
	s := env.server
	s.cfg.ControlAddr = ":8080"
	s.cfg.InternalTLSCert = nil

	s.startInternalControlListener()

	if s.internalListener != nil {
		t.Fatal("internal listener must not be bound without a TLS certificate")
	}
	if s.internalHertz != nil {
		t.Fatal("internal engine must not be created without a TLS certificate")
	}
	if s.internalControlPort != 0 {
		t.Fatalf("internalControlPort = %d, want 0 when disabled", s.internalControlPort)
	}
}

// TestInternalControlListenerShutdown proves Shutdown closes the internal
// listener so new dials fail.
func TestInternalControlListenerShutdown(t *testing.T) {
	ca, err := repository.NewMintingCA(time.Hour)
	if err != nil {
		t.Fatalf("NewMintingCA: %v", err)
	}
	certPEM, keyPEM, err := ca.IssueServerCertificate(
		"supervisor-internal", "dagger-kubernetes",
		[]string{"internal-control.test"},
		time.Hour,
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
	s.cfg.InternalListener, err = net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	s.startInternalControlListener()
	addr := s.internalListener.Addr().String()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err != nil {
			return
		}
		_ = conn.Close()
		if time.Now().After(deadline) {
			t.Fatal("internal listener still accepting connections after Shutdown")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestForwardMarkersStrippedOnPublicListener proves the loop-prevention marker
// (and the forwarded Host/client-IP attribution) is honored only on the
// internal listener: a public client presenting the marker is still forwarded
// to the leader, while the internal hop is served locally.
func TestForwardMarkersStrippedOnPublicListener(t *testing.T) {
	env := newTestEnv(t)
	s := env.server
	s.leaderInfo = &fakeLeaderInfo{leader: false, addr: "127.0.0.1:8082"}
	s.internalControlPort = 8082
	fake := &fakeForwarder{}
	s.forwardFn = fake.forward

	tests := []struct {
		name         string
		internal     bool
		wantAttempts int
	}{
		{name: "public listener strips the marker and forwards", internal: false, wantAttempts: 1},
		{name: "internal listener honors the marker and serves locally", internal: true, wantAttempts: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake.reset()
			h := server.Default(server.WithHostPorts("127.0.0.1:0"))
			s.registerRoutes(h, tc.internal)
			w := ut.PerformRequest(h.Engine, "POST", "/api/v1/users",
				&ut.Body{Body: strings.NewReader("payload"), Len: len("payload")},
				ut.Header{Key: leaderForwardedHeader, Value: "1"},
				ut.Header{Key: forwardedHostHeader, Value: "attacker.example.com"})
			if fake.attempts != tc.wantAttempts {
				t.Fatalf("forward attempts = %d, want %d (status %d)", fake.attempts, tc.wantAttempts, w.Result().StatusCode())
			}
			// The forged attribution must never reach the leader.
			if tc.wantAttempts > 0 {
				if got := fake.lastHeader.Get(forwardedHostHeader); got == "attacker.example.com" {
					t.Fatal("a forged forwarded-host header must not survive the public boundary")
				}
			}
		})
	}
}

// TestStripForwardMarkers proves the public boundary deletes every forward
// marker.
func TestStripForwardMarkers(t *testing.T) {
	c := app.NewContext(0)
	c.Request.Header.Set(leaderForwardedHeader, "1")
	c.Request.Header.Set(forwardedHostHeader, "supv.example.com")
	c.Request.Header.Set(forwardedClientIPHeader, "203.0.113.7")

	stripForwardMarkers(c)

	for _, header := range []string{leaderForwardedHeader, forwardedHostHeader, forwardedClientIPHeader} {
		if got := string(c.Request.Header.Peek(header)); got != "" {
			t.Fatalf("%s = %q after strip, want empty", header, got)
		}
	}
}
