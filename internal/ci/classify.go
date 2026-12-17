package ci

import (
	"fmt"
	"os/exec"
	"strings"

	"github.com/nightgauge/nightgauge/internal/gitstate"
	changeClassifier "github.com/nightgauge/nightgauge/internal/intelligence/changeClassifier"
)

// ClassifyResult is the deterministic CI fast-track decision for a diff (#4127).
// It is consumed by the always-running `changes` gate job in CI, which exposes
// the Jobs map as workflow-job outputs. Those outputs gate the EXPENSIVE STEPS
// of an always-running required job — never the job itself, because a skipped
// required status check deadlocks branch protection.
type ClassifyResult struct {
	// ChangeClass is the coarse classification: empty|docs_only|config_only|source|mixed.
	ChangeClass string `json:"change_class"`
	// RunHeavy is true when the heavy CI work (npm build/test, go test, e2e,
	// vsix audit) should run. It is the OR of the per-job flags.
	RunHeavy bool `json:"run_heavy"`
	// Jobs holds the per-job run flags (run_build, run_go_tests, run_e2e,
	// run_vsix_audit) the workflow reads as `needs.changes.outputs.<key>`.
	Jobs map[string]bool `json:"jobs"`
	// PRHeavy is true when the diff touches a PRHeavyPaths script. The CI
	// `changes` job then runs the heavy suites on the pull request itself
	// instead of leaving them to the merge queue (#3093).
	PRHeavy bool `json:"pr_heavy"`
	// WorkflowTests is true when the diff touches .github/workflows/. The CI
	// `changes` job then runs WorkflowReadingTestPackages on the light path, so
	// a workflow edit cannot first meet the tests that read the workflows in the
	// merge queue (#3463, #3483).
	WorkflowTests bool `json:"workflow_tests"`
	// Reason is a human-readable explanation for logs.
	Reason string `json:"reason"`
}

// HeavyJobKeys are the per-job output flags the CI `changes` gate exposes.
var HeavyJobKeys = []string{"run_build", "run_go_tests", "run_e2e", "run_vsix_audit"}

// PRHeavyPaths are the scripts that install and exercise the pinned npm CLIs.
// Their behaviour depends on the runner's own npm, which no unit test stands in
// for, so a pull request that changes one runs the heavy suites (the real
// OpenCode integration among them) itself. PR #3103 left them to the merge
// queue and its project-scoped install broke there first (#3093).
var PRHeavyPaths = []string{
	"scripts/install-npm-cli.sh",
	"scripts/opencode-integration.sh",
	"scripts/adapter-canary.sh",
	"scripts/capture-cli-help.sh",
	"scripts/adapter-cli-pin.sh",
}

// ClassifyForCI decides whether a diff (changedFiles, typically `git diff
// --name-only base...head`) needs the heavy CI jobs. It is conservative and
// fail-safe: the heavy jobs are skipped ONLY when the change is unambiguously
// safe to fast-track — documentation-only, or no files at all.
//
// Source, Mixed, AND Config changes always run the full suite. Config is
// deliberately NOT fast-tracked for CI even though the pipeline skips
// feature-validate for it (#4125/#4126): a config change can be a package.json /
// tsconfig / CI-workflow edit that genuinely needs build+test, and the CI
// workflow files themselves classify as config — fast-tracking config would let
// an untested CI change merge. The classifier shares change_rules'
// DefaultClassPatterns (#4124/#4125), so this decision flows from the same
// single source of truth as the pipeline routing.
func ClassifyForCI(changedFiles []string) ClassifyResult {
	class := changeClassifier.ClassifyDefault(changedFiles)
	safe := class == changeClassifier.DocsOnly || class == changeClassifier.Empty
	runHeavy := !safe

	res := ClassifyResult{
		ChangeClass: string(class),
		RunHeavy:    runHeavy,
		Jobs:        make(map[string]bool, len(HeavyJobKeys)),
		Reason:      classReason(class, runHeavy),
	}
	for _, k := range HeavyJobKeys {
		res.Jobs[k] = runHeavy
	}
	if path := firstPRHeavyPath(changedFiles); path != "" {
		res.PRHeavy = true
		res.Reason += fmt.Sprintf("; %s installs or runs a pinned npm CLI, so the pull request runs the heavy suites itself", path)
	}
	if touchesWorkflows(changedFiles) {
		res.WorkflowTests = true
		res.Reason += "; the diff edits a workflow, so the pull request runs the workflow-reading tests"
	}
	return res
}

