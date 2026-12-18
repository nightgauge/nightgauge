package orchestrator

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/providerkey"
	"github.com/nightgauge/nightgauge/internal/runstate"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/nightgauge/nightgauge/pkg/types"
)

const billingDetail = `API Error: 400 {"type":"error","error":{"type":"billing_error","message":"Your credit balance is too low"}}`

// providerBillingScheduler is the repo-halt fixture with a real attention
// store, so the fleet card can be observed (#3769).
func providerBillingScheduler(t *testing.T) *AutonomousScheduler {
	t.Helper()
	as, _ := newRepoHaltScheduler(t)
	as.attention = newAttentionStore(layouttest.Repo(t))
	return as
}

func providerBillingHaltCards(t *testing.T, as *AutonomousScheduler) []attention.DecisionRequest {
	t.Helper()
	var out []attention.DecisionRequest
	for _, r := range openRequests(t, as) {
		if r.IdempotencyKey == keyProviderBillingHalt && !r.Lifecycle.State.IsTerminal() {
			out = append(out, r)
		}
	}
	return out
}

func providerBillingHaltCardOpen(t *testing.T, as *AutonomousScheduler) bool {
	t.Helper()
	return len(providerBillingHaltCards(t, as)) > 0
}

func failedKeys(as *AutonomousScheduler) []string {
	as.mu.Lock()
	defer as.mu.Unlock()
	var out []string
	for _, f := range as.state.Failed {
		out = append(out, fmt.Sprintf("%s#%d", f.Repo, f.Number))
	}
	return out
}

func fleetStop(as *AutonomousScheduler) dispatchStop {
	return as.dispatchStopFor(CandidateItem{Repo: "acme/api", Number: 20}, 1)
}

func TestProviderBilling_FirstRejectionPausesFleet(t *testing.T) {
	t.Parallel()
	as := providerBillingScheduler(t)

	as.NotifyComplete("acme/web", 10, false, false, TerminalKindProviderBilling, billingDetail)
	as.drainBackground()

	as.mu.Lock()
	st := *as.state
	as.mu.Unlock()
	if st.Status != "paused" {
		t.Fatalf("Status = %q, want paused", st.Status)
	}
	if st.MachineHalt == nil || st.MachineHalt.Tag != haltTagProviderBilling {
		t.Fatalf("MachineHalt = %+v, want tag %q", st.MachineHalt, haltTagProviderBilling)
	}
	if !strings.Contains(st.PauseReason, "Anthropic") || !strings.Contains(st.PauseReason, "acme/web#10") {
		t.Fatalf("PauseReason %q does not name the provider and triggering issue", st.PauseReason)
	}
	if got := fleetStop(as); got != dispatchStopFleet {
		t.Fatalf("dispatchStopFor = %v, want dispatchStopFleet", got)
	}
	cards := providerBillingHaltCards(t, as)
	if len(cards) != 1 {
		t.Fatalf("fleet provider-billing cards = %d, want 1", len(cards))
	}
	c := cards[0]
	if !strings.Contains(c.Title, "Anthropic") || !strings.Contains(c.Title, "#10") || !strings.Contains(c.Body, "acme/web#10") {
		t.Fatalf("card does not name provider and triggering issue: %q / %q", c.Title, c.Body)
	}
	if c.Context.Blocker != TerminalKindProviderBilling || len(c.Options) == 0 || c.Options[0].Verb != attention.VerbAutonomousResume {
		t.Fatalf("card blocker/primary verb = %q/%+v, want provider_billing and autonomous resume", c.Context.Blocker, c.Options)
	}
	if keys := failedKeys(as); len(keys) != 1 || keys[0] != "acme/web#10" {
		t.Fatalf("Failed = %v, want only the triggering issue", keys)
	}
}

func TestProviderBilling_SecondRejectionParksOnlyItself(t *testing.T) {
	t.Parallel()
	as := providerBillingScheduler(t)

	as.NotifyComplete("acme/web", 10, false, false, TerminalKindProviderBilling, billingDetail)
	as.drainBackground()
	as.mu.Lock()
	firstReason := as.state.PauseReason
	as.mu.Unlock()

	// A run already in flight lands the same rejection under the pause.
	as.NotifyComplete("acme/api", 20, false, false, TerminalKindProviderBilling, billingDetail)
	as.drainBackground()

	as.mu.Lock()
	reason, status := as.state.PauseReason, as.state.Status
	as.mu.Unlock()
	if reason != firstReason {
		t.Fatalf("PauseReason rewritten: %q -> %q", firstReason, reason)
	}
	if status != "paused" {
		t.Fatalf("Status = %q, want paused", status)
	}
	keys := failedKeys(as)
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"acme/api#20", "acme/web#10"}) {
		t.Fatalf("Failed = %v, want exactly the two rejected issues", keys)
	}
	as.mu.Lock()
	tag := as.state.MachineHalt.Tag
	as.mu.Unlock()
	if tag != haltTagProviderBilling {
		t.Fatalf("MachineHalt.Tag = %q, want %q", tag, haltTagProviderBilling)
	}
	if n := len(providerBillingHaltCards(t, as)); n != 1 {
		t.Fatalf("fleet cards = %d, want exactly 1", n)
	}
}

