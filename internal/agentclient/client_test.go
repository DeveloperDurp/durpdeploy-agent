package agentclient

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DeveloperDurp/durpdeploy-agent/payload"
	"github.com/DeveloperDurp/durpdeploy-agent/protocol"
	"github.com/DeveloperDurp/durpdeploy-agent/state"
	"github.com/DeveloperDurp/durpdeploy-agent/transport"
)

func TestClient_polls_and_acknowledges_cancellation(t *testing.T) {
	// Given
	serverIdentity := testIdentity(t)
	requests := make(chan string, 2)
	server := newTLSServer(
		t,
		serverIdentity,
		func(w http.ResponseWriter, r *http.Request) {
			requests <- r.URL.Path
			switch r.URL.Path {
			case agentproto.PollPath:
				_ = json.NewEncoder(w).Encode(agentproto.PollResponse{
					DeploymentID: 42, Payload: "ciphertext", ClaimToken: "claim-secret",
				})
			case "/agent/v1/deployments/42/heartbeat":
				_ = json.NewEncoder(w).Encode(agentproto.HeartbeatResponse{
					CancelRequested: true,
					ServerPins: []agentproto.CertificateFingerprint{
						agentproto.CertificateFingerprint(
							serverIdentity.Fingerprint.String(),
						),
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		},
	)
	client := testClient(t, server.URL+"/", serverIdentity.Fingerprint.String())

	// When
	poll, err := client.Poll(context.Background())
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	heartbeat, err := client.Heartbeat(
		context.Background(),
		poll.DeploymentID,
		poll.ClaimToken,
	)
	if err != nil {
		t.Fatalf("heartbeat: %v", err)
	}

	// Then
	if poll == nil || poll.ClaimToken != "claim-secret" ||
		!heartbeat.CancelRequested {
		t.Fatalf("unexpected poll or heartbeat response")
	}
	for _, want := range []string{agentproto.PollPath, "/agent/v1/deployments/42/heartbeat"} {
		if got := <-requests; got != want {
			t.Fatalf("request path = %q, want %q", got, want)
		}
	}
}

func TestClient_retries_retryable_statuses_with_retry_after(t *testing.T) {
	// Given
	serverIdentity := testIdentity(t)
	calls := 0
	server := newTLSServer(
		t,
		serverIdentity,
		func(w http.ResponseWriter, r *http.Request) {
			calls++
			switch calls {
			case 1:
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusServiceUnavailable)
			case 2:
				w.WriteHeader(http.StatusTooManyRequests)
			case 3:
				w.WriteHeader(http.StatusInternalServerError)
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		},
	)
	client := testClient(t, server.URL, serverIdentity.Fingerprint.String())
	var delays []time.Duration
	client.sleep = func(_ context.Context, delay time.Duration) error {
		delays = append(delays, delay)
		return nil
	}
	client.jitter = func(limit int64) (int64, error) { return limit - 1, nil }

	// When
	claim, err := client.Poll(context.Background())

	// Then
	if err != nil || claim != nil || calls != 4 || len(delays) != 3 ||
		delays[0] != 2*time.Second || delays[1] != 2*time.Second-1 || delays[2] != 4*time.Second-1 {
		t.Fatalf("err=%v calls=%d delays=%v", err, calls, delays)
	}
}

func TestPollReturnsUnsupportedProtocolStatus(t *testing.T) {
	identity := testIdentity(t)
	server := newTLSServer(t, identity, func(w http.ResponseWriter, r *http.Request) {
		if _, err := agentproto.DecodeRequest[agentproto.PollRequest](r.Body); !errors.Is(err, agentproto.ErrUnsupportedProtocol) {
			t.Errorf("expected unsupported poll protocol, got %v", err)
		}
		w.WriteHeader(http.StatusBadRequest)
	})
	client := testClient(t, server.URL, identity.Fingerprint.String())
	client.protocol = "agent/99"
	claim, err := client.Poll(t.Context())
	var status *StatusError
	if claim != nil || !errors.As(err, &status) || status.Status != http.StatusBadRequest {
		t.Fatalf("unsupported protocol: claim=%v err=%v", claim, err)
	}
}

func TestPollResponseLimit(t *testing.T) {
	const claimJSON = `{"deployment_id":42,"payload":"ciphertext","claim_token":"claim"}`
	exact := claimJSON + strings.Repeat(" ", agentproto.MaxRequestBytes-len(claimJSON))
	for name, body := range map[string]string{"exact": exact, "oversized": exact + " ", "malformed": "\x00"} {
		t.Run(name, func(t *testing.T) {
			identity := testIdentity(t)
			server := newTLSServer(t, identity, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, body)
			})
			client := testClient(t, server.URL, identity.Fingerprint.String())
			claim, err := client.Poll(t.Context())
			if name == "exact" {
				if err != nil || claim == nil || claim.DeploymentID != 42 {
					t.Fatalf("at limit: claim=%v err=%v", claim, err)
				}
			} else if err == nil || claim != nil {
				t.Fatalf("accepted invalid response: claim=%v err=%v", claim, err)
			}
		})
	}
}

func TestClient_persists_staged_server_pin_from_heartbeat(t *testing.T) {
	// Given
	serverIdentity := testIdentity(t)
	pendingIdentity := testIdentity(t)
	server := newTLSServer(
		t,
		serverIdentity,
		func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).
				Encode(agentproto.HeartbeatResponse{ServerPins: []agentproto.CertificateFingerprint{
					agentproto.CertificateFingerprint(serverIdentity.Fingerprint.String()),
					agentproto.CertificateFingerprint(pendingIdentity.Fingerprint.String()),
				}})
		},
	)
	client := testClient(t, server.URL+"/", serverIdentity.Fingerprint.String())

	// When
	_, err := client.Heartbeat(context.Background(), 42, "claim-secret")

	// Then
	if err != nil || len(client.pins) != 2 ||
		client.pins[1] != pendingIdentity.Fingerprint {
		t.Fatalf("heartbeat error=%v pins=%v", err, client.pins)
	}
	state, err := agentstate.NewStore(client.stateDir).Load()
	if err != nil || state.ServerURL != server.URL+"/" || client.serverURL != state.ServerURL ||
		len(state.ServerPins) != 2 ||
		state.ServerPins[1] != pendingIdentity.Fingerprint {
		t.Fatalf("persisted pins error=%v pins=%v", err, state.ServerPins)
	}
}

