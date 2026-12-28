//go:build linux

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/DeveloperDurp/durpdeploy-agent/executor"
	"github.com/DeveloperDurp/durpdeploy-agent/internal/agentclient"
	agentproto "github.com/DeveloperDurp/durpdeploy-agent/protocol"
)

func TestUnstagedHostCleanupBeforeRecovery(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission failure requires a non-root agent")
	}
	for _, mode := range []string{"host", "runtime", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			fixture := newAgentSubprocessFixture(t, `set -eu
test -z "${DURPDEPLOY_STAGE_DIR+x}"
printf x >> "$ATTEMPTS"
chmod 000 .`)
			client, _ := claimLifecycleClient(t, fixture)
			if mode == "host" {
				client.Close()
				var err error
				client, err = agentclient.NewPaired(fixture.stateDir, "test")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(client.Close)
			}
			step := &fixture.payload.Release.Steps[0]
			step.ExecutionMode, step.ContainerImage, step.MaxRetries = "", "", 1
			if mode == "mixed" {
				fixture.payload.Release.Steps = append(fixture.payload.Release.Steps, stepPayload{
					Name: "next", ScriptBody: "exit 0", SortOrder: 2,
					ExecutionMode: agentproto.ExecutionContainer, ContainerImage: "test/image",
				})
			}
			attempts := filepath.Join(t.TempDir(), "attempts")
			fixture.addVariable(variablePayload{Name: "ATTEMPTS", Value: attempts})
			stage := filepath.Join(fixture.stateDir, "staging")
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			if err := runPaired(ctx, client); !errors.Is(err, executor.ErrHostProcessCleanup) {
				t.Fatalf("missing host cleanup barrier: %v", err)
			}
			client.Close()
			if data, err := os.ReadFile(attempts); err != nil || string(data) != "x" {
				t.Fatalf("expected one attempt, got %q, %v", data, err)
			}
			assertBlocked := func() {
				t.Helper()
				select {
				case <-fixture.pollAgain:
					t.Fatal("polled before recovery")
				case <-fixture.result:
					t.Fatal("reported before recovery")
				default:
				}
			}
			assertBlocked()
			raw, err := os.ReadFile(filepath.Join(fixture.stateDir, claimFileName))
			if err != nil {
				t.Fatal(err)
			}
			var marker claimMarker
			if err := json.Unmarshal(raw, &marker); err != nil || !marker.HostStagingCleanup || len(marker.TerminalReport) == 0 || len(marker.CleanupResult) != 0 {
				t.Fatalf("missing host recovery report: %v", err)
			}
			restarted, err := agentclient.NewPaired(fixture.stateDir, "test")
			if err != nil {
				t.Fatal(err)
			}
			defer restarted.Close()
			assertScratch := func(wantEmpty bool) {
				entries, err := os.ReadDir(stage)
				if err != nil || (len(entries) == 0) != wantEmpty {
					t.Errorf("staging before/after recovery: %v, %v", entries, err)
				}
			}
			assertScratch(false)
			if err := os.Rename(stage, stage+".retained"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(stage, 0700); err != nil {
				t.Fatal(err)
			}
			if err := runPaired(ctx, restarted); !errors.Is(err, executor.ErrContainerCleanup) {
				t.Fatalf("accepted replacement staging root: %v", err)
			}
			assertBlocked()
			if err := os.Remove(stage); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(stage+".retained", stage); err != nil {
				t.Fatal(err)
			}
			fixture.resultReceived = func(agentproto.ResultRequest) { assertScratch(true) }
			if err := resumeCleanupResult(ctx, restarted); err != nil {
				t.Fatal(err)
			}
			select {
			case result := <-fixture.result:
				if result.State != agentproto.ResultFailed || result.Error != interruptedExecutionDiagnostic {
					t.Fatalf("result=%s diagnostic=%q", result.State, result.Error)
				}
			default:
				t.Fatal("missing recovery result")
			}
			assertScratch(true)
		})
	}
}

