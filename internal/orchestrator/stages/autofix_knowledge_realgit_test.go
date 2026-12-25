package stages

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

const (
	autoFixPRD     = knowledgeDir + "44-old-title/PRD.md"
	autoFixTracked = knowledgeDir + "44-old-title/tracked.md"
	autoFixIndex   = ".nightgauge/knowledge/index.md"
)

// autoFixCommitBlock lifts the staging and commit shell out of the shipped
// include, so the test cannot pass against a copy that has drifted.
func autoFixCommitBlock(t *testing.T) string {
	t.Helper()
	src := filepath.Join("..", "..", "..", "skills", "_shared", "AUTO_FIX_LOOP.md")
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	const (
		step  = "#### Step 4: Commit and Push Fix"
		start = `: "${ISSUE_NUMBER:?`
		end   = `git commit -m "$PROPOSED_MSG"`
	)
	_, body, ok := strings.Cut(string(raw), step)
	if !ok {
		t.Fatalf("%q not found in %s", step, src)
	}
	i := strings.Index(body, start)
	j := strings.Index(body, end)
	if i < 0 || j < i {
		t.Fatalf("no commit block between %q and %q in %s", start, end, src)
	}
	return body[i : j+len(end)]
}

// autoFixShells resolves the shells before knowledgePath narrows PATH.
func autoFixShells(t *testing.T) map[string]string {
	t.Helper()
	shells := map[string]string{}
	for _, name := range []string{"bash", "zsh"} {
		if p, err := exec.LookPath(name); err == nil {
			shells[name] = p
		} else {
			t.Logf("%s not installed, not covered on this host", name)
		}
	}
	if len(shells) == 0 {
		t.Skip("needs bash or zsh")
	}
	return shells
}

// runAutoFixCommit runs the shipped block from dir. The loop is there because
// the block leaves its guards with break.
func runAutoFixCommit(t *testing.T, shell, dir string) string {
	t.Helper()
	script := "ISSUE_NUMBER=44\nAUTO_FIX_ATTEMPT=1\nwhile :; do\n" + autoFixCommitBlock(t) +
		"\nbreak\ndone\necho \"exit-reason=${AUTO_FIX_EXIT_REASON:-none}\"\n"
	cmd := exec.Command(shell, "-c", script)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("auto-fix block: %v\n%s", err, out)
	}
	return string(out)
}

// A knowledge file pr-create refused after its secret scan must not reach the
// PR through a later auto-fix commit (#4419).
func TestAutoFixCommit_LeavesRefusedKnowledgeOut(t *testing.T) {
	for name, shell := range autoFixShells(t) {
		t.Run(name, func(t *testing.T) {
			knowledgePath(t, gitleaksGrep)
			repo := knowledgeRepo(t, optedInRules)
			put(t, repo, autoFixPRD, "LEAKME\n")
			put(t, repo, autoFixTracked, "LEAKME\n")
			put(t, repo, autoFixIndex, "LEAKME\n")

			_, logs := runKnowledge(t, repo, newPR())
			if got := aheadOfMain(t, repo); got != "1" {
				t.Fatalf("pr-create committed flagged knowledge: %s ahead\n%s", got, logs)
			}

			gittest.Run(t, repo, "add", autoFixPRD)
			put(t, repo, "work.txt", "fixed\n")
			// Tracked, and next to the knowledge directory: still part of the fix.
			put(t, repo, ".nightgauge/.gitignore", optedInRules+"# fix\n")
			// Pathspec magic: only --literal-pathspecs stages this name.
			put(t, repo, "sub/new [1].txt", "fix\n")
			put(t, repo, ":(top)odd.txt", "fix\n")
			put(t, repo, "staged.txt", "fix\n")
			gittest.Run(t, repo, "add", "staged.txt")
			if err := os.Remove(filepath.Join(repo, "README.md")); err != nil {
				t.Fatal(err)
			}

			// From a subdirectory: the block must not depend on the cwd.
			out := runAutoFixCommit(t, shell, filepath.Join(repo, "sub"))

			got := strings.TrimSpace(gittest.Run(t, repo, "show", "--name-status", "--no-renames", "--pretty=format:%s", "HEAD"))
			want := "fix(#44): auto-fix CI failure (attempt 1)\n" +
				"M\t.nightgauge/.gitignore\nA\t:(top)odd.txt\nD\tREADME.md\nA\tstaged.txt\nA\tsub/new [1].txt\nM\twork.txt"
			if got != want {
				t.Errorf("fix commit:\n%s\nwant:\n%s\noutput:\n%s", got, want, out)
			}
			// "M path" is unstaged, "M  path" staged; gittest trims the leading space.
			rest := status(t, repo)
			for _, line := range []string{"?? " + autoFixPRD, "M " + autoFixTracked, "?? " + autoFixIndex} {
				if !strings.Contains(rest, line) {
					t.Errorf("status lost %q:\n%s", line, rest)
				}
			}
		})
	}
}

