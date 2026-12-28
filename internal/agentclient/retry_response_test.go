package agentclient

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/DeveloperDurp/durpdeploy-agent/protocol"
)

func TestClient_retries_malformed_success_response(t *testing.T) {
	serverIdentity := testIdentity(t)
	calls := 0
	server := newTLSServer(
		t,
		serverIdentity,
		func(w http.ResponseWriter, _ *http.Request) {
			calls++
			if calls == 1 {
				w.WriteHeader(http.StatusOK)
				return
			}
			_ = json.NewEncoder(w).Encode(agentproto.PollResponse{
				DeploymentID: 42, Payload: "ciphertext", ClaimToken: "claim-secret",
			})
		},
	)
	client := testClient(t, server.URL, serverIdentity.Fingerprint.String())
	var delays []time.Duration
	client.sleep = func(_ context.Context, delay time.Duration) error {
		delays = append(delays, delay)
		return nil
	}
	client.jitter = func(limit int64) (int64, error) { return limit - 1, nil }

	response, err := client.Poll(context.Background())

	if err != nil || calls != 2 || len(delays) != 1 ||
		response == nil || response.DeploymentID != 42 {
		t.Fatalf(
			"response=%+v err=%v calls=%d delays=%v",
			response,
			err,
			calls,
			delays,
		)
	}
}

func TestRetryAfterBoundsSecondsBeforeConversion(t *testing.T) {
	for raw, want := range map[string]time.Duration{
		"9223372036":           9223372036 * time.Second,
		"9223372037":           math.MaxInt64,
		"9223372036854775808":  math.MaxInt64,
		"9223372036854775808s": 0,
		"-1":                   0,
	} {
		if got := parseRetryAfter(raw, time.Time{}); got != want {
			t.Errorf("Retry-After %q = %v, want %v", raw, got, want)
		}
	}
}
