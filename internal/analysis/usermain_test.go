package analysis

import (
	"os"
	"testing"

	"github.com/paulourio/bqlang/bqconfig"
)

// TestMain keeps tests independent of the developer's own bqlang user file.
func TestMain(m *testing.M) {
	_ = os.Setenv(bqconfig.UserConfigEnv, "")

	os.Exit(m.Run())
}
