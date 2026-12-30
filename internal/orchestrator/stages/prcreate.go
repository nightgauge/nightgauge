// PR-create deterministic runner — Go-native pipeline stage that bypasses the
// LLM skill when context is rich enough to render a PR title and body from a
// fixed template. Mirrors the pr-merge runner shape established in PR #3264:
// typed snapshot → pure decision rule → optional render+create → return a
// Path the scheduler uses to skip or fall through to the existing LLM path.
//
// See docs/PR_CREATE_STAGE.md for the architecture and decision matrix.
package stages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/cmd/discoveredwork"
	"github.com/nightgauge/nightgauge/internal/deliverable"
	"github.com/nightgauge/nightgauge/internal/execution/codexprovision"
	"github.com/nightgauge/nightgauge/internal/forge"
	"github.com/nightgauge/nightgauge/internal/gateledger"
	"github.com/nightgauge/nightgauge/internal/hooks"
	"github.com/nightgauge/nightgauge/internal/intelligence/acparse"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/preflight"
	"github.com/nightgauge/nightgauge/internal/scan"
)

// PRCreatePath is the outcome of a deterministic pr-create attempt.
//
//   - CreatePathCreated — the runner created the PR (or detected an
//     already-existing open PR for this branch) and wrote pr-{N}.json.
//     Scheduler skips the LLM skill.
//   - CreatePathPunt    — the runner declined to create the PR for a reason
//     that requires LLM judgment (sparse context, spike, security
//     concern, push failure, …). Scheduler falls through to the existing
//     skill path.
type PRCreatePath string

const (
	CreatePathCreated PRCreatePath = "created"
	CreatePathPunt    PRCreatePath = "punt"
	// CreatePathBlocked — a recorded security_scan gate stop still holds after
	// the runner rescanned the diff (or the rescan could not run). Terminal: the
	// caller fails the stage without re-rendering the LLM path (#3419).
	CreatePathBlocked PRCreatePath = "blocked"
)

// Reason codes recorded on PRCreateResult.Reason. Free-form strings are also
// allowed — these constants name the canonical buckets so telemetry queries
// can group them.
const (
	ReasonRichContext = "rich-context"
	// ReasonValidateSkippedByRoute: created without validate-{N}.json because
	// the run's route skipped feature-validate (#1968). The PR body says so.
	ReasonValidateSkippedByRoute = "rich-context: validate-skipped-by-route"
	ReasonAlreadyExists          = "pr-already-exists"
	ReasonMissingDevContext      = "missing-dev-context"
	ReasonMissingValidateContext = "missing-validate-context"
	ReasonMissingIssueContext    = "missing-issue-context"
	ReasonValidationNotPassed    = "validation-not-passed"
	ReasonValidateErrorCategory  = "validate-error-category"
	ReasonDeadCodeBlocked        = "dead-code-blocked"
	ReasonSecurityScanFailed     = "security-scan-failed"
	ReasonScopeDriftFailed       = "scope-drift-failed"
	ReasonChecklistUnverified    = "manual-checklist-unverified"
	ReasonSpikeIssue             = "spike-issue"
	ReasonNoChanges              = "no-changes"
	// ReasonNoDiffAgainstBase: the branch has commits but its tree matches the
	// base (#2941, the #2942 re-run: +0/-0 after merges of main). Opening a PR
	// would publish nothing, so the stage reports the criteria instead.
	ReasonNoDiffAgainstBase  = "no-diff-against-base"
	ReasonBranchIsBase       = "branch-is-base"
	ReasonPushFailed         = "push-failed"
	ReasonPushedRemoteExists = "push-failed-remote-branch-exists"
	ReasonCreateFailed       = "create-call-failed"
	ReasonClientUnavailable  = "pr-client-unavailable"
	ReasonContextInvalidJSON = "context-invalid-json"
)

// PRCreateResult is the outcome of a single Run invocation.
type PRCreateResult struct {
	Path     PRCreatePath
	PRNumber int
	PRURL    string
	Title    string // rendered title (set on CreatePathCreated; useful for telemetry)
	Body     string // rendered body  (set on CreatePathCreated; useful for telemetry)
	Reason   string
	// Detail explains a punt Reason when one value cannot, such as which
	// context file failed to parse and why for context-invalid-json.
	Detail     string
	DurationMs int64

	// Commit-owner outcome (#1179). Populated on EVERY path — punt included —
	// because the commit owner runs before the create/punt decision.
	CommitPerformed bool
	CommitSHA       string
	CommitReason    string

	// ACVerdicts, Branch and BaseBranch are set on a ReasonNoDiffAgainstBase
	// punt so the caller can close the issue or name what is unmet (#2941).
	ACVerdicts []ACVerdict
	Branch     string
	BaseBranch string
}

// PRCreateRunner is the contract the scheduler uses to invoke the deterministic
// path. The default implementation (NewDeterministicPRCreateRunner) shells out
// for git push and accepts an injected pr-client interface; tests substitute a
// fake.
type PRCreateRunner interface {
	Run(ctx context.Context, issueNumber int, repo, workdir string) (PRCreateResult, error)
}

// PRCreateSnapshot is the typed projection of issue/dev/validate/planning
// context that the decision rule and template renderers operate on. Decoupled
// from the JSON-read layer so the matrix is exhaustively unit-testable
// without touching the filesystem.
type PRCreateSnapshot struct {
	// Issue fields
	IssueNumber  int
	IssueTitle   string
	IssueType    string // feature | fix | docs | refactor | chore | spike | …
	NativeParent int    // epic parent issue number; 0 = standalone
	Branch       string
	BaseBranch   string

	// Dev fields (from dev-{N}.json)
	HasDev          bool
	FilesCreated    []string
	FilesModified   []string
	FilesDeleted    []string
	BuildStatus     string // "passed" | "failed" | "skipped" | ""
	TestsPassed     int
	TestsFailed     int
	CodeStandards   string
	SecurityReview  string
	TypeCheck       string
	DeadCodeScanDev string
	// PRSummary is the one-line statement of the change feature-dev recorded as
	// pr_summary (#2846). Empty means the title falls back to the issue title.
	PRSummary string

	// Validate fields (from validate-{N}.json)
	HasValidate bool
	// ValidateSkippedByRoute is set when routing skipped feature-validate on
	// this run (#1968): a missing validate context is then expected, not a
	// gap, and dev-reported build/test failures still punt.
	ValidateSkippedByRoute bool
	ValidationStatus       string // "passed" | "failed" | "partial" | "skipped"
	ValidateErrorCategory  string
	BuildPassed            bool
	UnitTestsPassed        bool
	// UnitTestsSource names what confirmed UnitTestsPassed when it was not
	// feature-validate's own unit_tests block: the gate ledger's full
	// local-gate pass on this tree (#2941). Empty means feature-validate.
	UnitTestsSource   string
	IntegrationPassed bool
	// TestOutcomes are the per-test results of the gate log feature-validate
	// named in unit_tests.log (#2941); TestLog is that log's path.
	TestOutcomes deliverable.TestOutcomes
	TestLog      string
	// TreeDiffEmpty is true when the branch's tree, committed or not, matches
	// its merge base outside pipeline bookkeeping (#2941). False when the diff
	// could not be computed.
	TreeDiffEmpty bool
	// UnverifiedDeliverable is set when the run built a test suite it never
	// executed (#152). It rides in the PR body so the gap is visible where a
	// reviewer actually looks, rather than only in prose inside a JSON
	// artifact nobody reads unless already suspicious.
	UnverifiedDeliverable deliverable.Finding
	DeadCodeWarningError  bool   // true when any dead_code_warnings entry has severity == "error"
	SecurityScan          string // "passed" | "failed" | "skipped" | ""
	// SecurityStopCleared is set when this run's rescan cleared a
	// security_scan stop. The clean verdict covers local HEAD only, so the PR
	// must then be opened from what this run pushed, never from origin's copy.
	SecurityStopCleared bool
	ScopeDrift          string // "passed" | "failed" | "skipped" | ""
	ManualChecklistOpen bool   // true when any manual_checklist entry has verified == false

	// ACVerdicts is one resolved verdict per issue acceptance criterion
	// (#2595), built by ResolveACVerdicts. Unless every verdict is met
	// (IssueClosedBy, #2655) the body says `Refs #N` instead of `Closes #N`.
	ACVerdicts []ACVerdict
	// ACReconcileMissing is true when ac-reconcile-{N}.json could not be
	// read. The body then says the artifact is absent instead of blaming the
	// issue for having no criteria.
	ACReconcileMissing bool
	// ACFingerprint is ac-reconcile's fingerprint of the criteria the run
	// planned against (#2623), recorded in pr-{N}.json for the resume gate.
	ACFingerprint string
	// ACScopeUnverified is true when pr-create could not confirm that the
	// run's criteria are the issue body's current ones (#3228): the body was
	// unreadable, or its fingerprint differed from ac-reconcile's. The PR
	// then says `Refs`, never `Closes`.
	ACScopeUnverified bool
	// DeliveryOrderRefs is true when the issue body's Delivery order section
	// says each PR refs the issue (#3510). The PR then says `Refs`.
	DeliveryOrderRefs bool

	// Planning / knowledge
	KnowledgePath    string
	KnowledgeSection string

	// Pipeline metadata
	// RunID is the pipeline run id stamped into the PR footer (#1479). Read
	// from NIGHTGAUGE_RUN_ID by defaultReadCreateContext; empty renders "-".
	RunID string
}

