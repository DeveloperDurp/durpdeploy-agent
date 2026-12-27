//go:build linux

package executor

import (
	"strings"
	"testing"

	"github.com/DeveloperDurp/durpdeploy-agent/resourcepolicy"
)

func TestExecutor_Fails_when_boundary_was_not_validated(t *testing.T) {
	// Given
	executor := &Executor{executionPolicy: resourcepolicy.Defaults().Execution}
	job := NewJob(JobConfig{Name: "unvalidated", ScriptBody: "exit 0"})

	// When
	err := executor.Execute(t.Context(), job, NewCallbacks(CallbacksConfig{}))

	// Then
	if err == nil || !strings.Contains(err.Error(), "boundary not validated") {
		t.Fatalf("want missing boundary validation, got %v", err)
	}
}
