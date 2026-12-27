package attention

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestRegistryIsClosedAllowlist(t *testing.T) {
	registered := []string{
		VerbQueueAdd, VerbIssueRemoveBlockedBy, VerbAutonomousResume, VerbAutonomousRescan,
		VerbAutonomousComplete, VerbAutonomousClearIssueFailures, VerbProjectSyncStatus,
		VerbIssueClose, VerbBudgetRaiseCeiling, VerbRunRetryWithEscalation,
		VerbIssueApproveArchitecture, VerbDependabotEnableAlerts,
		VerbWorkspaceAddRepo, VerbBlockedFindingClear, VerbPRUpdateBranch,
		VerbIssueRerunPostMerge, VerbIssueCloseRemainder, VerbDoctorApplyRemedy, VerbDoctorRecheck,
		VerbProviderKeyChoose, VerbNoop,
	}
	for _, v := range registered {
		if !IsRegisteredVerb(v) {
			t.Errorf("verb %q should be registered", v)
		}
	}
	// The two new verbs the fleet lacked before E1 must be present.
	if !IsRegisteredVerb(VerbBudgetRaiseCeiling) || !IsRegisteredVerb(VerbRunRetryWithEscalation) {
		t.Error("the two new E1 verbs must be registered")
	}
	// The architecture-approval verb is the first that mutates labels; it must
	// be registry-gated like any other, never special-cased.
	if !IsRegisteredVerb(VerbIssueApproveArchitecture) {
		t.Error("issue.approveArchitecture must be registered")
	}
	// The dependabot-coverage card's repair button (#344) — the first verb that
	// changes a repository SETTING, and allowed one only because the condition
	// it repairs is a single deterministic flip on a repo config already covers.
	if !IsRegisteredVerb(VerbDependabotEnableAlerts) {
		t.Error("dependabot.enableAlerts must be registered")
	}
	// The coverage-gap card's repair button (#706), allowed once #703 gave the
	// workspace manifest a deterministic writer.
	if !IsRegisteredVerb(VerbWorkspaceAddRepo) {
		t.Error("workspace.addRepo must be registered")
	}
	// The out-of-scope-blocker card's clear button (#1147). It is the only
	// retraction for a hold that otherwise defers an issue at pickup forever,
	// so a card without it would be the dead end Invariant 3 forbids.
	if !IsRegisteredVerb(VerbBlockedFindingClear) {
		t.Error("blocked.clearFinding must be registered")
	}
	// The human-gate `behind` card's repair button (#1575). The producer's own
	// comment used to defend its absence — "no verb in the registry can approve
	// a PR or rebase a branch" — which was an argument for adding the verb, not
	// for interrupting a person.
	if !IsRegisteredVerb(VerbPRUpdateBranch) {
		t.Error("pr.updateBranch must be registered")
	}
	// Anything not on the allowlist is rejected — the security boundary. The
	// near-miss spellings of the approval verb must NOT resolve: the executor
	// resolves the label name from config, so a surface cannot reach a
	// generic label-mutating verb even by guessing a plausible name. The same
	// holds for the settings verb: nothing generic ("repo.updateSettings") and
	// nothing adjacent ("dependabot.disableAlerts") is reachable by guessing.
	for _, v := range []string{"rm", "shell.exec", "queue.remove", "", "budget.raise",
		"issue.addLabel", "issue.approveArchitecture ", "issue.approve",
		"dependabot.enableAlerts ", "dependabot.enable", "dependabot.disableAlerts",
		"repo.updateSettings", "security.enable",
		// Nothing generic or adjacent to the manifest writer is reachable by
		// guessing: the card can add a repo and nothing else.
		"workspace.addRepo ", "workspace.removeRepo", "workspace.write",
		"workspace.setRouting", "manifest.write",
		// Nothing generic or adjacent to the finding clearer is reachable by
		// guessing: the card can retract one issue's hold and nothing else.
		"blocked.clearFinding ", "blocked.clear", "blocked.writeFinding",
		"pipeline.deleteFile", "findings.clear",
		// Nothing generic or adjacent to the branch updater is reachable by
		// guessing: the card can bring one PR up to date with its base and
		// nothing else. Merging, approving and force-pushing stay unreachable.
		"pr.updateBranch ", "pr.update", "pr.merge", "pr.approve", "pr.rebase",
		"pr.forcePush", "branch.update"} {
		if IsRegisteredVerb(v) {
			t.Errorf("verb %q must NOT be registered", v)
		}
	}
	if got := len(RegisteredVerbs()); got != len(registered) {
		t.Errorf("RegisteredVerbs len = %d, want %d", got, len(registered))
	}
}

func TestIsCLIExecutableVerb(t *testing.T) {
	local := []string{VerbNoop, VerbBudgetRaiseCeiling, VerbRunRetryWithEscalation,
		VerbDoctorApplyRemedy, VerbDoctorRecheck, VerbProviderKeyChoose}
	for _, v := range local {
		if !IsCLIExecutableVerb(v) {
			t.Errorf("verb %q should be CLI-executable (local subset)", v)
		}
	}

	daemonOnly := []string{
		VerbQueueAdd, VerbIssueRemoveBlockedBy, VerbAutonomousResume, VerbAutonomousRescan,
		VerbAutonomousComplete, VerbAutonomousClearIssueFailures, VerbProjectSyncStatus,
		VerbIssueClose, VerbIssueApproveArchitecture, VerbDependabotEnableAlerts,
		VerbWorkspaceAddRepo, VerbBlockedFindingClear, VerbPRUpdateBranch,
		VerbIssueRerunPostMerge, "unregistered.verb",
	}
	for _, v := range daemonOnly {
		if IsCLIExecutableVerb(v) {
			t.Errorf("verb %q should NOT be CLI-executable without a daemon", v)
		}
	}
}

