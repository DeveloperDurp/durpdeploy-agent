package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// The verified archive has a known size. Send it before the readiness receipt
// and send the export request only after the workload has settled.
const stagingSessionScript = `set -euo pipefail
head -c "$1" | tar -xf - -C /stage
printf 'ready\n'
if IFS= read -r action && [ "$action" = export ]; then
    tar -cf - -C /stage . 2>/dev/null
    printf 'durpdeploy-export-complete\n' >&2
    exit 0
fi
exit 1`

type stagingSession struct {
	keeperID   string
	cancel     context.CancelFunc
	input      stagingPipe
	output     stagingPipe
	idle       time.Duration
	done       chan struct{}
	waitErr    error
	requested  bool
	requestErr error
	consumed   bool
}

type stagingPipe struct {
	file *os.File
	idle time.Duration
}

func (p stagingPipe) Read(data []byte) (int, error) {
	if err := p.file.SetReadDeadline(time.Now().Add(p.idle)); err != nil {
		return 0, err
	}
	return p.file.Read(data)
}

func (p stagingPipe) Write(data []byte) (int, error) {
	if err := p.file.SetWriteDeadline(time.Now().Add(p.idle)); err != nil {
		return 0, err
	}
	return p.file.Write(data)
}

func (p stagingPipe) Close() error { return p.file.Close() }

func (s *ContainerStage) startStagingSession(
	ctx context.Context, archive *os.File, capacity int64,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	info, err := archive.Stat()
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Size() < 1024 {
		return false, nil
	}
	if info.Size() > s.runner.policy.Staging.ArchiveBytes {
		return false, ErrInvalidStepExecution
	}
	args := append([]string{"run", "--detach", "--interactive", "--log-driver=none"}, s.keeperArgs(s.keeper, "rw", capacity)...)
	args = append(args, "--entrypoint=/bin/sh", s.runner.stagingImage(), "-c", stagingSessionScript, "staging", strconv.FormatInt(info.Size(), 10))
	if err := s.runKeeper(ctx, s.keeper, args); err != nil {
		return false, err
	}
	if !validPodmanID(s.keeperID) {
		return false, errors.New("staging keeper did not confirm its container ID")
	}
	// The detached keeper owns its mount before any attach operation.
	sessionCtx, cancel := context.WithCancel(ctx)
	childInput, input, err := os.Pipe()
	if err != nil {
		cancel()
		return false, err
	}
	output, childOutput, err := os.Pipe()
	if err != nil {
		cancel()
		return false, errors.Join(err, input.Close(), childInput.Close())
	}
	receipt := sha256.New()
	wait, err := s.attachKeeper(sessionCtx, childInput, childOutput, receipt)
	if err != nil {
		cancel()
		return false, errors.Join(err, input.Close(), childInput.Close(), output.Close(), childOutput.Close())
	}
	idle := time.Duration(s.runner.policy.Transfer.IdleTimeoutSeconds) * time.Second
	session := &stagingSession{
		keeperID: s.keeperID,
		cancel:   cancel, input: stagingPipe{input, idle}, output: stagingPipe{output, idle},
		idle: idle, done: make(chan struct{}),
	}
	s.session = session
	go func() {
		session.waitErr = wait()
		expected := sha256.Sum256([]byte("durpdeploy-export-complete\n"))
		if session.waitErr == nil && !bytes.Equal(receipt.Sum(nil), expected[:]) {
			session.waitErr = errors.New("staging keeper did not confirm a complete export")
		}
		close(session.done)
	}()
	if _, err := io.CopyN(session.input, io.NewSectionReader(archive, 0, info.Size()), info.Size()); err != nil {
		return false, fmt.Errorf("send verified staging archive: %w", err)
	}
	var ready [6]byte
	if _, err := io.ReadFull(session.output, ready[:]); err != nil || string(ready[:]) != "ready\n" {
		return false, errors.New("staging keeper did not confirm archive import")
	}
	return true, nil
}

func (s *stagingSession) export(ctx context.Context, target io.Writer, limit int64) error {
	if s.consumed || !s.requested && !s.running() {
		return ErrInvalidStepExecution
	}
	s.consumed = true
	stop := context.AfterFunc(ctx, s.cancel)
	defer stop()
	s.requestExport()
	if s.requestErr != nil {
		return s.requestErr
	}
	n, err := io.Copy(target, io.LimitReader(s.output, limit+1))
	if err != nil || n > limit {
		s.stop()
		return errors.Join(ErrInvalidStepExecution, err)
	}
	select {
	case <-s.done:
		s.cancel()
		return s.waitErr
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(s.idle):
		s.cancel()
		return errors.New("staging export did not confirm completion")
	}
}

// Called under the executor mutex. Publishing waits for verified workload
// removal, even when this one request starts the helper's export earlier.
func (s *stagingSession) requestExport() {
	if s.requested {
		return
	}
	s.requested = true
	_, err := io.WriteString(s.input, "export\n")
	s.requestErr = errors.Join(err, s.input.Close())
}

func (s *stagingSession) stop() {
	s.cancel()
	_ = s.input.Close()
	_ = s.output.Close()
	<-s.done
}

func (s *stagingSession) running() bool {
	select {
	case <-s.done:
		return false
	default:
		return true
	}
}

func (r *ContainerExecutor) claimKeeperRunning(ctx context.Context, session *stagingSession) bool {
	if session.requested || !session.running() {
		return false
	}
	keeper := session.keeperID
	var info struct{ State *struct{ Running bool } }
	path := "/v5.0.0/libpod/containers/" + url.PathEscape(keeper) + "/json"
	if r.runtimeSocketMatches() && r.runtimeJSON(ctx, path, nil, &info) &&
		info.State != nil && r.runtimeSocketMatches() {
		return info.State.Running && session.running()
	}
	raw, err := r.command(ctx, "inspect", "--format={{.State.Running}}", keeper).Output()
	return err == nil && strings.TrimSpace(string(raw)) == "true" && session.running()
}
