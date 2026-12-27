package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/nightgauge/nightgauge/internal/cmd/followup"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	pmstages "github.com/nightgauge/nightgauge/internal/orchestrator/stages"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/pkg/types"
)

// behindForge is a PR that stays BEHIND for the first behindFor updates, then
// turns CLEAN. onUpdate, when set, runs after each accepted update.
type behindForge struct {
	behindFor int
	updates   int
	merged    bool
	pending   bool // the updated head's CI never finishes
	onUpdate  func()
}

func (f *behindForge) View(context.Context, int) (pmstages.PRViewSnapshot, error) {
	snap := pmstages.PRViewSnapshot{State: "OPEN", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", Repo: "owner/repo",
		HeadOID: fmt.Sprintf("head-%d", f.updates), StatusCheckRollup: []pmstages.PRStatusCheckRow{{Name: "ci", Conclusion: "SUCCESS"}}}
	switch {
	case f.merged:
		snap.State = "MERGED"
	case f.pending && f.updates > 0:
		snap.MergeStateStatus = "BLOCKED"
		snap.StatusCheckRollup[0].Conclusion = ""
	case f.updates < f.behindFor:
		snap.MergeStateStatus = "BEHIND"
	}
	return snap, nil
}

func (f *behindForge) Merge(context.Context, int) error { f.merged = true; return nil }

func (f *behindForge) UpdatePRBranch(context.Context, string, string, int, string) error {
	f.updates++
	if f.onUpdate != nil {
		f.onUpdate()
	}
	return nil
}

