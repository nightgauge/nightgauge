package providerkey

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestLedgerSurvivesRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "provider-spend")
	l, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Record("fp1", "run-a", "acme/app", "feature-dev", 1.25); err != nil {
		t.Fatal(err)
	}
	if err := l.Record("fp1", "run-a", "acme/app", "feature-validate", 0.75); err != nil {
		t.Fatal(err)
	}
	if err := l.MarkExhausted("fp2", "provider_billing"); err != nil {
		t.Fatal(err)
	}

	// A daemon restart is a fresh Open over the same directory.
	l2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := l2.Spent("fp1"); got != 2.0 {
		t.Fatalf("Spent after reopen = %v, want 2.0", got)
	}
	rec, ok, _ := l2.Snapshot("fp1")
	if !ok || len(rec.Recent) != 2 || rec.Recent[1].Stage != "feature-validate" {
		t.Fatalf("recent entries not persisted: %#v", rec)
	}
	if ex, _ := l2.IsExhausted("fp2"); !ex {
		t.Fatal("exhausted mark lost across reopen")
	}
	if ex, _ := l2.IsExhausted("fp1"); ex {
		t.Fatal("fp1 marked exhausted")
	}

	info, err := os.Stat(l2.Path())
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("ledger mode = %o, want 600", perm)
	}
	if dinfo, _ := os.Stat(dir); dinfo.Mode().Perm() != 0o700 {
		t.Fatalf("ledger dir mode = %o, want 700", dinfo.Mode().Perm())
	}
}

func TestLedgerMarkExhaustedKeepsFirstReason(t *testing.T) {
	l, _ := Open(t.TempDir())
	_ = l.MarkExhausted("fp", "provider_billing")
	_ = l.MarkExhausted("fp", "other")
	rec, _, _ := l.Snapshot("fp")
	if rec.ExhaustedReason != "provider_billing" || rec.ExhaustedAt == nil {
		t.Fatalf("reason = %q at %v", rec.ExhaustedReason, rec.ExhaustedAt)
	}
}

func TestLedgerConcurrentRecords(t *testing.T) {
	l, _ := Open(t.TempDir())
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := l.Record("fp", "r", "acme/app", "s", 0.5); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got, _ := l.Spent("fp"); got != 10 {
		t.Fatalf("Spent = %v after 20 concurrent records of 0.5, want 10", got)
	}
}

func TestLedgerCorruptFileIsAnError(t *testing.T) {
	dir := t.TempDir()
	l, _ := Open(dir)
	if err := os.WriteFile(l.Path(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Spent("fp"); err == nil {
		t.Fatal("a corrupt ledger read as nothing spent")
	}
}

func TestLedgerRefusesSymlinkDir(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "elsewhere")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "provider-spend")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(link); err == nil {
		t.Fatal("Open accepted a symlinked ledger directory")
	}
}

func TestLedgerRecentIsBounded(t *testing.T) {
	l, _ := Open(t.TempDir())
	for i := 0; i < maxRecentEntries+5; i++ {
		_ = l.Record("fp", "r", "acme/app", "s", 0.01)
	}
	rec, _, _ := l.Snapshot("fp")
	if len(rec.Recent) != maxRecentEntries {
		t.Fatalf("recent = %d entries, want %d", len(rec.Recent), maxRecentEntries)
	}
}

// A normally settled entry keeps the bytes it had before unsettled entries
// existed (#4240).
func TestLedgerRecordBytesUnchanged(t *testing.T) {
	l, _ := Open(t.TempDir())
	l.now = func() time.Time { return time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC) }
	if err := l.Record("fp", "run", "acme/app", "feature-dev", 1.25); err != nil {
		t.Fatal(err)
	}
	const want = `{
  "schema_version": 1,
  "keys": {
    "fp": {
      "spent_usd": 1.25,
      "updated_at": "2026-12-10T12:00:00Z",
      "recent": [
        {
          "run_id": "run",
          "repo": "acme/app",
          "stage": "feature-dev",
          "cost_usd": 1.25,
          "at": "2026-12-10T12:00:00Z"
        }
      ]
    }
  }
}
`
	got, err := os.ReadFile(l.Path())
	if err != nil || string(got) != want {
		t.Fatalf("ledger = %s (err %v), want %s", got, err, want)
	}
}

