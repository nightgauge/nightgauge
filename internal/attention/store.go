package attention

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nightgauge/nightgauge/internal/flock"
	"github.com/nightgauge/nightgauge/internal/history"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/runstate"
	"github.com/nightgauge/nightgauge/internal/workspacemanifest"
)

// journalFile is the lifecycle audit within the store directory: append-only
// between compactions, which PruneTerminal performs (#3842).
const journalFile = "journal.jsonl"

// tsLayout is RFC3339 with nanosecond precision in UTC, matching the ADR-015
// created_at/expires_at contract.
const tsLayout = time.RFC3339Nano

// idPattern guards a request id against path traversal before it is used as a
// filename: `dr_` followed by uuidv7-ish characters (hex + dashes).
var idPattern = regexp.MustCompile(`^dr_[A-Za-z0-9-]{8,80}$`)

// ErrRequestNotFound reports that no card with this id lives in THIS store's
// directory. It is a routing fact, not a rejection.
//
// The distinction is load-bearing on the platform-relayed path. A card id is
// only ever a filename under one workspace's attention directory (pathFor,
// #3453), while the platform addresses a relayed resolve to an agent identity,
// so a daemon can be handed a resolve for a card that is valid, open, and held
// by a store it does not open (#1421, ADR-019). "I do not hold this card" and
// "this card refused the resolution" are different answers with different
// remedies, and a formatted string cannot carry that difference across a
// package boundary.
//
// The wrapped message text is unchanged, so callers matching on the string
// still match.
var ErrRequestNotFound = errors.New("not found")

// Two locks guard one attention directory, deliberately (#1425, following the
// worktree chokepoint's #1163 reasoning).
//
// dirLocks provides per-directory serialization so concurrent goroutines inside
// one process (parallel producers, the sweep, and a resolve) never interleave a
// read-modify-write on the same attention store — the #316 lesson.
//
// It does not cover a second process, and nightgauge genuinely has several
// writing this directory: the daemon, via `attention.resolve` over IPC and via
// the platform relay's ApplyRelayedResolve; `nightgauge attention raise` /
// `resolve`, which construct their own Store in an operator's shell; and the
// sweep. The serve lease (#1349) guarantees one SCHEDULER per workspace, not
// one writer. So the in-process mutex is layered over an advisory flock on
// `<dir>/nightgauge-attention.lock`, which every nightgauge process takes for
// the same critical section. The kernel releases an flock when its holder
// dies, so a crashed writer cannot wedge the store.
//
// WHAT THE OLDER ARGUMENT MISSED. This package used to claim cross-process
// safety came from "atomic temp+rename plus the terminal-state CAS". Neither
// delivers it. The CAS guards the lifecycle transition — it runs before the
// write and says nothing about bytes. temp+rename is atomic per rename, which
// is sufficient only when each writer stages at its own temp path; every
// writer of a card used to open the same `<id>.json.tmp` and their writes
// interleaved into whatever the loser published.
//
// So both halves are fixed: the section is serialised across processes here,
// and materializedTempPath stages every writer at its own path so the
// deliberately fail-open branches below (an unsupported platform, an
// unwritable dir, a wedged holder outlasting the bounded wait) degrade to lost
// serialisation rather than to torn bytes.
//
// EVERYTHING NESTED INSIDE THE SECTION INHERITS IT. writeMaterializedLocked,
// the streak file's read-modify-write (streak.go), and the journal append in
// emitLocked are all reached only from a caller holding this lock, so one
// chokepoint covers all three.
//
// The lock is a CAPACITY-ONE CHANNEL rather than a sync.Mutex, and that is the
// whole point of #1539: a sync.Mutex has no bounded acquire. When a holder
// wedged, every mutating IPC method — resolve, acknowledge, mute, unmute —
// parked here forever with the daemon logging nothing at all, while the read
// verbs (List takes no lock) stayed instant. A channel can be selected against
// a context, so an operator-facing mutation now fails with a real error
// instead of never returning. See acquireDirCtx.
var dirLocks sync.Map // dir -> chan struct{} (capacity 1)

// ErrStoreBusy reports that the per-directory store lock could not be taken
// before the caller's deadline. It is deliberately distinct from every other
// error: "someone else is mid-write" is a transient, retryable condition an
// operator acts on, while a validation or IO failure is not.
var ErrStoreBusy = errors.New("attention: the store is busy")

// flockTimeout bounds the WAIT for the cross-process lock. A wedged holder
// must not stall every producer in the daemon indefinitely, so the wait
// expires and the caller proceeds under the in-process lock alone, loudly. A
// crashed holder never needs the timeout — the kernel drops its flock.
var flockTimeout = 30 * time.Second

// verbTimeout bounds the HOLD, and the two numbers are one mechanism.
//
// A bounded wait over an unbounded hold is not a lock. Resolve runs the
// option's verb inside the critical section on purpose (ADR-015 §D, and see
// Resolve), so the verb's duration IS the time every other producer — every
// raise, ack, sweep and streak bump, in this process and in every other
// nightgauge process — spends waiting on this directory. Leave that unbounded
// and a single slow verb pushes the queue past flockTimeout, every waiter
// takes the fail-open branch, and the #1425 interleave is back precisely when
// the store is busiest.
//
// This is not theoretical. The daemon's issue.close verb calls the GitHub
// client on the server-lifetime context, and that client deliberately sleeps
// through a fully exhausted primary rate limit for up to maxFullExhaustionWait
// (75 minutes, internal/github/client.go) — while the API-budget sweep is
// raising the very cards that report the exhaustion. Without a ceiling the
// store would be surrendered for over an hour, and the flockTimeout comment's
// promise that expiry means "a wedged holder" would be false.
//
// So the verb gets its own deadline, strictly below flockTimeout (asserted in
// TestVerbTimeoutKeepsTheHoldBelowTheWait), which makes expiry mean what it
// says. A verb that blows the ceiling fails with its context error, and
// Resolve's existing contract takes over unchanged: the request is left
// untouched on disk, the card stays open, and the operator's retry hits the
// same code path fresh once the underlying condition clears. Failing one
// resolution is strictly better than handing the whole store's serialisation
// to a GitHub outage.
//
// The ceiling only binds a verb that honours its context. That is the verb
// contract (VerbExecutor, verbs.go) and the daemon's arms satisfy it, since
// every remote call they make threads ctx through. A verb that blocks
// ignoring ctx is a bug in that verb, not something a deadline can repair.
var verbTimeout = 20 * time.Second

// defaultProducerLockWait bounds how long a background producer (raise, sweep,
// streak, standing) queues for the in-process lock before giving up with
// ErrStoreBusy (#2750).
//
// These callers run on the daemon's scan goroutine, not "on their own", so an
// unbounded wait here parks dispatch itself: the Retry deadlock stopped the
// scheduler while `autonomous status` kept printing running. It must exceed
// verbTimeout, the longest a healthy Resolve holds the lock, or an ordinary
// resolve would cost a producer its raise. TestProducerWaitOutlastsAVerb
// asserts that.
const defaultProducerLockWait = 25 * time.Second

// lockFileName is the advisory lock file inside the store directory. It ends
// in `.lock`, not `.json`, so the card scanners (List, scanLocked,
// SweepExpired) skip it structurally rather than by name.
const lockFileName = "nightgauge-attention.lock"

// dirLockFor returns the capacity-one channel serialising writers for dir.
func dirLockFor(dir string) chan struct{} {
	if c, ok := dirLocks.Load(dir); ok {
		return c.(chan struct{})
	}
	c, _ := dirLocks.LoadOrStore(dir, make(chan struct{}, 1))
	return c.(chan struct{})
}

// LOCK ORDER (#2528): this store lock → AutonomousScheduler.mu. Resolve runs
// verbs that take the scheduler mutex, so scheduler code holding that mutex
// must never reach acquireSection — it dispatches through
// AutonomousScheduler.dispatchAttention instead. So must everything a verb can
// reach, held mutex or not: the lock is not reentrant, and a verb runs on the
// goroutine that holds it (#2750).

// acquireDirCtx takes both locks for dir, giving up when ctx expires.
//
// The wait covers ONLY the in-process queue; flockDir has always bounded its
// own cross-process wait at flockTimeout. Returning ErrStoreBusy on expiry is
// what makes "an IPC attention method cannot block indefinitely" true, and it
// is true independently of what the holder is doing — a wedged verb, a peer
// that stopped draining the event stream, or simply a busy store.
func acquireDirCtx(ctx context.Context, dir string) (func(), error) {
	lock := dirLockFor(dir)
	select {
	case lock <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: could not take the %s lock before the deadline: %w", ErrStoreBusy, dir, ctx.Err())
	}

	unflock := flockDir(dir)
	return func() {
		if unflock != nil {
			unflock()
		}
		<-lock
	}, nil
}