func TestProviderBilling_ResumeClearsPause(t *testing.T) {
	t.Parallel()
	as := providerBillingScheduler(t)

	as.NotifyComplete("acme/web", 10, false, false, TerminalKindProviderBilling, billingDetail)
	as.drainBackground()
	as.Resume()
	as.drainBackground()

	as.mu.Lock()
	status, halt := as.state.Status, as.state.MachineHalt
	as.mu.Unlock()
	if status != "running" || halt != nil {
		t.Fatalf("after Resume: Status=%q MachineHalt=%+v, want running and nil", status, halt)
	}
	if got := fleetStop(as); got == dispatchStopFleet {
		t.Fatal("dispatch still stopped fleet-wide after Resume")
	}
	if providerBillingHaltCardOpen(t, as) {
		t.Fatal("fleet provider-billing card still open after Resume")
	}
}

func TestProviderBilling_OtherParkedKindDoesNotPause(t *testing.T) {
	t.Parallel()
	as := providerBillingScheduler(t)

	as.NotifyComplete("acme/web", 10, false, false, TerminalKindContextWindowExceeded, "context window exceeded")
	as.drainBackground()

	as.mu.Lock()
	status, halt := as.state.Status, as.state.MachineHalt
	as.mu.Unlock()
	if status != "running" || halt != nil {
		t.Fatalf("Status=%q MachineHalt=%+v, want running and nil", status, halt)
	}
}

func TestBillingProvider(t *testing.T) {
	t.Parallel()
	if got := billingProvider(billingDetail); got != "Anthropic" {
		t.Fatalf("billingProvider = %q, want Anthropic", got)
	}
	if got := billingProvider("[provider-billing] rejected"); got != "the model provider" {
		t.Fatalf("billingProvider = %q, want generic", got)
	}
}

// An operator pause or another machine halt already in force is left as it
// was: the rejection parks its own issue and raises no fleet card.
func TestProviderBilling_ExistingPauseLeftUntouched(t *testing.T) {
	t.Parallel()
	for _, tag := range []string{"user", haltTagSlotFailure} {
		t.Run(tag, func(t *testing.T) {
			t.Parallel()
			as := providerBillingScheduler(t)
			as.Pause("held by "+tag, tag)
			as.NotifyComplete("acme/web", 10, false, false, TerminalKindProviderBilling, billingDetail)
			as.drainBackground()

			as.mu.Lock()
			reason, by, halt := as.state.PauseReason, as.state.PauseTriggeredBy, as.state.MachineHalt
			as.mu.Unlock()
			if reason != "held by "+tag || by != tag {
				t.Fatalf("pause rewritten: %q by %q", reason, by)
			}
			if halt != nil && halt.Tag != tag {
				t.Fatalf("MachineHalt.Tag = %q, want %q", halt.Tag, tag)
			}
			if providerBillingHaltCardOpen(t, as) {
				t.Fatal("fleet card raised over an existing pause")
			}
		})
	}
}

// A card the operator resolved must not suppress the next pause's card.
func TestProviderBilling_SecondPauseAfterResolvedCardAlertsAgain(t *testing.T) {
	t.Parallel()
	as := providerBillingScheduler(t)
	as.NotifyComplete("acme/web", 10, false, false, TerminalKindProviderBilling, billingDetail)
	as.drainBackground()
	as.Resume()
	as.drainBackground()
	as.mu.Lock()
	as.state.Failed = nil
	as.mu.Unlock()

	time.Sleep(1100 * time.Millisecond) // PausedAt has one-second resolution
	as.NotifyComplete("acme/web", 10, false, false, TerminalKindProviderBilling, billingDetail)
	as.drainBackground()
	if !providerBillingHaltCardOpen(t, as) {
		t.Fatal("second pause raised no fleet card")
	}
}

