package ipc

// Action Center IPC surface (ADR 015 §E). The extension binds to the local
// DecisionRequest store through three methods — attention.list, attention.resolve,
// attention.acknowledge — plus the `attention.event` push (wired in
// SetAutonomousScheduler). resolve is the sole mutation and always terminates at
// the single Go writer, which re-validates the option against the persisted
// request AND the verb registry before executing (defense in depth, §J).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/attention/sweep"
	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/forge"
	forgetypes "github.com/nightgauge/nightgauge/internal/forge/types"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/platform"
	"github.com/nightgauge/nightgauge/internal/providerkey"
	"github.com/nightgauge/nightgauge/internal/workspacemanifest"
)

// AttentionListResult is the attention.list response — the materialized read
// model, ordered most-severe-then-newest.
type AttentionListResult struct {
	Requests []attention.DecisionRequest `json:"requests"`
}

// AttentionResolveResult is the attention.resolve response. Ok is always true
// when the method returns without error — a verb failure now short-circuits
// Resolve into a returned error before this handler ever builds a result, so
// there is no longer a way to reach this struct with a failed verb.
type AttentionResolveResult struct {
	Ok              bool `json:"ok"`
	AlreadyResolved bool `json:"alreadyResolved"`
	// Queued is true when the option's work was accepted and runs in the
	// background (#3353); the card resolves itself when that work succeeds.
	Queued bool `json:"queued,omitempty"`
}

// AttentionAcknowledgeResult is the attention.acknowledge response.
type AttentionAcknowledgeResult struct {
	Ok bool `json:"ok"`
}

// Surfaces a resolve can arrive from, used as the fallback actor label when the
// payload does not name one. The label must name the surface that ACTUALLY
// acted: "vscode" on a relayed platform resolve would be a false attribution,
// dishonest in exactly the way `$USER` was (#1418).
const (
	actorSurfaceVSCode   = "vscode"
	actorSurfacePlatform = "platform"
)

// ipcAttentionActor names who resolved a card when the payload does not
// (#1405), labelled by the surface the request arrived from (#1418).
//
// The store refuses an empty actor because the card contract requires one and
// it cannot know who the operator is. This layer does know the SHAPE of the
// caller, so it supplies that rather than letting an operator's click fail.
//
// EVERY Store.Resolve / Store.Acknowledge CALLER MUST GO THROUGH A FALLBACK
// LIKE THIS ONE, and #1418 exists because three of the four did.
// ApplyRelayedResolve passed its actor raw while its two siblings in this same
// file did not — and that one is the worst of the four to miss: a CLI resolve
// with an empty actor fails loudly, whereas a relayed one has its error acked
// as consumed and never retried (#1421), so the dashboard reports success and
// the card stays open. Loud and silent versions of one defect.
func ipcAttentionActor(actor, surface string) string {
	if strings.TrimSpace(actor) != "" {
		return actor
	}
	return surface
}

// attentionMutationTimeout bounds EVERY mutating attention IPC method
// end-to-end (#1539).
//
// An IPC method that can block forever is worse than one that fails: the CLI
// prints nothing, the sidebar spins, the daemon logs nothing (the request never
// reaches a line that logs), and the operator has no way to tell a wedged store
// from a hung socket. Both mutating verbs did exactly that — `attention resolve`
// and `attention ack` never returned while `attention list` and `attention show`,
// which take no store lock, answered instantly.
//
// The value is above the store's own worst legitimate hold — flockTimeout (30s)
// waiting on another process, plus verbTimeout (20s) running the option's verb —
// so a resolve queued behind a slow-but-healthy one still succeeds, and only a
// genuinely wedged store trips it. Asserted in
// TestAttentionMutationTimeoutExceedsTheStoresWorstHold.
// A var, not a const, only so the tests can shorten it — nothing in the
// product reassigns it.
var attentionMutationTimeout = 55 * time.Second

// withAttentionDeadline derives the bounded context every mutating handler
// runs under. It is a helper rather than a line repeated four times because a
// verb that forgets it is a verb that can hang forever, and that is invisible
// in review.
func withAttentionDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, attentionMutationTimeout)
}

// attentionStore returns the shared DecisionRequest store, or nil when no
// autonomous scheduler is attached (the store lives on it). Producers and sweeps
// use it, so they stay off in a daemon that does not own the fleet.
func (s *Server) attentionStore() *attention.Store {
	if s.autonomousScheduler == nil {
		return nil
	}
	return s.autonomousScheduler.Attention()
}

// operatorStore is the store the local list, resolve and acknowledge methods
// work on. A daemon without an autonomous scheduler (another process holds the
// lease) still holds stages for a funding decision, and `nightgauge attention`
// asks this daemon first, so it falls back to the workspace's store (#4245).
func (s *Server) operatorStore() *attention.Store {
	if store := s.attentionStore(); store != nil {
		return store
	}
	return s.scheduler.DecisionStore()
}

// handleAttentionList returns open (and optionally terminal) requests, ordered
// most-severe-then-newest.
func (s *Server) handleAttentionList(_ context.Context, raw json.RawMessage) (interface{}, error) {
	var p AttentionListParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return nil, fmt.Errorf("attention.list: parse params: %w", err)
		}
	}
	store := s.operatorStore()
	if store == nil {
		return AttentionListResult{Requests: []attention.DecisionRequest{}}, nil
	}
	reqs, err := store.List(attention.ListFilter{IncludeTerminal: p.IncludeTerminal, Repo: p.Repo})
	if err != nil {
		return nil, fmt.Errorf("attention.list: %w", err)
	}
	if reqs == nil {
		reqs = []attention.DecisionRequest{}
	}
	return AttentionListResult{Requests: reqs}, nil
}

