package orchestrator

import (
	"context"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
)

// TestSweepAttentionExpiredExpiresAndThrottlesPrune (#3842): every sweep
// expires overdue requests; PruneTerminal runs at most once per
// attentionPruneInterval.
func TestSweepAttentionExpiredExpiresAndThrottlesPrune(t *testing.T) {
	t.Parallel()
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	store := attention.NewAt(t.TempDir()).WithClock(func() time.Time { return clock })
	sched := &AutonomousScheduler{attention: store}
	// pastRetention is just beyond attention's 30-day terminalCardRetention.
	const pastRetention = 31 * 24 * time.Hour
	sweepAt := clock.Add(pastRetention)
	sched.attentionNow = func() time.Time { return sweepAt }
	ctx := context.Background()

	raise := func(key string, expires time.Time) string {
		t.Helper()
		id, err := attention.NewID()
		if err != nil {
			t.Fatal(err)
		}
		_, got, err := store.Raise(attention.DecisionRequest{
			ID: id, IdempotencyKey: key, Kind: attention.KindChoose,
			Severity: attention.SeverityBlockingRun, Title: "t", Body: "b", Producer: "test",
			Context: attention.Context{Repo: "octocat/acme", Issue: 7},
			Options: []attention.Option{
				{ID: "go", Label: "Go", Verb: attention.VerbNoop},
				{ID: "leave", Label: "Leave", Verb: attention.VerbNoop},
			},
			DefaultAction: "leave",
			ExpiresAt:     expires.UTC().Format(time.RFC3339),
		})
		if err != nil {
			t.Fatalf("Raise: %v", err)
		}
		return got
	}
	resolve := func(id string) {
		t.Helper()
		if _, err := store.Resolve(ctx, id, "go", "octocat", "", "", attention.NoopExecutor{}); err != nil {
			t.Fatalf("Resolve: %v", err)
		}
	}
	state := func(id string) (attention.State, bool) {
		t.Helper()
		r, found, err := store.Get(id)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if !found {
			return "", false
		}
		return r.Lifecycle.State, true
	}

	// Two resolved cards per key at clock: the older is prunable once 30 days pass.
	first := raise("k:r", clock.Add(time.Hour))
	resolve(first)
	clock = clock.Add(time.Minute)
	second := raise("k:r", clock.Add(time.Hour))
	resolve(second)

	clock = sweepAt
	overdue := raise("k:overdue", sweepAt.Add(time.Minute))
	clock = sweepAt.Add(2 * time.Minute)

	sched.sweepAttentionExpired(ctx)
	if st, _ := state(overdue); st != attention.StateExpired {
		t.Errorf("overdue request state = %q, want expired", st)
	}
	if _, found := state(first); found {
		t.Error("old terminal card survived the first sweep")
	}
	if _, found := state(second); !found {
		t.Fatal("newest resolved card was pruned")
	}

	// A newer resolve makes `second` prunable; a sweep inside the hour skips it.
	third := raise("k:r", clock.Add(time.Hour))
	resolve(third)
	sweepAt = sweepAt.Add(attentionPruneInterval / 2)
	sched.sweepAttentionExpired(ctx)
	if _, found := state(second); !found {
		t.Error("prune ran again within attentionPruneInterval")
	}

	sweepAt = sweepAt.Add(attentionPruneInterval)
	sched.sweepAttentionExpired(ctx)
	if _, found := state(second); found {
		t.Error("prune did not run after attentionPruneInterval elapsed")
	}
	if _, found := state(third); !found {
		t.Error("newest resolved card was pruned")
	}
}