// pendingEmit is one queued listener fan-out, held until the directory lock is
// released.
type pendingEmit struct {
	entry JournalEntry
	req   *DecisionRequest
}

// acquireSection takes the store for a background producer: acquireSectionCtx
// bounded by the producer wait, so a wedged holder costs the caller
// ErrStoreBusy rather than its goroutine. Every OPERATOR-FACING mutation uses
// acquireSectionCtx with its own deadline — a person waiting on a socket should
// not wait on this number.
func (s *Store) acquireSection() (func(), error) {
	ctx, cancel := context.WithTimeout(context.Background(), s.producerWait())
	defer cancel()
	return s.acquireSectionCtx(ctx)
}

// producerWait returns the wait acquireSection applies.
func (s *Store) producerWait() time.Duration {
	s.listenerMu.Lock()
	defer s.listenerMu.Unlock()
	if s.producerLockWait > 0 {
		return s.producerLockWait
	}
	return defaultProducerLockWait
}

// acquireSectionCtx takes the store until ctx expires. The release it returns
// unlocks FIRST and only then runs the listeners queued by emitLocked. See
// flushEmits for why that ordering is the fix for #1539.
func (s *Store) acquireSectionCtx(ctx context.Context) (func(), error) {
	release, err := acquireDirCtx(ctx, s.dir)
	if err != nil {
		return nil, err
	}
	return func() {
		release()
		s.flushEmits()
	}, nil
}

// flushEmits hands every transition queued inside the just-released critical
// section to the fan-out goroutine, never blocking the caller.
//
// LISTENERS MUST NEVER RUN UNDER THE DIRECTORY LOCK (#1539). They are arbitrary
// callbacks wired by whoever embeds the store, and the daemon's own is the
// proof: it pushes `attention.event` onto the extension's stdio stream, a
// blocking write to a pipe whose peer may stop reading. Called from inside the
// section — as it was — that write held the lock that serialises every writer
// in every nightgauge process on this directory, so a single unread pipe wedged
// every resolve, ack, mute and unmute on the machine while `attention list`,
// which takes no lock, kept answering instantly. The journal append stays
// inside the section (it is part of the transition's durability); only the
// fan-out moves out.
//
// Ordering is preserved: entries fan out in the order they were queued, and the
// directory lock still serialises the sections that queue them.
func (s *Store) flushEmits() {
	s.listenerMu.Lock()
	pending := s.pendingEmits
	s.pendingEmits = nil
	ch := s.emitCh
	s.listenerMu.Unlock()

	if ch == nil {
		return // nobody subscribed; there is nothing to deliver
	}
	for _, p := range pending {
		select {
		case ch <- p:
		default:
			// The queue is full, which means a listener has been stuck for
			// emitQueueDepth transitions. Dropping is the only non-blocking
			// answer, and it is the right one: these are push notifications for
			// surfaces that re-read the store anyway, while the journal and the
			// materialized file — the actual record — are already durable. What
			// must never happen is the writer waiting on the reader.
			fmt.Fprintf(os.Stderr,
				"attention: transition event queue full (%d pending) — dropping the %s event for %s; a subscriber is not keeping up\n",
				emitQueueDepth, p.entry.Action, p.entry.ID)
		}
	}
}

// drainEmits runs the listener fan-out on ONE goroutine per store, forever.
//
// One goroutine, so transitions reach every listener in the order they were
// committed; not the caller's goroutine, so a listener that blocks cannot make
// a mutation block. Both halves are #1539: the daemon's own listener writes
// `attention.event` to the extension's stdio pipe, and a peer that stops
// draining that pipe blocks the write for as long as it likes. Run inline, that
// write held the directory lock and wedged every writer in every nightgauge
// process on the machine; run on the caller's goroutine it would still hang the
// IPC method that triggered it, which is the symptom this issue is named for.
//
// The trade-off is stated rather than hidden: a listener is best-effort and
// asynchronous. Nothing durable rides on one — the journal append and the
// materialized write both happen inside the critical section, before anything
// is queued here.
func (s *Store) drainEmits(ch chan pendingEmit) {
	for p := range ch {
		s.listenerMu.Lock()
		listeners := make([]TransitionListener, len(s.listeners))
		copy(listeners, s.listeners)
		s.listenerMu.Unlock()
		for _, l := range listeners {
			l(p.entry, p.req)
		}
	}
}

// flockDir takes the advisory cross-process lock, returning the release func,
// or nil when no cross-process lock could be taken (an uncreatable or
// unwritable store dir, an unsupported platform, or a timeout). Every nil path
// is fail-open by design: the in-process lock is still held, the temp paths are
// still per-writer, and refusing to raise a decision request because a lock
// file could not be opened would turn a hardening measure into an outage —
// on the very path whose job is to tell an operator something is wrong.
func flockDir(dir string) func() {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil
	}
	path := filepath.Join(dir, lockFileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil
	}
	if err := flock.Exclusive(f, flockTimeout); err != nil {
		_ = f.Close()
		if !errors.Is(err, flock.ErrUnsupported) {
			fmt.Fprintf(os.Stderr,
				"[WARN] attention: cross-process store lock on %s unavailable (%v) — proceeding with the in-process lock only; a concurrent nightgauge process could read-modify-write this store inside this operation's window\n",
				path, err)
		}
		return nil
	}
	return func() {
		_ = flock.Unlock(f)
		_ = f.Close()
	}
}

// NewID returns a fresh request id: `dr_<uuidv7>` (time-ordered, ADR-015 §A).
func NewID() (string, error) {
	u, err := runstate.NewRunID()
	if err != nil {
		return "", fmt.Errorf("attention: generate id: %w", err)
	}
	return "dr_" + u, nil
}

