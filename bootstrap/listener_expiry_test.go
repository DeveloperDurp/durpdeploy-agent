package agentbootstrap_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/DeveloperDurp/durpdeploy-agent/bootstrap"
)

func TestBootstrap_ExpiresPendingOfferButKeepsCommittedPairingAvailable(
	t *testing.T,
) {
	// Given
	serverIdentity := newServerInitIdentity(t)
	pullEndpoint := testServerInitEndpoint(t)
	config := agentbootstrap.Config{PairingTTL: time.Second}
	committed := newServerInitListener(t, config)

	if status := postServerInit(
		t,
		committed,
		serverIdentity,
		serverInitRequest(
			t,
			committed,
			committed.Offer().Code,
			serverIdentity,
			pullEndpoint,
		),
	); status != http.StatusNoContent {
		t.Fatalf("commit status = %d, want %d", status, http.StatusNoContent)
	}

	// When
	pending := newServerInitListener(t, config)
	select {
	case <-pending.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("pending listener did not stop at offer expiry")
	}

	acknowledgement := serverInitRequest(
		t,
		committed,
		committed.Offer().Code,
		serverIdentity,
		pullEndpoint,
	)
	acknowledgement.CompletionAck = true
	status := postServerInit(t, committed, serverIdentity, acknowledgement)

	// Then
	if status != http.StatusNoContent {
		t.Fatalf(
			"acknowledgement status = %d, want %d",
			status,
			http.StatusNoContent,
		)
	}
	select {
	case <-committed.Paired():
	default:
		t.Fatal("committed listener did not accept completion acknowledgement")
	}
}
