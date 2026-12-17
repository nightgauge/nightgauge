package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/cmd/discoveredwork"
	"github.com/nightgauge/nightgauge/internal/cmd/followup"
	"github.com/nightgauge/nightgauge/internal/config"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/gittest"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	pmstages "github.com/nightgauge/nightgauge/internal/orchestrator/stages"
)

// blockingReview is a pipeline review with a hold finding (#3482).
const blockingReview = `<!-- nightgauge:pr-review -->
## Nightgauge review

1 blocker, 0 major, 0 nitpick.

- **blocker** (correctness) ` + "`internal/x/y.go:9`" + ` — The merge drops the user's data.
  - Fix: Keep the data.
`

// fixedReviewReader serves one review comment.
type fixedReviewReader struct{ body string }

func (f fixedReviewReader) ReviewComment(context.Context, int) (pmstages.ReviewComment, bool, error) {
	return pmstages.ReviewComment{Body: f.body, UpdatedAt: time.Now()}, true, nil
}

// heldQueueForge is queueMergeForge with the PR observed in the queue after
// the enqueue, and a dequeue mutation that records the dequeue.
type heldQueueForge struct {
	queueMergeForge
	mu         sync.Mutex
	enqueued   bool
	dequeued   bool
	refDeleted bool
	// maxQueued > 0 limits how many polls see the PR queued; later polls
	// fall through to queueMergeForge, which reports it merged.
	maxQueued int
	queued    int
}

func (f *heldQueueForge) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	q := string(body)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.Contains(q, "dequeuePullRequest"):
		f.dequeued = true
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"dequeuePullRequest": map[string]any{"mergeQueueEntry": nil}}})
		return
	case strings.Contains(q, "enqueuePullRequest"):
		f.enqueued = true
	case strings.Contains(q, "isMergeQueueEnabled") && f.enqueued && (f.maxQueued == 0 || f.queued < f.maxQueued):
		f.queued++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"node": map[string]any{
			"id": "PR_1", "number": 24, "state": "OPEN", "baseRefName": "main",
			"isMergeQueueEnabled": true, "isInMergeQueue": true,
			"mergeable": "MERGEABLE", "mergeStateStatus": "CLEAN", "headRefOid": "head1",
			"commits":         map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"statusCheckRollup": map[string]any{"state": "SUCCESS"}}}}},
			"mergeCommit":     nil,
			"mergeQueueEntry": map[string]any{"state": "QUEUED", "position": 1, "headCommit": map[string]any{"oid": "group1"}},
		}}})
		return
	case strings.Contains(q, "deleteRef") || strings.Contains(q, "refs/heads/"):
		f.refDeleted = true // PRService.DeleteBranch: ref lookup, then deleteRef
	}
	f.queueMergeForge.serve(w, r)
}

// runPRMergeCapture runs `pr merge 24 --json` against handler and returns
// stdout and the command's error.
func runPRMergeCapture(t *testing.T, handler http.HandlerFunc, extra ...string) (string, error) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("NIGHTGAUGE_CONFIG_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("NIGHTGAUGE_GITHUB_API_LOG", filepath.Join(t.TempDir(), "github-api.jsonl"))
	t.Cleanup(config.SwapMachineConfigPathForTest(func() (string, error) {
		return filepath.Join(home, ".nightgauge", "config.yaml"), nil
	}))
	t.Chdir(layouttest.Repo(t))

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	prev := newClientFromConfigFn
	newClientFromConfigFn = func(gh.TokenResolver, string, string) (*gh.Client, error) {
		return gh.NewClientWithHTTPClient(&http.Client{Transport: rewriteTransport{srv}}), nil
	}
	t.Cleanup(func() { newClientFromConfigFn = prev })

	stdout := os.Stdout
	rd, wr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = wr
	cmd := rootCmd()
	cmd.SetArgs(append([]string{"pr", "merge", "24", "--repo", "acme/widget", "--owner", "acme", "--json"}, extra...))
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	runErr := cmd.Execute()
	_ = wr.Close()
	os.Stdout = stdout
	out, _ := io.ReadAll(rd)
	return string(out), runErr
}

// stubReviewRecheck swaps the seam for the shared re-check over reader, and
// counts the hook's calls.
func stubReviewRecheck(t *testing.T, reader pmstages.ReviewReader, calls *int, gotIssue *int) {
	t.Helper()
	// Keep the closed-issue seam (#3840) off the real gh in review tests.
	prevClosed := prMergeClosedIssueRecheck
	prMergeClosedIssueRecheck = func(string, string, int, int) func(context.Context, gh.MergeQueueStatus) error { return nil }
	t.Cleanup(func() { prMergeClosedIssueRecheck = prevClosed })
	prev := prMergeReviewRecheck
	prMergeReviewRecheck = func(workdir, ownerRepo string, issue, pr int) func(context.Context, gh.MergeQueueStatus) error {
		if ownerRepo != "acme/widget" || pr != 24 {
			t.Errorf("seam got repo=%q pr=%d, want acme/widget #24", ownerRepo, pr)
		}
		*gotIssue = issue
		hook := pmstages.NewDeterministicRunner().QueueReviewRecheck(reader, workdir, issue, pr, time.Time{})
		return func(ctx context.Context, st gh.MergeQueueStatus) error {
			*calls++
			return hook(ctx, st)
		}
	}
	t.Cleanup(func() { prMergeReviewRecheck = prev })
}