// PRCreateDecision is the output of the pure decision rule.
type PRCreateDecision struct {
	ShouldCreate bool
	Punt         bool
	Reason       string
}

// DecideCreate is the pure-function decision matrix for the pr-create stage.
//
// Decision matrix (in priority order — first match wins):
//
//	!HasDev                                    → Punt (missing-dev-context)
//	IssueType == "spike"                       → Punt (spike-issue)
//	Branch == BaseBranch                       → Punt (branch-is-base)
//	TreeDiffEmpty                              → Punt (no-diff-against-base)
//	!HasValidate && ValidateSkippedByRoute     → dev-only checks, then Create
//	                                             (rich-context: validate-skipped-by-route)
//	!HasValidate                               → Punt (missing-validate-context)
//	ValidationStatus ∉ {passed, passed_unverified} → Punt (validation-not-passed)
//	ValidateErrorCategory != ""                → Punt (validate-error-category)
//	DeadCodeWarningError                       → Punt (dead-code-blocked)
//	SecurityScan == "failed"                   → Punt (security-scan-failed)
//	ScopeDrift  == "failed"                    → Punt (scope-drift-failed)
//	ManualChecklistOpen                        → Punt (manual-checklist-unverified)
//	no files changed                           → Punt (no-changes)
//	otherwise                                  → Create (rich-context)
func DecideCreate(snap PRCreateSnapshot) PRCreateDecision {
	if !snap.HasDev {
		return PRCreateDecision{Punt: true, Reason: ReasonMissingDevContext}
	}
	if strings.EqualFold(snap.IssueType, "spike") {
		return PRCreateDecision{Punt: true, Reason: ReasonSpikeIssue}
	}
	if snap.Branch == "" || snap.Branch == snap.BaseBranch {
		return PRCreateDecision{Punt: true, Reason: ReasonBranchIsBase}
	}
	if snap.TreeDiffEmpty {
		// Commits ahead are not a change: a branch that merged main into its
		// already-merged work is level with the base (#2942).
		return PRCreateDecision{Punt: true, Reason: ReasonNoDiffAgainstBase}
	}
	if !snap.HasValidate && snap.ValidateSkippedByRoute {
		// The route deliberately skipped validation (#1968). Hold the floor the
		// dev stage itself reports: a failed build or failing tests still punt.
		if snap.BuildStatus == "failed" || snap.TestsFailed > 0 {
			return PRCreateDecision{Punt: true, Reason: fmt.Sprintf("%s: dev-reported-failure", ReasonValidationNotPassed)}
		}
		if len(snap.FilesCreated)+len(snap.FilesModified)+len(snap.FilesDeleted) == 0 {
			return PRCreateDecision{Punt: true, Reason: ReasonNoChanges}
		}
		return PRCreateDecision{ShouldCreate: true, Reason: ReasonValidateSkippedByRoute}
	}
	if !snap.HasValidate {
		return PRCreateDecision{Punt: true, Reason: ReasonMissingValidateContext}
	}
	if snap.ValidationStatus != "passed" && snap.ValidationStatus != deliverable.StatusPassedUnverified {
		return PRCreateDecision{Punt: true, Reason: fmt.Sprintf("%s: %s", ReasonValidationNotPassed, snap.ValidationStatus)}
	}
	if snap.ValidateErrorCategory != "" {
		return PRCreateDecision{Punt: true, Reason: fmt.Sprintf("%s: %s", ReasonValidateErrorCategory, snap.ValidateErrorCategory)}
	}
	if snap.DeadCodeWarningError {
		return PRCreateDecision{Punt: true, Reason: ReasonDeadCodeBlocked}
	}
	if snap.SecurityScan == "failed" {
		return PRCreateDecision{Punt: true, Reason: ReasonSecurityScanFailed}
	}
	if snap.ScopeDrift == "failed" {
		return PRCreateDecision{Punt: true, Reason: ReasonScopeDriftFailed}
	}
	if snap.ManualChecklistOpen {
		return PRCreateDecision{Punt: true, Reason: ReasonChecklistUnverified}
	}
	if len(snap.FilesCreated)+len(snap.FilesModified)+len(snap.FilesDeleted) == 0 {
		return PRCreateDecision{Punt: true, Reason: ReasonNoChanges}
	}
	return PRCreateDecision{ShouldCreate: true, Reason: ReasonRichContext}
}

// typePrefixMap maps issue type → conventional-commit prefix used in PR
// titles. Mirrors the skill's existing convention so deterministic output
// matches the LLM path's title shape for the rich-context majority.
var typePrefixMap = map[string]string{
	"feature":       "feat",
	"feat":          "feat",
	"enhancement":   "feat",
	"fix":           "fix",
	"bug":           "fix",
	"bugfix":        "fix",
	"docs":          "docs",
	"documentation": "docs",
	"refactor":      "refactor",
	"chore":         "chore",
	"test":          "test",
	"perf":          "perf",
	"performance":   "perf",
	"ci":            "ci",
	"build":         "build",
	"style":         "style",
	"revert":        "revert",
	"spike":         "spike",
}

// titlePrefixRegex strips a leading conventional-commit prefix already
// embedded in the issue title (e.g. "feat: deterministic-first …" → drop
// "feat: " before re-prefixing). Only strips a known prefix; unknown prefixes
// are left intact so the title remains intelligible.
var knownPrefixes = []string{
	"feat", "fix", "docs", "refactor", "chore",
	"test", "perf", "ci", "build", "style", "revert", "spike",
	"feature", "bug", "bugfix", "documentation", "enhancement",
}

// RenderTitle renders a deterministic PR title from a snapshot. Format:
//
//	<prefix>(#N): <text>
//
// Where <prefix> is the conventional-commit prefix derived from issue type and
// <text> is what titleText resolves: the recorded summary, or the issue title,
// fitted so the whole title stays within maxTitleRunes. Output is byte-equal
// across repeated calls on identical input — no time, no map iteration, no env
// reads.
func RenderTitle(snap PRCreateSnapshot) string {
	text, _ := titleText(snap)
	return titleScope(snap) + text
}

func titlePrefix(issueType string) string {
	if p, ok := typePrefixMap[strings.ToLower(strings.TrimSpace(issueType))]; ok {
		return p
	}
	return "chore"
}

func stripTitlePrefix(title string) string {
	t := strings.TrimSpace(title)
	colonIdx := strings.Index(t, ":")
	if colonIdx <= 0 {
		return t
	}
	head := t[:colonIdx]
	// Drop optional "(scope)" suffix from the head before matching.
	if open := strings.Index(head, "("); open > 0 {
		head = head[:open]
	}
	head = strings.ToLower(strings.TrimSpace(head))
	for _, p := range knownPrefixes {
		if head == p {
			return strings.TrimSpace(t[colonIdx+1:])
		}
	}
	return t
}