// workflowsDirPrefix is the directory whose files WorkflowReadingTestPackages read.
const workflowsDirPrefix = ".github/workflows/"

// WorkflowReadingTestPackages are the Go packages whose tests read this
// repository's real workflows. ci.yml runs them on a pull request that edits a
// workflow even when the heavy suites are left to the merge queue, and
// scripts/test-ci-change-class.sh checks that step names every entry.
var WorkflowReadingTestPackages = []string{"./internal/orchestrator/stages/", "./internal/ci/", "./internal/skillrender/", "./cmd/release-dwarf-check/", "./cmd/release-text-pattern-check/"}

// touchesWorkflows reports whether any changed file is under workflowsDirPrefix.
// The path itself is not echoed into Reason: it is pull-request controlled.
func touchesWorkflows(changedFiles []string) bool {
	for _, f := range changedFiles {
		if strings.HasPrefix(f, workflowsDirPrefix) {
			return true
		}
	}
	return false
}

// firstPRHeavyPath returns the first changed file listed in PRHeavyPaths, or "".
func firstPRHeavyPath(changedFiles []string) string {
	for _, f := range changedFiles {
		for _, p := range PRHeavyPaths {
			if f == p {
				return f
			}
		}
	}
	return ""
}

func classReason(class changeClassifier.Classification, runHeavy bool) string {
	if !runHeavy {
		return fmt.Sprintf("change_class=%s is fast-trackable — heavy CI jobs skipped", class)
	}
	return fmt.Sprintf("change_class=%s requires the full CI suite", class)
}

// FailOpenResult returns a decision that runs the FULL CI suite. The CI gate
// uses it whenever the diff cannot be computed/classified, so an
// unclassifiable change is never under-tested (fail-open, not fail-closed).
func FailOpenResult(reason string) ClassifyResult {
	res := ClassifyResult{
		ChangeClass:   "unknown",
		RunHeavy:      true,
		PRHeavy:       true,
		WorkflowTests: true,
		Jobs:          make(map[string]bool, len(HeavyJobKeys)),
		Reason:        reason,
	}
	for _, k := range HeavyJobKeys {
		res.Jobs[k] = true
	}
	return res
}

// DefaultDiffBases are the refs tried, in order, when a caller has no explicit
// base: the remote tip first, then the local branch for a repo without a
// fetched remote.
var DefaultDiffBases = []string{"origin/main", "main"}

// BookkeepingDirs are the agent/pipeline state directories that a run may
// write and that are never part of the deliverable: `.nightgauge/` and the
// `.claude/` adapters scribble in. (Stage context files, attention cards and
// the other per-checkout runtime files live under the git directory, ADR-024
// § 7, so they never appear in the tree.)
//
// Whether these show up in `git status` is a per-repo accident — a repo may
// ignore some of `.nightgauge/` but not all of it, and a consumer repo may
// ignore none of it. Any check
// that asks "did this run produce work?" must therefore exclude them
// explicitly rather than rely on the repo's ignore rules, or the pipeline's own
// exhaust answers the question for it. Issue #202.
var BookkeepingDirs = []string{".nightgauge", ".claude"}

// DeliverablePathspec is the `git` pathspec limiting an operation to the
// deliverable: everything except BookkeepingDirs. The leading "." is required —
// a pathspec list containing only exclusions matches nothing, which would
// silently invert every caller.
func DeliverablePathspec() []string {
	spec := make([]string, 0, len(BookkeepingDirs)+1)
	spec = append(spec, ".")
	for _, dir := range BookkeepingDirs {
		spec = append(spec, ":(exclude)"+dir)
	}
	return spec
}

// IsBookkeepingPath reports whether a path is agent/pipeline state rather than
// deliverable content, for callers holding a file list instead of running git.
func IsBookkeepingPath(path string) bool {
	for _, dir := range BookkeepingDirs {
		if path == dir || strings.HasPrefix(path, dir+"/") {
			return true
		}
	}
	return false
}