func TestAutoFixCommit_OnlyKnowledgeChangedIsAnEmptyFix(t *testing.T) {
	for name, shell := range autoFixShells(t) {
		t.Run(name, func(t *testing.T) {
			knowledgePath(t, gitleaksGrep)
			repo := knowledgeRepo(t, optedInRules)
			put(t, repo, autoFixPRD, "LEAKME\n")
			put(t, repo, autoFixTracked, "LEAKME\n")

			out := runAutoFixCommit(t, shell, repo)
			if got := aheadOfMain(t, repo); got != "1" {
				t.Errorf("commits ahead = %s, want 1\n%s", got, out)
			}
			if !strings.Contains(out, "exit-reason=empty-fix") {
				t.Errorf("the empty-fix guard did not fire:\n%s", out)
			}
		})
	}
}

// Where the knowledge base is ignored, staging must still succeed.
func TestAutoFixCommit_DefaultRepository(t *testing.T) {
	for name, shell := range autoFixShells(t) {
		t.Run(name, func(t *testing.T) {
			knowledgePath(t, gitleaksGrep)
			repo := knowledgeRepo(t, defaultRules)
			put(t, repo, autoFixPRD, "LEAKME\n")
			put(t, repo, "work.txt", "fixed\n")
			put(t, repo, "dist/out.js", "built\n")
			put(t, repo, ".git/info/exclude", "dist/\n")

			// exit-reason=none also proves no staging command failed.
			out := runAutoFixCommit(t, shell, repo)
			if !strings.Contains(out, "exit-reason=none") {
				t.Errorf("the block stopped early:\n%s", out)
			}
			if got, want := headFiles(t, repo), []string{"work.txt"}; !reflect.DeepEqual(got, want) {
				t.Errorf("commit holds %v, want %v\n%s", got, want, out)
			}
			if got := aheadOfMain(t, repo); got != "2" {
				t.Errorf("commits ahead = %s, want 2\n%s", got, out)
			}
		})
	}
}

// A fix to a file tracked under an ignored directory, such as a committed
// dist/, is staged; an ignored untracked file next to it is not.
func TestAutoFixCommit_TrackedFileUnderIgnoredDirectory(t *testing.T) {
	for name, shell := range autoFixShells(t) {
		t.Run(name, func(t *testing.T) {
			knowledgePath(t, gitleaksGrep)
			repo := knowledgeRepo(t, defaultRules)
			put(t, repo, ".gitignore", "dist/\n")
			put(t, repo, "dist/out.js", "v1\n")
			put(t, repo, "dist/old.js", "v1\n")
			gittest.Run(t, repo, "add", "-f", ".gitignore", "dist/out.js", "dist/old.js")
			gittest.Run(t, repo, "commit", "-q", "-m", "dist")

			put(t, repo, autoFixPRD, "LEAKME\n")
			put(t, repo, "dist/out.js", "v2\n")
			put(t, repo, "dist/untracked.js", "built\n")
			if err := os.Remove(filepath.Join(repo, "dist/old.js")); err != nil {
				t.Fatal(err)
			}

			out := runAutoFixCommit(t, shell, repo)
			got := strings.TrimSpace(gittest.Run(t, repo, "show", "--name-status", "--no-renames", "--pretty=format:%s", "HEAD"))
			want := "fix(#44): auto-fix CI failure (attempt 1)\nD\tdist/old.js\nM\tdist/out.js"
			if got != want {
				t.Errorf("fix commit:\n%s\nwant:\n%s\noutput:\n%s", got, want, out)
			}
		})
	}
}

// failGit puts a git on PATH that fails one subcommand and passes the rest
// through. The returned func puts the real one back.
func failGit(t *testing.T, sub string) (restore func()) {
	t.Helper()
	const failing = `#!/bin/sh
for a in "$@"; do [ "$a" = %s ] && exit 128; done
exec '%s' "$@"
`
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	put(t, bin, "git", fmt.Sprintf(failing, sub, git))
	if err := os.Chmod(filepath.Join(bin, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	return func() { t.Setenv("PATH", filepath.Dir(git)) }
}

// A staging error must stop the loop: committing anyway could publish a
// knowledge file that is still in the index.
func TestAutoFixCommit_StagingFailureCommitsNothing(t *testing.T) {
	for name, shell := range autoFixShells(t) {
		for _, sub := range []string{"reset", "ls-files", "add"} {
			t.Run(name+"/"+sub, func(t *testing.T) {
				knowledgePath(t, gitleaksGrep)
				repo := knowledgeRepo(t, optedInRules)
				put(t, repo, autoFixPRD, "LEAKME\n")
				gittest.Run(t, repo, "add", autoFixPRD)
				put(t, repo, "work.txt", "fixed\n")

				restore := failGit(t, sub)
				out := runAutoFixCommit(t, shell, repo)
				restore()

				if !strings.Contains(out, "exit-reason=staging-failed") {
					t.Errorf("staging failure not reported:\n%s", out)
				}
				if got := aheadOfMain(t, repo); got != "1" {
					t.Errorf("commits ahead = %s, want 1\n%s", got, out)
				}
			})
		}
	}
}
