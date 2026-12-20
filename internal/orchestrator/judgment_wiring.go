package orchestrator

// Judgment wiring (#3477 Part D): the scheduler's three judgment triggers and
// the existing commands a decision acts through. internal/judgment owns the
// bounded context, the decision record and its validation; the model call is
// a provider the binary injects with SetJudgment.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/cmd/discoveredwork"
	"github.com/nightgauge/nightgauge/internal/credshape"
	"github.com/nightgauge/nightgauge/internal/filing"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/judgment"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/supervisorlog"
	"github.com/nightgauge/nightgauge/pkg/types"
)

// producerJudgmentOwner names the card for a decision only the owner can make.
const producerJudgmentOwner = "judgment-owner"

// JudgmentRecordDir is the decision records' directory under the workspace's
// pipeline state directory.
const JudgmentRecordDir = "judgment"

// Judgment action bounds.
const (
	// judgmentSummaryMax is discovered-work's summary limit.
	judgmentSummaryMax = 200
	// judgmentEvidenceMax is discovered-work's per-line evidence limit.
	judgmentEvidenceMax = 2000
	// judgmentOwnerCardTTL is how long an owner card stays before it expires.
	judgmentOwnerCardTTL = 14 * 24 * time.Hour
	// judgmentSourceStage marks discovered work the judgment stage recorded.
	judgmentSourceStage = "producer:judgment"
	// judgmentSteerPrefix marks a steer the judgment stage wrote, so the next
	// run and an audit can tell it from an operator's.
	judgmentSteerPrefix = "[judgment] "
)

// PartialStreak tracks one issue's consecutive partial deliveries.
type PartialStreak struct {
	// LastPR is the partial PR last counted, so one delivery counts once.
	LastPR int `json:"lastPr"`
	Count  int `json:"count"`
}

// DefectFiler turns one discovered-work record into an issue through the
// follow-up materializer. The binary injects it.
type DefectFiler interface {
	// FileDefect returns the issue the record became: created, folded into or
	// already open. Any other outcome is an error.
	FileDefect(ctx context.Context, root, repo string, issue int, recordID string) (filed int, err error)
}

// SetDefectFiler installs the file_defect action's filer. Without one a
// file_defect goes to the owner.
func (as *AutonomousScheduler) SetDefectFiler(f DefectFiler) {
	as.mu.Lock()
	defer as.mu.Unlock()
	as.defectFiler = f
}

// SetJudgment installs the judgment provider. nil disables judgment: the
// events stay with the cards that already name them.
func (as *AutonomousScheduler) SetJudgment(p judgment.Provider) {
	as.mu.Lock()
	defer as.mu.Unlock()
	if p == nil {
		as.judgment = nil
		return
	}
	as.judgment = &judgment.Stage{
		Provider: p,
		Actions:  judgmentActions{as: as},
		Store:    judgmentStore{rootFor: as.steerRootFor},
	}
}

// dispatchJudgmentLocked hands e to the judgment stage on a tracked goroutine.
// The caller holds as.mu: this reads only the stage pointer, and the
// goroutine takes nothing the caller holds. src says where e's records are.
func (as *AutonomousScheduler) dispatchJudgmentLocked(e judgment.Event, src judgmentSource) {
	stage := as.judgment
	if stage == nil {
		return
	}
	as.goTracked(func(ctx context.Context) {
		// Handle checks this again under its own lock; asking first saves the
		// forge and history reads of an event that was already decided.
		if decided, err := stage.Store.Exists(e); err == nil && decided {
			return
		}
		issue := as.judgmentIssue(ctx, e.Repo, e.Issue)
		records := as.judgmentRecords(ctx, e, src)
		rec, err := stage.Handle(ctx, e, records, issue)
		switch {
		case errors.Is(err, judgment.ErrAlreadyDecided):
		case err != nil:
			log.Printf("judgment: %s: %v", e.Key(), err)
		default:
			log.Printf("judgment: %s → %s (%d context bytes)", e.Key(), rec.Outcome, rec.ContextBytes)
			as.NoteSupervisor(supervisorlog.KindJudgment, judgmentNote(rec))
		}
	})
}

// judgmentNote is a decision's log line. It holds no model text: the decision
// is named only once it validated as one of the closed set.
func judgmentNote(rec judgment.DecisionRecord) string {
	decision := "none"
	if rec.Answer != nil && rec.Outcome != judgment.OutcomeInvalid {
		decision = rec.Answer.Decision
	}
	return fmt.Sprintf("%s on %s#%d: %s (%s)", rec.Event.Kind, rec.Event.Repo, rec.Event.Issue, decision, rec.Outcome)
}

