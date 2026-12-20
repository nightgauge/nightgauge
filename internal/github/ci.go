package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/forge"
	forgetypes "github.com/nightgauge/nightgauge/internal/forge/types"
)

// CIService provides CI check polling and log retrieval operations.
type CIService struct {
	client *Client
}

// NewCIService creates a CI service.
func NewCIService(client *Client) *CIService {
	return &CIService{client: client}
}

// CheckStatus, CheckDetail are aliases for the canonical, forge-agnostic
// shapes in internal/forge/types. The aliases preserve existing call sites
// while letting the forge interfaces share a single struct definition
// across adapters.
type CheckStatus = forgetypes.CheckStatus

// CheckDetail is an alias for the forge-agnostic per-check detail.
type CheckDetail = forgetypes.CheckDetail

// GetCheckStatus fetches the current CI check status for a PR.
func (s *CIService) GetCheckStatus(ctx context.Context, owner, repo string, prNumber int) (*CheckStatus, error) {
	prSvc := NewPRService(s.client)
	pr, err := prSvc.GetPR(ctx, owner, repo, prNumber)
	if err != nil {
		return nil, err
	}

	// Out-of-band merge: PR was merged externally while we were waiting for CI.
	// Treat as SUCCESS so WaitForChecks exits cleanly instead of spinning until timeout.
	if pr.State == "MERGED" {
		return &CheckStatus{
			PRNumber:         prNumber,
			State:            "SUCCESS",
			IsTerminal:       true,
			MergedExternally: true,
		}, nil
	}

	status := &CheckStatus{
		PRNumber: prNumber,
		State:    pr.CheckStatus,
	}

	if status.State == "" {
		status.State = "PENDING"
	}

	status.IsTerminal = status.State == "SUCCESS" || status.State == "FAILURE" || status.State == "ERROR"

	// A terminal FAILURE/ERROR verdict must always carry the failing check(s)
	// (#273): the aggregate StatusCheckRollup state alone tells a caller CI
	// failed but not which check, whether it's required, or whether anything
	// is still running. Without this, WaitForChecks could return
	// isTerminal=true, state=FAILURE with checks=nil/total=0 whenever the
	// rollup already reads FAILURE on the very first poll — the early-exit
	// path below the initial pollFn() call in WaitForChecks — leaving
	// downstream classification (e.g. pr-create's CI failure step) with no
	// evidence to work from. Populate checks[]/total/completed from the same
	// moment's check-run snapshot before returning.
	if status.State == "FAILURE" || status.State == "ERROR" {
		if checks, checksErr := s.GetIndividualCheckRuns(ctx, owner, repo, pr.HeadRef); checksErr == nil {
			populateCheckSummary(status, checks)
		}
		// Best-effort: if the check-runs fetch itself fails, still return the
		// terminal FAILURE/ERROR verdict (still meaningful) rather than
		// failing the whole poll over an auxiliary lookup.
	}

	return status, nil
}

// populateCheckSummary computes the total/completed/successful/failed/pending
// summary fields from a slice of individual check runs and attaches it to
// status, alongside the raw checks themselves. Shared by GetCheckStatus's
// terminal-failure augmentation (#273) and available for other terminal-state
// summaries built from a pre-fetched check-run snapshot.
func populateCheckSummary(status *CheckStatus, checks []CheckDetail) {
	var total, completed, successful, failed, pending int
	for _, c := range checks {
		total++
		if c.Status == "COMPLETED" {
			completed++
			if passingCheckConclusions[c.Conclusion] {
				successful++
			} else {
				failed++
			}
		} else {
			pending++
		}
	}

	status.Total = total
	status.Completed = completed
	status.Successful = successful
	status.Failed = failed
	status.Pending = pending
	status.Checks = checks
}

// passingCheckConclusions are the check-run conclusions treated as passing
// when computing successful/failed counts (shared by populateCheckSummary and
// getRequiredOnlyStatusWithChecks).
var passingCheckConclusions = map[string]bool{
	"SUCCESS": true,
	"NEUTRAL": true,
	"SKIPPED": true,
}