// handleAttentionResolve applies a resolution and executes the option's verb.
// Validation failures (unknown option / unregistered verb) return a generic
// client error; details are logged internally (§J error hygiene).
func (s *Server) handleAttentionResolve(ctx context.Context, raw json.RawMessage) (interface{}, error) {
	var p AttentionResolveParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("attention.resolve: parse params: %w", err)
	}
	if p.ID == "" || p.OptionID == "" {
		return nil, fmt.Errorf("attention.resolve: id and optionId are required")
	}
	store := s.operatorStore()
	if store == nil {
		return nil, fmt.Errorf("attention.resolve: attention store not configured")
	}
	ctx, cancel := withAttentionDeadline(ctx)
	defer cancel()
	res, err := store.Resolve(ctx, p.ID, p.OptionID, ipcAttentionActor(p.Actor, actorSurfaceVSCode), p.SteerText, p.Note, s)
	if err != nil {
		log.Printf("attention.resolve: rejected id=%s option=%s: %v", p.ID, p.OptionID, err)
		// Two rejections a caller must be able to tell apart, so they are not
		// collapsed into the generic message (#1539). A busy store is transient
		// and retryable; an invalid actor is the caller's to fix and naming the
		// field is the whole point of validating it locally. Neither leaks
		// store internals — §J error hygiene is about the option/verb detail.
		if errors.Is(err, attention.ErrStoreBusy) {
			return nil, fmt.Errorf("attention.resolve: the attention store is busy — another write is in flight and did not finish within %s; retry", attentionMutationTimeout)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("attention.resolve: timed out after %s", attentionMutationTimeout)
		}
		var actorErr *attention.ActorError
		if errors.As(err, &actorErr) {
			return nil, fmt.Errorf("attention.resolve: %w", actorErr)
		}
		if s.acceptQueuedVerb(ctx, err, p.ID, p.OptionID, ipcAttentionActor(p.Actor, actorSurfaceVSCode)) {
			return AttentionResolveResult{Ok: true, Queued: true}, nil
		}
		var causeErr *attention.VerbCauseError
		if errors.As(err, &causeErr) {
			return nil, fmt.Errorf("attention.resolve: %w", causeErr)
		}
		return nil, fmt.Errorf("attention.resolve: could not resolve request")
	}
	if res.SteerErr != nil {
		log.Printf("attention.resolve: steer write failed id=%s (non-fatal): %v", p.ID, res.SteerErr)
	}
	return AttentionResolveResult{Ok: true, AlreadyResolved: res.AlreadyResolved}, nil
}

// ApplyRelayedResolve applies a platform-relayed dashboard resolution through the
// single authoritative writer, executing the option's bound verb (this server is
// the verb executor). It satisfies platform.AttentionResolver so the attention
// command consumer applies a dashboard resolve with the SAME CAS + verb +
// attention.event path as a local IPC resolve — the store's existing listener
// fan-out fires the attention.event push, so no second event emitter is added
// (ADR 015 §D/§E, #330). Option re-validation happens inside store.Resolve
// (ValidateOption against the persisted request AND the verb registry — §J
// defense in depth); an unknown option / unregistered verb returns an error and
// the request is left untouched.
//
// Two answers are refused because the relay cannot tell the operator from a
// teammate: starting a run a teammate proposed (refuseRelayedRunProposal) and
// choosing the stored provider key (refuseRelayedStoredKey, which also notes
// the refusal on the open card).
//
// A command naming a card this store does not hold is classified separately and
// returned as platform.ErrRelayedRequestNotHere — it is a misrouted command, not
// a rejected one, and this daemon never resolves it on the owner's behalf
// (#1421, ADR-019).
func (s *Server) ApplyRelayedResolve(ctx context.Context, requestID, optionID, actor, steerText string) (platform.AttentionResolveOutcome, error) {
	store := s.attentionStore()
	if store == nil {
		return platform.AttentionResolveOutcome{}, fmt.Errorf("attention store not configured")
	}
	// Bounded like the local path (#1539). This one arrives on the command
	// consumer's long-lived context, so without a deadline a wedged store would
	// stall the whole relay stream rather than one card.
	// A run a teammate proposed in a conversation starts only on this
	// machine (#1894): the relay cannot tell the operator from a teammate.
	if err := refuseRelayedRunProposal(store, requestID, optionID); err != nil {
		return platform.AttentionResolveOutcome{}, err
	}
	ctx, cancel := withAttentionDeadline(ctx)
	defer cancel()
	if err := refuseRelayedStoredKey(ctx, store, requestID, optionID); err != nil {
		return platform.AttentionResolveOutcome{}, err
	}
	res, err := store.Resolve(ctx, requestID, optionID, ipcAttentionActor(actor, actorSurfacePlatform), steerText, "", s)
	if err != nil {
		if errors.Is(err, attention.ErrRequestNotFound) {
			// #1421: the command was delivered to a daemon that does not hold
			// the card. A daemon registers under its workspace's key, so the
			// platform gives each workspace its own agent and command channel,
			// and a resolve reaches the daemon that raised the card. It still
			// lands here when the card was mirrored under an agent registered
			// without a key (a daemon or platform that predates the key): that
			// agent is the machine's, every such daemon on this machine shares
			// it, and whichever holds the stream consumes the frame.
			//
			// This daemon deliberately does NOT reach into the owning
			// workspace's store: the verb executor is this server — its
			// scheduler, its repo resolver, its steer root — so a cross-root
			// write would persist the resolution under one workspace and run
			// the verb against another. Write containment
			// (docs/MULTI_REPO_WORKSPACE.md) forbids it for that reason, and
			// the store has no cross-process lock to make it safe even if it
			// did not.
			//
			// So the honest move is to say precisely what happened, naming
			// this daemon's root — without it, an operator reading the log
			// cannot tell which of several daemons answered.
			log.Printf("attention_resolve: request %s is not in this daemon's attention store "+
				"(workspace root %s, store dir %s) — the card was raised under a different workspace "+
				"on this machine, and reached this daemon's agent (#1421, ADR-019)",
				requestID, s.workspaceRoot, store.Dir())
			return platform.AttentionResolveOutcome{NotInThisWorkspace: true},
				fmt.Errorf("%w: %w", platform.ErrRelayedRequestNotHere, err)
		}
		// Accepted, not rejected (#3353): the card resolves itself when the
		// background work succeeds, and its own event reports that.
		if s.acceptQueuedVerb(ctx, err, requestID, optionID, ipcAttentionActor(actor, actorSurfacePlatform)) {
			return platform.AttentionResolveOutcome{}, nil
		}
		return platform.AttentionResolveOutcome{}, err
	}
	return platform.AttentionResolveOutcome{
		Applied:         !res.AlreadyResolved,
		AlreadyResolved: res.AlreadyResolved,
	}, nil
}

// errRelayedStoredKey refuses a relayed answer that would spend the stored key.
var errRelayedStoredKey = errors.New("the stored key can be chosen only on the machine that holds it")

