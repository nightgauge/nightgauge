package stages

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
)

// baseFailureVerdict is the code verdict the matcher is asked about.
var baseFailureVerdict = MergeGroupVerdict{Class: MergeGroupCode, Job: "Go build & test", Step: goTestStep, RunID: 1}

// failedGoTest is a job list whose Go job failed in step.
func failedGoTest(step string) []github.WorkflowRunJob {
	return []github.WorkflowRunJob{{Name: "Go build & test", Steps: []github.WorkflowRunStep{
		{Name: "Set up job", Number: 1, Conclusion: "success"},
		{Name: "Build", Number: 2, Conclusion: "success"},
		{Name: step, Number: 3, Conclusion: "failure"},
		{Name: "Complete job", Number: 4, Conclusion: "success"},
	}}}
}

func TestFindBaseFailure(t *testing.T) {
	otherMG := github.WorkflowRun{ID: 10, Event: "merge_group", HeadSHA: "mg-other", Conclusion: "failure", HTMLURL: "https://github.com/o/r/actions/runs/10"}
	ownMG := github.WorkflowRun{ID: 11, Event: "merge_group", HeadSHA: "mg-own", Conclusion: "failure", HTMLURL: "https://github.com/o/r/actions/runs/11"}
	basePush := github.WorkflowRun{ID: 12, Event: "push", HeadBranch: "main", HeadSHA: "main-sha", Conclusion: "failure", HTMLURL: "https://github.com/o/r/actions/runs/12"}
	cases := []struct {
		name     string
		runs     []github.WorkflowRun
		jobs     map[int64][]github.WorkflowRunJob
		jobsErr  map[int64]bool
		contains map[string]bool
		cmpErr   map[string]bool
		wantRun  int64
	}{
		{name: "another PR's merge group, same step: base",
			runs: []github.WorkflowRun{otherMG}, jobs: map[int64][]github.WorkflowRunJob{10: failedGoTest(goTestStep)}, wantRun: 10},
		{name: "default-branch push, same step: base",
			runs: []github.WorkflowRun{basePush}, jobs: map[int64][]github.WorkflowRunJob{12: failedGoTest(goTestStep)}, wantRun: 12},
		{name: "a different step elsewhere: code",
			runs: []github.WorkflowRun{otherMG, basePush},
			jobs: map[int64][]github.WorkflowRunJob{10: failedGoTest("Vet"), 12: failedGoTest("Gofmt")}},
		{name: "only this PR's own earlier merge groups: code",
			runs: []github.WorkflowRun{ownMG}, jobs: map[int64][]github.WorkflowRunJob{11: failedGoTest(goTestStep)},
			contains: map[string]bool{"mg-own": true}},
		{name: "this PR's earlier merge group at an older head, by branch name: code",
			runs: []github.WorkflowRun{{ID: 13, Event: "merge_group", HeadBranch: "gh-readonly-queue/main/pr-42-oldhead", HeadSHA: "mg-old", Conclusion: "failure"}},
			jobs: map[int64][]github.WorkflowRunJob{13: failedGoTest(goTestStep)}},
		{name: "another PR whose number shares a prefix still counts",
			runs: []github.WorkflowRun{{ID: 14, Event: "merge_group", HeadBranch: "gh-readonly-queue/main/pr-420-sha", HeadSHA: "mg-420", Conclusion: "failure"}},
			jobs: map[int64][]github.WorkflowRunJob{14: failedGoTest(goTestStep)}, wantRun: 14},
		{name: "the removal's own run never counts",
			runs: []github.WorkflowRun{{ID: 1, Event: "push", HeadBranch: "main", Conclusion: "failure"}},
			jobs: map[int64][]github.WorkflowRunJob{1: failedGoTest(goTestStep)}},
		{name: "a push to another branch, a pull_request run and a success do not count",
			runs: []github.WorkflowRun{
				{ID: 20, Event: "push", HeadBranch: "feature", Conclusion: "failure"},
				{ID: 21, Event: "pull_request", HeadSHA: "x", Conclusion: "failure"},
				{ID: 22, Event: "push", HeadBranch: "main", Conclusion: "success"},
			},
			jobs: map[int64][]github.WorkflowRunJob{20: failedGoTest(goTestStep), 21: failedGoTest(goTestStep), 22: failedGoTest(goTestStep)}},
		{name: "a compare error removes that run's evidence",
			runs: []github.WorkflowRun{otherMG}, jobs: map[int64][]github.WorkflowRunJob{10: failedGoTest(goTestStep)},
			cmpErr: map[string]bool{"mg-other": true}},
		{name: "a jobs error skips that run and the next one still decides",
			runs: []github.WorkflowRun{otherMG, basePush}, jobs: map[int64][]github.WorkflowRunJob{12: failedGoTest(goTestStep)},
			jobsErr: map[int64]bool{10: true}, wantRun: 12},
		{name: "a same-named step in another job does not match",
			runs: []github.WorkflowRun{basePush},
			jobs: map[int64][]github.WorkflowRunJob{12: {{Name: "Lint", Steps: failedGoTest(goTestStep)[0].Steps}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			jobs := func(id int64) ([]github.WorkflowRunJob, error) {
				if tc.jobsErr[id] {
					return nil, errors.New("HTTP 502")
				}
				return tc.jobs[id], nil
			}
			contains := func(ancestor, head string) (bool, error) {
				if ancestor != "prhead" {
					t.Errorf("containment asked about %q, want the PR head", ancestor)
				}
				if tc.cmpErr[head] {
					return false, errors.New("HTTP 404")
				}
				return tc.contains[head], nil
			}
			got, ok := FindBaseFailure(baseFailureVerdict, 42, "prhead", "main", tc.runs, jobs, contains)
			if tc.wantRun == 0 {
				if ok {
					t.Fatalf("got base failure %+v, want code", got)
				}
				return
			}
			if !ok || got.RunID != tc.wantRun {
				t.Fatalf("got %+v ok=%v, want run %d", got, ok, tc.wantRun)
			}
		})
	}
}

func TestFindBaseFailure_CandidateCap(t *testing.T) {
	var runs []github.WorkflowRun
	for i := int64(100); i < 100+maxBaseFailureCandidates+5; i++ {
		runs = append(runs, github.WorkflowRun{ID: i, Event: "push", HeadBranch: "main", Conclusion: "failure"})
	}
	reads := 0
	jobs := func(id int64) ([]github.WorkflowRunJob, error) {
		reads++
		if id == runs[len(runs)-1].ID {
			return failedGoTest(goTestStep), nil
		}
		return failedGoTest("Vet"), nil
	}
	if _, ok := FindBaseFailure(baseFailureVerdict, 42, "prhead", "main", runs, jobs, func(string, string) (bool, error) { return false, nil }); ok {
		t.Error("a run past the candidate cap was counted")
	}
	if reads != maxBaseFailureCandidates {
		t.Errorf("read %d runs' jobs, want the cap %d", reads, maxBaseFailureCandidates)
	}
}

func TestMergeQueueBaseFailureReason(t *testing.T) {
	r := MergeQueueBaseFailureReason(baseFailureVerdict, OtherRunFailure{RunID: 12, URL: "https://github.com/o/r/actions/runs/12", Event: "push"})
	for _, want := range []string{ReasonMergeQueueBaseFailure + ":", "base failure", `job "Go build & test"`, `step "` + goTestStep + `"`,
		"https://github.com/o/r/actions/runs/12", "(push)", "the PR needs no change"} {
		if !strings.Contains(r, want) {
			t.Errorf("reason %q does not carry %q", r, want)
		}
	}
	if strings.Contains(r, MergeQueueCodeFailureMarker) {
		t.Errorf("base reason %q carries the code-failure marker that rewinds to feature-dev", r)
	}
	if r := MergeQueueBaseFailureReason(baseFailureVerdict, OtherRunFailure{RunID: 12, Event: "merge_group"}); !strings.Contains(r, "run 12") {
		t.Errorf("reason without a URL %q does not name the run id", r)
	}
}

// baseLookupGh is a removal client that can also list other runs.
type baseLookupGh struct {
	*removalQueueGh
	runs     []github.WorkflowRun
	runsErr  error
	since    time.Time
	runJobs  map[int64][]github.WorkflowRunJob
	contains map[string]bool
}

func (b *baseLookupGh) WorkflowRunsLike(_ context.Context, _ int64, since time.Time) ([]github.WorkflowRun, error) {
	b.since = since
	return b.runs, b.runsErr
}

func (b *baseLookupGh) WorkflowRunJobs(_ context.Context, id int64) ([]github.WorkflowRunJob, error) {
	return b.runJobs[id], nil
}

func (b *baseLookupGh) CommitContains(_ context.Context, _, head string) (bool, error) {
	return b.contains[head], nil
}

func newBaseLookupRunner(t *testing.T, b *baseLookupGh) *DeterministicRunner {
	t.Helper()
	r, _ := newRemovalRunner(t, b.removalQueueGh)
	b.status.HeadOID = "prhead"
	r.gh = b
	return r
}

func TestRun_MergeQueueCodeRemoval_BaseFailureNeedsNoChange(t *testing.T) {
	ws := layouttest.Repo(t)
	b := &baseLookupGh{
		removalQueueGh: &removalQueueGh{outcomes: []error{removal(goTestJob(t))}},
		runs:           []github.WorkflowRun{{ID: 77, Event: "push", HeadBranch: "main", Conclusion: "failure", HTMLURL: "https://github.com/o/r/actions/runs/77"}},
		runJobs:        map[int64][]github.WorkflowRunJob{77: failedGoTest(goTestStep)},
	}
	r := newBaseLookupRunner(t, b)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return now }
	res, err := r.Run(context.Background(), 7, "", ws)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Path != PathRefused || !strings.HasPrefix(res.Reason, ReasonMergeQueueBaseFailure+":") {
		t.Fatalf("got %+v, want a %s refusal", res, ReasonMergeQueueBaseFailure)
	}
	for _, want := range []string{"base failure", `job "Go build & test"`, goTestStep, "https://github.com/o/r/actions/runs/77", "the PR needs no change"} {
		if !strings.Contains(res.Reason, want) {
			t.Errorf("reason %q does not carry %q", res.Reason, want)
		}
	}
	if strings.Contains(res.Reason, MergeQueueCodeFailureMarker) {
		t.Errorf("base reason carries the code-failure marker: %q", res.Reason)
	}
	if _, err := os.Stat(filepath.Join(layouttest.PipelineDir(t, ws), MergeQueueFailureFile(7))); !os.IsNotExist(err) {
		t.Errorf("a base failure wrote the code-failure record (stat err %v); the recovery would rewind to feature-dev", err)
	}
	if want := now.Add(-DefaultQueueBaseLookback); !b.since.Equal(want) {
		t.Errorf("runs listed since %s, want %s", b.since, want)
	}
	if b.queueCalls != 1 {
		t.Errorf("a base failure was re-enqueued (%d calls)", b.queueCalls)
	}
}

