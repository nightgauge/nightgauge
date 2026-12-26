package ipc

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/gittest"
	"github.com/nightgauge/nightgauge/internal/intelligence/routing"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/providerkey"
)

// grantClock is an injected clock the test advances.
type grantClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *grantClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *grantClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// newExpiryFixture is newGrantFixture with a $50 cap, a private temp directory,
// an injected clock and no stage-timeout override.
func newExpiryFixture(t *testing.T) (*grantFixture, *grantClock) {
	t.Helper()
	return newExpiryFixtureWithCap(t, 50)
}

func newExpiryFixtureWithCap(t *testing.T, budget float64) (*grantFixture, *grantClock) {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("NIGHTGAUGE_STAGE_TIMEOUT_FEATURE_DEV", "")
	f := newGrantFixture(t, grantScope(config.OnExhaustedFallback, budget, "2026-12-15"))
	clock := &grantClock{t: grantTestNow}
	f.s.providerGrants.now = clock.now
	f.s.writer = io.Discard
	return f, clock
}

func (f *grantFixture) record(t *testing.T, fp string) providerkey.KeyRecord {
	t.Helper()
	rec, _, err := f.ledger.Snapshot(fp)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

// wantUnsettled asserts fp's ledger holds exactly one entry: the $1 estimate.
func (f *grantFixture) wantUnsettled(t *testing.T, fp string) {
	t.Helper()
	rec := f.record(t, fp)
	if rec.SpentUSD != 1 || len(rec.Recent) != 1 || !rec.Recent[0].Unsettled || rec.Recent[0].CostUSD != 1 {
		t.Fatalf("ledger = %+v, want one unsettled $1 entry", rec)
	}
}

func wantNoEnvFiles(t *testing.T) {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(os.TempDir(), providerEnvFilePattern))
	if err != nil || len(left) != 0 {
		t.Fatalf("key files left behind: %v (err %v)", left, err)
	}
}

func featureDevBound() time.Duration {
	return routing.MaxStageTimeout("feature-dev") + providerGrantExpiryMargin
}

func TestProviderGrantExpiry_OneCheckPastTheDeadline(t *testing.T) {
	// A $2.50 cap holds two $1 estimates: were the reservation kept as well as
	// booked, the second acquire below would be refused.
	f, clock := newExpiryFixtureWithCap(t, 2.5)
	res := f.acquire(t, f.runID, "claude-sdk")

	clock.advance(featureDevBound())
	f.s.expireProviderGrants(false)
	if rec := f.record(t, res.Fingerprint); len(rec.Recent) != 0 {
		t.Fatalf("expired at, not past, the deadline: %+v", rec)
	}
	clock.advance(time.Nanosecond)
	f.s.expireProviderGrants(false)
	f.wantUnsettled(t, res.Fingerprint)
	if n := len(f.s.providerGrants.open); n != 0 {
		t.Fatalf("%d grants still open", n)
	}
	wantNoEnvFiles(t)

	f.s.expireProviderGrants(false)
	f.wantUnsettled(t, res.Fingerprint)

	if next := f.acquire(t, f.runID, "claude-sdk"); next.GrantID == "" {
		t.Fatalf("expiry kept the reservation: %+v", next)
	}
	if third := f.acquire(t, f.runID, "claude-sdk"); third.GrantID != "" {
		t.Fatalf("the booked estimate does not count against the cap: %+v", third)
	}
}

func TestProviderGrantExpiry_DeadlineFixedAtAcquire(t *testing.T) {
	f, clock := newExpiryFixture(t)
	t.Setenv("NIGHTGAUGE_STAGE_TIMEOUT_FEATURE_DEV", "10")
	res := f.acquire(t, f.runID, "claude-sdk")
	t.Setenv("NIGHTGAUGE_STAGE_TIMEOUT_FEATURE_DEV", "6000")
	clock.advance(10*time.Minute + providerGrantExpiryMargin + time.Second)
	f.s.expireProviderGrants(false)
	f.wantUnsettled(t, res.Fingerprint)
}

