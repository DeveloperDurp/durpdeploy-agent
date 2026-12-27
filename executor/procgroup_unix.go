//go:build unix

package executor

import (
	"math"
	"os/exec"
	"syscall"
)

// setPgid gives the command its own process group for cancellation.
func setPgid(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// KillProcessGroup terminates a process tree previously reported by Executor.
func KillProcessGroup(pgid int) {
	if !validProcessGroupID(pgid) {
		return
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
}

func validProcessGroupID(pgid int) bool {
	// Reject special kill targets 0 and -1, including values that would
	// truncate to them when passed to the kernel as a signed pid_t.
	return pgid > 1 && pgid <= math.MaxInt32
}
