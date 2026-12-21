package state

import (
	"os"
	"testing"

	"github.com/nightgauge/nightgauge/internal/hometest"
)

// TestMain isolates HOME and the machine-state root for this test binary.
// liveIssueHolder probes the serve lease, which takes and releases a lock
// under <STATE>/serve; without this every LiveIssueHolder test left a lock
// named after its temp repository in the operator's real state (#4302).
func TestMain(m *testing.M) {
	cleanup := hometest.Isolate()
	code := m.Run()
	cleanup()
	os.Exit(code)
}
