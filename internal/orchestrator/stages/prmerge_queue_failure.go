package stages

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"github.com/nightgauge/nightgauge/internal/ci"
	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/detect"
	"github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/layout"
)

// Merge-group removal classification (#3198). A merge-queue removal is either
// an infrastructure failure (a job failed while preparing its environment,
// before the repository's own checks ran) or a code failure (a job failed in
// one of the repository's own checks, or in a step the classifier cannot name
// as setup). It fails safe toward code: infrastructure needs a positively
// identified setup step with the repository's checks after it left unrun.
// Only unreadable job data stays unclassified and keeps the plain
// merge-queue-failed refusal.

// MergeGroupFailureClass is the verdict on one merge-queue removal.
type MergeGroupFailureClass string

const (
	// MergeGroupUnclassified: the job and step results do not decide it, so
	// the removal keeps today's merge-queue-failed refusal.
	MergeGroupUnclassified MergeGroupFailureClass = "unclassified"
	// MergeGroupInfra: every failing job failed in a setup step and left
	// the repository's checks after it unrun.
	MergeGroupInfra MergeGroupFailureClass = "infrastructure"
	// MergeGroupCode: at least one failing job failed in a check step, or
	// in a step that is not recognised setup. One such job decides the
	// removal, whatever the others did (#3193).
	MergeGroupCode MergeGroupFailureClass = "code"
)

const (
	// MergeQueueCodeFailureMarker is the token a merge-queue-failed reason
	// carries when a merge-group job failed in the repository's own check
	// (#3198). The merge-queue code-failure recovery matches on it.
	MergeQueueCodeFailureMarker = "merge-group code failure"
	// DefaultQueueInfraRetries bounds the re-enqueues after an
	// infrastructure removal. config.ResolvePRMergeTimeout sizes the
	// pr-merge timeout for them, so the constants live there.
	DefaultQueueInfraRetries = config.MergeQueueInfraRetries
	// DefaultQueueInfraRetryDelay is the wait before each re-enqueue.
	DefaultQueueInfraRetryDelay = config.MergeQueueInfraRetryDelay
	// DefaultQueueBaseLookback is how far back a code removal looks for the
	// same job and step failing in another run (#3979).
	DefaultQueueBaseLookback = config.MergeQueueBaseFailureLookback
)

// MergeGroupJobResult is one failed merge-group job with its steps, in
// execution order. Steps is empty when the job could not be read, or when the
// failed check is a commit status with no Actions job.
type MergeGroupJobResult struct {
	Check string
	JobID int64
	RunID int64
	Steps []github.WorkflowRunStep
}

// MergeGroupVerdict is the classification of a removal and the job and step
// that decided it. Job, Step and JobID are empty for an unclassified removal.
// StepNumber is the step's number in the job, which selects its log section.
type MergeGroupVerdict struct {
	Class      MergeGroupFailureClass
	Job        string
	JobID      int64
	RunID      int64
	Step       string
	StepNumber int
}

// StepRef is a step a merge-group job ran, as the step classifier sees it.
type StepRef struct {
	// Job is the job's check-run name.
	Job string
	// Name is GitHub's rendered step name.
	Name string
	// Position is the step's 1-based position among the workflow's own
	// steps in the job (GitHub's step number less its own leading steps);
	// 0 when unknown.
	Position int
}