// refuseRelayedStoredKey keeps a relayed resolution from choosing the stored
// provider key (#4388): the relay cannot tell the operator from a teammate, and
// the key spends the machine owner's money. It judges the persisted option. A
// card or option that is missing, and a card already resolved, are left to
// Resolve, which reports them. The relay's ack carries no reason, so the refusal
// is also written on the card, which stays open.
func refuseRelayedStoredKey(ctx context.Context, store *attention.Store, requestID, optionID string) error {
	req, ok, err := store.Get(requestID)
	if err != nil {
		// Unreadable: refused, never resolved on a guess.
		return fmt.Errorf("attention_resolve: %w", err)
	}
	if !ok || req.Lifecycle.State.IsTerminal() {
		return nil
	}
	opt := req.FindOption(optionID)
	if opt == nil || opt.Verb != attention.VerbProviderKeyChoose || !providerkey.ChoiceSpendsKey(opt.ID) {
		return nil
	}
	refusal := fmt.Errorf("%w; run `nightgauge attention resolve %s --option %s` there",
		errRelayedStoredKey, req.ID, opt.ID)
	if err := store.RecordVerbFailure(ctx, req.ID, opt.ID, opt.Label, refusal.Error()); err != nil {
		log.Printf("attention_resolve: could not note the refusal on card %s: %v", req.ID, err)
	}
	return refusal
}

// handleAttentionAcknowledge marks a request seen without resolving it.
func (s *Server) handleAttentionAcknowledge(ctx context.Context, raw json.RawMessage) (interface{}, error) {
	var p AttentionAcknowledgeParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("attention.acknowledge: parse params: %w", err)
	}
	if p.ID == "" {
		return nil, fmt.Errorf("attention.acknowledge: id is required")
	}
	store := s.operatorStore()
	if store == nil {
		return nil, fmt.Errorf("attention.acknowledge: attention store not configured")
	}
	ctx, cancel := withAttentionDeadline(ctx)
	defer cancel()
	if _, err := store.Acknowledge(ctx, p.ID, ipcAttentionActor(p.Actor, actorSurfaceVSCode)); err != nil {
		return nil, fmt.Errorf("attention.acknowledge: %w", err)
	}
	return AttentionAcknowledgeResult{Ok: true}, nil
}

// handleIssueRemoveBlockedBy is the thin IPC wrapper the ADR calls for (§B) —
// a pure re-export of the existing internal RemoveBlockedByNumber call, not new
// mutation logic. No IPC method existed for it before E1.
func (s *Server) handleIssueRemoveBlockedBy(ctx context.Context, raw json.RawMessage) (interface{}, error) {
	var p IssueRemoveBlockedByParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("issue.removeBlockedBy: parse params: %w", err)
	}
	if p.Owner == "" || p.Repo == "" || p.BlockedNumber == 0 || p.BlockerNumber == 0 {
		return nil, fmt.Errorf("issue.removeBlockedBy: owner, repo, blockedNumber, blockerNumber are required")
	}
	c, err := s.resolveClientForRequest(ctx, p.GitHubUser, p.Owner, p.Repo)
	if err != nil {
		return nil, err
	}
	projSvc := s.boardServicesFor(c, p.Owner, 0, gh.OwnerTypeUser).Project
	if err := projSvc.RemoveBlockedByNumber(ctx,
		forge.IssueRef{Owner: p.Owner, Repo: p.Repo, Number: p.BlockedNumber},
		forge.IssueRef{Owner: p.Owner, Repo: p.Repo, Number: p.BlockerNumber}); err != nil {
		return nil, err
	}
	return map[string]string{"status": "ok"}, nil
}

