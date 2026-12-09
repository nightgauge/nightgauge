package attention

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// captureStderr runs fn with os.Stderr redirected and returns what it wrote.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stderr
	os.Stderr = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	defer func() { os.Stderr = orig }()
	fn()
	_ = w.Close()
	os.Stderr = orig
	return <-done
}

func journalLine(id, at string) string {
	return fmt.Sprintf(`{"schema_version":%d,"action":"raise","id":%q,"state":"open","at":%q}`+"\n",
		SchemaVersion, id, at)
}

func writeJournal(t *testing.T, s *Store, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir, journalFile), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readJournalRaw(t *testing.T, s *Store) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(s.dir, journalFile))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestPruneTerminalCompactsTheJournal (#3842): lines for a pruned request older
// than the retention window are dropped; lines for an open request, a kept
// terminal card, a recent line for a pruned id, and unclassifiable lines stay.
func TestPruneTerminalCompactsTheJournal(t *testing.T) {
	s, _ := pruneStore(t)
	old1, old2 := "2026-03-01T00:00:00Z", "2026-03-02T00:00:00Z"
	gone := seedTerminal(t, s, "k:r", "a", StateResolved, old1)
	kept := seedTerminal(t, s, "k:r", "b", StateResolved, old2)
	_, openID, err := s.Raise(validRequest(mustID(t), "k:open"))
	if err != nil {
		t.Fatalf("Raise: %v", err)
	}
	unknown := "never-a-card"
	body := journalLine(gone, "2026-01-01T00:00:00Z") +
		journalLine(gone, old1) +
		journalLine(gone, "2026-05-30T00:00:00Z") + // recent: kept until it ages out
		journalLine(kept, "2026-01-01T00:00:00Z") +
		journalLine(openID, "2026-01-01T00:00:00Z") +
		journalLine(unknown, "2026-01-01T00:00:00Z") + // no card, old: dropped
		journalLine(unknown, "not-a-time") +
		"{not json\n" +
		`{"action":"raise","at":"2026-01-01T00:00:00Z"}` + "\n"
	writeJournal(t, s, body)

	if n, err := s.PruneTerminal(context.Background()); err != nil || n != 1 {
		t.Fatalf("PruneTerminal = %d, %v; want 1, nil", n, err)
	}
	want := journalLine(gone, "2026-05-30T00:00:00Z") +
		journalLine(kept, "2026-01-01T00:00:00Z") +
		journalLine(openID, "2026-01-01T00:00:00Z") +
		journalLine(unknown, "not-a-time") +
		"{not json\n" +
		`{"action":"raise","at":"2026-01-01T00:00:00Z"}` + "\n"
	if got := readJournalRaw(t, s); got != want {
		t.Errorf("journal after prune:\n%s\nwant:\n%s", got, want)
	}

	// Nothing left to drop: the file is not rewritten.
	before, _ := os.Stat(filepath.Join(s.dir, journalFile))
	if _, err := s.PruneTerminal(context.Background()); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(filepath.Join(s.dir, journalFile))
	if !os.SameFile(before, after) {
		t.Error("journal rewritten with nothing to drop")
	}
}

// TestPruneTerminalJournalCompactionFailureIsFailOpen (#3842): a rewrite that
// cannot even create its temp file is logged, leaves the journal byte-for-byte
// intact with no temp file behind, and never fails the card prune.
func TestPruneTerminalJournalCompactionFailureIsFailOpen(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	s, _ := pruneStore(t)
	seedTerminal(t, s, "k:a", "a", StateAutoResolved, "2026-03-01T00:00:00Z")
	gone := seedTerminal(t, s, "k:a", "a", StateAutoResolved, "2026-03-02T00:00:00Z")
	body := journalLine(gone, "2026-01-01T00:00:00Z")
	writeJournal(t, s, body)
	// Fail the real rewrite at CreateTemp, after the cards are gone.
	orig := replaceJournal
	replaceJournal = func(path string, data []byte) error {
		if err := os.Chmod(filepath.Dir(path), 0o500); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(filepath.Dir(path), 0o700) }()
		return orig(path, data)
	}
	t.Cleanup(func() { replaceJournal = orig })

	var n int
	var err error
	out := captureStderr(t, func() { n, err = s.PruneTerminal(context.Background()) })
	if err != nil || n != 2 {
		t.Fatalf("PruneTerminal = %d, %v; want 2, nil", n, err)
	}
	if !strings.Contains(out, "journal compaction failed (fail-open): attention: rewrite journal:") {
		t.Errorf("stderr = %q, want the compaction failure logged", out)
	}
	if got := readJournalRaw(t, s); got != body {
		t.Errorf("journal = %q, want it left intact", got)
	}
	if tmps, _ := filepath.Glob(filepath.Join(s.dir, ".journal-*.tmp")); len(tmps) != 0 {
		t.Errorf("temp files left behind: %v", tmps)
	}
}

