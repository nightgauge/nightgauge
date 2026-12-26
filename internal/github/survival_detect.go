package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/nightgauge/nightgauge/internal/intelligence/survival"
)

// survivalExecGh is the indirection point for `gh`-backed survival detection so
// tests can stub GitHub CLI calls without a real binary (mirrors the
// reconcileExecGh / recovery.execGh pattern). The default runs the real `gh`
// through the instrumented, rate-limit-gated helper (#1913).
var survivalExecGh = func(ctx context.Context, args ...string) ([]byte, error) {
	return RunGhSubprocess(ctx, "", args...)
}

// SurvivalDetector is the deterministic, GitHub-backed implementation of
// survival.Detector. It establishes two ground-truth signals for a merged PR:
//
//   - REVERT: a commit on the base branch whose message contains
//     `This reverts commit <merge_sha>` (git's default revert message). Pure
//     string match, highest confidence.
//   - BREAKAGE: an ancestry-correlated main-CI failure — a check that is FAILING
//     at a descendant of the merge commit but was SUCCESS at the merge commit
//     itself (spike #4134 §1.3). Conservative by construction: if the descendant
//     or the green-at-merge baseline cannot be positively established, it reports
//     NO breakage. It never treats "main is red" as proof on its own.
type SurvivalDetector struct{}

// NewSurvivalDetector constructs a SurvivalDetector.
func NewSurvivalDetector() *SurvivalDetector { return &SurvivalDetector{} }

// Observe implements survival.Detector. Revert detection takes precedence over
// breakage (it is the higher-confidence signal); both are best-effort and any
// transport error is returned so the sweep leaves the record pending.
//
// When the forge says the base branch or the merge commit does not exist, no
// retry can succeed, so the default branch decides instead (#4065): see
// observeWithoutBase.
func (d *SurvivalDetector) Observe(ctx context.Context, rec survival.Record) (survival.Observation, error) {
	owner, repo, ok := splitSurvivalRepo(rec.Repo)
	if !ok {
		return survival.Observation{}, fmt.Errorf("survival detect: malformed repo %q", rec.Repo)
	}
	base := rec.BaseRef
	if base == "" {
		base = survival.DefaultBaseRef
	}

	obs, err := d.observeOn(ctx, owner, repo, base, rec)
	var missing *refMissingError
	if errors.As(err, &missing) {
		obs, err = d.observeWithoutBase(ctx, owner, repo, base, rec, missing)
	}
	return obs, withGhStderr(err)
}

// withGhStderr adds what a failed `gh` printed, on one line, to err: its Error()
// says only "exit status 1" (#4323). Other errors, and nil, are returned unchanged.
func withGhStderr(err error) error {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return err
	}
	stderr := strings.Join(strings.Fields(string(ee.Stderr)), " ")
	if stderr == "" {
		return err
	}
	return fmt.Errorf("%w: %s", err, stderr)
}

// refMissingError marks a 404/422 on a lookup of the record's own base branch or
// merge commit: the forge answered, and the ref is not there. isBase says which
// of the two was missing.
type refMissingError struct {
	isBase bool
	err    error
}

func (e *refMissingError) Error() string { return e.err.Error() }
func (e *refMissingError) Unwrap() error { return e.err }

// markRefMissing wraps err in a refMissingError when it is a 404/422 answer, and
// returns every other error (and nil) unchanged.
func markRefMissing(err error, isBase bool) error {
	if !ghRefNotFound(err) {
		return err
	}
	return &refMissingError{isBase: isBase, err: err}
}

// ghRefNotFound reports whether the forge answered that a ref does not exist.
// GitHub uses 404 for a missing branch and 422 for an unknown SHA.
func ghRefNotFound(err error) bool {
	status := ghHTTPStatus(err)
	return status == http.StatusNotFound || status == http.StatusUnprocessableEntity
}

// fullSHARE matches a full SHA-1 or SHA-256 commit id.
var fullSHARE = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

var ghHTTPStatusRE = regexp.MustCompile(`\(HTTP (\d{3})\)`)

// ghHTTPStatus extracts the HTTP status `gh api` reports on stderr, e.g.
// "gh: Not Found (HTTP 404)". err.Error() is only "exit status 1". Returns 0
// when err carries no status (network failure, gated call, cancelled context).
func ghHTTPStatus(err error) int {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return 0
	}
	m := ghHTTPStatusRE.FindSubmatch(ee.Stderr)
	if m == nil {
		return 0
	}
	status, _ := strconv.Atoi(string(m[1]))
	return status
}

