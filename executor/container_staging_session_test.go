//go:build linux

package executor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agentproto "github.com/DeveloperDurp/durpdeploy-agent/protocol"
)

func TestKeeperFramesSeparateArchiveAndReceipt(t *testing.T) {
	data := []byte{1, 0, 0, 0, 0, 0, 0, 2, 'a', 'b', 2, 0, 0, 0, 0, 0, 0, 1, 'c'}
	var output, receipt bytes.Buffer
	if err := copyKeeperFrames(bytes.NewReader(data), &output, &receipt); err != nil ||
		output.String() != "ab" || receipt.String() != "c" {
		t.Fatalf("stdout=%q stderr=%q err=%v", &output, &receipt, err)
	}
	for _, frame := range [][]byte{data[:5], data[:9], {3, 0, 0, 0, 0, 0, 0, 0}, {1, 0, 0, 0, 255, 255, 255, 255}} {
		if err := copyKeeperFrames(bytes.NewReader(frame), io.Discard, io.Discard); err == nil {
			t.Fatalf("invalid frame accepted: %x", frame)
		}
	}
}

func TestStagingPipeBoundsIdleRead(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = reader.Close()
		_ = writer.Close()
	}()
	pipe := stagingPipe{file: reader, idle: 10 * time.Millisecond}
	if _, err := pipe.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("idle read: %v", err)
	}
}

type claimStageCase struct {
	name, ready, receipt string
	cancel, limit        bool
}

func TestClaimStagePodmanSocketLifecycle(t *testing.T) {
	for _, tc := range []claimStageCase{
		{name: "complete export", ready: "ready\n", receipt: "durpdeploy-export-complete\n"},
		{name: "missing export receipt", ready: "ready\n"},
		{name: "wrong import receipt", ready: "wrong\n"},
		{name: "cancel before export", ready: "ready\n", cancel: true},
		{name: "export exceeds limit", ready: "ready\n", limit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkClaimStageCase(t, tc)
		})
	}
}

func checkClaimStageCase(t *testing.T, tc claimStageCase) {
	t.Helper()
	archive := stageTestArchive(t).Bytes()
	runner, id := claimStageRuntime(t, "")
	var removed atomic.Bool
	serveNativePodman(t, runner, claimStageHandler(t, id, &removed, func(conn *bufio.ReadWriter) error {
		return exchangeTestArchive(conn, archive, tc.ready, tc.receipt)
	}))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stage, err := runner.NewClaimStage(ctx, claimStageFile(t, archive))
	if tc.ready != "ready\n" {
		if err == nil || !strings.Contains(err.Error(), "did not confirm archive import") ||
			errors.Is(err, ErrContainerCleanup) {
			t.Fatalf("wrong import receipt returned %v", err)
		}
		if !removed.Load() {
			t.Fatal("failed import did not remove the keeper")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := stage.Close(context.WithoutCancel(t.Context())); err != nil {
			t.Error(err)
		}
	})
	verifyClaimStageOutcome(t, ctx, cancel, stage, archive, tc)
}

func verifyClaimStageOutcome(
	t *testing.T, ctx context.Context, cancel context.CancelFunc, stage *ContainerStage,
	archive []byte, tc claimStageCase,
) {
	t.Helper()
	if stage.session == nil || !stage.runner.claimKeeperRunning(ctx, stage.session) {
		t.Fatal("import did not leave the confirmed keeper ready")
	}
	switch {
	case tc.cancel:
		cancel()
		verifyCancelledStage(t, stage)
	case tc.limit:
		if err := stage.session.export(ctx, io.Discard, 1); !errors.Is(err, ErrInvalidStepExecution) {
			t.Fatalf("oversized export returned %v", err)
		}
	default:
		verifyTestStageExport(t, ctx, stage, archive, tc.receipt != "")
	}
}

func verifyCancelledStage(t *testing.T, stage *ContainerStage) {
	t.Helper()
	select {
	case <-stage.session.done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation left the attach session open")
	}
	if err := stage.Export(t.Context(), io.Discard); !errors.Is(err, ErrInvalidStepExecution) {
		t.Fatalf("export on a cancelled stage returned %v", err)
	}
}

func verifyTestStageExport(t *testing.T, ctx context.Context, stage *ContainerStage, archive []byte, confirmed bool) {
	t.Helper()
	stage.session.requestExport()
	var exported bytes.Buffer
	err := stage.Export(ctx, &exported)
	if !confirmed {
		if err == nil || !strings.Contains(err.Error(), "did not confirm a complete export") {
			t.Fatalf("missing export receipt returned %v", err)
		}
		return
	}
	if err != nil || !bytes.Equal(exported.Bytes(), archive) {
		t.Fatalf("exported %d bytes, want %d: %v", exported.Len(), len(archive), err)
	}
	if err := stage.Export(ctx, io.Discard); !errors.Is(err, ErrInvalidStepExecution) {
		t.Fatalf("repeated export returned %v", err)
	}
}

