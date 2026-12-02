package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/nightgauge/nightgauge/internal/execution"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/hooks"
	pmstages "github.com/nightgauge/nightgauge/internal/orchestrator/stages"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/pkg/types"

	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
)

const (
	landedIssue  = 3253
	landedPR     = 3526
	landedOID    = "8d39899d0000"
	landedPRURL  = "https://github.com/nightgauge/nightgauge/pull/3526"
	landedRepo   = "nightgauge/nightgauge"
	landedNodeID = "PR_kw3526"
)

// landedServer answers GetPR with a PR in prState, and the merge-group compare
// with compareStatus (or a 502 when compareFail). It counts the compares and
// records the PR node and commit each one asked about.
type landedServer struct {
	*httptest.Server
	mu          sync.Mutex
	compares    int
	comparedID  string
	comparedOID string
}

type landedServerOpts struct {
	prState       string
	compareStatus string
	compareFail   bool
}

func newLandedServer(t *testing.T, o landedServerOpts) *landedServer {
	t.Helper()
	ls := &landedServer{}
	ls.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "compare(headRef") {
			ls.mu.Lock()
			ls.compares++
			ls.comparedID, _ = req.Variables["id"].(string)
			ls.comparedOID, _ = req.Variables["oid"].(string)
			ls.mu.Unlock()
			if o.compareFail {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = fmt.Fprintf(w, `{"data":{"node":{"baseRef":{"compare":{"status":%q}}}}}`, o.compareStatus)
			return
		}
		_, _ = fmt.Fprintf(w, `{"data":{"repository":{"pullRequest":{
			"id":%q,"number":%d,"title":"","body":"","state":%q,
			"headRefName":"","baseRefName":"main","url":"","mergeable":"MERGEABLE",
			"mergeStateStatus":"CLEAN","reviewDecision":"","isDraft":false,
			"additions":0,"deletions":0,"labels":{"nodes":[]},"commits":{"nodes":[]}}}}}`, landedNodeID, landedPR, o.prState)
	}))
	t.Cleanup(ls.Close)
	return ls
}

func (ls *landedServer) compareCount() int {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.compares
}

func landedScheduler(srv *landedServer) *Scheduler {
	return &Scheduler{client: gh.NewClientWithURL("test-token", srv.URL)}
}

func landedRecord(s *Scheduler) (landedQueueMerge, bool) {
	v, ok := s.landedQueueMerges.Load(repoIssueKey(landedRepo, landedPR))
	if !ok {
		return landedQueueMerge{}, false
	}
	return v.(landedQueueMerge), true
}

// B2: the stage booked a landed queue merge, the PR still reads OPEN, and the
// scheduler's own compare finds the merge-group commit on the base: merged.
// A second verification (the wave orchestrator's) re-checks and agrees.
func TestVerifyPRMerged_LandedQueueMergeOnBase_Merged(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"IDENTICAL", "BEHIND"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			srv := newLandedServer(t, landedServerOpts{prState: "OPEN", compareStatus: status})
			s := landedScheduler(srv)
			s.recordLandedQueueMerge(landedRepo, landedPR, landedOID)

			for i := 1; i <= 2; i++ {
				merged, reason := s.verifyPRMerged(context.Background(), landedPRURL, landedIssue)
				if !merged {
					t.Fatalf("verification %d: merged=false (%s), want the landed queue merge booked", i, reason)
				}
				if srv.compareCount() != i || srv.comparedID != landedNodeID || srv.comparedOID != landedOID {
					t.Errorf("verification %d: compares=%d id=%q oid=%q, want compare %d of %s on %s",
						i, srv.compareCount(), srv.comparedID, srv.comparedOID, i, landedOID, landedNodeID)
				}
			}
			if !s.landedQueueVerified(landedRepo, landedPR) {
				t.Error("the accepted landed merge is not marked verified for the post-merge hook")
			}
		})
	}
}