// TestPruneTerminalWithoutAJournal (#3842): no journal is not an error and
// creates none.
func TestPruneTerminalWithoutAJournal(t *testing.T) {
	s, _ := pruneStore(t)
	seedTerminal(t, s, "k:a", "a", StateAutoResolved, "2026-03-01T00:00:00Z")
	seedTerminal(t, s, "k:a", "a", StateAutoResolved, "2026-03-02T00:00:00Z")
	_ = os.Remove(filepath.Join(s.dir, journalFile))
	out := captureStderr(t, func() {
		if _, err := s.PruneTerminal(context.Background()); err != nil {
			t.Errorf("PruneTerminal: %v", err)
		}
	})
	if strings.Contains(out, "compaction failed") {
		t.Errorf("stderr = %q, want no compaction failure", out)
	}
	if _, err := os.Stat(filepath.Join(s.dir, journalFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("journal stat = %v, want not created", err)
	}
}

type failingExecutor struct{}

func (failingExecutor) ExecuteVerb(context.Context, *DecisionRequest, Option) error {
	return errors.New("verb boom")
}

// TestSweepExpiredJournalsVerbFailureUnderTheLock (#3842): emitVerbFailure
// still journals after taking the section lock.
func TestSweepExpiredJournalsVerbFailureUnderTheLock(t *testing.T) {
	now := time.Now().UTC()
	s := NewAt(t.TempDir()).WithClock(func() time.Time { return now })
	_, id, err := s.Raise(validRequest(mustID(t), "k:v"))
	if err != nil {
		t.Fatalf("Raise: %v", err)
	}
	now = now.Add(2 * time.Hour)
	captureStderr(t, func() { _, _ = s.SweepExpired(context.Background(), failingExecutor{}) })
	entries, err := s.ReadJournal()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.ID == id && e.Action == ActionExpireVerbFailed {
			return
		}
	}
	t.Errorf("no %s journal line for %s in %+v", ActionExpireVerbFailed, id, entries)
}

// TestJournalAppendFailureIsFailOpen (#3842): a transition whose journal append
// fails still succeeds, and the failure is logged.
func TestJournalAppendFailureIsFailOpen(t *testing.T) {
	s, _ := pruneStore(t)
	_, id, err := s.Raise(validRequest(mustID(t), "k:open"))
	if err != nil {
		t.Fatalf("Raise: %v", err)
	}
	jp := filepath.Join(s.dir, journalFile)
	if err := os.Remove(jp); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(jp, 0o700); err != nil {
		t.Fatal(err)
	}
	out := captureStderr(t, func() {
		if _, err := s.Acknowledge(context.Background(), id, "octocat"); err != nil {
			t.Errorf("Acknowledge: %v", err)
		}
	})
	if !strings.Contains(out, "journal append failed (fail-open)") {
		t.Errorf("stderr = %q, want the append failure logged", out)
	}
	r, _, err := s.Get(id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if r.Lifecycle.State != StateAcknowledged {
		t.Errorf("state = %s, want acknowledged", r.Lifecycle.State)
	}
}

// TestPruneTerminalKeepsJournalForAnUndecodableCard (#3842): a card file that
// is on disk but cannot be decoded is still present, so its old journal lines
// survive compaction.
func TestPruneTerminalKeepsJournalForAnUndecodableCard(t *testing.T) {
	s, _ := pruneStore(t)
	seedTerminal(t, s, "k:a", "a", StateAutoResolved, "2026-03-01T00:00:00Z")
	gone := seedTerminal(t, s, "k:a", "a", StateAutoResolved, "2026-03-02T00:00:00Z")
	corrupt := "corrupt-card"
	if err := os.WriteFile(filepath.Join(s.dir, corrupt+".json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeJournal(t, s, journalLine(gone, "2026-01-01T00:00:00Z")+journalLine(corrupt, "2026-01-01T00:00:00Z"))
	if _, err := s.PruneTerminal(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, want := readJournalRaw(t, s), journalLine(corrupt, "2026-01-01T00:00:00Z"); got != want {
		t.Errorf("journal = %q, want %q", got, want)
	}
}