// The loop sweeps once, then runs one check per tick. ticks is unbuffered, so
// the second send is received only after the first check has finished.
func TestProviderGrantChecks_TickExpires(t *testing.T) {
	f, clock := newExpiryFixture(t)
	res := f.acquire(t, f.runID, "claude-sdk")
	clock.advance(featureDevBound() + time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	ticks, done := make(chan time.Time), make(chan struct{})
	go func() { defer close(done); f.s.runProviderGrantChecks(ctx, ticks) }()
	ticks <- time.Time{}
	ticks <- time.Time{}
	f.wantUnsettled(t, res.Fingerprint)
	cancel()
	<-done
}

func TestProviderGrantExpiry_RacesSettle(t *testing.T) {
	for i := 0; i < 20; i++ {
		f, clock := newExpiryFixture(t)
		res := f.acquire(t, f.runID, "claude-sdk")
		clock.advance(featureDevBound() + time.Second)
		start := make(chan struct{})
		var wg sync.WaitGroup
		var settleErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			settleErr = f.s.providerKeySettle(ProviderKeySettleParams{GrantID: res.GrantID, RunID: f.runID, Applied: true, CostUSD: 0.25})
		}()
		go func() { defer wg.Done(); <-start; f.s.expireProviderGrants(false) }()
		close(start)
		wg.Wait()
		if settleErr != nil {
			t.Fatalf("settle: %v", settleErr)
		}
		// Whichever wins, the reported cost is what stands.
		rec := f.record(t, res.Fingerprint)
		if rec.SpentUSD != 0.25 || len(rec.Recent) != 1 || rec.Recent[0].Unsettled {
			t.Fatalf("ledger = %+v, want one settled $0.25 entry", rec)
		}
		if err := f.settle(t, ProviderKeySettleParams{GrantID: res.GrantID, RunID: f.runID, Applied: true}); err == nil {
			t.Fatal("the grant ended twice")
		}
	}
}

func TestProviderKeySettle_AfterExpiry(t *testing.T) {
	for _, c := range []struct {
		name      string
		params    ProviderKeySettleParams
		wantSpent float64
		exhausted bool
	}{
		{"applied", ProviderKeySettleParams{Applied: true, CostUSD: 3}, 3, false},
		{"not applied", ProviderKeySettleParams{CostUSD: 3, BillingRejected: true}, 0, false},
		{"billing rejected", ProviderKeySettleParams{Applied: true, CostUSD: 0.5, BillingRejected: true}, 0.5, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, clock := newExpiryFixture(t)
			res := f.acquire(t, f.runID, "claude-sdk")
			clock.advance(featureDevBound() + time.Second)
			f.s.expireProviderGrants(false)

			p := c.params
			p.GrantID, p.RunID = res.GrantID, newTestRunID()
			if err := f.settle(t, p); err == nil || !strings.Contains(err.Error(), "another run") {
				t.Fatalf("a late settle from another run: %v", err)
			}
			f.wantUnsettled(t, res.Fingerprint)

			p.RunID = f.runID
			if err := f.settle(t, p); err != nil {
				t.Fatalf("late settle: %v", err)
			}
			rec := f.record(t, res.Fingerprint)
			if rec.SpentUSD != c.wantSpent || rec.Exhausted != c.exhausted || len(rec.Recent) != 1 ||
				rec.Recent[0].Unsettled || rec.Recent[0].CostUSD != c.wantSpent {
				t.Fatalf("ledger = %+v, want one settled $%v entry, exhausted=%v", rec, c.wantSpent, c.exhausted)
			}
			if err := f.settle(t, p); err == nil || !strings.Contains(err.Error(), "already settled") {
				t.Fatalf("a second late settle: %v", err)
			}
		})
	}
}

func TestProviderKeySettle_GrantOfAnEarlierDaemonRefused(t *testing.T) {
	f, _ := newExpiryFixture(t)
	res := f.acquire(t, f.runID, "claude-sdk")
	f.s.expireProviderGrants(true)
	next := NewServer(nil)
	next.SetScheduler(f.sched)
	err := next.providerKeySettle(ProviderKeySettleParams{GrantID: res.GrantID, RunID: f.runID, Applied: true, CostUSD: 9})
	if err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Fatalf("a grant from an earlier daemon: %v", err)
	}
	f.wantUnsettled(t, res.Fingerprint)
}