func TestValidateOptionRejectsUnknownAndUnregistered(t *testing.T) {
	req := &DecisionRequest{
		ID: "dr_x",
		Options: []Option{
			{ID: "ok", Verb: VerbNoop},
			{ID: "bad-verb", Verb: "not-a-verb"},
		},
	}
	if _, err := ValidateOption(req, "ok"); err != nil {
		t.Errorf("valid option rejected: %v", err)
	}
	if _, err := ValidateOption(req, "missing"); err == nil {
		t.Error("unknown option id should be rejected")
	}
	if _, err := ValidateOption(req, "bad-verb"); err == nil {
		t.Error("option binding an unregistered verb should be rejected")
	}
}

// --- dependabot.enableAlerts (#344) -----------------------------------------

// recordingEnabler captures the (owner, repo) the verb resolved, so "the forge
// was never touched" is an assertion rather than an inference.
type recordingEnabler struct {
	targets []string
	err     error
}

func (e *recordingEnabler) EnableSecurityAlerts(_ context.Context, owner, repo string) error {
	e.targets = append(e.targets, owner+"/"+repo)
	return e.err
}

func enableAlertsCard(repo string) *DecisionRequest {
	return &DecisionRequest{
		ID:             "dr_cov",
		IdempotencyKey: "dependabot-coverage:" + repo,
		Producer:       "dependabot-coverage",
		Context:        Context{Repo: repo},
		Options: []Option{
			{ID: "enable", Verb: VerbDependabotEnableAlerts},
			{ID: "dismiss", Verb: VerbNoop},
		},
	}
}

var enableOpt = Option{ID: "enable", Verb: VerbDependabotEnableAlerts}

// The verb enables alerts on a repo the configured list covers — matched the
// way the workspace sweep matches coverage, so a manifest entry written as
// either `name` or `owner/name` authorises the repo the producer carded.
func TestExecuteEnableAlerts_EnablesAConfiguredRepo(t *testing.T) {
	for _, configured := range [][]string{
		{"acme/web"},
		{"web"},
		{"ACME/WEB"},
		{"acme/api", "acme/web", "acme/jobs"},
	} {
		e := &recordingEnabler{}
		if err := ExecuteEnableAlerts(context.Background(), e, enableAlertsCard("acme/web"), enableOpt, configured); err != nil {
			t.Fatalf("configured %v: %v", configured, err)
		}
		if want := []string{"acme/web"}; !reflect.DeepEqual(e.targets, want) {
			t.Errorf("configured %v: enabled %v, want %v", configured, e.targets, want)
		}
	}
}

// THE security property: the allowed target set is CONFIGURATION. A repo the
// operator never configured cannot be reached, and the forge is not called at
// all — a refusal that still fired the request would be no refusal.
func TestExecuteEnableAlerts_RefusesATargetOutsideTheConfiguredList(t *testing.T) {
	for _, tc := range []struct {
		name       string
		cardRepo   string
		configured []string
	}{
		{"different owner", "attacker/web", []string{"acme/web"}},
		{"different repo", "acme/secrets", []string{"acme/web"}},
		{"nothing configured", "acme/web", nil},
		{"empty configured entries", "acme/web", []string{"", "   "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &recordingEnabler{}
			err := ExecuteEnableAlerts(context.Background(), e, enableAlertsCard(tc.cardRepo), enableOpt, tc.configured)
			if !errors.Is(err, ErrVerbTargetNotConfigured) {
				t.Fatalf("want ErrVerbTargetNotConfigured, got %v", err)
			}
			if len(e.targets) != 0 {
				t.Fatalf("the forge must not be called for a refused target, got %v", e.targets)
			}
		})
	}
}

// The target comes from the PERSISTED request, never from the resolve payload.
// Args are rejected rather than ignored: an ignored argument is an invitation
// to add policy at the surface later, which is how a bounded verb becomes a
// general one.
func TestExecuteEnableAlerts_RefusesCallerSuppliedPolicy(t *testing.T) {
	configured := []string{"acme/web"}
	for _, args := range []map[string]any{
		{"repo": "attacker/evil"},
		{"owner": "attacker"},
		{"enable": true},
		{"then": "autonomous.resume"},
	} {
		e := &recordingEnabler{}
		opt := Option{ID: "enable", Verb: VerbDependabotEnableAlerts, Args: args}
		err := ExecuteEnableAlerts(context.Background(), e, enableAlertsCard("acme/web"), opt, configured)
		if !errors.Is(err, ErrVerbArgsNotAccepted) {
			t.Fatalf("args %v: want ErrVerbArgsNotAccepted, got %v", args, err)
		}
		if len(e.targets) != 0 {
			t.Fatalf("args %v: the forge must not be called, got %v", args, e.targets)
		}
	}
}

