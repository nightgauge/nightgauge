// Package judgment is the daemon's bounded judgment stage (#3477 Part D).
//
// Most of what a supervisor session did is mechanical and now runs without a
// model (self-update, the Dependabot supervisor, self-clearing cards). A few
// events genuinely need judgment: a run that failed for a cause nothing has
// classified, an issue delivered partially three times in a row, a run parked
// at the review's round cap. For each, this package makes ONE model call over
// a bounded context — the event, the run's records and the issue, capped in
// bytes — and never a growing session history.
//
// The model's answer is a decision record, validated before anything acts on
// it. Valid decisions act through commands the daemon already has: release the
// issue with an operator steer, record a defect as discovered work, add a note
// to an existing issue. A decision for the owner, a malformed answer, or an
// action that fails becomes an Action Center card: nothing the model says is
// acted on unless it parses into one of the four shapes.
package judgment

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed prompt.md
var promptText string

// SchemaVersion is the decision record's schema version.
const SchemaVersion = 1

// MaxContextBytes caps the context handed to the model. Each section is
// truncated to its share, so one large record cannot crowd out the event.
const MaxContextBytes = 24 * 1024

// PartialDeliveryStreak is how many consecutive partial deliveries of one
// issue make an event.
const PartialDeliveryStreak = 3

// EventKind names a judgment event.
type EventKind string

const (
	EventUnclassifiedFailure   EventKind = "unclassified_failure"
	EventPartialDeliveryStreak EventKind = "partial_delivery_streak"
	EventReviewCap             EventKind = "review_cap"
)

// Event is one thing that needs judgment.
type Event struct {
	Kind   EventKind `json:"kind"`
	Repo   string    `json:"repo"`
	Issue  int       `json:"issue"`
	Stage  string    `json:"stage,omitempty"`
	Detail string    `json:"detail,omitempty"`
	// Instance distinguishes two events of one kind on one issue (a run id,
	// a partial PR number). The dedup key includes it.
	Instance string `json:"instance,omitempty"`
}

var keySanitizer = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// Key is the event's identity: one decision per key.
func (e Event) Key() string {
	k := fmt.Sprintf("%s-%s-%d", e.Kind, e.Repo, e.Issue)
	if e.Instance != "" {
		k += "-" + e.Instance
	}
	return strings.Trim(keySanitizer.ReplaceAllString(k, "-"), "-")
}

// Record is one named run record (a stage error, a gate verdict, a remainder).
type Record struct {
	Name string `json:"name"`
	Text string `json:"text"`
}

// Issue is the issue as the model sees it.
type Issue struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

// BuildContext renders the event, the run's records and the issue, at most
// MaxContextBytes long. It takes nothing else, so no session history can
// reach the model.
func BuildContext(e Event, records []Record, issue Issue) string {
	event, _ := json.MarshalIndent(e, "", "  ")
	sections := []Record{{Name: "Event", Text: string(event)}}
	sections = append(sections, records...)
	sections = append(sections, Record{Name: "Issue: " + issue.Title, Text: issue.Body})
	share := MaxContextBytes / len(sections)
	var b strings.Builder
	for _, s := range sections {
		head := "## " + truncate(s.Name, 200) + "\n\n"
		room := share - len(head) - 2
		if room < 0 {
			room = 0
		}
		b.WriteString(head)
		b.WriteString(truncate(s.Text, room))
		b.WriteString("\n\n")
	}
	return b.String()
}

// truncate cuts s to at most n bytes on a rune boundary, marking the cut.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	const mark = "\n[truncated]"
	if n <= len(mark) {
		return ""
	}
	cut := n - len(mark)
	for cut > 0 && !utf8Start(s[cut]) {
		cut--
	}
	return s[:cut] + mark
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// Prompt is the full prompt for one event: the embedded instructions, then
// the bounded context, then where to write the answer.
func Prompt(context, outputPath string) string {
	return promptText + "\n# Context\n\n" + context + "\n# Output\n\nWrite the JSON object to " + outputPath + "\n"
}

// Decision kinds.
const (
	DecisionReleaseWithSteer = "release_with_steer"
	DecisionFileDefect       = "file_defect"
	DecisionFoldDefect       = "fold_defect"
	DecisionLeaveForOwner    = "leave_for_owner"
)

// Defect is a file_defect's payload.
type Defect struct {
	Title    string `json:"title"`
	Body     string `json:"body"`
	Type     string `json:"type"`
	Priority string `json:"priority"`
	Size     string `json:"size"`
}

// Answer is the model's output.
type Answer struct {
	Decision      string  `json:"decision"`
	Rationale     string  `json:"rationale"`
	Steer         string  `json:"steer,omitempty"`
	Defect        *Defect `json:"defect,omitempty"`
	FoldInto      int     `json:"fold_into,omitempty"`
	Note          string  `json:"note,omitempty"`
	OwnerQuestion string  `json:"owner_question,omitempty"`
}

