// Package usagestore persists the last-seen Claude subscription rate-limit
// readings that the VS Code footer and dashboard usage panel render.
//
// # Why a Go writer exists
//
// The reading itself belongs to the extension's usage model
// (docs/decisions/018-adapter-usage-quota-model.md): TypeScript's
// ClaudeRateLimitStore owns the same file and feeds
// ClaudeRateLimitUsageProvider. That store originally had exactly one writer —
// PipelineBridge, fed by the rate_limit_event envelope on nightgauge's own
// `claude -p` stream — which meant a reading existed only while nightgauge was
// itself running a pipeline stage. An operator who uses Claude Code
// interactively and runs the pipeline occasionally had no file at all, so the
// meter fell through to dollar windows that describe pay-per-token billing
// rather than a subscription allowance (Issue #730).
//
// Claude Code's statusLine contract hands its configured command the same
// account-wide figure at rest, on every render of every session. That command
// is a process, not the extension, so the second writer has to live here.
//
// # One shape, two writers
//
// This package deliberately does not define its own format: it reads and
// writes the envelope ClaudeRateLimitStore.ts already persists, field for
// field, including the version number. A fork would give the two surfaces two
// answers to the same question, which is the failure ADR 018 exists to
// prevent.
//
// Merging is by ObservedAt, per bucket — whichever writer saw the newer
// reading wins. Neither writer is authoritative, because neither can see the
// other's channel.
package usagestore

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/nightgauge/nightgauge/internal/layout"
)

// StoreVersion is the on-disk schema version, and must stay in lockstep with
// STORE_VERSION in
// packages/nightgauge/src/services/usage/ClaudeRateLimitStore.ts. A
// file carrying any other version is discarded rather than migrated: this is a
// cache of a figure that will be re-observed within minutes, not user data.
const StoreVersion = 1

// relPath is the store's location beneath the machine-state root
// (layout.StateHome, ADR-024 § 2: STATE/usage/). It is per machine and per
// account rather than per workspace because the utilization it holds is
// account wide: a statusline render in any repository must reach every
// workspace's footer. The extension resolves the same root in the same order
// (NIGHTGAUGE_STATE_HOME, XDG_STATE_HOME/nightgauge, the platform default).
const relPath = layout.StateUsage + "/claude-rate-limits.json"

// Reading is one bucket's last-seen utilization.
//
// The JSON tags are camelCase because the TypeScript store defined this file
// first; matching it exactly is the point.
type Reading struct {
	// RateLimitType is the vendor's own bucket name — "five_hour",
	// "seven_day", "daily". Never translated here: the consumer maps bucket
	// names onto window scopes, and a name this package does not recognise
	// must still round-trip rather than being dropped by the writer.
	RateLimitType string `json:"rateLimitType"`
	// Utilization is the percentage of the bucket consumed, 0-100, as the
	// vendor reported it.
	Utilization float64 `json:"utilization"`
	// ResetsAt is unix epoch *seconds* when the bucket refills, or 0 when the
	// source carried none.
	ResetsAt int64 `json:"resetsAt"`
	// Status is "allowed" / "allowed_warning" / "limited" / "rejected" verbatim from the
	// stream envelope. The statusLine payload carries no equivalent field, so
	// the statusline writer records "unknown" rather than inferring one from
	// the percentage — a threshold this code picked is not a vendor status.
	Status string `json:"status"`
	// ObservedAt is when the reading was seen. It is the merge key, and the
	// "as of" the UI prints for a cached figure.
	ObservedAt time.Time `json:"observedAt"`
}

type persistedStore struct {
	Version int                `json:"version"`
	Buckets map[string]Reading `json:"buckets"`
}

// Store is the account-scoped rate-limit file.
type Store struct {
	path string
}

// New opens the store beneath an explicit machine-state root. Tests pass a
// temp directory; production uses ForAccount.
func New(stateRoot string) *Store {
	return &Store{path: filepath.Join(stateRoot, filepath.FromSlash(relPath))}
}

