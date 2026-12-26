package providerkey

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nightgauge/nightgauge/internal/flock"
)

// The operator's answers under on_plan_exhausted: ask and on_exhausted: ask
// (#4245). They live beside the spend ledger, in machine state, so an answer
// survives a daemon restart and no config file is rewritten. A record names a
// key by fingerprint only.

const (
	// ChoicesFile is the store's name in the ledger directory.
	ChoicesFile          = "choices.json"
	choicesLockFile      = "choices.lock"
	choicesSchemaVersion = 1
	// choicesLockTimeout bounds the wait for another process's write.
	choicesLockTimeout = 5 * time.Second
	// planEpisodeGrace absorbs jitter in the vendor's reset time: a reading
	// for a bucket that resets within it after an ended episode is that
	// episode's tail, not a new one.
	planEpisodeGrace = 10 * time.Minute
)

// EpisodeKind says what ran out.
type EpisodeKind string

const (
	// EpisodePlan is one subscription plan bucket until its reset time.
	EpisodePlan EpisodeKind = "plan"
	// EpisodeKey is one stored key, by fingerprint, that is spent.
	EpisodeKey EpisodeKind = "key"
)

// The operator's choices. They are also the card's option ids.
const (
	ChoiceUseKey          = "use_key"
	ChoiceWait            = "wait"
	ChoiceUseSubscription = "use_subscription"
	ChoiceHalt            = "halt"
)

// ChoiceSpendsKey reports whether choice may spend the stored key. A choice it
// does not know counts as spending it, so a new one stays refused over the
// platform relay until it is listed here (#4388).
func ChoiceSpendsKey(choice string) bool {
	switch choice {
	case ChoiceWait, ChoiceUseSubscription, ChoiceHalt:
		return false
	}
	return true
}

// Episode is one condition an ask scope asks about once.
type Episode struct {
	Kind     EpisodeKind `json:"kind"`
	Provider string      `json:"provider"`
	// Bucket and ResetsAt identify a plan episode.
	Bucket   string    `json:"bucket,omitempty"`
	ResetsAt time.Time `json:"resets_at,omitzero"`
	// Fingerprint identifies a key episode (keychain.Fingerprint, never the key).
	Fingerprint string `json:"fingerprint,omitempty"`
}

// The separators of an episode id and of a record key.
const (
	idSep  = ":"
	keySep = "@"
)

// ID is the episode's stable identity. A plan episode's ends in its reset time,
// which planKeyEnded reads back.
func (e Episode) ID() string {
	if e.Kind == EpisodePlan {
		return strings.Join([]string{string(e.Kind), e.Provider, e.Bucket, strconv.FormatInt(e.ResetsAt.Unix(), 10)}, idSep)
	}
	return strings.Join([]string{string(e.Kind), e.Provider, e.Fingerprint}, idSep)
}

// planKeyEnded reports whether a record key names a plan episode whose reset
// has passed.
func planKeyEnded(key string, now time.Time) bool {
	id, _, _ := strings.Cut(key, keySep)
	if !strings.HasPrefix(id, string(EpisodePlan)+idSep) {
		return false
	}
	reset, err := strconv.ParseInt(id[strings.LastIndex(id, idSep)+1:], 10, 64)
	return err == nil && !time.Unix(reset, 0).After(now)
}

// Accepts reports whether choice answers this kind of episode.
func (e Episode) Accepts(choice string) bool {
	switch e.Kind {
	case EpisodePlan:
		return choice == ChoiceUseKey || choice == ChoiceWait
	case EpisodeKey:
		return choice == ChoiceUseSubscription || choice == ChoiceHalt
	}
	return false
}

// maxPlanEpisode bounds how far past its opening a plan episode may reset: the
// longest bucket window plus the clock slack usagestore.AtLimit allows.
const maxPlanEpisode = 7*24*time.Hour + 2*time.Hour

// valid reports whether the store may hold c. A plan reset beyond any real
// window would let one answer stand for every later limit of the bucket.
func (c ChoiceRecord) valid() bool {
	if c.Provider == "" || c.Choice != "" && !c.Accepts(c.Choice) {
		return false
	}
	switch c.Kind {
	case EpisodePlan:
		return planBucketRE.MatchString(c.Bucket) && !c.ResetsAt.IsZero() &&
			!c.ResetsAt.After(c.OpenedAt.Add(maxPlanEpisode))
	case EpisodeKey:
		return c.Fingerprint != ""
	}
	return false
}