var (
	defectTypes      = map[string]bool{"bug": true, "chore": true, "docs": true, "feature": true, "spike": true}
	defectPriorities = map[string]bool{"critical": true, "high": true, "medium": true, "low": true}
	defectSizes      = map[string]bool{"XS": true, "S": true, "M": true, "L": true, "XL": true}
)

// Answer field bounds. Every free-text field the model writes is bounded:
// each one lands in a card, a comment, a steer or an issue body.
const (
	maxRationale = 2000
	maxSteer     = 2000
	maxNote      = 4000
	maxBody      = 8000
	maxQuestion  = 2000
	maxTitle     = 200
)

// Validate checks an answer has exactly what its decision needs.
func (a Answer) Validate() error {
	if strings.TrimSpace(a.Rationale) == "" {
		return errors.New("rationale is required")
	}
	for _, f := range []struct {
		name string
		text string
		max  int
	}{{"rationale", a.Rationale, maxRationale}, {"steer", a.Steer, maxSteer}, {"note", a.Note, maxNote},
		{"owner_question", a.OwnerQuestion, maxQuestion}} {
		if len(f.text) > f.max {
			return fmt.Errorf("%s is over %d bytes", f.name, f.max)
		}
	}
	if a.Defect != nil && len(a.Defect.Body) > maxBody {
		return fmt.Errorf("defect body is over %d bytes", maxBody)
	}
	switch a.Decision {
	case DecisionReleaseWithSteer:
		if strings.TrimSpace(a.Steer) == "" {
			return errors.New("release_with_steer needs a steer")
		}
	case DecisionFileDefect:
		d := a.Defect
		if d == nil || strings.TrimSpace(d.Title) == "" || strings.TrimSpace(d.Body) == "" {
			return errors.New("file_defect needs a defect title and body")
		}
		if len(d.Title) > maxTitle {
			return fmt.Errorf("defect title is over %d characters", maxTitle)
		}
		if !defectTypes[d.Type] || !defectPriorities[d.Priority] || !defectSizes[d.Size] {
			return fmt.Errorf("defect type/priority/size %q/%q/%q is not in the closed vocabulary", d.Type, d.Priority, d.Size)
		}
	case DecisionFoldDefect:
		if a.FoldInto <= 0 || strings.TrimSpace(a.Note) == "" {
			return errors.New("fold_defect needs fold_into and a note")
		}
	case DecisionLeaveForOwner:
		if strings.TrimSpace(a.OwnerQuestion) == "" {
			return errors.New("leave_for_owner needs an owner_question")
		}
	default:
		return fmt.Errorf("decision %q is not one of release_with_steer, file_defect, fold_defect, leave_for_owner", a.Decision)
	}
	return nil
}

// Decision outcomes.
const (
	OutcomeActed   = "acted"
	OutcomeOwner   = "owner"
	OutcomeInvalid = "invalid"
	OutcomeFailed  = "action_failed"
)

// DecisionRecord is written once per event.
type DecisionRecord struct {
	SchemaVersion int     `json:"schema_version"`
	Key           string  `json:"key"`
	Event         Event   `json:"event"`
	ContextBytes  int     `json:"context_bytes"`
	Answer        *Answer `json:"answer,omitempty"`
	// Outcome is acted, owner (a card was raised), invalid (the answer did
	// not validate; a card was raised) or action_failed (a card was raised).
	Outcome   string `json:"outcome"`
	Error     string `json:"error,omitempty"`
	DecidedAt string `json:"decided_at"`
}

// Provider makes the one model call. It is given the bounded context, builds
// the prompt with Prompt (it owns where the answer is written) and returns the
// raw answer. This package makes no model call itself: the provider is
// injected by the binary, so internal/ stays deterministic.
type Provider interface {
	Decide(ctx context.Context, key, boundedContext string) ([]byte, error)
}

// Actions are the existing commands a decision acts through.
type Actions interface {
	ReleaseWithSteer(ctx context.Context, e Event, steer string) error
	FileDefect(ctx context.Context, e Event, d Defect, rationale string) error
	FoldDefect(ctx context.Context, e Event, target int, note string) error
	// RaiseOwnerCard surfaces a decision only the owner can make.
	RaiseOwnerCard(e Event, title, body string)
}

// Store persists decision records. Exists makes a decision once per key
// across restarts.
type Store interface {
	// Exists reports whether e has a record; an error means it could not
	// tell, and the event is not decided again on a guess.
	Exists(e Event) (bool, error)
	Write(e Event, data []byte) error
}

// Stage handles judgment events, one at a time.
type Stage struct {
	Provider Provider
	Actions  Actions
	Store    Store
	Now      func() time.Time

	mu       sync.Mutex
	inFlight map[string]bool
}

func (s *Stage) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// ErrAlreadyDecided is returned for an event whose key has a record.
var ErrAlreadyDecided = errors.New("judgment: event already decided")