// Defensive arms that must fail loudly rather than resolve the card: the store
// CAS-resolves only after the verb returns nil, so a silent success here
// consumes the card and leaves scanning off.
func TestExecuteEnableAlerts_FailsLoudlyRatherThanSilentlySucceeding(t *testing.T) {
	configured := []string{"acme/web"}

	if err := ExecuteEnableAlerts(context.Background(), &recordingEnabler{}, nil, enableOpt, configured); err == nil {
		t.Error("no request: want an error")
	}
	if err := ExecuteEnableAlerts(context.Background(), &recordingEnabler{},
		enableAlertsCard("acme/web"), Option{ID: "x", Verb: VerbNoop}, configured); err == nil {
		t.Error("mis-dispatched verb: want an error")
	}
	if err := ExecuteEnableAlerts(context.Background(), &recordingEnabler{},
		enableAlertsCard(""), enableOpt, configured); err == nil {
		t.Error("request naming no repo: want an error")
	}
	if err := ExecuteEnableAlerts(context.Background(), &recordingEnabler{},
		enableAlertsCard("not-owner-slash-name"), enableOpt, []string{"not-owner-slash-name"}); err == nil {
		t.Error("target that is not owner/name: want an error")
	}
	// A surface with no forge capability must say so, not report success.
	if err := ExecuteEnableAlerts(context.Background(), nil,
		enableAlertsCard("acme/web"), enableOpt, configured); err == nil {
		t.Error("no enabler: want an error")
	}
	// A forge failure propagates, so the card stays open for a retry.
	boom := errors.New("forge said no")
	if err := ExecuteEnableAlerts(context.Background(), &recordingEnabler{err: boom},
		enableAlertsCard("acme/web"), enableOpt, configured); !errors.Is(err, boom) {
		t.Errorf("forge failure must propagate, got %v", err)
	}
}

func TestRepoInConfiguredSet(t *testing.T) {
	configured := []string{"acme/web", "jobs", " acme/api "}
	for _, repo := range []string{"acme/web", "web", "ACME/Web", "jobs", "acme/jobs", "acme/api", "api"} {
		if !RepoInConfiguredSet(configured, repo) {
			t.Errorf("RepoInConfiguredSet(%q) = false, want true", repo)
		}
	}
	for _, repo := range []string{"acme/other", "other", "", "   ", "acme/web/extra"} {
		if RepoInConfiguredSet(configured, repo) {
			t.Errorf("RepoInConfiguredSet(%q) = true, want false", repo)
		}
	}
}

// --- workspace.addRepo (#706) -----------------------------------------------

type recordingAdder struct {
	targets []string
	err     error
}

func (a *recordingAdder) AddWorkspaceRepo(_ context.Context, repo string) error {
	a.targets = append(a.targets, repo)
	return a.err
}

func coverageGapCard(repo string) *DecisionRequest {
	return &DecisionRequest{
		ID:             "dr_gap",
		IdempotencyKey: "coverage-gap:" + repo,
		Producer:       "coverage-gap",
		Context:        Context{Repo: repo},
		Options: []Option{
			{ID: "add", Verb: VerbWorkspaceAddRepo},
			{ID: "dismiss", Verb: VerbNoop},
		},
	}
}

var addRepoOpt = Option{ID: "add", Verb: VerbWorkspaceAddRepo}

func TestWorkspaceAddRepo_IsRegistered(t *testing.T) {
	if !IsRegisteredVerb(VerbWorkspaceAddRepo) {
		t.Fatal("workspace.addRepo must be in the closed allowlist or no card can bind it")
	}
	// Daemon-executed: resolving the project board goes through the
	// authoritative resolver, which a standalone CLI process does not hold.
	if IsCLIExecutableVerb(VerbWorkspaceAddRepo) {
		t.Error("workspace.addRepo must NOT be CLI-executable — the CLI cannot resolve a project board")
	}
}

func TestExecuteAddRepo_AddsAnUncoveredRepo(t *testing.T) {
	// Configured list covers something else entirely, so the card's target is
	// genuinely uncovered.
	for _, configured := range [][]string{
		{"acme/web"},
		{"web"},
		nil,
	} {
		a := &recordingAdder{}
		if err := ExecuteAddRepo(context.Background(), a, coverageGapCard("acme/docs"), addRepoOpt, configured); err != nil {
			t.Fatalf("configured=%v: ExecuteAddRepo() error: %v", configured, err)
		}
		if len(a.targets) != 1 || a.targets[0] != "acme/docs" {
			t.Errorf("configured=%v: targets = %v, want [acme/docs]", configured, a.targets)
		}
	}
}

// The target comes from the persisted request and nowhere else: the option
// cannot name a repository, so a resolving surface cannot redirect the write.
func TestExecuteAddRepo_TargetComesFromTheRequestOnly(t *testing.T) {
	a := &recordingAdder{}
	opt := Option{ID: "add", Verb: VerbWorkspaceAddRepo, Args: map[string]any{"repo": "acme/evil"}}

	err := ExecuteAddRepo(context.Background(), a, coverageGapCard("acme/docs"), opt, nil)

	if !errors.Is(err, ErrVerbArgsNotAccepted) {
		t.Fatalf("error = %v, want ErrVerbArgsNotAccepted — args must be rejected, not ignored", err)
	}
	if len(a.targets) != 0 {
		t.Errorf("adder was called with %v; a rejected resolution must not mutate", a.targets)
	}
}

