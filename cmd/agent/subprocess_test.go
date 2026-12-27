package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/DeveloperDurp/durpdeploy-agent/payload"
	"github.com/DeveloperDurp/durpdeploy-agent/protocol"
	"github.com/DeveloperDurp/durpdeploy-agent/state"
	"github.com/DeveloperDurp/durpdeploy-agent/transport"
)

func TestAgentSubprocessFixture_heartbeatPins(t *testing.T) {
	fixture := newAgentSubprocessFixture(t, "true")
	client, _ := claimLifecycleClient(t, fixture)

	response, err := client.Heartbeat(t.Context(), 42, "test-claim")
	if err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	want := agentproto.CertificateFingerprint(
		fixture.serverID.Fingerprint.String(),
	)
	if len(response.ServerPins) != 1 || response.ServerPins[0] != want ||
		response.CancelRequested {
		t.Fatalf("unexpected fixture heartbeat: %+v", response)
	}
}

func TestAgentSubprocess_sigtermKillsSpawnedChild(t *testing.T) {
	// Given
	pidDir := t.TempDir()
	if err := os.Chmod(pidDir, 0o777); err != nil {
		t.Fatalf("make PID directory writable: %v", err)
	}
	pidPath := filepath.Join(pidDir, "child.pid")
	fixture := newAgentSubprocessFixture(
		t,
		`sleep 30 & echo $! > "$PID_FILE"; wait`,
	)
	fixture.addVariable(variablePayload{Name: "PID_FILE", Value: pidPath})
	process := fixture.start(t)
	pid := waitForPID(t, pidPath)

	// When
	if err := process.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal agent: %v", err)
	}
	if err := process.Wait(); err != nil {
		t.Fatalf("wait agent: %v", err)
	}

	// Then
	// Killing the process group leaves orphan reaping to init. Its SIGCHLD
	// handler can run just after the agent exits, especially in a busy CI pod.
	// Still require ESRCH; a live child or an unreaped zombie fails the check.
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			break
		}
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("child PID %d remains after agent SIGTERM: %v", pid, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAgentSubprocess_sigterm_unblocks_retrying_log_upload(t *testing.T) {
	// Given
	fixture := newAgentSubprocessFixture(
		t,
		`for ((i=0; i<100; i++)); do echo output; done; while :; do :; done`,
	)
	fixture.logUnavailable = true
	fixture.logUpload = make(chan struct{}, 1)
	process := fixture.start(t)
	select {
	case <-fixture.logUpload:
	case <-time.After(5 * time.Second):
		t.Fatal("log batch was not uploaded")
	}
	// When
	if err := process.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- process.Wait() }()
	// Then
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(15 * time.Second):
		if err := process.Process.Kill(); err != nil {
			t.Error(err)
		}
		if err := <-done; err != nil {
			t.Logf("forced agent exit: %v", err)
		}
		t.Fatal("cancelled agent remained blocked in log upload")
	}
}

func TestAgentSubprocess_pollsAgainAfterStaleStart(t *testing.T) {
	// Given
	marker := filepath.Join(t.TempDir(), "executed")
	fixture := newAgentSubprocessFixture(t, `touch "$MARKER"`)
	fixture.addVariable(variablePayload{Name: "MARKER", Value: marker})
	fixture.startConflict = true
	process := fixture.start(t)

	// When
	select {
	case <-fixture.pollAgain:
	case <-time.After(5 * time.Second):
		_ = process.Process.Signal(syscall.SIGTERM) // Best-effort cleanup before fatal failure.
		_ = process.Wait()
		t.Fatal("agent did not poll again after stale start")
	}
	if err := process.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal agent: %v", err)
	}
	if err := process.Wait(); err != nil {
		t.Fatalf("wait agent: %v", err)
	}

	// Then
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale claim ran deployment script: %v", err)
	}
}

func TestAgentSubprocess_reconnectsAfterRejectedPoll(t *testing.T) {
	fixture := newAgentSubprocessFixture(t, `printf 'recovered\n'`)
	fixture.pollBadRequestOnce = true
	process := fixture.start(t)

	var result agentproto.ResultRequest
	select {
	case result = <-fixture.result:
	case <-time.After(5 * time.Second):
		_ = process.Process.Signal(syscall.SIGTERM)
		_ = process.Wait()
		t.Fatal("agent did not recover after rejected poll")
	}
	if err := process.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal agent: %v", err)
	}
	if err := process.Wait(); err != nil {
		t.Fatalf("wait agent: %v", err)
	}
	if result.State != agentproto.ResultSucceeded {
		t.Fatalf("result state = %q", result.State)
	}
}

