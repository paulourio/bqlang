package bqconfig

import (
	"os"
	"testing"
)

// TestMain keeps tests independent of the developer's own bqlang user file.
func TestMain(m *testing.M) {
	_ = os.Setenv(UserConfigEnv, "")

	os.Exit(m.Run())
}
