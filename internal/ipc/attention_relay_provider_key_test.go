package ipc

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/providerkey"
)

// fundingCard is a daemon with one open funding card of the given kind, raised
// by the producer's own builder over a real choice store.
func fundingCard(t *testing.T, kind providerkey.EpisodeKind) (*grantFixture, *attention.Store, string) {
	t.Helper()
	layouttest.StateHome(t)
	root, dir, now := layouttest.Repo(t), t.TempDir(), time.Now()
	sched := orchestrator.NewScheduler(nil, orchestrator.SchedulerConfig{WorkspaceRoot: root})
	expires := now.AddDate(0, 1, 0).Format("2006-01-02")
	if err := sched.UseProviderKeyGateForTest(grantScope(config.OnExhaustedAsk, 50, expires), grantFakeKeys{}, dir, time.Now); err != nil {
		t.Fatal(err)
	}
	ledger, err := providerkey.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(nil)
	s.SetScheduler(sched)
	s.SetAutonomousScheduler(orchestrator.NewAutonomousScheduler(sched, nil, nil, nil, orchestrator.DefaultAutonomousConfig(), root))
	f := &grantFixture{s: s, sched: sched, ledger: ledger}

	ep := providerkey.Episode{Kind: kind, Provider: "anthropic", Fingerprint: "fp1"}
	if kind == providerkey.EpisodePlan {
		ep = providerkey.Episode{Kind: kind, Provider: "anthropic", Bucket: "five_hour", ResetsAt: now.Add(3 * time.Hour)}
	}
	rec, err := ledger.Choices().Open(ep, "acme/app", 1, now)
	if err != nil {
		t.Fatal(err)
	}
	grant := providerkey.Grant{Provider: "anthropic", Fingerprint: "fp1"}
	grant.Decision.Episode, grant.Decision.EpisodeKey = &rec.Episode, rec.Key()
	store := s.attentionStore()
	card := orchestrator.BuildProviderKeyChoice(grant, []string{"acme/app"}, nil, attention.Context{Repo: "acme/app"})
	if card.ID, err = attention.NewID(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Raise(card); err != nil {
		t.Fatal(err)
	}
	return f, store, onlyOpenRequest(t, s).ID
}

func (f *grantFixture) storedChoice(t *testing.T) string {
	t.Helper()
	recs, err := f.ledger.Choices().Records()
	if err != nil || len(recs) != 1 {
		t.Fatalf("choice records = %+v, %v; want one", recs, err)
	}
	return recs[0].Choice
}

// A relayed answer cannot spend the machine owner's key; the same answer given
// on the machine can (#4388).
func TestApplyRelayedResolve_RefusesTheStoredKey(t *testing.T) {
	f, _, id := fundingCard(t, providerkey.EpisodePlan)

	out, err := f.s.ApplyRelayedResolve(context.Background(), id, providerkey.ChoiceUseKey, "dashboard:bob", "")
	if !errors.Is(err, errRelayedStoredKey) || out.Applied || out.AlreadyResolved {
		t.Fatalf("relayed use_key = %+v, %v; want refused", out, err)
	}
	card := onlyOpenRequest(t, f.s)
	if card.ID != id || card.Lifecycle.State != attention.StateOpen {
		t.Fatalf("the card left open: %+v", card.Lifecycle)
	}
	for _, text := range []string{err.Error(), card.Context.Blocker} {
		if !strings.Contains(text, "only on the machine that holds it") ||
			!strings.Contains(text, "nightgauge attention resolve "+id+" --option use_key") {
			t.Errorf("refusal %q does not say where and how to answer", text)
		}
	}
	if got := f.storedChoice(t); got != "" {
		t.Fatalf("a refused answer recorded %q", got)
	}

	res, err := f.call(t, "attention.resolve", AttentionResolveParams{ID: id, OptionID: providerkey.ChoiceUseKey})
	if err != nil || !res.(AttentionResolveResult).Ok {
		t.Fatalf("local use_key = %+v, %v", res, err)
	}
	if got := f.storedChoice(t); got != providerkey.ChoiceUseKey {
		t.Fatalf("stored choice = %q after the local answer", got)
	}

	// The card is answered, so a late relayed answer is a duplicate, not a refusal.
	out, err = f.s.ApplyRelayedResolve(context.Background(), id, providerkey.ChoiceUseKey, "dashboard:bob", "")
	if err != nil || !out.AlreadyResolved {
		t.Fatalf("relayed use_key on an answered card = %+v, %v", out, err)
	}
}

func TestApplyRelayedResolve_AppliesTheOtherFundingAnswers(t *testing.T) {
	for choice, kind := range map[string]providerkey.EpisodeKind{
		providerkey.ChoiceWait:            providerkey.EpisodePlan,
		providerkey.ChoiceUseSubscription: providerkey.EpisodeKey,
		providerkey.ChoiceHalt:            providerkey.EpisodeKey,
	} {
		t.Run(choice, func(t *testing.T) {
			f, store, id := fundingCard(t, kind)
			out, err := f.s.ApplyRelayedResolve(context.Background(), id, choice, "dashboard:bob", "")
			if err != nil || !out.Applied {
				t.Fatalf("relayed %s = %+v, %v", choice, out, err)
			}
			if got := f.storedChoice(t); got != choice {
				t.Fatalf("stored choice = %q, want %q", got, choice)
			}
			if card, ok, err := store.Get(id); err != nil || !ok || !card.Lifecycle.State.IsTerminal() {
				t.Fatalf("card = %+v, %v, %v; want resolved", card, ok, err)
			}
		})
	}
}

// An option the card does not declare is Resolve's to reject, not the guard's.
func TestApplyRelayedResolve_UnknownFundingOptionIsInvalid(t *testing.T) {
	f, _, id := fundingCard(t, providerkey.EpisodePlan)
	out, err := f.s.ApplyRelayedResolve(context.Background(), id, "no_such_option", "dashboard:bob", "")
	if err == nil || errors.Is(err, errRelayedStoredKey) || out.Applied {
		t.Fatalf("relayed unknown option = %+v, %v; want the invalid-option error", out, err)
	}
	if card := onlyOpenRequest(t, f.s); card.Lifecycle.State != attention.StateOpen {
		t.Fatalf("the card left open: %+v", card.Lifecycle)
	}
	if got := f.storedChoice(t); got != "" {
		t.Fatalf("an invalid answer recorded %q", got)
	}
}

// The refusal does not depend on noting it: a store that cannot be written
// still refuses the key.
func TestApplyRelayedResolve_RefusesTheStoredKeyWhenTheNoteFails(t *testing.T) {
	f, store, id := fundingCard(t, providerkey.EpisodePlan)
	other := raiseServerCard(t, f.s, "relay-note:1")
	withShortMutationTimeout(t, 200*time.Millisecond)

	held, wedge, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = store.Resolve(context.Background(), other, "go", "octocat", "", "",
			verbExecutorFunc(func(context.Context, *attention.DecisionRequest, attention.Option) error {
				close(held)
				<-wedge
				return nil
			}))
	}()
	<-held
	t.Cleanup(func() {
		close(wedge)
		<-finished
	})

	if out, err := f.s.ApplyRelayedResolve(context.Background(), id, providerkey.ChoiceUseKey, "dashboard:bob", ""); !errors.Is(err, errRelayedStoredKey) || out.Applied {
		t.Fatalf("relayed use_key on a busy store = %+v, %v; want refused", out, err)
	}
	if got := f.storedChoice(t); got != "" {
		t.Fatalf("a refused answer recorded %q", got)
	}
}