// GetRequiredCheckNames returns the union of required status check context
// names enforced on the branch — classic branch protection AND repository
// rulesets. Both sources must be consulted: a ruleset-enforced required check
// is invisible to the protection endpoint, and probing only that endpoint made
// merges loop against "No required status checks found" (#184).
// Returns (nil, nil) when neither source requires any checks.
//
// Rulesets are primary and authoritative for errors: a rules API failure
// fails the call. Classic protection is best-effort, matching
// resolve_required in scripts/post-merge-check.sh: its endpoint needs admin
// rights, so a 403 (or a 404, or any other error) contributes nothing rather
// than making the required set unknown for every non-admin token (#2055).
func (s *CIService) GetRequiredCheckNames(ctx context.Context, owner, repo, branch string) ([]string, error) {
	ruleset, err := s.getRulesetRequiredChecks(ctx, owner, repo, branch)
	if err != nil {
		return nil, err
	}

	classic, err := s.getProtectionRequiredChecks(ctx, owner, repo, branch)
	if err != nil {
		classic = nil
	}

	seen := make(map[string]bool)
	var union []string
	for _, name := range append(classic, ruleset...) {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		union = append(union, name)
	}
	return union, nil
}

// getProtectionRequiredChecks returns required check contexts from classic
// branch protection. Returns (nil, nil) when the branch has no protection
// configured (404).
func (s *CIService) getProtectionRequiredChecks(ctx context.Context, owner, repo, branch string) ([]string, error) {
	url := fmt.Sprintf("https://api.github.com/repos/%s/%s/branches/%s/protection/required_status_checks", owner, repo, branch)

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := s.client.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch required checks: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == 404 {
		// No branch protection configured — fall back to full-check wait
		return nil, nil
	}

	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("GitHub API returned %d: %s", resp.StatusCode, string(body))
	}

	var result struct {
		Contexts []string `json:"contexts"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode required checks: %w", err)
	}

	return result.Contexts, nil
}

// getRulesetRequiredChecks returns required check contexts from
// required_status_checks rules active on the branch (rules API). Returns
// (nil, nil) on 404 (repo/branch unknown to the rules API) and 403 (token
// cannot read rules) — mirroring CheckRulesets' graceful degradation.
func (s *CIService) getRulesetRequiredChecks(ctx context.Context, owner, repo, branch string) ([]string, error) {
	url := fmt.Sprintf("https://api.github.com/repos/%s/%s/rules/branches/%s", owner, repo, branch)

	// The rules list is paginated like every other REST list (#1681): a
	// required_status_checks rule past the first page would otherwise drop
	// its contexts from the required set.
	var rules []branchRule
	err := s.getAllPages(ctx, url, func(resp *http.Response, body []byte) error {
		if resp.StatusCode == 404 || resp.StatusCode == 403 {
			return nil
		}
		return fmt.Errorf("GitHub rules API returned %d: %s", resp.StatusCode, string(body))
	}, func(body io.Reader) error {
		var page []branchRule
		if err := json.NewDecoder(body).Decode(&page); err != nil {
			return fmt.Errorf("decode branch rules: %w", err)
		}
		rules = append(rules, page...)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("fetch branch rules: %w", err)
	}

	return requiredCheckContexts(rules), nil
}

// GetIndividualCheckRuns returns EVERY check run for a ref via the GitHub REST
// API, following the Link header across pages (#1681). The endpoint returns 30
// runs per page by default; reading only the first page made a required check
// that landed on page 2 permanently "absent from the rollup".
func (s *CIService) GetIndividualCheckRuns(ctx context.Context, owner, repo, ref string) ([]CheckDetail, error) {
	url := fmt.Sprintf("https://api.github.com/repos/%s/%s/commits/%s/check-runs", owner, repo, ref)

	var checks []CheckDetail
	err := s.getAllPages(ctx, url, checkRunsStatusError, func(body io.Reader) error {
		var page struct {
			CheckRuns []struct {
				ID          int64  `json:"id"`
				Name        string `json:"name"`
				Status      string `json:"status"`
				Conclusion  string `json:"conclusion"`
				StartedAt   string `json:"started_at"`
				CompletedAt string `json:"completed_at"`
				DetailsURL  string `json:"details_url"`
				HTMLURL     string `json:"html_url"`
				HeadSHA     string `json:"head_sha"`
				App         struct {
					Slug string `json:"slug"`
				} `json:"app"`
				CheckSuite struct {
					ID int64 `json:"id"`
				} `json:"check_suite"`
			} `json:"check_runs"`
		}
		if err := json.NewDecoder(body).Decode(&page); err != nil {
			return fmt.Errorf("decode check runs: %w", err)
		}
		for _, run := range page.CheckRuns {
			url := run.HTMLURL
			if url == "" {
				url = run.DetailsURL
			}
			checks = append(checks, CheckDetail{
				Name:         run.Name,
				Status:       strings.ToUpper(run.Status),
				Conclusion:   strings.ToUpper(run.Conclusion),
				CompletedAt:  run.CompletedAt,
				DetailsURL:   url,
				HeadSHA:      run.HeadSHA,
				App:          run.App.Slug,
				CheckSuiteID: run.CheckSuite.ID,
				ID:           run.ID,
				StartedAt:    run.StartedAt,
			})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("fetch check runs: %w", err)
	}
	if checks == nil {
		checks = []CheckDetail{}
	}
	return checks, nil
}

// GetCommitChecks returns every check context GitHub attaches to a commit:
// all check runs followed by all combined-status contexts, each read across
// every page.
//
// This is the single reader behind both `nightgauge ci checks-complete` and
// the post-merge hook's verification of the merge commit (#1674). A branch's
// required contexts may be published through either surface — a CLA status is
// a commit status, not a check run — so a reader of only one surface finds a
// required context permanently absent, and the two callers disagreed about the
// same commit.
func (s *CIService) GetCommitChecks(ctx context.Context, owner, repo, ref string) ([]CheckDetail, error) {
	runs, err := s.GetIndividualCheckRuns(ctx, owner, repo, ref)
	if err != nil {
		return nil, err
	}
	statuses, err := s.GetCommitStatuses(ctx, owner, repo, ref)
	if err != nil {
		return nil, err
	}
	return append(runs, statuses...), nil
}

// checkRunsStatusError translates a non-200 from the check-runs endpoint into
// a forge sentinel where the status is unambiguous.
//
// This matters beyond error prose: the attention sweep decides whether a
// producer failure is that producer's problem (drop it from reconciliation,
// leave its cards alone) or the whole repo's (skip the sweep entirely) by
// errors.Is against these sentinels. Without the translation an expired token
// reads as an ordinary producer failure, and every OTHER producer's empty
// result is then trusted as evidence that its condition cleared.
func checkRunsStatusError(resp *http.Response, body []byte) error {
	base := fmt.Errorf("GitHub API returned %d: %s", resp.StatusCode, string(body))
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return fmt.Errorf("%w: %s", forge.ErrUnauthorized, base)
	case http.StatusForbidden, http.StatusTooManyRequests:
		// GitHub reports both a secondary rate limit and a plain permission
		// denial as 403; the remaining-quota header is what separates them.
		if resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.StatusCode == http.StatusTooManyRequests {
			return fmt.Errorf("%w: %s", forge.ErrRateLimited, base)
		}
		return fmt.Errorf("%w: %s", forge.ErrPermissionDenied, base)
	case http.StatusNotFound:
		return fmt.Errorf("%w: %s", forge.ErrNotFound, base)
	default:
		return base
	}
}

// WaitConfig is an alias for the forge-agnostic wait configuration.
type WaitConfig = forgetypes.WaitConfig

// DefaultWaitConfig returns sensible defaults for CI polling.
func DefaultWaitConfig() WaitConfig {
	return WaitConfig{
		Timeout:      30 * time.Minute,
		PollInterval: 30 * time.Second,
	}
}

// WaitForChecks polls CI check status until terminal or timeout.
// When cfg.RequiredCheckNames is non-empty, uses required-only mode: polls
// individual check runs and exits as soon as all required checks complete,
// regardless of non-required check state.
func (s *CIService) WaitForChecks(ctx context.Context, owner, repo string, prNumber int, cfg WaitConfig) (*CheckStatus, error) {
	if cfg.Timeout == 0 {
		cfg.Timeout = 30 * time.Minute
	}
	if cfg.PollInterval == 0 {
		cfg.PollInterval = 30 * time.Second
	}

	requiredOnly := len(cfg.RequiredCheckNames) > 0
	pollFn := func() (*CheckStatus, error) {
		if requiredOnly {
			return s.getRequiredOnlyStatus(ctx, owner, repo, prNumber, cfg.RequiredCheckNames)
		}
		return s.GetCheckStatus(ctx, owner, repo, prNumber)
	}
	return waitForChecksWith(ctx, cfg, requiredOnly, pollFn)
}

// waitForChecksWith is WaitForChecks' poll loop over an injected poll
// function, so the confirmation and timeout rules are testable without HTTP.
func waitForChecksWith(ctx context.Context, cfg WaitConfig, requiredOnly bool, pollFn func() (*CheckStatus, error)) (*CheckStatus, error) {
	start := time.Now()
	ticker := time.NewTicker(cfg.PollInterval)
	defer ticker.Stop()

	deadline := time.After(cfg.Timeout)

	// #1540 hardening (plan §3): the required-only path's rollup was observed
	// to report a false-terminal verdict transiently, so a single terminal
	// read is not trusted on its own here — two CONSECUTIVE polls must agree
	// on the same State before it is returned. A verdict that changes between
	// polls resets the confirmation; PENDING never needs confirmation, it
	// already means "keep polling". An out-of-band merge (MergedExternally)
	// is a definitive external event, not a rollup read, so it is trusted
	// immediately.
	var lastRequiredVerdict string
	confirmedTerminal := func(status *CheckStatus) bool {
		if !status.IsTerminal {
			lastRequiredVerdict = ""
			return false
		}
		if !requiredOnly || status.MergedExternally {
			return true
		}
		if lastRequiredVerdict == status.State {
			return true
		}
		lastRequiredVerdict = status.State
		return false
	}

	// Check immediately before first tick
	status, err := pollFn()
	if err != nil {
		return nil, err
	}
	status.ElapsedSecs = int(time.Since(start).Seconds())
	if cfg.OnProgress != nil {
		cfg.OnProgress(status)
	}
	if confirmedTerminal(status) {
		return status, nil
	}

	for {
		select {
		case <-ticker.C:
			status, err = pollFn()
			if err != nil {
				return nil, err
			}
			status.ElapsedSecs = int(time.Since(start).Seconds())
			if cfg.OnProgress != nil {
				cfg.OnProgress(status)
			}
			if confirmedTerminal(status) {
				return status, nil
			}

		case <-deadline:
			// #3179: carry the last observed poll so the TIMEOUT verdict
			// still names the checks, counts and missing required names.
			timedOut := *status
			timedOut.State = "TIMEOUT"
			timedOut.IsTerminal = true
			timedOut.RequiredPassed = false
			timedOut.ElapsedSecs = int(time.Since(start).Seconds())
			return &timedOut, fmt.Errorf("CI checks timed out after %s", cfg.Timeout)

		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// getRequiredOnlyStatus polls individual check runs and computes terminal state
// based only on required checks. Non-required checks contribute to counts but
// do not affect terminal state.
func (s *CIService) getRequiredOnlyStatus(ctx context.Context, owner, repo string, prNumber int, requiredNames []string) (*CheckStatus, error) {
	// Get PR to find HeadRef for check-runs lookup
	prSvc := NewPRService(s.client)
	pr, err := prSvc.GetPR(ctx, owner, repo, prNumber)
	if err != nil {
		return nil, err
	}

	// Out-of-band merge: PR was merged externally while we were waiting for CI.
	if pr.State == "MERGED" {
		return &CheckStatus{
			PRNumber:           prNumber,
			State:              "SUCCESS",
			IsTerminal:         true,
			MergedExternally:   true,
			RequiredCheckNames: requiredNames,
		}, nil
	}

	checks, err := s.GetIndividualCheckRuns(ctx, owner, repo, pr.HeadRef)
	if err != nil {
		return nil, err
	}

	return s.getRequiredOnlyStatusWithChecks(checks, requiredNames, prNumber)
}

// getRequiredOnlyStatusWithChecks computes required-only terminal state from a
// pre-fetched slice of CheckDetail. Extracted for testability.
func (s *CIService) getRequiredOnlyStatusWithChecks(checks []CheckDetail, requiredNames []string, prNumber int) (*CheckStatus, error) {
	// Build lookup set for required names (case-insensitive)
	requiredSet := make(map[string]bool, len(requiredNames))
	for _, name := range requiredNames {
		requiredSet[strings.ToLower(name)] = true
	}

	var (
		total           int
		completed       int
		successful      int
		failed          int
		pending         int
		annotatedChecks []CheckDetail
	)

	var advisoryFailedNames []string

	for _, c := range checks {
		total++
		isRequired := requiredSet[strings.ToLower(c.Name)]
		c.Required = isRequired

		if c.Status == "COMPLETED" {
			completed++
			if passingCheckConclusions[c.Conclusion] {
				successful++
			} else {
				failed++
				// A failure that cannot block the merge still has to be
				// SAYABLE (#1248) — State is required-only by design, so
				// without this the check disappears from every consumer.
				if !isRequired {
					advisoryFailedNames = append(advisoryFailedNames, c.Name)
				}
			}
		} else {
			pending++
		}

		annotatedChecks = append(annotatedChecks, c)
	}

	status := &CheckStatus{
		PRNumber:            prNumber,
		Total:               total,
		Completed:           completed,
		Successful:          successful,
		Failed:              failed,
		Pending:             pending,
		Checks:              annotatedChecks,
		RequiredCheckNames:  requiredNames,
		AdvisoryFailedNames: advisoryFailedNames,
	}
	if missing := MissingRequiredChecks(checks, requiredNames); len(missing) > 0 {
		status.MissingRequiredNames = missing
	}

	// #1540: the terminal decision is "every name in requiredNames is
	// POSITIVELY PRESENT among checks, concluded, and passing" — not "every
	// required check found among the checks present is done". Counting only
	// from what the rollup happens to contain lets a required check that is
	// entirely ABSENT from the response make the old allRequiredDone check
	// true vacuously (the #1540 defect).
	switch verdict, _ := EvaluateChecksComplete(checks, requiredNames); verdict {
	case ChecksComplete:
		status.State = "SUCCESS"
		status.IsTerminal = true
		status.RequiredPassed = true
	case ChecksIncomplete:
		status.State = "FAILURE"
		status.IsTerminal = true
	default: // ChecksNotYet
		status.State = "PENDING"
		status.IsTerminal = false
	}

	return status, nil
}

// CIRunLog is an alias for the forge-agnostic run-log shape.
type CIRunLog = forgetypes.CIRunLog

// GetRunLogs fetches CI failure logs for a workflow run via GitHub REST API.
func (s *CIService) GetRunLogs(ctx context.Context, owner, repo string, runID int64) (*CIRunLog, error) {
	url := fmt.Sprintf("https://api.github.com/repos/%s/%s/actions/runs/%d", owner, repo, runID)

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := s.client.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch run %d: %w", runID, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("GitHub API returned %d: %s", resp.StatusCode, string(body))
	}

	var run struct {
		ID         int64  `json:"id"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		HTMLURL    string `json:"html_url"`
		LogsURL    string `json:"logs_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&run); err != nil {
		return nil, fmt.Errorf("decode run: %w", err)
	}

	result := &CIRunLog{
		RunID:  run.ID,
		Status: run.Conclusion,
		URL:    run.HTMLURL,
	}

	// Only fetch logs for failed runs
	if strings.EqualFold(run.Conclusion, "failure") && run.LogsURL != "" {
		logContent, err := s.fetchLogContent(ctx, run.LogsURL)
		if err != nil {
			result.Content = fmt.Sprintf("Failed to fetch logs: %v", err)
		} else {
			result.Content = logContent
		}
	}

	return result, nil
}

// fetchLogContent downloads log content from a GitHub Actions logs URL.
func (s *CIService) fetchLogContent(ctx context.Context, logsURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", logsURL, nil)
	if err != nil {
		return "", err
	}

	resp, err := s.client.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return "", fmt.Errorf("logs returned status %d", resp.StatusCode)
	}

	// Read up to 1MB of log content
	limited := io.LimitReader(resp.Body, 1<<20)
	data, err := io.ReadAll(limited)
	if err != nil {
		return "", err
	}

	return string(data), nil
}

// Reducer tags of the conditional check reads (condGet): bump one when its
// reduced shape changes.
const (
	checkRunsSchema      = "supervisor-check-runs/v1"
	commitStatusesSchema = "supervisor-commit-statuses/v1"
)

// RevalidateCommitChecks is GetCommitChecks over ETag-conditional requests: a
// 304 reuses the stored reading and costs no rate limit (#3477). It is for a
// reading that is polled, where a check can change without the commit
// changing.
func (s *CIService) RevalidateCommitChecks(ctx context.Context, owner, repo, ref string) ([]CheckDetail, error) {
	commit := fmt.Sprintf("/repos/%s/%s/commits/%s", url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(ref))
	out := []CheckDetail{}
	for _, read := range []struct {
		path, schema string
		reduce       func([]byte) (any, error)
	}{
		{commit + "/check-runs?per_page=100", checkRunsSchema, reduceCheckRuns},
		{commit + "/status?per_page=100", commitStatusesSchema, reduceCommitStatuses},
	} {
		pages, _, err := s.client.condGetAll(ctx, read.path, read.schema, read.reduce)
		if err != nil {
			return nil, fmt.Errorf("revalidate checks of %s: %w", shortRef(ref), err)
		}
		for _, page := range pages {
			var checks []CheckDetail
			if err := json.Unmarshal(page, &checks); err != nil {
				return nil, fmt.Errorf("decode stored checks of %s: %w", shortRef(ref), err)
			}
			out = append(out, checks...)
		}
	}
	return out, nil
}

func reduceCheckRuns(body []byte) (any, error) {
	var page struct {
		CheckRuns []struct {
			ID          int64  `json:"id"`
			Name        string `json:"name"`
			Status      string `json:"status"`
			Conclusion  string `json:"conclusion"`
			StartedAt   string `json:"started_at"`
			CompletedAt string `json:"completed_at"`
			HeadSHA     string `json:"head_sha"`
			App         struct {
				Slug string `json:"slug"`
			} `json:"app"`
		} `json:"check_runs"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, err
	}
	out := make([]CheckDetail, 0, len(page.CheckRuns))
	for _, r := range page.CheckRuns {
		out = append(out, CheckDetail{
			Name:        r.Name,
			Status:      strings.ToUpper(r.Status),
			Conclusion:  strings.ToUpper(r.Conclusion),
			StartedAt:   r.StartedAt,
			CompletedAt: r.CompletedAt,
			HeadSHA:     r.HeadSHA,
			App:         r.App.Slug,
			ID:          r.ID,
		})
	}
	return out, nil
}