// behindHandback is handbackFixture with the real deterministic runner over f.
func behindHandback(t *testing.T, f *behindForge) (*Scheduler, *fixPushingSkill, *state.RuntimeState, string) {
	t.Helper()
	s, skill, _, rs, root := handbackFixture(t, true, merged)
	if err := os.WriteFile(filepath.Join(layouttest.PipelineDir(t, root), "pr-42.json"),
		[]byte(`{"pr_number":7,"pr_url":"https://github.com/owner/repo/pull/7"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	runner := pmstages.NewDeterministicRunnerWithClient(f)
	runner.SetBranchUpdater(f)
	s.WithPRMergeRunner(runner)
	s.prAutoFixMaxAttempts = 3
	return s, skill, rs, root
}

var behindItem = types.BoardItem{Number: 42, Repo: "owner/repo"}

func TestPRMergeHandback_BehindIsUpdatedAndMerged(t *testing.T) {
	t.Parallel()

	f := &behindForge{behindFor: 2}
	s, skill, rs, root := behindHandback(t, f)
	synctest.Test(t, func(t *testing.T) {
		res, err := s.runPRMergeSkillWithFixHandback(t.Context(), StageRunParams{Stage: state.StagePRMerge}, rs, behindItem, root)
		if err != nil || res.ExitCode != 0 || !f.merged {
			t.Fatalf("exit=%d err=%v merged=%v, want merged", res.ExitCode, err, f.merged)
		}
	})
	if f.updates != 2 || skill.calls != 1 {
		t.Errorf("updates=%d skill sessions=%d, want 2 and 1", f.updates, skill.calls)
	}
}

// The first pass and the hand-back are one stage run: they share three updates,
// and running out is not an exhausted auto-fix.
func TestPRMergeHandback_LimitSpansBothPasses(t *testing.T) {
	t.Parallel()

	f := &behindForge{behindFor: 100}
	s, skill, rs, root := behindHandback(t, f)
	synctest.Test(t, func(t *testing.T) {
		ctx := pmstages.WithBranchUpdateBudget(t.Context(), 0)
		if ok, _, _, _ := s.tryDeterministicPRMerge(ctx, state.StagePRMerge, rs, behindItem, root); ok {
			t.Fatal("merged a PR that never stops being BEHIND")
		}
		_, err := s.runPRMergeSkillWithFixHandback(ctx, StageRunParams{Stage: state.StagePRMerge}, rs, behindItem, root)
		if err == nil || !strings.HasPrefix(err.Error(), pmstages.ReasonBaseKeptMoving) {
			t.Fatalf("err = %v, want the bare base-kept-moving reason", err)
		}
	})
	if f.updates != 3 || skill.calls != 1 {
		t.Errorf("updates=%d skill sessions=%d, want 3 and 1", f.updates, skill.calls)
	}
}

func TestPRMergeHandback_OperatorStopDuringWaitAfterUpdate(t *testing.T) {
	t.Parallel()

	f := &behindForge{behindFor: 1, pending: true}
	s, _, rs, root := behindHandback(t, f)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		type outcome struct {
			res *StageRunResult
			err error
		}
		updated := make(chan struct{})
		f.onUpdate = func() { close(updated) }
		done := make(chan outcome, 1)
		go func() {
			res, err := s.runPRMergeSkillWithFixHandback(ctx, StageRunParams{Stage: state.StagePRMerge}, rs, behindItem, root)
			done <- outcome{res, err}
		}()
		<-updated
		cancel(ErrOperatorStop)
		got := <-done
		if got.err != nil || !got.res.Cancelled {
			t.Fatalf("Cancelled=%v err=%v, want cancelled and no error", got.res.Cancelled, got.err)
		}
	})
	if f.merged {
		t.Error("merged after an operator stop")
	}
}

// budgetProbe punts, then merges, and records whether each pass's context
// already carried the stage run's branch-update count.
type budgetProbe struct{ carried []bool }

func (p *budgetProbe) Run(ctx context.Context, _ int, _, _ string) (pmstages.PRMergeResult, error) {
	p.carried = append(p.carried, pmstages.WithBranchUpdateBudget(ctx, 0) == ctx)
	if len(p.carried) == 1 {
		return failedCI, nil
	}
	return merged, nil
}

// fixPushingPipelineRunner is runIDCapturingRunner whose pr-merge session also
// leaves the fix-pushed marker.
type fixPushingPipelineRunner struct {
	*runIDCapturingRunner
	marker string
}

func (r *fixPushingPipelineRunner) RunStage(ctx context.Context, p StageRunParams) (*StageRunResult, error) {
	if p.Stage == state.StagePRMerge {
		if err := os.WriteFile(r.marker, []byte(`{"result":"fix-pushed","pr_number":7}`), 0o644); err != nil {
			return nil, err
		}
	}
	return r.runIDCapturingRunner.RunStage(ctx, p)
}

// The dispatch loop, not the runner, starts the count: without it each pass
// would get three updates of its own.
//
// Serial: sets the environment (via isolateRoutingEnv).
func TestRunPipeline_PRMergePassesShareOneUpdateCount(t *testing.T) {
	isolateRoutingEnv(t)
	root := gitWorkspace(t)
	stubReconcileGh(t, func(context.Context, ...string) ([]byte, error) { return []byte(`{"state":"OPEN"}`), nil })
	runner := &fixPushingPipelineRunner{runIDCapturingRunner: &runIDCapturingRunner{},
		marker: filepath.Join(layouttest.PipelineDir(t, root), "pr-merge-fix-994362.json")}
	s := newRunIdentityTestScheduler(t, root, runner)
	probe := &budgetProbe{}
	s.WithPRMergeRunner(probe)

	s.runPipeline(context.Background(), boundaryItem(994362))

	if len(probe.carried) != 2 || !probe.carried[0] || !probe.carried[1] {
		t.Errorf("passes carrying the count = %v, want two, both true", probe.carried)
	}
}

// The scheduler's runner updates with the PR repository's own client, falls
// back to the scheduler's, and reports a missing or failing one.
func TestNewPRMergeRunner_UpdaterClient(t *testing.T) {
	t.Parallel()

	client := func(hits *int) *gh.Client {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if r.Method == http.MethodPut && r.URL.Path == "/repos/acme/web/pulls/7/update-branch" &&
				string(body) == `{"expected_head_sha":"abc123"}` {
				*hits++
			}
			w.WriteHeader(http.StatusAccepted)
		}))
		t.Cleanup(srv.Close)
		return gh.NewClientWithURL("t", srv.URL)
	}
	var own, scoped int
	ownClient, scopedClient := client(&own), client(&scoped)
	resolveTo := func(c *gh.Client, err error) followup.ClientResolver {
		return func(context.Context, string, string) (*gh.Client, error) { return c, err }
	}
	for _, tc := range []struct {
		name        string
		client      *gh.Client
		resolve     followup.ClientResolver
		own, scoped int
		wantErr     string
	}{
		{"repository client", ownClient, resolveTo(scopedClient, nil), 0, 1, ""},
		{"no repository client", ownClient, resolveTo(nil, nil), 1, 0, ""},
		{"no resolver", ownClient, nil, 1, 0, ""},
		{"resolver fails", ownClient, resolveTo(nil, errors.New("no token")), 0, 0, "no token"},
		{"no client at all", nil, resolveTo(nil, nil), 0, 0, "no GitHub client"},
	} {
		own, scoped = 0, 0
		updater := newPRMergeRunner(tc.client, nil, tc.resolve).BranchUpdater()
		if updater == nil {
			t.Fatalf("%s: the scheduler's runner has no branch updater", tc.name)
		}
		err := updater.UpdatePRBranch(t.Context(), "acme", "web", 7, "abc123")
		if (tc.wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.wantErr)
		}
		if own != tc.own || scoped != tc.scoped {
			t.Errorf("%s: calls own=%d scoped=%d, want %d/%d", tc.name, own, scoped, tc.own, tc.scoped)
		}
	}
}