// RenderBody renders a deterministic PR body from a snapshot. Sections appear
// in fixed order:
//
//	## Summary       (always)
//	## Changes       (always; sorted file lists)
//	## Validation    (always)
//	## Acceptance criteria (only the met ACs; omitted when none is met)
//	## Notes for acceptance criteria (feature-validate's pr_note per AC;
//	                  omitted when none carries one)
//	## ⚠️ Unmet acceptance criteria (every AC not met, or no ACs at all)
//	## Knowledge     (only when KnowledgeSection is non-empty)
//	closing keywords (Closes #N only when every AC is met, else Refs #N;
//	                  "Part of #PARENT" when NativeParent > 0)
//	pipeline stamp   (always; forge.PipelineMarker, see docs/PR_CREATE_STAGE.md)
//
// Output is byte-equal across repeated calls on identical input.
func RenderBody(snap PRCreateSnapshot) string {
	var b strings.Builder

	// Summary
	b.WriteString("## Summary\n\n")
	b.WriteString(fmt.Sprintf("Implements #%d: %s\n\n", snap.IssueNumber, stripTitlePrefix(snap.IssueTitle)))

	// Changes — sorted lists for determinism.
	b.WriteString("## Changes\n\n")
	created := append([]string{}, snap.FilesCreated...)
	modified := append([]string{}, snap.FilesModified...)
	deleted := append([]string{}, snap.FilesDeleted...)
	sort.Strings(created)
	sort.Strings(modified)
	sort.Strings(deleted)
	if len(created) > 0 {
		b.WriteString("Created:\n")
		for _, f := range created {
			b.WriteString(fmt.Sprintf("- %s\n", f))
		}
		b.WriteString("\n")
	}
	if len(modified) > 0 {
		b.WriteString("Modified:\n")
		for _, f := range modified {
			b.WriteString(fmt.Sprintf("- %s\n", f))
		}
		b.WriteString("\n")
	}
	if len(deleted) > 0 {
		b.WriteString("Deleted:\n")
		for _, f := range deleted {
			b.WriteString(fmt.Sprintf("- %s\n", f))
		}
		b.WriteString("\n")
	}

	// Validation
	b.WriteString("## Validation\n\n")
	if !snap.HasValidate && snap.ValidateSkippedByRoute {
		b.WriteString("- feature-validate: skipped by the route (routing skip list); results below are feature-dev's own\n")
	}
	b.WriteString(fmt.Sprintf("- Build: %s\n", buildLabel(snap.BuildPassed, snap.BuildStatus)))
	b.WriteString(fmt.Sprintf("- Unit tests: %s\n", unitTestsLabel(snap)))
	if snap.IntegrationPassed {
		b.WriteString("- Integration tests: passed\n")
	}
	if snap.SecurityScan != "" && snap.SecurityScan != "skipped" {
		b.WriteString(fmt.Sprintf("- Security scan: %s\n", snap.SecurityScan))
	}
	if snap.ScopeDrift != "" && snap.ScopeDrift != "skipped" {
		b.WriteString(fmt.Sprintf("- Scope drift: %s\n", snap.ScopeDrift))
	}
	b.WriteString("\n")

	// Unexercised deliverable (#152). Rendered as its own heading rather than a
	// bullet under Validation, because the whole failure was a true statement
	// filed somewhere nobody reads. A reviewer skimming the Validation list
	// sees passes; this has to interrupt that.
	if snap.UnverifiedDeliverable.Detected() {
		f := snap.UnverifiedDeliverable
		b.WriteString("## ⚠️ Unverified deliverable\n\n")
		b.WriteString(fmt.Sprintf("%s\n\n", f.Summary()))
		b.WriteString("These files were added but no suite that could run them executed:\n\n")
		for _, p := range f.Paths() {
			b.WriteString(fmt.Sprintf("- `%s`\n", p))
		}
		b.WriteString("\n")
		for _, t := range f.Tiers {
			if reason := f.TierReasons[t]; reason != "" {
				b.WriteString(fmt.Sprintf("`%s` tier did not run — %s\n\n", t, reason))
			}
		}
		b.WriteString("Validation reported `passed` for everything that did run; that verdict was superseded because it would otherwise read as though this code had been exercised.\n\n")
	}

	// Acceptance criteria (#2595, #2655): each criterion renders exactly
	// once — met ones here, the rest under UnmetACHeading, which the
	// post-merge hook reads (bullet lines only) to name the remainder.
	// Criterion text and evidence are untrusted: they render on one line and
	// every closing keyword inside them is rewritten to `Refs`, whatever
	// issue it names (#2655, #2662).
	acText := UntrustedACText
	var met []ACVerdict
	for _, v := range snap.ACVerdicts {
		if v.Status == ACMet {
			met = append(met, v)
		}
	}
	if len(met) > 0 {
		b.WriteString(ACMetHeading + "\n\n")
		for _, v := range met {
			b.WriteString(fmt.Sprintf("- %s: %s", acStatusLabel(v.Status), acText(v.Text)))
			switch {
			case v.MetByPR > 0:
				b.WriteString(fmt.Sprintf(" (met by #%d, merged earlier)", v.MetByPR))
			case v.MetByCommit != "":
				b.WriteString(fmt.Sprintf(" (delivered by %s on %s)", v.MetByCommit, snap.BaseBranch))
			case v.Evidence != "":
				b.WriteString(fmt.Sprintf(" (this PR — %s: %s)", v.Source, acText(v.Evidence)))
			default:
				b.WriteString(" (this PR)")
			}
			b.WriteString("\n")
		}
		b.WriteString("\n")
	}
	// Notes (#3154): the PR-description content feature-validate wrote for a
	// criterion, which is what meets a criterion asking for it. Untrusted,
	// like the criterion text.
	var noted []ACVerdict
	for _, v := range snap.ACVerdicts {
		if strings.TrimSpace(v.PRNote) != "" {
			noted = append(noted, v)
		}
	}
	if len(noted) > 0 {
		b.WriteString(ACNotesHeading + "\n\n")
		for _, v := range noted {
			b.WriteString(fmt.Sprintf("- %s: %s\n", acText(v.Text), acText(v.PRNote)))
		}
		b.WriteString("\n")
	}
	if !snapClosesIssue(snap) {
		b.WriteString(UnmetACHeading + "\n\n")
		open := OpenACs(snap.ACVerdicts)
		if len(open) == 0 && snap.DeliveryOrderRefs {
			b.WriteString(fmt.Sprintf("This PR leaves #%d open: the issue's Delivery order section says each PR refs it.\n\n", snap.IssueNumber))
		} else if len(open) == 0 && snap.ACScopeUnverified {
			b.WriteString(fmt.Sprintf("This PR leaves #%d open: pr-create could not confirm these criteria are the issue's current ones.\n\n", snap.IssueNumber))
		} else if len(open) == 0 && snap.ACReconcileMissing {
			b.WriteString(fmt.Sprintf("This PR leaves #%d open: ac-reconcile-%d.json was not found, so no acceptance criteria could be verified.\n\n", snap.IssueNumber, snap.IssueNumber))
		} else if len(open) == 0 {
			b.WriteString(fmt.Sprintf("This PR leaves #%d open: no acceptance criteria were found to verify.\n\n", snap.IssueNumber))
		} else {
			b.WriteString(fmt.Sprintf("This PR leaves #%d open. These criteria are unmet or could not be verified:\n\n", snap.IssueNumber))
			for _, v := range open {
				b.WriteString(fmt.Sprintf("- %s\n", acText(v.Text)))
				b.WriteString(fmt.Sprintf("  _%s", acStatusLabel(v.Status)))
				if v.Status == ACNotVerifiable && v.Step != "" {
					b.WriteString(" — needs: " + v.Step)
				} else if v.Evidence != "" {
					b.WriteString(fmt.Sprintf(" — %s: %s", v.Source, acText(v.Evidence)))
				}
				b.WriteString("_\n")
			}
			b.WriteString("\n")
		}
	}

	// Knowledge — caller pre-renders the block (or leaves empty).
	if snap.KnowledgeSection != "" {
		b.WriteString(strings.TrimRight(snap.KnowledgeSection, "\n"))
		b.WriteString("\n\n")
	}

	// Closing keywords — Part of first (so GitHub renders it above Closes
	// in the PR sidebar's linked-issues list), then Closes. A partial
	// delivery says Refs, so neither GitHub nor post-merge closes the issue.
	if snap.NativeParent > 0 {
		b.WriteString(fmt.Sprintf("Part of #%d\n", snap.NativeParent))
	}
	b.WriteString(fmt.Sprintf("%s #%d\n", closingKeyword(snap), snap.IssueNumber))

	// Pipeline stamp (#1479) — always last, so a reviewer never sees it and
	// tooling finds it at a fixed position. forge.CreatePR adapters apply the
	// pipeline:created label when they see it.
	b.WriteString("\n")
	b.WriteString(forge.PipelineMarker("pr-create", snap.IssueNumber, snap.RunID))
	b.WriteString("\n")

	return b.String()
}

func buildLabel(passed bool, status string) string {
	if passed {
		return "passed"
	}
	if status == "" {
		return "skipped"
	}
	return status
}

// unitTestsLabel reports what actually ran (#2595). Counts come from
// feature-dev and the pass flag from feature-validate, so "not run" is said
// only when there are no counts at all — never beside a pass count.
func unitTestsLabel(snap PRCreateSnapshot) string {
	p, f := snap.TestsPassed, snap.TestsFailed
	switch {
	case p == 0 && f == 0:
		if snap.UnitTestsPassed && snap.UnitTestsSource != "" {
			return "passed (confirmed by " + snap.UnitTestsSource + ")"
		}
		if snap.UnitTestsPassed {
			return "passed"
		}
		return "not run"
	case f > 0:
		return fmt.Sprintf("failed (%d passed, %d failed)", p, f)
	case snap.UnitTestsPassed && snap.UnitTestsSource != "":
		return fmt.Sprintf("passed (%d passed, %d failed; confirmed by %s)", p, f, snap.UnitTestsSource)
	case snap.UnitTestsPassed:
		return fmt.Sprintf("passed (%d passed, %d failed)", p, f)
	default:
		return fmt.Sprintf("feature-dev reported %d passed, %d failed; not confirmed by feature-validate", p, f)
	}
}

// acTestState is the test run a test-named criterion is checked against:
// feature-validate's unit-test verdict. A built suite that went unexecuted
// outranks that verdict, because a passed_unverified run can still report its
// unit tests passed (#2670). feature-dev's self-reported counts stand in only
// when validate never ran, so an unconfirmed run cannot close an issue.
//
// The gate log's per-test lines ride along whatever the overall verdict, so a
// criterion naming a test is answered by that test's own result (#2941).
func acTestState(snap PRCreateSnapshot) ACTestState {
	st := acRunState(snap)
	st.PassedTests, st.FailedTests = snap.TestOutcomes.Passed, snap.TestOutcomes.Failed
	st.TestLines = snap.TestOutcomes.Lines
	if snap.TestLog != "" {
		st.LogSource = "the feature-validate gate log `" + filepath.Base(snap.TestLog) + "`"
	}
	return st
}

