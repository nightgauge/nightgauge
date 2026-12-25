package stages

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

const reviewRoundEnd = `pr-stage review-round end "$ISSUE_NUMBER"`

var wholeTreeStaging = regexp.MustCompile(`git add (-A|--all|-u|\.)|git commit (-a|--all)`)

// reviewFixStep returns Step 5.4 of the shipped pr-merge skill.
func reviewFixStep(t *testing.T) string {
	t.Helper()
	src := filepath.Join("..", "..", "..", "skills", "nightgauge-pr-merge", "SKILL.md")
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	_, step, ok := strings.Cut(string(raw), "#### Step 5.4")
	if !ok {
		t.Fatalf("Step 5.4 not found in %s", src)
	}
	step, _, ok = strings.Cut(step, "### Phase 5.5")
	if !ok {
		t.Fatalf("Phase 5.5 not found after Step 5.4 in %s", src)
	}
	return step
}

// reviewFixBlock returns the fenced block that commits the fix and ends the round.
func reviewFixBlock(t *testing.T) string {
	t.Helper()
	for _, part := range strings.Split(reviewFixStep(t), "```bash\n")[1:] {
		block, _, ok := strings.Cut(part, "```")
		if ok && strings.Contains(block, reviewRoundEnd) {
			return block
		}
	}
	t.Fatal("Step 5.4 has no block that ends the review round")
	return ""
}

// runReviewFix runs the whole shipped block from dir. A stub binary logs its
// arguments, and its push exits with pushExit.
func runReviewFix(t *testing.T, shell, dir string, pushExit int) (out, calls string, err error) {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(bin, "calls")
	stub := filepath.Join(bin, "nightgauge")
	put(t, bin, "nightgauge", fmt.Sprintf(
		"#!/bin/sh\necho \"$*\" >> '%s'\n[ \"$1\" = git ] && exit %d\nexit 0\n", log, pushExit))
	if err := os.Chmod(stub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NIGHTGAUGE_ISSUE_NUMBER", "44")
	t.Setenv("NIGHTGAUGE_BIN", stub)
	cmd := exec.Command(shell, "-c", reviewFixBlock(t))
	cmd.Dir = dir
	raw, err := cmd.CombinedOutput()
	logged, readErr := os.ReadFile(log)
	if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatal(readErr)
	}
	return string(raw), string(logged), err
}

// assertReviewFixStopped checks that the block reported outcome and exited
// non-zero without pushing or ending the round.
func assertReviewFixStopped(t *testing.T, out, calls string, err error, outcome string) {
	t.Helper()
	if err == nil {
		t.Errorf("the block exited 0:\n%s", out)
	}
	if !strings.Contains(out, outcome) {
		t.Errorf("%s not reported:\n%s", outcome, out)
	}
	if calls != "" {
		t.Errorf("the block pushed or ended the round: %q", calls)
	}
}

// A knowledge file pr-create refused after its secret scan must not reach the
// PR through a review-fix commit (#4430).
func TestReviewFixCommit_LeavesRefusedKnowledgeOut(t *testing.T) {
	for name, shell := range autoFixShells(t) {
		t.Run(name, func(t *testing.T) {
			knowledgePath(t, gitleaksGrep)
			repo := knowledgeRepo(t, optedInRules)
			put(t, repo, autoFixPRD, "LEAKME\n")
			put(t, repo, autoFixTracked, "LEAKME\n")
			put(t, repo, autoFixIndex, "LEAKME\n")
			gittest.Run(t, repo, "add", autoFixPRD)
			put(t, repo, "work.txt", "fixed\n")
			put(t, repo, "sub/new.txt", "fix\n")

			// From a subdirectory: the block must not depend on the cwd.
			out, calls, err := runReviewFix(t, shell, filepath.Join(repo, "sub"), 0)
			if err != nil {
				t.Fatalf("review-fix block: %v\n%s", err, out)
			}
			got := strings.TrimSpace(gittest.Run(t, repo, "show", "--name-status", "--no-renames", "--pretty=format:%s", "HEAD"))
			want := "fix(#44): address review feedback\nA\tsub/new.txt\nM\twork.txt"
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
			if want := "git push-branch\npr-stage review-round end 44\n"; calls != want {
				t.Errorf("binary calls:\n%s\nwant:\n%s", calls, want)
			}
		})
	}
}

func TestReviewFixCommit_OnlyKnowledgeChangedIsAnEmptyFix(t *testing.T) {
	for name, shell := range autoFixShells(t) {
		t.Run(name, func(t *testing.T) {
			knowledgePath(t, gitleaksGrep)
			repo := knowledgeRepo(t, optedInRules)
			put(t, repo, autoFixPRD, "LEAKME\n")
			put(t, repo, autoFixTracked, "LEAKME\n")
			before := aheadOfMain(t, repo)

			out, calls, err := runReviewFix(t, shell, repo, 0)
			assertReviewFixStopped(t, out, calls, err, "empty-fix")
			if got := aheadOfMain(t, repo); got != before {
				t.Errorf("commits ahead = %s, want %s\n%s", got, before, out)
			}
		})
	}
}

