package executor

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestMain(m *testing.M) {
	if status, handled := HostSupervisorMain(); handled {
		// Write exit coverage beside the temporary test binary. The job
		// can make its working directory unwritable.
		if err := os.Setenv("GOCOVERDIR", filepath.Dir(os.Args[0])); err != nil {
			panic(err)
		}
		os.Exit(status)
	}
	os.Exit(m.Run())
}

func requireExitCode(t *testing.T, err error, want int) {
	t.Helper()
	if want == 0 && err == nil {
		return
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != want ||
		errors.Is(err, ErrHostProcessCleanup) || errors.Is(err, ErrContainerCleanup) {
		t.Fatalf("execution error = %v, want exit %d with confirmed cleanup", err, want)
	}
}