func acRunState(snap PRCreateSnapshot) ACTestState {
	switch {
	case snap.UnverifiedDeliverable.Detected():
		return ACTestState{Source: "tests added but never executed"}
	case snap.UnitTestsPassed && snap.UnitTestsSource != "":
		return ACTestState{Passed: true, Source: snap.UnitTestsSource}
	case snap.UnitTestsPassed:
		return ACTestState{Passed: true, Source: "feature-validate unit tests"}
	case snap.HasValidate:
		return ACTestState{Source: "feature-validate unit tests"}
	case snap.TestsFailed == 0 && snap.TestsPassed > 0:
		return ACTestState{Passed: true, Source: fmt.Sprintf("feature-dev tests (%d passed, 0 failed)", snap.TestsPassed)}
	}
	return ACTestState{}
}

// snapClosesIssue reports whether the PR closes its issue: every criterion
// met, the criteria confirmed as the issue body's current ones (#3228), and
// no Delivery order section saying each PR refs the issue (#3510).
func snapClosesIssue(snap PRCreateSnapshot) bool {
	return IssueClosedBy(snap.ACVerdicts) && !snap.ACScopeUnverified && !snap.DeliveryOrderRefs
}

// closingKeyword is "Closes" only when every acceptance criterion is met.
func closingKeyword(snap PRCreateSnapshot) string {
	if snapClosesIssue(snap) {
		return prKeywordCloses
	}
	return prKeywordRefs
}

func acStatusLabel(status string) string {
	switch status {
	case ACMet:
		return "✅ met"
	case ACUnmet:
		return "❌ unmet"
	case ACNotJudged:
		return "❔ not verified"
	default:
		return "❔ not verifiable"
	}
}

// ---------------------------------------------------------------------------
// Runner / clients
// ---------------------------------------------------------------------------

// CreatedPR is the projection of a created (or pre-existing) PR returned by
// prCreateClient implementations. Decoupled from internal/github types so the
// stages package stays free of GitHub SDK dependencies.
type CreatedPR struct {
	Number int
	URL    string
	NodeID string
}

// prCreateClient abstracts the GitHub PR-create surface. Production wires this
// to internal/github.PRService via an adapter; tests substitute a fake.
type prCreateClient interface {
	GetRepoID(ctx context.Context, owner, repo string) (string, error)
	CreatePR(ctx context.Context, repoID, title, body, head, base string) (*CreatedPR, error)
	ListOpenPRsForBranch(ctx context.Context, owner, repo, head string) ([]CreatedPR, error)
}

// gitClient abstracts the local git operations the runner needs. Production
// uses an exec-backed implementation; tests inject a fake.
type gitClient interface {
	PushBranch(ctx context.Context, workdir, branch string) error
	// RemoteBranchExists reports whether origin already has the named branch.
	// Used to make pr-create idempotent on the branch: if feature-dev already
	// pushed it, a local push that is rejected (e.g. diverged worktree) must not
	// dead-end the stage — the work is already on the remote and the PR can be
	// opened from it.
	RemoteBranchExists(ctx context.Context, workdir, branch string) (bool, error)

	// The commit owner's surface (#1179). pr-create is the only stage in the
	// chain that routing can never skip, so it — not a sentence in a skill
	// file — owns creating the run's commit when nothing else did.

	// CurrentBranch returns the checked-out branch name, or "HEAD" when
	// detached.
	CurrentBranch(ctx context.Context, workdir string) (string, error)
	// WorkingTreeStatus returns `git status --porcelain --untracked-files=all`.
	WorkingTreeStatus(ctx context.Context, workdir string) (string, error)
	// CommitsAhead counts commits on HEAD that base does not have. An error
	// means "unknown", which makes the commit owner refuse rather than guess.
	CommitsAhead(ctx context.Context, workdir, base string) (int, error)
	// CommitAll stages everything, unstages the named pathspecs (pipeline
	// exhaust, and the issue's knowledge files where they are tracked), and
	// commits with the given message, returning the new commit SHA. Returns
	// ErrNothingStaged when the exclusion left nothing to commit.
	CommitAll(ctx context.Context, workdir, message string, exhaust []string) (string, error)
}

// DeterministicPRCreateRunner is the default PRCreateRunner implementation.
// Reads issue/dev/validate context, evaluates DecideCreate, optionally pushes
// the branch and calls prClient.CreatePR, and writes pr-{N}.json. When either
// client is nil the runner punts so production cannot accidentally create
// half-configured PRs.
type DeterministicPRCreateRunner struct {
	prClient prCreateClient
	git      gitClient
	now      func() time.Time

	// Hook for tests to read context from a synthetic source.
	readContext func(ctx context.Context, workdir string, issueNumber int) (PRCreateSnapshot, error)

	// writeContext writes pr-{N}.json after a successful create. Indirected
	// so tests can capture the output without touching disk.
	writeContext func(workdir string, payload prContextPayload) error

	// diffScan and the gate-stop hooks back the security-rescan phase (#3419).
	diffScan       func(context.Context, scan.DiffSecretsOptions) (*scan.DiffSecretsResult, error)
	readGateStop   func(workdir string, issueNumber int) (*prCreateGateStop, error)
	writeGateStop  func(workdir string, issueNumber int, rec prCreateGateStop) error
	removeGateStop func(workdir string, issueNumber int) error
	// isAncestor reports whether the recorded commit is still in HEAD's
	// history; gitleaksScan counts gitleaks findings over <base>..HEAD.
	isAncestor   func(ctx context.Context, workdir, sha string) (bool, error)
	gitleaksScan func(ctx context.Context, workdir, base string) (int, error)
	// scannerConfigChanges lists scanner config files that differ from the
	// merge base of <base> and HEAD, committed or in the working tree, and
	// changed directories and links on the paths the config extends.
	scannerConfigChanges func(ctx context.Context, workdir, base string) ([]string, error)
	// scanKnowledge counts gitleaks findings in uncommitted knowledge files
	// (#4400). scan.ErrGitleaksUnavailable means the scanner is not installed.
	scanKnowledge func(ctx context.Context, workdir string, files []string) (int, error)
}

// NewDeterministicPRCreateRunner builds a runner with default file-backed
// readers and writers. Both prClient and git are nil — callers MUST inject
// real implementations via WithPRCreateClient / WithGitClient before the
// runner can return CreatePathCreated. Without them, every Run punts with
// ReasonClientUnavailable so production wiring failures are loud and
// downstream LLM logic still runs.
func NewDeterministicPRCreateRunner() *DeterministicPRCreateRunner {
	return &DeterministicPRCreateRunner{
		now:          time.Now,
		readContext:  defaultReadCreateContext,
		writeContext: defaultWritePRContext,

		diffScan:             scan.RunDiffSecretsScan,
		readGateStop:         defaultReadGateStop,
		writeGateStop:        defaultWriteGateStop,
		removeGateStop:       defaultRemoveGateStop,
		isAncestor:           defaultIsAncestor,
		gitleaksScan:         defaultGitleaksScan,
		scannerConfigChanges: defaultScannerConfigChanges,
		scanKnowledge:        defaultScanKnowledge,
	}
}

// WithPRCreateClient injects the GitHub PR-create client. Returns the runner
// for fluent chaining.
func (r *DeterministicPRCreateRunner) WithPRCreateClient(c prCreateClient) *DeterministicPRCreateRunner {
	r.prClient = c
	return r
}

// WithGitClient injects the local git client. Returns the runner for fluent
// chaining.
func (r *DeterministicPRCreateRunner) WithGitClient(g gitClient) *DeterministicPRCreateRunner {
	r.git = g
	return r
}