func TestRun_MergeQueueCodeRemoval_BaseLookupErrorKeepsCode(t *testing.T) {
	for _, tc := range []struct {
		name    string
		runs    []github.WorkflowRun
		runsErr error
	}{
		{"listing fails", nil, errors.New("HTTP 502")},
		{"no other run failed", []github.WorkflowRun{{ID: 77, Event: "push", HeadBranch: "main", Conclusion: "success"}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := layouttest.Repo(t)
			b := &baseLookupGh{removalQueueGh: &removalQueueGh{outcomes: []error{removal(goTestJob(t))}}, runs: tc.runs, runsErr: tc.runsErr}
			r := newBaseLookupRunner(t, b)
			res, err := r.Run(context.Background(), 7, "", ws)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if res.Path != PathRefused || !strings.Contains(res.Reason, MergeQueueCodeFailureMarker) {
				t.Fatalf("got %+v, want the code-failure refusal", res)
			}
			if _, err := os.Stat(filepath.Join(layouttest.PipelineDir(t, ws), MergeQueueFailureFile(7))); err != nil {
				t.Errorf("code-failure record not written: %v", err)
			}
		})
	}
}

func TestFindBaseFailure_EdgeBranches(t *testing.T) {
	timedOut := []github.WorkflowRunJob{{Name: "Go build & test", Steps: []github.WorkflowRunStep{
		{Name: "Build", Conclusion: "success"}, {Name: goTestStep, Conclusion: "TIMED_OUT"}}}}
	noContains := func(string, string) (bool, error) { return false, nil }
	t.Run("a timed-out run and step count, whatever the case", func(t *testing.T) {
		runs := []github.WorkflowRun{{ID: 5, Event: "push", HeadBranch: "main", Conclusion: "Timed_Out"}}
		if _, ok := FindBaseFailure(baseFailureVerdict, 42, "prhead", "main", runs,
			func(int64) ([]github.WorkflowRunJob, error) { return timedOut, nil }, noContains); !ok {
			t.Error("a timed-out run whose step timed out was not counted")
		}
	})
	t.Run("a merge group with no head sha is skipped", func(t *testing.T) {
		runs := []github.WorkflowRun{{ID: 5, Event: "merge_group", Conclusion: "failure"}}
		if _, ok := FindBaseFailure(baseFailureVerdict, 42, "prhead", "main", runs,
			func(int64) ([]github.WorkflowRunJob, error) { return failedGoTest(goTestStep), nil },
			func(string, string) (bool, error) { t.Error("compared a merge group with no head"); return false, nil }); ok {
			t.Error("a merge group with no head sha was counted")
		}
	})
	t.Run("no base ref rejects every push", func(t *testing.T) {
		runs := []github.WorkflowRun{{ID: 5, Event: "push", HeadBranch: "main", Conclusion: "failure"}}
		if _, ok := FindBaseFailure(baseFailureVerdict, 42, "prhead", "", runs,
			func(int64) ([]github.WorkflowRunJob, error) { return failedGoTest(goTestStep), nil }, noContains); ok {
			t.Error("a push was counted with no base ref to compare its branch to")
		}
	})
	t.Run("a non-matching merge group is never compared", func(t *testing.T) {
		runs := []github.WorkflowRun{{ID: 5, Event: "merge_group", HeadSHA: "mg", Conclusion: "failure"}}
		FindBaseFailure(baseFailureVerdict, 42, "prhead", "main", runs,
			func(int64) ([]github.WorkflowRunJob, error) { return failedGoTest("Vet"), nil },
			func(string, string) (bool, error) {
				t.Error("compared a run that failed in another step")
				return false, nil
			})
	})
}

func TestExecGhClient_CommitContainsRejectsNonSHA(t *testing.T) {
	c := &execGhClient{}
	sha := strings.Repeat("a", 40)
	for _, pair := range [][2]string{{"main", sha}, {sha, "../../issues"}, {sha, sha + "?x=1"}} {
		if _, err := c.CommitContains(context.Background(), pair[0], pair[1]); err == nil || !strings.Contains(err.Error(), "not commit ids") {
			t.Errorf("CommitContains(%q, %q) err = %v, want a refusal before any API call", pair[0], pair[1], err)
		}
	}
}
