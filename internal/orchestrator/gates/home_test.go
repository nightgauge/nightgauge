package gates

import (
	"os"
	"testing"

	"github.com/nightgauge/nightgauge/internal/hometest"
)

// The gates' gh calls wait on the machine-wide quota file, so this binary gets
// a state root of its own (#4552).
func TestMain(m *testing.M) {
	cleanup := hometest.Isolate()
	code := m.Run()
	cleanup()
	os.Exit(code)
}
