// Package agentbootstrap serves the agent's short-lived initial pairing listener.
package agentbootstrap

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DeveloperDurp/durpdeploy-agent/protocol"
	"github.com/DeveloperDurp/durpdeploy-agent/state"
	"github.com/DeveloperDurp/durpdeploy-agent/transport"
)

const (
	DefaultListenAddr = ":23187"
	pairingTTL        = 10 * time.Minute
)

type Config struct {
	StateDir        string
	ListenAddr      string
	AgentVersion    agentproto.AgentVersion
	Now             func() time.Time
	PairingTTL      time.Duration
	AfterPairCommit func(http.ResponseWriter) bool
}

type Listener struct {
	server          *http.Server
	listener        net.Listener
	done            chan struct{}
	paired          chan struct{}
	expiryDone      chan struct{}
	shutdownStarted atomic.Bool
	shutdownDone    chan struct{}
	shutdownErr     error
	connections     sync.Map
	pairedOnce      sync.Once

	identity        agenttls.Identity
	agentVersion    agentproto.AgentVersion
	now             func() time.Time
	offer           agentproto.PairingOffer
	session         agentproto.PairingSession
	save            func(agentstate.State) error
	committing      chan struct{}
	pairedID        string
	afterPairCommit func(http.ResponseWriter) bool
}

func Start(config Config) (*Listener, error) {
	if config.StateDir == "" {
		return nil, errors.New("bootstrap state directory is required")
	}
	if config.ListenAddr == "" {
		config.ListenAddr = DefaultListenAddr
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	ttl := config.PairingTTL
	if ttl == 0 {
		ttl = pairingTTL
	}
	if ttl < 0 {
		return nil, errors.New("bootstrap pairing TTL must not be negative")
	}
	identityURL, err := identityURL(config.ListenAddr)
	if err != nil {
		return nil, err
	}
	identity, err := agenttls.LoadExisting(config.StateDir)
	if errors.Is(err, os.ErrNotExist) {
		identity, err = agenttls.LoadOrCreate(config.StateDir, identityURL)
	}
	if err != nil {
		return nil, fmt.Errorf("load bootstrap identity: %w", err)
	}
	code, err := newPairingCode()
	if err != nil {
		return nil, err
	}
	agentPin, err := agentproto.ParseSHA256Pin(identity.Fingerprint.String())
	if err != nil {
		return nil, fmt.Errorf("parse bootstrap agent pin: %w", err)
	}
	offer := agentproto.PairingOffer{
		Code: code, AgentPin: agentPin, ExpiresAt: config.Now().Add(ttl),
	}
	session, err := agentproto.NewPairingSession(offer)
	if err != nil {
		return nil, fmt.Errorf("create pairing session: %w", err)
	}
	networkListener, err := net.Listen("tcp", config.ListenAddr)
	if err != nil {
		return nil, fmt.Errorf("listen for pairing: %w", err)
	}
	result := &Listener{
		listener:        networkListener,
		done:            make(chan struct{}),
		paired:          make(chan struct{}),
		expiryDone:      make(chan struct{}),
		shutdownDone:    make(chan struct{}),
		identity:        identity,
		agentVersion:    config.AgentVersion,
		now:             config.Now,
		offer:           offer,
		session:         session,
		save:            agentstate.NewStore(config.StateDir).Save,
		committing:      make(chan struct{}, 1),
		afterPairCommit: config.AfterPairCommit,
	}
	result.startServer()
	go func() {
		defer close(result.expiryDone)
		timer := time.NewTimer(time.Until(offer.ExpiresAt))
		defer timer.Stop()
		select {
		case <-result.done:
			return
		case <-result.paired:
			return
		case <-timer.C:
		}
		result.session.Expire(offer.ExpiresAt)
		if result.session.State() != agentproto.PairingExpired {
			return
		}
		shutdownCtx, cancel := context.WithTimeout(
			context.Background(),
			time.Second,
		)
		defer cancel()
		_ = result.Shutdown(shutdownCtx)
	}()
	return result, nil
}

func (listener *Listener) Endpoint() string {
	return "https://" + listener.listener.Addr().String()
}

func (listener *Listener) Offer() agentproto.PairingOffer {
	return listener.offer
}

func (listener *Listener) Done() <-chan struct{} { return listener.done }

func (listener *Listener) Paired() <-chan struct{} { return listener.paired }

func (listener *Listener) Shutdown(ctx context.Context) error {
	if listener.shutdownStarted.CompareAndSwap(false, true) {
		// Shutdown can itself block sending a TLS close alert to an idle peer.
		force := sync.OnceFunc(listener.closeSockets)
		stop := context.AfterFunc(ctx, force)
		listener.shutdownErr = listener.server.Shutdown(ctx)
		if !stop() || listener.shutdownErr != nil {
			force()
			if listener.shutdownErr == nil {
				listener.shutdownErr = ctx.Err()
			}
		}
		<-listener.done
		close(listener.shutdownDone)
	}
	select {
	case <-listener.shutdownDone:
		return listener.shutdownErr
	case <-ctx.Done():
		select {
		case <-listener.shutdownDone:
			return listener.shutdownErr
		default:
			return ctx.Err()
		}
	}
}

func (listener *Listener) closeSockets() {
	<-listener.done // Serve has registered every accepted connection.
	listener.connections.Range(func(key, _ any) bool {
		_ = key.(*tls.Conn).NetConn().Close()
		return true
	})
}

func (listener *Listener) startServer() {
	// Leave room for both requests on the server's 15-second pairing connection.
	listener.server = &http.Server{
		Handler: listener.handler(),
		ConnState: func(conn net.Conn, state http.ConnState) {
			switch state {
			case http.StateNew:
				listener.connections.Store(conn, struct{}{})
			case http.StateClosed, http.StateHijacked:
				listener.connections.Delete(conn)
			}
		},
		ReadTimeout:  20 * time.Second,
		WriteTimeout: 20 * time.Second,
	}
	go listener.serve()
}

func (listener *Listener) serve() {
	_ = listener.server.Serve(tls.NewListener(listener.listener, &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{listener.identity.Certificate},
		ClientAuth:   tls.RequestClientCert,
	}))
	close(listener.done)
}

func (listener *Listener) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(agentproto.ServerInitPath, listener.serverInit)
	return http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Cache-Control", "no-store")
			mux.ServeHTTP(writer, request)
		},
	)
}

func identityURL(address string) (string, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return "", fmt.Errorf("parse bootstrap listen address: %w", err)
	}
	host, _, _ = strings.Cut(host, "%")
	if host == "" || host == "0.0.0.0" || host == "::" {
		host, err = os.Hostname()
		if err != nil {
			return "", fmt.Errorf("read bootstrap hostname: %w", err)
		}
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return "https://" + host, nil
}

func newPairingCode() (agentproto.PairingCode, error) {
	bytes := make([]byte, agentproto.PairingCodeEntropyBytes)
	_, _ = rand.Read(bytes)
	return agentproto.ParsePairingCode(
		base64.RawURLEncoding.EncodeToString(bytes),
	)
}
