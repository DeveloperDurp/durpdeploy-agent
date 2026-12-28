package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/DeveloperDurp/durpdeploy-agent/bootstrap"
	"github.com/DeveloperDurp/durpdeploy-agent/state"
)

func runBootstrap(ctx context.Context, config agentbootstrap.Config) error {
	paired, err := runPairingOffer(ctx, config)
	if !errors.Is(err, agentstate.ErrRePairRequired) {
		return err
	}
	// An expired offer can leave a visible state file after a failed sync.
	// Keep renewing here so the supervisor cannot mistake it for an ACK.
	for !paired && ctx.Err() == nil {
		slog.Warn("pairing incomplete; retrying", "err", err, "retry_in", reconnectDelay)
		if !waitForRetry(ctx) {
			return ctx.Err()
		}
		paired, err = runPairingOffer(ctx, config)
	}
	return err
}

func runPairingOffer(ctx context.Context, config agentbootstrap.Config) (paired bool, err error) {
	listener, err := agentbootstrap.Start(config)
	if err != nil {
		return false, err
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(
			context.Background(),
			time.Second,
		)
		defer cancel()
		err = errors.Join(err, listener.Shutdown(shutdownCtx))
	}()
	encoded, err := json.Marshal(listener.Offer().Code)
	if err != nil {
		return false, fmt.Errorf("encode pairing code: %w", err)
	}
	var code string
	if err := json.Unmarshal(encoded, &code); err != nil {
		return false, fmt.Errorf("decode pairing code: %w", err)
	}
	if err := writePairingOffer(os.Stdout, code, listener.Offer().AgentPin.String()); err != nil {
		return false, err
	}
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-listener.Paired():
		return true, nil
	case <-listener.Done():
		return false, agentstate.ErrRePairRequired
	}
}

func writePairingOffer(output io.Writer, code, fingerprint string) error {
	if _, err := fmt.Fprintf(output, "Pairing code: %s\n", code); err != nil {
		return fmt.Errorf("write pairing code: %w", err)
	}
	if _, err := fmt.Fprintf(output, "Agent fingerprint: %s\n", fingerprint); err != nil {
		return fmt.Errorf("write agent fingerprint: %w", err)
	}
	return nil
}