// A staging error must stop the round: committing anyway could publish a
// knowledge file that is still in the index.
func TestReviewFixCommit_StagingFailureCommitsNothing(t *testing.T) {
	for name, shell := range autoFixShells(t) {
		for _, sub := range []string{"reset", "ls-files", "add"} {
			t.Run(name+"/"+sub, func(t *testing.T) {
				knowledgePath(t, gitleaksGrep)
				repo := knowledgeRepo(t, optedInRules)
				put(t, repo, autoFixPRD, "LEAKME\n")
				gittest.Run(t, repo, "add", autoFixPRD)
				put(t, repo, "work.txt", "fixed\n")
				before := aheadOfMain(t, repo)

				restore := failGit(t, sub)
				out, calls, err := runReviewFix(t, shell, repo, 0)
				restore()

				assertReviewFixStopped(t, out, calls, err, "staging-failed")
				if got := aheadOfMain(t, repo); got != before {
					t.Errorf("commits ahead = %s, want %s\n%s", got, before, out)
				}
			})
		}
	}
}

// Ending a round marks its findings as answered, so a fix that never reached
// the PR must leave the round open.
func TestReviewFixCommit_FailedCommitLeavesTheRoundOpen(t *testing.T) {
	for name, shell := range autoFixShells(t) {
		t.Run(name, func(t *testing.T) {
			knowledgePath(t, gitleaksGrep)
			repo := knowledgeRepo(t, optedInRules)
			put(t, repo, "work.txt", "fixed\n")

			restore := failGit(t, "commit")
			out, calls, err := runReviewFix(t, shell, repo, 0)
			restore()
			assertReviewFixStopped(t, out, calls, err, "")
			if got := gittest.Run(t, repo, "diff", "--cached", "--name-only"); strings.TrimSpace(got) != "work.txt" {
				t.Errorf("staged = %q: the block stopped before the commit\n%s", got, out)
			}
		})
	}
}

func TestReviewFixCommit_FailedPushLeavesTheRoundOpen(t *testing.T) {
	for name, shell := range autoFixShells(t) {
		t.Run(name, func(t *testing.T) {
			knowledgePath(t, gitleaksGrep)
			repo := knowledgeRepo(t, optedInRules)
			put(t, repo, "work.txt", "fixed\n")

			out, calls, err := runReviewFix(t, shell, repo, 1)
			if err == nil {
				t.Errorf("a failed push exited 0:\n%s", out)
			}
			if calls != "git push-branch\n" {
				t.Errorf("binary calls = %q, want only the push\n%s", calls, out)
			}
		})
	}
}

// The staging shell lives in two places; this keeps them the same, and keeps
// whole-tree staging out of the step.
func TestReviewFixStep_StagesLikeTheAutoFixLoop(t *testing.T) {
	staging := func(name, block string) string {
		i := strings.Index(block, "if ! (\n")
		if i < 0 {
			t.Fatalf("%s has no staging subshell", name)
		}
		body, _, ok := strings.Cut(block[i:], "\n); then")
		if !ok {
			t.Fatalf("%s: unterminated staging subshell", name)
		}
		return body
	}
	got := staging("SKILL.md Step 5.4", reviewFixBlock(t))
	if want := staging("AUTO_FIX_LOOP.md", autoFixCommitBlock(t)); got != want {
		t.Errorf("Step 5.4 staging:\n%s\nAUTO_FIX_LOOP.md staging:\n%s", got, want)
	}

	if m := wholeTreeStaging.FindString(reviewFixStep(t)); m != "" {
		t.Errorf("Step 5.4 stages the whole tree: %q", m)
	}
}

// The compact profile replaces SKILL.md in the prompt, so it must send the
// agent to Step 5.4 for the staging block.
func TestReviewFixCompactProfile_PointsAtTheStagingBlock(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "skills", "nightgauge-pr-merge", "_profiles", "compact.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, phase, _ := strings.Cut(string(raw), "### Phase 5: Address Feedback")
	phase, _, ok := strings.Cut(phase, "### Phase 5.5")
	if !ok {
		t.Fatal("Phase 5 not found in compact.md")
	}
	phase = strings.Join(strings.Fields(phase), " ")
	for _, want := range []string{
		"`skills/nightgauge-pr-merge/SKILL.md` Step 5.4",
		"never by staging the whole tree",
		"without merging or running `end`",
	} {
		if !strings.Contains(phase, want) {
			t.Errorf("compact Phase 5 lost %q", want)
		}
	}
	if m := wholeTreeStaging.FindString(phase); m != "" {
		t.Errorf("compact Phase 5 stages the whole tree: %q", m)
	}
}