func TestClient_sends_every_lifecycle_mutation(t *testing.T) {
	// Given
	serverIdentity := testIdentity(t)
	paths := make(chan string, 4)
	server := newTLSServer(
		t,
		serverIdentity,
		func(w http.ResponseWriter, r *http.Request) {
			paths <- r.URL.Path
			w.WriteHeader(http.StatusNoContent)
		},
	)
	client := testClient(t, server.URL+"/#", serverIdentity.Fingerprint.String())

	// When
	err := client.Start(context.Background(), 42, "claim-secret")
	if err == nil {
		err = client.Logs(
			context.Background(),
			42,
			agentproto.LogBatchRequest{ClaimToken: "claim-secret"},
		)
	}
	if err == nil {
		err = client.Result(
			context.Background(),
			42,
			agentproto.ResultRequest{
				ClaimToken: "claim-secret",
				State:      agentproto.ResultSucceeded,
			},
		)
	}
	if err == nil {
		err = client.ReportTerminal(t.Context(), 42, agentproto.CancelledRequest{
			ProtocolEnvelope: agentproto.ProtocolEnvelope{Protocol: agentproto.AgentV2},
			ClaimToken:       "claim-secret",
		})
	}

	// Then
	if err != nil {
		t.Fatalf("lifecycle mutation: %v", err)
	}
	for _, want := range []string{"/agent/v1/deployments/42/start", "/agent/v1/deployments/42/logs", "/agent/v1/deployments/42/result", "/agent/v1/deployments/42/cancelled"} {
		if got := <-paths; got != want {
			t.Fatalf("request path = %q, want %q", got, want)
		}
	}
}