// JournalEntry is one append-only lifecycle audit line (ADR-015 §C). Every
// transition — created, updated (idempotent re-raise), acknowledged, resolved,
// expired — is one line, byte-equivalent with every other JSONL store.
type JournalEntry struct {
	SchemaVersion  int    `json:"schema_version"`
	Action         string `json:"action"`
	ID             string `json:"id"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	Producer       string `json:"producer,omitempty"`
	State          State  `json:"state"`
	Actor          string `json:"actor,omitempty"`
	OptionID       string `json:"option_id,omitempty"`
	Applied        string `json:"applied,omitempty"`
	At             string `json:"at"`
	// Fingerprint is the standing condition's material state at this
	// transition (issue #92); empty for event-scoped requests.
	Fingerprint string `json:"fingerprint,omitempty"`
	// Muted records that alerting was suppressed at this transition. Consumed
	// by ShouldNotify.
	Muted bool `json:"muted,omitempty"`
	// Error carries a verb-execution failure's message. Set only on
	// ActionExpireVerbFailed — a default_action verb that failed after the
	// expiry transition it belongs to (Action == ActionExpired, a separate
	// entry) had already been committed (#1450).
	Error string `json:"error,omitempty"`
}

// Journal action constants.
const (
	ActionCreated      = "created"
	ActionUpdated      = "updated"
	ActionAcknowledged = "acknowledged"
	ActionResolved     = "resolved"
	ActionExpired      = "expired"
	// ActionExpireVerbFailed records that a non-noop default_action's verb
	// failed during SweepExpired, after the request was already committed as
	// expired (#1450). Distinct from ActionExpired so a log-scraper can find
	// verb failures without conflating them with a normal successful expiry.
	ActionExpireVerbFailed = "expire_verb_failed"
	// ActionVerbFailed records that a verb accepted in the background
	// (VerbQueuedError, #3353) later failed, or that a relayed answer was
	// refused before its verb ran (#4388). The card stays open; the entry
	// carries the cause in Error, and the card's Context.Blocker names it.
	ActionVerbFailed = "verb_failed"
)

// TransitionListener is notified after each transition is durably persisted
// (journal + materialized file). The store fans out to every registered
// listener so multiple concerns subscribe without the store importing them: the
// orchestrator wires the ADR-013 decision_request trace leg + run-history leg,
// and the IPC server wires the `attention.event` surface push.
type TransitionListener func(entry JournalEntry, req *DecisionRequest)

// SteerWriter writes the OPERATOR_STEER feedback signal for a resolve that
// carried steer_text (ADR-015 §G). The caller wires the orchestrator feedback
// path. Best-effort: an error is surfaced to the resolver but never rolls back
// the resolution.
type SteerWriter func(req *DecisionRequest, steerText string) error

// Store is the single authoritative writer for a workspace's attention
// directory (STATE/attention/<workspace-key>, layout.StateAttention, #3453).
// Every checkout of the workspace reads and writes that one directory, so the
// daemon's platform bridge syncs every card whichever checkout raised it. All mutations route
// through one Store type with its serialization discipline; surfaces never
// write the files directly (ADR-015 §C).
type Store struct {
	rootDir string
	dir     string
	// err is why the store could not be opened (rootDir is not inside a git
	// checkout, or the workspace store directory is unsafe). Every operation
	// returns it; the store never falls back into the working tree.
	err error
	now func() time.Time // injectable clock for tests

	listenerMu   sync.Mutex
	listeners    []TransitionListener
	steerWriter  SteerWriter
	pendingEmits []pendingEmit
	emitCh       chan pendingEmit // nil until the first Subscribe
	// producerLockWait overrides defaultProducerLockWait when positive.
	producerLockWait time.Duration
}

// emitQueueDepth is how many committed transitions may wait on a stuck
// listener before events start being dropped. Deep enough that a momentarily
// slow surface loses nothing, shallow enough that a permanently stuck one is
// reported instead of accumulating without bound.
const emitQueueDepth = 1024

// New constructs the Store for the workspace rootDir's checkout belongs to.
// The store is STATE/attention/<workspace-key> (#3453): every checkout of one
// workspace (the manifest root, the repositories its manifest lists, and any
// linked or pipeline worktree of them) opens the same directory, so a card
// raised in any of them reaches the daemon serving that workspace and shows in
// `attention list` from every one. A different workspace on the same machine
// opens a different directory, so one workspace's daemon can never resolve,
// expire or upload another's cards (the boundary ApplyRelayedResolve,
// SweepExpired and AttentionSyncService.SyncAll rely on, ADR-019).
//
// rootDir must be inside a git checkout. That checkout's per-checkout store
// from an older build is migrated into the workspace store on first use
// (migrateCheckoutStore). A migration failure is reported on stderr and does
// not close the store: the cards already in it stay usable, and a later New
// retries the migration on a backoff (1m doubling to 1h), not on every open.
//
// When the store cannot be opened (rootDir is not in a git checkout, or the
// store directory is a symlink or not a directory) the store is still
// returned and every operation reports the error.
func New(rootDir string) *Store {
	s := &Store{rootDir: rootDir, now: time.Now}
	dir, err := workspaceStoreDir(rootDir)
	if err != nil {
		s.err = fmt.Errorf("attention: resolve the store directory: %w", err)
		return s
	}
	if err := migrateCheckoutStore(rootDir, dir); err != nil && !errors.Is(err, errMigrationDeferred) {
		fmt.Fprintf(os.Stderr,
			"attention: %v (the store is open; the migration is retried after a backoff)\n", err)
	}
	s.dir = dir
	return s
}

// NewAt constructs a Store over the explicit directory dir instead of the
// workspace store, migrating nothing. It exists for tests that run in parallel
// and so cannot move the machine-state root with t.Setenv: each opens a store
// of its own. Production callers use New, so that every checkout of a
// workspace shares one store.
func NewAt(dir string) *Store {
	s := &Store{now: time.Now}
	if dir == "" || !filepath.IsAbs(dir) {
		s.err = fmt.Errorf("attention: store directory %q is not absolute", dir)
		return s
	}
	s.dir = filepath.Clean(dir)
	return s
}

// ErrUnsafeStoreDir reports a store directory, the workspace store or a legacy
// per-checkout one being migrated, that is a symlink or not a directory.
var ErrUnsafeStoreDir = errors.New("unsafe store directory")

// workspaceKeyLen is how many hex characters of the workspace root's SHA-256
// name its store directory: 64 bits, collision-free for the handful of
// workspaces one machine holds, short enough to read in a path.
const workspaceKeyLen = 16

// workspaceStoreDir returns STATE/attention/<workspace-key> for the checkout
// rootDir is in, created with mode 0700. The key is a hash of the canonical
// workspace root (workspacemanifest.RootOf of the main checkout), so the local
// path never leaves the machine and every checkout of the workspace agrees on
// it. A linked worktree maps to its main checkout (the parent of the git
// common dir) first: a pipeline worktree lives under STATE/worktrees, which
// says nothing about its workspace.
//
// A symlink or a non-directory in place of STATE/attention or of the
// workspace directory is refused: the store never follows a link out of the
// machine-state root (ADR-024 § 17).
func workspaceStoreDir(rootDir string) (string, error) {
	if rootDir == "" || !filepath.IsAbs(rootDir) {
		return "", fmt.Errorf("%w: resolving the workspace from %q", layout.ErrRootNotAbsolute, rootDir)
	}
	common, err := layout.GitCommonDir(filepath.Clean(rootDir))
	if err != nil {
		return "", fmt.Errorf("%w: %s: %w", layout.ErrNotGitRepository, rootDir, err)
	}
	root := workspacemanifest.RootOf(filepath.Dir(common))
	sum := sha256.Sum256([]byte(root))
	key := hex.EncodeToString(sum[:])[:workspaceKeyLen]

	parent, err := layout.StateDir(layout.StateAttention)
	if err != nil {
		return "", err
	}
	if err := safeMkdir(parent); err != nil {
		return "", err
	}
	dir := filepath.Join(parent, key)
	if err := safeMkdir(dir); err != nil {
		return "", err
	}
	return dir, nil
}

// safeMkdir creates dir with mode 0700 and refuses a symlink or a
// non-directory in its place.
func safeMkdir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s is a symlink; remove it", ErrUnsafeStoreDir, dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s is not a directory; remove it", ErrUnsafeStoreDir, dir)
	}
	return nil
}

// Err reports why the store could not be opened (its directory could not be
// resolved or is unsafe), or nil.
func (s *Store) Err() error { return s.err }

// Subscribe registers a transition listener. Safe to call concurrently;
// listeners fire in registration order after each persisted transition.
//
// ASYNCHRONOUSLY, on one goroutine shared by every listener of this store
// (#1539). Transitions still arrive in commit order, but a listener no longer
// runs on — or blocks — the goroutine that made the transition, and never
// under the directory lock. A listener is therefore best-effort: nothing
// durable may depend on it, and one that blocks forever costs its store's event
// stream (dropped past emitQueueDepth, loudly) rather than every writer on the
// machine. See drainEmits.
func (s *Store) Subscribe(l TransitionListener) {
	if s == nil || l == nil {
		return
	}
	s.listenerMu.Lock()
	s.listeners = append(s.listeners, l)
	if s.emitCh == nil {
		s.emitCh = make(chan pendingEmit, emitQueueDepth)
		go s.drainEmits(s.emitCh)
	}
	s.listenerMu.Unlock()
}

// SetSteerWriter wires the OPERATOR_STEER feedback writer.
func (s *Store) SetSteerWriter(w SteerWriter) {
	if s == nil {
		return
	}
	s.listenerMu.Lock()
	s.steerWriter = w
	s.listenerMu.Unlock()
}

// SetProducerLockWait overrides how long a background producer waits for the
// store before failing with ErrStoreBusy. A non-positive d restores the default.
func (s *Store) SetProducerLockWait(d time.Duration) {
	if s == nil {
		return
	}
	s.listenerMu.Lock()
	s.producerLockWait = d
	s.listenerMu.Unlock()
}

// WithClock overrides the clock (tests only).
func (s *Store) WithClock(now func() time.Time) *Store {
	s.now = now
	return s
}

// Dir returns the absolute attention store directory, or "" when it could not
// be resolved (see Err).
func (s *Store) Dir() string { return s.dir }

func (s *Store) nowUTC() time.Time { return s.now().UTC() }

// pathFor returns the materialized file path for id, guarding against traversal.
func (s *Store) pathFor(id string) (string, error) {
	if s.err != nil {
		return "", s.err
	}
	if !idPattern.MatchString(id) {
		return "", fmt.Errorf("attention: invalid request id %q", id)
	}
	return filepath.Join(s.dir, id+".json"), nil
}

// RaiseOutcome names what a Raise actually DID. Raise has four genuine
// results and they are not interchangeable — a caller that only learns "some
// id" cannot tell "a card is now in front of the operator" from "the operator
// already dismissed this exact condition and nothing was shown". The IPC
// raise verb (#305) surfaces this verbatim so a remote producer knows which
// of the four happened, exactly as an in-process Go producer could infer from
// the journal action.
//
// A store that is not configured is an ERROR, not a fifth outcome: "I could
// not write" is never "I wrote nothing on purpose".
type RaiseOutcome string

// The four values are the SAME vocabulary the standing reconciler already
// reports on StandingOutcome.Action — deliberately aliased to the journal
// action constants rather than re-spelled, so "created" means one thing in this
// package and a surface never has to learn a second set of words for the same
// four facts.
const (
	// OutcomeCreated — no live record existed for the key; a new card was
	// materialized (or an EXPIRED predecessor revived under its own id).
	OutcomeCreated RaiseOutcome = ActionCreated
	// OutcomeUpdated — an open record for the key was refreshed with new
	// payload, and the condition itself moved (event-shaped request, or a
	// standing request whose fingerprint changed). Re-alerts.
	OutcomeUpdated RaiseOutcome = ActionUpdated
	// OutcomeRefreshed — the open record for the key was re-observed and kept.
	// Deliberately silent. Two routes reach it:
	//
	//  1. An open STANDING record re-observed with an unchanged fingerprint —
	//     content refreshed, no re-alert (ADR-015 §M).
	//  2. A raise that would have STRIPPED A REMEDY off the open card: the
	//     stored record offers an option bound to a real verb and the incoming
	//     one offers only noops. The observation is recorded; the payload is
	//     not replaced. See the remedy-preservation block in Raise.
	OutcomeRefreshed RaiseOutcome = ActionRefreshed
	// OutcomeSuppressed — a human already RESOLVED this exact standing
	// condition and its fingerprint has not moved, so nothing was written and
	// no card is showing (ADR-015 §M). The returned id is the prior record's.
	//
	// Not a journal action: nothing was persisted, so there is nothing to
	// audit. It is still an OUTCOME, because the caller has to be able to tell
	// it apart from a card that is now on screen.
	OutcomeSuppressed RaiseOutcome = "suppressed"
)

// Raise creates a new request, or folds it into the record that already exists
// for the same idempotency_key (ADR-015 §C/§D). It rejects identity-less
// records (empty id/idempotency_key/producer) — the #316 lesson encoded.
// Returns what it did and the id of the live request.
//
// "One record per key" holds across expiry, not just while a card is open
// (#108). An open record is updated in place; an EXPIRED one is revived under
// its original id, because a producer re-raising the key is asserting the
// condition outlived its own TTL — and minting a fresh id per TTL window turns
// one long-lived condition into an unbounded stream of duplicate cards.
//
// Standing requests additionally follow the §M rules: an unchanged fingerprint
// refreshes the card without re-alerting, and a condition a human already
// resolved is not handed straight back until its fingerprint moves.
func (s *Store) Raise(req DecisionRequest) (RaiseOutcome, string, error) {
	if s.err != nil {
		return "", "", s.err
	}
	if err := validateForRaise(&req); err != nil {
		return "", "", err
	}
	s.applyRaiseDefaults(&req)

	release, err := s.acquireSection()
	if err != nil {
		return "", "", err
	}
	defer release()

	stored, err := s.scanLocked()
	if err != nil {
		return "", "", err
	}

	// Dedup: an open (non-terminal) request with the same key is updated in
	// place rather than duplicated.
	if existing, path, ok := findOpenByKey(stored, req.IdempotencyKey); ok {
		// A RAISE MAY NEVER TAKE A REMEDY OFF AN OPEN CARD (fixed in review).
		//
		// The merge below is last-writer-wins over the whole payload, which is
		// right for content that moves (a spend that grew, a blocker that
		// changed) and wrong for the OPTION SET. Two structurally different
		// offers can share one idempotency key: `budget-ceiling:<repo>#<n>` is
		// raised both with the `budget.raiseCeiling` option (the daemon
		// corroborated the run's spend) and without it (it could not), and the
		// Go scheduler and the IPC verb (#305) dedup onto the same record. So an
		// uncorroborated observation arriving second silently rewrote a card the
		// scheduler had raised WITH its remedy into one offering two noops — the
		// operator lost a one-click fix and got no signal that it had gone.
		//
		// Keep the whole stored payload, not just its options: a card's title and
		// body EXPLAIN its options ("Raise to $112.50 & retry"), so grafting new
		// prose onto old options produces a card that contradicts itself. The
		// observation is still recorded — ActionRefreshed, the existing
		// non-alerting re-observation action, because nothing the operator sees
		// changed.
		//
		// Strictly one-directional: it blocks DOWNGRADES only. A raise that
		// carries a remedy still replaces (in-place escalation keeps working),
		// and a raise that ADDS one to a remedy-free card still replaces.
		// issue.closeRemainder is not a remedy in this sense: see
		// optionsOfferARemedy.
		if optionsOfferARemedy(existing.Options) && !optionsOfferARemedy(req.Options) {
			kept := *existing
			s.emitLocked(JournalEntry{
				Action:         ActionRefreshed,
				ID:             kept.ID,
				IdempotencyKey: kept.IdempotencyKey,
				Producer:       kept.Producer,
				State:          kept.Lifecycle.State,
				Fingerprint:    kept.Fingerprint,
				Muted:          kept.IsMuted(),
				At:             s.nowUTC().Format(tsLayout),
			}, &kept)
			return OutcomeRefreshed, kept.ID, nil
		}

		// Preserve durable identity + creation + lifecycle; refresh the payload.
		merged := req
		merged.ID = existing.ID
		merged.CreatedAt = existing.CreatedAt
		merged.Lifecycle = existing.Lifecycle
		action := ActionUpdated
		outcome := OutcomeUpdated
		if merged.Standing && merged.Fingerprint == existing.Fingerprint {
			// The same condition re-observed: bodies and titles move on their
			// own, so refresh the content and stay silent.
			action = ActionRefreshed
			outcome = OutcomeRefreshed
		} else if merged.Standing {
			// The condition itself moved. Drop a mute pinned to the fingerprint
			// that no longer applies, and re-open an acknowledgement that was
			// scoped to the condition the operator actually saw.
			merged.Lifecycle.Muted = nil
			if merged.Lifecycle.State == StateAcknowledged {
				merged.Lifecycle.State = StateOpen
				merged.Lifecycle.Acknowledged = nil
			}
		}
		if err := s.writeMaterializedLocked(path, &merged); err != nil {
			return "", "", err
		}
		s.emitLocked(JournalEntry{
			Action:         action,
			ID:             merged.ID,
			IdempotencyKey: merged.IdempotencyKey,
			Producer:       merged.Producer,
			State:          merged.Lifecycle.State,
			Fingerprint:    merged.Fingerprint,
			Muted:          merged.IsMuted(),
			At:             s.nowUTC().Format(tsLayout),
		}, &merged)
		return outcome, merged.ID, nil
	}

	// No open record. A human who already resolved THIS EXACT standing
	// condition is not told about it again until it changes (ADR-015 §M);
	// without this, dismissing a card for a condition that is still true hands
	// it back on the next observation.
	if req.Standing {
		if prior, ok := latestResolvedByKey(stored, req.IdempotencyKey); ok && prior.Fingerprint == req.Fingerprint {
			return OutcomeSuppressed, prior.ID, nil
		}
	}

	// Revive an expired predecessor under its own id rather than writing a
	// second file for the same condition (#108).
	if prior, ok := findExpiredByKey(stored, req.IdempotencyKey); ok {
		req.ID = prior.ID
	}
	path, err := s.pathFor(req.ID)
	if err != nil {
		return "", "", err
	}
	if err := s.writeMaterializedLocked(path, &req); err != nil {
		return "", "", err
	}
	s.emitLocked(JournalEntry{
		Action:         ActionCreated,
		ID:             req.ID,
		IdempotencyKey: req.IdempotencyKey,
		Producer:       req.Producer,
		State:          req.Lifecycle.State,
		Fingerprint:    req.Fingerprint,
		At:             s.nowUTC().Format(tsLayout),
	}, &req)
	return OutcomeCreated, req.ID, nil
}

