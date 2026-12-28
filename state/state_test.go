package agentstate

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/DeveloperDurp/durpdeploy-agent/transport"
)

func TestStore_SaveLoadPersistsOnlyPairingState(t *testing.T) {
	// Given
	directory := filepath.Join(t.TempDir(), "agent")
	store := NewStore(directory)
	pin := agenttls.FingerprintOf([]byte("server-certificate"))
	want, err := New(
		"https://agent.example.test:9443",
		[]agenttls.Fingerprint{pin},
		"agent-1",
	)
	if err != nil {
		t.Fatalf("new state: %v", err)
	}
	want.AgentVersion = "v1.2.3"

	// When
	if err := store.Save(want); err != nil {
		t.Fatalf("save state: %v", err)
	}
	got, err := store.Load()
	if err != nil {
		t.Fatalf("load state: %v", err)
	}

	// Then
	if got.ServerURL != want.ServerURL || got.AgentID != want.AgentID ||
		got.AgentVersion != want.AgentVersion || len(got.ServerPins) != 1 ||
		got.ServerPins[0] != pin {
		t.Fatalf("loaded state = %#v, want %#v", got, want)
	}
	assertMode(t, directory, 0o700)
	assertMode(t, filepath.Join(directory, FileName), 0o600)
	contents, err := os.ReadFile(filepath.Join(directory, FileName))
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(contents, &fields); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fields, map[string]any{
		"server_url": want.ServerURL, "server_pins": []any{pin.String()},
		"agent_id": want.AgentID, "agent_version": want.AgentVersion,
	}) {
		t.Fatal("unexpected fields or values in saved pairing state")
	}
}

func TestStore_SaveLoadPersistsStagedServerPins(t *testing.T) {
	// Given
	store := NewStore(t.TempDir())
	current := agenttls.FingerprintOf([]byte("current-server-certificate"))
	pending := agenttls.FingerprintOf([]byte("pending-server-certificate"))
	state, err := New(
		"https://agent.example.test",
		[]agenttls.Fingerprint{current, pending},
		"agent-1",
	)
	if err != nil {
		t.Fatalf("new state: %v", err)
	}

	// When
	if err := store.Save(state); err != nil {
		t.Fatalf("save state: %v", err)
	}
	got, err := store.Load()

	// Then
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if len(got.ServerPins) != 2 || got.ServerPins[0] != current ||
		got.ServerPins[1] != pending {
		t.Fatalf("loaded staged pins = %v", got.ServerPins)
	}
}

func TestStore_LoadReadsLegacyStateWithoutAgentVersion(t *testing.T) {
	// Given
	directory := t.TempDir()
	store := NewStore(directory)
	pin := agenttls.FingerprintOf([]byte("server-certificate"))
	const legacy = `{"server_url":"https://agent.example.test:9443","agent_id":"agent-1",
		"server_pins":["bae890af22e538a433be549c3584304e03feda39cce51b652074b0aa5c76371a"]}`
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatalf("secure state directory: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(directory, FileName),
		[]byte(legacy),
		0o600,
	); err != nil {
		t.Fatalf("write legacy state: %v", err)
	}

	// When
	got, err := store.Load()

	// Then
	if err != nil {
		t.Fatalf("load legacy state: %v", err)
	}
	if got.ServerURL != "https://agent.example.test:9443" || got.AgentID != "agent-1" ||
		got.AgentVersion != "" || len(got.ServerPins) != 1 || got.ServerPins[0] != pin {
		t.Fatalf("loaded legacy state = %#v", got)
	}
}

func TestStore_LoadRequiresRePairWhenStateIsMissing(t *testing.T) {
	// Given
	store := NewStore(t.TempDir())

	// When
	_, err := store.Load()

	// Then
	if !errors.Is(err, ErrRePairRequired) {
		t.Fatalf("load error = %v, want re-pair requirement", err)
	}
}