// TestPRMerge_ReviewPostedWhileQueuedHoldsTheMerge is #3482 AC1/AC2: a hold
// review read on a queued poll dequeues the PR, reports held (not merged),
// keeps the branch, and exits non-zero.
func TestPRMerge_ReviewPostedWhileQueuedHoldsTheMerge(t *testing.T) {
	var calls, issue int
	stubReviewRecheck(t, fixedReviewReader{body: blockingReview}, &calls, &issue)
	f := &heldQueueForge{}
	out, err := runPRMergeCapture(t, f.serve, "--issue", "3482", "--force")
	if err == nil {
		t.Fatalf("held merge exited zero; stdout=%s", out)
	}
	var res prMergeResult
	if jerr := json.Unmarshal([]byte(strings.TrimSpace(out)), &res); jerr != nil {
		t.Fatalf("stdout %q: %v", out, jerr)
	}
	if res.Merged || !res.Held || res.HoldReason == "" || res.BranchDeleted {
		t.Fatalf("result = %+v, want held, not merged, branch kept", res)
	}
	if !f.dequeued || calls == 0 || issue != 3482 {
		t.Fatalf("dequeued=%v calls=%d issue=%d", f.dequeued, calls, issue)
	}
	if f.refDeleted {
		t.Fatal("a held merge deleted the head branch")
	}
}

// cleanReview is a pipeline review with no hold finding (#3482).
const cleanReview = `<!-- nightgauge:pr-review -->
## Nightgauge review

0 blocker, 0 major, 0 nitpick.
`

// TestPRMerge_QueuedPollWithNilHookMerges is #3482 AC3/AC4: the PR is seen
// queued, the hook runs and returns nil, and the merge outcome is unchanged:
// merged, no held fields, no dequeue.
func TestPRMerge_QueuedPollWithNilHookMerges(t *testing.T) {
	var calls, issue int
	stubReviewRecheck(t, fixedReviewReader{body: cleanReview}, &calls, &issue)
	f := &heldQueueForge{maxQueued: 1}
	out, err := runPRMergeCapture(t, f.serve, "--issue", "3482", "--force", "--delete-branch=false")
	if err != nil {
		t.Fatalf("pr merge: %v; stdout=%s", err, out)
	}
	if calls == 0 {
		t.Fatal("hook never called on a queued poll")
	}
	if f.dequeued {
		t.Fatal("a nil hook dequeued the PR")
	}
	if strings.Contains(out, "held") {
		t.Fatalf("merged output carries held fields: %s", out)
	}
	var res prMergeResult
	if jerr := json.Unmarshal([]byte(strings.TrimSpace(out)), &res); jerr != nil || !res.Merged {
		t.Fatalf("stdout %q (%v), want merged", out, jerr)
	}
}

// TestPRMerge_HookNotCalledWhenThePRIsNeverQueued is #3482 AC1/AC3: the hook
// is installed but fires only on polls that see the PR queued; a PR the
// forge reports merged without a queued poll merges exactly as before.
func TestPRMerge_HookNotCalledWhenThePRIsNeverQueued(t *testing.T) {
	var calls, issue int
	stubReviewRecheck(t, fixedReviewReader{body: blockingReview}, &calls, &issue)
	f := &queueMergeForge{}
	out, err := runPRMergeCapture(t, f.serve, "--issue", "3482", "--force", "--delete-branch=false")
	if err != nil {
		t.Fatalf("pr merge: %v", err)
	}
	if issue != 3482 {
		t.Fatalf("seam not run (issue=%d): the hook was never installed", issue)
	}
	if calls != 0 {
		t.Fatalf("hook called %d times without a queued poll", calls)
	}
	if strings.Contains(out, "held") {
		t.Fatalf("merged output carries held fields: %s", out)
	}
	var res prMergeResult
	if jerr := json.Unmarshal([]byte(strings.TrimSpace(out)), &res); jerr != nil || !res.Merged {
		t.Fatalf("stdout %q (%v), want merged", out, jerr)
	}
}

func TestPRMergeReviewIssue_FlagThenBranch(t *testing.T) {
	if got := prMergeReviewIssue(0, "feat/x"); got != 0 {
		t.Fatalf("issue from feat/x = %d", got)
	}
	if got := prMergeReviewIssue(0, "feat/3482-slug"); got != 3482 {
		t.Fatalf("issue from branch = %d", got)
	}
	if got := prMergeReviewIssue(7, "feat/3482-slug"); got != 7 {
		t.Fatalf("--issue must win: %d", got)
	}
}

