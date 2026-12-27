package executor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentproto "github.com/DeveloperDurp/durpdeploy-agent/protocol"
)

func TestContainer_excess_output_stops_without_retry_and_confirms_cleanup(
	t *testing.T,
) {
	for _, runtime := range []agentproto.ContainerRuntime{agentproto.RuntimeDocker, agentproto.RuntimePodman} {
		t.Run(string(runtime), func(t *testing.T) {
			// Given
			runner, directory := containerFixture(t, runtime)
			writeFixtureMarker(t, directory, "excess-output")
			job := NewJob(
				JobConfig{
					ScriptBody:     "emit output",
					ExecutionMode:  agentproto.ExecutionContainer,
					ContainerImage: "test/image",
					Timeout:        10 * time.Second,
					MaxRetries:     2,
				},
			)
			// When
			err := NewExecutorWithContainers(
				runner,
			).Execute(t.Context(), job, Callbacks{})
			// Then
			if !errors.Is(err, ErrStepOutputLimit) {
				t.Fatalf("output limit: %v", err)
			}
			actions := readFixtureFile(t, directory, "actions")
			if strings.Count(actions, "run\n") != 1 ||
				!strings.Contains(actions, "remove\n") {
				t.Fatalf("retry or missing cleanup: %s", actions)
			}
			assertFixtureAbsent(t, directory, "owned")
		})
	}
}

func TestContainer_execution_selects_variables_and_redacts_logs(t *testing.T) {
	for _, runtime := range []agentproto.ContainerRuntime{agentproto.RuntimeDocker, agentproto.RuntimePodman} {
		t.Run(string(runtime), func(t *testing.T) {
			// Given
			runner, directory := containerFixture(t, runtime)
			writeFixtureMarker(t, directory, "missing")
			var logs []string
			job := NewJob(
				JobConfig{
					Name:           "test",
					ScriptBody:     "echo selected",
					ExecutionMode:  agentproto.ExecutionContainer,
					ContainerImage: "test/image",
					VariableNames:  []string{"REGION", "DEPLOY_SECRET"},
					Environment: map[string]string{
						"REGION":        "west",
						"DEPLOY_SECRET": "selected-private-value",
						"UNRELATED":     "other",
						"DOCKER_HOST":   "tcp://unsafe",
					},
					Secrets: []string{"selected-private-value"},
				},
			)
			// When
			err := NewExecutorWithContainers(
				runner,
			).Execute(t.Context(), job, NewCallbacks(CallbacksConfig{WriteLog: func(line string) error { logs = append(logs, line); return nil }}))
			// Then
			if err != nil {
				t.Fatal(err)
			}
			output := strings.Join(logs, "\n")
			if !strings.Contains(output, "west") ||
				!strings.Contains(output, "[REDACTED]") ||
				!strings.Contains(output, "unset") ||
				strings.Contains(output, "selected-private-value") {
				t.Fatalf("logs: %s", output)
			}
			args := readFixtureFile(t, directory, "argv")
			if strings.Contains(args, "selected-private-value") ||
				strings.Contains(args, "other") {
				t.Fatal("values exposed in arguments")
			}
			for _, required := range []string{"--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--user=65534:65534", "--pids-limit=128", "sha256:fixed"} {
				if !strings.Contains(args, required) {
					t.Fatalf("missing isolation option %s", required)
				}
			}
			profile := "builtin"
			if runtime == agentproto.RuntimePodman {
				profile = podmanSeccompProfile
			}
			if !strings.Contains(
				args,
				"--security-opt=seccomp="+profile,
			) {
				t.Fatal("seccomp policy inherits runtime default")
			}
			assertFixtureAbsent(t, directory, "owned")
			if _, err := os.Stat(
				filepath.Join(directory, "pulled"),
			); err != nil {
				t.Fatal("missing image not pulled")
			}
		})
	}
}