func (e Episode) ended(now time.Time) bool {
	return e.Kind == EpisodePlan && !e.ResetsAt.After(now)
}

// ChoiceRecord is one episode and the operator's answer to it.
type ChoiceRecord struct {
	Episode
	// Choice is the answer, "" while the card is unanswered.
	Choice string `json:"choice,omitempty"`
	// Repo and EstimateUSD are the stage's that opened the episode, or, when a
	// plan pause opened it, the first asking repository and the largest
	// estimate of its waiting stages. The dispatch hold re-resolves with the estimate, so a raised cap or a new
	// key releases it.
	Repo        string     `json:"repo,omitempty"`
	EstimateUSD float64    `json:"estimate_usd,omitempty"`
	OpenedAt    time.Time  `json:"opened_at"`
	AnsweredAt  *time.Time `json:"answered_at,omitempty"`
}

// Key identifies this opening of the episode: a card raised for a record that
// was since lost and opened again does not answer the new one.
func (c ChoiceRecord) Key() string {
	return c.ID() + keySep + strconv.FormatInt(c.OpenedAt.UnixNano(), 10)
}

// Waiting reports whether stages wait on this episode at now: unanswered, or
// answered with the wait, and not past its reset.
func (c ChoiceRecord) Waiting(now time.Time) bool {
	return (c.Choice == "" || c.Choice == ChoiceWait) && !c.ended(now)
}

type choicesDoc struct {
	SchemaVersion int            `json:"schema_version"`
	Episodes      []ChoiceRecord `json:"episodes"`
}

// ErrUnknownEpisode reports an answer to an episode the store does not hold.
var ErrUnknownEpisode = errors.New("providerkey: no such funding decision")

// ChoiceStore is the persistent record of episodes and answers.
type ChoiceStore struct{ dir string }

// Choices is the choice store in l's directory; nil for a nil ledger, whose
// reads and writes all fail.
func (l *Ledger) Choices() *ChoiceStore {
	if l == nil {
		return nil
	}
	return &ChoiceStore{dir: l.dir}
}

// Path is the store file.
func (s *ChoiceStore) Path() string { return filepath.Join(s.dir, ChoicesFile) }

// Records returns every stored episode. A missing file is an empty store; an
// unreadable or invalid one is an error, because the answers are then unknown.
func (s *ChoiceStore) Records() ([]ChoiceRecord, error) {
	if s == nil {
		return nil, errNoLedger
	}
	data, err := os.ReadFile(s.Path())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("providerkey: read choices: %w", err)
	}
	var doc choicesDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("providerkey: choices %s is not valid JSON: %w", s.Path(), err)
	}
	if doc.SchemaVersion != choicesSchemaVersion {
		return nil, fmt.Errorf("providerkey: choices %s has schema version %d, want %d", s.Path(), doc.SchemaVersion, choicesSchemaVersion)
	}
	for _, r := range doc.Episodes {
		if !r.valid() {
			return nil, fmt.Errorf("providerkey: choices %s holds an invalid record", s.Path())
		}
	}
	return doc.Episodes, nil
}

// choicesMu serialises writers in this process; the file lock serialises them
// across processes, because the CLI can answer a card while the daemon runs.
var choicesMu sync.Mutex