// Run implements PRCreateRunner.
func (r *DeterministicPRCreateRunner) Run(ctx context.Context, issueNumber int, repo, workdir string) (PRCreateResult, error) {
	start := r.now()
	var commit commitOutcome
	finish := func(res PRCreateResult, err error) (PRCreateResult, error) {
		res.DurationMs = r.now().Sub(start).Milliseconds()
		res.CommitPerformed = commit.Committed
		res.CommitSHA = commit.SHA
		res.CommitReason = commit.Reason
		return res, err
	}

	ph := newPhaseEmitter(ctx, prCreatePhases)

	ph.start("load-context")
	snap, err := r.readContext(ctx, workdir, issueNumber)
	if err != nil {
		ph.supersedeInFlight()
		return finish(PRCreateResult{Path: CreatePathPunt, Reason: ReasonContextInvalidJSON, Detail: err.Error()}, nil)
	}
	snap.IssueNumber = issueNumber
	snap.ValidateSkippedByRoute = routeSkippedStage(ctx, "feature-validate")
	ph.complete("load-context")

	// Own the commit BEFORE deciding anything (#1179). Placement is the whole
	// fix: above DecideCreate so a punt (the trivial path punts with
	// missing-validate-context, because routing skipped feature-validate) still
	// hands the LLM skill a branch that carries the work, and above the
	// client-wiring check so a missing GitHub client cannot disable it.
	commit = r.ensureWorkCommitted(ctx, workdir, snap)
	// After the work commit, which decides whether there is a PR to add to, and
	// before the rescan, which judges everything the push will publish (#4400).
	knowledgeCommitted := r.commitKnowledge(ctx, workdir, snap)

	// A recorded security_scan gate stop is re-judged here, at the current
	// HEAD, before anything decides to create (#3419): cleared, the create
	// proceeds; still failing, the stage ends blocked without an LLM re-render.
	ph.start("security-rescan")
	// With no security_scan record the phase still completes: the runner
	// checked, and a skip on a punt would outrank the skill's own record.
	if blocked := r.rescanSecurityStop(ctx, workdir, &snap); blocked != nil {
		ph.failInFlight()
		return finish(*blocked, nil)
	}
	ph.complete("security-rescan")

	// preflight-checks spans everything the runner must establish before it may
	// open a PR: the create decision, that its clients are wired, that the repo
	// is addressable, and that the branch is on the remote.
	ph.start("preflight-checks")

	decision := DecideCreate(snap)
	if !decision.ShouldCreate {
		ph.supersedeInFlight()
		res := PRCreateResult{Path: CreatePathPunt, Reason: decision.Reason}
		if decision.Reason == ReasonNoDiffAgainstBase {
			res.ACVerdicts = snap.ACVerdicts
			res.Branch, res.BaseBranch = snap.Branch, snap.BaseBranch
			res.Detail = fmt.Sprintf("branch %s has no diff against %s", snap.Branch, snap.BaseBranch)
		}
		return finish(res, nil)
	}

	if r.prClient == nil || r.git == nil {
		ph.supersedeInFlight()
		return finish(PRCreateResult{Path: CreatePathPunt, Reason: ReasonClientUnavailable}, nil)
	}

	owner, repoName := splitOwnerRepo(repo)
	if owner == "" || repoName == "" {
		ph.supersedeInFlight()
		return finish(PRCreateResult{Path: CreatePathPunt, Reason: ReasonClientUnavailable}, nil)
	}

	// Re-use existing open PR for this branch if present (idempotency).
	existing, listErr := r.prClient.ListOpenPRsForBranch(ctx, owner, repoName, snap.Branch)
	if listErr == nil && len(existing) > 0 {
		r.pushKnowledge(ctx, workdir, snap, knowledgeCommitted)
		ph.complete("preflight-checks")
		ph.skip("create-pr")
		ph.start("verify-pr-created")
		ph.complete("verify-pr-created")
		ph.start("write-context")
		logTitleNote(snap)
		title := RenderTitle(snap)
		body := RenderBody(snap)
		_ = r.writeContext(workdir, prContextPayload{
			IssueNumber:   issueNumber,
			PRNumber:      existing[0].Number,
			PRURL:         existing[0].URL,
			Title:         title,
			BaseBranch:    snap.BaseBranch,
			KnowledgePath: snap.KnowledgePath,
			ClosesIssue:   snapClosesIssue(snap),
			ACVerdicts:    snap.ACVerdicts,
			ACFingerprint: snap.ACFingerprint,
		})
		ph.complete("write-context")
		ph.skipOffPath()
		return finish(PRCreateResult{
			Path:     CreatePathCreated,
			PRNumber: existing[0].Number,
			PRURL:    existing[0].URL,
			Title:    title,
			Body:     body,
			Reason:   ReasonAlreadyExists,
		}, nil)
	}

	// Push the feature branch. A push can be rejected when the worktree's local
	// branch has diverged from what feature-dev already pushed (the #3804 case).
	// Rather than punt to the LLM path — which then attempts a (correctly) blocked
	// force-push and dead-ends on AskUserQuestion in headless mode (#3828) — make
	// pr-create idempotent on the branch: if origin already has it, the work is
	// on the remote and the PR can be opened from it. Only punt when the branch
	// is genuinely absent (or existence can't be determined).
	createReason := decision.Reason
	if pushErr := r.git.PushBranch(ctx, workdir, snap.Branch); pushErr != nil {
		exists, existsErr := r.git.RemoteBranchExists(ctx, workdir, snap.Branch)
		if existsErr != nil || !exists {
			ph.supersedeInFlight()
			return finish(PRCreateResult{Path: CreatePathPunt, Reason: fmt.Sprintf("%s: %s", ReasonPushFailed, truncateErr(pushErr, 200))}, nil)
		}
		if snap.SecurityStopCleared {
			// The rescan judged local HEAD; origin's branch may still carry
			// the flagged commit, so never open the PR from it.
			ph.supersedeInFlight()
			return finish(PRCreateResult{Path: CreatePathBlocked, Reason: ReasonSecurityScanFailed,
				Detail: fmt.Sprintf("the secret-scan stop was cleared on local HEAD but the push was rejected; "+
					"origin's %s may still hold the flagged commit: %s", snap.Branch, truncateErr(pushErr, 200))}, nil)
		}
		// Branch already on origin — proceed to open the PR from it.
		createReason = ReasonPushedRemoteExists
	}

	ph.complete("preflight-checks")

	ph.start("create-pr")
	repoID, idErr := r.prClient.GetRepoID(ctx, owner, repoName)
	if idErr != nil {
		ph.supersedeInFlight()
		return finish(PRCreateResult{Path: CreatePathPunt, Reason: fmt.Sprintf("%s: %s", ReasonCreateFailed, truncateErr(idErr, 200))}, nil)
	}

	logTitleNote(snap)
	title := RenderTitle(snap)
	body := RenderBody(snap)
	pr, createErr := r.prClient.CreatePR(ctx, repoID, title, body, snap.Branch, snap.BaseBranch)
	if createErr != nil {
		ph.supersedeInFlight()
		return finish(PRCreateResult{Path: CreatePathPunt, Reason: fmt.Sprintf("%s: %s", ReasonCreateFailed, truncateErr(createErr, 200))}, nil)
	}
	ph.complete("create-pr")

	ph.start("verify-pr-created")
	if pr == nil || pr.Number <= 0 {
		ph.supersedeInFlight()
		return finish(PRCreateResult{Path: CreatePathPunt, Reason: ReasonCreateFailed}, nil)
	}
	ph.complete("verify-pr-created")

	ph.start("write-context")
	if writeErr := r.writeContext(workdir, prContextPayload{
		IssueNumber:   issueNumber,
		PRNumber:      pr.Number,
		PRURL:         pr.URL,
		Title:         title,
		BaseBranch:    snap.BaseBranch,
		KnowledgePath: snap.KnowledgePath,
		ClosesIssue:   snapClosesIssue(snap),
		ACVerdicts:    snap.ACVerdicts,
		ACFingerprint: snap.ACFingerprint,
	}); writeErr != nil {
		// The PR exists, so the stage still succeeded deterministically — but
		// pr-{N}.json did not land, so write-context failed and says so.
		//
		// The ONE site here that is a genuine phase failure rather than a punt
		// handoff: nothing re-attempts write-context, so there is no later
		// path for this attempt to be superseded BY. It stays `failed`, and
		// CompleteStage's clear site downgrades it to `degraded` when the
		// stage goes on to exit 0 (#1850) — the reclassification belongs
		// there, where the stage's own verdict is finally known, not here,
		// where it is not.
		ph.failInFlight()
		ph.skipOffPath()
		return finish(PRCreateResult{
			Path:     CreatePathCreated,
			PRNumber: pr.Number,
			PRURL:    pr.URL,
			Title:    title,
			Body:     body,
			Reason:   fmt.Sprintf("%s + context-write-warn: %s", createReason, truncateErr(writeErr, 200)),
		}, nil)
	}
	ph.complete("write-context")
	ph.skipOffPath()

	return finish(PRCreateResult{
		Path:     CreatePathCreated,
		PRNumber: pr.Number,
		PRURL:    pr.URL,
		Title:    title,
		Body:     body,
		Reason:   createReason,
	}, nil)
}

// splitOwnerRepo parses "owner/repo" → ("owner", "repo"). Returns ("", "")
// when the input is malformed.
func splitOwnerRepo(full string) (string, string) {
	parts := strings.SplitN(full, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", ""
	}
	return parts[0], parts[1]
}

// ---------------------------------------------------------------------------
// Context I/O
// ---------------------------------------------------------------------------

