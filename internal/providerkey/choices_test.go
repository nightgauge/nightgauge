package providerkey

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
)

func openLedger(t *testing.T, dir string) *Ledger {
	t.Helper()
	l, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func planEpisode() Episode {
	return Episode{Kind: EpisodePlan, Provider: "anthropic", Bucket: fiveHour.Bucket, ResetsAt: fiveHour.ResetsAt}
}

func mustOpen(t *testing.T, s *ChoiceStore, e Episode, now time.Time) ChoiceRecord {
	t.Helper()
	rec, err := s.Open(e, "acme/app", 1, now)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestChoiceSpendsKey(t *testing.T) {
	for choice, want := range map[string]bool{
		ChoiceUseKey:          true,
		ChoiceWait:            false,
		ChoiceUseSubscription: false,
		ChoiceHalt:            false,
		"a_later_choice":      true,
		"":                    true,
	} {
		if got := ChoiceSpendsKey(choice); got != want {
			t.Errorf("ChoiceSpendsKey(%q) = %v, want %v", choice, got, want)
		}
	}
}

func TestChoiceStoreOpenAndAnswer(t *testing.T) {
	dir := t.TempDir()
	s := openLedger(t, dir).Choices()
	plan := mustOpen(t, s, planEpisode(), testNow)
	if again := mustOpen(t, s, planEpisode(), testNow.Add(time.Minute)); again.Key() != plan.Key() {
		t.Fatalf("a second open made a second record: %q then %q", plan.Key(), again.Key())
	}
	key := mustOpen(t, s, Episode{Kind: EpisodeKey, Provider: "anthropic", Fingerprint: "fp1"}, testNow)

	for _, bad := range []struct{ key, choice string }{
		{plan.Key(), ChoiceHalt}, {plan.Key(), "bogus"}, {plan.Key(), ""}, {key.Key(), ChoiceUseKey}, {"key:anthropic:other@1", ChoiceHalt},
	} {
		if err := s.Answer(bad.key, bad.choice, testNow); err == nil {
			t.Errorf("Answer(%q, %q) was accepted", bad.key, bad.choice)
		}
	}
	if err := s.Answer("key:anthropic:other@1", ChoiceHalt, testNow); !errors.Is(err, ErrUnknownEpisode) {
		t.Errorf("unknown episode: %v", err)
	}
	if err := s.Answer(plan.Key(), ChoiceUseKey, testNow); err != nil {
		t.Fatal(err)
	}
	if err := s.Answer(plan.Key(), ChoiceUseKey, testNow); err != nil {
		t.Errorf("repeating the stored answer: %v", err)
	}
	if err := s.Answer(plan.Key(), ChoiceWait, testNow); err == nil {
		t.Error("an answered decision was changed")
	}

	// A new process reads the same answers.
	recs, err := openLedger(t, dir).Choices().Records()
	if err != nil || len(recs) != 2 || recs[0].Choice != ChoiceUseKey || recs[1].Choice != "" {
		t.Fatalf("after a restart: %+v, %v", recs, err)
	}
	if info, err := os.Stat(s.Path()); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("store mode = %v, %v; want 0600", info, err)
	}

	// Past the reset an answer changes nothing, before and after the prune.
	later := fiveHour.ResetsAt.Add(time.Minute)
	if err := s.Answer(plan.Key(), ChoiceWait, later); err != nil {
		t.Errorf("answer past the reset: %v", err)
	}
	pruned := fiveHour.ResetsAt.Add(planEpisodeGrace + time.Minute)
	mustOpen(t, s, Episode{Kind: EpisodeKey, Provider: "anthropic", Fingerprint: "fp2"}, pruned)
	recs, err = s.Records()
	if err != nil || len(recs) != 2 || recs[0].Fingerprint != "fp1" || recs[1].Fingerprint != "fp2" {
		t.Fatalf("after the prune: %+v, %v; want the two key episodes", recs, err)
	}
	if err := s.Answer(key.Key(), ChoiceHalt, pruned); err != nil {
		t.Fatal(err)
	}
	if err := s.Withdraw([]string{key.Key(), recs[1].Key()}, pruned); err != nil {
		t.Fatal(err)
	}
	if recs, err = s.Records(); err != nil || len(recs) != 1 || recs[0].Choice != ChoiceHalt {
		t.Errorf("Withdraw left %+v, %v; want the answered episode only", recs, err)
	}
	if err := s.Answer(plan.Key(), ChoiceWait, pruned); err != nil {
		t.Errorf("answer to a pruned episode: %v", err)
	}
}

func TestChoiceStoreUnreadable(t *testing.T) {
	l := openLedger(t, t.TempDir())
	for _, body := range []string{
		`{"schema_version":1,"episodes":[{"kind":"key","provider":"anthropic","fingerprint":"f","choice":"use_key"}]}`,
		`{"schema_version":1,"episodes":[{"kind":"key","provider":"anthropic"}]}`,
		`{"schema_version":1,"episodes":[{"kind":"plan","provider":"anthropic","bucket":"five_hour","opened_at":"2026-12-10T12:00:00Z"}]}`,
		`{"schema_version":1,"episodes":[{"kind":"plan","provider":"anthropic","bucket":"five_hour","choice":"use_key","resets_at":"2036-12-10T14:00:00Z","opened_at":"2026-12-10T12:00:00Z"}]}`,
		`{"schema_version":1,"episodes":[{"kind":"other","provider":"anthropic"}]}`,
		`{"schema_version":2}`,
		"{not json",
	} {
		if err := os.WriteFile(l.Choices().Path(), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if recs, err := l.Choices().Records(); err == nil {
			t.Errorf("%s was accepted: %+v", body, recs)
		}
	}
	if _, err := l.Choices().Open(planEpisode(), "acme/app", 1, testNow); err == nil {
		t.Error("Open overwrote an unreadable store")
	}
	r, _ := newResolver(t, &fakeKeys{value: testKey})
	calls := 0
	r.PlanLimits = planLimits(&calls, fiveHour)
	for name, ledger := range map[string]*Ledger{"invalid": l, "no ledger": nil} {
		g := r.ResolveWith(ledger, preferScope(10, config.OnPlanExhaustedAsk), "anthropic", "acme/app", 1)
		if g.Granted() || !g.Holds() || g.Decision.Reason != ReasonChoiceUnreadable || g.Err == nil {
			t.Errorf("%s: %+v, want a hold", name, g)
		}
	}
}

// TestResolvePlanAsk walks one plan episode: pending, each answer, and the
// return to the subscription at the reset.
func TestResolvePlanAsk(t *testing.T) {
	for _, choice := range []string{ChoiceUseKey, ChoiceWait} {
		t.Run(choice, func(t *testing.T) {
			l := openLedger(t, t.TempDir())
			keys := &fakeKeys{value: testKey}
			r, _ := newResolver(t, keys)
			now, calls := testNow, 0
			r.Now = func() time.Time { return now }
			r.PlanLimits = planLimits(&calls, fiveHour)
			sc := preferScope(10, config.OnPlanExhaustedAsk)
			resolve := func() Grant { return r.ResolveWith(l, sc, "anthropic", "acme/app", 1) }

			g := resolve()
			if g.Granted() || g.Env != nil || !g.Holds() || g.Halts() || g.Decision.Reason != ReasonDecisionPending {
				t.Fatalf("unanswered: %+v", g)
			}
			if g.Decision.Episode == nil || g.Decision.Episode.ID() != planEpisode().ID() || g.Decision.CapUSD != 10 {
				t.Fatalf("episode = %+v, decision %+v", g.Decision.Episode, g.Decision)
			}
			rec := mustOpen(t, l.Choices(), *g.Decision.Episode, now)
			if g := resolve(); !g.Holds() {
				t.Fatalf("opened but unanswered: %+v", g)
			}
			if err := l.Choices().Answer(rec.Key(), choice, now); err != nil {
				t.Fatal(err)
			}

			// The vendor's reset time moves a little; the episode does not.
			drift := fiveHour
			drift.ResetsAt = drift.ResetsAt.Add(30 * time.Second)
			r.PlanLimits = planLimits(&calls, drift)
			g = resolve()
			if g.Decision.OperatorChoice != choice {
				t.Fatalf("the answer did not apply: %+v", g)
			}
			if choice == ChoiceUseKey && (!g.Granted() || g.Env["ANTHROPIC_API_KEY"] != testKey || !g.Decision.PlanLimit.ResetsAt.Equal(fiveHour.ResetsAt)) {
				t.Fatalf("use_key: %+v", g)
			}
			if choice == ChoiceWait && (g.Granted() || !g.Holds() || g.Decision.Reason != ReasonWaitingForReset) {
				t.Fatalf("wait: %+v", g)
			}

			// At the reset both answers end, without a second decision, even
			// while the reading still trails.
			now = fiveHour.ResetsAt.Add(time.Second)
			if g = resolve(); g.Granted() || g.Holds() || g.Decision.Reason != ReasonPreferSubscription {
				t.Fatalf("after the reset: %+v", g)
			}
			// The next window's limit is a new episode.
			next := PlanLimit{Bucket: fiveHour.Bucket, ResetsAt: fiveHour.ResetsAt.Add(5 * time.Hour)}
			r.PlanLimits = planLimits(&calls, next)
			if g = resolve(); g.Decision.Reason != ReasonDecisionPending || g.Decision.Episode.ID() == rec.ID() {
				t.Fatalf("next episode: %+v", g)
			}
		})
	}
}

// TestResolvePlanAskNoSecondSource: with no stored key there is nothing to
// choose, so the stage runs on the subscription as under wait.
func TestResolvePlanAskNoSecondSource(t *testing.T) {
	r, _ := newResolver(t, &fakeKeys{})
	calls := 0
	r.PlanLimits = planLimits(&calls, fiveHour)
	g := r.ResolveWith(openLedger(t, t.TempDir()), preferScope(10, config.OnPlanExhaustedAsk), "anthropic", "acme/app", 1)
	if g.Holds() || g.Decision.Reason != ReasonPreferSubscription {
		t.Fatalf("no stored key: %+v", g)
	}
}

// TestResolveKeyAsk: a spent key asks once per fingerprint, and each answer
// applies until the key can be used again.
func TestResolveKeyAsk(t *testing.T) {
	for _, tc := range []struct {
		choice string
		mark   bool
		reason Reason
		halts  bool
	}{
		{ChoiceUseSubscription, true, ReasonExhausted, false},
		{ChoiceHalt, true, ReasonExhausted, true},
		{ChoiceUseSubscription, false, ReasonCapReached, false},
	} {
		l := openLedger(t, t.TempDir())
		r, _ := newResolver(t, &fakeKeys{value: testKey})
		sc := scope(10, "")
		sc.OnExhausted = config.OnExhaustedAsk
		estimate := 11.0
		if tc.mark {
			estimate = 1
			fp := r.fingerprint(testKey)
			if err := l.MarkExhausted(fp, "provider_billing"); err != nil {
				t.Fatal(err)
			}
		}
		g := r.ResolveWith(l, sc, "anthropic", "acme/app", estimate)
		if !g.Holds() || g.Decision.KeyReason != tc.reason || g.Decision.Episode == nil || g.Decision.Episode.Fingerprint != g.Fingerprint {
			t.Fatalf("%+v unanswered: %+v", tc, g)
		}
		rec := mustOpen(t, l.Choices(), *g.Decision.Episode, testNow)
		if err := l.Choices().Answer(rec.Key(), tc.choice, testNow); err != nil {
			t.Fatal(err)
		}
		g = r.ResolveWith(l, sc, "anthropic", "acme/app", estimate)
		if g.Holds() || g.Halts() != tc.halts || g.Decision.Reason != tc.reason || g.Auth != AuthFallbackSubscription || g.Decision.OperatorChoice != tc.choice {
			t.Fatalf("%+v answered: %+v", tc, g)
		}
		if tc.reason == ReasonCapReached {
			if g = r.ResolveWith(l, sc, "anthropic", "acme/app", 1); !g.Granted() || g.Decision.OperatorChoice != "" {
				t.Fatalf("a stage that fits the cap again: %+v", g)
			}
		}
	}
}

// TestResolveAskKeychainUnreadable: a failed keychain read does not lift a hold
// that is waiting for an answer; with nothing pending the key is just refused.
func TestResolveAskKeychainUnreadable(t *testing.T) {
	locked := errors.New("keychain locked")
	for name, broken := range map[string]*fakeKeys{"unusable": {unusable: locked}, "error": {err: locked}} {
		t.Run(name, func(t *testing.T) {
			sc := scope(10, "")
			sc.OnExhausted = config.OnExhaustedAsk
			l := openLedger(t, t.TempDir())
			r, _ := newResolver(t, broken)
			if g := r.ResolveWith(l, sc, "anthropic", "acme/app", 1); g.Holds() || g.Decision.Reason != ReasonNoStoredKey {
				t.Fatalf("nothing pending: %+v", g)
			}
			rec := mustOpen(t, l.Choices(), Episode{Kind: EpisodeKey, Provider: "anthropic", Fingerprint: "fp"}, testNow)
			if g := r.ResolveWith(l, sc, "anthropic", "acme/app", 1); !g.Holds() || !errors.Is(g.Err, locked) || g.Fingerprint != "fp" {
				t.Fatalf("pending: %+v", g)
			}
			if err := l.Choices().Answer(rec.Key(), ChoiceUseSubscription, testNow); err != nil {
				t.Fatal(err)
			}
			if g := r.ResolveWith(l, sc, "anthropic", "acme/app", 1); g.Holds() {
				t.Fatalf("answered: %+v", g)
			}
			if err := os.WriteFile(l.Choices().Path(), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
			if g := r.ResolveWith(l, sc, "anthropic", "acme/app", 1); !g.Holds() || g.Decision.Reason != ReasonChoiceUnreadable || !errors.Is(g.Err, locked) {
				t.Fatalf("choices unreadable too: %+v", g)
			}
		})
	}

	// A pending plan decision is kept the same way.
	limit := PlanLimit{Bucket: "five_hour", ResetsAt: testNow.Add(time.Hour)}
	sc := scope(10, "")
	sc.Prefer, sc.OnPlanExhausted = config.PreferSubscription, config.OnPlanExhaustedAsk
	l := openLedger(t, t.TempDir())
	r, _ := newResolver(t, &fakeKeys{unusable: locked})
	r.PlanLimits = func(string, time.Time) []PlanLimit { return []PlanLimit{limit} }
	if g := r.ResolveWith(l, sc, "anthropic", "acme/app", 1); g.Holds() {
		t.Fatalf("no plan decision pending: %+v", g)
	}
	mustOpen(t, l.Choices(), Episode{Kind: EpisodePlan, Provider: "anthropic", Bucket: limit.Bucket, ResetsAt: limit.ResetsAt}, testNow)
	if g := r.ResolveWith(l, sc, "anthropic", "acme/app", 1); !g.Holds() || g.Decision.Reason != ReasonDecisionPending ||
		g.Decision.Episode == nil || g.Decision.Episode.Kind != EpisodePlan {
		t.Fatalf("plan decision pending: %+v", g)
	}
}

// TestResolveKeyAskOtherReasonsFallBack: ask covers a spent key only.
func TestResolveKeyAskOtherReasonsFallBack(t *testing.T) {
	r, _ := newResolver(t, &fakeKeys{value: testKey})
	sc := scope(10, "")
	sc.Expires = "2026-12-01"
	sc.OnExhausted = config.OnExhaustedAsk
	g := r.ResolveWith(openLedger(t, t.TempDir()), sc, "anthropic", "acme/app", 1)
	if g.Holds() || g.Halts() || g.Decision.Reason != ReasonExpired || g.Auth != AuthFallbackSubscription {
		t.Fatalf("expired under ask: %+v", g)
	}
}

func TestChoicesFileNeverHoldsTheKey(t *testing.T) {
	l := openLedger(t, t.TempDir())
	r, _ := newResolver(t, &fakeKeys{value: testKey})
	sc := scope(0, "")
	sc.OnExhausted = config.OnExhaustedAsk
	g := r.ResolveWith(l, sc, "anthropic", "acme/app", 1)
	mustOpen(t, l.Choices(), *g.Decision.Episode, testNow)
	raw, err := os.ReadFile(l.Choices().Path())
	if err != nil || strings.Contains(string(raw), testKey) || !strings.Contains(string(raw), g.Fingerprint) {
		t.Fatalf("choices file = %s, %v", raw, err)
	}
}

// TestResolvePlanAskTwoBuckets: the bucket that resets last is what the
// operator is asked about, so a later, longer limit is a new decision.
func TestResolvePlanAskTwoBuckets(t *testing.T) {
	l := openLedger(t, t.TempDir())
	r, _ := newResolver(t, &fakeKeys{value: testKey})
	calls := 0
	r.PlanLimits = planLimits(&calls, fiveHour)
	sc := preferScope(10, config.OnPlanExhaustedAsk)
	resolve := func() Grant { return r.ResolveWith(l, sc, "anthropic", "acme/app", 1) }
	rec := mustOpen(t, l.Choices(), *resolve().Decision.Episode, testNow)
	if err := l.Choices().Answer(rec.Key(), ChoiceUseKey, testNow); err != nil {
		t.Fatal(err)
	}
	r.PlanLimits = planLimits(&calls, fiveHour, PlanLimit{Bucket: "seven_day", ResetsAt: testNow.Add(48 * time.Hour)})
	if g := resolve(); g.Decision.Reason != ReasonDecisionPending || g.Decision.Episode.Bucket != "seven_day" {
		t.Fatalf("a second bucket: %+v", g)
	}

	// A spent key cannot stand in, so on_exhausted decides, not the card.
	if err := l.MarkExhausted(r.fingerprint(testKey), "provider_billing"); err != nil {
		t.Fatal(err)
	}
	if g := resolve(); g.Holds() || g.Auth != AuthFallbackSubscription || g.Decision.Reason != ReasonExhausted {
		t.Fatalf("plan out and key spent: %+v", g)
	}
}

// TestChoiceStoreConcurrentWriters: the daemon and a CLI answer at once, each
// through its own store value, and no write is lost.
func TestChoiceStoreConcurrentWriters(t *testing.T) {
	dir := t.TempDir()
	const n = 16
	var wg sync.WaitGroup
	for i := range n {
		s := openLedger(t, dir).Choices()
		wg.Go(func() {
			rec, err := s.Open(Episode{Kind: EpisodeKey, Provider: "anthropic", Fingerprint: fmt.Sprint("fp", i)}, "acme/app", 1, testNow)
			if err == nil {
				err = s.Answer(rec.Key(), ChoiceHalt, testNow)
			}
			if err != nil {
				t.Errorf("writer %d: %v", i, err)
			}
		})
	}
	wg.Wait()
	recs, err := openLedger(t, dir).Choices().Records()
	if err != nil || len(recs) != n {
		t.Fatalf("%d of %d records survived: %v", len(recs), n, err)
	}
	for _, r := range recs {
		if r.Choice != ChoiceHalt {
			t.Errorf("%s lost its answer", r.Fingerprint)
		}
	}
}

// TestResolveEnvKeyOutranksAnAskHold: the provider's environment variable wins
// before a stored wait or an unreadable choices file can hold the stage.
func TestResolveEnvKeyOutranksAnAskHold(t *testing.T) {
	for name, setup := range map[string]func(*testing.T, *ChoiceStore){
		"stored wait": func(t *testing.T, s *ChoiceStore) {
			if err := s.Answer(mustOpen(t, s, planEpisode(), testNow).Key(), ChoiceWait, testNow); err != nil {
				t.Fatal(err)
			}
		},
		"unreadable choices": func(t *testing.T, s *ChoiceStore) {
			if err := os.WriteFile(s.Path(), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, l := newResolver(t, &fakeKeys{value: testKey})
			r.PlanLimits = func(string, time.Time) []PlanLimit { return []PlanLimit{fiveHour} }
			setup(t, l.Choices())
			sc := scope(10, "")
			sc.Prefer, sc.OnPlanExhausted = config.PreferSubscription, config.OnPlanExhaustedAsk
			if g := r.Resolve(sc, "anthropic", "acme/app", 1); !g.Holds() {
				t.Fatalf("without the variable the stage is not held: %+v", g)
			}
			r.Getenv = func(string) string { return "sk-from-env" }
			if g := r.Resolve(sc, "anthropic", "acme/app", 1); g.Auth != AuthEnv || g.Holds() {
				t.Fatalf("the environment variable did not win: %+v", g)
			}
		})
	}
}
