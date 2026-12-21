package usagestore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func now() time.Time { return time.Date(2026, 8, 19, 15, 0, 0, 0, time.UTC) }

func reading(bucket string, util float64, resetsAt int64, observedAt time.Time) Reading {
	return Reading{
		RateLimitType: bucket,
		Utilization:   util,
		ResetsAt:      resetsAt,
		Status:        "allowed",
		ObservedAt:    observedAt,
	}
}

func TestRecordRoundTrips(t *testing.T) {
	store := New(t.TempDir())
	at := now()

	if err := store.Record([]Reading{reading("five_hour", 44, at.Add(time.Hour).Unix(), at)}, at); err != nil {
		t.Fatalf("Record: %v", err)
	}

	got := store.Readings(at)
	if len(got) != 1 || got[0].Utilization != 44 {
		t.Fatalf("Readings = %+v, want one five_hour reading at 44", got)
	}
}

// Neither writer can see the other's channel, so the merge key is ObservedAt:
// a statusline render must not clobber a fresher reading the extension's
// stream writer recorded a moment earlier, and vice versa.
func TestRecordKeepsTheNewerReadingPerBucket(t *testing.T) {
	store := New(t.TempDir())
	at := now()
	reset := at.Add(time.Hour).Unix()

	if err := store.Record([]Reading{reading("five_hour", 80, reset, at)}, at); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// An older reading arriving late loses.
	if err := store.Record([]Reading{reading("five_hour", 10, reset, at.Add(-10*time.Minute))}, at); err != nil {
		t.Fatalf("stale write: %v", err)
	}
	if got := store.Readings(at); len(got) != 1 || got[0].Utilization != 80 {
		t.Fatalf("Readings = %+v, want the newer 80%% reading retained", got)
	}

	// A newer one wins.
	if err := store.Record([]Reading{reading("five_hour", 91, reset, at.Add(time.Minute))}, at); err != nil {
		t.Fatalf("fresh write: %v", err)
	}
	if got := store.Readings(at); len(got) != 1 || got[0].Utilization != 91 {
		t.Fatalf("Readings = %+v, want the newer 91%% reading", got)
	}
}

func TestRecordPreservesOtherBuckets(t *testing.T) {
	store := New(t.TempDir())
	at := now()
	reset := at.Add(48 * time.Hour).Unix()

	if err := store.Record([]Reading{reading("seven_day", 61, reset, at)}, at); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := store.Record([]Reading{reading("five_hour", 12, reset, at)}, at); err != nil {
		t.Fatalf("second bucket: %v", err)
	}
	if got := store.Readings(at); len(got) != 2 {
		t.Fatalf("Readings = %+v, want both buckets", got)
	}
}

// A reading past its own resetsAt is known-wrong, not stale: that window has
// refilled and this process cannot know the post-reset utilization.
func TestExpiredReadingsAreDroppedAndPruned(t *testing.T) {
	root := t.TempDir()
	store := New(root)
	at := now()

	if err := store.Record([]Reading{
		reading("five_hour", 90, at.Add(-time.Minute).Unix(), at.Add(-2*time.Hour)),
		reading("seven_day", 30, at.Add(48*time.Hour).Unix(), at),
	}, at.Add(-2*time.Hour)); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if got := store.Readings(at); len(got) != 1 || got[0].RateLimitType != "seven_day" {
		t.Fatalf("Readings = %+v, want the expired five_hour dropped", got)
	}

	// And the next write prunes it from disk rather than carrying it forever.
	if err := store.Record([]Reading{reading("seven_day", 31, at.Add(48*time.Hour).Unix(), at)}, at); err != nil {
		t.Fatalf("prune write: %v", err)
	}
	data, err := os.ReadFile(store.Path())
	if err != nil {
		t.Fatalf("read store: %v", err)
	}
	if strings.Contains(string(data), "five_hour") {
		t.Errorf("expired bucket still on disk: %s", data)
	}
}

// A resetsAt of 0 means no reset time was carried; there is no clock for such
// a reading to expire against.
func TestReadingWithoutResetNeverExpires(t *testing.T) {
	r := reading("five_hour", 44, 0, now().Add(-30*24*time.Hour))
	if Expired(r, now()) {
		t.Error("a reading with no resetsAt expired on a clock it does not have")
	}
}