func reduceCommitStatuses(body []byte) (any, error) {
	var page struct {
		SHA      string `json:"sha"`
		Statuses []struct {
			Context   string `json:"context"`
			State     string `json:"state"`
			UpdatedAt string `json:"updated_at"`
		} `json:"statuses"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, err
	}
	out := make([]CheckDetail, 0, len(page.Statuses))
	for _, st := range page.Statuses {
		c := CheckDetail{
			Name:        st.Context,
			Status:      "COMPLETED",
			Conclusion:  strings.ToUpper(strings.TrimSpace(st.State)),
			CompletedAt: st.UpdatedAt,
			HeadSHA:     page.SHA,
		}
		if c.Conclusion == "PENDING" {
			c.Status, c.Conclusion, c.CompletedAt = "IN_PROGRESS", "", ""
		}
		out = append(out, c)
	}
	return out, nil
}

// CommitComparison is what a head lacks of a tip.
type CommitComparison struct {
	// MergeBase is the newest commit the two share. It is the tip itself when
	// the head contains the tip.
	MergeBase string
	// Commits are the newest commits the tip has and the head does not,
	// oldest first. At most the last two API pages are read.
	Commits []ComparedCommit
}

// ComparedCommit is one commit of a comparison.
type ComparedCommit struct {
	SHA string
	// FirstParent is the commit before it on its branch, so a caller can walk
	// a branch without the commits merges brought in.
	FirstParent string
}

// comparePageSize is the compare API's commits page.
const comparePageSize = 100

// CompareToTip reads merge_base_commit and the newest commits of tip that
// head does not have.
func (s *CIService) CompareToTip(ctx context.Context, owner, repo, head, tip string) (CommitComparison, error) {
	type comparePage struct {
		MergeBase struct {
			SHA string `json:"sha"`
		} `json:"merge_base_commit"`
		Total   int `json:"total_commits"`
		Commits []struct {
			SHA     string `json:"sha"`
			Parents []struct {
				SHA string `json:"sha"`
			} `json:"parents"`
		} `json:"commits"`
	}
	read := func(page int) (comparePage, error) {
		var out comparePage
		path := fmt.Sprintf("/repos/%s/%s/compare/%s...%s?per_page=%d&page=%d",
			url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(head), url.PathEscape(tip), comparePageSize, page)
		// restDoURL, not restGet, keeps the HTTP status typed for the caller.
		body, status, _, err := s.client.restDoURL(ctx, http.MethodGet, s.client.restBaseURL()+path, path, nil, nil)
		if err != nil {
			return out, err
		}
		if status != http.StatusOK {
			return out, restStatusErr(status, body)
		}
		if err := json.Unmarshal(body, &out); err != nil {
			return out, fmt.Errorf("decode compare: %w", err)
		}
		return out, nil
	}
	fail := func(err error) (CommitComparison, error) {
		return CommitComparison{}, fmt.Errorf("compare %s...%s: %w", shortRef(head), shortRef(tip), err)
	}

	first, err := read(1)
	if err != nil {
		return fail(err)
	}
	if first.MergeBase.SHA == "" {
		return fail(fmt.Errorf("no merge base"))
	}
	pages := []comparePage{first}
	if last := (first.Total + comparePageSize - 1) / comparePageSize; last > 1 {
		// The commits are oldest first, so the newest are on the last pages.
		pages = pages[:0]
		for n := max(last-1, 1); n <= last; n++ {
			page := first
			if n > 1 {
				if page, err = read(n); err != nil {
					return fail(err)
				}
			}
			pages = append(pages, page)
		}
	}
	out := CommitComparison{MergeBase: first.MergeBase.SHA}
	for _, page := range pages {
		for _, c := range page.Commits {
			cc := ComparedCommit{SHA: c.SHA}
			if len(c.Parents) > 0 {
				cc.FirstParent = c.Parents[0].SHA
			}
			out.Commits = append(out.Commits, cc)
		}
	}
	return out, nil
}