func TestMixedClaimRetainsRuntimeRecovery(t *testing.T) {
	fixture := newAgentSubprocessFixture(t, "exit 0")
	client, dir := claimLifecycleClient(t, fixture)
	container := fixture.payload.Release.Steps[0]
	container.SortOrder = 2
	fixture.payload.Release.Steps = []stepPayload{
		{Name: "host", ScriptBody: "exit 0", SortOrder: 1},
		container,
	}
	if err := os.WriteFile(filepath.Join(dir, "cleanup-fail"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := runPaired(ctx, client); !errors.Is(err, executor.ErrContainerCleanup) || errors.Is(err, executor.ErrHostProcessCleanup) {
		t.Fatalf("lost container cleanup: %v", err)
	}
	select {
	case result := <-fixture.result:
		if result.State != agentproto.ResultCleanupUnconfirmed {
			t.Fatalf("result=%s", result.State)
		}
	default:
		t.Fatal("missing runtime cleanup acknowledgement")
	}
	if err := resumeCleanupResult(ctx, client); !errors.Is(err, executor.ErrContainerCleanup) {
		t.Fatalf("retired unconfirmed runtime cleanup: %v", err)
	}
}

func TestHostPurgesMovedScriptDirectory(t *testing.T) {
	fixture := newAgentSubprocessFixture(t, `set -eu
printf private > scratch
mv "$PWD" "$MOVED"`)
	client, _ := claimLifecycleClient(t, fixture)
	step := &fixture.payload.Release.Steps[0]
	step.ExecutionMode, step.ContainerImage = "", ""
	moved := filepath.Join(t.TempDir(), "moved")
	fixture.addVariable(variablePayload{Name: "MOVED", Value: moved})
	claim, err := client.Poll(t.Context())
	if err != nil || claim == nil {
		t.Fatalf("poll: %v", err)
	}
	if err := executeClaim(t.Context(), client, *claim); err != nil {
		t.Fatal(err)
	}
	if result := <-fixture.result; result.State != agentproto.ResultSucceeded {
		t.Fatalf("result = %v", result.State)
	}
	if entries, err := os.ReadDir(moved); err != nil || len(entries) != 0 {
		t.Fatalf("moved scripts retained: %v, %v", entries, err)
	}
}

func TestMixedClaimRecoversPrelaunchScriptIdentity(t *testing.T) {
	fixture := newAgentSubprocessFixture(t, "exit 0")
	client, dir := claimLifecycleClient(t, fixture)
	container := fixture.payload.Release.Steps[0]
	container.SortOrder = 2
	fixture.payload.Release.Steps = []stepPayload{
		{Name: "host", ScriptBody: `set -eu
cp "$MARKER" "$SAVED"
printf %s "$PWD" > "$ORIGINAL"
mv "$PWD" "$MOVED"`, SortOrder: 1},
		container,
	}
	marker := filepath.Join(fixture.stateDir, claimFileName)
	saved := filepath.Join(dir, "saved")
	original := filepath.Join(dir, "original")
	moved := filepath.Join(dir, "moved")
	for key, value := range map[string]string{"MARKER": marker, "SAVED": saved, "ORIGINAL": original, "MOVED": moved} {
		fixture.addVariable(variablePayload{Name: key, Value: value})
	}
	claim, err := client.Poll(t.Context())
	if err != nil || claim == nil {
		t.Fatalf("poll: %v", err)
	}
	if err := executeClaim(t.Context(), client, *claim); err != nil {
		t.Fatal(err)
	}
	if result := <-fixture.result; result.State != agentproto.ResultSucceeded {
		t.Fatalf("result = %v", result.State)
	}
	// Restore the exact marker a restart during the first step would see.
	if err := os.Rename(saved, marker); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(moved, "scratch"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := resumeCleanupResult(t.Context(), client); !errors.Is(err, executor.ErrContainerCleanup) {
		t.Fatalf("lost script identity: %v", err)
	}
	path, err := os.ReadFile(original)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(moved, string(path)); err != nil {
		t.Fatal(err)
	}
	if err := resumeCleanupResult(t.Context(), client); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(string(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovered scripts remain: %v", err)
	}
}
