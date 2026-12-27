package attention

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// The verb registry is the security boundary (ADR 015 §B/§J): every
// `option.verb` MUST resolve to an entry here — a closed allowlist of
// deterministic operations the fleet already trusts. A resolution can trigger
// ONLY a registered verb, with args bounded by the request. A resolve naming an
// unknown option, or an option whose verb is not registered, is rejected — a
// surface can never conjure a verb or arg the producer did not declare.

// Verb is a registered deterministic operation an option may bind to.
type Verb = string

const (
	// --- Verbs that exist today (wired to existing trusted primitives) ---

	// VerbQueueAdd enqueues an issue for dispatch (Scheduler.QueueAddItem).
	VerbQueueAdd Verb = "queue.add"
	// VerbIssueRemoveBlockedBy removes a stale blockedBy edge
	// (IssueService.RemoveBlockedByNumber).
	VerbIssueRemoveBlockedBy Verb = "issue.removeBlockedBy"
	// VerbAutonomousResume resumes a paused fleet (AutonomousScheduler.Resume).
	VerbAutonomousResume Verb = "autonomous.resume"
	// VerbAutonomousRescan wakes the scheduler loop immediately.
	VerbAutonomousRescan Verb = "autonomous.rescan"
	// VerbAutonomousComplete marks a human-only task done and requeues
	// dependents (NotifyComplete → promoteUnblockedToReady).
	VerbAutonomousComplete Verb = "autonomous.complete"
	// VerbAutonomousClearIssueFailures clears an issue's failure cooldown so it
	// can be retried after manual triage.
	VerbAutonomousClearIssueFailures Verb = "autonomous.clearIssueFailures"
	// VerbProjectSyncStatus sets a board Status field (e.g. promote to Ready).
	VerbProjectSyncStatus Verb = "project.syncStatus"
	// VerbIssueClose closes a GitHub issue.
	VerbIssueClose Verb = "issue.close"

	// --- Verbs E1 adds, each fronting an existing enforcement path (ADR §B) ---

	// VerbBudgetRaiseCeiling applies a runtime budget-ceiling override honored
	// by safety_rails before the budget_ceiling_hit terminal.
	VerbBudgetRaiseCeiling Verb = "budget.raiseCeiling"
	// VerbRunRetryWithEscalation clears the failure cooldown AND forces the next
	// model tier for the retry.
	VerbRunRetryWithEscalation Verb = "run.retryWithEscalation"

	// VerbIssueApproveArchitecture grants the architecture-approval gate
	// (#4098/#4222) for one issue: it applies the configured approval label
	// (default `approved:architecture`, idempotent — an existing label is
	// reused, never duplicated), clears the issue's failure cooldown, and
	// requeues it so the next run passes the gate instead of re-halting.
	//
	// This is the first verb that mutates labels. That is deliberate and
	// bounded: the label name is not caller-supplied — it is resolved from
	// pipeline.architecture_approval.approval_label on the daemon side — so a
	// surface can request "approve THIS issue's architecture" and nothing else.
	// It cannot name an arbitrary label, and the args carry only owner/repo/
	// issue, which the producer already declared.
	VerbIssueApproveArchitecture Verb = "issue.approveArchitecture"

	// VerbDependabotEnableAlerts turns the forge's dependency-alert scanning ON
	// for one repository that is ALREADY in the configured repo list (#344).
	//
	// It exists because the condition it repairs is, unusually for a security
	// card, repairable by a bounded deterministic operation. #343 deliberately
	// ships no repair verb — nothing in a closed allowlist can patch a
	// vulnerability, and a button implying otherwise is worse than none. "This
	// repository is not being scanned" is the opposite case: one setting, one
	// flip, no judgement, and the card is a dead end without it.
	//
	// The argument surface is EMPTY, and that is the security property rather
	// than a convenience. The target is read from the persisted request's
	// Context.Repo — what the producer declared — and is then required to be in
	// the configured repo list, so neither half of the target can come from the
	// resolving surface. See ExecuteEnableAlerts, which is the only place the
	// verb is allowed to resolve a target.
	VerbDependabotEnableAlerts Verb = "dependabot.enableAlerts"

	// VerbWorkspaceAddRepo brings ONE repository that is present in the
	// workspace but absent from the manifest under management (#706).
	//
	// coverage-gap ships without a repair verb by design: its comment recorded
	// that no registered verb could edit the workspace manifest, and a button
	// that silently does nothing is worse than no button (Invariant 3). #703
	// inverted that reasoning by giving the manifest a deterministic writer, so
	// the condition is now exactly the shape the registry is for — one bounded
	// operation, no judgement, and a card that is otherwise a dead end. Same
	// argument as VerbDependabotEnableAlerts above.
	//
	// The argument surface is EMPTY, which is the security property and not a
	// convenience. The target is read from the persisted request's Context.Repo
	// — what the producer declared — so the resolving surface cannot name a
	// repository. See ExecuteAddRepo, the only place the verb resolves a target.
	//
	// Its configured-set check is the INVERSE of every other verb's: this verb
	// exists to act on a repository that is NOT yet configured, so a target
	// already in the list is refused as nothing-to-do rather than required to be
	// present.
	VerbWorkspaceAddRepo Verb = "workspace.addRepo"

	// VerbBlockedFindingClear retracts ONE recorded out-of-scope blocked
	// finding, so the issue it describes stops deferring at pickup (#1147).
	//
	// It exists because the finding is deliberately durable and deliberately
	// load-bearing: while it sits on disk, every re-dispatch of that issue
	// defers before spending a token, which is the whole point of recording it.
	// A standing hold with no retraction is a silent permanent stall, and this
	// card is the only thing in front of an operator that knows the hold is
	// there — so a card without this verb would be the dead end the registry
	// exists to avoid, not a cautious omission.
	//
	// The argument surface is EMPTY, which is the security property and not a
	// convenience — the same shape as VerbDependabotEnableAlerts and
	// VerbWorkspaceAddRepo. The repository AND the issue both come from the
	// persisted request's Context, which is what the producer declared when it
	// raised the card, so a resolving surface can neither name a repository nor
	// name an issue. See ExecuteClearBlockedFinding, the verb's only executor.
	//
	// After a successful delete the daemon also releases the scheduler's
	// operator-resume hold on that same issue and triggers a rescan (#3170), so
	// the option's "unblock this issue" is true when the run's Failed entry was
	// held for a human as well as deferred by the finding.
	VerbBlockedFindingClear Verb = "blocked.clearFinding"

	// VerbIssueRerunPostMerge re-runs the post-merge hook for ONE closed issue
	// whose dependents are held because it carries no post-merge validation
	// marker (#3081). The marker is written only by that hook once main is
	// green after the issue's merge; a merge whose hook never ran, or ran
	// while main was red, holds every program dependent silently. The card
	// naming the dependency is a dead end without this verb.
	//
	// The argument surface is EMPTY, bounded exactly like
	// blocked.clearFinding: the repository AND the issue both come from the
	// persisted request's Context, so a resolving surface can name neither.
	// The daemon finds the issue's latest merged closing pull request itself.
	// See ExecuteRerunPostMerge, the verb's only executor.
	VerbIssueRerunPostMerge Verb = "issue.rerunPostMerge"

	// VerbIssueCloseRemainder records a human's decision that the criteria a
	// partial-delivery re-run left open are met, and closes ONE issue as
	// completed (#3487): a comment naming who closed and those criteria, the
	// close, and the board move to Done. issue.close does none but the close
	// and has no configured-repo check, so it cannot back this option.
	//
	// The repository and the issue come from the persisted request's Context.
	// The only arguments are `pr`, `criteria` and `remainder_fingerprint`, which
	// the producer declared: they fill in the comment and can only make the
	// close refuse. See ExecuteCloseRemainder, the verb's only executor.
	VerbIssueCloseRemainder Verb = "issue.closeRemainder"

	// VerbPRUpdateBranch merges the base branch into ONE pull request that is
	// green but behind its base, so the merge the pipeline already finished can
	// actually land (#1575).
	//
	// It exists because human-gate's `behind` card was the clearest instance of
	// the failure this verb's epic names: the producer's own comment said "no
	// verb in the registry can approve a PR or rebase a branch", which is an
	// argument for adding the verb, not for interrupting a person. Being behind
	// the base is not a decision, a credential, a contract or a judgement — the
	// four things a card is actually for. It is one deterministic forge call
	// with no parameters, and the operator clicking dismiss was performing the
	// same "yes, update it" every single time.
	//
	// It is bounded like blocked.clearFinding rather than like
	// dependabot.enableAlerts, because its target also has TWO coordinates. The
	// argument surface is EMPTY — the repository AND the PR number both come
	// from the persisted request's Context, which is what the producer declared
	// when it raised the card — so a resolving surface can neither name a
	// repository nor name a pull request. A caller-supplied number would let any
	// local process push a base-branch merge into an arbitrary PR in a
	// configured repo. See ExecuteUpdatePRBranch, the verb's only executor.
	//
	// The verb deliberately does NOT merge the PR. Updating a branch is
	// reversible, idempotent in effect, and gated by the same branch protection
	// as everything else; merging is the decision the operator may still want to
	// make, and the card's other gate codes (conflict, review_required,
	// branch_protection) are untouched by it.
	VerbPRUpdateBranch Verb = "pr.updateBranch"

	// VerbDoctorApplyRemedy applies ONE declared remedy of ONE doctor finding
	// raised as a standing card by the doctor sweep producer (ADR-025 § 7).
	//
	// Its arguments are the finding's fingerprint and the remedy ID, and
	// nothing else: no verb name, command or path. The owning check comes from
	// the persisted card's idempotency key, and the fingerprint argument must
	// match it, so a surface can neither retarget the card nor name a remedy
	// the producer did not declare. The remedy engine then re-runs the check
	// (a vanished fingerprint is `stale`), applies the remedy's registered Go
	// verb and verifies it by re-running the check again. Choosing the option
	// is the operator's consent for a confirm remedy. See
	// ExecuteDoctorApplyRemedy, the verb's only executor.
	VerbDoctorApplyRemedy Verb = "doctor.applyRemedy"

	// VerbDoctorRecheck re-runs the check behind ONE doctor card, for a finding
	// the operator repaired by hand (a manual remedy). It resolves the card only
	// when the check no longer reports the fingerprint; a finding that is still
	// present refuses, so the card stays open. Its only argument is the
	// fingerprint. See ExecuteDoctorRecheck.
	VerbDoctorRecheck Verb = "doctor.recheck"

	// VerbProviderKeyChoose records the operator's funding choice for ONE
	// episode in which a plan limit or a stored provider key ran out (#4245).
	//
	// The argument surface is EMPTY: the episode is the persisted card's
	// fingerprint and the choice is the declared option's id, so a surface can
	// name neither. The answer goes to machine state, never to a config file,
	// and a choice that does not fit the episode is refused. See
	// orchestrator.ExecuteProviderKeyChoice, the verb's only executor.
	VerbProviderKeyChoose Verb = "providerKey.choose"

	// VerbNoop is the explicit "do nothing but resolve" choice — the registry
	// binding for the ADR's leave / keep-paused / wait / halt options, where the
	// operator deliberately declines to mutate the fleet. Registry-gated like any
	// other verb so a surface cannot smuggle an unregistered no-action.
	VerbNoop Verb = "noop"
)

