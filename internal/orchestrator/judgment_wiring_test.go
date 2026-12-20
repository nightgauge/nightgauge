package orchestrator

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/cmd/discoveredwork"
	"github.com/nightgauge/nightgauge/internal/judgment"
	"github.com/nightgauge/nightgauge/internal/layout"
)

// stubJudgment is the provider: it records the bounded context of each call
// and answers leave_for_owner, which acts only through the attention store.
type stubJudgment struct {
	mu       sync.Mutex
	contexts []string
}

func (p *stubJudgment) Decide(_ context.Context, _ string, bounded string) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.contexts = append(p.contexts, bounded)
	return []byte(`{"decision":"leave_for_owner","rationale":"no record explains it","owner_question":"Retry?"}`), nil
}

func (p *stubJudgment) calls() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.contexts...)
}

// Serial: newAutonomousForCascadeTest calls t.Setenv to pin the breaker config.
func TestUnclassifiedFailureStartsOneBoundedJudgment(t *testing.T) {
	as := newAutonomousForCascadeTest(t, 99, time.Hour)
	as.workspaceRoot = newAttentionProducerScheduler(t).workspaceRoot
	as.attention = newAttentionStore(as.workspaceRoot)
	p := &stubJudgment{}
	as.SetJudgment(p)

	as.onPipelineComplete("octocat/acme", 41, false, false, "", "exit status 1: something new", false)
	as.drainBackground()
	// A second unclassified failure of the same issue is not a second
	// model call: judgment is bounded per issue.
	as.onPipelineComplete("octocat/acme", 41, false, false, "", "exit status 1: something new again", false)
	as.drainBackground()

	calls := p.calls()
	if len(calls) != 1 {
		t.Fatalf("judgment calls = %d, want 1 across two failures of one issue", len(calls))
	}
	if !strings.Contains(calls[0], string(judgment.EventUnclassifiedFailure)) ||
		!strings.Contains(calls[0], "something new") || len(calls[0]) > judgment.MaxContextBytes {
		t.Errorf("context does not carry the event and its detail within the cap:\n%s", calls[0])
	}

	// The decision record is written, and leave_for_owner raised an owner card.
	dir, err := layout.PipelineStateDir(as.workspaceRoot)
	if err != nil {
		t.Fatal(err)
	}
	recs, _ := filepath.Glob(filepath.Join(dir, JudgmentRecordDir, "*.json"))
	if len(recs) != 1 {
		t.Errorf("decision records = %v, want one", recs)
	}
	cards, err := as.attention.List(attention.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range cards {
		found = found || c.Producer == producerJudgmentOwner
	}
	if !found {
		t.Error("leave_for_owner raised no owner card")
	}
}

// Serial: newAutonomousForCascadeTest calls t.Setenv to pin the breaker config.
func TestClassifiedFailureStartsNoJudgment(t *testing.T) {
	as := newAutonomousForCascadeTest(t, 99, time.Hour)
	p := &stubJudgment{}
	as.SetJudgment(p)
	as.onPipelineComplete("octocat/acme", 41, false, false, "build_failed", "go build: undefined", false)
	as.drainBackground()
	if n := len(p.calls()); n != 0 {
		t.Errorf("judgment calls = %d for a classified failure, want 0", n)
	}
}

// Serial: newAutonomousForCascadeTest calls t.Setenv to pin the breaker config.
func TestPartialDeliveryStreakStartsJudgmentAtThree(t *testing.T) {
	as := newAutonomousForCascadeTest(t, 99, time.Hour)
	as.workspaceRoot = newAttentionProducerScheduler(t).workspaceRoot
	p := &stubJudgment{}
	as.SetJudgment(p)

	as.notePartialDelivery("octocat/acme", 9, 101)
	as.notePartialDelivery("octocat/acme", 9, 101) // the same delivery counts once
	as.notePartialDelivery("octocat/acme", 9, 102)
	as.drainBackground()
	if n := len(p.calls()); n != 0 {
		t.Fatalf("judgment started after two deliveries (%d calls)", n)
	}
	as.notePartialDelivery("octocat/acme", 9, 103)
	as.drainBackground()
	calls := p.calls()
	if len(calls) != 1 || !strings.Contains(calls[0], string(judgment.EventPartialDeliveryStreak)) {
		t.Fatalf("calls = %d, want one partial_delivery_streak judgment", len(calls))
	}

	// A full delivery ends the streak.
	as.notePartialDelivery("octocat/acme", 9, 0)
	as.mu.Lock()
	_, still := as.state.PartialDeliveryStreaks["octocat/acme#9"]
	as.mu.Unlock()
	if still {
		t.Error("a re-admit with no pending remainder must end the streak")
	}
}

// Serial: newAutonomousForCascadeTest calls t.Setenv to pin the breaker config.
func TestJudgmentDisabledWithoutAProvider(t *testing.T) {
	as := newAutonomousForCascadeTest(t, 99, time.Hour)
	as.onPipelineComplete("octocat/acme", 41, false, false, "", "exit status 1", false)
	as.drainBackground()
	if as.judgment != nil {
		t.Error("no provider must mean no stage")
	}
}

func TestJudgmentStoreRoundTrip(t *testing.T) {
	t.Parallel()
	root := newAttentionProducerScheduler(t).workspaceRoot
	s := judgmentStore{rootFor: func(string) string { return root }}
	e := judgment.Event{Kind: judgment.EventReviewCap, Repo: "octocat/acme", Issue: 3}
	if ok, _ := s.Exists(e); ok {
		t.Fatal("empty store reports a record")
	}
	if err := s.Write(e, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Exists(e); !ok || err != nil {
		t.Error("written record not found")
	}
	dir, _ := layout.PipelineStateDir(root)
	if _, err := os.Stat(filepath.Join(dir, JudgmentRecordDir, e.Key()+".json")); err != nil {
		t.Error(err)
	}
	// A root that cannot hold records is an error, never "not decided".
	bad := judgmentStore{rootFor: func(string) string { return t.TempDir() }}
	if _, err := bad.Exists(e); err == nil {
		t.Error("an unresolvable store must report an error")
	}
}

// TestJudgmentReleaseWithSteerActsThroughTheOperatorPath drives the production
// action: the steer is pinned where the next run reads it, the issue's
// failures are cleared, and nothing beyond that issue is touched.
func TestJudgmentReleaseWithSteerActsThroughTheOperatorPath(t *testing.T) {
	t.Parallel()
	as := newAttentionProducerScheduler(t)
	as.mu.Lock()
	as.state.Status = "running"
	as.state.LifetimeIssueFailures = map[string]int{"octocat/acme#7": 2, "octocat/acme#8": 3}
	as.state.PausedRepos = map[string]*RepoPauseRecord{"octocat/acme": {Repo: "octocat/acme", Reason: "failed"}}
	as.mu.Unlock()

	e := judgment.Event{Kind: judgment.EventUnclassifiedFailure, Repo: "octocat/acme", Issue: 7, Stage: "feature-dev"}
	if err := (judgmentActions{as: as}).ReleaseWithSteer(context.Background(), e, "use the v2 client"); err != nil {
		t.Fatalf("ReleaseWithSteer: %v", err)
	}
	dir, _ := layout.PipelineStateDir(as.workspaceRoot)
	data, err := os.ReadFile(filepath.Join(dir, "feedback-7.json"))
	if err != nil || !strings.Contains(string(data), judgmentSteerPrefix+"use the v2 client") {
		t.Errorf("steer not pinned for the next run (%v): %s", err, data)
	}
	as.mu.Lock()
	failures, other, paused := as.state.LifetimeIssueFailures["octocat/acme#7"],
		as.state.LifetimeIssueFailures["octocat/acme#8"], repoPaused(as.state, "octocat/acme")
	as.mu.Unlock()
	if failures != 0 || other != 3 || !paused {
		t.Errorf("failures = %d other = %d paused = %v: only the event's issue is cleared; the repository halt and other issues stay for a human",
			failures, other, paused)
	}
}

func TestJudgmentFileDefectAppendsDiscoveredWork(t *testing.T) {
	t.Parallel()
	as := newAttentionProducerScheduler(t)
	e := judgment.Event{Kind: judgment.EventUnclassifiedFailure, Repo: "octocat/acme", Issue: 7, Detail: "exit 1"}
	d := judgment.Defect{Title: "gate flakes on cold cache", Body: strings.Repeat("b", 3*judgmentEvidenceMax),
		Type: "bug", Priority: "high", Size: "S"}
	filer := &recordingDefectFiler{issue: 88}
	as.SetDefectFiler(filer)
	filed, err := (judgmentActions{as: as}).FileDefect(context.Background(), e, d, "three runs, one cause")
	if err != nil || filed != 88 {
		t.Fatalf("FileDefect = %d, %v, want the filer's issue", filed, err)
	}
	dir, _ := layout.PipelineStateDir(as.workspaceRoot)
	capture, err := discoveredwork.Load(dir, 7)
	if err == nil && capture != nil && len(capture.Records) == 1 &&
		(filer.id != capture.Records[0].ID || filer.repo != e.Repo || filer.root != as.workspaceRoot) {
		t.Errorf("filer got %+v, want this record in this repository's root", filer)
	}
	if err != nil || capture == nil || len(capture.Records) != 1 {
		t.Fatalf("discovered work = %+v (%v), want one record", capture, err)
	}
	r := capture.Records[0]
	if r.Summary != d.Title || r.SourceStage != judgmentSourceStage || r.SuggestedType != "bug" ||
		r.SuggestedPriority != "high" || r.SuggestedSize != "S" || len(r.Evidence) != 3 {
		t.Errorf("record = %+v", r)
	}
	for _, ev := range r.Evidence {
		if n := len([]rune(ev)); n > judgmentEvidenceMax {
			t.Errorf("evidence line of %d runes exceeds %d", n, judgmentEvidenceMax)
		}
	}
}

func TestJudgmentFoldDefectNeedsAScheduler(t *testing.T) {
	t.Parallel()
	as := newAttentionProducerScheduler(t)
	as.scheduler = nil
	err := (judgmentActions{as: as}).FoldDefect(context.Background(), judgment.Event{Repo: "octocat/acme", Issue: 7}, 12, "seen again")
	if err == nil {
		t.Error("FoldDefect with no scheduler must fail, so the decision becomes an owner card")
	}
}

func TestJudgmentFoldDefectCommentsOnTheTarget(t *testing.T) {
	t.Parallel()
	as := newAttentionProducerScheduler(t)
	var posted []string
	as.scheduler = &Scheduler{issueCommentPost: func(_ context.Context, repo string, issue int, body string) error {
		posted = append(posted, fmt.Sprintf("%s#%d:%s", repo, issue, body))
		return nil
	}}
	e := judgment.Event{Kind: judgment.EventReviewCap, Repo: "octocat/acme", Issue: 7, Instance: "x"}
	if err := (judgmentActions{as: as}).FoldDefect(context.Background(), e, 12, "seen again"); err != nil {
		t.Fatal(err)
	}
	if len(posted) != 1 || !strings.HasPrefix(posted[0], "octocat/acme#12:```text\nseen again\n```") || !strings.Contains(posted[0], e.Key()) {
		t.Errorf("posted = %v", posted)
	}
}

type recordingDefectFiler struct {
	issue          int
	root, repo, id string
}

func (f *recordingDefectFiler) FileDefect(_ context.Context, root, repo string, _ int, id string) (int, error) {
	f.root, f.repo, f.id = root, repo, id
	return f.issue, nil
}

// BEHAVIOURAL RED-PROOF: report acted after the append alone and this passes
// the decision off as done.
func TestJudgmentFileDefectWithoutAFilerGoesToTheOwner(t *testing.T) {
	t.Parallel()
	as := newAttentionProducerScheduler(t)
	e := judgment.Event{Kind: judgment.EventReviewCap, Repo: "octocat/acme", Issue: 7}
	d := judgment.Defect{Title: "t", Body: "b", Type: "bug", Priority: "low", Size: "S"}
	if n, err := (judgmentActions{as: as}).FileDefect(context.Background(), e, d, "why"); err == nil || n != 0 {
		t.Fatalf("FileDefect = %d, %v with nothing that can file", n, err)
	}
}

// Model text posted as a trusted author is inert (ADR-016).
//
// BEHAVIOURAL RED-PROOF: post the note with only HTML comments escaped and
// each payload survives.
func TestJudgmentPostedTextIsInert(t *testing.T) {
	t.Parallel()
	secret := "ghp_" + strings.Repeat("a1B2", 9)
	note := "@dependabot rebase\n/merge now\n  /approve\nping @octocat\n<!-- nightgauge:partial-delivery -->\n```\ntoken " + secret
	as := newAttentionProducerScheduler(t)
	var body string
	as.scheduler = &Scheduler{issueCommentPost: func(_ context.Context, _ string, _ int, b string) error {
		body = b
		return nil
	}}
	e := judgment.Event{Kind: judgment.EventReviewCap, Repo: "octocat/acme", Issue: 7}
	if err := (judgmentActions{as: as}).FoldDefect(context.Background(), e, 12, note); err != nil {
		t.Fatal(err)
	}
	as.scheduler = nil // the fold's stub has no run roots to resolve
	as.SetDefectFiler(&recordingDefectFiler{issue: 9})
	d := judgment.Defect{Title: "@dependabot rebase " + secret, Body: note, Type: "bug", Priority: "low", Size: "S"}
	if _, err := (judgmentActions{as: as}).FileDefect(context.Background(), e, d, note); err != nil {
		t.Fatal(err)
	}
	dir, err := layout.PipelineStateDir(as.workspaceRoot)
	if err != nil {
		t.Fatal(err)
	}
	capture, err := discoveredwork.Load(dir, 7)
	if err != nil || capture == nil || len(capture.Records) != 1 {
		t.Fatalf("capture = %+v, %v", capture, err)
	}
	filed := capture.Records[0].Summary + "\n" + strings.Join(capture.Records[0].Evidence, "\n")
	for name, text := range map[string]string{"comment": body, "issue": filed} {
		for _, live := range []string{secret, "@dependabot", "@octocat", "\n/merge", "  /approve", "<!-- nightgauge:partial-delivery"} {
			if strings.Contains(text, live) {
				t.Errorf("%s carries %q live", name, live)
			}
		}
	}
	if strings.Count(body, "```") != 2 {
		t.Errorf("the note closed its fence: %q", body)
	}
}