// prContextPayload is the subset of pr-{N}.json fields the deterministic
// runner can populate without LLM authoring. Mirrors Phase 4 of the existing
// pr-create skill — fields the runner cannot compute (preflight_results,
// ci_monitoring) are left at their zero values for downstream consumers to
// treat as "not run". The schema is additive — pr-merge consumers
// (#3264) only read pr_number, so this payload remains compatible.
type prContextPayload struct {
	IssueNumber   int    `json:"issue_number"`
	PRNumber      int    `json:"pr_number"`
	PRURL         string `json:"pr_url"`
	Title         string `json:"title"`
	BaseBranch    string `json:"base_branch"`
	Status        string `json:"status"`
	SchemaVersion string `json:"schema_version"`
	// Reviewers is required (non-null array) by the SDK PRContextSchema that the
	// TS HeadlessOrchestrator validates pr-{N}.json against on its
	// deterministic-first pr-create path (#300). The Go scheduler never runs that
	// Zod validation, but the dogfood TS path does — a nil slice marshals to
	// `null` and fails `z.array(z.string())`, so it is always emitted as `[]`.
	Reviewers     []string `json:"reviewers"`
	KnowledgePath string   `json:"knowledge_path,omitempty"`
	// ClosesIssue is false when the body says `Refs #N` because not every
	// acceptance criterion is met (#2595, #2655); merged-PR reconcilers must not
	// close or mark Done an issue whose PR did not close it.
	ClosesIssue bool `json:"closes_issue"`
	// ACVerdicts records the per-criterion verdict the body was rendered from.
	ACVerdicts []ACVerdict `json:"acceptance_criteria"`
	// ACFingerprint is the fingerprint of the criteria this PR was built
	// against (#2623). A resumed run fast-forwards to pr-merge only while the
	// issue's current criteria still produce it.
	ACFingerprint string `json:"ac_fingerprint,omitempty"`
	// RunID is the run id the checkout's run-state records for this issue
	// (#3186), the same source discovered-work records are stamped from, so
	// followup materialize can tell a record of this run from an older one.
	// defaultWritePRContext fills it; empty when no run-state names the issue.
	RunID            string            `json:"run_id,omitempty"`
	PreflightResults map[string]string `json:"preflight_results"`
	CIMonitoring     map[string]any    `json:"ci_monitoring"`
	CreatedAt        string            `json:"created_at"`
}

// prCreateIssueBody returns the reader pr-create checks the ac-reconcile
// report's scope against (#3228). Swapped in tests so they stay offline.
var prCreateIssueBody = func(workdir string) IssueBodyReader {
	return ExecIssueBodyReader(workdir)
}

// defaultWritePRContext writes pr-{N}.json under workdir. Indirected through
// readFile/writeFile so tests can stub.
func defaultWritePRContext(workdir string, p prContextPayload) error {
	if p.SchemaVersion == "" {
		p.SchemaVersion = "1.0"
	}
	if p.Status == "" {
		p.Status = "open"
	}
	if p.Reviewers == nil {
		p.Reviewers = []string{}
	}
	if p.ACVerdicts == nil {
		p.ACVerdicts = []ACVerdict{}
	}
	if p.PreflightResults == nil {
		p.PreflightResults = map[string]string{
			"json_validation":     "skipped",
			"yaml_validation":     "skipped",
			"version_consistency": "skipped",
			"security_scan":       "skipped",
			"coverage_check":      "skipped",
			"scope_drift_check":   "skipped",
		}
	}
	if p.CIMonitoring == nil {
		p.CIMonitoring = map[string]any{
			"monitored":             false,
			"monitor_duration_secs": 0,
			"final_status":          "pending",
			"checks_summary": map[string]int{
				"total":   0,
				"passed":  0,
				"failed":  0,
				"pending": 0,
			},
			"failures":  []any{},
			"timestamp": nil,
			"notes":     "",
		}
	}
	if p.CreatedAt == "" {
		p.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if p.RunID == "" {
		if id := discoveredwork.LiveRunID(workdir, p.IssueNumber); id != nil {
			p.RunID = *id
		}
	}

	dir, err := layout.PipelineStateDir(workdir)
	if err != nil {
		return fmt.Errorf("resolve pr context dir: %w", err)
	}
	path := filepath.Join(dir, fmt.Sprintf("pr-%d.json", p.IssueNumber))
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal pr context: %w", err)
	}
	if err := mkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("mkdir pr context dir: %w", err)
	}
	return writeFileAtomic(path, data)
}

// pipelineContextPath is name inside workdir's pipeline state directory
// (layout.PipelineStateDir, #2033), or "" for an empty or relative workdir, so
// a read fails as not-exist instead of resolving against the process's
// working directory.
func pipelineContextPath(workdir, name string) string {
	dir, err := layout.PipelineStateDir(workdir)
	if err != nil {
		return ""
	}
	return filepath.Join(dir, name)
}