// registry is the closed allowlist. A verb absent from this map cannot be
// executed by any resolution.
var registry = map[Verb]struct{}{
	VerbQueueAdd:                     {},
	VerbIssueRemoveBlockedBy:         {},
	VerbAutonomousResume:             {},
	VerbAutonomousRescan:             {},
	VerbAutonomousComplete:           {},
	VerbAutonomousClearIssueFailures: {},
	VerbProjectSyncStatus:            {},
	VerbIssueClose:                   {},
	VerbBudgetRaiseCeiling:           {},
	VerbRunRetryWithEscalation:       {},
	VerbIssueApproveArchitecture:     {},
	VerbDependabotEnableAlerts:       {},
	VerbWorkspaceAddRepo:             {},
	VerbBlockedFindingClear:          {},
	VerbIssueRerunPostMerge:          {},
	VerbIssueCloseRemainder:          {},
	VerbPRUpdateBranch:               {},
	VerbDoctorApplyRemedy:            {},
	VerbDoctorRecheck:                {},
	VerbProviderKeyChoose:            {},
	VerbNoop:                         {},
}

// IsRegisteredVerb reports whether v is in the closed allowlist.
func IsRegisteredVerb(v string) bool {
	_, ok := registry[v]
	return ok
}

// cliExecutableVerbs is the subset of registered verbs a standalone CLI
// process can execute without a daemon connection — the deterministic,
// file-based verbs cliVerbExecutor implements directly
// (cmd/nightgauge/attention.go). Every other registered verb needs the live
// scheduler/GitHub clients only the daemon (or the VSCode extension's private
// IPC connection) holds.
//
// workspace.addRepo is deliberately NOT here despite writing a file. Resolving
// the repository's project board goes through the authoritative repo→project
// resolver, which reads config and can reach the forge; a standalone CLI
// process would either duplicate that resolution or write an entry with no
// project number — the `project_number: 0` misroute the writer exists to
// prevent. It is daemon-executed for the resolver, not for the write.
//
// The two doctor verbs are here because the remedy engine they drive is the
// same one `nightgauge doctor --fix` runs in a plain CLI process: it needs the
// workspace's config and credential, not a daemon. providerKey.choose is here
// because it writes one machine-state file under a cross-process lock, which a
// running daemon reads at its next check.
var cliExecutableVerbs = map[Verb]struct{}{
	VerbNoop:                   {},
	VerbBudgetRaiseCeiling:     {},
	VerbRunRetryWithEscalation: {},
	VerbDoctorApplyRemedy:      {},
	VerbDoctorRecheck:          {},
	VerbProviderKeyChoose:      {},
}