func TestContainer_cleanup_failure_blocks_retry_and_recovers(t *testing.T) {
	for _, runtime := range []agentproto.ContainerRuntime{agentproto.RuntimeDocker, agentproto.RuntimePodman} {
		t.Run(string(runtime), func(t *testing.T) {
			// Given
			runner, directory := containerFixture(t, runtime)
			failure := filepath.Join(directory, "cleanup-fail")
			writeFixtureMarker(t, failure)
			job := NewJob(
				JobConfig{
					ScriptBody:     "exit 0",
					ExecutionMode:  agentproto.ExecutionContainer,
					ContainerImage: "test/image",
					MaxRetries:     3,
				},
			)
			// When
			err := NewExecutorWithContainers(
				runner,
			).Execute(t.Context(), job, Callbacks{})
			// Then
			if !errors.Is(err, ErrContainerCleanup) {
				t.Fatalf("cleanup error: %v", err)
			}
			actions := readFixtureFile(t, directory, "actions")
			if strings.Count(actions, "run\n") != 1 {
				t.Fatal("retried unconfirmed cleanup")
			}
			if err := runner.Ready(
				t.Context(),
			); !errors.Is(
				err,
				ErrContainerCleanup,
			) {
				t.Fatalf("ready after failure: %v", err)
			}
			if err := os.Remove(failure); err != nil {
				t.Fatal(err)
			}
			if err := runner.Ready(t.Context()); err != nil {
				t.Fatalf("recovery: %v", err)
			}
		})
	}
}

func TestContainer_rejects_image_volumes_and_missing_interpreters(
	t *testing.T,
) {
	for _, runtime := range []agentproto.ContainerRuntime{agentproto.RuntimeDocker, agentproto.RuntimePodman} {
		for _, scenario := range []string{"volumes", "missing-interpreter"} {
			t.Run(string(runtime)+"/"+scenario, func(t *testing.T) {
				// Given
				runner, directory := containerFixture(t, runtime)
				writeFixtureMarker(t, directory, scenario)
				// When
				err := NewExecutorWithContainers(
					runner,
				).Execute(t.Context(), NewJob(JobConfig{ScriptBody: "exit 0", ExecutionMode: agentproto.ExecutionContainer, ContainerImage: "test/image", MaxRetries: 2}), Callbacks{})
				// Then
				if scenario == "volumes" &&
					!errors.Is(err, ErrInvalidStepExecution) {
					t.Fatalf("volume error: %v", err)
				}
				if scenario == "missing-interpreter" &&
					(err == nil || !strings.Contains(err.Error(), "missing in the image")) {
					t.Fatalf("interpreter error: %v", err)
				}
			})
		}
	}
}

func TestContainer_script_exit127_preserves_configured_retries(t *testing.T) {
	for _, runtime := range []agentproto.ContainerRuntime{agentproto.RuntimeDocker, agentproto.RuntimePodman} {
		t.Run(string(runtime), func(t *testing.T) {
			// Given
			runner, directory := containerFixture(t, runtime)
			writeFixtureMarker(t, directory, "retag")
			writeFixtureMarker(t, directory, "script-127")
			job := NewJob(
				JobConfig{
					ScriptBody:     "exit 127",
					ExecutionMode:  agentproto.ExecutionContainer,
					ContainerImage: "test/image",
					MaxRetries:     2,
				},
			)
			// When
			err := NewExecutorWithContainers(
				runner,
			).Execute(t.Context(), job, Callbacks{})
			// Then
			if err == nil || errors.Is(err, ErrInterpreterUnavailable) {
				t.Fatalf("script classified as missing interpreter: %v", err)
			}
			actions := readFixtureFile(t, directory, "actions")
			if strings.Count(actions, "run\n") != 3 ||
				strings.Count(
					actions,
					"remove\n",
				) != 3 || strings.Count(actions, "inspect\n") != 1 {
				t.Fatalf("retry/cleanup count: %s", actions)
			}
			args := readFixtureFile(t, directory, "argv")
			if !strings.Contains(args, "sha256:fixed") ||
				strings.Contains(args, "sha256:changed") {
				t.Fatal("retry followed a moved image tag")
			}
		})
	}
}