// ChangedFilesAgainstDefaultBase lists the files changed on the checked-out
// branch relative to the first of DefaultDiffBases that resolves.
//
// Fail-safe: every base failing returns nil rather than an error, because both
// callers treat "no diff" as the conservative answer — the CI relaxation gate
// declines to relax, and the unexercised-deliverable check declines to
// accuse. Neither should ever act on a diff it could not compute.
//
// Shared by the relaxation gate and the deliverable check on purpose. Two
// copies of "which ref is the base" is precisely how one caller ends up
// comparing against something the other does not.
func ChangedFilesAgainstDefaultBase(workdir string) []string {
	files, _ := ChangedFilesAgainstDefaultBaseResolved(workdir)
	return files
}

// ChangedFilesAgainstDefaultBaseResolved is ChangedFilesAgainstDefaultBase with
// the collapsed distinction restored: resolved reports whether a base ref was
// found at all, so "the diff is empty" can be told apart from "the diff could
// not be computed". Both return (nil, ...) — only the flag separates them.
//
// The plain variant is right for callers whose conservative answer is "no
// diff". It is exactly wrong for a caller that ACCUSES on an empty diff: the
// feature-dev ground-truth gate (#202) fails a stage that produced nothing, so
// for it an unresolvable base must mean "cannot verify, pass" rather than
// "verified empty, fail". Collapsing the two there would fail every dev stage
// in any repo whose default branch is not main.
//
// The answer is memoized on the repository state it reads (#4192): the
// orchestrator asks it several times after every stage, and the workspace
// rarely moves between asks. A commit, an index write, a base-ref update or a
// packed-refs rewrite invalidates it; a state gitstate cannot fingerprint
// runs git every time.
func ChangedFilesAgainstDefaultBaseResolved(workdir string) (files []string, resolved bool) {
	r, _ := gitstate.Cached("ci.changed", workdir, gitstate.Inputs{Refs: DefaultDiffBases},
		func() (baseDiff, error) {
			for _, base := range DefaultDiffBases {
				files, err := ChangedFilesFromGit(workdir, base, "HEAD")
				if err != nil {
					continue
				}
				return baseDiff{files: files, resolved: true}, nil
			}
			return baseDiff{}, nil
		}, cloneBaseDiff)
	return r.files, r.resolved
}

// baseDiff is a memoized default-base diff.
type baseDiff struct {
	files    []string
	resolved bool
}

func cloneBaseDiff(d baseDiff) baseDiff {
	return baseDiff{files: gitstate.CloneSlice[string](d.files), resolved: d.resolved}
}

// AddedFilesAgainstDefaultBase lists only the files the checked-out branch
// adds relative to the first of DefaultDiffBases that resolves
// (`--diff-filter=A`). A file that already exists on the base is not here, so a
// modified test is never reported as one this change introduced (#2941).
// Fail-safe like ChangedFilesAgainstDefaultBase: no resolvable base is nil.
// Memoized like ChangedFilesAgainstDefaultBaseResolved.
func AddedFilesAgainstDefaultBase(workdir string) []string {
	files, _ := gitstate.Cached("ci.added", workdir, gitstate.Inputs{Refs: DefaultDiffBases},
		func() ([]string, error) {
			for _, base := range DefaultDiffBases {
				files, err := diffNames(workdir, base, "HEAD", "--diff-filter=A")
				if err != nil {
					continue
				}
				return files, nil
			}
			return nil, nil
		}, gitstate.CloneSlice[string])
	return files
}

// ChangedFilesFromGit returns the files changed between base and head via
// `git diff --name-only base...head`. The three-dot form lists changes on head
// since its merge-base with base — matching how the CI gate compares a PR head
// against its target branch. workdir is the repo root ("" = current dir).
func ChangedFilesFromGit(workdir, base, head string) ([]string, error) {
	return diffNames(workdir, base, head)
}

func diffNames(workdir, base, head string, extra ...string) ([]string, error) {
	args := append([]string{"diff", "--name-only"}, extra...)
	cmd := exec.Command("git", append(args, base+"..."+head)...)
	if workdir != "" {
		cmd.Dir = workdir
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git diff %s...%s: %w", base, head, err)
	}
	var files []string
	for _, line := range strings.Split(string(out), "\n") {
		if s := strings.TrimSpace(line); s != "" {
			files = append(files, s)
		}
	}
	return files, nil
}