// ClassifyMergeGroupFailure classifies a removal from its failed jobs' step
// results. kind names what a step does (StepKinds).
//
// Per job, the first step that failed (failure or timed_out) decides:
//   - a check step, or a step that is neither check nor setup (`go vet`, a
//     custom script, a step the workflows do not name): code. When in doubt
//     it is the PR's own failure, never infrastructure (#3198);
//   - a setup step with a check step after it that never ran (skipped, or
//     no conclusion): infrastructure, since the job stopped while preparing
//     its environment, before the repository's remaining checks. Checks that
//     passed before it (the Playwright job builds before installing its OS
//     dependencies) do not change that;
//   - a setup step with no check after it left unrun, or a failed step with
//     no name: unclassified.
//
// A job with no failed step but a cancelled one is neutral: a fail-fast or
// concurrency cancel says nothing about the code, and must not outvote the
// job that actually failed.
//
// Across jobs, any code job makes the removal code; otherwise it is
// infrastructure only when every non-neutral job is; otherwise it is
// unclassified.
func ClassifyMergeGroupFailure(jobs []MergeGroupJobResult, kind func(StepRef) ci.StepKind) MergeGroupVerdict {
	if len(jobs) == 0 || kind == nil {
		return MergeGroupVerdict{Class: MergeGroupUnclassified}
	}
	var infra *MergeGroupVerdict
	allInfra := true
	for _, job := range jobs {
		v, neutral := classifyMergeGroupJob(job, kind)
		if neutral {
			continue
		}
		switch v.Class {
		case MergeGroupCode:
			return v
		case MergeGroupInfra:
			if infra == nil {
				infra = &v
			}
		default:
			allInfra = false
		}
	}
	if allInfra && infra != nil {
		return *infra
	}
	return MergeGroupVerdict{Class: MergeGroupUnclassified}
}

// classifyMergeGroupJob classifies one job. neutral is true for a job that
// failed only by cancellation.
func classifyMergeGroupJob(job MergeGroupJobResult, kind func(StepRef) ci.StepKind) (MergeGroupVerdict, bool) {
	unclassified := MergeGroupVerdict{Class: MergeGroupUnclassified}
	failed, cancelled := -1, false
	for i, s := range job.Steps {
		switch strings.ToLower(s.Conclusion) {
		case "failure", "timed_out":
			failed = i
		case "cancelled":
			cancelled = true
		}
		if failed >= 0 {
			break
		}
	}
	if failed < 0 {
		return unclassified, cancelled
	}
	if job.Steps[failed].Name == "" {
		return unclassified, false
	}
	// GitHub numbers its own leading steps ("Set up job", "Initialize
	// containers" for a container job, and "Pre <action>" for an action with a
	// pre: hook) before the workflow's (#3205).
	leading := 0
	for _, s := range job.Steps {
		if s.Name != "Set up job" && s.Name != "Initialize containers" && !strings.HasPrefix(s.Name, "Pre ") {
			break
		}
		leading++
	}
	ref := func(s github.WorkflowRunStep) StepRef {
		pos := 0
		if s.Number > leading {
			pos = s.Number - leading
		}
		return StepRef{Job: job.Check, Name: s.Name, Position: pos}
	}
	v := MergeGroupVerdict{Job: job.Check, JobID: job.JobID, RunID: job.RunID, Step: job.Steps[failed].Name, StepNumber: job.Steps[failed].Number}
	if kind(ref(job.Steps[failed])) != ci.StepSetup {
		v.Class = MergeGroupCode
		return v, false
	}
	checkAfter := false
	for _, s := range job.Steps[failed+1:] {
		if kind(ref(s)) != ci.StepCheck {
			continue
		}
		checkAfter = true
		if c := strings.ToLower(s.Conclusion); c != "skipped" && c != "" {
			return unclassified, false
		}
	}
	if !checkAfter {
		return unclassified, false
	}
	v.Class = MergeGroupInfra
	return v, false
}