// defaultReadCreateContext loads issue/dev/validate/planning context from
// .git/nightgauge/pipeline/ and projects them into a PRCreateSnapshot.
// Missing dev-{N}.json sets HasDev=false (decision rule punts). Missing
// validate-{N}.json sets HasValidate=false. Missing issue-{N}.json is
// tolerated — the snapshot keeps zero-values.
func defaultReadCreateContext(ctx context.Context, workdir string, issueNumber int) (PRCreateSnapshot, error) {
	snap := PRCreateSnapshot{RunID: os.Getenv("NIGHTGAUGE_RUN_ID")}
	var validateVerdicts []ACVerdict
	unitRan := false

	// issue-{N}.json
	if data, err := readFile(pipelineContextPath(workdir, fmt.Sprintf("issue-%d.json", issueNumber))); err == nil {
		var raw struct {
			IssueNumber  int      `json:"issue_number"`
			Title        string   `json:"title"`
			Type         string   `json:"type"`
			NativeParent *int     `json:"native_parent"`
			Branch       string   `json:"branch"`
			BaseBranch   string   `json:"base_branch"`
			Labels       []string `json:"labels"`
		}
		if jsonErr := json.Unmarshal(data, &raw); jsonErr != nil {
			return snap, fmt.Errorf("parse issue context: %w", jsonErr)
		}
		snap.IssueTitle = raw.Title
		snap.IssueType = raw.Type
		if raw.NativeParent != nil {
			snap.NativeParent = *raw.NativeParent
		}
		snap.Branch = raw.Branch
		snap.BaseBranch = raw.BaseBranch
	}

	// dev-{N}.json
	if data, err := readFile(pipelineContextPath(workdir, fmt.Sprintf("dev-%d.json", issueNumber))); err == nil {
		var raw struct {
			FilesChanged struct {
				Created  []string `json:"created"`
				Modified []string `json:"modified"`
				Deleted  []string `json:"deleted"`
			} `json:"files_changed"`
			BuildVerification struct {
				Status string `json:"status"`
			} `json:"build_verification"`
			TestsStatus struct {
				Passed int `json:"passed"`
				Failed int `json:"failed"`
			} `json:"tests_status"`
			QualityChecks struct {
				CodeStandards  string `json:"code_standards"`
				SecurityReview string `json:"security_review"`
				TypeCheck      string `json:"type_check"`
				DeadCodeScan   string `json:"dead_code_scan"`
			} `json:"quality_checks"`
			KnowledgePath string `json:"knowledge_path"`
			PRSummary     string `json:"pr_summary"`
		}
		if jsonErr := json.Unmarshal(data, &raw); jsonErr != nil {
			return snap, fmt.Errorf("parse dev context: %w", jsonErr)
		}
		snap.HasDev = true
		snap.PRSummary = raw.PRSummary
		snap.FilesCreated = raw.FilesChanged.Created
		snap.FilesModified = raw.FilesChanged.Modified
		snap.FilesDeleted = raw.FilesChanged.Deleted
		snap.BuildStatus = raw.BuildVerification.Status
		snap.TestsPassed = raw.TestsStatus.Passed
		snap.TestsFailed = raw.TestsStatus.Failed
		snap.CodeStandards = raw.QualityChecks.CodeStandards
		snap.SecurityReview = raw.QualityChecks.SecurityReview
		snap.TypeCheck = raw.QualityChecks.TypeCheck
		snap.DeadCodeScanDev = raw.QualityChecks.DeadCodeScan
		if snap.KnowledgePath == "" {
			snap.KnowledgePath = raw.KnowledgePath
		}
	}

	// validate-{N}.json
	if data, err := readFile(pipelineContextPath(workdir, fmt.Sprintf("validate-%d.json", issueNumber))); err == nil {
		var raw struct {
			ValidationStatus string `json:"validation_status"`
			ErrorCategory    string `json:"errorCategory"`
			Build            struct {
				Passed bool `json:"passed"`
			} `json:"build"`
			UnitTests struct {
				Ran    bool   `json:"ran"`
				Passed bool   `json:"passed"`
				Source string `json:"source"`
				Tree   string `json:"tree"`
			} `json:"unit_tests"`
			IntegrationTests struct {
				Passed bool `json:"passed"`
			} `json:"integration_tests"`
			DeadCodeWarnings []struct {
				Severity string `json:"severity"`
			} `json:"dead_code_warnings"`
			ManualChecklist json.RawMessage `json:"manual_checklist"`
			ACVerdicts      []struct {
				Index    int    `json:"index"`
				Text     string `json:"text"`
				Status   string `json:"status"`
				Evidence string `json:"evidence"`
				PRNote   string `json:"pr_note"`
			} `json:"acceptance_criteria_verdicts"`
		}
		if jsonErr := json.Unmarshal(data, &raw); jsonErr != nil {
			return snap, fmt.Errorf("parse validate context: %w", jsonErr)
		}
		snap.HasValidate = true
		snap.ValidationStatus = raw.ValidationStatus
		snap.ValidateErrorCategory = raw.ErrorCategory
		// Read the unexercised-deliverable block through the same decoder the
		// gate wrote it with, rather than restating its shape here — a second
		// hand-written copy of a wire shape is how consumers drift apart.
		var doc map[string]any
		if json.Unmarshal(data, &doc) == nil {
			if problems := deliverable.MisplacedACVerdicts(doc); len(problems) > 0 {
				return snap, fmt.Errorf("validate context carries AC verdicts under the wrong key: %s", strings.Join(problems, "; "))
			}
			snap.UnverifiedDeliverable = deliverable.FindingFromArtifact(doc)
			snap.TestLog = deliverable.UnitTestsLog(doc)
		}
		snap.BuildPassed = raw.Build.Passed
		snap.UnitTestsPassed = raw.UnitTests.Passed
		unitRan = raw.UnitTests.Ran
		if raw.UnitTests.Source == deliverable.UnitSourceGateLedger {
			snap.UnitTestsSource = ledgerSource(raw.UnitTests.Tree)
		}
		snap.IntegrationPassed = raw.IntegrationTests.Passed
		for _, w := range raw.DeadCodeWarnings {
			if strings.EqualFold(w.Severity, "error") {
				snap.DeadCodeWarningError = true
				break
			}
		}
		snap.ManualChecklistOpen = manualChecklistOpen(raw.ManualChecklist)
		for _, v := range raw.ACVerdicts {
			validateVerdicts = append(validateVerdicts, ACVerdict{Index: v.Index, Text: v.Text, Status: v.Status, Evidence: v.Evidence, PRNote: v.PRNote})
		}
	}

	// Facts no stage self-reports (#2941). The gate ledger answers whether the
	// unit suite passed on this tree when validate's own block does not say
	// so; the branch diff answers which reported test files were really added
	// and whether the branch changes anything at all; the gate log answers
	// each named test.
	var diff *ACDiff
	var ledgerPass *gateledger.Event
	if workdir != "" && snap.HasValidate {
		if ans, ok := deliverable.LedgerUnitPass(context.Background(), workdir); ok {
			ledgerPass = &ans.Pass
			// A block that says the suite ran keeps its own verdict: a
			// recorded failure is never overwritten by a ledger pass.
			if !snap.UnitTestsPassed && !unitRan {
				snap.UnitTestsPassed = true
				snap.UnitTestsSource = ledgerSource(ans.Pass.Tree)
			}
		}
	}
	if workdir != "" {
		if d, diffErr := CollectACDiff(ctx, workdir, snap.BaseBranch); diffErr == nil {
			diff = d
			snap.TreeDiffEmpty = !d.hasDeliverable()
		}
	}
	snap.UnverifiedDeliverable = recheckUnverified(snap.UnverifiedDeliverable, diff, snap.UnitTestsPassed)
	// A gate log answers named tests only when it is the log of the ledger
	// pass that proved this tree; any other log may be a stale earlier run.
	if snap.TestLog != "" && !deliverable.LogFromPass(snap.TestLog, ledgerPass) {
		log.Printf("pr-create: gate log %s is not tied to a gate pass on this tree; named tests fall back to the run's verdict", snap.TestLog)
		snap.TestLog = ""
	}
	if snap.TestLog != "" {
		if outcomes, logErr := deliverable.ParseTestOutcomes(snap.TestLog); logErr == nil {
			snap.TestOutcomes = outcomes
		} else {
			log.Printf("pr-create: gate log %s unreadable (%v); named tests fall back to the run's verdict", snap.TestLog, logErr)
		}
	}

	// Acceptance criteria (#2595): the list comes from ac-reconcile-{N}.json,
	// which planning's preflight wrote from the issue body. Re-run the
	// deterministic rules on the branch tree so a mechanical result reflects
	// this branch rather than main at planning time, and check each criterion
	// against the branch diff (#2665).
	if data, err := readFile(pipelineContextPath(workdir, fmt.Sprintf("ac-reconcile-%d.json", issueNumber))); err == nil {
		var rec preflight.ACReconcileResult
		if jsonErr := json.Unmarshal(data, &rec); jsonErr != nil {
			return snap, fmt.Errorf("parse ac-reconcile context: %w", jsonErr)
		}
		// Dedupe as parseACs does (#2655 ADR-002): a list stored before that
		// fix must still render each criterion once (#2665).
		criteria := make([]string, 0, len(rec.AcceptanceCriteria))
		seen := map[string]bool{}
		for _, c := range rec.AcceptanceCriteria {
			key := preflight.NormalizeACText(c.Text)
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			criteria = append(criteria, c.Text)
		}
		// The report's scope may predate the issue body (#3228): a re-run that
		// reused an earlier report judged only the criteria that report had.
		// Compare its fingerprint with the body as it reads now — the check
		// ResolvePreservedResume makes — and on a mismatch take the criteria
		// from the body, marking every one the report never judged.
		// A report written without a fingerprint is fingerprinted from its own
		// list: the fingerprint is defined over exactly these ordered texts.
		fingerprint := rec.ACFingerprint
		if fingerprint == "" {
			fingerprint = preflight.ACFingerprint(acCheckboxBody(criteria))
		}
		var unjudged map[string]bool
		forceRefs := false
		var issueCriteria []string
		// A readable body also decides DeliveryOrderRefs (#3510); an unreadable
		// one already forces Refs.
		if body, bodyErr := prCreateIssueBody(workdir)(ctx, issueNumber); bodyErr != nil {
			forceRefs = true
			log.Printf("pr-create: WARNING cannot read #%d's body to check ac-reconcile's scope (%v); the PR will say Refs #%d, not Closes", issueNumber, bodyErr, issueNumber)
		} else if snap.DeliveryOrderRefs, issueCriteria = acparse.DeliveryOrderSaysRefs(body), hooks.IssueCriterionTexts(body); preflight.ACFingerprint(body) != fingerprint {
			current := preflight.ACFingerprint(body)
			judged := map[string]bool{}
			for _, c := range criteria {
				judged[preflight.NormalizeACText(c)] = true
			}
			criteria = preflight.ACTexts(body)
			unjudged = map[string]bool{}
			for _, c := range criteria {
				if !judged[preflight.NormalizeACText(c)] {
					unjudged[preflight.NormalizeACText(c)] = true
				}
			}
			fingerprint = current
			forceRefs = true
			log.Printf("pr-create: WARNING ac-reconcile-%d.json's criteria differ from #%d's body (%d criteria, %d never judged); the PR lists the body's criteria and says Refs #%d", issueNumber, issueNumber, len(criteria), len(unjudged), issueNumber)
		}
		var det *preflight.ACReconcileResult
		var diffCheck ACDiffChecker
		if len(criteria) > 0 && workdir != "" {
			det = preflight.ReconcileACs(workdir, issueNumber, acCheckboxBody(criteria))
			// A diff that cannot be collected (no base ref, shallow clone)
			// leaves the diff verifier out; the other sources still answer.
			if diff != nil {
				diffCheck = diff.Checker(acTestState(snap))
			}
		}
		snap.ACVerdicts = ResolveACVerdicts(criteria, validateVerdicts, det, diffCheck)
		for i, v := range snap.ACVerdicts {
			if unjudged[preflight.NormalizeACText(v.Text)] {
				snap.ACVerdicts[i] = ACVerdict{Index: v.Index, Text: v.Text, Status: ACNotJudged, Source: ACSourceStale,
					Evidence: "added to the issue after this run's acceptance criteria were reconciled"}
			}
		}
		// Criteria an earlier merged PR on this issue delivered (#3362). A
		// record that cannot be read credits nothing, so a criterion only an
		// earlier PR met stays not_verifiable and the PR says Refs. Skipped
		// when no criterion is not_verifiable, the single-PR common case.
		if hasNotVerifiable(snap.ACVerdicts) {
			priors, priorErr := prCreatePriorDeliveries(workdir)(ctx, issueNumber)
			if priorErr != nil {
				priors = nil
				log.Printf("pr-create: WARNING cannot read #%d's earlier partial deliveries (%v); no criterion is credited to an earlier PR", issueNumber, priorErr)
			}
			snap.ACVerdicts = ApplyPriorDeliveries(snap.ACVerdicts, priors, prCreateCommitOnBase(workdir, snap.BaseBranch), snap.BaseBranch, issueCriteria)
		}
		// A criterion about the PR's own closing keyword is judged against
		// the body this stage writes, last, once every other verdict is set
		// (#3529).
		snap.ACVerdicts = ResolveOwnKeywordACs(snap.ACVerdicts, issueNumber, forceRefs || snap.DeliveryOrderRefs)
		snap.ACFingerprint = fingerprint
		snap.ACScopeUnverified = forceRefs
	} else {
		snap.ACReconcileMissing = true
		log.Printf("pr-create: WARNING ac-reconcile-%d.json unreadable (%v); the PR will say Refs #%d, not Closes", issueNumber, err, issueNumber)
	}

	// planning-{N}.json — picks up knowledge_path when not already set.
	if snap.KnowledgePath == "" {
		if data, err := readFile(pipelineContextPath(workdir, fmt.Sprintf("planning-%d.json", issueNumber))); err == nil {
			var raw struct {
				KnowledgePath string `json:"knowledge_path"`
			}
			_ = json.Unmarshal(data, &raw)
			snap.KnowledgePath = raw.KnowledgePath
		}
	}

	return snap, nil
}

