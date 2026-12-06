package orchestrator

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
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
