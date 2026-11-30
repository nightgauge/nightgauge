package sweep

// Producer: human gate (issue #91).
//
// The pipeline's own finished output can sit idle indefinitely. A PR that is
// green but unmergeable — review required, merge conflict, stale base — is work
// that is DONE and waiting on a person who has not been told.
//
// There was a near-miss already in the tree: the orchestrator's
// `branch-protection` producer raises exactly this card, but only when a run
// reaches its merge stage and punts. A PR opened by a human, or by a run that
// has since ended, was invisible to it. This producer closes that hole from the
// repo scan, and defers to the run-scoped one whenever both can see the same PR
// (Input.OpenRequestForPR) so the operator gets one card, not two.

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/pkg/types"
)

// ProducerHumanGate is the stable producer id.
const ProducerHumanGate = "human-gate"

// producerBranchProtection is the run-scoped producer this one defers to. It
// lives in internal/orchestrator; duplicating the literal here is deliberate,
// because importing the orchestrator from a producer would invert the
// dependency and drag the scheduler into every sweep.
const producerBranchProtection = "branch-protection"

// HumanGateMaxIndividual is how many blocked PRs are carded individually
// before the producer collapses them into one. A repo with thirty stale green
// PRs does not have thirty decisions to make; it has one backlog problem, and
// thirty cards would bury every other card in the inbox.
const HumanGateMaxIndividual = 5

// HumanGateMaxInspect bounds the producer's forge traffic. The sweep runs on
// activation, on refresh, and on a timer, so an unbounded scan of a busy repo
// would be a recurring cost with no ceiling.
const HumanGateMaxInspect = 50

// HumanGate reports open PRs that are green and waiting on a person.
type HumanGate struct {
	// MaxIndividual overrides HumanGateMaxIndividual. Zero uses the default.
	MaxIndividual int
	// Now overrides the clock (tests).
	Now func() time.Time
}

func init() { Default.Register(&HumanGate{}) }

// Name implements Producer.
func (p *HumanGate) Name() string { return ProducerHumanGate }

func (p *HumanGate) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *HumanGate) maxIndividual() int {
	if p.MaxIndividual > 0 {
		return p.MaxIndividual
	}
	return HumanGateMaxIndividual
}

// Evaluate implements Producer.
func (p *HumanGate) Evaluate(ctx context.Context, in Input) ([]attention.DecisionRequest, error) {
	// A repository with no open PR has nothing to classify. The GitHub adapter
	// answers that from a conditional REST read (free while the open-PR list is
	// unchanged), so the GraphQL ListPRs below — kept for the review decision,
	// merge state and check rollup REST does not report — runs only when there
	// is a PR to look at. A positive empty observation, which retracts cards.
	if probe, ok := in.Forge.PRs().(openPRProbe); ok {
		has, err := probe.HasOpenPRs(ctx, in.Owner, in.Name)
		if err != nil {
			return nil, fmt.Errorf("list open PRs for %s: %w", in.Repo, err)
		}
		if !has {
			return nil, nil
		}
	}
	prs, err := in.Forge.PRs().ListPRs(ctx, in.Owner, in.Name, "OPEN", "")
	if err != nil {
		return nil, fmt.Errorf("list open PRs for %s: %w", in.Repo, err)
	}
	if len(prs) > HumanGateMaxInspect {
		prs = prs[:HumanGateMaxInspect]
	}

	var gated []gatedPR
	for _, pr := range prs {
		gate, ok := classifyGate(pr)
		if !ok {
			continue
		}
		// The run-scoped producer already told the operator about this PR.
		if _, dup := in.OpenRequestForPR(producerBranchProtection, pr.Number); dup {
			continue
		}
		gated = append(gated, gatedPR{pr: pr, gate: gate})
	}
	if len(gated) == 0 {
		return nil, nil
	}
	sort.Slice(gated, func(i, j int) bool { return gated[i].pr.Number < gated[j].pr.Number })

	if len(gated) > p.maxIndividual() {
		return []attention.DecisionRequest{p.aggregate(in.Repo, gated)}, nil
	}
	out := make([]attention.DecisionRequest, 0, len(gated))
	for _, g := range gated {
		out = append(out, p.individual(in.Repo, g))
	}
	return out, nil
}

// The four stable gate codes. They are constants rather than literals because
// exactly one of them — gateCodeBehind — now selects a repair verb, so the
// string that classifies a PR and the string that decides whether the card gets
// a working button have to be the same string, not two that happen to match.
const (
	gateCodeReviewRequired   = "review_required"
	gateCodeBranchProtection = "branch_protection"
	gateCodeConflict         = "conflict"
	gateCodeBehind           = "behind"
)