// judgmentIssue reads the issue's title and body, then asks the eligibility
// gate about the issue as it is now: the body may have been edited since the
// run was admitted, and issue text nobody vouches for never reaches a model
// (standards/security.md). The gate is asked after the read, so an edit
// between the two voids the approval it would need. A failed read or a refusal
// yields an unread issue: the event and records still go to the model.
func (as *AutonomousScheduler) judgmentIssue(ctx context.Context, repo string, issue int) judgment.Issue {
	iss, err := as.readJudgmentIssue(ctx, repo, issue)
	if err != nil {
		log.Printf("judgment: %s#%d: issue not read, deciding without it: %v", repo, issue, err)
		return judgment.Issue{Title: fmt.Sprintf("(issue not read: %v)", err)}
	}
	owner, name := splitRepo(repo)
	if d := as.eligibility().Eligibility(ctx, owner, name, issue); !d.Eligible {
		log.Printf("judgment: %s#%d: issue text withheld, deciding without it: %s", repo, issue, d.Reason)
		return judgment.Issue{Title: "(issue not read: nobody with write access vouches for its current text)"}
	}
	return judgment.Issue{Title: iss.Title, Body: iss.Body}
}

// readJudgmentIssue reads repo#issue from the forge.
func (as *AutonomousScheduler) readJudgmentIssue(ctx context.Context, repo string, issue int) (*types.Issue, error) {
	if as.judgmentIssueRead != nil {
		return as.judgmentIssueRead(ctx, repo, issue)
	}
	if as.scheduler == nil {
		return nil, errors.New("no scheduler")
	}
	owner, name := splitRepo(repo)
	client, err := as.scheduler.repoClient(ctx, owner, name)
	if err != nil {
		return nil, err
	}
	iss, err := gh.NewIssueService(client).GetIssue(ctx, owner, name, issue)
	if err != nil {
		return nil, err
	}
	if iss == nil {
		return nil, errors.New("no such issue")
	}
	return iss, nil
}

// notePartialDelivery counts a partial delivery of repo#issue through pr and
// starts a judgment event when the streak reaches judgment.PartialDeliveryStreak.
// pr == 0 means the issue was re-admitted with no pending remainder, which
// ends the streak. Caller must not hold as.mu.
func (as *AutonomousScheduler) notePartialDelivery(repo string, issue, pr int) {
	key := fmt.Sprintf("%s#%d", repo, issue)
	as.mu.Lock()
	defer as.mu.Unlock()
	if as.state == nil {
		return
	}
	if pr <= 0 {
		if _, ok := as.state.PartialDeliveryStreaks[key]; ok {
			delete(as.state.PartialDeliveryStreaks, key)
			as.persistStateLocked()
		}
		return
	}
	if as.state.PartialDeliveryStreaks == nil {
		as.state.PartialDeliveryStreaks = map[string]PartialStreak{}
	}
	st := as.state.PartialDeliveryStreaks[key]
	if st.LastPR == pr {
		return
	}
	st.LastPR, st.Count = pr, st.Count+1
	as.state.PartialDeliveryStreaks[key] = st
	as.persistStateLocked()
	if st.Count >= judgment.PartialDeliveryStreak {
		as.dispatchJudgmentLocked(judgment.Event{
			Kind: judgment.EventPartialDeliveryStreak, Repo: repo, Issue: issue,
			Instance: fmt.Sprintf("pr%d", pr),
			Detail:   fmt.Sprintf("%d consecutive partial deliveries; the latest is PR #%d and its remainder is still open", st.Count, pr),
		}, judgmentSource{})
	}
}

// judgmentActions acts on a decision through commands the daemon already has.
type judgmentActions struct{ as *AutonomousScheduler }

// ReleaseWithSteer pins the steer where the next run reads it (the operator
// steer path), clears this issue's failures and rescans. It is scoped to the
// event's issue: a repository halt and other issues' holds stay for a human,
// because a model decision about one issue is not a decision about them.
func (a judgmentActions) ReleaseWithSteer(_ context.Context, e judgment.Event, steer string) error {
	if err := WriteOperatorSteer(a.as.steerRootFor(e.Repo), e.Issue, judgmentSteerPrefix+steer, e.Stage); err != nil {
		return err
	}
	a.as.ClearIssueFailures(fmt.Sprintf("%s#%d", e.Repo, e.Issue))
	a.as.mu.Lock()
	halted := repoPaused(a.as.state, e.Repo)
	a.as.mu.Unlock()
	if halted {
		log.Printf("judgment: %s: released %s#%d; its repository stays halted for the operator", e.Key(), e.Repo, e.Issue)
	}
	select {
	case a.as.rescanCh <- struct{}{}:
	default:
	}
	return nil
}