func TestLedgerCorrectUnsettled(t *testing.T) {
	for _, c := range []struct {
		name            string
		cost, wantSpent float64
	}{
		{"cost above the estimate", 3, 3.5},
		{"cost below the estimate", 0.25, 0.75},
		{"no cost", 0, 0.5},
	} {
		t.Run(c.name, func(t *testing.T) {
			l, _ := Open(t.TempDir())
			_ = l.Record("fp", "other", "acme/app", "s", 0.5)
			if err := l.RecordUnsettled("fp", "g1", "run", "acme/app", "s", 2); err != nil {
				t.Fatal(err)
			}
			rec, _, _ := l.Snapshot("fp")
			if e := rec.Recent[1]; rec.SpentUSD != 2.5 || !e.Unsettled || e.GrantID != "g1" || e.CostUSD != 2 {
				t.Fatalf("after RecordUnsettled: %+v", rec)
			}
			if err := l.CorrectUnsettled("fp", "g1", c.cost, 2); err != nil {
				t.Fatal(err)
			}
			rec, _, _ = l.Snapshot("fp")
			if rec.SpentUSD != c.wantSpent || len(rec.Recent) != 2 {
				t.Fatalf("after the correction: %+v, want $%v in 2 entries", rec, c.wantSpent)
			}
			if e := rec.Recent[1]; e.Unsettled || e.GrantID != "" || e.CostUSD != c.cost {
				t.Fatalf("corrected entry = %+v", e)
			}
			if rec.Recent[0].CostUSD != 0.5 {
				t.Fatalf("the correction changed another entry: %+v", rec.Recent[0])
			}
		})
	}
}

// A correction changes only its own grant's entry.
func TestLedgerCorrectUnsettledMatchesTheGrant(t *testing.T) {
	l, _ := Open(t.TempDir())
	_ = l.RecordUnsettled("fp", "g1", "run-1", "acme/app", "s", 1)
	_ = l.RecordUnsettled("fp", "g2", "run-2", "acme/app", "s", 2)
	if err := l.CorrectUnsettled("fp", "g2", 5, 2); err != nil {
		t.Fatal(err)
	}
	rec, _, _ := l.Snapshot("fp")
	if e := rec.Recent[0]; !e.Unsettled || e.GrantID != "g1" || e.CostUSD != 1 {
		t.Fatalf("g1's entry changed: %+v", e)
	}
	if e := rec.Recent[1]; e.Unsettled || e.CostUSD != 5 || rec.SpentUSD != 6 {
		t.Fatalf("g2's entry = %+v, spent %v; want a settled $5 and $6 in total", e, rec.SpentUSD)
	}
}

func TestLedgerCorrectUnsettledNeverBelowZero(t *testing.T) {
	l, _ := Open(t.TempDir())
	_ = l.RecordUnsettled("fp", "g1", "run", "acme/app", "s", 1)
	if err := l.CorrectUnsettled("fp", "g1", 0, 5); err != nil {
		t.Fatal(err)
	}
	if got, _ := l.Spent("fp"); got != 0 {
		t.Fatalf("Spent = %v, want 0", got)
	}
}

func TestLedgerCorrectUnsettledAfterTrim(t *testing.T) {
	l, _ := Open(t.TempDir())
	_ = l.RecordUnsettled("fp", "g1", "run", "acme/app", "s", 2)
	for i := 0; i < maxRecentEntries; i++ {
		_ = l.Record("fp", "r", "acme/app", "s", 0)
	}
	if err := l.CorrectUnsettled("fp", "g1", 3, 2); err != nil {
		t.Fatal(err)
	}
	rec, _, _ := l.Snapshot("fp")
	if rec.SpentUSD != 3 || len(rec.Recent) != maxRecentEntries {
		t.Fatalf("spent %v in %d entries, want 3 in %d", rec.SpentUSD, len(rec.Recent), maxRecentEntries)
	}
	for _, e := range rec.Recent {
		if e.CostUSD != 0 {
			t.Fatalf("a trimmed entry's correction reached another entry: %+v", e)
		}
	}
}
