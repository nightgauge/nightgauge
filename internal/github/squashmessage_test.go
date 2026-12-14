package github

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSquashCommitMessage(t *testing.T) {
	wip := "wip(feature-dev): preserve work in progress\n\nRefs: #7\n\nNightgauge-WIP: feature-dev"
	cases := []struct {
		name     string
		msgs     []string
		wantBody string
	}{
		{"sole WIP commit", []string{wip}, ""},
		{"single real commit", []string{"fix: a\n\nwhy a"}, "why a"},
		{"WIP dropped among real", []string{"fix: a\n\nwhy a", wip, "test: b"}, "* fix: a\n\nwhy a\n\n* test: b"},
		{"no commits", nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, b := SquashCommitMessage("Fix the thing", 7, tc.msgs)
			if h != "Fix the thing (#7)" {
				t.Errorf("headline = %q", h)
			}
			if b != tc.wantBody {
				t.Errorf("body = %q, want %q", b, tc.wantBody)
			}
			if strings.Contains(b, WIPCommitTrailer) {
				t.Errorf("body carries the WIP trailer: %q", b)
			}
		})
	}
}

func TestIsWIPPreservationMessage(t *testing.T) {
	if !IsWIPPreservationMessage("wip: x\n\nNightgauge-WIP: feature-dev") {
		t.Error("WIP commit not detected")
	}
	if IsWIPPreservationMessage("fix: mention Nightgauge-WIP trailer handling") {
		t.Error("headline mention misread as trailer")
	}
}

// collapseStatuses: detection, the re-read after the collapse, then queued and
// merged (#2988).
func collapseStatuses() []map[string]any {
	return []map[string]any{
		prNode("OPEN", true, false, nil, ""),
		prNode("OPEN", true, false, nil, ""),
		prNode("OPEN", true, true, entry("AWAITING_CHECKS", "mg1"), ""),
		prNode("MERGED", true, false, nil, "landed1"),
	}
}

func nonPRTitled(qs *queueServer) *queueServer {
	qs.squashTitle, qs.squashMessage = "COMMIT_OR_PR_TITLE", "COMMIT_MESSAGES"
	return qs
}

func TestMergeQueue_WIP_NonPRTitledDefaults_CollapsesAndEnqueues(t *testing.T) {
	cases := []struct {
		name     string
		msgs     []string
		wantTree string
		wantBody string
		before   string
	}{
		{"sole WIP", []string{wipMessage}, "treec0", "", "c0"},
		{"WIP last", []string{"feat: real\n\nbody", wipMessage}, "treec1", "body", "c1"},
		{"WIP first", []string{wipMessage, "feat: real"}, "treec1", "", "c1"},
		{"WIP among two real", []string{"feat: a\n\nwhy a", wipMessage, "test: b"}, "treec2",
			"* feat: a\n\nwhy a\n\n* test: b", "c2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			qs := nonPRTitled(&queueServer{statuses: collapseStatuses(), commitMessages: tc.msgs})
			if _, err := newQueuePRService(t, qs).MergePRWithStrategy(context.Background(), "PR_1", "SQUASH"); err != nil {
				t.Fatalf("MergePRWithStrategy: %v", err)
			}
			msg, _ := qs.created["message"].(string)
			headline, body, _ := strings.Cut(msg, "\n")
			if headline != "fix the thing" {
				t.Errorf("collapsed headline = %q, want the PR title", headline)
			}
			if got := strings.TrimSpace(body); got != tc.wantBody {
				t.Errorf("collapsed body = %q, want %q", got, tc.wantBody)
			}
			if strings.Contains(msg, WIPCommitTrailer) {
				t.Errorf("collapsed message %q carries the WIP trailer", msg)
			}
			if qs.created["tree"] != tc.wantTree || fmt.Sprint(qs.created["parents"]) != "[base1]" {
				t.Errorf("created = %v, want head tree %s on the fork point", qs.created, tc.wantTree)
			}
			want := map[string]any{"repo": "R_1", "name": "refs/heads/feat/42-x", "after": "collapsed1", "before": tc.before}
			for k, v := range want {
				if qs.refUpdate[k] != v {
					t.Errorf("updateRefs %s = %v, want %v", k, qs.refUpdate[k], v)
				}
			}
			if got := strings.Join(qs.mutations, ","); got != "updateRefs,enqueuePullRequest" {
				t.Errorf("mutations = %s, want updateRefs then enqueue only", got)
			}
			if qs.patched != 0 {
				t.Errorf("patched = %d, repository settings must not change", qs.patched)
			}
			if qs.compared != "" {
				t.Errorf("compared %q, want no merge-base read for a linear history", qs.compared)
			}
			if qs.readsAtEnqueue < 2 {
				t.Errorf("enqueue after %d status reads, want a re-read after the collapse", qs.readsAtEnqueue)
			}
		})
	}
}