func TestPairedRequestsRefuseRedirects(t *testing.T) {
	var forwarded atomic.Int32
	target := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		forwarded.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	other := httptest.NewServer(target)
	defer other.Close()
	identity := testIdentity(t)
	server := newTLSServer(t, identity, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case agentproto.PollPath:
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		case "/agent/v1/deployments/42/logs":
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
		case "/agent/v1/deployments/42/start":
			http.Redirect(w, r, other.URL, http.StatusPermanentRedirect)
		case "/agent/v1/deployments/42/artifact":
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
		default:
			target(w, r)
		}
	})
	client := testClient(t, server.URL, identity.Fingerprint.String())
	check := func(err error, want int) {
		t.Helper()
		var status *StatusError
		if !errors.As(err, &status) || status.Status != want || forwarded.Load() != 0 {
			t.Errorf("redirect %d: err=%v forwarded=%d", want, err, forwarded.Load())
		}
	}
	_, err := client.Poll(t.Context())
	check(err, http.StatusFound)
	check(client.Logs(t.Context(), 42, agentproto.LogBatchRequest{ClaimToken: "claim"}), http.StatusTemporaryRedirect)
	check(client.Start(t.Context(), 42, "claim"), http.StatusPermanentRedirect)
	_, err = client.Artifact(t.Context(), agentproto.PollResponse{DeploymentID: 42, ClaimToken: "claim"}, testArtifactPin([]byte("data")))
	check(err, http.StatusTemporaryRedirect)
}

func TestClient_decodesOnlyItsClaimedEnvelope(t *testing.T) {
	// Given
	client := testClient(
		t,
		"https://agent.example.test",
		testIdentity(t).Fingerprint.String(),
	)
	envelope, err := agentpayload.Seal(
		client.identity.Certificate.Certificate[0],
		42,
		[]byte("payload"),
	)
	if err != nil {
		t.Fatalf("seal envelope: %v", err)
	}

	// When
	decoded, err := client.DecodePayload(
		agentproto.PollResponse{DeploymentID: 42, Payload: string(envelope)},
	)

	// Then
	if err != nil || string(decoded) != "payload" {
		t.Fatalf("decode envelope = %q, %v", decoded, err)
	}
}

func TestClient_stops_on_shutdown(t *testing.T) {
	// Given
	serverIdentity := testIdentity(t)
	server := newTLSServer(
		t,
		serverIdentity,
		func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		},
	)
	client := testClient(t, server.URL, serverIdentity.Fingerprint.String())
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() {
		_, err := client.Poll(ctx)
		finished <- err
	}()

	// When
	cancel()
	client.Close()
	err := <-finished

	// Then
	if err == nil {
		t.Fatal("shutdown did not cancel poll")
	}
}

func newTLSServer(
	t *testing.T,
	identity agenttls.Identity,
	handler http.HandlerFunc,
) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{
		Certificates: []tls.Certificate{identity.Certificate},
		MinVersion:   tls.VersionTLS13,
		ClientAuth:   tls.RequestClientCert,
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func testClient(t *testing.T, serverURL, pin string) *Client {
	t.Helper()
	stateDir := t.TempDir()
	if err := os.Chmod(stateDir, 0o700); err != nil {
		t.Fatalf("secure state directory: %v", err)
	}
	if _, err := agenttls.LoadOrCreate(stateDir, serverURL); err != nil {
		t.Fatalf("create agent identity: %v", err)
	}
	serverPin, err := agenttls.ParseFingerprint(pin)
	if err != nil {
		t.Fatalf("parse server pin: %v", err)
	}
	state, err := agentstate.New(
		serverURL,
		[]agenttls.Fingerprint{serverPin},
		"agent-a",
	)
	if err != nil {
		t.Fatalf("create paired state: %v", err)
	}
	if err := agentstate.NewStore(stateDir).Save(state); err != nil {
		t.Fatalf("save paired state: %v", err)
	}
	client, err := NewPaired(stateDir, "v1")
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	t.Cleanup(client.Close)
	return client
}

func testIdentity(t *testing.T) agenttls.Identity {
	t.Helper()
	identity, err := agenttls.LoadOrCreate(t.TempDir(), "https://127.0.0.1")
	if err != nil {
		t.Fatalf("create identity: %v", err)
	}
	return identity
}