// gate names why a green PR cannot merge, and who has to act.
type gate struct {
	// kind is approve when a review is the sole remaining requirement, and
	// unblock when the merge state itself is the obstacle. The distinction is
	// not cosmetic: approve means the operator IS the missing step, unblock
	// means they have to go do something first.
	kind attention.Kind
	// reason is the precise blocker, in the operator's words not the API's.
	reason string
	// code is the stable machine form, used in the fingerprint.
	code string
}

type gatedPR struct {
	pr   types.PullRequest
	gate gate
}

// classifyGate decides whether an open PR is green and blocked on a human.
//
// The boundaries matter more than the mapping. A red PR is the author's
// problem and is already visible to them — carding it is noise. A draft is not
// asking to be merged. A PR whose checks are still running has not finished
// being the pipeline's problem yet. Each of those is excluded here rather than
// filtered later, so there is exactly one place to read the rule.
func classifyGate(pr types.PullRequest) (gate, bool) {
	if pr.IsDraft {
		return gate{}, false
	}
	if strings.ToUpper(pr.State) != "OPEN" {
		return gate{}, false
	}
	// Green means the rollup says SUCCESS. An empty rollup (a repo with no CI
	// at all) is not evidence of green, and treating it as such would card
	// every open PR in a repo that has no checks.
	if strings.ToUpper(pr.CheckStatus) != "SUCCESS" {
		return gate{}, false
	}

	review := strings.ToUpper(pr.ReviewStatus)
	switch strings.ToUpper(pr.MergeStateStatus) {
	case "BLOCKED":
		if review == string(types.ReviewReviewRequired) {
			return gate{kind: attention.KindApprove, reason: "a review is required", code: gateCodeReviewRequired}, true
		}
		if review == string(types.ReviewChangesRequested) {
			// The author was told by the reviewer. Not our card to raise.
			return gate{}, false
		}
		return gate{kind: attention.KindUnblock, reason: "branch protection is blocking the merge", code: gateCodeBranchProtection}, true
	case "DIRTY":
		return gate{kind: attention.KindUnblock, reason: "the branch has merge conflicts", code: gateCodeConflict}, true
	case "BEHIND":
		return gate{kind: attention.KindUnblock, reason: "the base branch has moved on", code: gateCodeBehind}, true
	default:
		// CLEAN and HAS_HOOKS are mergeable. UNSTABLE means a check is failing
		// or pending despite the rollup. UNKNOWN means the forge has not
		// finished computing mergeability — asking again next sweep is free,
		// guessing is not. DRAFT is already excluded above.
		return gate{}, false
	}
}

// individual builds one card for one blocked PR.
func (p *HumanGate) individual(repo string, g gatedPR) attention.DecisionRequest {
	pr := g.pr
	waited := p.waitedFor(pr.CreatedAt)

	body := fmt.Sprintf("PR #%d (%s) passed CI and cannot merge: %s.\n\n", pr.Number, attention.EscapeMarkdown(pr.Title), g.gate.reason)
	if waited != "" {
		body += fmt.Sprintf("It has been open %s. ", waited)
	}
	if g.gate.code == gateCodeBehind {
		// Not "the next step is a person's" — for this one gate it no longer
		// is, and the body has to agree with the button below it.
		body += "The work is finished and the only thing between it and main is a stale base. Updating the branch from the base is one deterministic call; the option below makes it.\n"
	} else {
		body += "The work is finished; the next step is a person's.\n"
	}
	if pr.URL != "" {
		body += "\n" + pr.URL + "\n"
	}

	return attention.DecisionRequest{
		IdempotencyKey: fmt.Sprintf("%s:%s#%d", ProducerHumanGate, repo, pr.Number),
		Kind:           g.gate.kind,
		// One unit of work is stalled, not the fleet. A repo can have several
		// of these and still be shipping everything else.
		Severity:    attention.SeverityBlockingRun,
		Title:       fmt.Sprintf("PR #%d is green and waiting — %s", pr.Number, g.gate.reason),
		Body:        body,
		Fingerprint: "gate:" + g.gate.code,
		// The wait the body states in prose, carried structurally (#1582).
		OnsetAt: pr.CreatedAt,
		Context: attention.Context{
			Repo:    repo,
			PR:      pr.Number,
			Blocker: g.gate.reason,
			URL:     pr.URL,
		},
		Options:       repairOptionsFor(g.gate),
		DefaultAction: attention.ExpireNoop,
	}
}

