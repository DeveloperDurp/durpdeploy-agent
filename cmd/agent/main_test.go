package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/DeveloperDurp/durpdeploy-agent/executor"
)

func TestMain(m *testing.M) {
	if status, handled := executor.HostSupervisorMain(); handled {
		// Write exit coverage beside the temporary test binary. The job
		// can make its working directory unwritable.
		if err := os.Setenv("GOCOVERDIR", filepath.Dir(os.Args[0])); err != nil {
			panic(err)
		}
		os.Exit(status)
	}
	os.Exit(m.Run())
}
