package layout

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRecordWorktreeRemoval_AppendsLine(t *testing.T) {
	base := t.TempDir()
	old := removalNow
	removalNow = func() time.Time { return time.Unix(1700000000, 0) }
	t.Cleanup(func() { removalNow = old })

	for _, n := range []string{"repo-issue-1", "repo-issue-2"} {
		if err := RecordWorktreeRemoval(filepath.Join(base, n)); err != nil {
			t.Fatal(err)
		}
	}
	ledger := filepath.Join(base, RemovalLedgerName)
	got, err := os.ReadFile(ledger)
	if err != nil {
		t.Fatal(err)
	}
	want := "1700000000\trepo-issue-1\n1700000000\trepo-issue-2\n"
	if string(got) != want {
		t.Fatalf("ledger = %q, want %q", got, want)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(ledger)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("ledger mode = %o, want 600", perm)
		}
	}
}

func TestRecordWorktreeRemoval_RejectsInvalidPath(t *testing.T) {
	for _, p := range []string{"/", ".", filepath.Join(t.TempDir(), RemovalLedgerName)} {
		if err := RecordWorktreeRemoval(p); err == nil {
			t.Errorf("RecordWorktreeRemoval(%q) = nil, want error", p)
		}
	}
}

func TestRecordWorktreeRemoval_ConcurrentLinesStayWhole(t *testing.T) {
	base := t.TempDir()
	const n = 50
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := RecordWorktreeRemoval(filepath.Join(base, fmt.Sprintf("repo-issue-%d", i))); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	got, err := os.ReadFile(filepath.Join(base, RemovalLedgerName))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
	if len(lines) != n {
		t.Fatalf("got %d lines, want %d", len(lines), n)
	}
	names := make([]string, 0, n)
	for _, l := range lines {
		f := strings.Split(l, "\t")
		if len(f) != 2 || !strings.HasPrefix(f[1], "repo-issue-") {
			t.Fatalf("malformed line %q", l)
		}
		names = append(names, f[1])
	}
	sort.Strings(names)
	for i := 1; i < len(names); i++ {
		if names[i] == names[i-1] {
			t.Fatalf("duplicate line for %s", names[i])
		}
	}
}

func TestRecordRemoval_NamedLedger(t *testing.T) {
	base := t.TempDir()
	old := removalNow
	removalNow = func() time.Time { return time.Unix(1700000000, 0) }
	t.Cleanup(func() { removalNow = old })

	if err := RecordRemoval(filepath.Join(base, "dr_a.json"), ".pruned-cards"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(base, ".pruned-cards"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "1700000000\tdr_a.json\n" {
		t.Fatalf("ledger = %q", got)
	}
	if _, err := os.Stat(filepath.Join(base, RemovalLedgerName)); !os.IsNotExist(err) {
		t.Fatalf("worktree ledger touched: %v", err)
	}
}

func TestRecordRemoval_RejectsInvalidLedgerName(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x")
	for _, n := range []string{"", ".", "..", "a/b", "a\\b", "a\tb", "a\nb"} {
		err := RecordRemoval(p, n)
		if err == nil || !strings.Contains(err.Error(), "invalid ledger name") {
			t.Errorf("RecordRemoval(_, %q) = %v, want invalid ledger name", n, err)
		}
	}
	if err := RecordRemoval(filepath.Join(t.TempDir(), ".l"), ".l"); err == nil ||
		!strings.Contains(err.Error(), "invalid path") {
		t.Errorf("RecordRemoval of the ledger itself = %v, want invalid path", err)
	}
}

func TestRecordRemoval_RejectsDelimiterInName(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"a\tb.json", "a\nb.json"} {
		err := RecordRemoval(filepath.Join(dir, n), ".l")
		if err == nil || !strings.Contains(err.Error(), "invalid path") {
			t.Errorf("RecordRemoval(%q) = %v, want invalid path", n, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, ".l")); !os.IsNotExist(err) {
		t.Fatalf("ledger created for a rejected path: %v", err)
	}
}
