package orchestrator

// The run records a judgment decides over (#3477 Part D): the failed stage's
// result, the partial-delivery comments behind a streak, and the findings
// standing at a review cap. They are read on the judgment's own goroutine,
// never under as.mu. A record that cannot be read says so, so the model never
// takes "not read" for "nothing there".

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/credshape"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/hooks"
	"github.com/nightgauge/nightgauge/internal/judgment"
	"github.com/nightgauge/nightgauge/internal/review"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/internal/trust"
)

// Judgment record names: the section titles the model reads.
const (
	recordFailedStage     = "Run record: failed stage"
	recordOutputTail      = "Run record: output tail"
	recordPartialDelivery = "Run record: partial deliveries"
	recordStandingReview  = "Run record: findings standing at the review cap"
)

const (
	// judgmentHistoryDays is how many daily history files the failure lookup
	// reads: the run being judged ended moments ago.
	judgmentHistoryDays = 2
	// judgmentTailMax keeps the end of an output tail, where the cause is,
	// inside its share of the context.
	judgmentTailMax = 3000
)

// judgmentSource is where one event's records come from, captured while the
// completion still knows the run.
type judgmentSource struct {
	// run is the runtime of a run this process dispatched. Its history record
	// is written only after the completion hook returns, so the hook's own
	// runtime is that run's record. nil on the IPC path, where
	// pipeline.notifyComplete writes history before autonomous.complete runs.
	run *state.RuntimeState
	// startedAt is when the completing run was admitted, "" when unknown. An
	// older history record is an earlier run's.
	startedAt string
}

func notRead(name, why string) []judgment.Record {
	return []judgment.Record{{Name: name, Text: "not read: " + why}}
}

// judgmentRecords reads e's records. It never returns none.
func (as *AutonomousScheduler) judgmentRecords(ctx context.Context, e judgment.Event, src judgmentSource) []judgment.Record {
	switch e.Kind {
	case judgment.EventUnclassifiedFailure:
		return as.failureRecords(e, src)
	case judgment.EventPartialDeliveryStreak:
		return as.partialDeliveryRecords(ctx, e)
	case judgment.EventReviewCap:
		return as.reviewCapRecords(e)
	}
	return notRead("Run record", fmt.Sprintf("no records are defined for %s", e.Kind))
}

func (as *AutonomousScheduler) failureRecords(e judgment.Event, src judgmentSource) []judgment.Record {
	if src.run != nil {
		return runtimeFailureRecords(src.run.Snapshot())
	}
	all, err := state.NewHistoryWriter(as.steerRootFor(e.Repo)).ReadRecentV2(0, judgmentHistoryDays)
	if err != nil {
		return notRead(recordFailedStage, err.Error())
	}
	var newest *state.V2RunRecord
	for i := range all {
		if all[i].IssueNumber == e.Issue && strings.EqualFold(all[i].Repo, e.Repo) {
			newest = &all[i] // chronological, so the last match is the newest
		}
	}
	if newest == nil {
		return notRead(recordFailedStage, "the run history has no record of this issue")
	}
	if src.startedAt != "" {
		started, serr := time.Parse(time.RFC3339, src.startedAt)
		recorded, rerr := time.Parse(time.RFC3339, newest.RecordedAt)
		if serr == nil && (rerr != nil || recorded.Before(started.Truncate(time.Second))) {
			return notRead(recordFailedStage, "the newest history record is from an earlier run")
		}
	}
	return historyFailureRecords(*newest)
}

// runtimeFailureRecords renders a run this process just finished.
func runtimeFailureRecords(snap *state.RuntimeState) []judgment.Record {
	stage := string(snap.Stage)
	if stage == "" {
		return notRead(recordFailedStage, "the run ended before any stage")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "run: %s\nstage: %s\nstatus: failed\nerror: %s\n", orNone(snap.RunID), stage, orNone(snap.StageErrors[stage]))
	writeGateResults(&b, snap.StageGateResults[stage])
	return withOutputTail(b.String(), snap.StageOutputTails[stage])
}

// historyFailureRecords renders a run from its history record.
func historyFailureRecords(r state.V2RunRecord) []judgment.Record {
	stage := r.FailureStage
	if stage == "" {
		var failed []string
		for name, s := range r.Stages {
			if s.Status == "failed" || s.Error != "" {
				failed = append(failed, name)
			}
		}
		sort.Strings(failed)
		if len(failed) > 0 {
			stage = failed[0]
		}
	}
	s := r.Stages[stage]
	var b strings.Builder
	fmt.Fprintf(&b, "run: %s\noutcome: %s\nstage: %s\nstatus: %s\nerror: %s\nterminal detail: %s\n",
		orNone(r.RunID), orNone(r.Outcome), orNone(stage), orNone(s.Status), orNone(s.Error), orNone(r.TerminalFailureDetail))
	writeGateResults(&b, s.GateResults)
	return withOutputTail(b.String(), s.LastOutputLines)
}

