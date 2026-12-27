//go:build linux

package executor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestStagedHostAttemptStopsBackgroundWriters(t *testing.T) {
	for _, exit := range []int{0, 7} {
		for _, launch := range []string{
			`sleep 30 >/dev/null 2>&1 & echo $! > "$DURPDEPLOY_STAGE_DIR/child"`,
			`setsid bash -c 'echo $$ > "$DURPDEPLOY_STAGE_DIR/child"; exec sleep 30' >/dev/null 2>&1 &`,
			`setsid bash -c 'sleep 30 & echo $! > "$DURPDEPLOY_STAGE_DIR/child"' >/dev/null 2>&1 &`,
		} {
			t.Run(strconv.Itoa(exit), func(t *testing.T) {
				directory := t.TempDir()
				pidPath := filepath.Join(directory, "child")
				job := NewJob(JobConfig{
					StageDirectory: directory,
					Timeout:        10 * time.Second,
					ScriptBody: fmt.Sprintf(
						"%s\nwhile test ! -s \"$DURPDEPLOY_STAGE_DIR/child\"; do sleep 0.01; done\nexit %d",
						launch, exit),
				})
				executeErr := newExecutorForTest(t).Execute(t.Context(), job, Callbacks{})
				data, err := os.ReadFile(pidPath)
				if err != nil {
					t.Fatal(err)
				}
				pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
				if err != nil || pid <= 1 {
					t.Fatalf("invalid child PID %q: %v", data, err)
				}
				if _, err := os.Stat(fmt.Sprintf("/proc/%d/stat", pid)); !errors.Is(err, os.ErrNotExist) {
					if process, findErr := os.FindProcess(pid); findErr == nil {
						_ = process.Kill()
					}
					t.Fatalf("child %d was not reaped at completion: %v", pid, err)
				}
				requireExitCode(t, executeErr, exit)
			})
		}
	}
}
