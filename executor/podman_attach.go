package executor

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"os"
	"sync"
	"time"
)

// Attach only to the keeper ID returned by its successful detached creation.
// No archive bytes are sent until the socket accepts the protocol upgrade.
func (s *ContainerStage) attachKeeper(ctx context.Context, input, output *os.File, receipt io.Writer) (func() error, error) {
	if stream := s.keeperStream(ctx); stream != nil {
		return func() error {
			closePipes := sync.OnceFunc(func() {
				_ = stream.Close()
				_ = input.Close()
				_ = output.Close()
			})
			stop := context.AfterFunc(ctx, closePipes)
			defer stop()
			copied := make(chan error, 1)
			go func() {
				_, err := io.Copy(stream, input)
				copied <- err
			}()
			err := copyKeeperFrames(stream, output, receipt)
			closePipes()
			inputErr := <-copied
			// The receiver closes the input pipe to join the copier. On EOF,
			// stagingSession checks the separate export-completion receipt.
			if err == nil && ctx.Err() == nil && errors.Is(inputErr, os.ErrClosed) {
				inputErr = nil
			}
			return errors.Join(err, inputErr)
		}, nil
	}
	command := s.runner.command(ctx, "attach", "--detach-keys=", "--sig-proxy=false", s.keeperID)
	command.Stdin, command.Stdout, command.Stderr = input, output, receipt
	if err := command.Start(); err != nil {
		return nil, err
	}
	_ = input.Close()
	_ = output.Close()
	return command.Wait, nil
}

func (s *ContainerStage) keeperStream(ctx context.Context) io.ReadWriteCloser {
	r := s.runner
	if !validPodmanID(s.keeperID) || !r.nativePodman() {
		return nil
	}
	probe, done := context.WithTimeout(ctx, 500*time.Millisecond)
	matches := r.podmanAPIMatches(probe)
	done()
	if !matches {
		return nil
	}
	path := "http://runtime/v5.0.0/libpod/containers/" + s.keeperID +
		"/attach?stream=true&stdin=true&stdout=true&stderr=true&detachKeys="
	headers, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(2*time.Second, cancel)
	request, err := http.NewRequestWithContext(headers, http.MethodPost, path, nil)
	if err != nil {
		timer.Stop()
		cancel()
		return nil
	}
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", "tcp")
	response, err := r.runtimeClient.Do(request)
	onTime := timer.Stop()
	if err != nil {
		cancel()
		return nil
	}
	stream, ok := response.Body.(io.ReadWriteCloser)
	if !onTime || !ok || response.StatusCode != http.StatusSwitchingProtocols || !r.runtimeSocketMatches() {
		_ = response.Body.Close()
		cancel()
		return nil
	}
	return &keeperConnection{ReadWriteCloser: stream, cancel: cancel}
}

type keeperConnection struct {
	io.ReadWriteCloser
	cancel context.CancelFunc
}

func (c *keeperConnection) Close() error {
	c.cancel()
	return c.ReadWriteCloser.Close()
}

func copyKeeperFrames(stream io.Reader, output, receipt io.Writer) error {
	var header [8]byte
	for {
		if _, err := io.ReadFull(stream, header[:]); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		target := output
		switch header[0] {
		case 1:
		case 2:
			target = receipt
		default:
			return errors.New("unexpected staging stream channel")
		}
		// Copy directly into the bounded pipe or receipt hash. The runtime
		// controls the frame length, never an allocation.
		if _, err := io.CopyN(target, stream, int64(binary.BigEndian.Uint32(header[4:]))); err != nil {
			return err
		}
	}
}