// Inverse of every other verb's check: this one exists to act on a repository
// that is NOT configured, so an already-configured target is nothing-to-do.
func TestExecuteAddRepo_RefusesAnAlreadyConfiguredRepo(t *testing.T) {
	for _, tc := range []struct {
		name       string
		cardRepo   string
		configured []string
	}{
		{"exact spec", "acme/docs", []string{"acme/docs"}},
		{"bare name in config", "acme/docs", []string{"docs"}},
		{"bare name on card", "docs", []string{"acme/docs"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &recordingAdder{}
			err := ExecuteAddRepo(context.Background(), a, coverageGapCard(tc.cardRepo), addRepoOpt, tc.configured)
			if !errors.Is(err, ErrVerbTargetAlreadyConfigured) {
				t.Fatalf("error = %v, want ErrVerbTargetAlreadyConfigured", err)
			}
			if len(a.targets) != 0 {
				t.Errorf("adder called with %v; the repo was already covered", a.targets)
			}
		})
	}
}

func TestExecuteAddRepo_RefusesAnEmptyTarget(t *testing.T) {
	if err := ExecuteAddRepo(context.Background(), &recordingAdder{}, coverageGapCard(""), addRepoOpt, nil); err == nil {
		t.Fatal("a request naming no repository must fail")
	}
}

func TestExecuteAddRepo_RefusesTheWrongVerb(t *testing.T) {
	opt := Option{ID: "add", Verb: VerbNoop}
	if err := ExecuteAddRepo(context.Background(), &recordingAdder{}, coverageGapCard("acme/docs"), opt, nil); err == nil {
		t.Fatal("the executor must refuse an option bound to a different verb")
	}
}

// A surface without the capability must fail loudly: the store CAS-resolves
// only after the verb returns nil, so a silent success would consume the card
// and leave the repository exactly as unwatched as before.
func TestExecuteAddRepo_RefusesWhenTheSurfaceCannotPerformIt(t *testing.T) {
	err := ExecuteAddRepo(context.Background(), nil, coverageGapCard("acme/docs"), addRepoOpt, nil)
	if err == nil {
		t.Fatal("a surface with no adder must fail rather than silently succeed")
	}
	if !strings.Contains(err.Error(), "not available on this surface") {
		t.Errorf("error = %q, want it to say the surface cannot perform the verb", err)
	}
}

// A failing writer must propagate, for the same CAS reason.
func TestExecuteAddRepo_PropagatesWriterFailure(t *testing.T) {
	a := &recordingAdder{err: errors.New("no project board exists for acme/docs")}
	err := ExecuteAddRepo(context.Background(), a, coverageGapCard("acme/docs"), addRepoOpt, nil)
	if err == nil {
		t.Fatal("a writer failure must propagate so the card stays open")
	}
	if !strings.Contains(err.Error(), "no project board") {
		t.Errorf("error = %q, want the writer's own message preserved", err)
	}
}

// --- pr.updateBranch (#1575) -------------------------------------------------

// recordingUpdater captures every (owner, repo, number) the verb resolved, so
// "the forge was never touched" is an assertion rather than an inference.
type recordingUpdater struct {
	targets []string
	heads   []string
	err     error
}

func (u *recordingUpdater) UpdatePRBranch(_ context.Context, owner, repo string, number int, expectedHeadSHA string) error {
	u.heads = append(u.heads, expectedHeadSHA)
	u.targets = append(u.targets, fmt.Sprintf("%s/%s#%d", owner, repo, number))
	return u.err
}

func behindCard(repo string, pr int) *DecisionRequest {
	return &DecisionRequest{
		ID:             "dr_gate",
		IdempotencyKey: fmt.Sprintf("human-gate:%s#%d", repo, pr),
		Producer:       "human-gate",
		Context:        Context{Repo: repo, PR: pr},
		Options: []Option{
			{ID: "update-branch", Verb: VerbPRUpdateBranch},
			{ID: "dismiss", Verb: VerbNoop},
		},
	}
}

var updateBranchOpt = Option{ID: "update-branch", Verb: VerbPRUpdateBranch}

func TestExecuteUpdatePRBranch_UpdatesAConfiguredRepo(t *testing.T) {
	// Matched the way the workspace sweep matches coverage, so a manifest entry
	// written as either `name` or `owner/name` authorises the repo the producer
	// carded.
	for _, configured := range [][]string{
		{"acme/web"},
		{"web"},
		{"other/thing", "acme/web"},
	} {
		u := &recordingUpdater{}
		if err := ExecuteUpdatePRBranch(context.Background(), u, behindCard("acme/web", 1546), updateBranchOpt, configured); err != nil {
			t.Fatalf("configured=%v: ExecuteUpdatePRBranch() error: %v", configured, err)
		}
		if len(u.targets) != 1 || u.targets[0] != "acme/web#1546" {
			t.Fatalf("configured=%v: forge saw %v, want [acme/web#1546]", configured, u.targets)
		}
		// The card records no head, so the verb must not claim to expect one.
		if len(u.heads) != 1 || u.heads[0] != "" {
			t.Fatalf("configured=%v: expected heads %q, want one empty", configured, u.heads)
		}
	}
}

