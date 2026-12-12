package executor

import (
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

func TestContainerIdleReconcilesAfterPodmanVersionChange(t *testing.T) {
	runner, directory := containerFixture(t, agentproto.RuntimePodman)
	serveNativePodman(t, runner, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/containers/json":
			_, _ = fmt.Fprint(w, "[]")
		case "/volumes":
			_, _ = fmt.Fprint(w, `{"Volumes":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	runner.podmanVersion = "5.8.8"
	if err := os.WriteFile(filepath.Join(directory, "owned"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := runner.CheckIdle(t.Context()); err != nil {
		t.Fatal(err)
	}
	actions, err := os.ReadFile(filepath.Join(directory, "actions"))
	if err != nil || !strings.Contains(string(actions), "remove\n") {
		t.Fatalf("version change did not reconcile owned resources: %s (%v)", actions, err)
	}
	if err := os.WriteFile(filepath.Join(directory, "unavailable"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := runner.CheckIdle(t.Context()); !errors.Is(err, ErrContainerUnavailable) {
		t.Fatalf("runtime outage after successful inventory: %v", err)
	}
	if !runner.reconcile {
		t.Fatal("runtime outage did not require reconciliation")
	}
}

func TestClaimReadyRequiresCleanInventoryOnValidatedPodman(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		volumes string
		wantErr error
	}{
		{"occupied", `{"Volumes":[{}]}`, ErrContainerUnavailable},
		{"empty", `{"Volumes":[]}`, nil},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			runner, directory := containerFixture(t, agentproto.RuntimePodman)
			servePodmanClaimInventory(t, runner, scenario.volumes)
			if err := os.WriteFile(filepath.Join(directory, "unavailable"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := runner.CheckIdle(t.Context()); !errors.Is(err, scenario.wantErr) {
				t.Fatalf("claim readiness = %v, want %v", err, scenario.wantErr)
			}
		})
	}
}

func servePodmanClaimInventory(t *testing.T, runner *ContainerExecutor, volumes string) {
	t.Helper()
	containersFilter := inventoryFilter("io.durpdeploy.agent=" + runner.namespace).Get("filters")
	volumesFilter := inventoryFilter("io.durpdeploy.agentstage=" + runner.namespace).Get("filters")
	serveNativePodman(t, runner, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		switch r.URL.Path {
		case "/containers/json":
			if query.Get("all") != "1" || query.Get("filters") != containersFilter {
				t.Error("claim check did not inspect all owned containers")
			}
			_, _ = fmt.Fprint(w, "[]")
		case "/volumes":
			if query.Get("filters") != volumesFilter {
				t.Error("claim check did not inspect owned staging volumes")
			}
			_, _ = fmt.Fprint(w, volumes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func TestPodmanSocketInfoPreservesRuntimeAndPIDValidation(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		version  string
		host     string
		hostname string
		err      error
	}{
		{"ready", "5.8.9", `"cgroupControllers":["pids"]`, "runtime", nil},
		{"missing_pids", "5.8.9", `"cgroupControllers":["memory"]`, "runtime", ErrContainerUnavailable},
		{"changed_version", "3.0.0", `"cgroupControllers":["pids"]`, "", ErrContainerUnavailable},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			runner, directory := containerFixture(t, agentproto.RuntimePodman)
			socket := filepath.Join(t.TempDir(), "info.sock")
			listener, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/_ping" && r.Method == http.MethodHead {
					w.Header().Set("Libpod-API-Version", scenario.version)
					return
				}
				if r.URL.Path != "/v5.0.0/libpod/info" || r.Method != http.MethodGet {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_, _ = fmt.Fprintf(w,
					`{"version":{"APIVersion":"5.8.9"},"host":{"hostname":"runtime",%s}}`,
					scenario.host)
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
			runner.hostname = ""
			if err := os.WriteFile(filepath.Join(directory, "unavailable"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			err = runner.requirePIDLimit(t.Context())
			if !errors.Is(err, scenario.err) || runner.hostname != scenario.hostname {
				t.Fatalf("native runtime host %q, PID validation: %v", runner.hostname, err)
			}
		})
	}
}

func TestContainer_startup_accepts_runtime_info_without_capability_checks(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		runtime agentproto.ContainerRuntime
		info    string
	}{
		{
			name:    "Docker 20.10 default seccomp",
			runtime: agentproto.RuntimeDocker,
			info:    `{"Name":"hermes-agent","ServerVersion":"20.10.24+dfsg1","OSType":"linux","MemoryLimit":true,"CpuCfsQuota":true,"PidsLimit":true,"SecurityOptions":["name=apparmor","name=seccomp,profile=default","name=cgroupns"]}`,
		},
		{
			name:    "Docker missing capabilities",
			runtime: agentproto.RuntimeDocker,
			info:    `{"Name":"docker-host"}`,
		},
		{
			name:    "Docker unsupported capabilities",
			runtime: agentproto.RuntimeDocker,
			info:    `{"Name":"docker-host","OSType":"windows","MemoryLimit":false,"CpuCfsQuota":false,"PidsLimit":false,"SecurityOptions":["name=seccomp,profile=unconfined"]}`,
		},
		{
			name:    "Podman missing capabilities",
			runtime: agentproto.RuntimePodman,
			info:    `{"version":{"APIVersion":"5.7.0"},"host":{"hostname":"podman-host"}}`,
		},
		{
			name:    "Podman unsupported capabilities",
			runtime: agentproto.RuntimePodman,
			info:    `{"version":{"APIVersion":"5.7.0"},"host":{"hostname":"podman-host","os":"windows","cgroupControllers":[],"security":{"seccompEnabled":false,"seccompProfilePath":"unconfined"}}}`,
		},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			// Given
			runner, directory := containerFixture(t, scenario.runtime)
			if err := os.WriteFile(filepath.Join(directory, "runtime-info"), []byte(scenario.info), 0o600); err != nil {
				t.Fatal(err)
			}
			// When
			started, err := NewContainerExecutor(t.Context(), ContainerConfig{
				Runtime: scenario.runtime, SocketURL: runner.SocketURL(),
				AgentID: "startup-agent", PairingIdentity: "startup-server/certificate",
			})
			// Then
			if err != nil {
				t.Fatalf("runtime capabilities blocked startup: %v", err)
			}
			if err := started.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestContainer_preflight_rejects_unusable_runtime_info(t *testing.T) {
	for _, runtime := range []agentproto.ContainerRuntime{agentproto.RuntimeDocker, agentproto.RuntimePodman} {
		for _, info := range []string{`{`, `{"ServerErrors":["cannot connect to Docker daemon"]}`} {
			t.Run(string(runtime)+"/"+info, func(t *testing.T) {
				// Given
				runner, directory := containerFixture(t, runtime)
				if err := os.WriteFile(filepath.Join(directory, "runtime-info"), []byte(info), 0o600); err != nil {
					t.Fatal(err)
				}
				// When
				err := runner.Ready(t.Context())
				// Then
				if !errors.Is(err, ErrContainerUnavailable) {
					t.Fatalf("unusable runtime information: %v", err)
				}
			})
		}
	}
}

func TestContainer_preflight_requires_podman_5(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		info    string
		wantErr error
	}{
		{"podman 4.9.3", `{"version":{"APIVersion":"4.9.3"},"host":{"hostname":"podman-host"}}`, ErrContainerUnavailable},
		{"podman 3.4.4", `{"version":{"APIVersion":"3.4.4"},"host":{"hostname":"podman-host"}}`, ErrContainerUnavailable},
		{"missing version", `{"host":{"hostname":"podman-host"}}`, ErrContainerUnavailable},
		{"invalid version", `{"version":{"APIVersion":"next"},"host":{"hostname":"podman-host"}}`, ErrContainerUnavailable},
		{"podman 5.0.0", `{"version":{"APIVersion":"5.0.0"},"host":{"hostname":"podman-host"}}`, nil},
		{"podman 5.7.0", `{"version":{"APIVersion":"5.7.0"},"host":{"hostname":"podman-host"}}`, nil},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			runner, directory := containerFixture(t, agentproto.RuntimePodman)
			if err := os.WriteFile(filepath.Join(directory, "runtime-info"), []byte(scenario.info), 0o600); err != nil {
				t.Fatal(err)
			}
			err := runner.Ready(t.Context())
			if !errors.Is(err, scenario.wantErr) {
				t.Fatalf("Ready() = %v, want %v", err, scenario.wantErr)
			}
			if scenario.wantErr != nil && runner.hostname != "physical-podman" {
				t.Fatalf("rejected preflight overwrote hostname to %q", runner.hostname)
			}
		})
	}
}
