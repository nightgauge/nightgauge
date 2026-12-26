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
	// Unsettled marks an entry booked at the stage's estimate because its
	// grant ended without a settle (#4240). GrantID is that grant's random id,
	// kept so a late settle can find the entry; it names no key material.
	// Neither is set on a normally settled entry.
	Unsettled bool   `json:"unsettled,omitempty"`
	GrantID   string `json:"grant_id,omitempty"`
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
	return writeJSONAtomic(l.dir, ledgerFile, "ledger", doc)
}

// writeJSONAtomic replaces dir/name with v as indented JSON, 0600, through a
// temp file and a rename, so a reader never sees a partial file. what names
// the file in errors.
func writeJSONAtomic(dir, name, what string, v any) error {
	fail := func(err error) error { return fmt.Errorf("providerkey: write %s: %w", what, err) }
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("providerkey: encode %s: %w", what, err)
	}
	tmp, err := os.CreateTemp(dir, "."+what+"-*.json")
	if err != nil {
		return fail(err)
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fail(err)
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		return fail(err)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, name)); err != nil {
		return fail(err)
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
	return l.book(fp, Entry{RunID: runID, Repo: repo, Stage: stage, CostUSD: usd})
}

// RecordUnsettled books usd, a stage's estimate, for a grant that ended without
// a settle, and marks the entry unsettled (#4240).
func (l *Ledger) RecordUnsettled(fp, grantID, runID, repo, stage string, usd float64) error {
	return l.book(fp, Entry{RunID: runID, Repo: repo, Stage: stage, CostUSD: usd, Unsettled: true, GrantID: grantID})
}

// CorrectUnsettled replaces bookedUSD, the estimate RecordUnsettled booked for
// grantID, with the cost the stage reported late. The total changes by the
// difference and never falls below zero. The entry, when it is still retained,
// takes the cost and loses its mark; no entry is ever added.
func (l *Ledger) CorrectUnsettled(fp, grantID string, costUSD, bookedUSD float64) error {
	costUSD, bookedUSD = finiteCost(costUSD), finiteCost(bookedUSD)
	return l.update(fp, func(rec *KeyRecord, _ time.Time) {
		rec.SpentUSD = max(0, rec.SpentUSD+costUSD-bookedUSD)
		for i := range rec.Recent {
			if e := &rec.Recent[i]; e.Unsettled && e.GrantID == grantID {
				e.CostUSD, e.Unsettled, e.GrantID = costUSD, false, ""
				return
			}
		}
	})
}

// book adds e's cost to fp's total and appends e, stamped now, to the bounded
// history.
func (l *Ledger) book(fp string, e Entry) error {
	e.CostUSD = finiteCost(e.CostUSD)
	return l.update(fp, func(rec *KeyRecord, now time.Time) {
		e.At = now
		rec.SpentUSD += e.CostUSD
		rec.Recent = append(rec.Recent, e)
		if n := len(rec.Recent); n > maxRecentEntries {
			rec.Recent = append([]Entry(nil), rec.Recent[n-maxRecentEntries:]...)
		}
	})
}

// finiteCost is usd, or zero when it is negative, NaN or infinite.
func finiteCost(usd float64) float64 {
	if usd < 0 || math.IsNaN(usd) || math.IsInf(usd, 0) {
		return 0
	}
	return usd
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