// optionsOfferARemedy reports whether an option set contains anything that
// DOES something on resolve.
//
// The test is "binds a verb other than noop", not a producer allowlist:
// `noop` is the registry's explicit "resolve and change nothing" choice, so
// every other registered verb is by definition an action the operator would
// lose if the option disappeared. Keeping the rule at the verb level means a
// new producer inherits the protection without registering anywhere.
func optionsOfferARemedy(options []Option) bool {
	for _, opt := range options {
		// A close of the remainder is one run's observation (#3487): its args
		// are the criteria that run left open. A later run without a remainder
		// must replace it, or the card would close the issue over a stale list.
		if v := Verb(opt.Verb); v != VerbNoop && v != VerbIssueCloseRemainder {
			return true
		}
	}
	return false
}

// validateForRaise rejects identity-less and malformed records BEFORE any disk
// mutation (ADR-015 §C: reject identity-less records).
func validateForRaise(req *DecisionRequest) error {
	if strings.TrimSpace(req.ID) == "" {
		return fmt.Errorf("attention: request id is required")
	}
	if !idPattern.MatchString(req.ID) {
		return fmt.Errorf("attention: invalid request id %q", req.ID)
	}
	if strings.TrimSpace(req.IdempotencyKey) == "" {
		return fmt.Errorf("attention: idempotency_key is required")
	}
	if strings.TrimSpace(req.Producer) == "" {
		return fmt.Errorf("attention: producer is required")
	}
	if !IsValidKind(req.Kind) {
		return fmt.Errorf("attention: invalid kind %q", req.Kind)
	}
	if !IsValidSeverity(req.Severity) {
		return fmt.Errorf("attention: invalid severity %q", req.Severity)
	}
	if strings.TrimSpace(req.Title) == "" {
		return fmt.Errorf("attention: title is required")
	}
	if req.Standing && strings.TrimSpace(req.Fingerprint) == "" {
		// Without a fingerprint there is no way to tell a re-observation from a
		// state change, so every observation would re-alert. Reject at the
		// boundary rather than degrade into the spam-folder failure mode
		// (ADR-015 §M).
		return fmt.Errorf("attention: standing request %q requires a fingerprint", req.IdempotencyKey)
	}
	// Every declared option must bind a registered verb (the security boundary
	// applies at raise time too, so a producer cannot persist a bad option).
	for _, opt := range req.Options {
		if strings.TrimSpace(opt.ID) == "" {
			return fmt.Errorf("attention: option id is required")
		}
		if !IsRegisteredVerb(opt.Verb) {
			return fmt.Errorf("attention: option %q binds unregistered verb %q", opt.ID, opt.Verb)
		}
	}
	// default_action must be expire_noop or a declared option id.
	if req.DefaultAction == "" {
		return fmt.Errorf("attention: default_action is required (use %q for a no-op)", ExpireNoop)
	}
	if req.DefaultAction != ExpireNoop && req.FindOption(req.DefaultAction) == nil {
		return fmt.Errorf("attention: default_action %q is not a declared option", req.DefaultAction)
	}
	return nil
}

