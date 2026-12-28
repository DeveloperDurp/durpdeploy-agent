package agentbootstrap_test

import (
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DeveloperDurp/durpdeploy-agent/bootstrap"
	"github.com/DeveloperDurp/durpdeploy-agent/state"
)

func TestBootstrap_RetryAfterInterruptedCommitAndLostAcknowledgement(t *testing.T) {
	dir := t.TempDir()
	var interrupted atomic.Bool
	listener := newServerInitListener(t, agentbootstrap.Config{
		StateDir: dir, AgentVersion: "test-build",
		AfterPairCommit: func(w http.ResponseWriter) bool {
			if interrupted.CompareAndSwap(false, true) {
				w.WriteHeader(http.StatusServiceUnavailable)
				return true
			}
			return false
		},
	})
	server := newServerInitIdentity(t)
	request := serverInitRequest(t, listener, listener.Offer().Code, server, testServerInitEndpoint(t))
	if status := postServerInit(t, listener, server, request); status != http.StatusServiceUnavailable {
		t.Fatalf("interrupted response status = %d", status)
	}
	for _, ack := range []bool{false, true} {
		request.CompletionAck = ack
		changed := request
		changed.AgentID = "different-agent"
		if status := postServerInit(t, listener, server, changed); status != http.StatusGone {
			t.Fatalf("changed ID (ack=%v) status = %d", ack, status)
		}
		select {
		case <-listener.Paired():
			t.Fatal("listener signalled completion before matching acknowledgement")
		default:
		}
		if status := postServerInit(t, listener, server, request); status != http.StatusNoContent {
			t.Fatalf("same ID (ack=%v) status = %d", ack, status)
		}
	}
	select {
	case <-listener.Paired():
	case <-time.After(time.Second):
		t.Fatal("missing pairing completion")
	}
	got, err := agentstate.NewStore(dir).Load()
	if err != nil || got.AgentID != request.AgentID || got.AgentVersion != "test-build" ||
		len(got.ServerPins) != 1 || got.ServerPins[0] != server.Fingerprint {
		t.Fatalf("incorrect trust after retries: %v", err)
	}
}

func TestBootstrap_StorageFailureAllowsRetry(t *testing.T) {
	dir := t.TempDir()
	listener := newServerInitListener(t, agentbootstrap.Config{StateDir: dir})
	server := newServerInitIdentity(t)
	req := serverInitRequest(t, listener, listener.Offer().Code, server, testServerInitEndpoint(t))
	obstruction := filepath.Join(dir, agentstate.FileName)
	if err := os.Mkdir(obstruction, 0o700); err != nil {
		t.Fatal(err)
	}
	if status := postServerInit(t, listener, server, req); status != http.StatusServiceUnavailable {
		t.Fatalf("failed publication status = %d", status)
	}
	if err := os.Remove(obstruction); err != nil {
		t.Fatal(err)
	}
	if status := postServerInit(t, listener, server, req); status != http.StatusNoContent {
		t.Fatalf("retry status = %d", status)
	}
}