func TestProviderBillingRemediation_NamesResumeAndRelease(t *testing.T) {
	t.Parallel()
	r := TerminalKindRemediation(TerminalKindProviderBilling)
	for _, want := range []string{"nightgauge autonomous resume", "clear-failures"} {
		if !strings.Contains(r, want) {
			t.Fatalf("remediation %q lacks %q", r, want)
		}
	}
	if strings.Contains(r, "then then") {
		t.Fatalf("remediation %q repeats 'then'", r)
	}
}

// keyedBillingScheduler is the billing fixture with a provider-key gate over
// a temporary ledger, returned so the exhausted mark can be read (#3925).
func keyedBillingScheduler(t *testing.T) (*AutonomousScheduler, *providerkey.Ledger) {
	t.Helper()
	as := providerBillingScheduler(t)
	ledger, err := providerkey.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	as.providerKeyGateOverride = &providerKeyGate{openLedger: func() (*providerkey.Ledger, error) { return ledger, nil }}
	return as, ledger
}

func assertKeyedBillingHalt(t *testing.T, as *AutonomousScheduler, ledger *providerkey.Ledger, fp string) {
	t.Helper()
	as.mu.Lock()
	st := *as.state
	rec := as.state.PausedRepos["acme/web"]
	_, apiPaused := as.state.PausedRepos["acme/api"]
	as.mu.Unlock()
	if st.Status != "running" || st.MachineHalt != nil {
		t.Fatalf("Status=%q MachineHalt=%+v, want running and nil: a keyed rejection must not pause the fleet", st.Status, st.MachineHalt)
	}
	if rec == nil || rec.TriggeredBy != haltTagProviderKey {
		t.Fatalf("acme/web pause = %+v, want a %s repo halt", rec, haltTagProviderKey)
	}
	if www := as.pausedRepoRecord("acme/www"); www == nil || www.TriggeredBy != haltTagProviderKey {
		t.Fatalf("acme/www pause = %+v, want every repository in the key's scope halted", www)
	}
	if apiPaused {
		t.Fatal("acme/api is on the default login but was paused")
	}
	for _, want := range []string{"acme/web#10", "acme/web, acme/www", fp} {
		if !strings.Contains(rec.Reason, want) {
			t.Fatalf("reason %q does not name %q", rec.Reason, want)
		}
	}
	if got := fleetStop(as); got != dispatchClear {
		t.Fatalf("dispatchStopFor(acme/api) = %v, want dispatchable", got)
	}
	if providerBillingHaltCardOpen(t, as) {
		t.Fatal("fleet provider-billing card raised for a keyed rejection")
	}
	if ex, err := ledger.IsExhausted(fp); err != nil || !ex {
		t.Fatalf("ledger IsExhausted(%s) = %v, %v; want true", fp, ex, err)
	}
}

func TestProviderBilling_KeyedRejectionPausesOnlyKeyScope(t *testing.T) {
	t.Parallel()
	as, ledger := keyedBillingScheduler(t)
	as.persistedProviderKeyOverride = func(repo string, issue int) completionProviderKey {
		return completionProviderKey{Provider: "anthropic", Fingerprint: "fp1234", Repos: []string{"acme/web", "acme/www"}}
	}

	as.NotifyComplete("acme/web", 10, false, false, TerminalKindProviderBilling, billingDetail)
	as.drainBackground()

	assertKeyedBillingHalt(t, as, ledger, "fp1234")
	if keys := failedKeys(as); len(keys) != 1 || keys[0] != "acme/web#10" {
		t.Fatalf("Failed = %v, want only the triggering issue", keys)
	}
}