// ExecuteVerb implements attention.VerbExecutor for the daemon: it binds each
// registered verb to the trusted primitive the fleet already exposes. The
// store calls this BEFORE it applies and persists the resolution (CAS): a
// verb failure short-circuits Resolve's error return and the request stays
// untouched — open, unpersisted, unjournaled — instead of being silently
// consumed.
func (s *Server) ExecuteVerb(ctx context.Context, req *attention.DecisionRequest, opt attention.Option) error {
	repo := req.Context.Repo
	issue := req.Context.Issue
	owner, name := splitOwnerRepo(repo)
	key := fmt.Sprintf("%s#%d", repo, issue)
	actor := ""
	if req.Lifecycle.Resolved != nil {
		actor = req.Lifecycle.Resolved.Actor
	}

	switch opt.Verb {
	case attention.VerbNoop:
		return nil

	case attention.VerbAutonomousResume:
		// Through the shared helper, not a bare Resume(): after a backend
		// restart the fleet comes up latched with no goroutine alive (#405),
		// and the #3303 dead state — status flips to "running", nothing
		// dispatches — is reachable from this card the moment a halt survives
		// a boot. Resuming and ensuring the loop is up is one action.
		return s.resumeAndEnsureRunning(ctx)

	case attention.VerbAutonomousRescan:
		if s.autonomousScheduler == nil {
			return fmt.Errorf("autonomous scheduler not configured")
		}
		s.autonomousScheduler.TriggerRescan()
		return nil

	case attention.VerbAutonomousComplete:
		if s.autonomousScheduler == nil {
			return fmt.Errorf("autonomous scheduler not configured")
		}
		// Runs under the store lock; NotifyComplete takes as.mu (lock order
		// store → as.mu, #2528) and dispatches its attention I/O off-lock.
		s.autonomousScheduler.NotifyComplete(repo, issue, true, false, "", "")
		if argString(opt.Args, "then") == "issue.close" {
			if err := s.closeIssueBestEffort(ctx, owner, name, issue); err != nil {
				log.Printf("attention: mark-done issue.close failed for %s (non-fatal): %v", key, err)
			}
		}
		return nil

	case attention.VerbAutonomousClearIssueFailures:
		if s.autonomousScheduler == nil {
			return fmt.Errorf("autonomous scheduler not configured")
		}
		k := argString(opt.Args, "key")
		if k == "" {
			k = key
		}
		s.autonomousScheduler.ClearIssueFailures(k)
		return s.applyThenAction(ctx, argString(opt.Args, "then"), repo)

	case attention.VerbQueueAdd:
		if s.scheduler == nil {
			return fmt.Errorf("scheduler not configured")
		}
		s.scheduler.QueueAddItem(orchestrator.QueueItem{Repo: repo, IssueNumber: issue, Title: argString(opt.Args, "title")})
		return nil

	case attention.VerbBudgetRaiseCeiling:
		ceiling := argFloat(opt.Args, "ceilingUsd")
		// THE CARD'S OWN REPO ROOT, not s.workspaceRoot (fixed in #305 review).
		// `s.workspaceRoot` is a mutable pointer to whichever repo owns the
		// focused editor (`workspace.setRoot` ← `resolveActiveRepository`), so
		// in a multi-repo workspace the override landed under whatever the
		// operator happened to be looking at when they clicked — while the run
		// that needs it reads its OWN repo's `.git/nightgauge/pipeline/`. Same
		// per-repo registry that scopes run state (#215/#307), and the same root
		// the raise resolved its enforced ceiling from, so proposal and
		// persistence cannot disagree about which file is live.
		if err := orchestrator.WriteBudgetCeilingOverride(s.repoRoot(repo), ceiling, actor, "action-center: budget.raiseCeiling"); err != nil {
			return err
		}
		return s.redispatchAfterOverride(ctx, key, repo, issue, argString(opt.Args, "then"))

	case attention.VerbRunRetryWithEscalation:
		tier := argString(opt.Args, "tier")
		if tier == "" {
			tier = "opus"
		}
		if err := orchestrator.WriteEscalationOverride(s.workspaceRootPath(), issue, tier, actor); err != nil {
			return err
		}
		return s.redispatchAfterOverride(ctx, key, repo, issue, argString(opt.Args, "then"))

	case attention.VerbIssueClose:
		return s.closeIssueBestEffort(ctx, owner, name, issue)

	case attention.VerbIssueRemoveBlockedBy:
		blockedRef, blockerRef, err := removeBlockedByTargets(repo, issue, opt.Args, s.configuredRepos())
		if err != nil {
			return err
		}
		c, err := s.resolveClientForRequest(ctx, "", blockedRef.Owner, blockedRef.Repo)
		if err != nil {
			return err
		}
		return s.boardServicesFor(c, blockedRef.Owner, 0, gh.OwnerTypeUser).Project.RemoveBlockedByNumber(ctx,
			blockedRef, blockerRef)

	case attention.VerbWorkspaceAddRepo:
		// The manifest root, not s.repoRoot(repo) or the mutable current root:
		// the manifest lives once per workspace, and repo is by definition NOT
		// yet a configured repository (#2540). A resolver error rides on the
		// adder so the verb fails naming every path searched.
		root, ferr := s.workspaceManifestRoot()
		return attention.ExecuteAddRepo(ctx, workspaceRepoAdder{root: root, err: ferr}, req, opt, s.configuredRepos())

	case attention.VerbBlockedFindingClear:
		// The RUN'S OWN REPO ROOT, not s.workspaceRoot — the same per-repo
		// registry that decides where a run's runtime snapshot and its
		// budget-override.json live. The extension writes the finding under
		// getRunRepoRoot(); a daemon that deleted from the focused editor's repo
		// instead would report success and leave the issue deferring forever,
		// which is the multi-repo inertness #305 had to fix on the budget path.
		if err := attention.ExecuteClearBlockedFinding(ctx, blockedFindingClearer{server: s},
			req, opt, s.configuredRepos()); err != nil {
			// The finding may still be on disk, so the hold stays too: releasing
			// it would dispatch the issue straight into a still-deferring finding.
			return err
		}
		// "Blocker resolved — unblock this issue" has to mean it end to end
		// (#3170). A run that stopped on this finding can also have left a
		// scheduler Failed entry held for HoldOperatorResume (classified
		// not_pipeline_actionable, or demoted to blocked_outcome_hold), and
		// deleting the file alone left prioritize skipping the issue forever.
		// Release that hold and rescan — the same two effects the review-cap
		// card's Release gets from clearIssueFailures + autonomous.rescan. key
		// is built from the card's own Context, never from args: the verb's
		// empty arg surface stays intact. Lock order store → as.mu, as in the
		// clearIssueFailures arm (#2528).
		if s.autonomousScheduler != nil {
			s.autonomousScheduler.ClearIssueFailures(key)
			s.autonomousScheduler.TriggerRescan()
		}
		return nil

	case attention.VerbIssueRerunPostMerge:
		// The card names the held dependency in its own Context (#3081); the
		// daemon finds the closing merge and runs the same post-merge path a
		// run that merged it would have run.
		// Only the fast closing-merge read runs here, inside the store lock;
		// the executor returns *attention.VerbQueuedError and the resolve
		// surface starts the hook outside it (acceptQueuedVerb, #3353).
		return attention.ExecuteRerunPostMerge(ctx, s.postMergeRerunner(), req, opt, s.configuredRepos())

	case attention.VerbIssueCloseRemainder:
		if err := attention.ExecuteCloseRemainder(ctx, remainderCloser{server: s}, req, opt,
			s.configuredRepos()); err != nil {
			return err
		}
		// The no-op left an operator hold on the issue; this is the decision it
		// waited for. Lock order store → as.mu, as in the arms above (#2528).
		if s.autonomousScheduler != nil {
			s.autonomousScheduler.ClearIssueFailures(key)
		}
		return nil

	case attention.VerbPRUpdateBranch:
		// The workspace root's configured set, the same one workspace.addRepo
		// and blocked.clearFinding are checked against — the repository this
		// verb may touch has to come from configuration, never from the request
		// being resolved. The client is resolved for the CARD'S owner/repo so a
		// multi-repo workspace authenticates with that repo's configured
		// identity rather than the daemon's single startup client.
		return attention.ExecuteUpdatePRBranch(ctx, prBranchUpdater{server: s}, req, opt,
			s.configuredRepos())

	case attention.VerbIssueApproveArchitecture:
		return s.approveArchitecture(ctx, repo, owner, name, issue)

	case attention.VerbDoctorApplyRemedy:
		return attention.ExecuteDoctorApplyRemedy(ctx, sweep.DoctorRemedies{WorkspaceRoot: s.workspaceRootPath()}, req, opt)

	case attention.VerbDoctorRecheck:
		return attention.ExecuteDoctorRecheck(ctx, sweep.DoctorRemedies{WorkspaceRoot: s.workspaceRootPath()}, req, opt)

	case attention.VerbProviderKeyChoose:
		if s.scheduler == nil {
			return errors.New(errSchedulerNotConfigured)
		}
		if err := s.scheduler.ChooseProviderKey(req, opt); err != nil {
			return err
		}
		// The held repositories can go on now (#4245).
		if s.autonomousScheduler != nil {
			s.autonomousScheduler.TriggerRescan()
		}
		s.scheduler.NotifyPendingWake()
		return nil

	case attention.VerbProjectSyncStatus:
		// Not producer-emitted in E1; the extension surface (#325) supplies full
		// project config for this path. Kept registry-gated for future use.
		return fmt.Errorf("project.syncStatus resolution is handled by the extension surface, not the daemon executor")

	default:
		return fmt.Errorf("attention: unsupported verb %q", opt.Verb)
	}
}

// Follow-on actions a card option may declare in Args["then"] — the second
// half of a retry-shaped verb, executed after its primary effect lands.
// (autonomous.complete carries its own `then: issue.close`, handled inline in
// that arm because it needs the request's owner/repo/number.)
const (
	thenAutonomousRescan = "autonomous.rescan"
	thenAutonomousResume = "autonomous.resume"
	// thenAutonomousResumeRepo releases only the halted repository named by the
	// request's Context.Repo (#1148). The terminal-failure card's Retry uses it
	// because the halt it reports is scoped to one repository.
	thenAutonomousResumeRepo = "autonomous.resumeRepo"
)