// TestPRMergeReviewRecheck_BuildsRunnerOnFirstPoll is #3670: building the hook
// loads no config and builds no client; the runner is built once, on the
// first queued poll.
func TestPRMergeReviewRecheck_BuildsRunnerOnFirstPoll(t *testing.T) {
	builds := 0
	prev := prMergeRecheckRunner
	prMergeRecheckRunner = func(string, string) *pmstages.DeterministicRunner {
		builds++
		return pmstages.NewDeterministicRunner()
	}
	t.Cleanup(func() { prMergeRecheckRunner = prev })

	hook := prMergeReviewRecheck(t.TempDir(), "acme/widget", 3670, 24)
	if builds != 0 {
		t.Fatalf("building the hook built %d runner(s), want 0", builds)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the review read fails fast; a failed read never holds
	_ = hook(ctx, gh.MergeQueueStatus{})
	_ = hook(ctx, gh.MergeQueueStatus{})
	if builds != 1 {
		t.Fatalf("two polls built %d runner(s), want 1", builds)
	}
}

// fileOnlyReview is a pipeline review with one finding the gate files.
const fileOnlyReview = `<!-- nightgauge:pr-review -->
## Nightgauge review

0 blocker, 1 major, 0 nitpick.

- **major** (security) ` + "`internal/x/y.go:9`" + ` — Token logged at debug level.
  - Fix: Remove the log line.
`

// TestPRMergeRecheckRunner_BindsToTheTargetRepo is #3670: a re-check for
// --repo other/repo files into other/repo and leaves the checkout's ledger
// for the same issue number untouched; for the checkout's own repository the
// ledger records the filed finding as before.
func TestPRMergeRecheckRunner_BindsToTheTargetRepo(t *testing.T) {
	for _, tc := range []struct {
		ownerRepo string
		foreign   bool
	}{{"other/repo", true}, {"acme/widget", false}} {
		t.Run(tc.ownerRepo, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("CI", "")
			t.Setenv("NIGHTGAUGE_HOST_CI", "")
			t.Setenv("GH_TOKEN", "test-token")
			t.Setenv("GITHUB_TOKEN", "test-token")
			workdir := layouttest.Repo(t)
			gittest.SetRemote(t, workdir, "https://github.com/acme/widget.git")
			runner := prMergeRecheckRunner(workdir, tc.ownerRepo)
			var gotRepo string
			runner.SetReviewFiling(func(_ context.Context, _, repo string, c *discoveredwork.Capture) (*followup.Result, error) {
				gotRepo = repo
				res := &followup.Result{Issue: c.IssueNumber}
				for i, rec := range c.Records {
					res.Items = append(res.Items, followup.Item{ID: rec.ID, Outcome: followup.OutcomeFiled, IssueNumber: 900 + i})
				}
				return res, nil
			})
			rc := fixedReviewReader{body: fileOnlyReview}
			if err := runner.QueueReviewRecheck(rc, workdir, 3670, 24, time.Time{})(context.Background(), gh.MergeQueueStatus{}); err != nil {
				t.Fatalf("re-check: %v", err)
			}
			if gotRepo != tc.ownerRepo {
				t.Fatalf("filed into %q, want %q", gotRepo, tc.ownerRepo)
			}
			ledger, err := pmstages.LoadReviewLedger(workdir, 3670)
			if err != nil {
				t.Fatal(err)
			}
			if tc.foreign && len(ledger.Filed) != 0 {
				t.Fatalf("a foreign-repo re-check wrote the checkout's ledger: %+v", ledger)
			}
			if !tc.foreign && len(ledger.Filed) != 1 {
				t.Fatalf("a same-repo re-check did not record the finding: %+v", ledger)
			}
		})
	}
}

// TestPRMergeRecheckRunner_ExportsTheTargetOwnersToken is #3670: the token
// exported for the runner's subprocesses is --owner's, not the workdir
// config owner's.
func TestPRMergeRecheckRunner_ExportsTheTargetOwnersToken(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CI", "")
	t.Setenv("NIGHTGAUGE_HOST_CI", "")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("TOK_ACME_3670", "tok-acme")
	t.Setenv("TOK_OTHER_3670", "tok-other")
	workdir := layouttest.Repo(t)
	if err := os.MkdirAll(filepath.Join(workdir, ".nightgauge"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgYAML := "owner: acme\ngithub_auth:\n  tokens:\n    acme: env:TOK_ACME_3670\n    other: env:TOK_OTHER_3670\n"
	if err := os.WriteFile(filepath.Join(workdir, ".nightgauge", "config.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	prMergeRecheckRunner(workdir, "other/repo")
	if got := os.Getenv("GH_TOKEN"); got != "tok-other" {
		t.Fatalf("GH_TOKEN = %q, want the --owner token tok-other", got)
	}
}
