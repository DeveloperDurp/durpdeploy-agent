package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	agentproto "github.com/DeveloperDurp/durpdeploy-agent/protocol"
)

// requirePIDLimit checks each attempt because some runtimes silently ignore
// --pids-limit without a usable controller. This does not gate startup or polling.
func (r *ContainerExecutor) requirePIDLimit(ctx context.Context) error {
	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, err := r.runtimeInfo(checkCtx)
	if err != nil {
		if checkCtx.Err() != nil {
			return fmt.Errorf("check runtime PID limit support: %w", checkCtx.Err())
		}
		return fmt.Errorf("check runtime PID limit support: %w", ErrContainerUnavailable)
	}
	if err := r.validateRuntimeInfo(raw); err != nil {
		return err
	}
	var info struct {
		PidsLimit bool
		Host      struct {
			CgroupControllers []string
		}
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		return fmt.Errorf("decode runtime PID limit support: %w", ErrContainerUnavailable)
	}
	var supported bool
	switch r.runtime {
	case agentproto.RuntimeDocker:
		supported = info.PidsLimit
	case agentproto.RuntimePodman:
		supported = slices.Contains(info.Host.CgroupControllers, "pids")
	}
	if !supported {
		return fmt.Errorf("container steps require PID limit support: %w", ErrContainerUnavailable)
	}
	return nil
}