// BOTH coordinates come from the persisted request and nowhere else. A
// caller-supplied PR number would turn a card about one stale PR into a general
// "merge base into any PR in a configured repo" primitive, so args are refused
// outright rather than ignored — an ignored argument is a silent invitation to
// add policy at the surface later.
func TestExecuteUpdatePRBranch_RefusesCallerSuppliedPolicy(t *testing.T) {
	for _, args := range []map[string]any{
		{"number": 99},
		{"repo": "attacker/evil"},
		{"owner": "attacker"},
		{"force": true},
	} {
		u := &recordingUpdater{}
		opt := Option{ID: "update-branch", Verb: VerbPRUpdateBranch, Args: args}
		err := ExecuteUpdatePRBranch(context.Background(), u, behindCard("acme/web", 1546), opt, []string{"acme/web"})
		if !errors.Is(err, ErrVerbArgsNotAccepted) {
			t.Fatalf("args=%v: error = %v, want ErrVerbArgsNotAccepted", args, err)
		}
		if len(u.targets) != 0 {
			t.Fatalf("args=%v: the forge was reached: %v", args, u.targets)
		}
	}
}

// The configured list is the security boundary: it comes from the thing an
// operator edits deliberately, never from the request being resolved.
func TestExecuteUpdatePRBranch_RefusesATargetOutsideTheConfiguredList(t *testing.T) {
	for _, tc := range []struct {
		name       string
		cardRepo   string
		configured []string
	}{
		{"foreign repo", "attacker/evil", []string{"acme/web"}},
		{"nothing configured", "acme/web", nil},
		{"near-miss name", "acme/web-staging", []string{"acme/web"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &recordingUpdater{}
			err := ExecuteUpdatePRBranch(context.Background(), u, behindCard(tc.cardRepo, 7), updateBranchOpt, tc.configured)
			if !errors.Is(err, ErrVerbTargetNotConfigured) {
				t.Fatalf("error = %v, want ErrVerbTargetNotConfigured", err)
			}
			if len(u.targets) != 0 {
				t.Fatalf("the forge was reached: %v", u.targets)
			}
		})
	}
}

// The store CAS-resolves only after the verb returns nil, so every refusal here
// must be loud. A silent success would consume the card and leave the PR
// exactly as stuck as before, with the one affordance that could have fixed it
// now gone.
func TestExecuteUpdatePRBranch_FailsLoudlyRatherThanSilentlySucceeding(t *testing.T) {
	if err := ExecuteUpdatePRBranch(context.Background(), &recordingUpdater{}, nil, updateBranchOpt, []string{"acme/web"}); err == nil {
		t.Error("a nil request must be refused")
	}
	if err := ExecuteUpdatePRBranch(context.Background(), &recordingUpdater{},
		behindCard("", 7), updateBranchOpt, []string{"acme/web"}); err == nil {
		t.Error("a request naming no repository must be refused")
	}
	if err := ExecuteUpdatePRBranch(context.Background(), &recordingUpdater{},
		behindCard("acme/web", 0), updateBranchOpt, []string{"acme/web"}); err == nil {
		t.Error("a request naming no pull request must be refused")
	}
	if err := ExecuteUpdatePRBranch(context.Background(), &recordingUpdater{},
		behindCard("notownerrepo", 7), updateBranchOpt, []string{"notownerrepo"}); err == nil {
		t.Error("a target that is not owner/name must be refused")
	}
	if err := ExecuteUpdatePRBranch(context.Background(), &recordingUpdater{},
		behindCard("acme/web", 7), Option{ID: "x", Verb: VerbNoop}, []string{"acme/web"}); err == nil {
		t.Error("a mis-dispatched verb must be refused")
	}
	// A surface without the capability says so rather than succeeding.
	if err := ExecuteUpdatePRBranch(context.Background(), nil,
		behindCard("acme/web", 7), updateBranchOpt, []string{"acme/web"}); err == nil {
		t.Error("an executor with no updater must be refused")
	}
	// A real forge failure propagates — the card must survive to say the PR is
	// still behind.
	boom := errors.New("update-branch: 409")
	err := ExecuteUpdatePRBranch(context.Background(), &recordingUpdater{err: boom},
		behindCard("acme/web", 7), updateBranchOpt, []string{"acme/web"})
	if !errors.Is(err, boom) {
		t.Errorf("error = %v, want the forge failure", err)
	}
}

// --- doctor.applyRemedy and doctor.recheck (ADR-025 § 7) --------------------

func TestVerbAllowlistIncludesDoctorVerbs(t *testing.T) {
	for _, v := range []string{VerbDoctorApplyRemedy, VerbDoctorRecheck} {
		if !IsRegisteredVerb(v) {
			t.Errorf("%q must be registered", v)
		}
		if !IsCLIExecutableVerb(v) {
			t.Errorf("%q must be CLI-executable", v)
		}
	}
	// Nothing generic or adjacent to the remedy engine is reachable by
	// guessing: a card can apply a declared remedy or re-check, and nothing else.
	for _, v := range []string{"doctor.applyRemedy ", "doctor.fix", "doctor.run", "doctor.exec",
		"doctor.applyVerb", "doctor.apply", "remedy.apply", "unknown.verb"} {
		if IsRegisteredVerb(v) {
			t.Errorf("verb %q must NOT be registered", v)
		}
	}
	req := doctorCardReq()
	req.Options = append(req.Options, Option{ID: "rogue", Verb: "doctor.fix"})
	if _, err := ValidateOption(req, "rogue"); err == nil {
		t.Error("an option naming an unregistered doctor verb validated")
	}
	if _, err := ValidateOption(req, "apply-release"); err != nil {
		t.Errorf("the declared apply option was rejected: %v", err)
	}
}

