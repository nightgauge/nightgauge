package execution

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/nightgauge/nightgauge/internal/execution/adapters"
	forgetypes "github.com/nightgauge/nightgauge/internal/forge/types"
	"github.com/nightgauge/nightgauge/internal/gittest"
	"github.com/nightgauge/nightgauge/internal/hometest"
	"github.com/nightgauge/nightgauge/internal/models"
)

// canaryStubProviderCleanup removes stubProviderCanaryBinary's os.MkdirTemp
// directory (#1639 round 4 low: it was never removed, so every canary-tagged
// test run leaked one nightgauge-canary-stub-provider-* dir under $TMPDIR).
// It is only ever set, under the `canary` build tag, by
// opencode_canary_test.go's own package-level initializer — package
// execution has exactly one TestMain (this one, untagged, so it always
// compiles), so build-tag-specific cleanup registers into this hook instead
// of adding a second TestMain, which would not compile alongside this one.
var canaryStubProviderCleanup func()

// integrationNightgaugeBinaryCleanup removes the real nightgauge binary
// useRealNightgaugeBinary builds once per test process (#1810). Declared
// untagged, and set only from the opencode_integration/canary-tagged file
// that builds it, for the same reason canaryStubProviderCleanup is: package
// execution has exactly one TestMain.
var integrationNightgaugeBinaryCleanup func()

// TestMain makes the forge an OpenCode stage reads its MCP servers from
// refuse every read for the whole test binary: the manager's OpenCode
// dispatches record a repository, and none of them may reach GitHub. A test
// that reads servers swaps in a forge of its own (adapters.
// SwapOpenCodeMcpForgeForTest). Discovery of a local model's limits finds
// nothing for the same reason: no test may ask whatever model server this
// machine runs. And it decodes the pinned OpenCode models catalog once for
// the whole binary: every OpenCode stage writes it, and each write otherwise
// bzip2-decodes 9 MB, about a second under -race (#4023, as #3926 did for
// adapters).
func TestMain(m *testing.M) {
	// A child this binary spawns as a fake CLI runs that and exits (#2323).
	runSigtermTrapHelperIfAsked()
	runSigtermStopRecorderIfAsked()
	restoreCatalog, err := adapters.MemoizeOpenCodeModelsCatalogForTest()
	if err != nil {
		fmt.Fprintln(os.Stderr, "execution TestMain:", err)
		os.Exit(1)
	}
	// Stages commit through the adapter's own `git commit`, a plain child that
	// inherits os.Environ(): without this, a developer's global
	// commit.gpgsign=true fails those commits (#2283).
	gittest.IsolateProcess()
	// Pipeline worktrees default to STATE/worktrees/<repo-key> (#2038), so
	// STATE points at a per-process directory. HOME moves with it (#2311): a
	// CLI a test spawns with a temp STATE and the real HOME once migrated the
	// developer's ~/.nightgauge into that temp STATE, and cleanup deleted it.
	cleanupHome := hometest.Isolate()
	// The binary an opencode stage gets a copy of, and executes once before
	// the copy's identity is recorded (#3688): a stub, never this test binary,
	// whose `version` would run the whole suite again.
	restoreHost := stubHostExecutableForTests()
	restore := adapters.SwapOpenCodeMcpForgeForTest(openCodeMapForge{err: errors.New("the execution test binary reads no forge")})
	restoreDiscovery := adapters.SwapOpenCodeLocalDiscoveryForTest(func(adapters.OpenCodeEndpoint, string) (models.LocalDescriptor, error) {
		return models.LocalDescriptor{}, errors.New("the execution test binary asks no model server")
	})
	code := m.Run()
	if canaryStubProviderCleanup != nil {
		canaryStubProviderCleanup()
	}
	if integrationNightgaugeBinaryCleanup != nil {
		integrationNightgaugeBinaryCleanup()
	}
	restoreDiscovery()
	restore()
	restoreHost()
	cleanupHome()
	restoreCatalog()
	os.Exit(code)
}

// openCodeMapForge serves files as the head of main on a forge, or fails with
// err.
type openCodeMapForge struct {
	files map[string]string
	err   error
}

func (f openCodeMapForge) DefaultBranchFiles(_ context.Context, _, _ string, paths []string) (*forgetypes.DefaultBranchFiles, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := &forgetypes.DefaultBranchFiles{Branch: "main", Commit: "0123456789abcdef0123456789abcdef01234567", Files: map[string]forgetypes.RepoFile{}}
	for _, p := range paths {
		if content, ok := f.files[p]; ok {
			out.Files[p] = forgetypes.RepoFile{Regular: true, Content: []byte(content)}
		}
	}
	return out, nil
}