// A PR without a WIP commit enqueues unchanged whatever its shape: the
// collapse checks run only for WIP-carrying PRs (#3124).
func TestMergeQueue_NoWIP_NonLinearHistory_Enqueues(t *testing.T) {
	for name, qs := range map[string]*queueServer{
		"merge commit": {commitMessages: []string{"feat: a", "Merge main"}, mergeParentAt: 1},
		"truncated":    {commitMessages: []string{"feat: a"}, totalCommits: 300},
	} {
		t.Run(name, func(t *testing.T) {
			qs := nonPRTitled(qs)
			qs.statuses = collapseStatuses()[1:]
			if _, err := newQueuePRService(t, qs).MergePRWithStrategy(context.Background(), "PR_1", "SQUASH"); err != nil {
				t.Fatalf("MergePRWithStrategy: %v", err)
			}
			if qs.enqueued != 1 || qs.created != nil {
				t.Errorf("enqueued=%d created=%v, want one enqueue and no rewrite", qs.enqueued, qs.created)
			}
		})
	}
}

// Under PR_TITLE/PR_BODY defaults no commit is rewritten, WIP or not (#3124 AC4).
func TestMergeQueue_PRTitledDefaults_WIP_NoRewrite(t *testing.T) {
	for name, msgs := range map[string][]string{"sole": {wipMessage}, "mixed": {"feat: real", wipMessage}} {
		t.Run(name, func(t *testing.T) {
			qs := &queueServer{statuses: collapseStatuses()[1:], commitMessages: msgs,
				squashTitle: SquashTitlePRTitle, squashMessage: SquashMessagePRBody}
			if _, err := newQueuePRService(t, qs).MergePRWithStrategy(context.Background(), "PR_1", "SQUASH"); err != nil {
				t.Fatalf("MergePRWithStrategy: %v", err)
			}
			if qs.enqueued != 1 || qs.created != nil || strings.Contains(strings.Join(qs.mutations, ","), "updateRefs") {
				t.Errorf("enqueued=%d created=%v mutations=%v, want one enqueue and no rewrite",
					qs.enqueued, qs.created, qs.mutations)
			}
		})
	}
}

// GitHub syncs a PR's head after updateRefs asynchronously: reads that still
// report the WIP head must be waited out, not guarded again (#2988).
func TestMergeQueue_StaleHeadAfterCollapse_WaitsForNewHead(t *testing.T) {
	open := prNode("OPEN", true, false, nil, "")
	statuses := append([]map[string]any{open, open}, collapseStatuses()...)
	qs := nonPRTitled(&queueServer{statuses: statuses, commitMessages: []string{wipMessage}, headLag: 2})
	svc := newQueuePRService(t, qs)
	svc.QueueWait.ReadyPollInterval = time.Millisecond
	if _, err := svc.MergePRWithStrategy(context.Background(), "PR_1", "SQUASH"); err != nil {
		t.Fatalf("MergePRWithStrategy: %v", err)
	}
	if got := strings.Join(qs.mutations, ","); got != "updateRefs,enqueuePullRequest" {
		t.Errorf("mutations = %s, want one collapse then enqueue", got)
	}
	if qs.headLag != 0 {
		t.Errorf("headLag = %d, want every stale read consumed before the enqueue", qs.headLag)
	}
}

