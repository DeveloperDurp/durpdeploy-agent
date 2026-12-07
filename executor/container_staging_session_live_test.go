//go:build containertest

package executor

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"testing"
	"time"

	agentproto "github.com/DeveloperDurp/durpdeploy-agent/protocol"
)

func TestContainerLive_claim_stage_streams_and_cleans_up(t *testing.T) {
	runner := liveContainerRunner(t)
	if runner.Runtime() != agentproto.RuntimePodman {
		t.Skip("attached staging is a Podman optimization")
	}
	for _, cancelBeforeExport := range []bool{false, true} {
		name := "export"
		if cancelBeforeExport {
			name = "cancel"
		}
		t.Run(name, func(t *testing.T) {
			testClaimStageSession(t, runner, cancelBeforeExport)
		})
	}
}

func testClaimStageSession(t *testing.T, runner *ContainerExecutor, cancelBeforeExport bool) {
	t.Helper()
	archive, err := os.CreateTemp(t.TempDir(), "claim.tar")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = archive.Close() })
	if _, err := archive.Write(liveArtifactTAR(t).Bytes()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stage, err := runner.NewClaimStage(ctx, archive)
	if stage != nil {
		t.Cleanup(func() { closeLiveArtifact(t, stage) })
	}
	if err != nil || stage.session == nil {
		t.Fatalf("start attached claim staging: %v", err)
	}
	if cancelBeforeExport {
		cancel()
		<-stage.session.done
		if runner.claimKeeperRunning(t.Context(), stage.session) {
			t.Fatal("a disconnected staging session accepted another workload")
		}
	} else {
		verifyLiveClaimStageExport(t, runner, stage)
	}
	closeLiveArtifact(t, stage)
	assertLiveArtifactResourcesGone(t, runner)
}

func verifyLiveClaimStageExport(t *testing.T, runner *ContainerExecutor, stage *ContainerStage) {
	t.Helper()
	job := NewJob(JobConfig{
		ExecutionMode:  agentproto.ExecutionContainer,
		ContainerImage: "docker.io/library/bash:5.2",
		StageVolume:    stage.Volume,
		ScriptBody: `set -eu
test "$(cat "$DURPDEPLOY_STAGE_DIR/input")" = pinned
rm "$DURPDEPLOY_STAGE_DIR/tool.sh"
printf updated >"$DURPDEPLOY_STAGE_DIR/input"`,
		Timeout: time.Minute,
	})
	if err := NewExecutorWithContainers(runner).Execute(t.Context(), job,
		NewCallbacks(CallbacksConfig{WriteLog: func(line string) error {
			t.Log(line)
			return nil
		}})); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := stage.Export(t.Context(), &output); err != nil {
		t.Fatal(err)
	}
	reader := tar.NewReader(&output)
	found := false
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Name == "./" || header.Name == "." {
			continue
		}
		content, err := io.ReadAll(reader)
		if header.Name != "./input" || string(content) != "updated" || err != nil {
			t.Fatalf("unexpected staging member %q: %q (%v)", header.Name, content, err)
		}
		found = true
	}
	if !found {
		t.Fatal("exported archive did not include the updated staging file")
	}
}