// Handle decides one event. records and issue are everything the model sees.
func (s *Stage) Handle(ctx context.Context, e Event, records []Record, issue Issue) (DecisionRecord, error) {
	key := e.Key()
	s.mu.Lock()
	if s.inFlight == nil {
		s.inFlight = map[string]bool{}
	}
	if s.inFlight[key] {
		s.mu.Unlock()
		return DecisionRecord{}, ErrAlreadyDecided
	}
	decided, err := s.Store.Exists(e)
	if err != nil {
		s.mu.Unlock()
		return DecisionRecord{}, fmt.Errorf("judgment: read the record for %s: %w", key, err)
	}
	if decided {
		s.mu.Unlock()
		return DecisionRecord{}, ErrAlreadyDecided
	}
	s.inFlight[key] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.inFlight, key)
		s.mu.Unlock()
	}()

	bounded := BuildContext(e, records, issue)
	rec := DecisionRecord{SchemaVersion: SchemaVersion, Key: key, Event: e, ContextBytes: len(bounded)}
	raw, err := s.Provider.Decide(ctx, key, bounded)
	var ans Answer
	var perr error
	if err == nil {
		perr = decodeAnswer(raw, &ans)
	}
	if err != nil {
		// The model could not be asked (a timeout, a provider outage): that is
		// not a decision, so no record is written and the event can be judged
		// when it next occurs. The owner hears about it now.
		s.Actions.RaiseOwnerCard(e, fmt.Sprintf("Judgment needed: %s on %s#%d", e.Kind, e.Repo, e.Issue),
			fmt.Sprintf("The judgment stage could not reach the model: %v\n\nEvent detail: %s", err, truncate(e.Detail, 2000)))
		return rec, fmt.Errorf("judgment: %s: the model call failed: %w", key, err)
	}
	switch {
	case perr != nil:
		rec.Outcome, rec.Error = OutcomeInvalid, "the answer is not a JSON decision: "+perr.Error()
	default:
		rec.Answer = &ans
		if verr := ans.Validate(); verr != nil {
			rec.Outcome, rec.Error = OutcomeInvalid, verr.Error()
		} else {
			rec.Outcome, rec.Error = s.act(ctx, e, ans)
		}
	}
	if rec.Outcome == OutcomeInvalid || rec.Outcome == OutcomeFailed {
		s.Actions.RaiseOwnerCard(e, fmt.Sprintf("Judgment needed: %s on %s#%d", e.Kind, e.Repo, e.Issue),
			fmt.Sprintf("The judgment stage could not act on this event: %s\n\nEvent detail: %s", rec.Error, truncate(e.Detail, 2000)))
	}
	rec.DecidedAt = s.now().UTC().Format(time.RFC3339)
	data, merr := json.MarshalIndent(rec, "", "  ")
	if merr != nil {
		return rec, merr
	}
	return rec, s.Store.Write(e, data)
}

// act maps a valid answer onto an existing command.
func (s *Stage) act(ctx context.Context, e Event, a Answer) (string, string) {
	var err error
	switch a.Decision {
	case DecisionReleaseWithSteer:
		err = s.Actions.ReleaseWithSteer(ctx, e, a.Steer)
	case DecisionFileDefect:
		err = s.Actions.FileDefect(ctx, e, *a.Defect, a.Rationale)
	case DecisionFoldDefect:
		err = s.Actions.FoldDefect(ctx, e, a.FoldInto, a.Note)
	case DecisionLeaveForOwner:
		s.Actions.RaiseOwnerCard(e, fmt.Sprintf("Owner decision: %s on %s#%d", e.Kind, e.Repo, e.Issue),
			a.OwnerQuestion+"\n\nWhy: "+a.Rationale)
		return OutcomeOwner, ""
	default:
		// Validate admits only the four kinds; this is a guard, not a path.
		return OutcomeInvalid, fmt.Sprintf("decision %q has no action", a.Decision)
	}
	if err != nil {
		return OutcomeFailed, fmt.Sprintf("%s failed: %v", a.Decision, err)
	}
	return OutcomeActed, ""
}

// decodeAnswer decodes the outermost JSON object in raw, refusing a field the
// schema does not have.
func decodeAnswer(raw []byte, ans *Answer) error {
	dec := json.NewDecoder(bytes.NewReader(extractJSON(raw)))
	dec.DisallowUnknownFields()
	return dec.Decode(ans)
}

// extractJSON returns the outermost JSON object in raw, tolerating a fenced
// block or a trailing newline around it.
func extractJSON(raw []byte) []byte {
	s := string(raw)
	start, end := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if start < 0 || end < start {
		return raw
	}
	return []byte(s[start : end+1])
}

// SortedRecords orders records by name, so the same inputs build the same
// context.
func SortedRecords(in map[string]string) []Record {
	out := make([]Record, 0, len(in))
	for k, v := range in {
		out = append(out, Record{Name: k, Text: v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