func (s *Store) applyRaiseDefaults(req *DecisionRequest) {
	req.SchemaVersion = SchemaVersion
	now := s.nowUTC()
	if req.CreatedAt == "" {
		req.CreatedAt = now.Format(tsLayout)
	}
	req.OnsetAt = normalizeOnset(req.OnsetAt, req.CreatedAt)
	if req.ExpiresAt == "" {
		// A raise without an explicit expiry gets a conservative 24h default so
		// nothing lingers forever (ADR-015 §C). Producers always set this
		// explicitly; the default is a safety net.
		req.ExpiresAt = now.Add(24 * time.Hour).Format(tsLayout)
	}
	if req.Lifecycle.State == "" {
		req.Lifecycle.State = StateOpen
	}
}

// Get reads one request by id. Returns (nil, false, nil) when absent.
func (s *Store) Get(id string) (*DecisionRequest, bool, error) {
	path, err := s.pathFor(id)
	if err != nil {
		return nil, false, err
	}
	req, err := readRequest(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return req, true, nil
}

// ListFilter narrows a List scan.
type ListFilter struct {
	// IncludeTerminal includes resolved/expired requests still in the store
	// (PruneTerminal removes them 30 days after they ended); default: open-ish only.
	IncludeTerminal bool
	// Repo, when non-empty, restricts to requests whose context repo matches.
	Repo string
	// ExcludeMuted drops requests an operator muted. Off by default: a muted
	// card is silenced, not hidden — it still belongs in the inbox. Surfaces
	// that render an alert-worthy subset set this.
	ExcludeMuted bool
}

// List returns requests matching the filter, ordered most-severe-then-newest
// (the inbox order — ADR-015 §I). Malformed files are skipped.
func (s *Store) List(filter ListFilter) ([]DecisionRequest, error) {
	if s.err != nil {
		return nil, s.err
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("attention: read dir: %w", err)
	}
	var out []DecisionRequest
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		req, err := readRequest(filepath.Join(s.dir, e.Name()))
		if err != nil {
			continue // skip malformed/partial — a reader tolerates them
		}
		if !filter.IncludeTerminal && req.Lifecycle.State.IsTerminal() {
			continue
		}
		if filter.Repo != "" && req.Context.Repo != filter.Repo {
			continue
		}
		if filter.ExcludeMuted && req.IsMuted() {
			continue
		}
		out = append(out, *req)
	}
	sortInbox(out)
	return out, nil
}

// severityRank orders severities most-urgent first.
func severityRank(s Severity) int {
	switch s {
	case SeverityBlockingFleet:
		return 0
	case SeverityBlockingRun:
		return 1
	default:
		return 2
	}
}

// normalizeOnset returns onset in the store's UTC layout, or "" when it cannot
// be parsed or falls after createdAt. A condition cannot begin after it was
// noticed; showing such an onset would be a confident lie (clock skew).
func normalizeOnset(onset, createdAt string) string {
	if onset == "" {
		return ""
	}
	ts, err := time.Parse(time.RFC3339Nano, onset)
	if err != nil {
		return ""
	}
	if created, err := time.Parse(time.RFC3339Nano, createdAt); err == nil && ts.After(created) {
		return ""
	}
	return ts.UTC().Format(tsLayout)
}

func sortInbox(reqs []DecisionRequest) {
	sort.SliceStable(reqs, func(i, j int) bool {
		ri, rj := severityRank(reqs[i].Severity), severityRank(reqs[j].Severity)
		if ri != rj {
			return ri < rj
		}
		// Newest condition first within a severity band — the same instant
		// the row's age is measured from (#1582).
		return reqs[i].ConditionSince() > reqs[j].ConditionSince()
	})
}

// MinActorLen is the shortest actor string a lifecycle record may carry.
//
// It exists because the platform mirror enforces its own minimum and a card
// that fails it can NEVER be mirrored: the rejection is a schema verdict, not a
// transient error, so every retry produces the identical answer. One card
// resolved with `--actor po` was re-pushed and re-rejected 931 times with
// `lifecycle.resolved.actor: Too small: expected string …` before anything
// noticed (#1539). The cheapest place to stop that is here, at the moment the
// record is written — an unsyncable card is never created rather than being
// quarantined afterwards.
//
// Three, not one: this package's own fallback labels ("cli", "vscode",
// "platform") are the floor of what a real actor looks like, and a one- or
// two-character actor names nobody in an audit record anyway.
const MinActorLen = 3

// ActorError is a refused actor. Typed so a surface can say what is wrong with
// the caller's input instead of the generic "could not resolve request" that
// §J error hygiene requires for option/verb detail — the actor came from the
// caller, so telling them about it leaks nothing.
type ActorError struct {
	Actor string
	Min   int
}

func (e *ActorError) Error() string {
	if strings.TrimSpace(e.Actor) == "" {
		return "an actor is required (lifecycle.*.actor)"
	}
	return fmt.Sprintf("actor %q is too short: lifecycle.*.actor requires at least %d characters and the platform mirror rejects anything shorter, so the card could never sync", e.Actor, e.Min)
}

// ValidateActor enforces MinActorLen, naming the field the mirror names so a
// local refusal and a remote rejection read as the same problem.
func ValidateActor(actor string) error {
	trimmed := strings.TrimSpace(actor)
	if trimmed == "" {
		return &ActorError{Min: MinActorLen}
	}
	if len(trimmed) < MinActorLen {
		return &ActorError{Actor: trimmed, Min: MinActorLen}
	}
	return nil
}