const testDoctorFP = "0123456789abcdef"

func doctorCardReq() *DecisionRequest {
	return &DecisionRequest{
		ID:             "dr_doc",
		Producer:       DoctorProducer,
		IdempotencyKey: DoctorCardKey("serve_lease", testDoctorFP),
		Options: []Option{
			{ID: "apply-release", Verb: VerbDoctorApplyRemedy,
				Args: map[string]any{DoctorOptionArgFingerprint: testDoctorFP, DoctorOptionArgRemedyID: "release"}},
			{ID: "recheck", Verb: VerbDoctorRecheck, Args: map[string]any{DoctorOptionArgFingerprint: testDoctorFP}},
		},
	}
}

type recordingDoctor struct {
	applied, rechecked []string
	outcome            string
	present            bool
	err                error
}

func (d *recordingDoctor) ApplyRemedy(_ context.Context, check, fp, remedyID string) (DoctorRemedyOutcome, error) {
	d.applied = append(d.applied, check+"/"+fp+"/"+remedyID)
	return DoctorRemedyOutcome{Outcome: d.outcome, Detail: "detail"}, d.err
}

func (d *recordingDoctor) Recheck(_ context.Context, check, fp string) (bool, error) {
	d.rechecked = append(d.rechecked, check+"/"+fp)
	return d.present, d.err
}

func TestParseDoctorCardKey(t *testing.T) {
	check, fp, ok := ParseDoctorCardKey(DoctorCardKey("serve_lease", testDoctorFP))
	if !ok || check != "serve_lease" || fp != testDoctorFP {
		t.Fatalf("round trip = %q %q %v", check, fp, ok)
	}
	for _, key := range []string{"", "doctor:", "doctor:serve_lease", "api-budget:serve_lease:" + testDoctorFP,
		"doctor:../x:" + testDoctorFP, "doctor:serve_lease:XYZ", "doctor:serve_lease:" + testDoctorFP + ":extra"} {
		if _, _, ok := ParseDoctorCardKey(key); ok {
			t.Errorf("ParseDoctorCardKey(%q) accepted a malformed key", key)
		}
	}
}

// The target comes from the persisted card: the engine is called with the
// card's own check and fingerprint.
func TestExecuteDoctorApplyRemedy_AppliesTheDeclaredRemedy(t *testing.T) {
	for outcome, wantErr := range map[string]bool{"fixed": false, "stale": false, "still-present": true,
		"blocked": true, "conflict": true, "skipped": true} {
		d := &recordingDoctor{outcome: outcome}
		req := doctorCardReq()
		err := ExecuteDoctorApplyRemedy(context.Background(), d, req, req.Options[0])
		if (err != nil) != wantErr {
			t.Errorf("outcome %s: err = %v, want error %v", outcome, err, wantErr)
		}
		if want := []string{"serve_lease/" + testDoctorFP + "/release"}; !reflect.DeepEqual(d.applied, want) {
			t.Errorf("outcome %s: applied %v, want %v", outcome, d.applied, want)
		}
	}
}

func TestExecuteDoctorApplyRemedy_Refusals(t *testing.T) {
	cases := map[string]func(*DecisionRequest, *Option){
		"wrong verb":         func(_ *DecisionRequest, o *Option) { o.Verb = VerbDoctorRecheck },
		"foreign producer":   func(r *DecisionRequest, _ *Option) { r.Producer = "human-gate" },
		"malformed key":      func(r *DecisionRequest, _ *Option) { r.IdempotencyKey = "doctor:nope" },
		"extra arg":          func(_ *DecisionRequest, o *Option) { o.Args["verb"] = "shell.exec" },
		"missing remedy":     func(_ *DecisionRequest, o *Option) { delete(o.Args, DoctorOptionArgRemedyID) },
		"foreign fp":         func(_ *DecisionRequest, o *Option) { o.Args[DoctorOptionArgFingerprint] = "fedcba9876543210" },
		"non-string fp":      func(_ *DecisionRequest, o *Option) { o.Args[DoctorOptionArgFingerprint] = 7 },
		"malformed remedyId": func(_ *DecisionRequest, o *Option) { o.Args[DoctorOptionArgRemedyID] = "../../etc" },
	}
	for name, mutate := range cases {
		d := &recordingDoctor{outcome: "fixed"}
		req := doctorCardReq()
		opt := req.Options[0]
		opt.Args = map[string]any{}
		for k, v := range req.Options[0].Args {
			opt.Args[k] = v
		}
		mutate(req, &opt)
		if err := ExecuteDoctorApplyRemedy(context.Background(), d, req, opt); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if len(d.applied) != 0 {
			t.Errorf("%s: the remedy engine was called", name)
		}
	}
	req := doctorCardReq()
	if err := ExecuteDoctorApplyRemedy(context.Background(), nil, req, req.Options[0]); err == nil {
		t.Error("a surface without the remedy engine succeeded silently")
	}
}

