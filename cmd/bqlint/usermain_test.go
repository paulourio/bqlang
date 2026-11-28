package main

import (
	"os"
	"testing"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/lintcli"
	"github.com/paulourio/bqlang/internal/workerpool"
)

// TestMain keeps tests independent of the developer's own bqlang user file.
func TestMain(m *testing.M) {
	// Runs that start lint workers re-execute this test binary.
	if workerpool.Role() == lintcli.WorkerRole {
		os.Exit(lintcli.ServeWorker(lintcli.ProfileStandalone, "dev", os.Stdin, os.Stdout, os.Stderr))
	}

	_ = os.Setenv(bqconfig.UserConfigEnv, "")

	os.Exit(m.Run())
}
