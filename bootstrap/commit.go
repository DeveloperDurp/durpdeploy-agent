package agentbootstrap

import (
	"context"
	"errors"
	"net/http"
	"os"

	"github.com/DeveloperDurp/durpdeploy-agent/protocol"
	"github.com/DeveloperDurp/durpdeploy-agent/state"
	"github.com/DeveloperDurp/durpdeploy-agent/transport"
)

func (listener *Listener) serverInit(
	writer http.ResponseWriter,
	request *http.Request,
) {
	if request.Method != http.MethodPost {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	pairRequest, err := agentproto.DecodeRequest[agentproto.PairRequest](
		request.Body,
	)
	if err != nil || pairRequest.AgentID == "" || request.TLS == nil ||
		len(request.TLS.PeerCertificates) != 1 {
		writer.WriteHeader(http.StatusUnauthorized)
		return
	}
	serverFingerprint := agenttls.FingerprintOf(
		request.TLS.PeerCertificates[0].Raw,
	)
	serverPin, err := agentproto.ParseSHA256Pin(serverFingerprint.String())
	if err != nil || serverPin != pairRequest.ServerPin {
		writer.WriteHeader(http.StatusUnauthorized)
		return
	}
	err = listener.commit(request.Context(), pairRequest, serverFingerprint)
	if err != nil {
		var pathErr *os.PathError
		var linkErr *os.LinkError
		switch {
		case errors.As(err, &pathErr), errors.As(err, &linkErr),
			errors.Is(err, http.ErrServerClosed), errors.Is(err, context.Canceled):
			writer.WriteHeader(http.StatusServiceUnavailable)
		case errors.Is(err, agentproto.ErrPairingCodeUsed):
			writer.WriteHeader(http.StatusGone)
		default:
			writer.WriteHeader(http.StatusUnauthorized)
		}
		return
	}
	if listener.afterPairCommit != nil && listener.afterPairCommit(writer) {
		return
	}
	writer.WriteHeader(http.StatusNoContent)
	if pairRequest.CompletionAck {
		listener.pairedOnce.Do(func() { close(listener.paired) })
	}
}

func (listener *Listener) commit(
	ctx context.Context,
	pairRequest agentproto.PairRequest,
	serverFingerprint agenttls.Fingerprint,
) error {
	// Serialize the clock sample and agent ID with the session's durable commit.
	select {
	case listener.committing <- struct{}{}:
		defer func() { <-listener.committing }()
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-listener.done:
		return http.ErrServerClosed
	default:
	}
	if listener.pairedID != "" && listener.pairedID != pairRequest.AgentID {
		return agentproto.ErrPairingCodeUsed
	}
	_, err := listener.session.PairAndCommit(
		listener.now(),
		agentproto.PairingConfirmation{
			Code: pairRequest.PairingCode, ObservedAgent: pairRequest.AgentPin,
			ServerPin: pairRequest.ServerPin, PullEndpoint: pairRequest.PullEndpoint,
		},
		func() error {
			return listener.save(agentstate.State{
				ServerURL:    pairRequest.PullEndpoint.String(),
				ServerPins:   []agenttls.Fingerprint{serverFingerprint},
				AgentID:      pairRequest.AgentID,
				AgentVersion: string(listener.agentVersion),
			})
		},
	)
	if err == nil {
		listener.pairedID = pairRequest.AgentID
	}
	return err
}