func TestMergeQueue_CollapseRefusals(t *testing.T) {
	mixed := []string{"feat: real\n\nbody", wipMessage, "test: more"}
	cases := []struct {
		name  string
		qs    *queueServer
		cause string
	}{
		{"cross-repo", &queueServer{commitMessages: []string{wipMessage}, crossRepo: true}, "fork"},
		{"merge base unreadable", &queueServer{commitMessages: mixed, mergeParentAt: 1, compareStatus: 404},
			"status 404"},
		{"merge base empty", &queueServer{commitMessages: mixed, mergeParentAt: 1}, "no merge base returned"},
		{"two merge commits", &queueServer{commitMessages: mixed, mergeParentAt: 1, mergeParents: []int{2},
			mergeBase: mb1}, "PR has 2 merge commits"},
		{"fork with merge commit", &queueServer{commitMessages: mixed, mergeParentAt: 1, crossRepo: true,
			mergeBase: mb1}, "fork"},
		{"truncated", &queueServer{commitMessages: mixed, totalCommits: 300}, "PR has 300 commits, only 3 read"},
		{"create fails", &queueServer{commitMessages: mixed, createStatus: 422}, "create collapsed commit"},
		{"cas lost", &queueServer{commitMessages: mixed, refsErr: "Expected ref to point at c2"}, "move feat/42-x"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			qs := nonPRTitled(tc.qs)
			qs.statuses = collapseStatuses()
			_, err := newQueuePRService(t, qs).MergePRWithStrategy(context.Background(), "PR_1", "SQUASH")
			var mqe *MergeQueueError
			if !errors.As(err, &mqe) || mqe.Kind != MergeQueueSquashDefaults {
				t.Fatalf("err = %v, want squash_defaults MergeQueueError", err)
			}
			for _, want := range []string{"PR #42", tc.cause} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %q", err, want)
				}
			}
			if qs.enqueued != 0 || qs.patched != 0 {
				t.Errorf("enqueued=%d patched=%d, want neither", qs.enqueued, qs.patched)
			}
			if tc.qs.mergeParentAt > 0 && qs.created != nil {
				t.Errorf("created = %v, want no commit for a refused merge history", qs.created)
			}
		})
	}
}

// A WIP-carrying PR that merged its base once collapses onto the merge base
// read from the REST compare endpoint, not the old fork point (#4099).
const mb1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestMergeQueue_WIP_MergeFromBase_CollapsesOntoMergeBase(t *testing.T) {
	qs := nonPRTitled(&queueServer{statuses: collapseStatuses(), mergeParentAt: 1, mergeBase: mb1,
		commitMessages: []string{"feat: real\n\nbody", "Merge main", wipMessage}})
	if _, err := newQueuePRService(t, qs).MergePRWithStrategy(context.Background(), "PR_1", "SQUASH"); err != nil {
		t.Fatalf("MergePRWithStrategy: %v", err)
	}
	if qs.compared != "/repos/o/r/compare/main...c2" {
		t.Errorf("compare path = %q, want base...head", qs.compared)
	}
	if qs.created["tree"] != "treec2" || fmt.Sprint(qs.created["parents"]) != "["+mb1+"]" {
		t.Errorf("created = %v, want head tree on the merge base", qs.created)
	}
	if qs.refUpdate["before"] != "c2" || qs.enqueued != 1 {
		t.Errorf("refUpdate = %v enqueued = %d, want CAS from c2 then one enqueue", qs.refUpdate, qs.enqueued)
	}
	msg, _ := qs.created["message"].(string)
	if !strings.HasPrefix(msg, "fix the thing\n") || strings.Contains(msg, WIPCommitTrailer) {
		t.Errorf("collapsed message = %q, want the PR title and no WIP trailer", msg)
	}
}