// FileDefect records the defect as discovered work and runs the follow-up
// materializer for that one record now: the capture's own materialization
// runs only after a later successful merge of the issue, which a parked or
// never-retried failure does not get. It returns the issue the defect became.
func (a judgmentActions) FileDefect(ctx context.Context, e judgment.Event, d judgment.Defect, rationale string) (int, error) {
	a.as.mu.Lock()
	filer := a.as.defectFiler
	a.as.mu.Unlock()
	if filer == nil {
		return 0, errors.New("this daemon has no defect filer")
	}
	root := a.as.steerRootFor(e.Repo)
	dir, err := layout.PipelineStateDir(root)
	if err == nil {
		err = os.MkdirAll(dir, 0o700)
	}
	if err != nil {
		return 0, err
	}
	evidence := []string{
		clipOrNone(publishable(rationale), judgmentEvidenceMax),
		clipOrNone(publishable(d.Body), judgmentEvidenceMax),
	}
	if e.Detail != "" {
		evidence = append(evidence, clipOrNone(publishable("event: "+e.Detail), judgmentEvidenceMax))
	}
	rec, _, err := discoveredwork.Append(dir, discoveredwork.Record{
		Summary:              strings.TrimSpace(clipOrNone(publishable(d.Title), judgmentSummaryMax)),
		Evidence:             evidence,
		SourceStage:          judgmentSourceStage,
		IssueNumber:          e.Issue,
		SuggestedType:        d.Type,
		SuggestedPriority:    d.Priority,
		SuggestedSize:        d.Size,
		CandidateTargetFiles: []string{},
	}, time.Now())
	if err != nil {
		return 0, err
	}
	return filer.FileDefect(ctx, root, e.Repo, e.Issue, rec.ID)
}

// FoldDefect adds the note to the existing issue that covers the defect. The
// model names the target, so it must be an OPEN issue in the event's own
// repository; anything else fails, and the failure becomes an owner card.
func (a judgmentActions) FoldDefect(ctx context.Context, e judgment.Event, target int, note string) error {
	s := a.as.scheduler
	if s == nil {
		return errors.New("no scheduler to comment through")
	}
	if s.issueCommentPost == nil {
		owner, name := splitRepo(e.Repo)
		client, err := s.repoClient(ctx, owner, name)
		if err != nil {
			return err
		}
		iss, err := gh.NewIssueService(client).GetIssue(ctx, owner, name, target)
		if err != nil {
			return fmt.Errorf("read fold target %s#%d: %w", e.Repo, target, err)
		}
		if iss == nil || !strings.EqualFold(iss.State, "OPEN") {
			return fmt.Errorf("fold target %s#%d is not an open issue", e.Repo, target)
		}
	}
	// The note is model text posted as a trusted author, so it is inert: no
	// credential, mention, command or machine marker, inside a code fence.
	body := fmt.Sprintf("%s\n\n<!-- nightgauge:judgment event=%s -->", filing.RenderUntrusted(publishable(note), 0), e.Key())
	return s.postIssueComment(ctx, e.Repo, target, body)
}

// leadingCommand matches the slash a bot reads as a command at a line's start.
var leadingCommand = regexp.MustCompile(`(?m)^([ \t>*-]*)/`)

// inertText makes a mention, a command and an HTML comment ordinary text.
// Bots match on a comment's raw text, so a code fence alone stops none of
// them, and the records the model read carry machine markers
// (nightgauge:partial-delivery) a copy would forge.
var inertText = strings.NewReplacer("@", "\uff20", "<!--", "&lt;!--", "-->", "--&gt;")

// publishable prepares model text, or text derived from a raw tail, to be
// posted as a trusted author (ADR-016).
func publishable(text string) string {
	text = inertText.Replace(credshape.RedactEgress(text))
	return leadingCommand.ReplaceAllString(text, "${1}\u2215")
}

// RaiseOwnerCard surfaces a decision for the owner.
func (a judgmentActions) RaiseOwnerCard(e judgment.Event, title, body string) {
	a.as.raiseAttention(attention.DecisionRequest{
		IdempotencyKey: fmt.Sprintf("%s:%s", producerJudgmentOwner, e.Key()),
		Kind:           attention.KindHandoff,
		Severity:       attention.SeverityBlockingRun,
		Title:          title,
		Body:           body,
		Producer:       producerJudgmentOwner,
		Context:        attention.Context{Repo: e.Repo, Issue: e.Issue, Stage: e.Stage, Blocker: string(e.Kind)},
		Options:        []attention.Option{noopOption("ack", "Acknowledge")},
		DefaultAction:  attention.ExpireNoop,
		ExpiresAt:      expiryFromNow(judgmentOwnerCardTTL),
		Steer:          &attention.Steer{Enabled: true, Hint: "Your decision — recorded with the event"},
	})
}

// clipOrNone cuts s to n runes, and stands "(none)" in for an empty s:
// discovered-work evidence lines may not be empty.
func clipOrNone(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	if len(r) == 0 {
		return "(none)"
	}
	return s
}

// judgmentStore keeps one decision record per event under the pipeline state
// directory of the event's repository checkout (the root its runs use), so
// a multi-repo workspace root with no git directory of its own still works.
type judgmentStore struct{ rootFor func(repo string) string }

// Exists reports whether e has a record. An error other than "absent" is
// returned, never read as "not decided": that would buy a second model call.
func (s judgmentStore) Exists(e judgment.Event) (bool, error) {
	dir, err := layout.PipelineStateDir(s.rootFor(e.Repo))
	if err != nil {
		return false, err
	}
	_, err = os.Stat(filepath.Join(dir, JudgmentRecordDir, e.Key()+".json"))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func (s judgmentStore) Write(e judgment.Event, data []byte) error {
	_, err := layout.WriteClassFile(s.rootFor(e.Repo), layout.ClassPipeline, JudgmentRecordDir+"/"+e.Key()+".json", bytes.NewReader(data))
	return err
}