// ForAccount opens the store beneath the machine-state root
// (layout.StateHome), which it creates with mode 0700 when absent. The
// readings are this account's, as seen from this machine.
func ForAccount() (*Store, error) {
	root, err := layout.StateHome()
	if err != nil {
		return nil, fmt.Errorf("resolve the machine-state directory: %w", err)
	}
	return New(root), nil
}

// Path is the absolute path of the backing file.
func (s *Store) Path() string { return s.path }

// load reads the current buckets. A missing file is the normal first-run
// state, and an unreadable, malformed or wrong-version file is treated as "no
// readings" — never as an error worth failing a status line over.
func (s *Store) load() map[string]Reading {
	// A symlink (or anything but a regular file) in the store's place is not
	// followed: nothing under the state directory is read through a link.
	if info, err := os.Lstat(s.path); err != nil || !info.Mode().IsRegular() {
		return map[string]Reading{}
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		return map[string]Reading{}
	}
	var parsed persistedStore
	if err := json.Unmarshal(data, &parsed); err != nil {
		return map[string]Reading{}
	}
	if parsed.Version != StoreVersion || parsed.Buckets == nil {
		return map[string]Reading{}
	}
	out := make(map[string]Reading, len(parsed.Buckets))
	for name, reading := range parsed.Buckets {
		if !readingValid(reading) {
			continue
		}
		out[name] = reading
	}
	return out
}

// readingValid rejects anything the consumer could not honestly render. A
// coerced percentage is a fabricated one, so a malformed entry is dropped
// rather than repaired.
func readingValid(r Reading) bool {
	return r.RateLimitType != "" && !r.ObservedAt.IsZero()
}

// Expired reports whether a reading's own window has already refilled, making
// its utilization known-wrong rather than merely stale.
//
// A ResetsAt of 0 means no reset time was carried. That cannot expire on a
// clock — there is no clock — so such a reading stays readable and relies on
// its ObservedAt to state its age.
func Expired(r Reading, now time.Time) bool {
	if r.ResetsAt <= 0 {
		return false
	}
	return !time.Unix(r.ResetsAt, 0).After(now)
}

// Record merges readings into the store and writes it back atomically.
//
// Per bucket the newer ObservedAt wins, so this writer cannot clobber a
// fresher reading the extension's stream writer recorded between this
// process's read and write. Expired buckets are pruned on the way out so the
// file does not accumulate windows that can never be served again.
//
// Returns an error only for a genuine I/O failure; callers on a status-line
// path degrade to a stderr warning rather than failing the render.
func (s *Store) Record(readings []Reading, now time.Time) error {
	if len(readings) == 0 {
		return nil
	}
	buckets := s.load()
	for _, incoming := range readings {
		if !readingValid(incoming) {
			continue
		}
		// Normalise to UTC so the file matches what the TypeScript writer's
		// Date.toISOString() produces. Both parsers accept either form, but a
		// store that flips between offset and Z notation on alternate writes
		// looks like a change to anything diffing it.
		incoming.ObservedAt = incoming.ObservedAt.UTC()
		if existing, ok := buckets[incoming.RateLimitType]; ok &&
			existing.ObservedAt.After(incoming.ObservedAt) {
			continue
		}
		buckets[incoming.RateLimitType] = incoming
	}
	for name, reading := range buckets {
		if Expired(reading, now) {
			delete(buckets, name)
		}
	}
	return s.write(persistedStore{Version: StoreVersion, Buckets: buckets})
}

