package workspacemanifest

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

// #4268: a repeated RootOf call reuses the memoised origin owners and spawns
// no git, with the same result as the first call.

// resetOriginCache empties the process-wide origin cache before and after t.
func resetOriginCache(t *testing.T) {
	t.Helper()
	originOwners.Clear()
	t.Cleanup(originOwners.Clear)
}

func TestRootOf_TrustedSiblingClaimCachesOrigins(t *testing.T) {
	resetOriginCache(t)
	isolateMachineConfig(t, "")
	captureRefusals(t)
	base := realTemp(t)
	ws := writeManifestAt(t, withOrigin(t, mkdir(t, filepath.Join(base, "ws")), "https://github.com/acme/ws"), "../repo")
	repo := withOrigin(t, mkdir(t, filepath.Join(base, "repo")), "git@github.com:acme/repo.git")
	spawns := gittest.CountSpawns(t)
	if got := RootOf(repo); got != ws {
		t.Fatalf("first RootOf(%s) = %s, want %s", repo, got, ws)
	}
	if n := spawns.Count("config"); n != 2 {
		t.Fatalf("first call git config spawns = %d, want 2", n)
	}
	if got := RootOf(repo); got != ws {
		t.Fatalf("second RootOf(%s) = %s, want %s", repo, got, ws)
	}
	if n := spawns.Count("config"); n != 2 {
		t.Fatalf("git config spawns after second call = %d, want 2 (cached)", n)
	}
}

func TestRootOf_RefusedSiblingClaimCachesOrigins(t *testing.T) {
	resetOriginCache(t)
	isolateMachineConfig(t, "")
	buf := captureRefusals(t)
	base := realTemp(t)
	evil := writeManifestAt(t, withOrigin(t, mkdir(t, filepath.Join(base, "ws")), "https://github.com/evil/ws"), "../repo")
	repo := withOrigin(t, mkdir(t, filepath.Join(base, "repo")), "https://github.com/acme/repo")
	spawns := gittest.CountSpawns(t)
	if got := RootOf(repo); got != repo {
		t.Fatalf("first RootOf(%s) = %s, want %s", repo, got, repo)
	}
	const first = 2 // checkout and the mismatched claiming root
	if n := spawns.Count("config"); n != first {
		t.Fatalf("first call git config spawns = %d, want %d", n, first)
	}
	if got := RootOf(repo); got != repo {
		t.Fatalf("second RootOf(%s) = %s, want %s", repo, got, repo)
	}
	if n := spawns.Count("config"); n != first {
		t.Fatalf("git config spawns after second call = %d, want %d (cached)", n, first)
	}
	out := buf.String()
	if strings.Count(out, "\n") != 1 || !strings.Contains(out, evil) {
		t.Fatalf("refusal log = %q, want one line naming %s", out, evil)
	}
}

// A directory with no owner of its own is an answer too: the reason is cached
// with it, so the repeated refusal re-runs neither git command (#3525).
func TestRootOf_UnownedDirectoryCachesReason(t *testing.T) {
	resetOriginCache(t)
	isolateMachineConfig(t, "")
	buf := captureRefusals(t)
	base := realTemp(t)
	writeManifestAt(t, mkdir(t, filepath.Join(base, "ws")), "../repo")
	repo := withOrigin(t, mkdir(t, filepath.Join(base, "repo")), "https://github.com/acme/repo")
	spawns := gittest.CountSpawns(t)
	if got := RootOf(repo); got != repo {
		t.Fatalf("first RootOf(%s) = %s, want %s", repo, got, repo)
	}
	first := spawns.Count()
	if first == 0 {
		t.Fatal("first call spawned no git")
	}
	if got := RootOf(repo); got != repo {
		t.Fatalf("second RootOf(%s) = %s, want %s", repo, got, repo)
	}
	if n := spawns.Count(); n != first {
		t.Fatalf("git spawns after second call = %d, want %d (cached)", n, first)
	}
	if out := buf.String(); !strings.Contains(out, "is not a git repository") {
		t.Fatalf("refusal log = %q, want the reason", out)
	}
}

// Regression guard: a checkout with no claiming manifest never reaches the
// origin lookup, cached or not.
func TestRootOf_SingleRepositorySpawnsNoGit(t *testing.T) {
	isolateMachineConfig(t, "")
	base := realTemp(t)
	repo := withOrigin(t, mkdir(t, filepath.Join(base, "solo")), "https://github.com/acme/solo")
	spawns := gittest.CountSpawns(t)
	for i := range 2 {
		if got := RootOf(repo); got != repo {
			t.Fatalf("call %d: RootOf(%s) = %s, want %s", i+1, repo, got, repo)
		}
	}
	if n := spawns.Count(); n != 0 {
		t.Fatalf("git spawns = %d, want 0", n)
	}
}