// The IPC path reads the key from the run's persisted snapshot.
func TestProviderBilling_KeyedRejectionReadsPersistedRun(t *testing.T) {
	t.Parallel()
	as, ledger := keyedBillingScheduler(t)
	as.workspaceRoot = layouttest.Repo(t)
	dir, err := layout.PipelineStateDir(as.workspaceRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	runID, err := runstate.NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	rs := state.NewRuntimeState("acme/web", 10, "", runID)
	rs.BeginStage(state.StageFeatureDev)
	rs.RecordProviderAuth(state.StageFeatureDev, string(providerkey.AuthStoredKey), "fp5678", "", "anthropic",
		[]string{"acme/www", "acme/web"})
	if err := rs.Persist(dir); err != nil {
		t.Fatal(err)
	}

	as.NotifyComplete("acme/web", 10, false, false, TerminalKindProviderBilling, billingDetail)
	as.drainBackground()

	assertKeyedBillingHalt(t, as, ledger, "fp5678")
}

// #4232: a billing rejection on a stored key whose scope runs
// on_exhausted: fallback is recoverable, not an operator park. The key is
// marked exhausted, the issue earns one retry on the subscription login, and
// the kind's operator hold is lifted for it. The retry re-runs unkeyed (the
// re-run records fallback_subscription), so a second rejection on the same
// issue arrives without the key and parks as before.
func TestProviderBilling_KeyedRejectionFallsBackOnceThenParks(t *testing.T) {
	t.Parallel()
	as, ledger := keyedBillingScheduler(t)
	budget := 200.0
	sc := &config.ProviderAPIKeyScope{Enabled: true,
		UseFor:      config.ProviderKeyUseFor{Repos: []string{"acme/web", "acme/www"}},
		BudgetUSD:   &budget,
		Expires:     "2027-01-12",
		OnExhausted: config.OnExhaustedFallback}
	as.providerKeyGateOverride.scope = func(string) *config.ProviderAPIKeyScope { return sc }
	as.persistedProviderKeyOverride = func(repo string, issue int) completionProviderKey {
		return completionProviderKey{Provider: "anthropic", Fingerprint: "fp1234", Repos: []string{"acme/web", "acme/www"}}
	}

	as.NotifyComplete("acme/web", 10, false, false, TerminalKindProviderBilling, billingDetail)
	as.drainBackground()

	// Phase 1 — the recoverable rejection: no pause, no card, no repo halt,
	// the key exhausted, and one retry scheduled on the subscription login.
	as.mu.Lock()
	st := *as.state
	failed := slices.Clone(as.state.Failed)
	plan := as.retryBackoff["acme/web#10"]
	as.mu.Unlock()
	if st.Status != "running" || st.MachineHalt != nil {
		t.Fatalf("Status=%q MachineHalt=%+v, want running and nil: a fallback-scope rejection must not pause the fleet", st.Status, st.MachineHalt)
	}
	if len(st.PausedRepos) != 0 {
		t.Fatalf("PausedRepos = %v, want none", st.PausedRepos)
	}
	if providerBillingHaltCardOpen(t, as) {
		t.Fatal("fleet provider-billing card raised for a recoverable rejection")
	}
	if got := as.dispatchStopFor(CandidateItem{Repo: "acme/web", Number: 10}, 1); got != dispatchClear {
		t.Fatalf("dispatchStopFor(acme/web#10) = %v, want dispatchable", got)
	}
	if plan.Kind != TerminalKindProviderBilling || plan.Attempts != 1 || !plan.Until.After(time.Now().Add(time.Minute)) {
		t.Fatalf("retryBackoff = %+v, want one provider_billing retry ~%v out", plan, providerBillingFallbackBackoff)
	}
	if len(failed) != 1 || failed[0].Repo != "acme/web" || failed[0].Number != 10 || failed[0].AttemptCount != 1 {
		t.Fatalf("Failed = %+v, want the one issue's first attempt", failed)
	}
	if !failed[0].KeyFallbackRetry {
		t.Fatal("KeyFallbackRetry = false; want the scheduled fallback flagged")
	}
	if got := failed[0].hold(); got != HoldNone {
		t.Fatalf("hold() = %v, want HoldNone while the retry is scheduled", got)
	}
	var pending bool
	for _, pr := range st.PendingRetries {
		pending = pending || (pr.Repo == "acme/web" && pr.Number == 10 && pr.Kind == TerminalKindProviderBilling && pr.Attempts == 1)
	}
	if !pending {
		t.Fatalf("PendingRetries = %+v, want acme/web#10 projected", st.PendingRetries)
	}
	if ex, err := ledger.IsExhausted("fp1234"); err != nil || !ex {
		t.Fatalf("ledger IsExhausted(fp1234) = %v, %v; want true", ex, err)
	}
	if !strings.Contains(failed[0].Reason, "on_exhausted: fallback") || !strings.Contains(failed[0].Reason, billingDetail) {
		t.Fatalf("reason %q does not name the fallback and carry the detail", failed[0].Reason)
	}

	// Phase 2 — the re-run happens on the subscription login; its rejection
	// arrives unkeyed and parks the fleet as any unkeyed billing rejection.
	as.persistedProviderKeyOverride = func(repo string, issue int) completionProviderKey {
		return completionProviderKey{}
	}
	as.NotifyComplete("acme/web", 10, false, false, TerminalKindProviderBilling, billingDetail)
	as.drainBackground()

	as.mu.Lock()
	st = *as.state
	failed = slices.Clone(as.state.Failed)
	as.mu.Unlock()
	if st.Status != "paused" || st.MachineHalt == nil || st.MachineHalt.Tag != haltTagProviderBilling {
		t.Fatalf("Status=%q MachineHalt=%+v, want the fleet paused under %q", st.Status, st.MachineHalt, haltTagProviderBilling)
	}
	if len(failed) != 1 || failed[0].AttemptCount != 2 || failed[0].KeyFallbackRetry {
		t.Fatalf("Failed = %+v, want the entry re-armed on attempt 2 without the fallback flag", failed)
	}
	if got := failed[0].hold(); got != HoldOperatorResume {
		t.Fatalf("hold() = %v, want the operator hold once parked", got)
	}
	if !providerBillingHaltCardOpen(t, as) {
		t.Fatal("the parked rejection raised no fleet card")
	}
}

func (as *AutonomousScheduler) pausedRepoRecord(repo string) *RepoPauseRecord {
	as.mu.Lock()
	defer as.mu.Unlock()
	return as.state.PausedRepos[repo]
}

func TestProviderKeyForCompletion(t *testing.T) {
	t.Parallel()
	stored := string(providerkey.AuthStoredKey)
	cases := []struct {
		name    string
		auth    string
		fp      string
		scope   []string
		success bool
		kind    string
		nilRun  bool
		want    completionProviderKey
	}{
		{name: "nil runtime", nilRun: true, kind: TerminalKindProviderBilling},
		{name: "no record", kind: TerminalKindProviderBilling},
		{name: "fallback subscription", auth: string(providerkey.AuthFallbackSubscription), fp: "fp", kind: TerminalKindProviderBilling},
		{name: "success", auth: stored, fp: "fp", success: true, kind: TerminalKindProviderBilling},
		{name: "other kind", auth: stored, fp: "fp", kind: TerminalKindContextWindowExceeded},
		{name: "empty fingerprint", auth: stored, kind: TerminalKindProviderBilling},
		{name: "empty scope", auth: stored, fp: "fp", kind: TerminalKindProviderBilling,
			want: completionProviderKey{Provider: "anthropic", Fingerprint: "fp", Repos: []string{"acme/web"}}},
		{name: "scope sorted", auth: stored, fp: "fp", scope: []string{"acme/www", "acme/web"}, kind: TerminalKindProviderBilling,
			want: completionProviderKey{Provider: "anthropic", Fingerprint: "fp", Repos: []string{"acme/web", "acme/www"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var rs *state.RuntimeState
			if !tc.nilRun {
				rs = state.NewRuntimeState("acme/web", 10, "", "")
				rs.BeginStage(state.StageFeatureDev)
				rs.RecordProviderAuth(state.StageFeatureDev, tc.auth, tc.fp, "", "anthropic", tc.scope)
			}
			got := providerKeyForCompletion(rs, tc.success, tc.kind)
			if got.Provider != tc.want.Provider || got.Fingerprint != tc.want.Fingerprint || !slices.Equal(got.Repos, tc.want.Repos) {
				t.Fatalf("providerKeyForCompletion = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// applyProviderKeyGrant records the provider and the sorted scope the
// completion path reads (#3925).
func TestApplyProviderKeyGrant_RecordsProviderAndScope(t *testing.T) {
	t.Parallel()
	s := &Scheduler{}
	grant := providerkey.Grant{Provider: "anthropic", Fingerprint: "fp9", Auth: providerkey.AuthStoredKey}
	for _, tc := range []struct {
		scope []string
		want  []string
	}{
		{scope: []string{"acme/www", " Acme/Docs"}, want: []string{"acme/docs", "acme/www"}},
		{scope: nil, want: []string{"acme/docs"}},
	} {
		rs := state.NewRuntimeState("acme/docs", 3, "", "")
		s.applyProviderKeyGrant(grant, tc.scope, types.BoardItem{Repo: "acme/docs", Number: 3}, rs, state.StageFeatureDev)
		got, ok := rs.ProviderAuthFor(state.StageFeatureDev)
		if !ok || got.Provider != "anthropic" || got.Fingerprint != "fp9" || !slices.Equal(got.ScopeRepos, tc.want) {
			t.Fatalf("recorded %+v, want provider anthropic and scope %v", got, tc.want)
		}
	}
}

// Scope entries match as InScope matches them: trimmed, case-insensitive, and
// the rejected repository is always paused under its own spelling (#3925).
func TestProviderKeyScopeRepos_NormalisesAndIncludesRepo(t *testing.T) {
	t.Parallel()
	got := providerKeyScopeRepos([]string{" Acme/Web ", "acme/www", "ACME/WWW", ""}, "acme/web")
	want := []string{"acme/web", "acme/www"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("providerKeyScopeRepos = %v, want %v", got, want)
	}
	if got := providerKeyScopeRepos([]string{"acme/www"}, "acme/web"); strings.Join(got, ",") != "acme/web,acme/www" {
		t.Fatalf("rejected repo missing from scope: %v", got)
	}
}