// write serialises the store to a temp file in the target directory and
// renames it into place, so a concurrent reader — the extension polls this
// file — never observes a partially written document.
func (s *Store) write(store persistedStore) error {
	dir := filepath.Dir(s.path)
	if err := ensurePrivateDir(dir); err != nil {
		return err
	}
	// Match the TypeScript writer byte for byte: two-space indent, trailing
	// newline. A round-trip that reformats the file would make every write
	// look like a change to anything watching it.
	data, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return fmt.Errorf("encode usage store: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".claude-rate-limits-*.json")
	if err != nil {
		return fmt.Errorf("create temp usage file: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("write temp usage file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("close temp usage file: %w", err)
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("replace usage file: %w", err)
	}
	return nil
}

// Readings returns every unexpired reading, for diagnostics (`nightgauge
// doctor`) and tests. The extension reads the file directly through its own
// store.
func (s *Store) Readings(now time.Time) []Reading {
	buckets := s.load()
	out := make([]Reading, 0, len(buckets))
	for _, reading := range buckets {
		if Expired(reading, now) {
			continue
		}
		out = append(out, reading)
	}
	return out
}

// The vendor statuses of a bucket at its limit. StatusRejected is the CLI
// refusing the request outright (#3465); that event may carry no utilization,
// which is stored as 0. The extension's isHardRateLimit accepts the same two.
const (
	StatusLimited  = "limited"
	StatusRejected = "rejected"
)

// fullUtilizationPct is the utilization at which a bucket is spent.
const fullUtilizationPct = 100

// resetSlack is how far a reading's clock may disagree with its bucket's window
// before AtLimit refuses it: clock skew plus a rounded reset time.
const resetSlack = time.Hour

// bucketWindow is the longest a vendor bucket can take to refill. Seven days
// covers "seven_day" and its variants, and is the ceiling for a name this
// package does not recognise.
func bucketWindow(rateLimitType string) time.Duration {
	switch rateLimitType {
	case "five_hour":
		return 5 * time.Hour
	case "daily":
		return 24 * time.Hour
	default:
		return 7 * 24 * time.Hour
	}
}

// accountWideBucket reports whether a refusal on the bucket means the whole plan
// is out. A cap on one model is also reported "rejected", under a bucket such
// as "seven_day_overage_included", while the plan still serves other models
// (#1545), so any other name is not assumed to be account-wide.
func accountWideBucket(rateLimitType string) bool {
	switch rateLimitType {
	case "five_hour", "daily", "seven_day":
		return true
	default:
		return false
	}
}

// AtLimit reports whether r says its bucket is spent at now (#4244): the
// bucket has a reset time still ahead and the vendor reported it "limited"
// or at 100% or more, or "rejected" on an account-wide bucket. A reading with no reset time, or one whose reset has
// passed, is never at its limit, so a plan episode ends at the reset with no
// extra state.
//
// A bucket cannot reset later than one window after it was observed, so a
// reading that claims to, or that was observed in the future, is malformed and
// is not at its limit either: it must not hold stages on a paid key. The bound
// is on ObservedAt rather than now, because a reset set years out would
// otherwise count once now came within a window of it.
func AtLimit(r Reading, now time.Time) bool {
	if r.ResetsAt <= 0 {
		return false
	}
	resetsAt := time.Unix(r.ResetsAt, 0)
	if !resetsAt.After(now) || r.ObservedAt.After(now.Add(resetSlack)) ||
		resetsAt.After(r.ObservedAt.Add(bucketWindow(r.RateLimitType)+resetSlack)) {
		return false
	}
	return r.Status == StatusLimited ||
		(r.Status == StatusRejected && accountWideBucket(r.RateLimitType)) ||
		r.Utilization >= fullUtilizationPct
}

// LimitedBuckets returns the readings at their limit at now (AtLimit),
// soonest reset first, then by bucket name. A missing, unreadable or
// wrong-version store has none.
func (s *Store) LimitedBuckets(now time.Time) []Reading {
	var out []Reading
	for _, r := range s.load() {
		if AtLimit(r, now) {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ResetsAt != out[j].ResetsAt {
			return out[i].ResetsAt < out[j].ResetsAt
		}
		return out[i].RateLimitType < out[j].RateLimitType
	})
	return out
}

// ensurePrivateDir creates the usage directory with mode 0700 when absent and
// refuses a symlink or a non-directory in its place, so a write never lands
// outside the state directory through a planted link (ADR-024 § 17).
func ensurePrivateDir(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("create usage directory: %w", err)
		}
		// The state root itself is missing (a test's bare root): create it.
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create usage directory: %w", err)
		}
	}
	info, err := os.Lstat(dir)
	switch {
	case err != nil:
		return fmt.Errorf("stat usage directory: %w", err)
	case info.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("refusing usage directory %s: it is a symlink", dir)
	case !info.IsDir():
		return fmt.Errorf("refusing usage directory %s: not a directory", dir)
	}
	return nil
}