func TestExecuteDoctorRecheck(t *testing.T) {
	req := doctorCardReq()
	gone := &recordingDoctor{}
	if err := ExecuteDoctorRecheck(context.Background(), gone, req, req.Options[1]); err != nil {
		t.Fatalf("recheck of a cleared finding: %v", err)
	}
	if want := []string{"serve_lease/" + testDoctorFP}; !reflect.DeepEqual(gone.rechecked, want) {
		t.Fatalf("rechecked %v, want %v", gone.rechecked, want)
	}
	present := &recordingDoctor{present: true}
	if err := ExecuteDoctorRecheck(context.Background(), present, req, req.Options[1]); !errors.Is(err, ErrDoctorFindingStillPresent) {
		t.Fatalf("recheck of a present finding = %v, want still present", err)
	}
	failing := &recordingDoctor{err: errors.New("check did not complete")}
	if err := ExecuteDoctorRecheck(context.Background(), failing, req, req.Options[1]); err == nil {
		t.Fatal("a recheck that could not run resolved the card")
	}
	// The remedy ID is not a recheck argument.
	if err := ExecuteDoctorRecheck(context.Background(), gone, req, Option{ID: "recheck", Verb: VerbDoctorRecheck,
		Args: map[string]any{DoctorOptionArgFingerprint: testDoctorFP, DoctorOptionArgRemedyID: "release"}}); err == nil {
		t.Fatal("recheck accepted a remedy ID")
	}
}

// --- issue.rerunPostMerge (#3081) ---------------------------------------------

type rerunRecorder struct {
	repo  string
	issue int
	calls int
	err   error
}

func (r *rerunRecorder) ResolveRerunTarget(_ context.Context, repo string, issue int) (int, error) {
	r.repo, r.issue = repo, issue
	r.calls++
	if r.err != nil {
		return 0, r.err
	}
	return 7, nil
}

func (r *rerunRecorder) RunPostMergeRerun(context.Context, string, int, int) error {
	panic("the executor must not run the hook inside the store lock (#3353)")
}

func TestExecuteRerunPostMerge_TargetsOnlyThePersistedContext(t *testing.T) {
	req := &DecisionRequest{ID: "r1", Context: Context{Repo: "o/app", Issue: 12}}
	opt := Option{ID: "rerun", Verb: VerbIssueRerunPostMerge}
	rec := &rerunRecorder{}
	var queued *VerbQueuedError
	if err := ExecuteRerunPostMerge(context.Background(), rec, req, opt, []string{"o/app"}); !errors.As(err, &queued) {
		t.Fatalf("rerun: err = %v, want *VerbQueuedError", err)
	}
	if queued.Repo != "o/app" || queued.Issue != 12 || queued.PR != 7 {
		t.Fatalf("queued = %+v", queued)
	}
	if rec.calls != 1 || rec.repo != "o/app" || rec.issue != 12 {
		t.Fatalf("rerun targeted %s#%d (%d calls)", rec.repo, rec.issue, rec.calls)
	}

	refusals := map[string]func() error{
		"args": func() error {
			return ExecuteRerunPostMerge(context.Background(), rec, req,
				Option{ID: "rerun", Verb: VerbIssueRerunPostMerge, Args: map[string]any{"issueNumber": 99}}, []string{"o/app"})
		},
		"wrong verb": func() error {
			return ExecuteRerunPostMerge(context.Background(), rec, req, Option{ID: "x", Verb: VerbNoop}, []string{"o/app"})
		},
		"unconfigured repo": func() error {
			return ExecuteRerunPostMerge(context.Background(), rec, req, opt, []string{"o/other"})
		},
		"no issue": func() error {
			return ExecuteRerunPostMerge(context.Background(), rec,
				&DecisionRequest{ID: "r2", Context: Context{Repo: "o/app"}}, opt, []string{"o/app"})
		},
		"no capability": func() error {
			return ExecuteRerunPostMerge(context.Background(), nil, req, opt, []string{"o/app"})
		},
	}
	for name, call := range refusals {
		if err := call(); err == nil {
			t.Errorf("%s: want a refusal", name)
		}
	}
	if rec.calls != 1 {
		t.Fatalf("a refused call reached the runner: %d calls", rec.calls)
	}
}

// #3353: a failed target read names its cause in a caller-safe type.
func TestExecuteRerunPostMerge_TargetFailureNamesTheCause(t *testing.T) {
	req := &DecisionRequest{ID: "r1", Context: Context{Repo: "o/app", Issue: 12}}
	rec := &rerunRecorder{err: errors.New("no merged pull request closes it")}
	err := ExecuteRerunPostMerge(context.Background(), rec, req,
		Option{ID: "rerun", Verb: VerbIssueRerunPostMerge}, []string{"o/app"})
	var cause *VerbCauseError
	if !errors.As(err, &cause) || !strings.Contains(cause.Cause, "no merged pull request") {
		t.Fatalf("err = %v, want *VerbCauseError naming the cause", err)
	}
}

// --- issue.closeRemainder (#3487) ---------------------------------------------

type closeRecorder struct {
	calls       int
	repo        string
	issue, pr   int
	fingerprint string
	criteria    []RemainderCriterion
	err         error
}

func (r *closeRecorder) CloseRemainder(_ context.Context, repo string, issue, pr int, fingerprint string, criteria []RemainderCriterion) error {
	r.calls++
	r.repo, r.issue, r.pr, r.fingerprint, r.criteria = repo, issue, pr, fingerprint, criteria
	return r.err
}