func TestStore_LoadRequiresRePairWhenDirectoryIsAccessible(t *testing.T) {
	// Given
	directory := t.TempDir()
	store := NewStore(directory)
	state, err := New(
		"https://agent.example.test",
		[]agenttls.Fingerprint{agenttls.FingerprintOf([]byte("certificate"))},
		"agent-1",
	)
	if err != nil {
		t.Fatalf("new state: %v", err)
	}
	if err := store.Save(state); err != nil {
		t.Fatalf("save state: %v", err)
	}
	path := filepath.Join(directory, FileName)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(); !errors.Is(err, ErrRePairRequired) {
		t.Fatalf("public state accepted: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(directory, 0o755); err != nil {
		t.Fatalf("relax state directory: %v", err)
	}

	// When
	_, err = store.Load()

	// Then
	if !errors.Is(err, ErrRePairRequired) {
		t.Fatalf("load error = %v, want re-pair requirement", err)
	}
}

func TestStore_LoadIgnoresInterruptedTemporaryWrite(t *testing.T) {
	// Given
	directory := t.TempDir()
	store := NewStore(directory)
	state, err := New(
		"https://agent.example.test",
		[]agenttls.Fingerprint{agenttls.FingerprintOf([]byte("certificate"))},
		"agent-1",
	)
	if err != nil {
		t.Fatalf("new state: %v", err)
	}
	if err := store.Save(state); err != nil {
		t.Fatalf("save state: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(directory, "."+FileName+".interrupted"),
		[]byte("{"),
		0o600,
	); err != nil {
		t.Fatalf("write interrupted temporary state: %v", err)
	}

	// When
	got, err := store.Load()

	// Then
	if err != nil {
		t.Fatalf("load after interrupted write: %v", err)
	}
	if got.AgentID != state.AgentID {
		t.Fatalf("agent ID = %q, want %q", got.AgentID, state.AgentID)
	}
}

func TestNew_RejectsUnpairedOrUnsafeState(t *testing.T) {
	// Given
	pin := agenttls.FingerprintOf([]byte("certificate"))
	cases := []struct {
		name      string
		serverURL string
		pins      []agenttls.Fingerprint
		agentID   string
	}{
		{"missing URL", "", []agenttls.Fingerprint{pin}, "agent-1"},
		{
			"HTTP URL",
			"http://agent.example.test",
			[]agenttls.Fingerprint{pin},
			"agent-1",
		},
		{"missing pins", "https://agent.example.test", nil, "agent-1"},
		{
			"missing agent ID",
			"https://agent.example.test",
			[]agenttls.Fingerprint{pin},
			"",
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			// When
			_, err := New(test.serverURL, test.pins, test.agentID)

			// Then
			if err == nil {
				t.Fatal("unsafe state was accepted")
			}
		})
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("mode %s = %04o, want %04o", path, got, want)
	}
}

func TestStore_ReconcilesVisibleStateAfterDirectorySyncFailure(t *testing.T) {
	store := NewStore(t.TempDir())
	want := State{
		ServerURL: "https://agent.example.test", AgentID: "agent-1",
		ServerPins: []agenttls.Fingerprint{agenttls.FingerprintOf([]byte("server"))},
	}
	failed := errors.New("directory sync failed")
	failSync := func(string) error { return failed }
	if err := store.save(want, failSync); !errors.Is(err, failed) {
		t.Fatalf("save after rename = %v", err)
	}
	assertMode(t, filepath.Join(store.directory, FileName), 0o600)
	got, err := store.load(failSync)
	if !errors.Is(err, failed) || errors.Is(err, ErrRePairRequired) || got.AgentID != "" {
		t.Fatalf("unconfirmed publication allowed polling or re-pairing: %v", err)
	}
	got, err = NewStore(store.directory).Load()
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("recovery did not confirm original state: %v", err)
	}
}

func TestNew_CopiesDistinctServerPins(t *testing.T) {
	pins := []agenttls.Fingerprint{{1}, {2}}
	state, err := New("https://agent.example.test", pins, "agent-1")
	if err != nil {
		t.Fatal(err)
	}
	pins[1] = pins[0]
	if state.ServerPins[1] != (agenttls.Fingerprint{2}) {
		t.Fatal("changing the input pins changed the saved trust")
	}
	if _, err := New(state.ServerURL, pins, state.AgentID); err == nil {
		t.Fatal("duplicate server pins accepted")
	}
}
