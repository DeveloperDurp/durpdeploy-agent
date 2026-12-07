package executor

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	agentproto "github.com/DeveloperDurp/durpdeploy-agent/protocol"
)

func (r *ContainerExecutor) workloadExited(ctx context.Context, id, name string) bool {
	if !validPodmanID(id) || !r.nativePodman() {
		return false
	}
	var info struct {
		ID    string
		State struct {
			Status        string
			Pid, ExitCode *int
		}
		Config     struct{ Labels map[string]string }
		HostConfig struct {
			PidMode       string
			RestartPolicy struct{ Name string }
		}
		ExecIDs []string
	}
	return r.runtimeJSON(ctx, "/v5.0.0/libpod/containers/"+id+"/json", nil, &info) &&
		info.ID == id && info.Config.Labels["io.durpdeploy.agent"] == r.namespace &&
		info.Config.Labels["io.durpdeploy.attempt"] == name && info.State.Status == "exited" &&
		info.State.Pid != nil && *info.State.Pid == 0 && info.State.ExitCode != nil && *info.State.ExitCode == 0 &&
		info.HostConfig.PidMode == "private" && info.HostConfig.RestartPolicy.Name == "no" &&
		len(info.ExecIDs) == 0 && r.runtimeSocketMatches()
}

func validPodmanID(id string) bool {
	if len(id) != 64 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func (r *ContainerExecutor) nativePodman() bool {
	version, _, _ := strings.Cut(r.podmanVersion, ".")
	major, err := strconv.Atoi(version)
	return r.runtime == agentproto.RuntimePodman && r.runtimeClient != nil &&
		err == nil && major >= 5 && r.runtimeSocketMatches()
}

// Podman's remote CLI synchronizes all containers before resolving a removal
// target. The client that created this attempt already recorded its immutable ID.
func (r *ContainerExecutor) removePodmanID(ctx context.Context, id string) error {
	if !r.runtimeSocketMatches() {
		return ErrContainerCleanup
	}
	if r.nativePodman() && r.podmanAPIMatches(ctx) && r.podmanRemovalReceipt(ctx, id) && r.runtimeSocketMatches() {
		return nil
	}
	if !r.runtimeSocketMatches() {
		return ErrContainerCleanup
	}
	err := r.remove(ctx, id)
	if !r.runtimeSocketMatches() {
		return errors.Join(err, ErrContainerCleanup)
	}
	return err
}

func (r *ContainerExecutor) podmanRemovalReceipt(ctx context.Context, id string) bool {
	path := "http://runtime/v5.0.0/libpod/containers/" + id + "?force=true&volumes=true&timeout=0"
	request, err := http.NewRequestWithContext(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return false
	}
	response, err := r.runtimeClient.Do(request)
	if err != nil {
		return false
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return false
	}
	const maxReceipt = 4096
	data, err := io.ReadAll(io.LimitReader(response.Body, maxReceipt+1))
	var receipt []struct {
		ID  string
		Err json.RawMessage
	}
	return err == nil && len(data) <= maxReceipt && json.Unmarshal(data, &receipt) == nil &&
		len(receipt) == 1 && receipt[0].ID == id &&
		(len(receipt[0].Err) == 0 || string(receipt[0].Err) == "null")
}