// Acknowledge marks a request seen without resolving it (non-blocking — ADR-015
// §A). Terminal or already-acknowledged requests are a no-op.
//
// ctx bounds the wait for the store's directory lock and nothing else — the
// body is local file IO. Before #1539 this method could park forever on that
// lock with no way for a caller to give up.
func (s *Store) Acknowledge(ctx context.Context, id, actor string) (*DecisionRequest, error) {
	if s.err != nil {
		return nil, s.err
	}
	if err := ValidateActor(actor); err != nil {
		// Same contract as Resolve (#1405, #1539): the acknowledgement record
		// carries an actor the platform validates.
		return nil, fmt.Errorf("attention: acknowledging %s: %w", id, err)
	}
	release, err := s.acquireSectionCtx(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	path, req, err := s.loadLocked(id)
	if err != nil {
		return nil, err
	}
	if req.Lifecycle.State.IsTerminal() || req.Lifecycle.State == StateAcknowledged {
		return req, nil // idempotent no-op
	}
	at := s.nowUTC().Format(tsLayout)
	req.Lifecycle.State = StateAcknowledged
	req.Lifecycle.Acknowledged = &AckRecord{Actor: actor, At: at}
	if err := s.writeMaterializedLocked(path, req); err != nil {
		return nil, err
	}
	s.emitLocked(JournalEntry{
		Action: ActionAcknowledged,
		ID:     req.ID,
		State:  req.Lifecycle.State,
		Actor:  actor,
		At:     at,
	}, req)
	return req, nil
}

// ResolveResult carries the outcome of a Resolve so the caller can surface
// steer errors without the store importing those subsystems.
type ResolveResult struct {
	Request         *DecisionRequest
	Option          Option
	AlreadyResolved bool // the request was already terminal — resolve was a no-op
	SteerErr        error
}

// Resolve applies a resolution once (terminal-state CAS): it executes the
// option's registered verb WHILE STILL HOLDING the store lock, and persists
// the resolved transition only if the verb succeeds (ADR-015 §D). This
// serializes ALL mutations of one repo's request directory — in this process
// and, since #1425, in every other nightgauge process — for the duration of
// the verb call. That is a deliberate trade-off, since resolutions are
// human-paced, not a hot path, and the alternative (a per-request lock, or
// re-validating a torn CAS after re-acquiring the lock post-verb) is
// meaningfully more complex and loses the stronger property: exactly-once verb
// execution, where a losing concurrent resolve never gets past the
// terminal-state check and so never runs the verb at all. Release-then-verb
// would run the verb twice under contention and only then discover the race.
//
// The trade-off is only defensible while the verb's duration is BOUNDED, so it
// is — by verbTimeout, strictly below flockTimeout. Everything the section
// costs every other producer is capped there rather than by whatever remote
// call the verb happens to make.
//
// A replayed resolve on an already-terminal request is a safe no-op. An
// unknown option or unregistered verb is rejected WITHOUT transitioning
// (ADR-015 §J). If the verb fails, Resolve returns the error (typically a
// *VerbExecutionError) and leaves the request untouched on disk — no
// mutation, no persist, no journal entry — so the card stays open and a
// retry after the underlying condition clears hits the same code path fresh.
func (s *Store) Resolve(ctx context.Context, id, optionID, actor, steerText, note string, exec VerbExecutor) (ResolveResult, error) {
	if s.err != nil {
		return ResolveResult{}, s.err
	}
	// Refused BEFORE the lock is taken: a resolution that cannot be recorded
	// must not queue behind anything, and the check needs no state (#1539).
	if err := ValidateActor(actor); err != nil {
		// The card contract requires a resolver the platform will accept, and a
		// resolution nobody is validly named for is not worth recording (#1405,
		// #1539). Refused rather than defaulted: the store cannot know who the
		// operator is, and inventing one puts a false name in an audit record.
		// The callers that DO know supply it — the CLI via attentionActor(),
		// the IPC layer via its own fallback.
		return ResolveResult{}, fmt.Errorf("attention: resolving %s: %w", id, err)
	}
	release, err := s.acquireSectionCtx(ctx)
	if err != nil {
		return ResolveResult{}, err
	}

	path, req, err := s.loadLocked(id)
	if err != nil {
		release()
		return ResolveResult{}, err
	}
	if req.Lifecycle.State.IsTerminal() {
		release()
		return ResolveResult{Request: req, AlreadyResolved: true}, nil
	}
	opt, err := ValidateOption(req, optionID)
	if err != nil {
		release()
		return ResolveResult{}, err
	}
	// THE STEER MUST BE ON DISK BEFORE THE VERB RUNS (#1410).
	//
	// A verb that re-dispatches the issue starts a run that reads
	// feedback-{N}.json at stage start. Writing the steer after the verb — and
	// after the unlock, as this did — races the run against the note it was
	// supposed to carry, and a steer that silently fails to arrive is
	// indistinguishable from one that worked.
	//
	// Latent until an option re-dispatches, which is exactly why it is fixed
	// now: at that point the bug would be attributed to the new option rather
	// than to the ordering that was always wrong.
	//
	// INSIDE THE LOCK, and that is a deliberate narrowing of the writer's
	// contract. It was outside because an injected writer "may touch GitHub /
	// the scheduler / a different store". The alternative — release, write,
	// re-acquire — reintroduces the compare-and-swap-after-reacquire the design
	// avoids and breaks exactly-once verb execution, which is the stronger
	// property. So the contract is now stated rather than assumed: a steer
	// writer runs under the per-directory mutex and must not block
	// indefinitely. Both writers wired today (autonomous.go and the attention
	// CLI) are WriteOperatorSteer, a local file write.
	var steerErr error
	s.listenerMu.Lock()
	steer := s.steerWriter
	s.listenerMu.Unlock()
	if steerText != "" && steer != nil {
		steerErr = steer(req, steerText)
	}

	if exec != nil {
		// Bounded, because this call is the lock's hold time — see verbTimeout.
		// The deadline is request-scoped by construction: a verb that spawns
		// something long-lived must detach the context it hands the spawn
		// (internal/ipc/attention.go does), never keep this one.
		vctx, cancelVerb := context.WithTimeout(WithResolver(ctx, actor), verbTimeout)
		verr := exec.ExecuteVerb(vctx, req, opt)
		cancelVerb()
		if verr != nil {
			release()
			return ResolveResult{}, verr
		}
	}
	at := s.nowUTC().Format(tsLayout)
	req.Lifecycle.State = StateResolved
	req.Lifecycle.Resolved = &ResolvedRecord{
		Actor:     actor,
		At:        at,
		OptionID:  optionID,
		SteerText: steerText,
		Note:      note,
	}
	if err := s.writeMaterializedLocked(path, req); err != nil {
		release()
		return ResolveResult{}, err
	}
	s.emitLocked(JournalEntry{
		Action:   ActionResolved,
		ID:       req.ID,
		State:    req.Lifecycle.State,
		Actor:    actor,
		OptionID: optionID,
		At:       at,
	}, req)
	release()

	// The steer was written above, before the verb (#1410); its error is
	// reported here unchanged, so callers that inspect SteerErr are unaffected.
	return ResolveResult{Request: req, Option: opt, SteerErr: steerErr}, nil
}

// SweepExpired transitions every open-ish request past its expires_at to
// expired, applying default_action (ADR-015 §C). Idempotent and itself a single
// writer, so expiry cannot race a concurrent resolve — a request already
// resolved is skipped. Returns the number expired. Verbs for non-noop defaults
// execute outside the lock.
//
// A verb failure does not undo the already-committed expiry (unlike Resolve,
// which aborts the transition on a verb error, SweepExpired's transition is
// already durable by the time the verb runs — see the loop below). Each
// failure is instead recorded as its own ActionExpireVerbFailed journal entry
// and joined into the returned error, so a caller that already checks
// SweepExpired's error (e.g. sweepAttentionExpired) surfaces it (#1450).
func (s *Store) SweepExpired(ctx context.Context, exec VerbExecutor) (int, error) {
	if s.err != nil {
		return 0, s.err
	}
	now := s.nowUTC()

	release, err := s.acquireSection()
	if err != nil {
		return 0, err
	}

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		release()
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("attention: read dir: %w", err)
	}

	type pending struct {
		req *DecisionRequest
		opt Option
	}
	var toExecute []pending
	expired := 0
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		path := filepath.Join(s.dir, e.Name())
		req, rerr := readRequest(path)
		if rerr != nil {
			continue
		}
		if req.Lifecycle.State.IsTerminal() {
			continue
		}
		exp, perr := time.Parse(tsLayout, req.ExpiresAt)
		if perr != nil || now.Before(exp) {
			continue
		}
		at := now.Format(tsLayout)
		req.Lifecycle.State = StateExpired
		req.Lifecycle.Expired = &ExpiredRecord{At: at, Applied: req.DefaultAction}
		if werr := s.writeMaterializedLocked(path, req); werr != nil {
			continue
		}
		s.emitLocked(JournalEntry{
			Action:  ActionExpired,
			ID:      req.ID,
			State:   req.Lifecycle.State,
			Applied: req.DefaultAction,
			At:      at,
		}, req)
		expired++
		if req.DefaultAction != ExpireNoop {
			if opt, verr := ValidateOption(req, req.DefaultAction); verr == nil {
				toExecute = append(toExecute, pending{req: req, opt: opt})
			}
		}
	}
	release()

	var verbErrs []error
	if exec != nil {
		for _, p := range toExecute {
			if verr := exec.ExecuteVerb(ctx, p.req, p.opt); verr != nil {
				s.emitVerbFailure(p.req.ID, p.opt.ID, verr)
				verbErrs = append(verbErrs, fmt.Errorf(
					"attention: default_action verb failed for %s (option %q): %w", p.req.ID, p.opt.ID, verr))
			}
		}
	}
	return expired, errors.Join(verbErrs...)
}