// observeWithoutBase decides a record whose base branch or merge commit the
// forge reports missing. A commit that did reach the default branch is observed
// there; one that did not is reported CommitUnresolvable, which finalizes the
// record.
//
// That verdict is permanent, and GitHub also answers 404 for a repository the
// token cannot read, so the default branch's head must resolve first. Anything
// short of a definite answer is returned as an error and retried.
func (d *SurvivalDetector) observeWithoutBase(ctx context.Context, owner, repo, base string, rec survival.Record, missing *refMissingError) (survival.Observation, error) {
	out, err := survivalExecGh(ctx, "api", fmt.Sprintf("repos/%s/%s", owner, repo), "--jq", ".default_branch")
	if err != nil {
		return survival.Observation{}, fmt.Errorf("survival detect: resolve default branch: %w", err)
	}
	def := strings.TrimSpace(string(out))
	if def == "" || def == "null" {
		return survival.Observation{}, fmt.Errorf("survival detect: %s/%s reports no default branch", owner, repo)
	}
	defSHA, err := d.refSHA(ctx, owner, repo, def)
	if err != nil {
		return survival.Observation{}, err
	}
	if defSHA == "" {
		return survival.Observation{}, fmt.Errorf("survival detect: default branch %q has no head commit", def)
	}
	if missing.isBase && base == def {
		// Reported missing, then resolved: the forge contradicts itself.
		return survival.Observation{}, missing
	}

	reachable, err := d.reachableFrom(ctx, owner, repo, def, rec.MergeCommitSHA)
	if err != nil {
		return survival.Observation{}, err
	}
	if !reachable {
		return survival.Observation{
			CommitUnresolvable: true,
			UnresolvableDetail: fmt.Sprintf("merge commit %s cannot be resolved on base branch %q and is not on default branch %q",
				rec.MergeCommitSHA, base, def),
		}, nil
	}
	if base == def {
		return survival.Observation{}, missing
	}
	return d.observeOn(ctx, owner, repo, def, rec)
}

// reachableFrom reports whether sha is in branch's history. A SHA the forge does
// not know is not; any other failure or unrecognised answer is an error. So is a
// malformed SHA: its 404 would describe the bad request, not a missing commit.
func (d *SurvivalDetector) reachableFrom(ctx context.Context, owner, repo, branch, sha string) (bool, error) {
	if !fullSHARE.MatchString(sha) {
		return false, fmt.Errorf("survival detect: malformed merge commit SHA %q", sha)
	}
	out, err := survivalExecGh(ctx, "api",
		fmt.Sprintf("repos/%s/%s/compare/%s...%s?per_page=1", owner, repo, url.PathEscape(branch), sha),
		"--jq", ".status")
	if err != nil {
		if ghRefNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("survival detect: compare %s with %q: %w", shortSHA(sha), branch, err)
	}
	// The status describes sha relative to branch.
	switch status := strings.TrimSpace(string(out)); status {
	case "behind", "identical":
		return true, nil
	case "ahead", "diverged":
		return false, nil
	default:
		return false, fmt.Errorf("survival detect: compare %s with %q: unexpected status %q", shortSHA(sha), branch, status)
	}
}

// observeOn runs revert and breakage detection against one branch.
func (d *SurvivalDetector) observeOn(ctx context.Context, owner, repo, base string, rec survival.Record) (survival.Observation, error) {
	// --- Revert detection (primary) ------------------------------------------
	revertSHA, err := d.findRevert(ctx, owner, repo, base, rec.MergeCommitSHA, rec.MergedAt)
	if err != nil {
		return survival.Observation{}, err
	}
	if revertSHA != "" {
		return survival.Observation{RevertFound: true, RevertSHA: revertSHA}, nil
	}

	// --- Breakage detection (conservative) -----------------------------------
	broke, detail, err := d.findAncestryBreakage(ctx, owner, repo, base, rec.MergeCommitSHA)
	if err != nil {
		return survival.Observation{}, err
	}
	return survival.Observation{Broke: broke, BrokeDetail: detail}, nil
}

// findRevert scans base-branch commits since the merge for a revert of mergeSHA.
// Returns the reverting commit SHA, or "" when none is found.
func (d *SurvivalDetector) findRevert(ctx context.Context, owner, repo, base, mergeSHA, since string) (string, error) {
	args := []string{"api", "-X", "GET",
		fmt.Sprintf("repos/%s/%s/commits", owner, repo),
		"-f", "sha=" + base,
		"-f", "per_page=100",
	}
	if since != "" {
		args = append(args, "-f", "since="+since)
	}
	out, err := survivalExecGh(ctx, args...)
	if err != nil {
		return "", markRefMissing(fmt.Errorf("survival detect: list commits on %q: %w", base, err), true)
	}
	var commits []struct {
		SHA    string `json:"sha"`
		Commit struct {
			Message string `json:"message"`
		} `json:"commit"`
	}
	if jsonErr := json.Unmarshal(out, &commits); jsonErr != nil {
		return "", fmt.Errorf("survival detect: parse commits: %w", jsonErr)
	}
	needle := "This reverts commit " + mergeSHA
	for _, c := range commits {
		if c.SHA == mergeSHA {
			continue // the merge itself is not its own revert
		}
		if strings.Contains(c.Commit.Message, needle) {
			return c.SHA, nil
		}
	}
	return "", nil
}

