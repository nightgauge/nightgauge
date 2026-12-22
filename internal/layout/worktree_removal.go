package layout

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/flock"
)

// RemovalLedgerName is the file, in a worktree's parent directory, where the
// pipeline records each worktree it removes (#2701).
//
// One line per removal: "<unix-epoch-seconds>\t<name>\n", where <name> is
// the worktree directory's base name. scripts/state-backstop.sh reads it to
// excuse a removal the pipeline made during a gate run, or began up to 300
// seconds before it (#4327); the extension's
// WorktreeManager.cleanup writes the same format. The file is append-only,
// compacted in place once an append would push it past
// RemovalLedgerMaxBytes (#2979), and never deleted or renamed: removing it
// would itself be a removed machine-state path.
const RemovalLedgerName = ".removed-worktrees"

// Ledger compaction bounds (#2979). The TypeScript writer in
// packages/nightgauge/src/utils/WorktreeManager.ts uses the same values; the
// shared fixture testdata/removal-ledger-compaction.json pins both.
const (
	// RemovalLedgerMaxBytes is the size the ledger never exceeds after an append.
	RemovalLedgerMaxBytes = 65536
	// RemovalLedgerRetention is the age past which compaction drops a line.
	// The size trim to RemovalLedgerCompactTarget can drop younger lines too,
	// oldest first; the backstop reads back only to 300 seconds before the
	// gate start (#4327), so it needs only the newest lines.
	RemovalLedgerRetention = 7 * 24 * time.Hour
	// RemovalLedgerCompactTarget is the size compaction trims to, so it runs
	// once per several hundred removals rather than on every append.
	RemovalLedgerCompactTarget = RemovalLedgerMaxBytes / 2
	// removalLedgerLockTimeout bounds the wait for the ledger's advisory lock.
	removalLedgerLockTimeout = 2 * time.Second
)

// removalNow is the ledger's clock, replaced in tests.
var removalNow = time.Now

// parseLedgerLine returns the epoch of line (without its newline) and true
// when it is "<digits>\t<name>" with a non-empty, tab-free name.
func parseLedgerLine(line string) (int64, bool) {
	epoch, name, ok := strings.Cut(line, "\t")
	if !ok || epoch == "" || name == "" || strings.Contains(name, "\t") {
		return 0, false
	}
	for _, c := range epoch {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(epoch, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// compactRemovalLedger returns content with malformed and partial lines
// dropped, lines older than RemovalLedgerRetention before nowSec dropped,
// and, if still larger than RemovalLedgerCompactTarget, the oldest lines
// (file order) dropped until it fits. The newest lines always survive.
func compactRemovalLedger(content string, nowSec int64) string {
	cutoff := nowSec - int64(RemovalLedgerRetention/time.Second)
	parts := strings.Split(content, "\n")
	// The last element follows the final newline: empty, or a partial line.
	parts = parts[:len(parts)-1]
	kept := make([]string, 0, len(parts))
	size := 0
	for _, p := range parts {
		epoch, ok := parseLedgerLine(p)
		if !ok || epoch < cutoff {
			continue
		}
		kept = append(kept, p)
		size += len(p) + 1
	}
	start := 0
	for start < len(kept) && size > RemovalLedgerCompactTarget {
		size -= len(kept[start]) + 1
		start++
	}
	var b strings.Builder
	b.Grow(size)
	for _, p := range kept[start:] {
		b.WriteString(p)
		b.WriteByte('\n')
	}
	return b.String()
}

// RecordWorktreeRemoval appends the ledger line for the worktree at path.
// Call it after deciding to remove the worktree and before removing it, so a
// crash mid-removal still leaves the evidence.
func RecordWorktreeRemoval(path string) error {
	return RecordRemoval(path, RemovalLedgerName)
}

// RecordRemoval appends "<epoch>\t<base name of path>\n" to the ledger
// ledgerName in path's parent directory. Every removal ledger shares the
// bounds above (RemovalLedgerMaxBytes, RemovalLedgerRetention) and is
// compacted in place, never deleted, as RemovalLedgerName documents. Call it before removing path, so a crash
// mid-removal still leaves the evidence.
//
// The append and any compaction run under an advisory lock on the ledger's
// own descriptor (no extra path). If the lock cannot be taken for any reason
// it proceeds unlocked: a lost line only leaves the backstop conservatively red.
// The TypeScript writer cannot take the lock; a race with it during a
// compaction can lose one line, with the same conservative outcome.
func RecordRemoval(path, ledgerName string) error {
	if ledgerName == "" || ledgerName == "." || ledgerName == ".." ||
		strings.ContainsAny(ledgerName, "/\\\t\n") {
		return fmt.Errorf("record removal: invalid ledger name %q", ledgerName)
	}
	clean := filepath.Clean(path)
	name := filepath.Base(clean)
	if name == "." || name == string(filepath.Separator) || name == ledgerName ||
		strings.ContainsAny(name, "\t\n") {
		return fmt.Errorf("record removal: invalid path %q", path)
	}
	ledger := filepath.Join(filepath.Dir(clean), ledgerName)
	f, err := os.OpenFile(ledger, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("record removal: %w", err)
	}
	defer func() { _ = f.Close() }()
	if flock.Exclusive(f, removalLedgerLockTimeout) == nil {
		defer func() { _ = flock.Unlock(f) }()
	}
	now := removalNow().Unix()
	line := strconv.FormatInt(now, 10) + "\t" + name + "\n"
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("record removal: %w", err)
	}
	if info.Size()+int64(len(line)) <= RemovalLedgerMaxBytes {
		// One write per line: O_APPEND keeps concurrent writers' lines whole.
		if _, err := f.WriteString(line); err != nil {
			return fmt.Errorf("record removal: %w", err)
		}
		return nil
	}
	if err := rewriteRemovalLedger(ledger, now, line); err != nil {
		return fmt.Errorf("record removal: %w", err)
	}
	return nil
}

// rewriteRemovalLedger compacts the ledger and appends line, in place: it
// writes at offset 0 and truncates to the new length. It never deletes,
// renames, or creates a sibling file, so the path exists throughout.
func rewriteRemovalLedger(ledger string, now int64, line string) error {
	rw, err := os.OpenFile(ledger, os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = rw.Close() }()
	content, err := io.ReadAll(rw)
	if err != nil {
		return err
	}
	compacted := compactRemovalLedger(string(content), now) + line
	if _, err := rw.WriteAt([]byte(compacted), 0); err != nil {
		return err
	}
	if err := rw.Truncate(int64(len(compacted))); err != nil {
		return err
	}
	return rw.Close()
}