// update runs one read-modify-write under both locks. fn returns the records
// to store, and false to leave the file alone. Plan episodes past their reset
// and its grace are pruned on every write.
func (s *ChoiceStore) update(now time.Time, fn func([]ChoiceRecord) ([]ChoiceRecord, bool, error)) error {
	if s == nil {
		return errNoLedger
	}
	choicesMu.Lock()
	defer choicesMu.Unlock()
	lock, err := os.OpenFile(filepath.Join(s.dir, choicesLockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("providerkey: lock choices: %w", err)
	}
	defer lock.Close() // releases the lock
	if err := flock.Exclusive(lock, choicesLockTimeout); err != nil && !errors.Is(err, flock.ErrUnsupported) {
		return fmt.Errorf("providerkey: lock choices: %w", err)
	}
	recs, err := s.Records()
	if err != nil {
		return err
	}
	recs, changed, err := fn(recs)
	if err != nil || !changed {
		return err
	}
	kept := make([]ChoiceRecord, 0, len(recs))
	for _, r := range recs {
		if !r.ended(now.Add(-planEpisodeGrace)) {
			kept = append(kept, r)
		}
	}
	return writeJSONAtomic(s.dir, ChoicesFile, "choices", choicesDoc{SchemaVersion: choicesSchemaVersion, Episodes: kept})
}

// Open records e as awaiting an answer and returns its record. An episode
// that is already stored is returned as it is, answered or not.
func (s *ChoiceStore) Open(e Episode, repo string, estimateUSD float64, now time.Time) (ChoiceRecord, error) {
	recs, err := s.Records()
	if err != nil {
		return ChoiceRecord{}, err
	}
	if rec := findChoice(recs, e); rec != nil {
		return *rec, nil // the common case takes no lock
	}
	var out ChoiceRecord
	err = s.update(now, func(recs []ChoiceRecord) ([]ChoiceRecord, bool, error) {
		if rec := findChoice(recs, e); rec != nil {
			out = *rec
			return recs, false, nil
		}
		e.ResetsAt = e.ResetsAt.UTC()
		out = ChoiceRecord{Episode: e, Repo: repo, EstimateUSD: finiteCost(estimateUSD), OpenedAt: now.UTC()}
		if !out.valid() {
			return nil, false, fmt.Errorf("providerkey: not a valid %s decision to record", e.Kind)
		}
		return append(recs, out), true, nil
	})
	return out, err
}

// Answer stores the operator's choice for the record key names. An episode
// past its reset needs no answer, so answering it changes nothing; so does
// repeating the stored answer.
func (s *ChoiceStore) Answer(key, choice string, now time.Time) error {
	return s.update(now, func(recs []ChoiceRecord) ([]ChoiceRecord, bool, error) {
		for i := range recs {
			rec := &recs[i]
			if rec.Key() != key {
				continue
			}
			switch {
			case !rec.Accepts(choice):
				return nil, false, fmt.Errorf("providerkey: %q does not answer a %s decision", choice, rec.Kind)
			case rec.ended(now), rec.Choice == choice:
				return recs, false, nil
			case rec.Choice != "":
				return nil, false, fmt.Errorf("providerkey: this decision was already answered with %q", rec.Choice)
			}
			at := now.UTC()
			rec.Choice, rec.AnsweredAt = choice, &at
			return recs, true, nil
		}
		if planKeyEnded(key, now) {
			return recs, false, nil // pruned after its reset
		}
		return nil, false, ErrUnknownEpisode
	})
}

// Withdraw removes the unanswered records keys name: their decision is no
// longer needed. An answered record stays.
func (s *ChoiceStore) Withdraw(keys []string, now time.Time) error {
	return s.update(now, func(recs []ChoiceRecord) ([]ChoiceRecord, bool, error) {
		kept := slices.DeleteFunc(slices.Clone(recs), func(r ChoiceRecord) bool {
			return r.Choice == "" && slices.Contains(keys, r.Key())
		})
		return kept, len(kept) != len(recs), nil
	})
}

func findChoice(recs []ChoiceRecord, e Episode) *ChoiceRecord {
	for i := range recs {
		if recs[i].ID() == e.ID() {
			return &recs[i]
		}
	}
	return nil
}

// planAnswer picks the plan bucket at its limit that resets last and returns
// it with the operator's answer, "" for none. A bucket with a stored episode
// keeps that episode's reset time, so jitter in the vendor's reading neither
// opens a second episode nor extends the first; a reading that only trails an
// ended episode is dropped.
func planAnswer(recs []ChoiceRecord, provider string, limits []PlanLimit, now time.Time) (*PlanLimit, string) {
	answers := map[string]string{}
	var live []PlanLimit
	for _, l := range limits {
		tail := false
		for _, r := range recs {
			if r.Kind != EpisodePlan || r.Provider != provider || r.Bucket != l.Bucket {
				continue
			}
			if !r.ended(now) {
				l.ResetsAt, tail = r.ResetsAt, false
				answers[l.Bucket] = r.Choice
				break
			}
			tail = tail || !l.ResetsAt.After(r.ResetsAt.Add(planEpisodeGrace))
		}
		if !tail {
			live = append(live, l)
		}
	}
	last := lastToReset(live)
	if last == nil {
		return nil, ""
	}
	return last, answers[last.Bucket]
}
