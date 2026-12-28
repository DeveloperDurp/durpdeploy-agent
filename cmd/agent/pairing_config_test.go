package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestPairingIgnoresManualTrustInputs(t *testing.T) {
	t.Setenv("DURPDEPLOY_AGENT_CONFIG_FILE", "")
	t.Setenv("DURPDEPLOY_AGENT_STATE_DIR", t.TempDir())
	t.Setenv("DURPDEPLOY_AGENT_CONTAINER_ENABLED", "false")
	manual := map[string]string{
		"DURPDEPLOY_AGENT_SERVER_URL":         "https://server.example.test",
		"DURPDEPLOY_AGENT_SERVER_FINGERPRINT": strings.Repeat("a", 64),
		"DURPDEPLOY_AGENT_ID":                 "manual-agent",
		"DURPDEPLOY_AGENT_NAME":               "manual-name",
	}
	for key := range manual {
		t.Setenv(key, "")
	}
	want, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range manual {
		t.Setenv(key, value)
	}
	got, err := loadConfig()
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("manual trust inputs affected startup configuration: %v", err)
	}
}
