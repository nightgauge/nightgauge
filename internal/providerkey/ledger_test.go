package providerkey

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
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