// applyThenAction executes the follow-on action named by an option's "then"
// argument. Empty means "nothing further".
//
// An UNRECOGNIZED value is an error, never a silent success (#405). The Retry
// option on the fleet-halt card shipped `then: autonomous.resume` against an
// arm that honored only `autonomous.rescan`: the value fell through a bare
// string compare, the verb returned nil, the store had already CAS-resolved
// the request — so the card vanished, the fleet stayed halted, and the one
// surface that could re-raise it was gone. A card option that cannot be
// carried out must fail loudly enough to be audited.
func (s *Server) applyThenAction(ctx context.Context, then, repo string) error {
	switch then {
	case "":
		return nil
	case thenAutonomousRescan:
		if s.autonomousScheduler == nil {
			return fmt.Errorf("autonomous scheduler not configured")
		}
		s.autonomousScheduler.TriggerRescan()
		return nil
	case thenAutonomousResume:
		return s.resumeAndEnsureRunning(ctx)
	case thenAutonomousResumeRepo:
		// #1148: the repo comes from the card's own Context, never from the
		// option args — a card that could name any repo in its `then` would
		// let one repo's Retry release another repo's halt.
		if repo == "" {
			return fmt.Errorf("attention: %q needs a repo on the request context", thenAutonomousResumeRepo)
		}
		return s.resumeRepoAndEnsureRunning(ctx, repo)
	default:
		log.Printf("attention: WARN unknown \"then\" action %q — the option's follow-on step was NOT executed", then)
		return fmt.Errorf("attention: unknown \"then\" action %q", then)
	}
}

// resumeAndEnsureRunning is the one resume primitive behind every operator
// surface that means "go again": the IPC autonomous.resume method, the
// autonomous.resume verb, and any card option whose `then` is a resume.
//
// Resume() alone is not enough. After a backend restart the persisted state
// comes back halted (a safety trip, or since #405 a latched machine halt) with
// no goroutine alive; flipping the status to "running" without starting Run()
// leaves the silent "running but never dispatching" dead state #3303 fixed for
// the IPC method — and the fixup made that state reachable from the card path
// too, because a halt now survives a boot. One helper, so the next surface
// added cannot get half of it.
//
// The spawned loop must outlive the call that started it, so it runs on
// detachedRunCtx(ctx) rather than on ctx itself.
func (s *Server) resumeAndEnsureRunning(ctx context.Context) error {
	if s.autonomousScheduler == nil {
		return fmt.Errorf("autonomous scheduler not configured")
	}
	s.autonomousScheduler.Resume()
	// A fleet resume clears every repo-scoped halt too, so the Repositories
	// view's per-row halt badges must be told (#1148 visibility).
	s.emitRepoHaltChanged()
	// Start claims the loop before it returns, so a Stop that follows reaches
	// it (#2891); an already-running loop is the goal state.
	if err := s.autonomousScheduler.Start(detachedRunCtx(ctx)); err != nil &&
		!errors.Is(err, orchestrator.ErrAlreadyRunning) {
		return err
	}
	return nil
}

// detachedRunCtx strips cancellation from a context that is about to be handed
// to a goroutine outliving its caller, keeping the values.
//
// This used to be unnecessary by accident. Both callers reached the scheduler
// loop on what was always the server-lifetime context — IPC handlers and
// ExecuteVerb received Server.Run's ctx verbatim — so "dies with the daemon"
// came from the caller's context happening never to be cancelled sooner.
//
// #1425 made that assumption load-bearing and false: Store.Resolve now gives
// the verb a request-scoped deadline (attention.verbTimeout), because the verb
// runs inside the store's cross-process critical section and an unbounded hold
// defeats the bounded wait. Inheriting it here would have killed the autonomous
// dispatch loop twenty seconds after an operator clicked Resume on a card —
// the fleet reporting "running" while nothing dispatches, which is the exact
// silent dead state #405 was fixed to remove, reintroduced through
// a context lifetime rather than a status flag.
//
// The rule is general: a long-lived spawn never keeps a caller's context.
// Cancellation now expires with the process, which is the lifetime intended
// all along and no longer depends on who the caller is.
func detachedRunCtx(ctx context.Context) context.Context {
	return context.WithoutCancel(ctx)
}

// resumeRepoAndEnsureRunning is the repo-scoped twin of
// resumeAndEnsureRunning (#1148): release one repository's halt, then make
// sure the dispatch loop is actually up. Both halves are needed for the same
// reason the fleet path needs them — after a backend restart the halt comes
// back from persisted state with no goroutine alive, and clearing it without
// starting Run() is the silent "resumed but never dispatches" state.
func (s *Server) resumeRepoAndEnsureRunning(ctx context.Context, repo string) error {
	if s.autonomousScheduler == nil {
		return fmt.Errorf("autonomous scheduler not configured")
	}
	s.autonomousScheduler.ResumeRepo(repo)
	s.emitRepoHaltChanged()
	// Start claims the loop before it returns, so a Stop that follows reaches
	// it (#2891); an already-running loop is the goal state.
	if err := s.autonomousScheduler.Start(detachedRunCtx(ctx)); err != nil &&
		!errors.Is(err, orchestrator.ErrAlreadyRunning) {
		return err
	}
	return nil
}

// emitRepoHaltChanged tells connected clients that the set of repo-scoped
// halts (#1148) may have changed.
//
// It exists because a repo halt deliberately does NOT move the fleet Status,
// so `autonomous.statusChanged` never fires for one. Without this event the
// Repositories view's per-row warning badge could only appear on the next
// full tree render — which for a workspace sitting idle (exactly the state a
// halt produces) may be a very long time.
//
// The payload carries only the count. A client that cares reads
// `autonomous.status` for the records, so there is one wire shape for halt
// data instead of two that can drift.
func (s *Server) emitRepoHaltChanged() {
	if s == nil || s.autonomousScheduler == nil {
		return
	}
	s.Emit("autonomous.repoHaltChanged", map[string]interface{}{
		"haltedCount": len(s.autonomousScheduler.PausedReposSnapshot()),
	})
}

