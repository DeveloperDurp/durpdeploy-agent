package executor

import (
	"errors"
	"os"
	"os/exec"
	"testing"
)

func TestMain(m *testing.M) {
	if status, handled := HostSupervisorMain(); handled {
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