// repairOptionsFor picks the options for one gate code.
//
// Exactly one of the four gate codes is repairable by a registered verb, and
// the split is the point rather than an implementation detail. `behind` is one
// deterministic forge call with no parameters and no judgement — the operator
// clicking dismiss on a green, behind PR was performing the same "yes, update
// it" every time — so pr.updateBranch (#1575) is the primary option and dismiss
// stays as the secondary.
//
// The other three are still dismiss-only, and for the reason Invariant 3 asks
// producers to record rather than merely assert. `review_required` needs a
// human's approving review, which is authority the fleet does not have and
// should not be given. `branch_protection` names a rule the operator configured
// deliberately; a verb that relaxed it would be the card resolving itself by
// removing the check that raised it. `conflict` needs a real merge resolution —
// judgement over content, which is the one thing a registry verb may not do.
// Each of those is a card because a person genuinely holds something the
// pipeline does not, which is exactly when a card is warranted.
func repairOptionsFor(g gate) []attention.Option {
	dismiss := attention.Option{
		ID: "dismiss", Label: "Dismiss — I've seen it",
		Verb: attention.VerbNoop, Style: attention.StyleDefault,
	}
	if g.code != gateCodeBehind {
		return []attention.Option{dismiss}
	}
	return []attention.Option{
		{
			ID:    "update-branch",
			Label: "Update the branch from the base",
			Verb:  attention.VerbPRUpdateBranch,
			Style: attention.StylePrimary,
			// NO ARGS, deliberately: the executor reads BOTH the repository
			// and the PR number from this request's Context — what this
			// producer declared when it raised the card — and requires
			// configuration to already cover the repo. An args map here would
			// be the first step toward a surface naming its own pull request.
		},
		dismiss,
	}
}

// aggregate collapses a backlog of blocked PRs into one card.
//
// The fingerprint is the set of PR numbers, so the card re-alerts when the
// backlog composition changes and stays quiet when it merely persists. Using
// the COUNT would hide a swap (one merges, another blocks) behind an unchanged
// number.
func (p *HumanGate) aggregate(repo string, gated []gatedPR) attention.DecisionRequest {
	nums := make([]string, 0, len(gated))
	var b strings.Builder
	fmt.Fprintf(&b, "%d green PRs are open and blocked on a person — more than the %d this surface cards individually.\n\n",
		len(gated), p.maxIndividual())
	for _, g := range gated {
		nums = append(nums, strconv.Itoa(g.pr.Number))
		fmt.Fprintf(&b, "- #%d %s — %s\n", g.pr.Number, attention.EscapeMarkdown(g.pr.Title), g.gate.reason)
	}
	b.WriteString("\nThis is a backlog, not a decision. Work the list down; individual cards return below the threshold.")

	return attention.DecisionRequest{
		IdempotencyKey: fmt.Sprintf("%s:%s:backlog", ProducerHumanGate, repo),
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("%d green PRs are waiting on a person in %s", len(gated), repo),
		Body:           b.String(),
		Fingerprint:    "backlog:" + strings.Join(nums, ","),
		OnsetAt:        earliestOpened(gated),
		Context: attention.Context{
			Repo:    repo,
			Blocker: fmt.Sprintf("%d green PRs blocked on a human", len(gated)),
		},
		Options: []attention.Option{
			{ID: "dismiss", Label: "Dismiss — I've seen it", Verb: attention.VerbNoop, Style: attention.StyleDefault},
		},
		DefaultAction: attention.ExpireNoop,
	}
}

// waitedFor renders how long a PR has been open, or "" when the forge did not
// give a parseable creation time.
func (p *HumanGate) waitedFor(createdAt string) string {
	ts, err := time.Parse(time.RFC3339, createdAt)
	if err != nil {
		return ""
	}
	return humanizeDuration(p.now().Sub(ts))
}

// earliestOpened is the creation time of the longest-waiting gated PR: the
// backlog has existed at least that long. "" when none parses.
func earliestOpened(gated []gatedPR) string {
	var earliest time.Time
	for _, g := range gated {
		ts, err := time.Parse(time.RFC3339, g.pr.CreatedAt)
		if err != nil {
			continue
		}
		if earliest.IsZero() || ts.Before(earliest) {
			earliest = ts
		}
	}
	if earliest.IsZero() {
		return ""
	}
	return earliest.UTC().Format(time.RFC3339)
}

// openPRProbe is the optional capability of answering "does this repository
// have an open PR?" cheaply (github.PRService.HasOpenPRs).
type openPRProbe interface {
	HasOpenPRs(ctx context.Context, owner, repo string) (bool, error)
}
