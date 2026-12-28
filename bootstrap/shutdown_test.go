package agentbootstrap

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/DeveloperDurp/durpdeploy-agent/protocol"
	"github.com/DeveloperDurp/durpdeploy-agent/transport"
)

func TestShutdownClosesStalledRequestAndRetainsError(t *testing.T) {
	listener, err := Start(Config{StateDir: t.TempDir(), ListenAddr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	config, err := agenttls.NewPairingBootstrapClientConfig(listener.Endpoint(), listener.identity.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", listener.listener.Addr().String(), config)
	if err != nil {
		t.Fatal(err)
	}
	assertStalledShutdown(t, listener, conn)
}

type pipeListener struct {
	net.Listener
	first net.Conn
}

func (l *pipeListener) Accept() (net.Conn, error) {
	if l.first == nil {
		return l.Listener.Accept()
	}
	conn := l.first
	l.first = nil
	return conn, nil
}

func TestShutdownDoesNotWaitForTLSCloseAlert(t *testing.T) {
	identity, err := agenttls.LoadOrCreate(t.TempDir(), "https://localhost")
	if err != nil {
		t.Fatal(err)
	}
	config, err := agenttls.NewPairingBootstrapClientConfig("https://localhost", identity.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// The pipe has no send buffer, so a peer that stops reading after
	// 100 Continue blocks the TLS close alert for its entire write deadline.
	server, client := net.Pipe()
	listener := &Listener{
		identity: identity, listener: &pipeListener{Listener: ln, first: server},
		done: make(chan struct{}), shutdownDone: make(chan struct{}),
	}
	listener.startServer()
	defer func() { _ = listener.Shutdown(t.Context()) }()
	assertStalledShutdown(t, listener, tls.Client(client, config))
}

func assertStalledShutdown(t *testing.T, listener *Listener, conn *tls.Conn) {
	t.Helper()
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: localhost\r\nExpect: 100-continue\r\nContent-Length: 40\r\n\r\n", agentproto.ServerInitPath); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := response.Body.Close(); err != nil || response.StatusCode != http.StatusContinue {
		t.Fatalf("request body was not requested: %d, %v", response.StatusCode, err)
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := listener.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stalled shutdown: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("shutdown exceeded grace period: %v", elapsed)
	}
	if err := listener.Shutdown(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("repeated shutdown: %v", err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
	var timeout net.Error
	if _, err := conn.Read(make([]byte, 1)); err == nil || (errors.As(err, &timeout) && timeout.Timeout()) {
		t.Fatalf("connection still open after forced shutdown: %v", err)
	}
}