type agentSubprocessFixture struct {
	t                  *testing.T
	server             *httptest.Server
	stateDir           string
	payload            deploymentPayload
	identity           agenttls.Identity
	serverID           agenttls.Identity
	mu                 sync.Mutex
	logEvents          []agentproto.LogEvent
	result             chan agentproto.ResultRequest
	shutdown           context.Context
	cancel             context.CancelFunc
	pollServed         bool
	pollRejected       bool
	pollBadRequestOnce bool
	startConflict      bool
	startAcknowledged  func()
	resultReceived     func(agentproto.ResultRequest)
	resultRejected     func()
	logsReceived       func()
	cancelledStatus    int
	cancelledRequests  int
	cancelledReceived  func(agentproto.CancelledRequest)
	logUnavailable     bool
	logUpload          chan struct{}
	resultFailures     int
	resultRequests     int
	pollAgain          chan struct{}
	pollAgainOnce      sync.Once
	stderr             bytes.Buffer
}

func newAgentSubprocessFixture(
	t *testing.T,
	script string,
) *agentSubprocessFixture {
	t.Helper()
	stateDir := t.TempDir()
	if err := os.Chmod(stateDir, 0o700); err != nil {
		t.Fatalf("secure state dir: %v", err)
	}
	identity, err := agenttls.LoadOrCreate(stateDir, "https://127.0.0.1")
	if err != nil {
		t.Fatalf("create agent identity: %v", err)
	}
	serverID, err := agenttls.LoadOrCreate(t.TempDir(), "https://127.0.0.1")
	if err != nil {
		t.Fatalf("create server identity: %v", err)
	}
	shutdown, cancel := context.WithCancel(context.Background())
	fixture := &agentSubprocessFixture{
		t: t, stateDir: stateDir, identity: identity, serverID: serverID,
		shutdown: shutdown, cancel: cancel,
		payload: deploymentPayload{DeploymentID: 42,
			Release: releasePayload{
				ID:        1,
				ProjectID: 1,
				Version:   "v1",
				Steps: []stepPayload{
					{Name: "deploy", ScriptBody: script, SortOrder: 1},
				},
			},
			Environment: environmentPayload{ID: 1, Name: "test"},
			Variables: []variablePayload{
				{Name: "SECRET", Value: "subprocess-secret", Secret: true},
			}},
		result:    make(chan agentproto.ResultRequest, 1),
		pollAgain: make(chan struct{}),
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(fixture.handle))
	server.TLS = &tls.Config{
		Certificates: []tls.Certificate{serverID.Certificate},
		MinVersion:   tls.VersionTLS13,
		ClientAuth:   tls.RequestClientCert,
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	t.Cleanup(cancel)
	fixture.server = server
	return fixture
}

func (fixture *agentSubprocessFixture) handle(
	writer http.ResponseWriter,
	request *http.Request,
) {
	switch request.URL.Path {
	case "/agent/v1/deployments/42/start":
		fixture.mu.Lock()
		conflict := fixture.startConflict
		fixture.mu.Unlock()
		if conflict {
			writer.WriteHeader(http.StatusConflict)
			return
		}
		if fixture.startAcknowledged != nil {
			fixture.startAcknowledged()
		}
		writer.WriteHeader(http.StatusNoContent)
	case "/agent/v1/deployments/42/cancelled":
		fixture.mu.Lock()
		fixture.cancelledRequests++
		status := fixture.cancelledStatus
		fixture.mu.Unlock()
		if status != 0 {
			writer.WriteHeader(status)
			return
		}
		if fixture.cancelledReceived != nil {
			var acknowledgement agentproto.CancelledRequest
			if err := json.NewDecoder(request.Body).
				Decode(&acknowledgement); err != nil {
				fixture.t.Error(err)
			}
			fixture.cancelledReceived(acknowledgement)
		}
		writer.WriteHeader(http.StatusNoContent)
	case agentproto.PollPath:
		fixture.mu.Lock()
		if fixture.pollBadRequestOnce && !fixture.pollRejected {
			fixture.pollRejected = true
			fixture.mu.Unlock()
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		served := fixture.pollServed
		fixture.pollServed = true
		payload := fixture.payload
		payload.Variables = append(
			[]variablePayload(nil),
			fixture.payload.Variables...)
		fixture.mu.Unlock()
		if served {
			fixture.pollAgainOnce.Do(func() { close(fixture.pollAgain) })
			select {
			case <-request.Context().Done():
			case <-fixture.shutdown.Done():
			}
			return
		}
		raw, _ := json.Marshal(payload)
		envelope, _ := agentpayload.Seal(
			fixture.identity.Certificate.Certificate[0],
			42,
			raw,
		)
		_ = json.NewEncoder(writer).
			Encode(agentproto.PollResponse{DeploymentID: 42, Payload: string(envelope), ClaimToken: "test-claim"})
	case "/agent/v1/deployments/42/logs":
		if fixture.logUnavailable {
			select {
			case fixture.logUpload <- struct{}{}:
			default:
			}
			writer.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		batch, err := agentproto.DecodeLogBatch(request.Body)
		if err != nil {
			fixture.t.Error(err)
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		fixture.mu.Lock()
		fixture.logEvents = append(fixture.logEvents, batch.Events...)
		fixture.mu.Unlock()
		if fixture.logsReceived != nil {
			fixture.logsReceived()
		}
		writer.WriteHeader(http.StatusNoContent)
	case "/agent/v1/deployments/42/result":
		fixture.mu.Lock()
		fixture.resultRequests++
		fail := fixture.resultRequests <= fixture.resultFailures
		fixture.mu.Unlock()
		if fail {
			writer.WriteHeader(http.StatusServiceUnavailable)
			if fixture.resultRejected != nil {
				fixture.resultRejected()
			}
			return
		}
		var result agentproto.ResultRequest
		_ = json.NewDecoder(request.Body).Decode(&result)
		if fixture.resultReceived != nil {
			fixture.resultReceived(result)
		}
		fixture.result <- result
		writer.WriteHeader(http.StatusNoContent)
	case "/agent/v1/deployments/42/heartbeat":
		_ = json.NewEncoder(writer).Encode(agentproto.HeartbeatResponse{
			ServerPins: []agentproto.CertificateFingerprint{
				agentproto.CertificateFingerprint(
					fixture.serverID.Fingerprint.String(),
				),
			},
		})
	default:
		writer.WriteHeader(http.StatusNotFound)
	}
}

func (fixture *agentSubprocessFixture) addVariable(variable variablePayload) {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	fixture.payload.Variables = append(fixture.payload.Variables, variable)
}

func (fixture *agentSubprocessFixture) savePairedState(t *testing.T) {
	t.Helper()
	state, err := agentstate.New(
		fixture.server.URL,
		[]agenttls.Fingerprint{fixture.serverID.Fingerprint},
		"agent-test",
	)
	if err != nil {
		t.Fatalf("create paired state: %v", err)
	}
	if err := agentstate.NewStore(fixture.stateDir).Save(state); err != nil {
		t.Fatalf("save paired state: %v", err)
	}
}

func (fixture *agentSubprocessFixture) start(t *testing.T, extraEnvironment ...string) *exec.Cmd {
	t.Helper()
	fixture.savePairedState(t)
	binary := filepath.Join(t.TempDir(), "durpdeploy-agent")
	build := exec.Command(
		"go",
		"build",
		"-tags",
		"agenttest",
		"-o",
		binary,
		".",
	)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build agent: %v: %s", err, output)
	}
	command := exec.Command(binary)
	command.Stderr = &fixture.stderr
	command.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"DURPDEPLOY_AGENT_STATE_DIR=" + fixture.stateDir,
		"DURPDEPLOY_AGENT_VERSION=test",
	}
	command.Env = append(command.Env, extraEnvironment...)
	for _, value := range command.Env {
		if strings.HasPrefix(value, "DURPDEPLOY_SECRET_KEY=") {
			t.Fatal("agent received server secret key")
		}
	}
	if err := command.Start(); err != nil {
		t.Fatalf("start agent: %v", err)
	}
	return command
}

func (fixture *agentSubprocessFixture) startWithCleanup(t *testing.T, extraEnvironment ...string) func() {
	t.Helper()
	process := fixture.start(t, extraEnvironment...)
	stop := sync.OnceFunc(func() {
		if err := process.Process.Signal(syscall.SIGTERM); err != nil {
			t.Error(err)
		}
		if err := process.Wait(); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(stop)
	return stop
}

func (fixture *agentSubprocessFixture) logs() []string {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	lines := make([]string, len(fixture.logEvents))
	for index, event := range fixture.logEvents {
		if event.Sequence != agentproto.LogSequence(index+1) {
			fixture.t.Fatalf("log sequence %d = %d", index, event.Sequence)
		}
		lines[index] = event.Line
	}
	return lines
}
