//go:build linux

package main

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/DeveloperDurp/durpdeploy-agent/bootstrap"
	"github.com/DeveloperDurp/durpdeploy-agent/resourcepolicy"
	"github.com/DeveloperDurp/durpdeploy-agent/state"
	"github.com/DeveloperDurp/durpdeploy-agent/transport"
)

func TestPairingExpiryDoesNotPollVisibleUnacknowledgedState(t *testing.T) {
	fixture := newAgentSubprocessFixture(t, "")
	fixture.pollBadRequestOnce = true
	sink, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stdout
	os.Stdout = sink
	t.Cleanup(func() { os.Stdout = original; _ = sink.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	offers := 0
	settings := agentbootstrap.Config{
		StateDir: fixture.stateDir, ListenAddr: "127.0.0.1:0", PairingTTL: 50 * time.Millisecond,
		Now: func() time.Time {
			offers++
			if offers == 1 {
				// Model a failed post-rename sync. The file is visible and a
				// subsequent load can sync it, but the server has not activated.
				err := agentstate.NewStore(fixture.stateDir).Save(agentstate.State{
					ServerURL: fixture.server.URL, AgentID: "agent-test",
					ServerPins: []agenttls.Fingerprint{fixture.serverID.Fingerprint},
				})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				cancel()
			}
			return time.Now()
		},
	}
	err = run(ctx, config{stateDir: fixture.stateDir, bootstrap: settings, limits: resourcepolicy.Defaults()})
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if !errors.Is(err, context.Canceled) || offers != 2 || fixture.pollRejected || fixture.pollServed {
		t.Fatalf("expiry did not renew bootstrap without polling: offers=%d, poll=%t, err=%v",
			offers, fixture.pollRejected || fixture.pollServed, err)
	}
}