// ledgerSource names a gate-ledger confirmation for the PR body.
func ledgerSource(tree string) string {
	if len(tree) > 12 {
		tree = tree[:12]
	}
	if tree == "" {
		return "a full local gate pass"
	}
	return "a full local gate pass on tree " + tree
}

// recheckUnverified drops artifacts a persisted finding no longer supports
// (#2941): a file the branch diff does not ADD (a gate before #2941 counted
// modified tests), and a file whose tier the ledger shows ran. With no diff the
// finding stands, since the check must never clear what it cannot see.
func recheckUnverified(f deliverable.Finding, diff *ACDiff, unitRan bool) deliverable.Finding {
	if !f.Detected() || diff == nil {
		return f
	}
	return f.Recheck(func(path string) bool {
		fd, ok := diff.Files[path]
		return ok && fd.Status == "added"
	}, deliverable.Execution{Unit: unitRan})
}

// ---------------------------------------------------------------------------
// Default exec-backed git client
// ---------------------------------------------------------------------------

// execGitClient runs `git` via os/exec in a working directory.
type execGitClient struct{}

// NewExecGitClient returns a gitClient backed by os/exec.
func NewExecGitClient() gitClient {
	return &execGitClient{}
}

func (g *execGitClient) PushBranch(ctx context.Context, workdir, branch string) error {
	// The pushed tip becomes the pull request's tree. If any earlier commit —
	// typically one a Codex stage's agent made while its steering block was
	// present — published the block, remove it in one commit first (issue 1675).
	// The push below publishes the repair, so no separate push is needed.
	if rep, err := codexprovision.RepairCommittedSteering(ctx, workdir, false); err != nil {
		return fmt.Errorf("refusing to push generated steering: %w", err)
	} else if rep.Repaired {
		log.Printf("pr-create: removed generated steering committed on %s (%s)", branch, codexprovision.ShortSHA(rep.NewHead))
	}
	cmd := exec.CommandContext(ctx, "git", "push", "-u", "origin", branch)
	cmd.Dir = workdir
	if _, err := cmd.Output(); err != nil {
		return normalizeGhError(err) // reuses prmerge's stderr-attaching helper
	}
	return nil
}

// RemoteBranchExists reports whether origin already has the named branch.
// `git ls-remote --exit-code --heads` exits 0 when the ref exists and 2 when it
// does not; any other error is surfaced so the caller can fall back to punting.
func (g *execGitClient) RemoteBranchExists(ctx context.Context, workdir, branch string) (bool, error) {
	cmd := exec.CommandContext(ctx, "git", "ls-remote", "--exit-code", "--heads", "origin", branch)
	cmd.Dir = workdir
	out, err := cmd.Output()
	if err == nil {
		return strings.TrimSpace(string(out)) != "", nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 2 {
		// Exit 2 == ref not found (not an error condition).
		return false, nil
	}
	return false, normalizeGhError(err)
}

// CurrentBranch returns the checked-out branch name, or "HEAD" when detached.
func (g *execGitClient) CurrentBranch(ctx context.Context, workdir string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--abbrev-ref", "HEAD")
	cmd.Dir = workdir
	out, err := cmd.Output()
	if err != nil {
		return "", normalizeGhError(err)
	}
	return strings.TrimSpace(string(out)), nil
}

// WorkingTreeStatus returns porcelain v1 status. `--untracked-files=all` is
// mandatory, not stylistic: porcelain's default collapses a new directory to a
// single entry, and the setting is ambient (`status.showUntrackedFiles`), so
// omitting it makes the commit owner's view of the tree machine-dependent.
func (g *execGitClient) WorkingTreeStatus(ctx context.Context, workdir string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "status", "--porcelain", "--untracked-files=all")
	cmd.Dir = workdir
	out, err := cmd.Output()
	if err != nil {
		return "", normalizeGhError(err)
	}
	return string(out), nil
}

// CommitsAhead counts commits HEAD has that base does not. `origin/<base>` is
// tried first (the remote is the authority on what base contains) and the local
// ref second, so a worktree with no local base branch still gets an answer. An
// error means unknown and the caller refuses to commit.
func (g *execGitClient) CommitsAhead(ctx context.Context, workdir, base string) (int, error) {
	var lastErr error
	for _, ref := range []string{"origin/" + base, base} {
		cmd := exec.CommandContext(ctx, "git", "rev-list", "--count", ref+"..HEAD")
		cmd.Dir = workdir
		out, err := cmd.Output()
		if err != nil {
			lastErr = normalizeGhError(err)
			continue
		}
		n, convErr := strconv.Atoi(strings.TrimSpace(string(out)))
		if convErr != nil {
			lastErr = convErr
			continue
		}
		return n, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("could not resolve base ref %q", base)
	}
	return 0, lastErr
}

// CommitAll stages the whole tree, unstages the pipeline's own untracked
// exhaust, and commits. exhaust entries are pathspecs; where knowledge is
// tracked, one of them names the issue's knowledge files (#4400).
//
// The exhaust is unstaged AFTER `git add -A` rather than excluded via a
// pathspec, for the reason RecoverUncommittedWork records: naming a gitignored
// path in an exclude pathspec makes `git add` exit 1 in every repo that ignores
// `.nightgauge`, which would turn the commit owner into a hard failure exactly
// where it is needed. `git reset` exits 0 whether the path is ignored,
// untracked, or absent.
func (g *execGitClient) CommitAll(ctx context.Context, workdir, message string, exhaust []string) (string, error) {
	add := exec.CommandContext(ctx, "git", "add", "-A")
	add.Dir = workdir
	if err := add.Run(); err != nil {
		return "", fmt.Errorf("git add: %w", normalizeGhError(err))
	}
	if len(exhaust) > 0 {
		args := append([]string{"reset", "-q", "--"}, exhaust...)
		reset := exec.CommandContext(ctx, "git", args...)
		reset.Dir = workdir
		if err := reset.Run(); err != nil {
			return "", fmt.Errorf("unstage pipeline exhaust: %w", normalizeGhError(err))
		}
	}
	// Never publish the ephemeral Codex steering block (issue 1675).
	if _, err := codexprovision.SanitizeStagedAgentsMd(ctx, workdir); err != nil {
		return "", fmt.Errorf("refusing to commit generated steering: %w", err)
	}
	// `diff --cached --quiet` exits 0 when nothing is staged. Committing then
	// would fail with git's own "nothing to commit", which reads as a fault;
	// this is the benign case and gets its own sentinel.
	staged := exec.CommandContext(ctx, "git", "diff", "--cached", "--quiet")
	staged.Dir = workdir
	if err := staged.Run(); err == nil {
		return "", ErrNothingStaged
	}
	commit := exec.CommandContext(ctx, "git", "commit", "-m", message)
	commit.Dir = workdir
	if err := commit.Run(); err != nil {
		return "", fmt.Errorf("git commit: %w", normalizeGhError(err))
	}
	head := exec.CommandContext(ctx, "git", "rev-parse", "HEAD")
	head.Dir = workdir
	out, err := head.Output()
	if err != nil {
		// The commit exists; only its SHA is unknown.
		return "", nil
	}
	return strings.TrimSpace(string(out)), nil
}

// ---------------------------------------------------------------------------
// File helpers (indirected for tests)
// ---------------------------------------------------------------------------

// mkdirAll / writeFileAtomic are package-level indirections so tests can stub
// without touching the filesystem. Defaults call into os/state helpers.
var (
	mkdirAll        = osMkdirAll
	writeFileAtomic = osWriteFileAtomic
)

// manualChecklistOpen reports whether any manual_checklist entry is not
// verified. Agents write the checklist in several shapes, which the SDK's
// ValidateContextSchema normalizes (packages/nightgauge-sdk/src/context/
// schemas/validate.ts); this reader accepts the same ones, so a checklist
// the SDK reads as verified is not punted here:
//
//	[{"item": "...", "verified": true}]      canonical
//	[{"item": "...", "status": "passed"}]    status string (alt: done, checked)
//	[{"description": "...", "done": true}]   alt keys
//	{"check X": true}                        record form
//	["check X"]                              plain strings: unverified
//
// A status string counts as verified only when it says so (passed, verified,
// done, ...); "failed" or "pending" is open. An absent or null checklist has
// nothing open. A shape it cannot read counts as open, so the LLM path decides.
func manualChecklistOpen(raw json.RawMessage) bool {
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	var list []any
	if err := json.Unmarshal(raw, &list); err == nil {
		for _, entry := range list {
			if !checklistEntryVerified(entry) {
				return true
			}
		}
		return false
	}
	var record map[string]any
	if err := json.Unmarshal(raw, &record); err == nil {
		for _, v := range record {
			if !checklistValueVerified(v) {
				return true
			}
		}
		return false
	}
	return true
}

func checklistEntryVerified(entry any) bool {
	obj, ok := entry.(map[string]any)
	if !ok {
		return false // a plain string is an unchecked item
	}
	for _, key := range []string{"verified", "done", "checked", "status"} {
		if v, present := obj[key]; present && v != nil {
			return checklistValueVerified(v)
		}
	}
	return false
}

func checklistValueVerified(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "passed", "pass", "verified", "done", "complete", "completed", "checked", "ok", "yes", "true", "auto-passed":
			return true
		}
	}
	return false
}
