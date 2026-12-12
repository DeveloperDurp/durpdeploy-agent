package executor

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	agentproto "github.com/DeveloperDurp/durpdeploy-agent/protocol"
)

func (r *ContainerExecutor) runtimeSocketMatches() bool {
	info, err := os.Stat(r.socketPath)
	return err == nil && r.socketInfo != nil && os.SameFile(info, r.socketInfo)
}

func (r *ContainerExecutor) emptyInventory(ctx context.Context) bool {
	if r.runtimeClient == nil {
		return false
	}
	containersResult := make(chan bool, 1)
	go func() {
		var containers []json.RawMessage
		filter := inventoryFilter("io.durpdeploy.agent=" + r.namespace)
		filter.Set("all", "1")
		err := r.runtimeJSONRequest(ctx, "/containers/json", filter, &containers)
		containersResult <- err == nil && containers != nil && len(containers) == 0
	}()
	var volumes struct{ Volumes []json.RawMessage }
	filter := inventoryFilter("io.durpdeploy.agentstage=" + r.namespace)
	err := r.runtimeJSONRequest(ctx, "/volumes", filter, &volumes)
	return <-containersResult && err == nil && volumes.Volumes != nil && len(volumes.Volumes) == 0
}

func inventoryFilter(label string) url.Values {
	filter, _ := json.Marshal(map[string][]string{"label": {label}})
	return url.Values{"filters": {string(filter)}}
}

func (r *ContainerExecutor) runtimeInfo(ctx context.Context) ([]byte, error) {
	if r.runtime == agentproto.RuntimePodman && r.runtimeClient != nil &&
		r.podmanVersion != "" && r.runtimeSocketMatches() && r.podmanAPIMatches(ctx) {
		var raw json.RawMessage
		var native struct {
			Version struct{ APIVersion string }
			Host    struct{ Hostname string }
		}
		if r.runtimeJSON(ctx, "/v5.0.0/libpod/info", nil, &raw) &&
			json.Unmarshal(raw, &native) == nil &&
			native.Version.APIVersion == r.podmanVersion && native.Host.Hostname != "" &&
			r.runtimeSocketMatches() {
			return raw, nil
		}
	}
	return r.command(ctx, "info", "--format", "{{json .}}").Output()
}

func (r *ContainerExecutor) podmanAPIMatches(ctx context.Context) bool {
	probe, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	request, err := http.NewRequestWithContext(probe, http.MethodHead, "http://runtime/_ping", nil)
	if err != nil {
		return false
	}
	response, err := r.runtimeClient.Do(request)
	if err != nil {
		return false
	}
	defer func() { _ = response.Body.Close() }()
	// Socket activation can retain the inode while replacing the service.
	return response.StatusCode == http.StatusOK &&
		response.Header.Get("Libpod-API-Version") == r.podmanVersion
}

func (r *ContainerExecutor) runtimeJSON(
	ctx context.Context, path string, query url.Values, output any,
) bool {
	probe, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	return r.runtimeJSONRequest(probe, path, query, output) == nil
}

func (r *ContainerExecutor) runtimeJSONRequest(
	ctx context.Context, path string, query url.Values, output any,
) error {
	endpoint, err := url.Parse("http://runtime" + path)
	if err != nil {
		return err
	}
	endpoint.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return err
	}
	response, err := r.runtimeClient.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return ErrContainerUnavailable
	}
	const maxResponseBytes = 1 << 20
	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxResponseBytes {
		return ErrContainerUnavailable
	}
	return json.Unmarshal(data, output)
}

type inspectedImage struct {
	ID     string
	Config *struct{ Volumes map[string]json.RawMessage }
}

func (r *ContainerExecutor) podmanInspectImage(ctx context.Context, name string) (inspectedImage, bool) {
	var image inspectedImage
	if r.runtime != agentproto.RuntimePodman || r.runtimeClient == nil ||
		r.podmanVersion == "" || !r.runtimeSocketMatches() {
		return image, false
	}
	path := "/v5.0.0/libpod/images/" + url.PathEscape(name) + "/json"
	if !r.runtimeJSON(ctx, path, nil, &image) ||
		image.Config == nil || !r.runtimeSocketMatches() {
		return image, false
	}
	id := strings.TrimPrefix(image.ID, "sha256:")
	_, err := hex.DecodeString(id)
	return image, len(id) == 64 && err == nil
}

func newRuntimeClient(socketPath string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var dialer net.Dialer
				return dialer.DialContext(ctx, "unix", socketPath)
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