// redispatchAfterOverride clears the issue failure cooldown, requeues, and
// wakes the scheduler — the common tail of budget.raiseCeiling and
// run.retryWithEscalation so the override actually takes effect on a retry.
//
// `then` carries the option's follow-on action; a rescan is the historical
// default when the option declares none. "Retry with escalation" on the
// fleet-halt card declares `autonomous.resume`, and it must actually resume:
// a rescan on a halted fleet re-runs a cycle that returns at its
// `Status != "running"` guard, so the retry the operator asked for never
// dispatches (#405).
func (s *Server) redispatchAfterOverride(ctx context.Context, key, repo string, issue int, then string) error {
	if s.autonomousScheduler != nil {
		s.autonomousScheduler.ClearIssueFailures(key)
	}
	if s.scheduler != nil {
		s.scheduler.QueueAddItem(orchestrator.QueueItem{Repo: repo, IssueNumber: issue})
	}
	if s.autonomousScheduler == nil {
		return nil
	}
	if then == "" {
		then = thenAutonomousRescan
	}
	return s.applyThenAction(ctx, then, repo)
}

// closeIssueBestEffort closes a GitHub issue via the resolved per-repo client.
func (s *Server) closeIssueBestEffort(ctx context.Context, owner, repo string, number int) error {
	if owner == "" || repo == "" || number == 0 {
		return fmt.Errorf("issue.close: owner/repo/number required")
	}
	c, err := s.resolveClientForRequest(ctx, "", owner, repo)
	if err != nil {
		return err
	}
	svc := gh.NewIssueService(c)
	iss, err := svc.GetIssueWithRelations(ctx, owner, repo, number, gh.NoRelations)
	if err != nil {
		return fmt.Errorf("fetch issue #%d: %w", number, err)
	}
	return svc.CloseIssue(ctx, iss.NodeID)
}

// approveArchitecture grants the architecture-approval gate for one issue.
//
// The gate (#4098/#4222) reads approval evidence out-of-band — the approval
// label on the issue, or an approval file — precisely so it is exempt from
// human_in_the_loop.auto_accept_stages. This is the label path, executed by the
// single Go writer so the Action Center can offer it as a one-click option
// rather than leaving the operator to run gh by hand.
//
// The label NAME is resolved from config here, never from opt.Args: the verb
// can only ever grant this specific gate, and a surface cannot smuggle an
// arbitrary label onto an arbitrary issue. Label creation is idempotent
// (LabelService.Create returns an existing label untouched), which matters
// because a repo that has never gated before has no such label yet.
//
// After labelling, the card asks the autonomous scheduler for the same release
// the reconcile performs when it sees the label or an approval file itself
// (#2717): that release moves the issue to Ready on every board carrying it,
// and Ready is the re-queue. It neither clears the issue's failures nor adds a
// queue item — a Go-side queue item is what stalled the board scan in #2717,
// and dropping the Failed entry here would take away the retry a failed board
// write needs.
func (s *Server) approveArchitecture(ctx context.Context, repo, owner, name string, issue int) error {
	if owner == "" || name == "" || issue == 0 {
		return fmt.Errorf("issue.approveArchitecture: owner/repo/issueNumber required")
	}

	label := config.DefaultArchitectureApprovalLabel
	if cfg, err := config.Load(s.workspaceRootPath()); err == nil && cfg != nil {
		if resolved := cfg.Pipeline.ResolveArchitectureApprovalLabel(); resolved != "" {
			label = resolved
		}
	}

	c, err := s.resolveClientForRequest(ctx, "", owner, name)
	if err != nil {
		return err
	}

	lbl, err := gh.NewLabelService(c, owner, name).Create(ctx, label,
		"Human-approved architectural decision — architecture gate passes", "0e8a16")
	if err != nil {
		return fmt.Errorf("resolve approval label %q in %s/%s: %w", label, owner, name, err)
	}

	svc := gh.NewIssueService(c)
	iss, err := svc.GetIssueWithRelations(ctx, owner, name, issue, gh.NoRelations)
	if err != nil {
		return fmt.Errorf("fetch issue #%d: %w", issue, err)
	}
	if err := svc.AddLabels(ctx, iss.NodeID, []string{lbl.ID}); err != nil {
		return fmt.Errorf("apply %q to #%d: %w", label, issue, err)
	}

	return s.releaseApprovedArchitecture(ctx, repo, issue, label)
}

// releaseApprovedArchitecture is approveArchitecture's tail once the label is
// on the issue: it hands the issue to the shared architecture-hold release and
// wakes the scheduler so the release runs now rather than on the next tick.
func (s *Server) releaseApprovedArchitecture(ctx context.Context, repo string, issue int, label string) error {
	if s.autonomousScheduler == nil {
		log.Printf("attention: architecture approval granted for %s#%d (label %q) — no autonomous scheduler is running; the next reconcile moves it to Ready",
			repo, issue, label)
		return nil
	}
	if !s.autonomousScheduler.ReleaseArchitectureHold(repo, issue) {
		log.Printf("attention: architecture approval granted for %s#%d (label %q) — no architecture hold is recorded for it; the label stands for the next run's gate",
			repo, issue, label)
		return nil
	}
	log.Printf("attention: architecture approval granted for %s#%d (label %q) — releasing the hold; the issue moves to Ready",
		repo, issue, label)
	return s.applyThenAction(ctx, thenAutonomousRescan, repo)
}

// --- small arg helpers (opt.Args round-trips through JSON: numbers are float64) ---

