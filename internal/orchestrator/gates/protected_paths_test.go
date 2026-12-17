package gates

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

const boundaryManifest = ".github/publication-boundary.yaml"

// initBoundaryRepo builds a repo whose `main` baseline tracks the allowlist,
// then checks out a feature branch the way a pipeline worktree does.
func initBoundaryRepo(t *testing.T) string {
	t.Helper()
	ws := t.TempDir()
	gittest.Run(t, ws, "init", "-b", "main")
	writeRepoFile(t, ws, boundaryManifest, "allow: []\n")
	writeRepoFile(t, ws, "README.md", "base\n")
	gittest.Run(t, ws, "add", ".")
	gittest.Run(t, ws, "commit", "-m", "base")
	gittest.Run(t, ws, "checkout", "-b", "feat/1-x")
	return ws
}

func writeRepoFile(t *testing.T, ws, rel, content string) {
	t.Helper()
	full := filepath.Join(ws, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCheckProtectedPaths(t *testing.T) {
	cases := []struct {
		name  string
		act   func(t *testing.T, ws string)
		wantX bool // want the check to fail
	}{
		{"unrelated change passes", func(t *testing.T, ws string) {
			writeRepoFile(t, ws, "README.md", "changed\n")
			gittest.Run(t, ws, "commit", "-am", "docs")
		}, false},
		{"uncommitted edit fails", func(t *testing.T, ws string) {
			writeRepoFile(t, ws, boundaryManifest, "allow: [\"**\"]\n")
		}, true},
		{"committed edit fails", func(t *testing.T, ws string) {
			writeRepoFile(t, ws, boundaryManifest, "allow: [\"**\"]\n")
			gittest.Run(t, ws, "commit", "-am", "widen")
		}, true},
		{"staged deletion fails", func(t *testing.T, ws string) {
			gittest.Run(t, ws, "rm", "-q", boundaryManifest)
		}, true},
		{"edit hidden by assume-unchanged fails", func(t *testing.T, ws string) {
			gittest.Run(t, ws, "update-index", "--assume-unchanged", boundaryManifest)
			writeRepoFile(t, ws, boundaryManifest, "allow: [\"**\"]\n")
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := initBoundaryRepo(t)
			tc.act(t, ws)
			res := CheckProtectedPaths(ws)
			if res.Passed == tc.wantX {
				t.Fatalf("Passed=%v, want %v (reason %q)", res.Passed, !tc.wantX, res.Reason)
			}
			if tc.wantX {
				if res.Kind != KindFail || len(res.Evidence) != 1 || res.Evidence[0] != boundaryManifest {
					t.Fatalf("got kind %q evidence %v", res.Kind, res.Evidence)
				}
				if !strings.Contains(res.Reason, "#1970") {
					t.Fatalf("reason does not cite the control: %q", res.Reason)
				}
			}
		})
	}
}

func TestCheckProtectedPaths_NotARepoPasses(t *testing.T) {
	if res := CheckProtectedPaths(t.TempDir()); !res.Passed {
		t.Fatalf("non-repo workspace failed: %q", res.Reason)
	}
}

// #4192: the status/ls-files pair is memoized. A clean check must not hide a
// later unstaged edit, a later staged edit, or a later commit of the file.
func TestCheckProtectedPaths_ObservesChangesAfterACleanCheck(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, ws string)
	}{
		{"unstaged edit", func(t *testing.T, ws string) {
			writeRepoFile(t, ws, boundaryManifest, "allow: [x]\n")
		}},
		{"same-size unstaged edit", func(t *testing.T, ws string) {
			writeRepoFile(t, ws, boundaryManifest, "allow: {}\n")
		}},
		{"staged edit", func(t *testing.T, ws string) {
			writeRepoFile(t, ws, boundaryManifest, "allow: [y]\n")
			gittest.Run(t, ws, "add", boundaryManifest)
		}},
		{"assume-unchanged edit", func(t *testing.T, ws string) {
			gittest.Run(t, ws, "update-index", "--assume-unchanged", boundaryManifest)
		}},
		{"skip-worktree", func(t *testing.T, ws string) {
			gittest.Run(t, ws, "update-index", "--skip-worktree", boundaryManifest)
		}},
		{"committed edit", func(t *testing.T, ws string) {
			writeRepoFile(t, ws, boundaryManifest, "allow: [z]\n")
			gittest.Run(t, ws, "commit", "-qam", "widen")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := initBoundaryRepo(t)
			if res := CheckProtectedPaths(ws); !res.Passed {
				t.Fatalf("clean workspace failed: %s", res.Reason)
			}
			tc.mutate(t, ws)
			if res := CheckProtectedPaths(ws); res.Passed {
				t.Fatalf("%s after a clean check was not detected", tc.name)
			}
		})
	}
}

// #4192: an untracked protected file appearing, or an ignore rule that hid it
// being lifted, after a clean check is still detected.
func TestCheckProtectedPaths_ObservesUntrackedAfterACleanCheck(t *testing.T) {
	ws := t.TempDir()
	gittest.Run(t, ws, "init", "-q", "-b", "main")
	writeRepoFile(t, ws, "README.md", "base\n")
	writeRepoFile(t, ws, ".github/.gitignore", "publication-boundary.yaml\n")
	gittest.Run(t, ws, "add", ".")
	gittest.Run(t, ws, "commit", "-q", "-m", "base")
	if res := CheckProtectedPaths(ws); !res.Passed {
		t.Fatalf("clean workspace failed: %s", res.Reason)
	}
	writeRepoFile(t, ws, boundaryManifest, "allow: []\n")
	if res := CheckProtectedPaths(ws); !res.Passed {
		t.Fatalf("ignored untracked file failed: %s", res.Reason)
	}
	writeRepoFile(t, ws, ".github/.gitignore", "\n")
	if res := CheckProtectedPaths(ws); res.Passed {
		t.Fatal("un-ignored untracked protected file was not detected")
	}
}