// B4 / #4070: every other shape keeps the not-merged verdict and drops the
// record.
func TestVerifyPRMerged_LandedQueueMerge_FailsClosed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		opts         landedServerOpts
		recordRepo   string
		recordPR     int
		oid          string
		wantCompares int
	}{
		{name: "commit not on base", opts: landedServerOpts{prState: "OPEN", compareStatus: "DIVERGED"}, wantCompares: 1},
		{name: "commit ahead of base", opts: landedServerOpts{prState: "OPEN", compareStatus: "AHEAD"}, wantCompares: 1},
		{name: "compare error", opts: landedServerOpts{prState: "OPEN", compareStatus: "IDENTICAL", compareFail: true}, wantCompares: 1},
		{name: "closed PR", opts: landedServerOpts{prState: "CLOSED", compareStatus: "IDENTICAL"}},
		{name: "empty commit", opts: landedServerOpts{prState: "OPEN", compareStatus: "IDENTICAL"}, oid: "-"},
		{name: "no landed record", opts: landedServerOpts{prState: "OPEN", compareStatus: "IDENTICAL"}, recordPR: -1},
		{name: "record for another PR", opts: landedServerOpts{prState: "OPEN", compareStatus: "IDENTICAL"}, recordPR: 1},
		{name: "record in another repo", opts: landedServerOpts{prState: "OPEN", compareStatus: "IDENTICAL"}, recordRepo: "nightgauge/other"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := newLandedServer(t, tc.opts)
			s := landedScheduler(srv)
			repo, pr, oid := landedRepo, landedPR, landedOID
			if tc.recordRepo != "" {
				repo = tc.recordRepo
			}
			if tc.recordPR != 0 {
				pr = tc.recordPR
			}
			if tc.oid == "-" {
				oid = ""
			}
			if pr > 0 {
				s.recordLandedQueueMerge(repo, pr, oid)
			}
			merged, reason := s.verifyPRMerged(context.Background(), landedPRURL, landedIssue)
			if merged {
				t.Fatal("merged=true, want the not-merged verdict kept")
			}
			if !strings.Contains(reason, "not merged") || !strings.Contains(reason, tc.opts.prState) {
				t.Errorf("reason = %q, want the named not-merged blocker for %s", reason, tc.opts.prState)
			}
			if got := srv.compareCount(); got != tc.wantCompares {
				t.Errorf("compares = %d, want %d", got, tc.wantCompares)
			}
			if _, ok := landedRecord(s); ok {
				t.Error("a rejected landed record for this PR outlived its verification")
			}
		})
	}
}

// A PR that reads MERGED is decided by that read: no compare, and the landed
// record is dropped.
func TestVerifyPRMerged_LandedQueueMerge_MergedReadDropsRecord(t *testing.T) {
	t.Parallel()
	srv := newLandedServer(t, landedServerOpts{prState: "MERGED", compareStatus: "DIVERGED"})
	s := landedScheduler(srv)
	s.recordLandedQueueMerge(landedRepo, landedPR, landedOID)
	if merged, reason := s.verifyPRMerged(context.Background(), landedPRURL, 0); !merged {
		t.Fatalf("merged=false (%s), want the MERGED read to decide", reason)
	}
	if srv.compareCount() != 0 {
		t.Errorf("compares = %d, want 0", srv.compareCount())
	}
	if _, ok := landedRecord(s); ok {
		t.Error("the landed record outlived a MERGED read")
	}
}