// StepKinds builds the step classifier from the repository's workflow steps
// (ci.ListWorkflowSteps), each classified by ci.ClassifyRunBlock against the
// repository's discovered commands (ci.DiscoverCommands).
//
// A step a job ran whose rendered name begins "Run " (GitHub's name for an
// unnamed step) is first looked up by its job and position. This applies only
// when the workflow step at that position is unnamed, and matches the job
// exactly or with a trailing " (...)" matrix suffix dropped. GitHub may render
// the command differently from the YAML, so the position is exact where the
// name is not (#3205). Otherwise, or on a miss, a step is looked up by its
// rendered name:
//   - a named step by its name, or by the part before any ${{ }} expression
//     in it, or with a trailing parenthetical dropped (a name GitHub rendered
//     with a suffix the workflow no longer carries);
//   - an unnamed run step as "Run <first line>", an unnamed uses step as
//     "Run <action>";
//   - GitHub's own "Set up job", "Complete job" and "Post ..." steps are
//     setup.
//
// A name, or a job and position, that two steps share with different kinds
// is other. A step not found is other, which ClassifyMergeGroupFailure treats
// as code. It returns nil when no check step is known, which leaves every
// removal unclassified.
func StepKinds(steps []ci.WorkflowStep, discovered []string) func(StepRef) ci.StepKind {
	names := map[string]ci.StepKind{}
	type jobPos struct {
		job string
		pos int
	}
	byPos := map[jobPos]ci.StepKind{}
	type prefixed struct {
		prefix string
		kind   ci.StepKind
	}
	var prefixes []prefixed
	anyCheck := false
	add := func(name string, k ci.StepKind) {
		if prev, ok := names[name]; ok && prev != k {
			k = ci.StepOther
		}
		names[name] = k
	}
	for _, st := range steps {
		k := ci.ClassifyStep(st.Uses, st.Run, discovered)
		if k == ci.StepCheck {
			anyCheck = true
		}
		if st.Name == "" && st.Position > 0 && !strings.Contains(st.Job, "${{") {
			key := jobPos{st.Job, st.Position}
			if prev, ok := byPos[key]; ok && prev != k {
				byPos[key] = ci.StepOther
			} else {
				byPos[key] = k
			}
		}
		switch {
		case strings.Contains(st.Name, "${{"):
			if p := strings.TrimSpace(st.Name[:strings.Index(st.Name, "${{")]); p != "" {
				prefixes = append(prefixes, prefixed{p, k})
			}
		case st.Name != "":
			add(st.Name, k)
		case st.Uses != "":
			add("Run "+st.Uses, k)
		default:
			first, _, _ := strings.Cut(strings.TrimSpace(st.Run), "\n")
			prefixes = append(prefixes, prefixed{"Run " + strings.TrimSpace(first), k})
		}
	}
	if !anyCheck {
		return nil
	}
	lookup := func(step string) (ci.StepKind, bool) {
		if k, ok := names[step]; ok {
			return k, true
		}
		for _, p := range prefixes {
			if strings.HasPrefix(step, p.prefix) {
				return p.kind, true
			}
		}
		return "", false
	}
	stripParen := func(s string) string {
		if i := strings.LastIndex(s, " ("); i > 0 && strings.HasSuffix(s, ")") {
			return s[:i]
		}
		return s
	}
	return func(ref StepRef) ci.StepKind {
		step := ref.Name
		switch {
		case step == "":
			return ci.StepOther
		case step == "Set up job" || step == "Complete job" || strings.HasPrefix(step, "Post "):
			return ci.StepSetup
		}
		if strings.HasPrefix(step, "Run ") && ref.Position > 0 {
			if k, ok := byPos[jobPos{ref.Job, ref.Position}]; ok {
				return k
			}
			if k, ok := byPos[jobPos{stripParen(ref.Job), ref.Position}]; ok {
				return k
			}
		}
		if k, ok := lookup(step); ok {
			return k
		}
		if base := stripParen(step); base != step {
			if k, ok := lookup(base); ok {
				return k
			}
		}
		return ci.StepOther
	}
}

// discoverStepKinds is the runner's default step classifier source.
func discoverStepKinds(ctx context.Context, workdir string) (func(StepRef) ci.StepKind, error) {
	if workdir == "" {
		return nil, fmt.Errorf("no workdir to read CI workflows in")
	}
	// The classifier reads workflow steps, which commands.* overrides never
	// rewrite, so it takes no overrides: a broken config must not block
	// classifying a merge-group failure (#3493).
	disc, err := ci.DiscoverCommands(ctx, workdir, "", detect.CommandOverrides{})
	if err != nil {
		return nil, fmt.Errorf("discover CI commands: %w", err)
	}
	return StepKinds(ci.ListWorkflowSteps(workdir), disc.Commands), nil
}