// terminalCardRetention is how long a terminal card stays in the store after
// it was resolved, expired or auto-resolved, before PruneTerminal removes it
// (#3494). The platform keeps the record past that; PruneTerminal drops the
// card's journal lines at the same cutoff (#3842).
const terminalCardRetention = 30 * 24 * time.Hour

// PruneLedgerName is the file, in the store directory, where PruneTerminal
// records each card it removes (#3903): "<unix-epoch-seconds>\t<card file
// name>\n" per line, written by layout.RecordRemoval (append-only, compacted
// in place, never deleted). scripts/state-backstop.sh reads it to excuse a
// card a live daemon pruned during a gate run; its suite pins this name.
const PruneLedgerName = ".pruned-cards"

// terminalAt returns when req reached its terminal state. It reports false for
// an open card, or a terminal card whose record is missing or unparsable.
func terminalAt(req *DecisionRequest) (time.Time, bool) {
	var at string
	switch req.Lifecycle.State {
	case StateResolved:
		if req.Lifecycle.Resolved != nil {
			at = req.Lifecycle.Resolved.At
		}
	case StateExpired:
		if req.Lifecycle.Expired != nil {
			at = req.Lifecycle.Expired.At
		}
	case StateAutoResolved:
		if req.Lifecycle.AutoResolved != nil {
			at = req.Lifecycle.AutoResolved.At
		}
	default:
		return time.Time{}, false
	}
	t, err := time.Parse(tsLayout, at)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// PruneTerminal removes terminal cards older than terminalCardRetention from
// the store, so a sync tick and every raise's scan stop decoding every terminal
// card ever raised (#3494). It returns how many it removed.
//
// Two cards per idempotency key are kept however old: the newest resolved one,
// which suppresses a standing re-raise of the fingerprint a human resolved
// (latestResolvedByKey), and the newest expired one, whose id a re-raise of the
// key reuses (findExpiredByKey). A card it cannot date is kept.
// No journal entry is written: within the retention window the journal is the
// audit trail. Each removal is
// first recorded in the store's PruneLedgerName ledger, for the state backstop.
//
// It then compacts the journal under the same lock (#3842): lines for a request
// whose card is gone and that are older than the same cutoff are dropped. A
// compaction failure is logged and never fails the prune.
func (s *Store) PruneTerminal(ctx context.Context) (int, error) {
	if s.err != nil {
		return 0, s.err
	}
	cutoff := s.nowUTC().Add(-terminalCardRetention)

	// A background sweep: bounded by the producer wait as well as ctx (#2750).
	ctx, cancel := context.WithTimeout(ctx, s.producerWait())
	defer cancel()
	release, err := s.acquireSectionCtx(ctx)
	if err != nil {
		return 0, err
	}
	defer release()

	stored, err := s.scanLocked()
	if err != nil {
		return 0, err
	}
	// One pass, with the ordering latestResolvedByKey and findExpiredByKey use.
	newestResolved := map[string]*DecisionRequest{}
	newestExpired := map[string]*DecisionRequest{}
	for _, rec := range stored {
		r := rec.req
		if r.IdempotencyKey == "" {
			continue
		}
		switch {
		case r.Lifecycle.State == StateResolved && r.Lifecycle.Resolved != nil:
			if b := newestResolved[r.IdempotencyKey]; b == nil || r.Lifecycle.Resolved.At > b.Lifecycle.Resolved.At {
				newestResolved[r.IdempotencyKey] = r
			}
		case r.Lifecycle.State == StateExpired && r.Lifecycle.Expired != nil:
			if b := newestExpired[r.IdempotencyKey]; b == nil || r.Lifecycle.Expired.At > b.Lifecycle.Expired.At {
				newestExpired[r.IdempotencyKey] = r
			}
		}
	}
	keep := make(map[*DecisionRequest]bool, len(newestResolved)+len(newestExpired))
	for _, r := range newestResolved {
		keep[r] = true
	}
	for _, r := range newestExpired {
		keep[r] = true
	}
	removed := 0
	for _, rec := range stored {
		if keep[rec.req] {
			continue
		}
		at, ok := terminalAt(rec.req)
		if !ok || !at.Before(cutoff) {
			continue
		}
		// A lost ledger line only leaves the state backstop conservatively
		// red, so a ledger failure never stops the prune (#3903).
		_ = layout.RecordRemoval(rec.path, PruneLedgerName)
		if err := os.Remove(rec.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return removed, fmt.Errorf("attention: prune %s: %w", rec.req.ID, err)
		}
		removed++
	}
	// Every card file still on disk keeps all of its journal lines, including
	// one scanLocked skipped because it could not be decoded: the live set is
	// read from the directory, not from the decoded cards.
	if err := s.compactJournalLocked(cutoff); err != nil {
		fmt.Fprintf(os.Stderr, "attention: journal compaction failed (fail-open): %v\n", err)
	}
	return removed, nil
}

// replaceJournal atomically replaces the journal at path with data. A seam so
// a test can force the rewrite to fail.
var replaceJournal = func(path string, data []byte) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".journal-*.tmp")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if err = tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err = tmp.Write(data); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// cardIDsLocked returns the id of every <id>.json file in the store directory,
// whether or not it decodes, so an unreadable card is still treated as present.
func (s *Store) cardIDsLocked() (map[string]bool, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("attention: read dir: %w", err)
	}
	ids := make(map[string]bool, len(entries))
	for _, e := range entries {
		if !e.IsDir() && filepath.Ext(e.Name()) == ".json" {
			ids[strings.TrimSuffix(e.Name(), ".json")] = true
		}
	}
	return ids, nil
}

// compactJournalLocked drops journal lines for requests with no card file left
// in the store directory whose timestamp is before cutoff (#3842). A line
// it cannot classify — unparsable JSON, no id, unparsable time — is kept, as is
// every line for a live request. Kept lines keep their original bytes. The
// journal is rewritten in place (temp file + rename), never removed, and not
// rewritten at all when nothing is dropped. Caller holds the section lock.
func (s *Store) compactJournalLocked(cutoff time.Time) error {
	path := filepath.Join(s.dir, journalFile)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("attention: read journal: %w", err)
	}
	live, err := s.cardIDsLocked()
	if err != nil {
		return err
	}
	kept := make([]byte, 0, len(data))
	dropped := 0
	for _, line := range bytes.SplitAfter(data, []byte("\n")) {
		var e struct {
			ID string `json:"id"`
			At string `json:"at"`
		}
		if json.Unmarshal(bytes.TrimSpace(line), &e) == nil && e.ID != "" && !live[e.ID] {
			if at, perr := time.Parse(tsLayout, e.At); perr == nil && at.Before(cutoff) {
				dropped++
				continue
			}
		}
		kept = append(kept, line...)
	}
	if dropped == 0 {
		return nil
	}
	if err := replaceJournal(path, kept); err != nil {
		return fmt.Errorf("attention: rewrite journal: %w", err)
	}
	return nil
}