func TestLoadDiscardsWrongVersion(t *testing.T) {
	root := t.TempDir()
	store := New(root)
	if err := os.MkdirAll(filepath.Dir(store.Path()), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(store.Path(),
		[]byte(`{"version":999,"buckets":{"five_hour":{"rateLimitType":"five_hour","utilization":44,"resetsAt":0,"status":"allowed","observedAt":"2026-08-19T15:00:00Z"}}}`),
		0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if got := store.Readings(now()); len(got) != 0 {
		t.Fatalf("Readings = %+v, want nothing from a wrong-version file", got)
	}
}

func TestLoadDiscardsMalformedEntries(t *testing.T) {
	root := t.TempDir()
	store := New(root)
	if err := os.MkdirAll(filepath.Dir(store.Path()), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// One entry with no bucket name, one good.
	if err := os.WriteFile(store.Path(),
		[]byte(`{"version":1,"buckets":{"":{"utilization":44,"observedAt":"2026-08-19T15:00:00Z"},`+
			`"seven_day":{"rateLimitType":"seven_day","utilization":61,"resetsAt":0,"status":"allowed","observedAt":"2026-08-19T15:00:00Z"}}}`),
		0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	got := store.Readings(now())
	if len(got) != 1 || got[0].RateLimitType != "seven_day" {
		t.Fatalf("Readings = %+v, want only the well-formed entry", got)
	}
}

func TestLoadToleratesMissingAndCorruptFiles(t *testing.T) {
	store := New(t.TempDir())
	if got := store.Readings(now()); len(got) != 0 {
		t.Fatalf("Readings on a missing file = %+v, want empty", got)
	}
	if err := os.MkdirAll(filepath.Dir(store.Path()), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(store.Path(), []byte("{ not json"), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if got := store.Readings(now()); len(got) != 0 {
		t.Fatalf("Readings on a corrupt file = %+v, want empty", got)
	}
}

// The extension polls this file; a reader must never observe a half-written
// document, and it must be able to parse what Go wrote.
func TestWriteIsAtomicAndLeavesNoTempFiles(t *testing.T) {
	root := t.TempDir()
	store := New(root)
	at := now()

	if err := store.Record([]Reading{reading("five_hour", 44, at.Add(time.Hour).Unix(), at)}, at); err != nil {
		t.Fatalf("Record: %v", err)
	}
	entries, err := os.ReadDir(filepath.Dir(store.Path()))
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, entry := range entries {
		if entry.Name() != "claude-rate-limits.json" {
			t.Errorf("leftover file in the store directory: %s", entry.Name())
		}
	}
}

// The TypeScript store owns this format; a Go write it cannot parse is the one
// failure mode neither side's own tests would catch.
func TestWrittenShapeMatchesTheTypeScriptStore(t *testing.T) {
	root := t.TempDir()
	store := New(root)
	at := now()

	if err := store.Record([]Reading{reading("five_hour", 44.5, 1787160000, at)}, at); err != nil {
		t.Fatalf("Record: %v", err)
	}
	data, err := os.ReadFile(store.Path())
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	var parsed struct {
		Version int `json:"version"`
		Buckets map[string]struct {
			RateLimitType string  `json:"rateLimitType"`
			Utilization   float64 `json:"utilization"`
			ResetsAt      int64   `json:"resetsAt"`
			Status        string  `json:"status"`
			ObservedAt    string  `json:"observedAt"`
		} `json:"buckets"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if parsed.Version != 1 {
		t.Errorf("version = %d, want 1", parsed.Version)
	}
	entry, ok := parsed.Buckets["five_hour"]
	if !ok {
		t.Fatalf("no five_hour bucket in %s", data)
	}
	if entry.RateLimitType != "five_hour" || entry.Utilization != 44.5 ||
		entry.ResetsAt != 1787160000 || entry.Status != "allowed" {
		t.Errorf("entry = %+v, want the camelCase shape the TS store reads", entry)
	}
	// Date.toISOString() notation, so the two writers do not alternate between
	// offset and Z form on every write.
	if !strings.HasSuffix(entry.ObservedAt, "Z") {
		t.Errorf("observedAt = %q, want UTC Z notation", entry.ObservedAt)
	}
	// Two-space indent and a trailing newline, matching the TS writer.
	if !strings.HasSuffix(string(data), "}\n") || !strings.Contains(string(data), "\n  \"version\"") {
		t.Errorf("formatting differs from the TypeScript writer:\n%s", data)
	}
}

func TestRecordWithNoReadingsDoesNotCreateAFile(t *testing.T) {
	store := New(t.TempDir())
	if err := store.Record(nil, now()); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if _, err := os.Stat(store.Path()); !os.IsNotExist(err) {
		t.Errorf("store created for an empty write: %v", err)
	}
}

// TestRateLimitsForAccountWritesUnderTheStateHome: the production store
// resolves through the machine-state root (ADR-024 § 2, #2032), never HOME. A
// fake HOME stays empty; every write lands under NIGHTGAUGE_STATE_HOME.
func TestRateLimitsForAccountWritesUnderTheStateHome(t *testing.T) {
	home, state := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("NIGHTGAUGE_STATE_HOME", state)
	store, err := ForAccount()
	if err != nil {
		t.Fatalf("ForAccount: %v", err)
	}
	want := filepath.Join(state, "usage", "claude-rate-limits.json")
	if store.Path() != want {
		t.Errorf("Path() = %q, want %q", store.Path(), want)
	}
	at := now()
	if err := store.Record([]Reading{reading("five_hour", 12, at.Add(time.Hour).Unix(), at)}, at); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("the reading was not written to %s: %v", want, err)
	}
	info, err := os.Stat(filepath.Dir(want))
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("usage directory mode = %o, want 0700", perm)
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("HOME gained %d entr(ies) (first %q); nothing may be written there", len(entries), entries[0].Name())
	}
}

// TestRateLimitsRefusesASymlinkedUsageDir: a link planted as the usage
// directory is never written through, and a linked store file is not read.
func TestRateLimitsRefusesASymlinkedUsageDir(t *testing.T) {
	root, elsewhere := t.TempDir(), t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(root, "usage")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	store := New(root)
	at := now()
	if err := store.Record([]Reading{reading("five_hour", 12, at.Add(time.Hour).Unix(), at)}, at); err == nil {
		t.Fatal("Record wrote through a symlinked usage directory")
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Errorf("the link target gained %d entr(ies)", len(entries))
	}

	root2, target := t.TempDir(), filepath.Join(t.TempDir(), "real.json")
	if err := os.WriteFile(target, []byte(`{"version":1,"buckets":{"five_hour":{"rateLimitType":"five_hour","utilization":44,"resetsAt":0,"status":"allowed","observedAt":"2026-08-19T15:00:00Z"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root2, "usage"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root2, "usage", "claude-rate-limits.json")); err != nil {
		t.Fatal(err)
	}
	if got := New(root2).Readings(at); len(got) != 0 {
		t.Errorf("Readings followed a symlinked store file: %+v", got)
	}
}

func TestAtLimit(t *testing.T) {
	at := now()
	future, past := at.Add(time.Hour).Unix(), at.Add(-time.Hour).Unix()
	for _, tc := range []struct {
		name string
		r    Reading
		want bool
	}{
		{"limited status", Reading{RateLimitType: "five_hour", ObservedAt: at, Status: "limited", Utilization: 40, ResetsAt: future}, true},
		{"rejected without utilization", Reading{RateLimitType: "five_hour", ObservedAt: at, Status: "rejected", ResetsAt: future}, true},
		{"rejected seven_day", Reading{RateLimitType: "seven_day", ObservedAt: at, Status: "rejected", ResetsAt: future}, true},
		{"rejected model-scoped bucket", Reading{RateLimitType: "seven_day_overage_included", ObservedAt: at, Status: "rejected", ResetsAt: future}, false},
		{"rejected, reset passed", Reading{RateLimitType: "five_hour", ObservedAt: at, Status: "rejected", ResetsAt: past}, false},
		{"utilization at 100", Reading{RateLimitType: "five_hour", ObservedAt: at, Status: "unknown", Utilization: 100, ResetsAt: future}, true},
		{"utilization above 100", Reading{RateLimitType: "five_hour", ObservedAt: at, Status: "allowed", Utilization: 104, ResetsAt: future}, true},
		{"below the limit", Reading{RateLimitType: "five_hour", ObservedAt: at, Status: "allowed_warning", Utilization: 99.9, ResetsAt: future}, false},
		{"reset passed", Reading{RateLimitType: "five_hour", ObservedAt: at, Status: "limited", Utilization: 100, ResetsAt: past}, false},
		{"reset now", Reading{RateLimitType: "five_hour", ObservedAt: at, Status: "limited", Utilization: 100, ResetsAt: at.Unix()}, false},
		{"no reset time", Reading{RateLimitType: "five_hour", ObservedAt: at, Status: "limited", Utilization: 100, ResetsAt: 0}, false},
	} {
		if got := AtLimit(tc.r, at); got != tc.want {
			t.Errorf("%s: AtLimit = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A reset later than one bucket window after the reading was observed is
// malformed, and must not open a plan episode.
func TestAtLimitBoundsTheResetByTheBucketWindow(t *testing.T) {
	at := now()
	const day = 24 * time.Hour
	yearsOut := at.Add(3 * 365 * day)
	for _, tc := range []struct {
		name     string
		bucket   string
		observed time.Time
		resets   time.Time
		now      time.Time
		want     bool
	}{
		{"five_hour at the bound", "five_hour", at, at.Add(6 * time.Hour), at, true},
		{"five_hour past the bound", "five_hour", at, at.Add(6*time.Hour + time.Second), at, false},
		{"daily at the bound", "daily", at, at.Add(day + time.Hour), at, true},
		{"daily past the bound", "daily", at, at.Add(day + time.Hour + time.Second), at, false},
		{"seven_day six days out", "seven_day", at, at.Add(6 * day), at, true},
		{"seven_day past the bound", "seven_day", at, at.Add(7*day + time.Hour + time.Second), at, false},
		{"unknown bucket at the bound", "new_bucket", at, at.Add(7*day + time.Hour), at, true},
		{"unknown bucket past the bound", "new_bucket", at, at.Add(7*day + time.Hour + time.Second), at, false},
		{"years out", "seven_day", at, yearsOut, at, false},
		{"years out, an hour before it", "seven_day", at, yearsOut, yearsOut.Add(-time.Hour), false},
		{"observed at the skew bound", "five_hour", at.Add(time.Hour), at.Add(2 * time.Hour), at, true},
		{"observed past the skew bound", "five_hour", at.Add(time.Hour + time.Second), at.Add(2 * time.Hour), at, false},
		{"never observed", "five_hour", time.Time{}, at.Add(time.Hour), at, false},
	} {
		r := reading(tc.bucket, 100, tc.resets.Unix(), tc.observed)
		if got := AtLimit(r, tc.now); got != tc.want {
			t.Errorf("%s: AtLimit = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestLimitedBucketsIgnoresAFarFutureReset(t *testing.T) {
	at := now()
	store := New(t.TempDir())
	far := reading("five_hour", 100, at.AddDate(3, 0, 0).Unix(), at)
	if err := store.Record([]Reading{far}, at); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if got := store.Readings(at); len(got) != 1 {
		t.Fatalf("Readings = %+v, want the reading stored unchanged", got)
	}
	if got := store.LimitedBuckets(at); len(got) != 0 {
		t.Fatalf("LimitedBuckets = %+v, want none", got)
	}
}

func TestLimitedBuckets(t *testing.T) {
	at := now()
	store := New(t.TempDir())
	if got := store.LimitedBuckets(at); len(got) != 0 {
		t.Fatalf("missing store: LimitedBuckets = %+v, want none", got)
	}
	five := reading("five_hour", 100, at.Add(2*time.Hour).Unix(), at)
	seven := reading("seven_day", 30, at.Add(time.Hour).Unix(), at)
	seven.Status = "limited"
	daily := reading("daily", 50, at.Add(time.Hour).Unix(), at)
	if err := store.Record([]Reading{five, seven, daily}, at); err != nil {
		t.Fatalf("Record: %v", err)
	}
	got := store.LimitedBuckets(at)
	if len(got) != 2 || got[0].RateLimitType != "seven_day" || got[1].RateLimitType != "five_hour" {
		t.Fatalf("LimitedBuckets = %+v, want seven_day then five_hour", got)
	}
	tie := reading("aaa_bucket", 100, at.Add(time.Hour).Unix(), at)
	if err := store.Record([]Reading{tie}, at); err != nil {
		t.Fatalf("Record: %v", err)
	}
	got = store.LimitedBuckets(at)
	if len(got) != 3 || got[0].RateLimitType != "aaa_bucket" || got[1].RateLimitType != "seven_day" {
		t.Fatalf("LimitedBuckets = %+v, want a same-reset tie broken by name", got)
	}
	if got := store.LimitedBuckets(at.Add(3 * time.Hour)); len(got) != 0 {
		t.Fatalf("after every reset: LimitedBuckets = %+v, want none", got)
	}
	for name, body := range map[string]string{
		"garbage":       "{ not json",
		"wrong version": `{"version":2,"buckets":{"five_hour":{"rateLimitType":"five_hour","utilization":100,"resetsAt":9999999999,"status":"limited","observedAt":"2026-08-19T15:00:00Z"}}}`,
	} {
		if err := os.WriteFile(store.Path(), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := store.LimitedBuckets(at); len(got) != 0 {
			t.Errorf("%s: LimitedBuckets = %+v, want none", name, got)
		}
	}
}