func TestClaimStageFallsBackToCLIWithKeeperID(t *testing.T) {
	archive := stageTestArchive(t).Bytes()
	cliAttach := fmt.Sprintf(`
attach)
  test "$6" = %s || exit 2
  head -c %d > "$HOME/keeper-input.tar"
  printf 'ready\n'
  read -r action && test "$action" = export || exit 2
  cat "$HOME/keeper-input.tar"
  printf 'durpdeploy-export-complete\n' >&2 ;;
`, strings.Repeat("a", 64), len(archive))
	runner, id := claimStageRuntime(t, cliAttach)
	var attemptedAttach, removed atomic.Bool
	handler := claimStageHandler(t, id, &removed, nil)
	serveNativePodman(t, runner, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/attach") {
			attemptedAttach.Store(true)
		}
		handler(w, r)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stage, err := runner.NewClaimStage(ctx, claimStageFile(t, archive))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := stage.Close(context.WithoutCancel(ctx)); err != nil {
			t.Error(err)
		}
	}()
	if !attemptedAttach.Load() {
		t.Fatal("CLI attach ran before the native socket returned its response")
	}
	verifyTestStageExport(t, ctx, stage, archive, true)
}

func claimStageRuntime(t *testing.T, cliAttach string) (*ContainerExecutor, string) {
	t.Helper()
	runner, _ := containerFixture(t, agentproto.RuntimePodman)
	id := strings.Repeat("a", 64)
	cli := fmt.Sprintf(`#!/bin/sh
case "$3" in
run) printf '%%s\n' %s ;;
volume) exit 0 ;;
%s
*) exit 2 ;;
esac
`, id, cliAttach)
	if err := os.WriteFile(runner.binary, []byte(cli), 0700); err != nil {
		t.Fatal(err)
	}
	return runner, id
}

func claimStageFile(t *testing.T, archive []byte) *os.File {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "claim.tar"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	if _, err := file.Write(archive); err != nil {
		t.Fatal(err)
	}
	return file
}

func claimStageHandler(
	t *testing.T, id string, removed *atomic.Bool, exchange func(*bufio.ReadWriter) error,
) http.HandlerFunc {
	t.Helper()
	path := "/v5.0.0/libpod/containers/" + id
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v5.0.0/libpod/images/" + stagingHelperImage + "/json":
			_, _ = fmt.Fprintf(w, `{"Id":%q,"Config":{}}`, id)
		case "GET " + path + "/json":
			_, _ = io.WriteString(w, `{"State":{"Running":true}}`)
		case "DELETE " + path:
			removed.Store(true)
			_, _ = fmt.Fprintf(w, `[{"Id":%q}]`, id)
		case "POST " + path + "/attach":
			if exchange == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if err := serveTestKeeper(w, r, exchange); err != nil {
				t.Errorf("attach: %v", err)
			}
		default:
			t.Errorf("unexpected runtime request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func serveTestKeeper(w http.ResponseWriter, r *http.Request, exchange func(*bufio.ReadWriter) error) error {
	if r.Header.Get("Upgrade") != "tcp" || r.URL.Query().Get("stdin") != "true" {
		return fmt.Errorf("missing requested attach protocol: %s", r.URL)
	}
	conn, stream, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	if _, err := stream.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n"); err != nil {
		return err
	}
	if err := stream.Flush(); err != nil {
		return err
	}
	return exchange(stream)
}

func exchangeTestArchive(stream *bufio.ReadWriter, archive []byte, ready, receipt string) error {
	incoming := make([]byte, len(archive))
	if _, err := io.ReadFull(stream, incoming); err != nil {
		return err
	}
	if !bytes.Equal(incoming, archive) {
		return errors.New("keeper did not receive the complete archive from its start")
	}
	if err := writeKeeperTestFrame(stream.Writer, 1, []byte(ready)); err != nil {
		return err
	}
	command, err := stream.ReadString('\n')
	if errors.Is(err, io.EOF) && command == "" {
		return nil
	}
	if err != nil || command != "export\n" {
		return fmt.Errorf("unexpected keeper command %q: %v", command, err)
	}
	if err := writeKeeperTestFrame(stream.Writer, 1, archive); err != nil {
		return err
	}
	if receipt == "" {
		return nil
	}
	return writeKeeperTestFrame(stream.Writer, 2, []byte(receipt))
}

func writeKeeperTestFrame(stream *bufio.Writer, channel byte, data []byte) error {
	header := [8]byte{channel}
	binary.BigEndian.PutUint32(header[4:], uint32(len(data)))
	if _, err := stream.Write(header[:]); err != nil {
		return err
	}
	if _, err := stream.Write(data); err != nil {
		return err
	}
	return stream.Flush()
}
