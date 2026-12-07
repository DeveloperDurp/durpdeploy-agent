package executor

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	agentproto "github.com/DeveloperDurp/durpdeploy-agent/protocol"
)

const cliImageID = "sha256:fixed"

type imageInspectCase struct {
	name   string
	body   string
	status int
	wantID string
	err    error
}

func TestNativePodmanImageInspect(t *testing.T) {
	id := strings.Repeat("a", 64)
	digest := "sha256:" + id
	clean := fmt.Sprintf(`{"Id":%q,"Config":{"Volumes":null}}`, digest)
	for _, tc := range []imageInspectCase{
		{name: "digest", body: clean, wantID: digest},
		{
			name:   "bare ID",
			body:   fmt.Sprintf(`{"Id":%q,"Config":{}}`, id),
			wantID: id,
		},
		{
			name: "writable volume",
			body: fmt.Sprintf(
				`{"Id":%q,"Config":{"Volumes":{"/data":{}}}}`, digest,
			),
			err: ErrInvalidStepExecution,
		},
		{
			name:   "nonhex ID",
			body:   fmt.Sprintf(`{"Id":%q,"Config":{}}`, "g"+id[1:]),
			wantID: cliImageID,
		},
		{
			name:   "abbreviated ID",
			body:   `{"Id":"aaaaaaaaaaaa","Config":{}}`,
			wantID: cliImageID,
		},
		{
			name:   "missing config",
			body:   fmt.Sprintf(`{"Id":%q}`, digest),
			wantID: cliImageID,
		},
		{
			name:   "not found",
			body:   clean,
			status: http.StatusNotFound,
			wantID: cliImageID,
		},
		{
			name:   "redirect",
			body:   clean,
			status: http.StatusTemporaryRedirect,
			wantID: cliImageID,
		},
		{name: "malformed", body: clean[:len(clean)-1], wantID: cliImageID},
		{
			name:   "oversized",
			body:   clean + strings.Repeat(" ", 1<<20),
			wantID: cliImageID,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkImageInspection(t, tc)
		})
	}
}

func checkImageInspection(t *testing.T, tc imageInspectCase) {
	t.Helper()
	const image = "docker.io/library/alpine:3.21"
	runner, directory := containerFixture(t, agentproto.RuntimePodman)
	var inspected atomic.Bool
	serveNativePodman(t, runner, imageInspectResponse(t, tc, &inspected))
	got, err := runner.prepareImage(t.Context(), image)
	if got != tc.wantID || !errors.Is(err, tc.err) {
		t.Fatalf("prepareImage returned %q, %v; want %q, %v", got, err, tc.wantID, tc.err)
	}
	if !inspected.Load() {
		t.Fatal("image preparation skipped native inspection")
	}
	actions, err := os.ReadFile(filepath.Join(directory, "actions"))
	if tc.wantID == cliImageID {
		if err != nil || string(actions) != "inspect\n" {
			t.Fatalf("fallback actions = %q, error = %v", actions, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected CLI actions %q, error = %v", actions, err)
	}
}

func imageInspectResponse(t *testing.T, tc imageInspectCase, inspected *atomic.Bool) http.HandlerFunc {
	t.Helper()
	const inspectPath = "/v5.0.0/libpod/images/docker.io%2Flibrary%2Falpine:3.21/json"
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.EscapedPath() != inspectPath {
			t.Errorf("unexpected image inspect %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		inspected.Store(true)
		if tc.status == http.StatusTemporaryRedirect {
			w.Header().Set("Location", "/other-image")
		}
		if tc.status != 0 {
			w.WriteHeader(tc.status)
		}
		_, _ = io.WriteString(w, tc.body)
	}
}

func TestNativePodmanInventoryReconciles(t *testing.T) {
	for _, tc := range []struct {
		name       string
		containers string
		volumes    string
	}{
		{"null containers", `null`, `{"Volumes":[]}`},
		{"missing volumes", `[]`, `{}`},
		{"malformed volumes", `[]`, `{"Volumes":[`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner, directory := containerFixture(t, agentproto.RuntimePodman)
			var listedContainers, listedVolumes atomic.Bool
			serveNativePodman(t, runner, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/containers/json":
					listedContainers.Store(true)
					_, _ = io.WriteString(w, tc.containers)
				case "/volumes":
					listedVolumes.Store(true)
					_, _ = io.WriteString(w, tc.volumes)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})
			owned := filepath.Join(directory, "owned")
			if err := os.WriteFile(owned, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := runner.CheckIdle(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !listedContainers.Load() || !listedVolumes.Load() {
				t.Fatal("readiness skipped native inventory before reconciliation")
			}
			if _, err := os.Stat(owned); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("owned container remained after reconciliation: %v", err)
			}
		})
	}
}
