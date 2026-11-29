package layout

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type removalLedgerFixture struct {
	MaxBytes           int   `json:"max_bytes"`
	RetentionSeconds   int64 `json:"retention_seconds"`
	CompactTargetBytes int   `json:"compact_target_bytes"`
	Cases              []struct {
		Name        string `json:"name"`
		Now         int64  `json:"now"`
		Input       string `json:"input"`
		InputRepeat *struct {
			Line  string `json:"line"`
			Count int    `json:"count"`
		} `json:"input_repeat"`
		Want string `json:"want"`
	} `json:"cases"`
}

func loadRemovalLedgerFixture(t *testing.T) removalLedgerFixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "removal-ledger-compaction.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fx removalLedgerFixture
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}
	return fx
}

func TestRemovalLedgerConstants_MatchSharedFixture(t *testing.T) {
	fx := loadRemovalLedgerFixture(t)
	if fx.MaxBytes != RemovalLedgerMaxBytes ||
		fx.RetentionSeconds != int64(RemovalLedgerRetention/time.Second) ||
		fx.CompactTargetBytes != RemovalLedgerCompactTarget {
		t.Fatalf("constants %d/%v/%d differ from fixture %+v",
			RemovalLedgerMaxBytes, RemovalLedgerRetention, RemovalLedgerCompactTarget, fx)
	}
}

func TestCompactRemovalLedger_SharedFixture(t *testing.T) {
	fx := loadRemovalLedgerFixture(t)
	if len(fx.Cases) == 0 {
		t.Fatal("fixture has no cases")
	}
	for _, c := range fx.Cases {
		t.Run(c.Name, func(t *testing.T) {
			in := c.Input
			if c.InputRepeat != nil {
				in = strings.Repeat(c.InputRepeat.Line, c.InputRepeat.Count) + in
			}
			if got := compactRemovalLedger(in, c.Now); got != c.Want {
				gl, wl := strings.Split(got, "\n"), strings.Split(c.Want, "\n")
				for i := 0; i < len(gl) && i < len(wl); i++ {
					if gl[i] != wl[i] {
						t.Fatalf("line %d: got %q, want %q", i, gl[i], wl[i])
					}
				}
				t.Fatalf("got %d lines, want %d", len(gl), len(wl))
			}
		})
	}
}

func TestRecordWorktreeRemoval_StaysUnderCapPastManyRemovals(t *testing.T) {
	base := t.TempDir()
	old := removalNow
	t.Cleanup(func() { removalNow = old })
	ledger := filepath.Join(base, RemovalLedgerName)
	compacted := false
	prev := int64(0)
	for i := 0; i < 3000; i++ {
		now := int64(1700000000 + i)
		removalNow = func() time.Time { return time.Unix(now, 0) }
		name := fmt.Sprintf("nightgauge-issue-%06d", i)
		if err := RecordWorktreeRemoval(filepath.Join(base, name)); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(ledger)
		if err != nil {
			t.Fatalf("ledger missing after removal %d: %v", i, err)
		}
		if len(got) > RemovalLedgerMaxBytes {
			t.Fatalf("ledger %d bytes after removal %d, cap %d", len(got), i, RemovalLedgerMaxBytes)
		}
		if int64(len(got)) < prev {
			compacted = true
		}
		prev = int64(len(got))
		want := fmt.Sprintf("%d\t%s\n", now, name)
		if !strings.HasSuffix(string(got), want) {
			t.Fatalf("removal %d: newest line %q is not last", i, want)
		}
	}
	if !compacted {
		t.Fatal("ledger never compacted")
	}
}

func TestRecordWorktreeRemoval_CompactionKeepsRetentionWindow(t *testing.T) {
	base := t.TempDir()
	old := removalNow
	t.Cleanup(func() { removalNow = old })
	now := int64(1700000000)
	retention := int64(RemovalLedgerRetention / time.Second)
	ledger := filepath.Join(base, RemovalLedgerName)
	// Stale filler pushes the file to the cap; the two probes straddle the cutoff.
	filler := strings.Repeat(fmt.Sprintf("%d\trepo-issue-filler\n", now-retention-100), 2800)
	content := fmt.Sprintf("%d\trepo-issue-stale\n%d\trepo-issue-kept\n", now-retention-1, now-retention+1)
	if err := os.WriteFile(ledger, []byte(filler+content), 0o600); err != nil {
		t.Fatal(err)
	}
	removalNow = func() time.Time { return time.Unix(now, 0) }
	before, err := os.Stat(ledger)
	if err != nil {
		t.Fatal(err)
	}
	if err := RecordWorktreeRemoval(filepath.Join(base, "repo-issue-new")); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(ledger)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("compaction replaced the ledger instead of rewriting it in place")
	}
	if entries, err := os.ReadDir(base); err != nil || len(entries) != 1 {
		t.Fatalf("base holds %d entries (%v), want only the ledger", len(entries), err)
	}
	got, err := os.ReadFile(ledger)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%d\trepo-issue-kept\n%d\trepo-issue-new\n", now-retention+1, now)
	if string(got) != want {
		t.Fatalf("ledger = %q, want %q", got, want)
	}
}