// ReasonHead is the lowercased text of a merge-queue refusal before its first
// double quote (#4288). The refusal builders below %q-quote every PR-authored
// job and step name, and %q escapes an embedded quote, so no PR-authored text
// can reach the head: a structured token found there was written by pr-merge,
// not forged by a job named after it. Unquoted wrappers ("pr-merge refused: ",
// "exit 1: ") stay in the head.
func ReasonHead(text string) string {
	if i := strings.IndexByte(text, '"'); i >= 0 {
		text = text[:i]
	}
	return strings.ToLower(text)
}

// ReasonHeadHas reports whether every token occurs in text's ReasonHead.
// Apply it to one field at a time: a joined string's head ends at the first
// quote of whichever field came first.
func ReasonHeadHas(text string, tokens ...string) bool {
	head := ReasonHead(text)
	for _, t := range tokens {
		if !strings.Contains(head, strings.ToLower(t)) {
			return false
		}
	}
	return len(tokens) > 0
}

// MergeQueueInfraExhaustedReason is the refusal when an infrastructure
// removal persisted through every re-enqueue. It maps to the non-fault
// merge_queue_infra_failed terminal kind.
func MergeQueueInfraExhaustedReason(v MergeGroupVerdict, reenqueues int) string {
	return fmt.Sprintf("%s: infrastructure failure: job %q step %q failed before the build or test ran; re-enqueued %d time(s); the PR needs no change",
		ReasonMergeQueueInfraExhausted, v.Job, v.Step, reenqueues)
}

// MergeQueueCodeFailureReason is the refusal when a merge-group job failed in
// one of the repository's own checks.
func MergeQueueCodeFailureReason(v MergeGroupVerdict) string {
	return fmt.Sprintf("%s: %s: job %q step %q failed in the repository's own check",
		ReasonMergeQueueFailed, MergeQueueCodeFailureMarker, v.Job, v.Step)
}

// MergeQueueFailureFile is the pipeline-state file pr-merge writes for a
// code-failure removal, read by the recovery that sends the run back to
// feature-dev with the job's log excerpt.
func MergeQueueFailureFile(issueNumber int) string {
	return fmt.Sprintf("merge-queue-failure-%d.json", issueNumber)
}

// MergeQueueFailureRecord is the content of MergeQueueFailureFile.
type MergeQueueFailureRecord struct {
	IssueNumber int    `json:"issue_number"`
	PRNumber    int    `json:"pr_number"`
	Class       string `json:"class"`
	Check       string `json:"check"`
	JobID       int64  `json:"job_id,omitempty"`
	RunID       int64  `json:"run_id,omitempty"`
	Step        string `json:"step"`
	LogExcerpt  string `json:"log_excerpt,omitempty"`
	CreatedAt   string `json:"created_at"`
}

// writeMergeQueueFailureRecord persists rec in workdir's pipeline-state
// directory.
func writeMergeQueueFailureRecord(workdir string, rec MergeQueueFailureRecord) error {
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	_, err = layout.WriteClassFile(workdir, layout.ClassPipeline, MergeQueueFailureFile(rec.IssueNumber), bytes.NewReader(data))
	return err
}

// maxBaseFailureCandidates bounds the failed runs FindBaseFailure inspects,
// so one removal costs at most that many job reads and compares (#3979).
const maxBaseFailureCandidates = 20

// OtherRunFailure is another workflow run that failed in the same job and
// step as a merge-group removal (#3979).
type OtherRunFailure struct {
	RunID int64
	URL   string
	Event string
}