// B2 end to end on the scheduler side: the deterministic stage returns a
// landed queue merge, verification books it, and the post-merge hook (close
// or partial delivery, plus the board rollup) runs with the PR read as MERGED.
func TestLandedQueueMerge_TakesNormalMergedPath(t *testing.T) {
	t.Parallel()
	root := layouttest.Repo(t)
	srv := newLandedServer(t, landedServerOpts{prState: "OPEN", compareStatus: "IDENTICAL"})
	det := &fakePRMergeRunner{result: pmstages.PRMergeResult{
		Path: pmstages.PathMerged, PRNumber: landedPR, PRState: "MERGED", Reason: pmstages.ReasonMergeQueueMerged,
		LandedOnBase: true, MergeCommitOID: landedOID,
	}}
	var hookCalls int
	var hookPRState string
	s := &Scheduler{
		trustGate:     allWritersGate(),
		client:        gh.NewClientWithURL("test-token", srv.URL),
		issueSvc:      newMockIssueSvc(),
		execMgr:       execution.NewManager(root, nil),
		workspaceRoot: root,
		prMergeRunner: det,
		evaluatePostMergeFn: func(ctx context.Context, _ hooks.IssueFetcher, _ hooks.IssueCloser, _ hooks.EpicAutoCloser,
			prVerifier hooks.PRVerifier, _ hooks.BoardSyncer, in hooks.PostMergeInput) hooks.PostMergeResult {
			hookCalls++
			if prVerifier != nil {
				hookPRState, _ = prVerifier.GetPRState(ctx, in.RepositoryOwner, in.RepositoryName, in.PRNumber)
			}
			return hooks.PostMergeResult{IssueClosed: true}
		},
	}
	item := types.BoardItem{Number: landedIssue, Repo: landedRepo, ID: "item-3253"}
	runtime := state.NewRuntimeState(item.Repo, item.Number, item.ID, testRunID())
	runtime.SetPrUrl(landedPRURL)

	handled, _, _, err := s.tryDeterministicPRMerge(context.Background(), state.StagePRMerge, runtime, item, root)
	if err != nil || !handled {
		t.Fatalf("tryDeterministicPRMerge = handled %v, err %v; want the deterministic merge handled", handled, err)
	}
	if failed := s.verifyPRMergeForStage(context.Background(), item, runtime, ""); failed {
		t.Fatalf("verification failed a landed queue merge (stage errors: %v)", runtime.Snapshot().StageErrors)
	}
	if hookCalls != 1 {
		t.Fatalf("post-merge hook ran %d times, want 1", hookCalls)
	}
	if hookPRState != "MERGED" {
		t.Errorf("post-merge hook read PR #%d as %q, want MERGED (it skips the close otherwise)", landedPR, hookPRState)
	}
}

// A deterministic merge without a landed commit records nothing.
func TestTryDeterministicPRMerge_NoLandedCommit_NoRecord(t *testing.T) {
	t.Parallel()
	root := layouttest.Repo(t)
	for _, res := range []pmstages.PRMergeResult{
		{Path: pmstages.PathMerged, PRNumber: landedPR, PRState: "MERGED", Reason: pmstages.ReasonMergeQueueMerged},
		{Path: pmstages.PathMerged, PRNumber: landedPR, PRState: "MERGED", Reason: pmstages.ReasonMergeQueueMerged, LandedOnBase: true},
	} {
		s := &Scheduler{execMgr: execution.NewManager(root, nil), workspaceRoot: root, prMergeRunner: &fakePRMergeRunner{result: res}}
		item := types.BoardItem{Number: landedIssue, Repo: landedRepo, ID: "item-3253"}
		runtime := state.NewRuntimeState(item.Repo, item.Number, item.ID, testRunID())
		if _, _, _, err := s.tryDeterministicPRMerge(context.Background(), state.StagePRMerge, runtime, item, root); err != nil {
			t.Fatalf("tryDeterministicPRMerge: %v", err)
		}
		if _, ok := landedRecord(s); ok {
			t.Errorf("result %+v recorded a landed merge", res)
		}
	}
}

// The post-merge verifier reads a PR as MERGED only after verifyPRMerged
// accepted it in that repository; every other read is the real one.
func TestLandedQueuePRVerifier_OnlyForVerifiedPR(t *testing.T) {
	t.Parallel()
	srv := newLandedServer(t, landedServerOpts{prState: "OPEN", compareStatus: "IDENTICAL"})
	s := landedScheduler(srv)
	v := landedQueuePRVerifier{PRService: gh.NewPRService(s.client), sched: s}
	read := func(repo string, pr int) string {
		t.Helper()
		st, err := v.GetPRState(context.Background(), "nightgauge", repo, pr)
		if err != nil {
			t.Fatalf("GetPRState: %v", err)
		}
		return st
	}
	if got := read("nightgauge", landedPR); got != "OPEN" {
		t.Errorf("no record: GetPRState = %q, want the real OPEN", got)
	}
	s.recordLandedQueueMerge(landedRepo, landedPR, landedOID)
	if got := read("nightgauge", landedPR); got != "OPEN" {
		t.Errorf("unverified record: GetPRState = %q, want the real OPEN", got)
	}
	if merged, reason := s.verifyPRMerged(context.Background(), landedPRURL, landedIssue); !merged {
		t.Fatalf("verifyPRMerged: %s", reason)
	}
	if got := read("nightgauge", landedPR); got != "MERGED" {
		t.Errorf("verified: GetPRState = %q, want MERGED", got)
	}
	if got := read("other", landedPR); got != "OPEN" {
		t.Errorf("same PR number in another repo: GetPRState = %q, want the real OPEN", got)
	}
}
