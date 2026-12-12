package executor

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	agentproto "github.com/DeveloperDurp/durpdeploy-agent/protocol"
)

const minPodmanMajorVersion = 5

func podmanVersionSupported(version string) bool {
	major, _, _ := strings.Cut(version, ".")
	value, err := strconv.Atoi(major)
	return err == nil && value >= minPodmanMajorVersion
}

func (r *ContainerExecutor) validateRuntimeInfo(raw []byte) error {
	var info struct {
		Name          string
		ServerVersion string
		ServerErrors  []string
		Version       struct{ APIVersion string }
		Host          struct {
			Hostname string
		}
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		return fmt.Errorf(
			"decode runtime preflight: %w",
			ErrContainerUnavailable,
		)
	}
	if len(info.ServerErrors) > 0 {
		return fmt.Errorf(
			"check runtime socket access: %w",
			ErrContainerUnavailable,
		)
	}
	if r.runtime == agentproto.RuntimePodman {
		if !podmanVersionSupported(info.Version.APIVersion) {
			return fmt.Errorf(
				"require podman %d or newer (got %q): %w",
				minPodmanMajorVersion,
				info.Version.APIVersion,
				ErrContainerUnavailable,
			)
		}
		r.hostname = info.Host.Hostname
		r.podmanVersion = info.Version.APIVersion
	} else {
		r.hostname = info.Name
	}
	if r.runtimeClient == nil && (info.ServerVersion != "" || info.Version.APIVersion != "") {
		r.runtimeClient = newRuntimeClient(r.socketPath)
	}
	return nil
}