func TestCollapseParent(t *testing.T) {
	src := PRSquashSource{BaseRefName: "main"}
	_, err := collapseParent(context.Background(), src, WIPCollapse{HeadOID: "h", MergeCommit: "m"}, MergeQueueWaitOptions{})
	if err == nil || !strings.Contains(err.Error(), "no merge-base reader") {
		t.Fatalf("err = %v, want the missing reader named", err)
	}
	read := func(context.Context, string, string, string, string) (string, error) { return "mb", nil }
	_, err = collapseParent(context.Background(), src, WIPCollapse{HeadOID: "h", MergeCommit: "m"},
		MergeQueueWaitOptions{MergeBase: read})
	if err == nil || !strings.Contains(err.Error(), "not a commit SHA") {
		t.Fatalf("err = %v, want a non-SHA merge base refused", err)
	}
	_, err = collapseParent(context.Background(), PRSquashSource{BaseRefName: "x{branch}"},
		WIPCollapse{HeadOID: "h", MergeCommit: "m"}, MergeQueueWaitOptions{MergeBase: read})
	if err == nil || !strings.Contains(err.Error(), "cannot be compared") {
		t.Fatalf("err = %v, want a placeholder base ref refused", err)
	}
	_, err = collapseParent(context.Background(), PRSquashSource{}, WIPCollapse{HeadOID: "h", MergeCommit: "m"},
		MergeQueueWaitOptions{MergeBase: read})
	if err == nil || !strings.Contains(err.Error(), "base ref unknown") {
		t.Fatalf("err = %v, want the missing base ref named", err)
	}
	c, err := collapseParent(context.Background(), src, WIPCollapse{Parent: "p"}, MergeQueueWaitOptions{})
	if err != nil || c.Parent != "p" {
		t.Fatalf("linear collapse = %+v, %v, want unchanged", c, err)
	}
}

func TestPRSquashSource_WIPCollapse(t *testing.T) {
	linear := []PRSquashCommit{
		{OID: "a1", Tree: "ta", Parents: []string{"base"}},
		{OID: "b2", Tree: "tb", Parents: []string{"a1"}},
	}
	cases := []struct {
		name   string
		mut    func(*PRSquashSource)
		errHas string
	}{
		{"linear", func(*PRSquashSource) {}, ""},
		{"fork", func(s *PRSquashSource) { s.CrossRepository = true }, "fork"},
		{"three parents", func(s *PRSquashSource) { s.Commits[1].Parents = []string{"a1", "m", "n"} }, "3 parents"},
		{"two merges", func(s *PRSquashSource) {
			s.Commits[0].Parents = []string{"base", "m0"}
			s.Commits[1].Parents = []string{"a1", "m1"}
		}, "2 merge commits"},
		{"broken chain", func(s *PRSquashSource) { s.Commits[1].Parents = []string{"zz"} }, "does not follow"},
		{"head mismatch", func(s *PRSquashSource) { s.HeadRefOid = "other" }, "does not reach head"},
		{"truncated", func(s *PRSquashSource) { s.TotalCommits = 251 }, "only 2 read"},
		{"no commits", func(s *PRSquashSource) { s.Commits = nil }, "no commits"},
		{"empty oid", func(s *PRSquashSource) { s.Commits[0].OID = "" }, "has no OID"},
		{"empty tree", func(s *PRSquashSource) { s.Commits[1].Tree = "" }, "has no tree"},
		{"merge parent", func(s *PRSquashSource) { s.Commits[1].Parents = []string{"a1", "m"} }, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := PRSquashSource{HeadRefOid: "b2", TotalCommits: 2, Commits: append([]PRSquashCommit(nil), linear...)}
			tc.mut(&s)
			c, err := s.WIPCollapse()
			if tc.name == "merge parent" {
				if err != nil || c != (WIPCollapse{Tree: "tb", HeadOID: "b2", CommitCount: 2, MergeCommit: "b2"}) {
					t.Fatalf("WIPCollapse = %+v, %v, want the merge commit named and no parent", c, err)
				}
				return
			}
			if tc.errHas == "" {
				if err != nil || c != (WIPCollapse{Tree: "tb", Parent: "base", HeadOID: "b2", CommitCount: 2}) {
					t.Fatalf("WIPCollapse = %+v, %v", c, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.errHas) {
				t.Fatalf("err = %v, want %q", err, tc.errHas)
			}
		})
	}
}

func TestMergeQueue_Collapse_NoCommitWriter_Refuses(t *testing.T) {
	src := PRSquashSource{Number: 42, Title: "t", HeadRefOid: "c0", HeadRefName: "b", RepoID: "R",
		Commits: []PRSquashCommit{{OID: "c0", Tree: "t0", Parents: []string{"p"}, Message: wipMessage}}}
	c, err := src.WIPCollapse()
	if err != nil {
		t.Fatalf("WIPCollapse: %v", err)
	}
	_, err = NewMergeQueue(nil).collapseWIP(context.Background(), src, c, MergeQueueWaitOptions{})
	if err == nil || !strings.Contains(err.Error(), "no commit writer") {
		t.Fatalf("err = %v, want the missing writer named", err)
	}
}