// emitVerbFailure durably records that a default_action verb failed after
// SweepExpired already committed the expiry transition it belongs to. Not
// emitLocked: this runs after release() (verbs execute outside the lock by
// design, see SweepExpired above). It re-takes the section lock around the
// append so PruneTerminal's journal rewrite cannot replace the file under it
// (#3842); if the lock is unavailable it appends anyway (fail-open).
func (s *Store) emitVerbFailure(id, appliedOption string, verr error) {
	if release, err := s.acquireSection(); err == nil {
		defer release()
	} else {
		fmt.Fprintf(os.Stderr, "attention: journal lock unavailable, appending unlocked (fail-open): %v\n", err)
	}
	entry := JournalEntry{
		SchemaVersion: SchemaVersion,
		Action:        ActionExpireVerbFailed,
		ID:            id,
		State:         StateExpired,
		Applied:       appliedOption,
		At:            s.nowUTC().Format(tsLayout),
		Error:         verr.Error(),
	}
	if err := history.AppendJSONL(filepath.Join(s.dir, journalFile), entry); err != nil {
		fmt.Fprintf(os.Stderr, "attention: journal append failed (fail-open): %v\n", err)
	}
	fmt.Fprintf(os.Stderr, "attention: default_action verb failed for %s (option %q): %v\n", id, appliedOption, verr)
}

// RecordVerbFailure records that a verb running in the background for an open
// card failed (#3353), or that a relayed answer to it was refused before any
// verb ran (#4388). The card stays open so the operator can retry; its
// Context.Blocker becomes "<label>: <cause>" so `attention show` and the
// sidebar say why, and an ActionVerbFailed journal entry keeps the cause even
// after a later refresh rewrites the card. A terminal card is left untouched.
func (s *Store) RecordVerbFailure(ctx context.Context, id, optionID, label, cause string) error {
	if s.err != nil {
		return s.err
	}
	release, err := s.acquireSectionCtx(ctx)
	if err != nil {
		return err
	}
	defer release()
	path, req, err := s.loadLocked(id)
	if err != nil {
		return err
	}
	if req.Lifecycle.State.IsTerminal() {
		return nil
	}
	req.Context.Blocker = label + ": " + cause
	if err := s.writeMaterializedLocked(path, req); err != nil {
		return err
	}
	s.emitLocked(JournalEntry{
		Action:   ActionVerbFailed,
		ID:       req.ID,
		State:    req.Lifecycle.State,
		OptionID: optionID,
		At:       s.nowUTC().Format(tsLayout),
		Error:    cause,
	}, req)
	return nil
}

// --- locked helpers (caller holds the per-dir mutex) ---

func (s *Store) loadLocked(id string) (string, *DecisionRequest, error) {
	path, err := s.pathFor(id)
	if err != nil {
		return "", nil, err
	}
	req, err := readRequest(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil, fmt.Errorf("attention: request %s %w", id, ErrRequestNotFound)
		}
		return "", nil, err
	}
	return path, req, nil
}

// writeMaterializedLocked persists the request via write-temp + rename so a
// reader never observes a half-written record (ADR-015 §C). The temp path is
// per-writer (materializedTempPath) and the whole section is held under
// acquireSection, so a concurrent writer in another process can neither share this
// staging file nor be inside this function at the same time (#1425).
func (s *Store) writeMaterializedLocked(path string, req *DecisionRequest) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("attention: create store dir: %w", err)
	}
	normalizeForWire(req)
	data, err := json.MarshalIndent(req, "", "  ")
	if err != nil {
		return fmt.Errorf("attention: marshal request: %w", err)
	}
	tmp, err := materializedTempPath(path)
	if err != nil {
		return err
	}
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("attention: write temp: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("attention: rename: %w", err)
	}
	return nil
}

// normalizeForWire fixes up the shapes Go's zero values produce but the card
// contract cannot express (#1405).
//
// THE ONE THAT MATTERED. `Options []Option` marshals a nil slice as
// `"options":null`, and the platform's card schema is
// `options: z.array(OptionSchema).max(20)` — required, not nullable, not
// optional. So a producer that simply never set Options published a card the
// platform rejected on arrival, forever: 27 such cards on this machine, all
// from post-merge-hook, retried on every sweep and visible on no remote
// surface.
//
// `omitempty` would NOT have fixed it. The key is REQUIRED, so dropping it
// turns "expected array, received null" into "expected array, received
// undefined" and the card stays exactly as invisible. An empty array is what
// the schema accepts — `.max(20)` has no lower bound — so the field must be
// present and empty, not absent.
//
// NORMALIZED HERE, AT THE SINGLE PERSIST CHOKEPOINT, rather than at the one
// producer that has the bug today. Every raise, ack and resolve funnels through
// this function, so a producer added tomorrow cannot reintroduce the shape by
// forgetting a field — which is exactly how this one arrived. Raise's own
// option validation is a range loop, and a nil slice iterates zero times, so
// local validation could never see it.
//
// Deliberately NOT a place to invent data: it repairs shapes, never values. An
// empty resolver actor is rejected at the boundary instead (see Resolve),
// because guessing who resolved a card is worse than refusing to record it.
func normalizeForWire(req *DecisionRequest) {
	if req == nil {
		return
	}
	if req.Options == nil {
		req.Options = []Option{}
	}
}

// emitLocked appends the journal line and QUEUES the transition for the
// listener fan-out. Called under the per-dir lock, which is exactly why it no
// longer calls the listeners itself: the hook drives event push and external
// audit legs, both of which can block on something this store does not control
// (#1539). flushEmits hands the queue on once the lock is released, and
// drainEmits runs it on its own goroutine.
//
// The journal append needs no lock of its own on either axis (#1425). Every
// caller is already inside acquireSection's critical section, so it is covered
// cross-process by the same flock as the materialized write; and
// history.AppendJSONL is independently safe anyway, opening O_APPEND per call
// and writing one marshalled record, which POSIX makes atomic against
// concurrent appenders. Belt and braces, deliberately: the flock is fail-open,
// and losing it must not corrupt the audit record.
// The lock does matter for one thing: PruneTerminal rewrites the journal by
// rename under it (#3842), so an append made without it could be lost.
func (s *Store) emitLocked(entry JournalEntry, req *DecisionRequest) {
	entry.SchemaVersion = SchemaVersion
	if entry.At == "" {
		entry.At = s.nowUTC().Format(tsLayout)
	}
	if err := history.AppendJSONL(filepath.Join(s.dir, journalFile), entry); err != nil {
		// Fail-open: the materialized file is already the read model; a journal
		// append failure must not fail the transition.
		fmt.Fprintf(os.Stderr, "attention: journal append failed (fail-open): %v\n", err)
	}
	// QUEUED, not run: the fan-out happens in flushEmits once the caller
	// releases the directory lock (#1539). A listener is arbitrary code and one
	// of them writes to a pipe.
	s.listenerMu.Lock()
	s.pendingEmits = append(s.pendingEmits, pendingEmit{entry: entry, req: req})
	s.listenerMu.Unlock()
}

// ReadJournal reads every journal entry in order (oldest first). Used for audit
// tooling and tests. A missing journal returns (nil, nil).
func (s *Store) ReadJournal() ([]JournalEntry, error) {
	if s.err != nil {
		return nil, s.err
	}
	data, err := os.ReadFile(filepath.Join(s.dir, journalFile))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []JournalEntry
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var e JournalEntry
		if json.Unmarshal([]byte(line), &e) != nil {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

func readRequest(path string) (*DecisionRequest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var req DecisionRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return nil, fmt.Errorf("attention: parse %s: %w", filepath.Base(path), err)
	}
	return &req, nil
}

// materializedTempPath is the scratch path a writer stages bytes at before the
// rename that publishes them. It is unique per writer — pid plus 64 bits of
// entropy — because the rename is atomic and the staging write is not: with
// one shared `<path>.tmp`, two writers open the same inode, the second
// truncates what the first is still writing, and the loser publishes a mix or
// a NUL-padded prefix of two payloads (#1425).
//
// The name stays in the target's own directory so the rename never crosses a
// filesystem, and ends in `.tmp` so an in-flight write is skipped by the
// `.json`-only card scanners instead of surfacing as a phantom card.
func materializedTempPath(path string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("attention: temp name entropy: %w", err)
	}
	return fmt.Sprintf("%s.%d.%s.tmp", path, os.Getpid(), hex.EncodeToString(b[:])), nil
}

// WorstCaseHold is the longest a single healthy critical section can hold the
// directory lock: the bounded wait for another process's flock, plus the
// bounded run of the option's verb inside it.
//
// Exported so the layers above can size their own deadlines against the real
// numbers instead of a copied constant that drifts. internal/ipc asserts its
// attention mutation timeout exceeds this, which is what makes "a queued
// resolve behind a slow-but-healthy one still succeeds" a checked claim rather
// than an intention.
func WorstCaseHold() time.Duration { return flockTimeout + verbTimeout }