func TestExecuteCloseRemainder(t *testing.T) {
	configured := []string{"o/app"}
	base := DecisionRequest{ID: "r1", Producer: ProducerNotPipelineActionable, Context: Context{Repo: "o/app", Issue: 12}}
	decoded := []any{map[string]any{"text": "A", "evidence": "undecidable"}}
	typed := []RemainderCriterion{{Text: "A", Evidence: "undecidable"}}
	opt := Option{ID: "close", Verb: VerbIssueCloseRemainder,
		Args: map[string]any{"pr": float64(5), "criteria": decoded, "remainder_fingerprint": "sha256:x"}}
	decided := WithResolver(context.Background(), "jane")

	// Args hold Go values before the store round-trips them and decoded JSON after.
	for name, args := range map[string]map[string]any{
		"decoded": opt.Args,
		"typed":   {"pr": 5, "criteria": typed, "remainder_fingerprint": "sha256:x"},
	} {
		rec := &closeRecorder{}
		o := opt
		o.Args = args
		if err := ExecuteCloseRemainder(decided, rec, &base, o, configured); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if rec.calls != 1 || rec.repo != "o/app" || rec.issue != 12 || rec.pr != 5 || rec.fingerprint != "sha256:x" ||
			!slices.Equal(rec.criteria, typed) {
			t.Fatalf("%s: closer got %+v", name, rec)
		}
	}

	otherProducer, noRepo, noIssue := base, base, base
	otherProducer.Producer = "owner-action"
	noRepo.Context.Repo = ""
	noIssue.Context.Issue = 0
	with := func(key string, value any) Option {
		o := opt
		o.Args = maps.Clone(opt.Args)
		if value == nil {
			delete(o.Args, key)
		} else {
			o.Args[key] = value
		}
		return o
	}
	for name, tc := range map[string]struct {
		req        *DecisionRequest
		opt        Option
		want       string
		configured []string
		noCloser   bool
		noResolver bool
	}{
		"nil request":       {opt: opt, want: "requires the persisted request"},
		"wrong verb":        {req: &base, opt: Option{Verb: VerbNoop}, want: "invoked for verb"},
		"other producer":    {req: &otherProducer, opt: opt, want: "not offered by producer"},
		"no repo":           {req: &noRepo, opt: opt, want: "names no repository"},
		"no issue":          {req: &noIssue, opt: opt, want: "names no issue"},
		"unconfigured repo": {req: &base, opt: opt, configured: []string{"o/other"}, want: ErrVerbTargetNotConfigured.Error()},
		"target in args":    {req: &base, opt: with("issueNumber", 99), want: "accepts only"},
		"no PR":             {req: &base, opt: with("pr", nil), want: "no partial pull request"},
		"no fingerprint":    {req: &base, opt: with("remainder_fingerprint", nil), want: "no remainder fingerprint"},
		"no criteria":       {req: &base, opt: with("criteria", nil), want: "lists no open criteria"},
		"empty criteria":    {req: &base, opt: with("criteria", []any{}), want: "lists no open criteria"},
		"zero PR":           {req: &base, opt: with("pr", 0), want: "no partial pull request"},
		"PR as a string":    {req: &base, opt: with("pr", "5"), want: "accepts only"},
		"criteria as text":  {req: &base, opt: with("criteria", "A"), want: "accepts only"},
		"no resolver":       {req: &base, opt: opt, noResolver: true, want: "needs the person who decided"},
		"no capability":     {req: &base, opt: opt, noCloser: true, want: "not available on this surface"},
	} {
		rec := &closeRecorder{}
		var closer RemainderCloser = rec
		if tc.noCloser {
			closer = nil
		}
		repos := configured
		if tc.configured != nil {
			repos = tc.configured
		}
		ctx := decided
		if tc.noResolver {
			ctx = context.Background()
		}
		err := ExecuteCloseRemainder(ctx, closer, tc.req, tc.opt, repos)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
		if rec.calls != 0 {
			t.Errorf("%s: a refusal reached the closer", name)
		}
	}

	err := ExecuteCloseRemainder(decided, &closeRecorder{err: errors.New("forge down")}, &base, opt, configured)
	var cause *VerbCauseError
	if !errors.As(err, &cause) || cause.Cause != "forge down" {
		t.Errorf("err = %v, want *VerbCauseError naming the cause", err)
	}

	// The verbs other surfaces mirror from this registry (ADR 015 § B).
	for _, v := range []Verb{"issue.rerunPostMerge", "issue.closeRemainder"} {
		if !IsRegisteredVerb(v) {
			t.Errorf("%s is not registered", v)
		}
	}
	if IsCLIExecutableVerb(VerbIssueCloseRemainder) {
		t.Error("the close needs the daemon's clients")
	}
}

// A close of the remainder is one run's observation, so it is no remedy that
// Raise protects from a downgrade; another verb still is.
func TestRaise_AckOnlyRaiseReplacesCloseRemainder(t *testing.T) {
	for verb, wantKept := range map[Verb]bool{VerbIssueCloseRemainder: false, VerbIssueClose: true} {
		s := newTestStore(t)
		first := validRequest(mustID(t), "k:close")
		first.Options = append(first.Options, Option{ID: "close", Label: "Close", Verb: verb})
		_, id, err := s.Raise(first)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.Raise(validRequest(mustID(t), "k:close")); err != nil {
			t.Fatal(err)
		}
		got, found, err := s.Get(id)
		if err != nil || !found {
			t.Fatalf("get: found=%v err=%v", found, err)
		}
		if kept := got.FindOption("close") != nil; kept != wantKept {
			t.Errorf("%s: option kept = %v, want %v", verb, kept, wantKept)
		}
	}
}
