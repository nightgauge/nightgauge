// Package providerkey decides whether a run may use a keychain-stored
// model-provider API key and keeps the per-key spend ledger that bounds it
// (#3852, ADR-024 § 5 as amended by #3850).
//
// A stored key is used only by a run whose repository the machine-tier scope
// (`provider.<name>.api_key`) names, while the key is unexpired, not marked
// exhausted, and its recorded spend plus the stage's estimate is under the
// scope's cap. The ledger is keyed by keychain.Fingerprint and never holds the
// key itself.
package providerkey

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/nightgauge/nightgauge/internal/layout"
)

// ledgerFile is the ledger's name inside its directory.
const ledgerFile = "ledger.json"

// maxRecentEntries bounds the per-key run history kept for the operator.
const maxRecentEntries = 50

// ledgerSchemaVersion is the on-disk format version.
const ledgerSchemaVersion = 1

// Entry is one stage's spend against a key.
type Entry struct {
	RunID   string    `json:"run_id,omitempty"`
	Repo    string    `json:"repo,omitempty"`
	Stage   string    `json:"stage,omitempty"`
	CostUSD float64   `json:"cost_usd"`
	At      time.Time `json:"at"`
}

// KeyRecord is the ledger's state for one key fingerprint.
type KeyRecord struct {
	SpentUSD        float64    `json:"spent_usd"`
	Exhausted       bool       `json:"exhausted,omitempty"`
	ExhaustedReason string     `json:"exhausted_reason,omitempty"`
	ExhaustedAt     *time.Time `json:"exhausted_at,omitempty"`
	UpdatedAt       time.Time  `json:"updated_at"`
	Recent          []Entry    `json:"recent,omitempty"`
}

type ledgerDoc struct {
	SchemaVersion int                   `json:"schema_version"`
	Keys          map[string]*KeyRecord `json:"keys"`
}

// writeMu serialises every read-modify-write of every ledger in this process.
// The daemon is the only writer; the rename keeps a reader from seeing a
// partial file.
var writeMu sync.Mutex

// Ledger is the persistent per-key spend ledger.
type Ledger struct {
	dir string
	now func() time.Time
}

// DefaultDir is the machine-state directory of the ledger.
func DefaultDir() (string, error) {
	return layout.StateDir(layout.StateProviderSpend)
}

// Open returns the ledger in dir, creating dir (0700). A symlink in dir's
// place is refused: the ledger is machine state and must not be redirected.
func Open(dir string) (*Ledger, error) {
	if dir == "" {
		return nil, errors.New("providerkey: empty ledger directory")
	}
	if info, err := os.Lstat(dir); err == nil {
		if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
			return nil, fmt.Errorf("providerkey: %s is not a directory", dir)
		}
	} else if errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("providerkey: create ledger directory: %w", err)
		}
	} else {
		return nil, fmt.Errorf("providerkey: stat ledger directory: %w", err)
	}
	return &Ledger{dir: dir, now: time.Now}, nil
}

// Path is the ledger file.
func (l *Ledger) Path() string { return filepath.Join(l.dir, ledgerFile) }

func (l *Ledger) read() (*ledgerDoc, error) {
	doc := &ledgerDoc{SchemaVersion: ledgerSchemaVersion, Keys: map[string]*KeyRecord{}}
	data, err := os.ReadFile(l.Path())
	if errors.Is(err, fs.ErrNotExist) {
		return doc, nil
	}
	if err != nil {
		return nil, fmt.Errorf("providerkey: read ledger: %w", err)
	}
	if err := json.Unmarshal(data, doc); err != nil {
		// A corrupt ledger must not read as "nothing spent": that would
		// re-open a capped key. The caller treats the error as not granted.
		return nil, fmt.Errorf("providerkey: ledger %s is not valid JSON: %w", l.Path(), err)
	}
	if doc.Keys == nil {
		doc.Keys = map[string]*KeyRecord{}
	}
	return doc, nil
}

func (l *Ledger) write(doc *ledgerDoc) error {
	doc.SchemaVersion = ledgerSchemaVersion
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("providerkey: encode ledger: %w", err)
	}
	tmp, err := os.CreateTemp(l.dir, ".ledger-*.json")
	if err != nil {
		return fmt.Errorf("providerkey: write ledger: %w", err)
	}
	name := tmp.Name()
	defer os.Remove(name) // no-op after a successful rename
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("providerkey: write ledger: %w", err)
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return fmt.Errorf("providerkey: write ledger: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("providerkey: write ledger: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("providerkey: write ledger: %w", err)
	}
	if err := os.Rename(name, l.Path()); err != nil {
		return fmt.Errorf("providerkey: write ledger: %w", err)
	}
	return nil
}

// Snapshot returns a copy of the record for fp, and whether one exists.
func (l *Ledger) Snapshot(fp string) (KeyRecord, bool, error) {
	writeMu.Lock()
	defer writeMu.Unlock()
	doc, err := l.read()
	if err != nil {
		return KeyRecord{}, false, err
	}
	rec, ok := doc.Keys[fp]
	if !ok || rec == nil {
		return KeyRecord{}, false, nil
	}
	out := *rec
	out.Recent = append([]Entry(nil), rec.Recent...)
	return out, true, nil
}

// Spent is the recorded spend of fp in USD.
func (l *Ledger) Spent(fp string) (float64, error) {
	rec, _, err := l.Snapshot(fp)
	return rec.SpentUSD, err
}

// IsExhausted reports whether fp is marked exhausted.
func (l *Ledger) IsExhausted(fp string) (bool, error) {
	rec, _, err := l.Snapshot(fp)
	return rec.Exhausted, err
}

func (l *Ledger) update(fp string, fn func(rec *KeyRecord, now time.Time)) error {
	if fp == "" {
		return errors.New("providerkey: empty key fingerprint")
	}
	writeMu.Lock()
	defer writeMu.Unlock()
	doc, err := l.read()
	if err != nil {
		return err
	}
	rec := doc.Keys[fp]
	if rec == nil {
		rec = &KeyRecord{}
		doc.Keys[fp] = rec
	}
	now := l.now().UTC()
	fn(rec, now)
	rec.UpdatedAt = now
	return l.write(doc)
}

// Record adds usd spent by one stage to fp's total. A negative, NaN or
// infinite cost is recorded as zero, so the total stays finite; the entry is kept either way so the run is attributable.
func (l *Ledger) Record(fp, runID, repo, stage string, usd float64) error {
	if usd < 0 || math.IsNaN(usd) || math.IsInf(usd, 0) {
		usd = 0
	}
	return l.update(fp, func(rec *KeyRecord, now time.Time) {
		rec.SpentUSD += usd
		rec.Recent = append(rec.Recent, Entry{RunID: runID, Repo: repo, Stage: stage, CostUSD: usd, At: now})
		if n := len(rec.Recent); n > maxRecentEntries {
			rec.Recent = append([]Entry(nil), rec.Recent[n-maxRecentEntries:]...)
		}
	})
}

// MarkExhausted marks fp exhausted for reason, whatever its recorded spend.
// The first reason is kept; a later mark does not overwrite it.
func (l *Ledger) MarkExhausted(fp, reason string) error {
	return l.update(fp, func(rec *KeyRecord, now time.Time) {
		if rec.Exhausted {
			return
		}
		rec.Exhausted = true
		rec.ExhaustedReason = reason
		t := now
		rec.ExhaustedAt = &t
	})
}