// FindBaseFailure looks for positive evidence that a code removal is not the
// PR's own failure (#3979): another completed run of the same workflow, in
// runs, that failed in v's job and step. A candidate is a run other than
// v.RunID with conclusion failure or timed_out that is either a push to
// baseRef or a merge group whose head does not contain prHead (so this PR's
// own earlier merge groups never count). A job matches when its name is v.Job
// and its first failed step is named v.Step.
//
// It fails safe toward code: a jobs read or a containment check that errors
// skips that run, so an error only ever removes evidence. At most
// maxBaseFailureCandidates candidates are inspected. Listing the runs is the
// caller's, and a listing error keeps the code verdict there.
func FindBaseFailure(v MergeGroupVerdict, prNumber int, prHead, baseRef string, runs []github.WorkflowRun,
	jobs func(runID int64) ([]github.WorkflowRunJob, error),
	contains func(ancestor, head string) (bool, error)) (OtherRunFailure, bool) {
	if jobs == nil || contains == nil || v.Job == "" || v.Step == "" || prHead == "" {
		return OtherRunFailure{}, false
	}
	inspected := 0
	for _, run := range runs {
		if inspected >= maxBaseFailureCandidates {
			break
		}
		if run.ID == 0 || run.ID == v.RunID {
			continue
		}
		switch strings.ToLower(run.Conclusion) {
		case "failure", "timed_out":
		default:
			continue
		}
		switch run.Event {
		case "push":
			if baseRef == "" || run.HeadBranch != baseRef {
				continue
			}
		case "merge_group":
			if run.HeadSHA == "" {
				continue
			}
		default:
			continue
		}
		inspected++
		list, err := jobs(run.ID)
		if err != nil {
			log.Printf("pr-merge: base-failure lookup: reading the jobs of run %d failed, not counting it: %v", run.ID, err)
			continue
		}
		if !failedInStep(list, v.Job, v.Step) {
			continue
		}
		if run.Event == "merge_group" && isOwnMergeGroupBranch(run.HeadBranch, prNumber) {
			continue
		}
		// Only a matching merge group pays for the compare: one that
		// contains this PR's head is this PR's own earlier attempt.
		if run.Event == "merge_group" {
			in, err := contains(prHead, run.HeadSHA)
			if err != nil {
				log.Printf("pr-merge: base-failure lookup: comparing merge group %s with PR head %s failed, not counting run %d: %v",
					run.HeadSHA, prHead, run.ID, err)
				continue
			}
			if in {
				continue
			}
		}
		return OtherRunFailure{RunID: run.ID, URL: run.HTMLURL, Event: run.Event}, true
	}
	return OtherRunFailure{}, false
}

// isOwnMergeGroupBranch reports whether a merge-group head branch
// (gh-readonly-queue/<base>/pr-<N>-<sha>) names PR prNumber. It catches this
// PR's earlier attempts at an older head, which the containment check misses
// once a rewind has pushed a new head (#3979).
func isOwnMergeGroupBranch(branch string, prNumber int) bool {
	if prNumber <= 0 || !strings.HasPrefix(branch, "gh-readonly-queue/") {
		return false
	}
	return strings.Contains(branch, fmt.Sprintf("/pr-%d-", prNumber))
}

// failedInStep reports whether a job named job in jobs failed first in step.
func failedInStep(jobs []github.WorkflowRunJob, job, step string) bool {
	for _, j := range jobs {
		if j.Name != job {
			continue
		}
		if name, ok := firstFailedStep(j.Steps); ok && name == step {
			return true
		}
	}
	return false
}

// firstFailedStep is the name of the first step that failed or timed out, the
// same step classifyMergeGroupJob decides on.
func firstFailedStep(steps []github.WorkflowRunStep) (string, bool) {
	for _, s := range steps {
		switch strings.ToLower(s.Conclusion) {
		case "failure", "timed_out":
			return s.Name, true
		}
	}
	return "", false
}

// MergeQueueBaseFailureReason is the refusal when a code removal's job and
// step also failed in another run that does not contain the PR (#3979). It
// maps to the non-fault merge_queue_base_failed terminal kind and never
// carries MergeQueueCodeFailureMarker, so no recovery rewinds to feature-dev.
func MergeQueueBaseFailureReason(v MergeGroupVerdict, o OtherRunFailure) string {
	ref := o.URL
	if ref == "" {
		ref = fmt.Sprintf("run %d", o.RunID)
	}
	return fmt.Sprintf("%s: base failure: job %q step %q also failed in %s (%s); the PR needs no change",
		ReasonMergeQueueBaseFailure, v.Job, v.Step, ref, o.Event)
}