func TestServerRun_ShutdownExpiresOpenGrants(t *testing.T) {
	for _, how := range []string{"stdin closed", "context cancelled"} {
		t.Run(how, func(t *testing.T) {
			f, _ := newExpiryFixture(t)
			stdin := pipeStdin(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			res := f.acquire(t, f.runID, "claude-sdk")
			if how == "stdin closed" {
				_ = stdin.Close()
			} else {
				cancel()
			}
			if err := f.s.Run(ctx); err != nil {
				t.Fatal(err)
			}
			f.wantUnsettled(t, res.Fingerprint)
			wantNoEnvFiles(t)

			late := f.acquire(t, f.runID, "claude-sdk")
			if late.GrantID != "" || late.ProviderEnvFile != "" || late.Reason != string(providerkey.ReasonNotDelivered) {
				t.Fatalf("a grant was issued after shutdown: %+v", late)
			}
			wantNoEnvFiles(t)
			f.wantUnsettled(t, res.Fingerprint)
		})
	}
}

// signalWriter closes seen once a log line contains want.
type signalWriter struct {
	want string
	seen chan struct{}
	once sync.Once
}

func (w *signalWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.want) {
		w.once.Do(func() { close(w.seen) })
	}
	return len(p), nil
}

func TestServerRun_SweepsLeftoverKeyFilesOnStart(t *testing.T) {
	f, _ := newExpiryFixture(t)
	old := writeAgedKeyFile(t, os.TempDir(), "old", grantTestNow.Add(-365*24*time.Hour))
	w := &signalWriter{want: "removed leftover key file " + old, seen: make(chan struct{})}
	log.SetOutput(w)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	_ = pipeStdin(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	returned := make(chan error, 1)
	go func() { returned <- f.s.Run(ctx) }()
	select {
	case <-w.seen:
	case <-time.After(20 * time.Second):
		t.Error("Run never swept the leftover key file")
	}
	cancel()
	if err := <-returned; err != nil {
		t.Fatal(err)
	}
	wantNoEnvFiles(t)
}

// The key reaches no log line, ledger byte, error or retained record on any of
// the paths a grant can end by.
func TestProviderGrantExpiry_KeyNeverLeaks(t *testing.T) {
	logs := captureLogTo(t)
	f, clock := newExpiryFixture(t)
	var seen strings.Builder
	keep := func(err error) { fmt.Fprintf(&seen, "%v\n", err) }

	leftover := writeAgedKeyFile(t, os.TempDir(), "old", grantTestNow.Add(-365*24*time.Hour))
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	f.s.runProviderGrantChecks(cancelled, nil) // sweeps once and returns
	if _, err := os.Stat(leftover); !os.IsNotExist(err) {
		t.Fatalf("the sweep kept %s: %v", leftover, err)
	}
	sweepProviderEnvFiles(filepath.Join(os.TempDir(), "missing"), clock.now(), 0)

	late := f.acquire(t, f.runID, "claude-sdk")
	kept := f.acquire(t, f.runID, "claude-sdk")
	clock.advance(featureDevBound() + time.Second)
	f.s.expireProviderGrants(false)
	atShutdown := f.acquire(t, f.runID, "claude-sdk")
	f.s.expireProviderGrants(true)
	f.acquire(t, f.runID, "claude-sdk") // refused: the table is closed

	keep(f.settle(t, ProviderKeySettleParams{GrantID: late.GrantID, RunID: newTestRunID()}))
	keep(f.settle(t, ProviderKeySettleParams{GrantID: late.GrantID, RunID: f.runID, Applied: true, CostUSD: 2, BillingRejected: true}))
	keep(f.settle(t, ProviderKeySettleParams{GrantID: late.GrantID, RunID: f.runID}))

	if _, ok := f.s.providerGrants.expired[kept.GrantID]; !ok || len(f.s.providerGrants.expired) != 2 || atShutdown.GrantID == "" {
		t.Fatalf("expired records = %+v, want the two unsettled grants", f.s.providerGrants.expired)
	}
	fmt.Fprintf(&seen, "%+v\n", f.s.providerGrants.expired)
	ledger, err := os.ReadFile(f.ledger.Path())
	if err != nil {
		t.Fatal(err)
	}
	seen.Write(ledger)
	seen.WriteString(logs.String())
	if !strings.Contains(seen.String(), "ended unsettled") || !strings.Contains(seen.String(), `"unsettled": true`) {
		t.Fatalf("the capture missed the paths under test:\n%s", seen.String())
	}
	if strings.Contains(seen.String(), grantTestKey) {
		t.Fatalf("the key leaked:\n%s", seen.String())
	}
}

// Run's own ticker drives the check: the overdue grant ends while Run is up.
func TestServerRun_ExpiresOverdueGrantWhileRunning(t *testing.T) {
	f, clock := newExpiryFixture(t)
	f.s.providerGrants.checkEvery = time.Millisecond
	res := f.acquire(t, f.runID, "claude-sdk")
	clock.advance(featureDevBound() + time.Second)
	w := &signalWriter{want: "no settle arrived before its deadline", seen: make(chan struct{})}
	log.SetOutput(w)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	_ = pipeStdin(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	returned := make(chan error, 1)
	go func() { returned <- f.s.Run(ctx) }()
	select {
	case <-w.seen:
	case <-time.After(20 * time.Second):
		t.Error("Run never expired the overdue grant")
	}
	cancel()
	if err := <-returned; err != nil {
		t.Fatal(err)
	}
	f.wantUnsettled(t, res.Fingerprint)
}

// The run may have retired, so neither expiry nor a late settle may write its
// snapshot again.
func TestProviderKeySettle_LateSettleWritesNoSnapshot(t *testing.T) {
	f, clock := newExpiryFixture(t)
	f.s.setWorkspaceRoot(gittest.InitRepo(t, t.TempDir()))
	dir := f.s.pipelineStateDir("acme/app")
	if dir == "" {
		t.Fatal("no pipeline state directory for the fixture's repository")
	}
	res := f.acquire(t, f.runID, "claude-sdk")
	if entries, err := os.ReadDir(dir); err != nil || len(entries) == 0 {
		t.Fatalf("acquire wrote no snapshot in %s (err %v), so this test would prove nothing", dir, err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	clock.advance(featureDevBound() + time.Second)
	f.s.expireProviderGrants(false)
	if err := f.settle(t, ProviderKeySettleParams{GrantID: res.GrantID, RunID: f.runID, Applied: true, CostUSD: 1}); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("a retired run's snapshot came back: %v", entries)
	}
}

func TestGuardProviderGrantPass_LogsAPanic(t *testing.T) {
	logs := captureLogTo(t)
	guardProviderGrantPass("test pass", func() { panic("boom") })
	if !logs.contains("PANIC in the provider-key test pass: boom") {
		t.Fatalf("log = %s", logs.String())
	}
}

// TestProviderGrantChecks_TickReleasesFundingHold: the minute tick is what
// retracts a card whose decision is no longer needed when no autonomous cycle
// runs (#4245).
func TestProviderGrantChecks_TickReleasesFundingHold(t *testing.T) {
	sc := grantScope(config.OnExhaustedAsk, 0, "2026-12-31")
	f := newGrantFixture(t, sc)
	f.s.writer = io.Discard
	store := attention.New(layouttest.Repo(t))
	f.sched.SetAttention(store)
	f.acquire(t, f.runID, "claude")
	open := func() int {
		cards, err := store.List(attention.ListFilter{})
		if err != nil {
			t.Fatal(err)
		}
		return len(cards)
	}
	if open() != 1 {
		t.Fatal("no card for the held stage")
	}
	raised := 50.0
	sc.BudgetUSD = &raised
	ctx, cancel := context.WithCancel(context.Background())
	ticks, done := make(chan time.Time), make(chan struct{})
	go func() { defer close(done); f.s.runProviderGrantChecks(ctx, ticks) }()
	ticks <- time.Time{}
	ticks <- time.Time{} // taken only once the first pass is over
	cancel()
	<-done
	if n := open(); n != 0 {
		t.Fatalf("%d card(s) open after the cap was raised", n)
	}
}
