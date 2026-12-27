//go:build linux

package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DeveloperDurp/durpdeploy-agent/resourcepolicy"
)

func newExecutorForTest(t *testing.T) *Executor {
	t.Helper()
	executor := &Executor{boundaryValidated: true, executionPolicy: resourcepolicy.Defaults().Execution}
	if err := executor.EnableHostSupervisor(); err != nil {
		t.Fatal(err)
	}
	return executor
}

func TestExecutor_Succeeds_when_script_exits_zero(t *testing.T) {
	// Given
	var logs []string
	executor := newExecutorForTest(t)
	executor.deadlineGrace = func() { t.Error("deadline cleanup after success") }
	executor.killGroup = func(pgid int) { t.Errorf("killed process group %d after success", pgid) }
	job := NewJob(JobConfig{Name: "ok", ScriptBody: "echo complete"})

	// When
	err := executor.Execute(
		context.Background(),
		job,
		NewCallbacks(CallbacksConfig{
			WriteLog: func(line string) error {
				logs = append(logs, line)
				return nil
			},
		}),
	)

	// Then
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if len(logs) == 0 || logs[len(logs)-1] != "complete" {
		t.Fatalf("script output missing from logs: %v", logs)
	}
}

func TestExecutor_CommandDoesNotUseChroot(t *testing.T) {
	// Given
	executor := newExecutorForTest(t)
	tmpDir := t.TempDir()
	scriptPath := filepath.Join(tmpDir, "script.sh")

	// When
	executable, err := resolveInterpreter(InterpreterBash)
	if err != nil {
		t.Fatalf("resolve bash: %v", err)
	}
	cmd := executor.command(
		context.Background(),
		tmpDir,
		executable,
		scriptPath,
	)

	// Then
	if cmd.SysProcAttr != nil && cmd.SysProcAttr.Chroot != "" {
		t.Fatalf("command chroot = %q, want empty", cmd.SysProcAttr.Chroot)
	}
	if cmd.Dir != tmpDir {
		t.Fatalf("command directory = %q, want %q", cmd.Dir, tmpDir)
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Fatal("command lacks its own process group")
	}
	if cmd.SysProcAttr.Credential != nil {
		t.Fatalf(
			"command switches credentials: %+v",
			cmd.SysProcAttr.Credential,
		)
	}
	wantArgs := []string{executable, scriptPath}
	if !slices.Equal(cmd.Args, wantArgs) {
		t.Fatalf("command args = %q, want %q", cmd.Args, wantArgs)
	}
}

func TestExecutor_ReturnsFailure_when_script_exits_nonzero(t *testing.T) {
	// Given
	executor := newExecutorForTest(t)
	job := NewJob(JobConfig{Name: "fail", ScriptBody: "exit 7"})

	// When
	err := executor.Execute(
		context.Background(),
		job,
		NewCallbacks(CallbacksConfig{}),
	)

	// Then
	requireExitCode(t, err, 7)
}

func TestExecutor_Retries_when_prior_attempt_fails(t *testing.T) {
	// Given
	marker := filepath.Join(t.TempDir(), "already attempted")
	var logs []string
	executor := newExecutorForTest(t)
	job := NewJob(JobConfig{
		Name:        "retry",
		Environment: map[string]string{"MARKER": marker},
		ScriptBody:  `test -f "$MARKER" || { touch "$MARKER"; exit 1; }; echo complete`,
		MaxRetries:  1,
	})

	// When
	err := executor.Execute(
		context.Background(),
		job,
		NewCallbacks(CallbacksConfig{
			WriteLog: func(line string) error {
				logs = append(logs, line)
				return nil
			},
		}),
	)

	// Then
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if got := strings.Join(
		logs,
		"\n",
	); !strings.Contains(
		got,
		"retrying (attempt 2 of 2)",
	) {
		t.Fatalf("logs = %q, want retry message", got)
	}
}

func TestExecutor_ReturnsTimeout_when_step_exceeds_deadline(t *testing.T) {
	// Given
	executor := newExecutorForTest(t)
	job := NewJob(JobConfig{
		Name:       "timeout",
		ScriptBody: "sleep 1",
		Timeout:    20 * time.Millisecond,
	})

	// When
	err := executor.Execute(
		context.Background(),
		job,
		NewCallbacks(CallbacksConfig{}),
	)

	// Then
	if !errors.Is(err, ErrStepTimeout) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("execute error = %v, want step timeout and deadline", err)
	}
}

func TestExecutor_StopsRetries_when_cancelled(t *testing.T) {
	for _, cancelAfter := range []int{0, 1} {
		t.Run(fmt.Sprintf("after-%d-launches", cancelAfter), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if cancelAfter == 0 {
				cancel()
			}
			started := 0
			job := NewJob(JobConfig{Name: "cancel", ScriptBody: "exit 1", MaxRetries: 1})
			err := newExecutorForTest(t).Execute(ctx, job, NewCallbacks(CallbacksConfig{
				TrackProcessGroup: func(int) { started++ },
				Cancelled:         func() bool { return started >= cancelAfter },
				WriteLog: func(line string) error {
					if strings.Contains(line, "retrying") {
						t.Errorf("retry after cancellation: %s", line)
					}
					return nil
				},
			}))
			if !errors.Is(err, ErrCancelled) || started != cancelAfter {
				t.Fatalf("execute error = %v, starts = %d, want ErrCancelled after %d", err, started, cancelAfter)
			}
		})
	}
}

func TestExecutor_RedactsSecrets_when_writing_logs(t *testing.T) {
	// Given
	secret := "executor-secret"
	var logs []string
	executor := newExecutorForTest(t)
	job := NewJob(JobConfig{
		Name:       "redaction",
		ScriptBody: "printf '%s\\n' " + secret,
		Secrets:    []string{secret},
	})

	// When
	err := executor.Execute(
		context.Background(),
		job,
		NewCallbacks(CallbacksConfig{
			WriteLog: func(line string) error {
				logs = append(logs, line)
				return nil
			},
		}),
	)

	// Then
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if got := strings.Join(
		logs,
		"\n",
	); strings.Contains(got, secret) ||
		!strings.Contains(got, "[REDACTED]") {
		t.Fatalf("logs = %q, want redacted secret", got)
	}
}

func TestExecutor_ExecuteSteps_stops_after_first_failed_step(t *testing.T) {
	// Given
	marker := filepath.Join(t.TempDir(), "third step ran")
	var finished []string

	// When
	err := newExecutorForTest(t).ExecuteSteps(t.Context(), ExecutionConfig{
		DeploymentID: 1,
		Environment:  map[string]string{"MARKER": marker},
		Steps: []Step{
			{Name: "pass", ScriptBody: "true"},
			{Name: "fail", ScriptBody: "exit 1"},
			{Name: "must not run", ScriptBody: `touch "$MARKER"`},
		},
		StepFinished: func(step Step, stepErr error) {
			finished = append(finished, step.Name)
			if step.Name == "fail" {
				requireExitCode(t, stepErr, 1)
			} else if stepErr != nil {
				t.Errorf("step %q: %v", step.Name, stepErr)
			}
		},
	})

	// Then
	requireExitCode(t, err, 1)
	if !slices.Equal(finished, []string{"pass", "fail"}) {
		t.Fatalf("finished callbacks = %q, want pass then fail", finished)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("third step marker error = %v, want not exist", err)
	}
}
