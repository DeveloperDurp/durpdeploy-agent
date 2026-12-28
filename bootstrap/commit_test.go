package agentbootstrap

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DeveloperDurp/durpdeploy-agent/protocol"
	"github.com/DeveloperDurp/durpdeploy-agent/state"
	"github.com/DeveloperDurp/durpdeploy-agent/transport"
)

func TestQueuedPairingRechecksTimeAfterFailedSave(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		code, err := newPairingCode()
		if err != nil {
			t.Fatal(err)
		}
		pin, err := agentproto.ParseSHA256Pin(agenttls.Fingerprint{}.String())
		if err != nil {
			t.Fatal(err)
		}
		endpoint, err := agentproto.ParsePullEndpoint("https://server.example.test")
		if err != nil {
			t.Fatal(err)
		}
		session, err := agentproto.NewPairingSession(agentproto.PairingOffer{
			Code: code, AgentPin: pin, ExpiresAt: time.Now().Add(time.Second),
		})
		if err != nil {
			t.Fatal(err)
		}
		failed := errors.New("cannot save state")
		saves := 0
		listener := &Listener{
			session: session, now: time.Now, committing: make(chan struct{}, 1),
			save: func(agentstate.State) error {
				saves++
				time.Sleep(2 * time.Second)
				return failed
			},
		}
		req := agentproto.PairRequest{AgentID: "agent", PairingCode: code, AgentPin: pin, ServerPin: pin, PullEndpoint: endpoint}
		first := make(chan error, 1)
		go func() { first <- listener.commit(t.Context(), req, agenttls.Fingerprint{}) }()
		synctest.Wait()
		err = listener.commit(t.Context(), req, agenttls.Fingerprint{})
		if !errors.Is(<-first, failed) || !errors.Is(err, agentproto.ErrPairingCodeExpired) || saves != 1 {
			t.Fatalf("queued request = %v, saves = %d", err, saves)
		}
	})
}
