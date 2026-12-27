package executor

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	agentproto "github.com/DeveloperDurp/durpdeploy-agent/protocol"
)

func TestWorkloadExitAllowsOnlyAnOwnedStoppedPrivateNamespace(t *testing.T) {
	id := strings.Repeat("a", 64)
	for _, variant := range []string{"exited", "live PID", "wrong owner", "wrong ID", "restart enabled", "host PID", "failed", "unknown PID"} {
		t.Run(variant, func(t *testing.T) {
			runner, _ := containerFixture(t, agentproto.RuntimePodman)
			state := map[string]any{"Status": "exited", "Pid": 0, "ExitCode": 0}
			restart := map[string]string{"Name": "no"}
			host := map[string]any{"PidMode": "private", "RestartPolicy": restart}
			labels := map[string]string{"io.durpdeploy.agent": runner.namespace, "io.durpdeploy.attempt": "work"}
			info := map[string]any{"ID": id, "Config": map[string]any{"Labels": labels}, "State": state, "HostConfig": host}
			switch variant {
			case "live PID":
				state["Pid"] = 52
			case "wrong owner":
				labels["io.durpdeploy.agent"] = "other"
			case "wrong ID":
				info["ID"] = strings.Repeat("b", 64)
			case "restart enabled":
				restart["Name"] = "always"
			case "host PID":
				host["PidMode"] = "host"
			case "failed":
				state["ExitCode"] = 7
			case "unknown PID":
				delete(state, "Pid")
			}
			serveNativePodman(t, runner, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v5.0.0/libpod/containers/"+id+"/json" {
					t.Errorf("unexpected inspect %s %s", r.Method, r.URL)
				}
				_ = json.NewEncoder(w).Encode(info)
			})
			if got := runner.workloadExited(t.Context(), id, "work"); got != (variant == "exited") {
				t.Fatalf("workload exited=%v", got)
			}
		})
	}
}

func TestRemovePodmanRequiresExactReceiptOrConfirmedAbsence(t *testing.T) {
	id := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, body string
		wantErr    error
	}{
		{"removed", fmt.Sprintf(`[{"Id":%q}]`, id), nil},
		{"wrong ID", fmt.Sprintf(`[{"Id":%q}]`, strings.Repeat("b", 64)), ErrContainerCleanup},
		{"not removed", `[]`, ErrContainerCleanup},
		{"reported error", fmt.Sprintf(`[{"Id":%q,"Err":"busy"}]`, id), ErrContainerCleanup},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner, directory := containerFixture(t, agentproto.RuntimePodman)
			for _, flag := range []string{"owned", "cleanup-fail"} {
				writeFixtureMarker(t, directory, flag)
			}
			serveNativePodman(t, runner, podmanRemovalResponse(t, id, tc.body))
			file := filepath.Join(runner.clientHome, "attempt.cid")
			if err := os.WriteFile(file, []byte(id), 0600); err != nil {
				t.Fatal(err)
			}
			err := runner.removeAttempt(t.Context(), "durpdeploy-agent-attempt", file)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("remove attempt = %v, want %v", err, tc.wantErr)
			}
			assertFixtureAbsent(t, file)
		})
	}
}

func podmanRemovalResponse(t *testing.T, id, receipt string) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/v5.0.0/libpod/containers/"+id ||
			r.URL.Query().Get("force") != "true" || r.URL.Query().Get("volumes") != "true" ||
			r.URL.Query().Get("timeout") != "0" {
			t.Errorf("unexpected removal %s %s", r.Method, r.URL)
		}
		_, _ = fmt.Fprint(w, receipt)
	}
}

func serveNativePodman(t *testing.T, runner *ContainerExecutor, handle http.HandlerFunc) {
	t.Helper()
	serveNativePodmanVersion(t, runner, "5.8.9", handle)
}

func serveNativePodmanVersion(t *testing.T, runner *ContainerExecutor, reported string, handle http.HandlerFunc) {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "p")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && r.URL.Path == "/_ping" {
			w.Header().Set("Libpod-API-Version", reported)
			return
		}
		handle(w, r)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	runner.socketPath = socket
	runner.socketInfo, err = os.Stat(socket)
	if err != nil {
		t.Fatal(err)
	}
	runner.runtimeClient = newRuntimeClient(socket)
	runner.podmanVersion = "5.8.9"
}
