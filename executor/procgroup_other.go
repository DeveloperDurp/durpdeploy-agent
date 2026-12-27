//go:build !unix

package executor

import "os/exec"

// setPgid is a no-op on platforms without Unix process groups.
func setPgid(cmd *exec.Cmd) {}

// KillProcessGroup is a no-op on platforms without Unix process groups.
func KillProcessGroup(pgid int) {}