func argString(m map[string]any, k string) string {
	if v, ok := m[k]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

func argFloat(m map[string]any, k string) float64 {
	if v, ok := m[k]; ok {
		switch n := v.(type) {
		case float64:
			return n
		case int:
			return float64(n)
		}
	}
	return 0
}

func argInt(m map[string]any, k string) int {
	if v, ok := m[k]; ok {
		switch n := v.(type) {
		case float64:
			return int(n)
		case int:
			return n
		}
	}
	return 0
}

// workspaceRepoAdder backs attention.VerbWorkspaceAddRepo with the
// deterministic manifest writer (#703/#706).
//
// It holds only the manifest root and the error resolving it: the target repository arrives from the
// card's own Context.Repo through ExecuteAddRepo, never from this struct, so
// there is no field here a surface could influence.
type workspaceRepoAdder struct {
	root string
	err  error
}

// AddWorkspaceRepo appends repo to the workspace manifest, resolving its
// project board through the single authoritative repo→project resolver.
//
// Role is "primary" rather than caller-supplied. The verb takes no arguments,
// so there is nothing to derive a role from, and "primary" is what every entry
// a human writes into a real manifest uses; an operator who wants "secondary"
// edits the entry afterwards. Guessing from a card would be judgement, which is
// the one thing a registry verb may not do.
func (a workspaceRepoAdder) AddWorkspaceRepo(_ context.Context, repo string) error {
	if a.err != nil {
		return a.err
	}
	m, err := workspacemanifest.Load(workspacemanifest.ManifestPath(a.root))
	if err != nil {
		return err
	}
	entry, err := workspacemanifest.DeriveEntry(m, repo, "primary")
	if err != nil {
		return err
	}
	// The card may name the repo as "owner/name" or bare. Prefer the owner it
	// declared; fall back to the workspace's own owner when it gave none.
	cardOwner := ""
	if i := strings.Index(repo, "/"); i > 0 {
		cardOwner = repo[:i]
	}

	_, err = workspacemanifest.AddRepo(m, entry, func(name string) (int, error) {
		cfg, cerr := config.Load(a.root)
		if cerr != nil || cfg == nil {
			return 0, fmt.Errorf("no config loaded for repo→project resolution: %w", cerr)
		}
		owner := cardOwner
		if owner == "" {
			owner = cfg.Owner
		}
		return config.ResolveRepoProjectNumber(cfg, config.RepoProjectQuery{
			Owner:    owner,
			Repo:     name,
			StartDir: a.root,
		})
	})
	return err
}

// blockedFindingClearer backs attention.VerbBlockedFindingClear by deleting the
// recorded out-of-scope finding for one issue (#1147). Releasing the
// scheduler's operator hold on that issue is the ExecuteVerb arm's job, done
// only after this returns nil (#3170).
//
// It holds the server rather than a path: the repository arrives from the
// card's own Context.Repo through ExecuteClearBlockedFinding, and only then is
// it resolved to a root via s.repoRoot — so there is no field here a resolving
// surface could influence, and the root is the RUN'S repo rather than whichever
// one owns the focused editor.
type blockedFindingClearer struct{ server *Server }

// ClearBlockedFinding removes the finding file, treating "already gone" as
// success.
//
// The store CAS-resolves the card only after this returns nil, and two surfaces
// can resolve the same card — so reporting a missing file as a failure would
// leave an un-resolvable card in front of an operator whose blocker really is
// cleared. A genuine I/O failure (a permission error, say) still errors, because
// then the hold IS still in place and the card must survive to say so.
func (c blockedFindingClearer) ClearBlockedFinding(_ context.Context, repo string, issue int) error {
	path := orchestrator.BlockedFindingPath(c.server.repoRoot(repo), issue)
	if path == "" {
		// No absolute root resolves, so we cannot tell whether the hold is on
		// disk. os.Remove("") would report not-exist and resolve the card
		// while the finding may still defer the issue (#2033).
		return fmt.Errorf("attention: clear blocked finding for %s#%d: no repository root resolves", repo, issue)
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("attention: clear blocked finding for %s#%d: %w", repo, issue, err)
	}
	return nil
}

// remainderCloser backs attention.VerbIssueCloseRemainder (#3487). It holds
// only the server: the target arrives from the card through
// ExecuteCloseRemainder.
type remainderCloser struct{ server *Server }

// CloseRemainder records the decision on the forge.
func (c remainderCloser) CloseRemainder(ctx context.Context, repo string, issue, pr int, fingerprint string, criteria []attention.RemainderCriterion) error {
	owner, name := splitOwnerRepo(repo)
	if owner == "" || name == "" {
		return fmt.Errorf("%s: target %q is not owner/name", attention.VerbIssueCloseRemainder, repo)
	}
	forgeFor := c.server.remainderCloseDeps
	if c.server.remainderCloseDepsOverride != nil {
		forgeFor = c.server.remainderCloseDepsOverride
	}
	f, err := forgeFor(ctx, owner, name)
	if err != nil {
		return err
	}
	target, err := orchestrator.ReadPartialCloseTarget(ctx, f.reader, owner, name, issue, pr)
	if err != nil {
		return err
	}
	if err := orchestrator.CloseRemainderByOperator(ctx, f.deps, target, orchestrator.RemainderDecision{
		StateRoot:   c.server.repoRoot(repo),
		Fingerprint: fingerprint,
		Login:       f.login,
		PostedAs:    f.postedAs,
		Criteria:    criteria,
	}); err != nil {
		return err
	}
	// The issue is closed: what it blocked dispatches on the next dequeue,
	// without waiting for a forge read to see the close (#3487).
	if c.server.scheduler != nil {
		c.server.scheduler.ReleaseNoOpBlocker(repo, issue)
	}
	return nil
}

// remainderCloseForge is what one close reads and writes with. login is the
// forge user the close is written as, "" when that is not a person; postedAs
// is the author of what it writes, a person or an App's bot.
type remainderCloseForge struct {
	deps     orchestrator.PartialCloseDeps
	reader   orchestrator.PartialCloseIssueReader
	login    string
	postedAs string
}

// remainderCloseDeps builds that for owner/name: its client, and its own board
// rather than the scheduler's startup project, which is another repository's
// in a multi-repo workspace. An unresolved board is logged and left out; the
// close still runs.
func (s *Server) remainderCloseDeps(ctx context.Context, owner, name string) (remainderCloseForge, error) {
	client, err := s.resolveClientForRequest(ctx, "", owner, name)
	if err != nil {
		// The cause names local paths, and the card's resolver, who may be
		// remote, is shown this error.
		log.Printf("attention: %s: no client for %s/%s: %v", attention.VerbIssueCloseRemainder, owner, name, err)
		return remainderCloseForge{}, fmt.Errorf("could not set up a GitHub client for %s/%s; the daemon log has the cause", owner, name)
	}
	if client == nil {
		return remainderCloseForge{}, fmt.Errorf("no GitHub client for %s/%s", owner, name)
	}
	svc := gh.NewIssueService(client)
	f := remainderCloseForge{
		deps:   orchestrator.PartialCloseDeps{Issues: svc, Comments: gh.NewTrustForge(client), Owner: owner, Repo: name},
		reader: svc,
		login:  closingLogin(ctx, client),
	}
	f.postedAs = f.login
	if app := client.App(); app != nil {
		f.postedAs = app.BotLogin()
	}
	root := s.repoRoot(owner + "/" + name)
	project, err := resolveProjectFor(root, owner, name)
	switch {
	case err != nil:
		log.Printf("attention: %s: could not resolve the board of %s/%s, its status is not synced: %v",
			attention.VerbIssueCloseRemainder, owner, name, err)
	case project <= 0:
		log.Printf("attention: %s: no board resolves for %s/%s, its status is not synced",
			attention.VerbIssueCloseRemainder, owner, name)
	default:
		ownerType := ""
		if cfg, err := config.Load(root); err == nil && cfg != nil {
			ownerType = cfg.OwnerType
		}
		f.deps.ProjectNumber = project
		f.deps.Board = s.boardServicesFor(client, owner, project, gh.ParseOwnerType(ownerType)).Project
	}
	return f, nil
}

// closingLoginTimeout leaves the rest of the verb's deadline to the close.
const closingLoginTimeout = 5 * time.Second

// forgeIdentity is the part of *gh.Client closingLogin reads.
type forgeIdentity interface {
	App() *gh.AppCredentials
	Whoami(ctx context.Context) (*forgetypes.Actor, error)
}

// closingLogin is the login a close is written as. A GitHub App is not who
// decided, so it has none; neither has a login that could not be read.
func closingLogin(ctx context.Context, id forgeIdentity) string {
	if id.App() != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, closingLoginTimeout)
	defer cancel()
	who, err := id.Whoami(ctx)
	if err != nil {
		log.Printf("attention: %s: could not read the closing login, the comment says an operator: %v",
			attention.VerbIssueCloseRemainder, err)
		return ""
	}
	if who == nil {
		return ""
	}
	return who.Login
}