func TestContainer_timeout_removes_the_attempt(t *testing.T) {
	for _, runtime := range []agentproto.ContainerRuntime{agentproto.RuntimeDocker, agentproto.RuntimePodman} {
		t.Run(string(runtime), func(t *testing.T) {
			// Given
			runner, directory := containerFixture(t, runtime)
			writeFixtureMarker(t, directory, "wait")
			job := NewJob(
				JobConfig{
					ScriptBody:     "sleep 30",
					ExecutionMode:  agentproto.ExecutionContainer,
					ContainerImage: "test/image",
					Timeout:        time.Second,
				},
			)
			// When
			err := NewExecutorWithContainers(
				runner,
			).Execute(context.Background(), job, Callbacks{})
			// Then
			if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrStepTimeout) {
				t.Fatalf("timeout: %v", err)
			}
			actions := readFixtureFile(t, directory, "actions")
			if !strings.Contains(actions, "run\nremove\n") {
				t.Fatalf("expected launch and removal after timeout: %q", actions)
			}
			assertFixtureAbsent(t, directory, "owned")
		})
	}
}

func TestContainer_cancellation_confirms_removal(t *testing.T) {
	for _, runtime := range []agentproto.ContainerRuntime{agentproto.RuntimeDocker, agentproto.RuntimePodman} {
		t.Run(string(runtime), func(t *testing.T) {
			// Given
			runner, directory := containerFixture(t, runtime)
			writeFixtureMarker(t, directory, "wait")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			job := NewJob(
				JobConfig{
					ScriptBody:     "sleep 30",
					ExecutionMode:  agentproto.ExecutionContainer,
					ContainerImage: "test/image",
					MaxRetries:     2,
				},
			)
			// When
			err := NewExecutorWithContainers(
				runner,
			).Execute(ctx, job, NewCallbacks(CallbacksConfig{WriteLog: func(line string) error {
				if line == "ready" {
					cancel()
				}
				return nil
			}}))
			// Then
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled: %v", err)
			}
			assertFixtureAbsent(t, directory, "owned")
		})
	}
}

func TestContainer_preflight_fails_closed_and_recovers(t *testing.T) {
	for _, runtime := range []agentproto.ContainerRuntime{agentproto.RuntimeDocker, agentproto.RuntimePodman} {
		t.Run(string(runtime), func(t *testing.T) {
			// Given
			runner, directory := containerFixture(t, runtime)
			flag := filepath.Join(directory, "unavailable")
			writeFixtureMarker(t, flag)
			// When
			err := runner.Ready(t.Context())
			// Then
			if !errors.Is(err, ErrContainerUnavailable) {
				t.Fatalf("offline: %v", err)
			}
			if err := os.Remove(flag); err != nil {
				t.Fatal(err)
			}
			if err := runner.Ready(t.Context()); err != nil {
				t.Fatalf("recovered: %v", err)
			}
		})
	}
}

func TestContainer_reconciliation_uses_the_agent_identity_namespace(
	t *testing.T,
) {
	// Given
	runner, directory := containerFixture(t, agentproto.RuntimePodman)
	for _, name := range []string{"owned", "unrelated"} {
		writeFixtureMarker(t, directory, name)
	}
	// When
	err := runner.Ready(t.Context())
	// Then
	if err != nil {
		t.Fatal(err)
	}
	assertFixtureAbsent(t, directory, "owned")
	if _, err := os.Stat(filepath.Join(directory, "unrelated")); err != nil {
		t.Fatalf("unrelated container removed: %v", err)
	}
	if runner.namespace != fixtureNamespace {
		t.Fatalf("unexpected namespace for fixture identity: %s", runner.namespace)
	}
}

func TestContainer_same_agent_id_distinct_pairings_have_distinct_namespaces(
	t *testing.T,
) {
	// Given
	runner, _ := containerFixture(t, agentproto.RuntimePodman)
	config := ContainerConfig{
		Runtime:         runner.runtime,
		SocketURL:       runner.socketURL,
		AgentID:         "fixture-agent",
		PairingIdentity: "other-server/other-certificate",
	}
	// When
	other, err := NewContainerExecutor(t.Context(), config)
	// Then
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := other.Close(); err != nil {
			t.Error(err)
		}
	})
	if runner.namespace == other.namespace {
		t.Fatal("different pairings share ownership labels")
	}
}
