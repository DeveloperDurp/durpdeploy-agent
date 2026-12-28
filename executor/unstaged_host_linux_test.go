//go:build linux

package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestUnstagedHostReapsBeforeReturnOrRetry(t *testing.T) {
	for _, scenario := range []string{"success", "failure", "cancel", "retry"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			// The interpreter changes directory and the worker requires an absolute path.
			t.Chdir(dir)
			t.Setenv("TMPDIR", ".")
			job := JobConfig{
				Environment: map[string]string{"PROBE": dir},
				ScriptBody:  strings.ReplaceAll(detachedHostWriter, "DURPDEPLOY_STAGE_DIR", "PROBE"),
			}
			switch scenario {
			case "failure":
				job.ScriptBody += "\nexit 7"
			case "cancel":
				job.ScriptBody += "\nsleep 30"
			case "retry":
				job.MaxRetries = 1
				job.ScriptBody = `if test -s "$PROBE/child"; then
	test ! -e "/proc/$(cat "$PROBE/child")/stat" && exit 0
	exit 8
fi
` + job.ScriptBody + "\nexit 7"
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			executor := newExecutorForTest(t)
			done := make(chan error, 1)
			go func() { done <- executor.Execute(ctx, NewJob(job), Callbacks{}) }()
			pid := waitHostWriter(t, dir)
			if scenario == "cancel" {
				cancel()
			}
			select {
			case err := <-done:
				switch scenario {
				case "failure":
					var exit *exec.ExitError
					if !errors.As(err, &exit) || exit.ExitCode() != 7 || errors.Is(err, ErrHostProcessCleanup) {
						t.Fatalf("want clean exit 7, got %v", err)
					}
				case "cancel":
					if err == nil || errors.Is(err, ErrHostProcessCleanup) {
						t.Fatalf("cancelled attempt: %v", err)
					}
				default:
					if err != nil {
						t.Fatal(err)
					}
				}
			case <-time.After(12 * time.Second):
				t.Fatal("host attempt stuck")
			}
			if _, err := os.Stat(fmt.Sprintf("/proc/%d/stat", pid)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("retained child %d: %v", pid, err)
			}
		})
	}
}