// prBranchUpdater backs attention.VerbPRUpdateBranch with the forge's
// update-branch call (#1575).
//
// It holds the server rather than an owner/repo/number: all three coordinates
// arrive from the card's own Context through ExecuteUpdatePRBranch, so there is
// no field here a resolving surface could influence.
type prBranchUpdater struct{ server *Server }

// UpdatePRBranch merges the base branch into the PR's head branch, using the
// client configured for that repository.
func (u prBranchUpdater) UpdatePRBranch(ctx context.Context, owner, repo string, number int, expectedHeadSHA string) error {
	c, err := u.server.resolveClientForRequest(ctx, "", owner, repo)
	if err != nil {
		return fmt.Errorf("attention: pr.updateBranch for %s/%s#%d: %w", owner, repo, number, err)
	}
	return gh.NewPRService(c).UpdatePRBranch(ctx, owner, repo, number, expectedHeadSHA)
}

// removeBlockedByTargets resolves the edge an issue.removeBlockedBy option
// removes. blockerNumber is required. A dependency-cycle card (#3081) offers
// one option per edge, and those edges join different issues, possibly across
// repositories, so the option may also name blockedNumber, blockedRepo and
// blockerRepo; whatever it does not name is the card's own repository and
// issue. A repository other than the card's must be in the configured set.
func removeBlockedByTargets(repo string, issue int, args map[string]any, configured []string) (blocked, blocker forge.IssueRef, err error) {
	blockerNumber := argInt(args, "blockerNumber")
	if blockerNumber == 0 {
		return blocked, blocker, fmt.Errorf("issue.removeBlockedBy: blockerNumber required")
	}
	blockedRepo, blockerRepo, blockedNumber := repo, repo, issue
	if r := argString(args, "blockedRepo"); r != "" {
		blockedRepo = r
	}
	if r := argString(args, "blockerRepo"); r != "" {
		blockerRepo = r
	}
	if n := argInt(args, "blockedNumber"); n != 0 {
		blockedNumber = n
	}
	for _, r := range []string{blockedRepo, blockerRepo} {
		if r != repo && !attention.RepoInConfiguredSet(configured, r) {
			return blocked, blocker, fmt.Errorf("%w: %q", attention.ErrVerbTargetNotConfigured, r)
		}
	}
	bo, bn := splitOwnerRepo(blockedRepo)
	ko, kn := splitOwnerRepo(blockerRepo)
	return forge.IssueRef{Owner: bo, Repo: bn, Number: blockedNumber},
		forge.IssueRef{Owner: ko, Repo: kn, Number: blockerNumber}, nil
}

// postMergeRerunner is the issue.rerunPostMerge capability: the test override
// when set, else the scheduler, else nil (the verb refuses).
func (s *Server) postMergeRerunner() attention.PostMergeRerunner {
	if s.postMergeRerunOverride != nil {
		return s.postMergeRerunOverride
	}
	if s.scheduler != nil {
		return s.scheduler
	}
	return nil
}

// postMergeRerunLabel prefixes the cause recorded on a card whose background
// re-run failed.
const postMergeRerunLabel = "post-merge re-run"

// acceptQueuedVerb reports whether err is an accepted background verb
// (*attention.VerbQueuedError) and, if so, starts it (#3353).
//
// The post-merge hook polls main for up to twenty minutes, far past both the
// store's verb deadline and attentionMutationTimeout, so it cannot run inside
// Store.Resolve. The card stays open while it runs, and is resolved only after
// the marker exists: resolving it first would let Raise suppress the standing
// condition, leaving a dependency held with no card if the re-run then failed.
// One re-run per repo#issue runs at a time; a second click joins the first.
func (s *Server) acceptQueuedVerb(ctx context.Context, err error, id, optionID, actor string) bool {
	var queued *attention.VerbQueuedError
	if !errors.As(err, &queued) {
		return false
	}
	runner := s.postMergeRerunner()
	store := s.attentionStore()
	if runner == nil || store == nil {
		return false
	}
	key := fmt.Sprintf("%s#%d", queued.Repo, queued.Issue)
	if _, running := s.postMergeReruns.LoadOrStore(key, struct{}{}); running {
		return true
	}
	base := detachedRunCtx(ctx)
	s.postMergeRerunWG.Add(1)
	go func() {
		defer s.postMergeRerunWG.Done()
		defer s.postMergeReruns.Delete(key)
		rctx, cancel := context.WithTimeout(base, postMergeRerunBudget)
		runErr := runner.RunPostMergeRerun(rctx, queued.Repo, queued.Issue, queued.PR)
		cancel()
		sctx, cancelStore := context.WithTimeout(base, attentionMutationTimeout)
		defer cancelStore()
		if runErr != nil {
			log.Printf("attention: %s for %s failed; card %s stays open: %v", postMergeRerunLabel, key, id, runErr)
			if err := store.RecordVerbFailure(sctx, id, optionID, postMergeRerunLabel, runErr.Error()); err != nil {
				log.Printf("attention: could not record the %s failure on %s: %v", postMergeRerunLabel, id, err)
			}
			return
		}
		// A nil executor transitions without running the verb again.
		if _, err := store.Resolve(sctx, id, optionID, actor, "", "", nil); err != nil {
			log.Printf("attention: %s for %s wrote the marker but card %s did not resolve: %v", postMergeRerunLabel, key, id, err)
		}
		if s.autonomousScheduler != nil {
			s.autonomousScheduler.TriggerRescan()
		}
	}()
	return true
}

// postMergeRerunBudget bounds one background re-run. A var only so tests can
// shorten it.
var postMergeRerunBudget = orchestrator.PostMergeRerunBudget