// IsCLIExecutableVerb reports whether v can be executed by a standalone CLI
// process with no daemon connection (attention show's executability
// annotation, #263).
func IsCLIExecutableVerb(v string) bool {
	_, ok := cliExecutableVerbs[v]
	return ok
}

// RegisteredVerbs returns the sorted allowlist, for diagnostics and tests.
func RegisteredVerbs() []string {
	out := make([]string, 0, len(registry))
	for v := range registry {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// ValidateOption re-validates a resolve against the persisted request and the
// registry (ADR 015 §J defense-in-depth). It returns the resolved option on
// success, or an error when the option id is unknown or its verb is not
// registered. Callers surface a generic client error (§J error hygiene) and log
// the detail.
func ValidateOption(req *DecisionRequest, optionID string) (Option, error) {
	opt := req.FindOption(optionID)
	if opt == nil {
		return Option{}, fmt.Errorf("attention: option %q is not declared on request %s", optionID, req.ID)
	}
	if !IsRegisteredVerb(opt.Verb) {
		return Option{}, fmt.Errorf("attention: option %q binds unregistered verb %q", optionID, opt.Verb)
	}
	return *opt, nil
}

// VerbExecutor executes a registered verb with the option's bounded args
// against the request's context. It is implemented by surfaces that hold the
// capabilities a verb needs: the IPC server (scheduler + GitHub clients) is the
// full executor; the CLI provides a subset. An executor MUST reject any verb it
// cannot perform rather than silently succeed.
//
// The store calls ExecuteVerb BEFORE it applies and persists the resolution
// (CAS): a verb failure short-circuits Resolve's error return and the request
// stays untouched — open, unpersisted, unjournaled — instead of being
// silently consumed.
type VerbExecutor interface {
	ExecuteVerb(ctx context.Context, req *DecisionRequest, opt Option) error
}

// VerbExecutionError reports a verb that failed to apply. Retryable
// distinguishes a transient condition the SAME surface can clear (e.g. the
// daemon starts) from one it fundamentally cannot (e.g. this CLI process has
// no code path for this verb at all).
type VerbExecutionError struct {
	Verb      string
	Retryable bool
	Err       error
}

// Error implements error.
func (e *VerbExecutionError) Error() string {
	how := "not retryable from this surface"
	if e.Retryable {
		how = "retryable — retry once the condition clears"
	}
	return fmt.Sprintf("verb %q failed (%s): %v", e.Verb, how, e.Err)
}

// Unwrap supports errors.Is/errors.As against the wrapped cause.
func (e *VerbExecutionError) Unwrap() error { return e.Err }

// resolverKey is the context key of the actor behind a resolution.
type resolverKey struct{}

// WithResolver carries the validated actor of a resolution to its verb. The
// request cannot: Lifecycle.Resolved is written only after the verb returns.
func WithResolver(ctx context.Context, actor string) context.Context {
	return context.WithValue(ctx, resolverKey{}, actor)
}

// ResolverFrom returns the actor WithResolver put on ctx, or "" when the verb
// was not run by a resolution (an expiry's default action).
func ResolverFrom(ctx context.Context) string {
	actor, _ := ctx.Value(resolverKey{}).(string)
	return actor
}

// NoopExecutor records resolutions without side effects. Used by read-only
// surfaces and tests; every verb is a no-op (still registry-validated upstream).
type NoopExecutor struct{}

// ExecuteVerb implements VerbExecutor.
func (NoopExecutor) ExecuteVerb(_ context.Context, _ *DecisionRequest, _ Option) error {
	return nil
}

// --- dependabot.enableAlerts (#344) -----------------------------------------

// ErrVerbTargetNotConfigured reports a resolution whose target repository is
// not in the configured repo list.
//
// It is a SECURITY refusal, not a lookup miss. The verb performs a real
// mutation on a real repository with the fleet's own credential, so the set of
// repositories it may touch has to come from configuration — the thing an
// operator edits deliberately — and never from the request being resolved.
var ErrVerbTargetNotConfigured = errors.New("attention: verb target repository is not in the configured repo list")

// ErrVerbArgsNotAccepted reports arguments supplied to a verb whose contract is
// that it takes none.
//
// Rejecting rather than ignoring is the point: an ignored argument is a silent
// invitation to add policy later at the surface, which is exactly how a bounded
// verb becomes a general one. If this verb ever needs a parameter, it has to be
// declared here and defended here.
var ErrVerbArgsNotAccepted = errors.New("attention: this verb accepts no arguments")

// DependabotAlertEnabler is the single forge capability
// dependabot.enableAlerts needs.
//
// Declared as a one-method interface rather than taken as a whole forge client
// so the verb layer depends on the one operation it performs: an executor that
// can enable scanning cannot, through this seam, also close an issue or push a
// branch. The daemon passes its forge adapter; tests pass a recorder.
type DependabotAlertEnabler interface {
	EnableSecurityAlerts(ctx context.Context, owner, repo string) error
}

// RepoInConfiguredSet reports whether repo is in the configured repo list,
// matching on the canonical "owner/name" spec or on the bare name so a manifest
// entry written either way counts.
//
// It is the verb-side twin of sweep.WorkspaceInput.Covers and MUST agree with
// it: the sweep decides which repos may be carded, and this decides which
// carded repos may be acted on. If the two matchers disagree, the producer
// emits a card whose repair button the executor then refuses — a dead
// affordance on the one card that exists to have a working one. They are
// separate functions only because the sweep package imports this one and not
// the reverse; sweep's dependabotcoverage_test.go pins them to the same answers.
func RepoInConfiguredSet(configured []string, repo string) bool {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return false
	}
	for _, c := range configured {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if strings.EqualFold(c, repo) {
			return true
		}
		if i := strings.Index(c, "/"); i >= 0 && strings.EqualFold(c[i+1:], repo) {
			return true
		}
		if i := strings.Index(repo, "/"); i >= 0 && strings.EqualFold(c, repo[i+1:]) {
			return true
		}
	}
	return false
}

// ExecuteEnableAlerts is the ONLY implementation of the
// dependabot.enableAlerts verb, so no surface can re-derive its target
// differently.
//
// Four refusals guard one mutation, in this order:
//
//  1. the option must actually bind this verb (a mis-dispatched arm must not
//     silently perform a repository mutation);
//  2. the option must carry NO arguments — the verb takes no caller-supplied
//     policy at all, so anything present means the caller believes it can steer
//     something it cannot;
//  3. the target is req.Context.Repo, the repository the PRODUCER declared when
//     it raised the card, never anything read from the resolve payload;
//  4. that target must be in the configured repo list.
//
// (3) is what actually closes the hole and (4) is defense in depth: even a
// store write that somehow carried a foreign repo cannot reach the forge unless
// configuration already covers it.
func ExecuteEnableAlerts(ctx context.Context, enabler DependabotAlertEnabler, req *DecisionRequest, opt Option, configuredRepos []string) error {
	if req == nil {
		return fmt.Errorf("attention: %s requires the persisted request", VerbDependabotEnableAlerts)
	}
	if opt.Verb != VerbDependabotEnableAlerts {
		return fmt.Errorf("attention: %s executor invoked for verb %q", VerbDependabotEnableAlerts, opt.Verb)
	}
	if len(opt.Args) > 0 {
		return fmt.Errorf("%w: %s was given %d", ErrVerbArgsNotAccepted, VerbDependabotEnableAlerts, len(opt.Args))
	}

	repo := strings.TrimSpace(req.Context.Repo)
	if repo == "" {
		return fmt.Errorf("attention: %s: request %s names no repository", VerbDependabotEnableAlerts, req.ID)
	}
	if !RepoInConfiguredSet(configuredRepos, repo) {
		return fmt.Errorf("%w: %q", ErrVerbTargetNotConfigured, repo)
	}

	owner, name, found := strings.Cut(repo, "/")
	if !found || owner == "" || name == "" || strings.Contains(name, "/") {
		return fmt.Errorf("attention: %s target %q is not owner/name", VerbDependabotEnableAlerts, repo)
	}
	if enabler == nil {
		// A surface that cannot perform the verb must say so rather than
		// succeed: the store CAS-resolves only after the verb returns nil, so a
		// silent success here would consume the card and leave scanning off.
		return fmt.Errorf("attention: %s is not available on this surface", VerbDependabotEnableAlerts)
	}
	return enabler.EnableSecurityAlerts(ctx, owner, name)
}

// --- workspace.addRepo (#706) -----------------------------------------------

// ErrVerbTargetAlreadyConfigured reports a workspace.addRepo resolution whose
// target repository is already in the configured repo list.
//
// It is the inverse of ErrVerbTargetNotConfigured and, unlike it, is a
// nothing-to-do refusal rather than a security one: the card exists only while
// the repository is uncovered, so a target that is already configured means the
// condition was repaired by something else between the sweep and the click.
// Refusing keeps the store from CAS-resolving a card whose repair never ran.
var ErrVerbTargetAlreadyConfigured = errors.New("attention: verb target repository is already in the configured repo list")

// WorkspaceRepoAdder is the single capability workspace.addRepo needs.
//
// One method rather than a whole manifest client, for the same reason
// DependabotAlertEnabler is: an executor that can bring a repository under
// management cannot, through this seam, also remove one or rewrite routing.
// The daemon passes an implementation backed by the deterministic manifest
// writer; tests pass a recorder.
type WorkspaceRepoAdder interface {
	AddWorkspaceRepo(ctx context.Context, repo string) error
}

// ExecuteAddRepo performs workspace.addRepo against the request's declared
// target, enforcing the four properties the verb promises:
//
//  1. the option carries no arguments,
//  2. the target comes from the persisted request's Context.Repo and nowhere
//     else,
//  3. that target must NOT already be in the configured repo list, and
//  4. a surface without the capability fails loudly rather than succeeding.
//
// (4) matters more here than it reads: the store CAS-resolves only after the
// verb returns nil, so a silent success would consume the card and leave the
// repository exactly as unwatched as before — with the one affordance that
// could have fixed it now gone.
func ExecuteAddRepo(ctx context.Context, adder WorkspaceRepoAdder, req *DecisionRequest, opt Option, configuredRepos []string) error {
	if req == nil {
		return fmt.Errorf("attention: %s requires the persisted request", VerbWorkspaceAddRepo)
	}
	if opt.Verb != VerbWorkspaceAddRepo {
		return fmt.Errorf("attention: %s executor invoked for verb %q", VerbWorkspaceAddRepo, opt.Verb)
	}
	if len(opt.Args) > 0 {
		return fmt.Errorf("%w: %s was given %d", ErrVerbArgsNotAccepted, VerbWorkspaceAddRepo, len(opt.Args))
	}

	repo := strings.TrimSpace(req.Context.Repo)
	if repo == "" {
		return fmt.Errorf("attention: %s: request %s names no repository", VerbWorkspaceAddRepo, req.ID)
	}
	if RepoInConfiguredSet(configuredRepos, repo) {
		return fmt.Errorf("%w: %q", ErrVerbTargetAlreadyConfigured, repo)
	}
	if adder == nil {
		return fmt.Errorf("attention: %s is not available on this surface", VerbWorkspaceAddRepo)
	}
	return adder.AddWorkspaceRepo(ctx, repo)
}

// --- blocked.clearFinding (#1147) -------------------------------------------

// BlockedFindingClearer is the single capability blocked.clearFinding needs.
//
// One method, for the same reason DependabotAlertEnabler and WorkspaceRepoAdder
// are one method each: an executor that can retract a hold on one issue cannot,
// through this seam, also read findings, write them, or touch a different
// issue's state. The daemon passes an implementation that deletes the recorded
// file under the repo's own root; tests pass a recorder.
//
// Clearing something that is already gone is SUCCESS, not an error. Two
// surfaces can resolve the same card, and a run can be re-dispatched between a
// click and its execution — an implementation that reported "no such file" as a
// failure would leave an un-resolvable card in front of an operator whose
// blocker really is cleared.
type BlockedFindingClearer interface {
	ClearBlockedFinding(ctx context.Context, repo string, issue int) error
}

// ExecuteClearBlockedFinding performs blocked.clearFinding against the
// request's declared target, enforcing the four properties the verb promises:
//
//  1. the option must actually bind this verb,
//  2. the option carries no arguments,
//  3. BOTH halves of the target — repository and issue — come from the
//     persisted request's Context and nowhere else, and the repository must be
//     in the configured set, and
//  4. a surface without the capability fails loudly rather than succeeding.
//
// (3) is stricter than the two verbs it is modelled on, because this verb's
// target has two coordinates rather than one. A caller-supplied issue number
// would let any local process retract the hold on an arbitrary issue in a
// configured repo and send it straight back into the wall it stopped at.
//
// (4) matters for the reason it does everywhere else here: the store
// CAS-resolves only after the verb returns nil, so a silent success would
// consume the card and leave the issue deferring forever with the one
// affordance that could have cleared it now gone.
func ExecuteClearBlockedFinding(ctx context.Context, clearer BlockedFindingClearer, req *DecisionRequest, opt Option, configuredRepos []string) error {
	if req == nil {
		return fmt.Errorf("attention: %s requires the persisted request", VerbBlockedFindingClear)
	}
	if opt.Verb != VerbBlockedFindingClear {
		return fmt.Errorf("attention: %s executor invoked for verb %q", VerbBlockedFindingClear, opt.Verb)
	}
	if len(opt.Args) > 0 {
		return fmt.Errorf("%w: %s was given %d", ErrVerbArgsNotAccepted, VerbBlockedFindingClear, len(opt.Args))
	}

	repo := strings.TrimSpace(req.Context.Repo)
	if repo == "" {
		return fmt.Errorf("attention: %s: request %s names no repository", VerbBlockedFindingClear, req.ID)
	}
	if req.Context.Issue <= 0 {
		return fmt.Errorf("attention: %s: request %s names no issue", VerbBlockedFindingClear, req.ID)
	}
	if !RepoInConfiguredSet(configuredRepos, repo) {
		return fmt.Errorf("%w: %q", ErrVerbTargetNotConfigured, repo)
	}
	if clearer == nil {
		return fmt.Errorf("attention: %s is not available on this surface", VerbBlockedFindingClear)
	}
	return clearer.ClearBlockedFinding(ctx, repo, req.Context.Issue)
}

// --- issue.rerunPostMerge (#3081) -------------------------------------------

// PostMergeRerunner is the capability issue.rerunPostMerge needs, split in two
// halves (#3353). ResolveRerunTarget is one forge read and runs inside the
// store's lock, under its verb deadline. RunPostMergeRerun is the whole
// post-merge hook, which polls main for up to twenty minutes; it never runs
// inside the lock. It returns nil only when the hook left the validation
// marker, so the card survives otherwise to say the dependency is still held.
type PostMergeRerunner interface {
	ResolveRerunTarget(ctx context.Context, repo string, issue int) (int, error)
	RunPostMergeRerun(ctx context.Context, repo string, issue, pr int) error
}

// VerbQueuedError is the verb result that means "accepted, running in the
// background" (#3353). Store.Resolve treats every verb error as "do not
// transition", so the card stays open and unpersisted; the surface that
// receives this error starts the slow half, reports success to its caller, and
// resolves the card itself once the work succeeds.
type VerbQueuedError struct {
	Repo  string
	Issue int
	PR    int
}

func (e *VerbQueuedError) Error() string {
	return fmt.Sprintf("attention: %s for %s#%d (PR #%d) is queued", VerbIssueRerunPostMerge, e.Repo, e.Issue, e.PR)
}

// VerbCauseError is a verb failure whose cause is safe to show the caller
// (#3353): it names a repository, issue, pull request and forge error the
// operator already owns, never option or verb internals (§J). Surfaces pass it
// through instead of collapsing it into a generic message.
type VerbCauseError struct {
	Cause string
}

func (e *VerbCauseError) Error() string { return e.Cause }

// ExecuteRerunPostMerge is the ONLY implementation of the issue.rerunPostMerge
// verb. It refuses a mis-bound option, any argument, a request that names no
// repository or issue, a repository outside the configured set, and a surface
// without the capability — the same refusals as ExecuteClearBlockedFinding,
// for the same reasons. It then resolves the closing merge synchronously and
// returns *VerbQueuedError: the hook itself is the caller's to run outside the
// lock (#3353). A failed target read returns *VerbCauseError.
func ExecuteRerunPostMerge(ctx context.Context, runner PostMergeRerunner, req *DecisionRequest, opt Option, configuredRepos []string) error {
	if req == nil {
		return fmt.Errorf("attention: %s requires the persisted request", VerbIssueRerunPostMerge)
	}
	if opt.Verb != VerbIssueRerunPostMerge {
		return fmt.Errorf("attention: %s executor invoked for verb %q", VerbIssueRerunPostMerge, opt.Verb)
	}
	if len(opt.Args) > 0 {
		return fmt.Errorf("%w: %s was given %d", ErrVerbArgsNotAccepted, VerbIssueRerunPostMerge, len(opt.Args))
	}
	repo := strings.TrimSpace(req.Context.Repo)
	if repo == "" {
		return fmt.Errorf("attention: %s: request %s names no repository", VerbIssueRerunPostMerge, req.ID)
	}
	if req.Context.Issue <= 0 {
		return fmt.Errorf("attention: %s: request %s names no issue", VerbIssueRerunPostMerge, req.ID)
	}
	if !RepoInConfiguredSet(configuredRepos, repo) {
		return fmt.Errorf("%w: %q", ErrVerbTargetNotConfigured, repo)
	}
	if runner == nil {
		return fmt.Errorf("attention: %s is not available on this surface", VerbIssueRerunPostMerge)
	}
	pr, err := runner.ResolveRerunTarget(ctx, repo, req.Context.Issue)
	if err != nil {
		return &VerbCauseError{Cause: err.Error()}
	}
	return &VerbQueuedError{Repo: repo, Issue: req.Context.Issue, PR: pr}
}

// --- issue.closeRemainder (#3487) -------------------------------------------

// ProducerNotPipelineActionable is the producer of the card that may offer
// issue.closeRemainder.
const ProducerNotPipelineActionable = "not-pipeline-actionable"

// RemainderCriterion is one open criterion and the judge's evidence line, as
// the close option's args carry it.
type RemainderCriterion struct {
	Text     string `json:"text"`
	Evidence string `json:"evidence"`
}

// RemainderCloser is the single capability issue.closeRemainder needs. An
// issue already closed is success. It is not given the resolver: that actor is
// an OS account, an email or a surface label, and the close is public.
type RemainderCloser interface {
	CloseRemainder(ctx context.Context, repo string, issue, pr int, fingerprint string, criteria []RemainderCriterion) error
}

// ExecuteCloseRemainder is the ONLY implementation of issue.closeRemainder.
// It refuses another verb, another producer's card, a target the card does
// not name or configuration does not cover, any undeclared or missing
// argument, a resolution with no resolver (an expiry is nobody's decision),
// and a surface without the capability.
func ExecuteCloseRemainder(ctx context.Context, closer RemainderCloser, req *DecisionRequest, opt Option, configuredRepos []string) error {
	if req == nil {
		return fmt.Errorf("attention: %s requires the persisted request", VerbIssueCloseRemainder)
	}
	if opt.Verb != VerbIssueCloseRemainder {
		return fmt.Errorf("attention: %s executor invoked for verb %q", VerbIssueCloseRemainder, opt.Verb)
	}
	if req.Producer != ProducerNotPipelineActionable {
		return fmt.Errorf("attention: %s is not offered by producer %q", VerbIssueCloseRemainder, req.Producer)
	}
	repo := strings.TrimSpace(req.Context.Repo)
	if repo == "" {
		return fmt.Errorf("attention: %s: request %s names no repository", VerbIssueCloseRemainder, req.ID)
	}
	if req.Context.Issue <= 0 {
		return fmt.Errorf("attention: %s: request %s names no issue", VerbIssueCloseRemainder, req.ID)
	}
	if !RepoInConfiguredSet(configuredRepos, repo) {
		return fmt.Errorf("%w: %q", ErrVerbTargetNotConfigured, repo)
	}
	var args struct {
		PR          int                  `json:"pr"`
		Criteria    []RemainderCriterion `json:"criteria"`
		Fingerprint string               `json:"remainder_fingerprint"`
	}
	// Args hold Go values before the store round-trips them and decoded JSON
	// after, so both are read through JSON.
	raw, err := json.Marshal(opt.Args)
	if err != nil {
		return fmt.Errorf("attention: %s args: %w", VerbIssueCloseRemainder, err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&args); err != nil {
		return fmt.Errorf("attention: %s accepts only pr, criteria and remainder_fingerprint: %w", VerbIssueCloseRemainder, err)
	}
	if args.PR <= 0 {
		return fmt.Errorf("attention: %s: request %s names no partial pull request", VerbIssueCloseRemainder, req.ID)
	}
	if args.Fingerprint == "" {
		return fmt.Errorf("attention: %s: request %s has no remainder fingerprint", VerbIssueCloseRemainder, req.ID)
	}
	if len(args.Criteria) == 0 {
		return fmt.Errorf("attention: %s: request %s lists no open criteria", VerbIssueCloseRemainder, req.ID)
	}
	if ResolverFrom(ctx) == "" {
		return fmt.Errorf("attention: %s needs the person who decided", VerbIssueCloseRemainder)
	}
	if closer == nil {
		return fmt.Errorf("attention: %s is not available on this surface", VerbIssueCloseRemainder)
	}
	if err := closer.CloseRemainder(ctx, repo, req.Context.Issue, args.PR, args.Fingerprint, args.Criteria); err != nil {
		return &VerbCauseError{Cause: err.Error()}
	}
	return nil
}

// --- pr.updateBranch (#1575) ------------------------------------------------

// PullRequestBranchUpdater is the single forge capability pr.updateBranch
// needs.
//
// One method, for the same reason DependabotAlertEnabler, WorkspaceRepoAdder
// and BlockedFindingClearer are one method each: an executor that can bring a
// pull request up to date with its base cannot, through this seam, also merge
// it, close it, approve it or push to it. The daemon passes an implementation
// backed by the forge's update-branch call; tests pass a recorder.
//
// A PR that is ALREADY up to date is SUCCESS, not an error. Two surfaces can
// resolve the same card, and the base branch can stop moving between the sweep
// and the click — an implementation that reported "nothing to update" as a
// failure would leave an un-resolvable card in front of an operator whose PR is
// genuinely mergeable.
//
// The pr-merge stage runner uses it too (#4362). nil means the forge accepted
// the update; the head may move later. An implementation wraps
// github.ErrUpdateBranchConflict for a conflict and forge.ErrRateLimited for a
// rate limit, because the runner treats each differently from other errors.
//
// expectedHeadSHA is the head commit the caller judged: the forge must refuse
// the update when the PR's head is another commit (#4367). "" means the caller
// judged no particular head, so any head is updated.
type PullRequestBranchUpdater interface {
	UpdatePRBranch(ctx context.Context, owner, repo string, number int, expectedHeadSHA string) error
}

// ExecuteUpdatePRBranch is the ONLY implementation of the pr.updateBranch
// verb, so no surface can re-derive its target differently.
//
// Five refusals guard one mutation, in this order:
//
//  1. the option must actually bind this verb (a mis-dispatched arm must not
//     silently push a merge commit into someone's branch);
//  2. the option must carry NO arguments — the verb takes no caller-supplied
//     policy at all;
//  3. BOTH halves of the target — repository and PR number — come from the
//     persisted request's Context and nowhere else;
//  4. the repository must be in the configured repo list; and
//  5. a surface without the capability fails loudly rather than succeeding.
//
// (3) is what actually closes the hole: a caller-supplied PR number would turn
// a card about one stale dependabot PR into a general "merge base into any PR
// in a configured repo" primitive. (4) is defense in depth, and (5) matters for
// the reason it does everywhere else here — the store CAS-resolves only after
// the verb returns nil, so a silent success would consume the card and leave
// the PR exactly as stuck as before, with the one affordance that could have
// fixed it now gone.
func ExecuteUpdatePRBranch(ctx context.Context, updater PullRequestBranchUpdater, req *DecisionRequest, opt Option, configuredRepos []string) error {
	if req == nil {
		return fmt.Errorf("attention: %s requires the persisted request", VerbPRUpdateBranch)
	}
	if opt.Verb != VerbPRUpdateBranch {
		return fmt.Errorf("attention: %s executor invoked for verb %q", VerbPRUpdateBranch, opt.Verb)
	}
	if len(opt.Args) > 0 {
		return fmt.Errorf("%w: %s was given %d", ErrVerbArgsNotAccepted, VerbPRUpdateBranch, len(opt.Args))
	}

	repo := strings.TrimSpace(req.Context.Repo)
	if repo == "" {
		return fmt.Errorf("attention: %s: request %s names no repository", VerbPRUpdateBranch, req.ID)
	}
	if req.Context.PR <= 0 {
		return fmt.Errorf("attention: %s: request %s names no pull request", VerbPRUpdateBranch, req.ID)
	}
	if !RepoInConfiguredSet(configuredRepos, repo) {
		return fmt.Errorf("%w: %q", ErrVerbTargetNotConfigured, repo)
	}

	owner, name, found := strings.Cut(repo, "/")
	if !found || owner == "" || name == "" || strings.Contains(name, "/") {
		return fmt.Errorf("attention: %s target %q is not owner/name", VerbPRUpdateBranch, repo)
	}
	if updater == nil {
		return fmt.Errorf("attention: %s is not available on this surface", VerbPRUpdateBranch)
	}
	// The card records no head commit, so there is none to expect.
	return updater.UpdatePRBranch(ctx, owner, name, req.Context.PR, "")
}

// --- doctor.applyRemedy and doctor.recheck (ADR-025 § 7) --------------------

// DoctorProducer is the producer id of the doctor sweep producer
// (sweep/doctor.go). It lives here because the doctor verbs refuse a card any
// other producer raised.
const DoctorProducer = "doctor"

// DoctorOptionArgFingerprint and DoctorOptionArgRemedyID are the only
// argument names the doctor verbs accept.
const (
	DoctorOptionArgFingerprint = "fingerprint"
	DoctorOptionArgRemedyID    = "remedyId"
)

var (
	doctorCheckPattern       = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	doctorFingerprintPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)
	doctorRemedyIDPattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

// ErrDoctorFindingStillPresent reports a doctor verb that ran but left the
// finding in place: a remedy that did not verify, or a re-check that still
// sees the fingerprint. The card stays open, because the store resolves a
// card only after its verb returns nil.
var ErrDoctorFindingStillPresent = errors.New("attention: the doctor finding is still present")

// DoctorCardKey is the idempotency key of the card for one finding: the
// owning check and the finding's fingerprint. The doctor verbs read the check
// back from it, so the check never travels as an argument.
func DoctorCardKey(check, fingerprint string) string {
	return DoctorProducer + ":" + check + ":" + fingerprint
}

// ParseDoctorCardKey is DoctorCardKey's inverse. ok is false for a key that
// does not name a well-formed check and fingerprint.
func ParseDoctorCardKey(key string) (check, fingerprint string, ok bool) {
	rest, found := strings.CutPrefix(key, DoctorProducer+":")
	if !found {
		return "", "", false
	}
	check, fingerprint, found = strings.Cut(rest, ":")
	if !found || !doctorCheckPattern.MatchString(check) || !doctorFingerprintPattern.MatchString(fingerprint) {
		return "", "", false
	}
	return check, fingerprint, true
}

// DoctorRemedyOutcome is the remedy engine's verified outcome for one apply,
// as the doctor package's Outcome string ("fixed", "stale", "still-present",
// "blocked", "conflict", "skipped") and its redacted detail.
type DoctorRemedyOutcome struct {
	Outcome string
	Detail  string
}

// DoctorRemedyRunner is the remedy-engine capability the doctor verbs need.
// The attention package cannot import the doctor package (doctor depends on
// it), so the sweep package supplies the implementation over doctor.Fixer.
//
// ApplyRemedy re-runs the check, returns `stale` when the fingerprint is gone,
// and otherwise applies and verifies the remedy with the caller's consent
// (Fixer.ApplyFingerprint with confirmed=true). Recheck reports whether the
// check still produces the fingerprint; an error means the check could not
// answer.
type DoctorRemedyRunner interface {
	ApplyRemedy(ctx context.Context, check, fingerprint, remedyID string) (DoctorRemedyOutcome, error)
	Recheck(ctx context.Context, check, fingerprint string) (bool, error)
}

// doctorCardTarget validates what both doctor verbs share and returns the
// check and fingerprint the persisted card names. want lists the argument
// names the verb requires, and the option must carry exactly those.
func doctorCardTarget(req *DecisionRequest, opt Option, verb string, want ...string) (string, string, error) {
	if req == nil {
		return "", "", fmt.Errorf("attention: %s requires the persisted request", verb)
	}
	if opt.Verb != verb {
		return "", "", fmt.Errorf("attention: %s executor invoked for verb %q", verb, opt.Verb)
	}
	if req.Producer != DoctorProducer {
		return "", "", fmt.Errorf("attention: %s refuses a card raised by producer %q", verb, req.Producer)
	}
	check, fingerprint, ok := ParseDoctorCardKey(req.IdempotencyKey)
	if !ok {
		return "", "", fmt.Errorf("attention: %s: request %s does not name a doctor finding", verb, req.ID)
	}
	if len(opt.Args) != len(want) {
		return "", "", fmt.Errorf("%w: %s takes exactly %s, was given %d argument(s)",
			ErrVerbArgsNotAccepted, verb, strings.Join(want, " and "), len(opt.Args))
	}
	for _, name := range want {
		if _, ok := opt.Args[name].(string); !ok {
			return "", "", fmt.Errorf("%w: %s requires the string argument %q", ErrVerbArgsNotAccepted, verb, name)
		}
	}
	if opt.Args[DoctorOptionArgFingerprint] != fingerprint {
		return "", "", fmt.Errorf("attention: %s: the option's fingerprint does not match request %s", verb, req.ID)
	}
	return check, fingerprint, nil
}

// ExecuteDoctorApplyRemedy is the ONLY implementation of the
// doctor.applyRemedy verb. It refuses, in order: the wrong verb; a card the
// doctor producer did not raise; a card key that names no finding; any
// argument other than exactly the fingerprint and remedy ID; a fingerprint
// that is not the card's; a malformed remedy ID; and a surface without the
// remedy engine. It succeeds when the engine verifies the finding gone:
// `fixed`, or `stale` (the check no longer reports it, so the card is moot).
// Every other outcome fails, so the card stays open.
func ExecuteDoctorApplyRemedy(ctx context.Context, runner DoctorRemedyRunner, req *DecisionRequest, opt Option) error {
	check, fingerprint, err := doctorCardTarget(req, opt, VerbDoctorApplyRemedy,
		DoctorOptionArgFingerprint, DoctorOptionArgRemedyID)
	if err != nil {
		return err
	}
	remedyID, _ := opt.Args[DoctorOptionArgRemedyID].(string)
	if !doctorRemedyIDPattern.MatchString(remedyID) {
		return fmt.Errorf("%w: %s: malformed remedy ID %q", ErrVerbArgsNotAccepted, VerbDoctorApplyRemedy, remedyID)
	}
	if runner == nil {
		return fmt.Errorf("attention: %s is not available on this surface", VerbDoctorApplyRemedy)
	}
	out, err := runner.ApplyRemedy(ctx, check, fingerprint, remedyID)
	if err != nil {
		return fmt.Errorf("attention: %s %s/%s: %w", VerbDoctorApplyRemedy, check, remedyID, err)
	}
	switch out.Outcome {
	case "fixed", "stale":
		return nil
	case "still-present":
		return fmt.Errorf("%w: %s %s/%s: %s", ErrDoctorFindingStillPresent, VerbDoctorApplyRemedy, check, remedyID, out.Detail)
	default:
		return fmt.Errorf("attention: %s %s/%s was not applied (%s): %s",
			VerbDoctorApplyRemedy, check, remedyID, out.Outcome, out.Detail)
	}
}

// ExecuteDoctorRecheck is the ONLY implementation of the doctor.recheck verb.
// Its refusals match ExecuteDoctorApplyRemedy's, with the fingerprint as the
// only argument. It succeeds only when the re-run check no longer reports the
// fingerprint.
func ExecuteDoctorRecheck(ctx context.Context, runner DoctorRemedyRunner, req *DecisionRequest, opt Option) error {
	check, fingerprint, err := doctorCardTarget(req, opt, VerbDoctorRecheck, DoctorOptionArgFingerprint)
	if err != nil {
		return err
	}
	if runner == nil {
		return fmt.Errorf("attention: %s is not available on this surface", VerbDoctorRecheck)
	}
	present, err := runner.Recheck(ctx, check, fingerprint)
	if err != nil {
		return fmt.Errorf("attention: %s %s: %w", VerbDoctorRecheck, check, err)
	}
	if present {
		return fmt.Errorf("%w: %s still reports it", ErrDoctorFindingStillPresent, check)
	}
	return nil
}