// findAncestryBreakage reports a main-CI regression attributable to the merge:
// a check FAILING at the base HEAD (a descendant of the merge on the linear
// squash-merged main) whose same-named check was SUCCESS at the merge commit.
// Returns (false, "", nil) — no signal — whenever the descendant or baseline
// cannot be positively established.
func (d *SurvivalDetector) findAncestryBreakage(ctx context.Context, owner, repo, base, mergeSHA string) (bool, string, error) {
	headSHA, err := d.refSHA(ctx, owner, repo, base)
	if err != nil {
		return false, "", markRefMissing(err, true)
	}
	// No descendant yet (HEAD is the merge itself) → cannot attribute breakage.
	if headSHA == "" || headSHA == mergeSHA {
		return false, "", nil
	}

	baselineSuccess, err := d.successChecks(ctx, owner, repo, mergeSHA)
	if err != nil {
		return false, "", markRefMissing(err, false)
	}
	// No green-at-merge baseline → cannot prove the merge introduced anything.
	if len(baselineSuccess) == 0 {
		return false, "", nil
	}

	failingNow, err := d.failingChecks(ctx, owner, repo, headSHA)
	if err != nil {
		return false, "", err
	}
	for _, name := range failingNow {
		if baselineSuccess[name] {
			return true, fmt.Sprintf("check %q green@%s failing@%s", name, shortSHA(mergeSHA), shortSHA(headSHA)), nil
		}
	}
	return false, "", nil
}

// refSHA resolves a ref (branch) to its current commit SHA.
func (d *SurvivalDetector) refSHA(ctx context.Context, owner, repo, ref string) (string, error) {
	out, err := survivalExecGh(ctx, "api",
		fmt.Sprintf("repos/%s/%s/commits/%s", owner, repo, ref),
		"--jq", ".sha")
	if err != nil {
		return "", fmt.Errorf("survival detect: resolve ref %q: %w", ref, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// successChecks returns the set of check-run names that concluded "success" at
// the given commit SHA.
func (d *SurvivalDetector) successChecks(ctx context.Context, owner, repo, sha string) (map[string]bool, error) {
	runs, err := d.checkRuns(ctx, owner, repo, sha)
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for _, r := range runs {
		if r.Conclusion == "success" {
			set[r.Name] = true
		}
	}
	return set, nil
}

// failingChecks returns the names of check-runs that concluded in a failing
// state (failure / timed_out) at the given commit SHA.
func (d *SurvivalDetector) failingChecks(ctx context.Context, owner, repo, sha string) ([]string, error) {
	runs, err := d.checkRuns(ctx, owner, repo, sha)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, r := range runs {
		if r.Conclusion == "failure" || r.Conclusion == "timed_out" {
			names = append(names, r.Name)
		}
	}
	return names, nil
}

type checkRun struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

// checkRuns fetches EVERY check-run for a commit SHA (#1681). `gh api
// --paginate --jq` runs the jq program once per page, so a whole-document
// program would print one JSON document per page — and a single-page read saw
// only the first 30 runs, missing a failure on page 2. Each run is emitted as
// its own JSON line instead, which is correct for any number of pages.
func (d *SurvivalDetector) checkRuns(ctx context.Context, owner, repo, sha string) ([]checkRun, error) {
	out, err := survivalExecGh(ctx, "api", "--paginate",
		fmt.Sprintf("repos/%s/%s/commits/%s/check-runs?per_page=%d", owner, repo, sha, restListPerPage),
		"-H", "Accept: application/vnd.github+json",
		"--jq", ".check_runs[] | {name, status, conclusion} | tojson")
	if err != nil {
		return nil, fmt.Errorf("survival detect: check-runs for %s: %w", shortSHA(sha), err)
	}
	var runs []checkRun
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var run checkRun
		if jsonErr := json.Unmarshal([]byte(line), &run); jsonErr != nil {
			return nil, fmt.Errorf("survival detect: parse check-runs: %w", jsonErr)
		}
		runs = append(runs, run)
	}
	return runs, nil
}

func splitSurvivalRepo(full string) (owner, repo string, ok bool) {
	parts := strings.Split(full, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
