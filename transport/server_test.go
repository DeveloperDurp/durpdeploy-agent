package agenttls

import (
	"crypto/tls"
	"net"
	"strings"
	"testing"
	"time"
)

func TestNewServerConfig_acceptsOnlyPinnedSelfSignedClient(t *testing.T) {
	// Given
	server, err := LoadOrCreate(t.TempDir(), "https://server.example.test")
	if err != nil {
		t.Fatalf("create server identity: %v", err)
	}
	client, err := LoadOrCreate(t.TempDir(), "https://agent.example.test")
	if err != nil {
		t.Fatalf("create client identity: %v", err)
	}
	config, err := NewServerConfig(
		server,
		"agent.example.test",
		client.Fingerprint,
	)
	if err != nil {
		t.Fatalf("new server config: %v", err)
	}
	clientConfig, err := NewClientConfig(
		"https://server.example.test",
		[]Fingerprint{server.Fingerprint},
	)
	if err != nil {
		t.Fatalf("new client config: %v", err)
	}
	clientConfig.Certificates = []tls.Certificate{client.Certificate}

	// When
	clientErr, serverErr := handshake(t, config, clientConfig)
	if clientErr != nil || serverErr != nil {
		t.Fatalf("mutual TLS handshake: client=%v, server=%v", clientErr, serverErr)
	}
}

func TestNewServerConfig_rejectsUnpinnedClient(t *testing.T) {
	// Given
	server, err := LoadOrCreate(t.TempDir(), "https://localhost")
	if err != nil {
		t.Fatalf("create server identity: %v", err)
	}
	client, err := LoadOrCreate(t.TempDir(), "https://localhost")
	if err != nil {
		t.Fatalf("create client identity: %v", err)
	}
	config, err := NewServerConfig(server, "localhost", Fingerprint{})
	if err != nil {
		t.Fatalf("new server config: %v", err)
	}
	clientConfig, err := NewClientConfig(
		"https://localhost",
		[]Fingerprint{server.Fingerprint},
	)
	if err != nil {
		t.Fatalf("new client config: %v", err)
	}
	clientConfig.Certificates = []tls.Certificate{client.Certificate}

	// When
	clientErr, serverErr := handshake(t, config, clientConfig)
	if clientErr != nil || serverErr == nil || !strings.Contains(serverErr.Error(), "fingerprint is not pinned") {
		t.Fatalf("expected server pin rejection: client=%v, server=%v", clientErr, serverErr)
	}
}

func handshake(t *testing.T, server, client *tls.Config) (error, error) {
	t.Helper()
	const timeout = 3 * time.Second
	listener, err := tls.Listen("tcp", "127.0.0.1:0", server)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			if err = conn.SetDeadline(time.Now().Add(timeout)); err == nil {
				err = conn.(*tls.Conn).Handshake()
			}
			_ = conn.Close()
		}
		done <- err
	}()
	conn, clientErr := tls.DialWithDialer(&net.Dialer{Timeout: timeout}, "tcp", listener.Addr().String(), client)
	if clientErr == nil {
		_ = conn.Close()
	}
	select {
	case serverErr := <-done:
		return clientErr, serverErr
	case <-time.After(timeout):
		t.Fatal("server handshake timed out")
		return nil, nil
	}
}