func writeGateResults(b *strings.Builder, results []state.StageGateResult) {
	for _, g := range results {
		verdict := "failed"
		if g.Passed {
			verdict = "passed"
		}
		fmt.Fprintf(b, "gate %s %s: %s\n", g.GateName, verdict, g.Reason)
		for _, ev := range g.Evidence {
			fmt.Fprintf(b, "  evidence: %s\n", ev)
		}
	}
}

func withOutputTail(result, tail string) []judgment.Record {
	out := []judgment.Record{{Name: recordFailedStage, Text: result}}
	if tail == "" {
		return append(out, judgment.Record{Name: recordOutputTail, Text: "not read: none was recorded"})
	}
	// Redacted before the cut: half a credential no longer has its shape.
	tail = credshape.RedactEgress(tail)
	if r := []rune(tail); len(r) > judgmentTailMax {
		tail = string(r[len(r)-judgmentTailMax:])
	}
	return append(out, judgment.Record{Name: recordOutputTail, Text: tail})
}

func orNone(s string) string {
	if s == "" {
		return "(none recorded)"
	}
	return s
}

// partialDeliveryRecords is the streak's last partial-delivery comments, read
// through the trust gate: an untrusted comment never reaches the model.
func (as *AutonomousScheduler) partialDeliveryRecords(ctx context.Context, e judgment.Event) []judgment.Record {
	comments, err := as.trustedIssueComments(ctx, e.Repo, e.Issue)
	if err != nil {
		return notRead(recordPartialDelivery, err.Error())
	}
	var markers []trust.Comment
	for _, c := range comments {
		if _, _, ok := hooks.ParsePartialDeliveryComment(c.Body); ok {
			markers = append(markers, c)
		}
	}
	if len(markers) == 0 {
		return notRead(recordPartialDelivery, "the issue has no trusted partial-delivery comment")
	}
	sort.SliceStable(markers, func(i, j int) bool { return markers[i].CreatedAt.Before(markers[j].CreatedAt) })
	if n := len(markers) - judgment.PartialDeliveryStreak; n > 0 {
		markers = markers[n:]
	}
	out := make([]judgment.Record, 0, len(markers))
	for _, c := range markers {
		pr, _, _ := hooks.ParsePartialDeliveryComment(c.Body)
		out = append(out, judgment.Record{
			Name: fmt.Sprintf("Run record: partial delivery through PR #%d, %s", pr, c.CreatedAt.UTC().Format(time.RFC3339)),
			Text: c.Body,
		})
	}
	return out
}

// trustedIssueComments reads repo#issue's comments through the scheduler's
// trust gate, the one a partial re-run reads its remainder through.
func (as *AutonomousScheduler) trustedIssueComments(ctx context.Context, repo string, issue int) ([]trust.Comment, error) {
	if as.judgmentComments != nil {
		return as.judgmentComments(ctx, repo, issue)
	}
	s := as.scheduler
	if s == nil || s.trustGate == nil {
		return nil, fmt.Errorf("no trust gate to read comments through")
	}
	owner, name := splitRepo(repo)
	client, err := s.repoClient(ctx, owner, name)
	if err != nil {
		return nil, err
	}
	reader := hooks.NewPartialDeliveryReaderFromGate(s.trustGate.Fresh(), gh.NewIssueService(client))
	return reader.TrustedComments(ctx, owner, name, issue)
}

// reviewCapRecords is the findings standing at the issue's newest cap.
func (as *AutonomousScheduler) reviewCapRecords(e judgment.Event) []judgment.Record {
	rec, err := review.LatestCap(as.steerRootFor(e.Repo), e.Issue)
	if err != nil {
		return notRead(recordStandingReview, err.Error())
	}
	if rec == nil {
		return notRead(recordStandingReview, "the ledger has no cap record for this issue")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "tree: %s\nsummary: %s\n", orNone(rec.Tree), orNone(rec.Outcome.Summary))
	if len(rec.Outcome.Fix) == 0 {
		b.WriteString("the cap record lists no standing finding\n")
	}
	for i, f := range rec.Outcome.Fix {
		at := f.File
		if f.Line != nil {
			at = fmt.Sprintf("%s:%d", f.File, *f.Line)
		}
		fmt.Fprintf(&b, "%d. [%s] %s: %s\n", i+1, f.Severity, at, f.Claim)
		if f.Fix != "" {
			fmt.Fprintf(&b, "   fix: %s\n", f.Fix)
		}
	}
	return []judgment.Record{{Name: recordStandingReview, Text: b.String()}}
}
