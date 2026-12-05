package attention

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// validRequest builds a well-formed request for tests (noop option, so it needs
// no live executor). id is filled by the caller.
func validRequest(id, key string) DecisionRequest {
	return DecisionRequest{
		ID:             id,
		IdempotencyKey: key,
		Kind:           KindChoose,
		Severity:       SeverityBlockingRun,
		Title:          "test request",
		Body:           "why",
		Producer:       "test",
		Context:        Context{Repo: "octocat/acme", Issue: 7},
		Options: []Option{
			{ID: "go", Label: "Go", Verb: VerbNoop},
			{ID: "leave", Label: "Leave", Verb: VerbNoop},
		},
		DefaultAction: "leave",
		ExpiresAt:     time.Now().UTC().Add(time.Hour).Format(tsLayout),
	}
}

func mustID(t *testing.T) string {
	t.Helper()
	id, err := NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}
	return id
}

func TestRaiseRejectsIdentitylessRecords(t *testing.T) {
	s := newTestStore(t)
	cases := map[string]func(r *DecisionRequest){
		"empty id":              func(r *DecisionRequest) { r.ID = "" },
		"bad id":                func(r *DecisionRequest) { r.ID = "not-a-dr-id" },
		"empty idempotency_key": func(r *DecisionRequest) { r.IdempotencyKey = "" },
		"empty producer":        func(r *DecisionRequest) { r.Producer = "" },
		"bad kind":              func(r *DecisionRequest) { r.Kind = "nonsense" },
		"bad severity":          func(r *DecisionRequest) { r.Severity = "nonsense" },
		"unregistered verb":     func(r *DecisionRequest) { r.Options[0].Verb = "rm -rf" },
		"bad default_action":    func(r *DecisionRequest) { r.DefaultAction = "no-such-option" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			req := validRequest(mustID(t), "k:"+name)
			mutate(&req)
			if _, _, err := s.Raise(req); err == nil {
				t.Fatalf("expected Raise to reject %s, got nil error", name)
			}
		})
	}
}

func TestRaiseAndGet(t *testing.T) {
	s := newTestStore(t)
	id := mustID(t)
	if _, _, err := s.Raise(validRequest(id, "cond:1")); err != nil {
		t.Fatalf("Raise: %v", err)
	}
	got, found, err := s.Get(id)
	if err != nil || !found {
		t.Fatalf("Get(%s): found=%v err=%v", id, found, err)
	}
	if got.SchemaVersion != SchemaVersion {
		t.Errorf("schema_version = %d, want %d", got.SchemaVersion, SchemaVersion)
	}
	if got.Lifecycle.State != StateOpen {
		t.Errorf("state = %q, want open", got.Lifecycle.State)
	}
	if got.CreatedAt == "" {
		t.Error("created_at not defaulted")
	}
}

func TestRaiseDedupsOnIdempotencyKey(t *testing.T) {
	s := newTestStore(t)
	first := mustID(t)
	if _, _, err := s.Raise(validRequest(first, "same-cond")); err != nil {
		t.Fatalf("Raise 1: %v", err)
	}
	// A second raise for the same condition (different id) must UPDATE in place,
	// not spawn a duplicate.
	second := validRequest(mustID(t), "same-cond")
	second.Title = "updated title"
	_, returnedID, err := s.Raise(second)
	if err != nil {
		t.Fatalf("Raise 2: %v", err)
	}
	if returnedID != first {
		t.Errorf("dedup returned id %q, want the existing %q", returnedID, first)
	}
	open, err := s.List(ListFilter{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(open) != 1 {
		t.Fatalf("expected 1 open request after dedup, got %d", len(open))
	}
	if open[0].Title != "updated title" {
		t.Errorf("update-in-place lost the new title: %q", open[0].Title)
	}
}

// standingRaise builds a well-formed STANDING request for the Raise path — the
// shape the scheduler's re-evaluated producers emit (#108).
func standingRaise(id, key, fingerprint string) DecisionRequest {
	r := validRequest(id, key)
	r.Standing = true
	r.Fingerprint = fingerprint
	return r
}

func TestRaiseRejectsAStandingRequestWithNoFingerprint(t *testing.T) {
	s := newTestStore(t)
	r := standingRaise(mustID(t), "cond", "")
	if _, _, err := s.Raise(r); err == nil {
		t.Fatal("a standing request with no fingerprint must be rejected at the boundary")
	}
}

// TestReRaisingAnExpiredKeyRevivesTheSameRecord is the #108 regression. A
// condition that outlives its own TTL is the definition of a standing
// condition; before the fix each re-raise took the create path and minted a new
// id, so the card count tracked the number of TTL windows rather than the
// number of distinct problems.
func TestReRaisingAnExpiredKeyRevivesTheSameRecord(t *testing.T) {
	now := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	s := newTestStore(t).WithClock(func() time.Time { return now })

	// The producer re-detects the same condition, generating a fresh candidate
	// id every time — exactly as the fail-open raise path does.
	raise := func() string {
		t.Helper()
		r := standingRaise(mustID(t), "stuck-epic:octocat/acme#100", "stall:#101 ready but undispatched")
		r.ExpiresAt = now.Add(30 * time.Minute).Format(tsLayout)
		_, id, err := s.Raise(r)
		if err != nil {
			t.Fatalf("Raise: %v", err)
		}
		return id
	}

	first := raise()
	// Four TTL windows elapse with nobody looking. The condition never changes.
	for i := 0; i < 4; i++ {
		now = now.Add(31 * time.Minute)
		n, err := s.SweepExpired(context.Background(), NoopExecutor{})
		if err != nil {
			t.Fatalf("SweepExpired: %v", err)
		}
		if n != 1 {
			t.Fatalf("window %d: expired %d requests, want 1", i, n)
		}
		if got := raise(); got != first {
			t.Fatalf("window %d: re-raise minted id %q, want the existing %q", i, got, first)
		}
	}

	all, err := s.List(ListFilter{IncludeTerminal: true})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(all) != 1 {
		t.Fatalf("one condition across five TTL windows materialized %d records, want exactly 1", len(all))
	}
	if all[0].Lifecycle.State != StateOpen {
		t.Errorf("state = %q, want open — a revived record is a live card", all[0].Lifecycle.State)
	}
	if all[0].Lifecycle.Expired != nil {
		t.Error("a revived record still carries the expiry audit of the window it outlived")
	}
}

// TestRaiseIntoAStoreThatAlreadyAccumulatedDuplicates covers the state the bug
// left behind: four expired records under one key, written before the fix. The
// next raise must fold into the newest and add nothing, so an affected store
// stops growing without a migration.
func TestRaiseIntoAStoreThatAlreadyAccumulatedDuplicates(t *testing.T) {
	s := newTestStore(t)
	var ids []string
	for i := 0; i < 4; i++ {
		r := standingRaise(mustID(t), "stuck-epic:octocat/acme#100", "stall:#101")
		r.SchemaVersion = SchemaVersion
		r.CreatedAt = fmt.Sprintf("2026-07-2%dT00:00:00Z", 1+i)
		r.ExpiresAt = fmt.Sprintf("2026-07-2%dT00:30:00Z", 1+i)
		r.Lifecycle = Lifecycle{State: StateExpired, Expired: &ExpiredRecord{
			At: fmt.Sprintf("2026-07-2%dT00:30:00Z", 1+i), Applied: ExpireNoop,
		}}
		path, err := s.pathFor(r.ID)
		if err != nil {
			t.Fatalf("pathFor: %v", err)
		}
		if err := s.writeMaterializedLocked(path, &r); err != nil {
			t.Fatalf("seed record %d: %v", i, err)
		}
		ids = append(ids, r.ID)
	}

	_, id, err := s.Raise(standingRaise(mustID(t), "stuck-epic:octocat/acme#100", "stall:#101"))
	if err != nil {
		t.Fatalf("Raise: %v", err)
	}
	if got := len(mustList(t, s, ListFilter{IncludeTerminal: true})); got != 4 {
		t.Fatalf("an already-duplicated store grew to %d records, want 4", got)
	}
	if id != ids[3] {
		t.Errorf("revived %q, want the most recently expired record %q", id, ids[3])
	}
	if got := len(mustList(t, s, ListFilter{})); got != 1 {
		t.Errorf("%d open cards for one condition, want 1", got)
	}
}

// TestRaiseRefreshesAStandingConditionWithoutReAlerting pins the §M rule on the
// Raise path: prose moves on every observation, so only a moved fingerprint is
// a genuine change worth interrupting an operator for.
func TestRaiseRefreshesAStandingConditionWithoutReAlerting(t *testing.T) {
	s := newTestStore(t)
	raise := func(title, fingerprint string) {
		t.Helper()
		r := standingRaise(mustID(t), "cond", fingerprint)
		r.Title = title
		if _, _, err := s.Raise(r); err != nil {
			t.Fatalf("Raise: %v", err)
		}
	}
	raise("epic stalled — 12m", "stall:#101 ready but undispatched")
	for i := 0; i < 5; i++ {
		raise(fmt.Sprintf("epic stalled — %dm", 13+i), "stall:#101 ready but undispatched")
	}

	entries, err := s.ReadJournal()
	if err != nil {
		t.Fatalf("ReadJournal: %v", err)
	}
	alerts := 0
	for _, e := range entries {
		if e.ShouldNotify() {
			alerts++
		}
	}
	if alerts != 1 {
		t.Errorf("six observations of one unchanged condition alerted %d times, want 1", alerts)
	}

	// A second sub-issue blocking the epic IS a change, and does alert.
	raise("epic stalled", "stall:#101 ready but undispatched; #102 blocked by #101")
	entries, _ = s.ReadJournal()
	alerts = 0
	for _, e := range entries {
		if e.ShouldNotify() {
			alerts++
		}
	}
	if alerts != 2 {
		t.Errorf("a moved fingerprint must alert: got %d alerts, want 2", alerts)
	}
}

// TestRaiseDoesNotHandBackAConditionAHumanJustResolved — dismissing a card for
// a condition that is still true must not return it on the next cycle.
func TestRaiseDoesNotHandBackAConditionAHumanJustResolved(t *testing.T) {
	s := newTestStore(t)
	_, id, err := s.Raise(standingRaise(mustID(t), "cond", "fp:1"))
	if err != nil {
		t.Fatalf("Raise: %v", err)
	}
	if _, err := s.Resolve(context.Background(), id, "leave", "octocat", "", "", &spyExecutor{}); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if _, got, err := s.Raise(standingRaise(mustID(t), "cond", "fp:1")); err != nil || got != id {
		t.Fatalf("re-raise after resolve returned (%q, %v), want the resolved id %q and no new card", got, err, id)
	}
	if open := mustList(t, s, ListFilter{}); len(open) != 0 {
		t.Fatalf("a resolved condition that has not changed must stay resolved, got %d open", len(open))
	}
	// The condition itself changing is news. The resolution stays on the record
	// that earned it — a decision is a closed chapter — and the new condition
	// gets its own card, matching what a repo sweep does with the same facts.
	if _, _, err := s.Raise(standingRaise(mustID(t), "cond", "fp:2")); err != nil {
		t.Fatalf("Raise after change: %v", err)
	}
	open := mustList(t, s, ListFilter{})
	if len(open) != 1 {
		t.Fatalf("a changed condition must be carded: got %d open", len(open))
	}
	if open[0].ID == id {
		t.Error("the resolved record was reopened; a human's resolution must stay auditable on its own record")
	}
	if resolved, _, _ := s.Get(id); resolved.Lifecycle.State != StateResolved {
		t.Errorf("prior record state = %q, want resolved", resolved.Lifecycle.State)
	}
}

// TestAutoResolveUnobservedRetractsOnlyTheProducersOwnUnseenConditions covers
// the retraction half of standing semantics for the run-loop producers: a
// condition that stopped being true clears its card, and nothing else moves.
func TestAutoResolveUnobservedRetractsOnlyTheProducersOwnUnseenConditions(t *testing.T) {
	s := newTestStore(t)
	mk := func(key, producer string, standing bool) string {
		t.Helper()
		r := standingRaise(mustID(t), key, "fp")
		r.Producer = producer
		r.Standing = standing
		if !standing {
			r.Fingerprint = ""
		}
		_, id, err := s.Raise(r)
		if err != nil {
			t.Fatalf("Raise %s: %v", key, err)
		}
		return id
	}
	stillTrue := mk("p:a", "watchdog-stuck-epic", true)
	cleared := mk("p:b", "watchdog-stuck-epic", true)
	otherProducer := mk("q:a", "owner-action-handoff", true)
	event := mk("p:event", "watchdog-stuck-epic", false)

	n, err := s.AutoResolveUnobserved("watchdog-stuck-epic", []string{"p:a"})
	if err != nil {
		t.Fatalf("AutoResolveUnobserved: %v", err)
	}
	if n != 1 {
		t.Fatalf("retracted %d cards, want 1", n)
	}
	got, _, _ := s.Get(cleared)
	if got.Lifecycle.State != StateAutoResolved {
		t.Errorf("cleared card state = %q, want auto_resolved", got.Lifecycle.State)
	}
	if got.Lifecycle.AutoResolved == nil || got.Lifecycle.AutoResolved.Reason != ReasonConditionCleared {
		t.Error("a retraction must be auditable as a system withdrawal, not a human decision")
	}
	for _, survivor := range []string{stillTrue, otherProducer, event} {
		r, _, _ := s.Get(survivor)
		if r.Lifecycle.State.IsTerminal() {
			t.Errorf("request %s was retracted; only the producer's own unobserved standing cards may be", survivor)
		}
	}

	if _, err := s.AutoResolveUnobserved("", nil); err == nil {
		t.Error("auto-resolve without a producer scope must be rejected — it would retract the whole inbox")
	}
}

// TestAutoResolveKeyRetractsOnlyTheTargetedKey covers the scoped counterpart
// to AutoResolveUnobserved (#177): a producer whose trigger site only ever
// observes ONE key per invocation must retract exactly that key, leaving
// every other open card from the same producer untouched — the mistake
// AutoResolveUnobserved would make if misused for this shape of producer,
// since an empty/partial observed set would read as "nothing else is true".
func TestAutoResolveKeyRetractsOnlyTheTargetedKey(t *testing.T) {
	s := newTestStore(t)
	mk := func(key, producer string, standing bool) string {
		t.Helper()
		r := standingRaise(mustID(t), key, "fp")
		r.Producer = producer
		r.Standing = standing
		if !standing {
			r.Fingerprint = ""
		}
		_, id, err := s.Raise(r)
		if err != nil {
			t.Fatalf("Raise %s: %v", key, err)
		}
		return id
	}
	target := mk("unverified-deliverable-streak:octocat/acme:unit", "unverified-deliverable-streak", true)
	otherKey := mk("unverified-deliverable-streak:octocat/acme:e2e", "unverified-deliverable-streak", true)
	otherProducer := mk("watchdog-stuck-epic:octocat/acme#1", "watchdog-stuck-epic", true)

	resolved, err := s.AutoResolveKey("unverified-deliverable-streak", "unverified-deliverable-streak:octocat/acme:unit")
	if err != nil {
		t.Fatalf("AutoResolveKey: %v", err)
	}
	if !resolved {
		t.Fatal("AutoResolveKey reported no resolution for an open standing key")
	}

	got, _, _ := s.Get(target)
	if got.Lifecycle.State != StateAutoResolved {
		t.Errorf("targeted card state = %q, want auto_resolved", got.Lifecycle.State)
	}
	if got.Lifecycle.AutoResolved == nil || got.Lifecycle.AutoResolved.Reason != ReasonConditionCleared {
		t.Error("a retraction must be auditable as a system withdrawal, not a human decision")
	}
	for _, survivor := range []string{otherKey, otherProducer} {
		r, _, _ := s.Get(survivor)
		if r.Lifecycle.State.IsTerminal() {
			t.Errorf("request %s was retracted; only the exact targeted key may be", survivor)
		}
	}

	// Resolving again (or resolving a key that never existed) is a no-op, not
	// an error — the caller cannot distinguish "already clear" from "never
	// raised" and should not need to.
	resolved, err = s.AutoResolveKey("unverified-deliverable-streak", "unverified-deliverable-streak:octocat/acme:unit")
	if err != nil {
		t.Fatalf("AutoResolveKey (already resolved): %v", err)
	}
	if resolved {
		t.Error("AutoResolveKey reported resolving an already-terminal card")
	}

	if _, err := s.AutoResolveKey("", "some-key"); err == nil {
		t.Error("auto-resolve without a producer scope must be rejected")
	}
	if _, err := s.AutoResolveKey("unverified-deliverable-streak", ""); err == nil {
		t.Error("auto-resolve without an idempotency_key must be rejected")
	}
}

func mustList(t *testing.T, s *Store, f ListFilter) []DecisionRequest {
	t.Helper()
	out, err := s.List(f)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	return out
}

// spyExecutor counts verb executions and records the last option.
type spyExecutor struct {
	count atomic.Int64
	last  atomic.Value // string
	err   error
}

func (e *spyExecutor) ExecuteVerb(_ context.Context, _ *DecisionRequest, opt Option) error {
	e.count.Add(1)
	e.last.Store(opt.ID)
	return e.err
}

func TestResolveIsIdempotentAndExecutesOnce(t *testing.T) {
	s := newTestStore(t)
	id := mustID(t)
	if _, _, err := s.Raise(validRequest(id, "cond")); err != nil {
		t.Fatalf("Raise: %v", err)
	}
	exec := &spyExecutor{}
	res, err := s.Resolve(context.Background(), id, "go", "octocat", "", "done", exec)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.AlreadyResolved {
		t.Error("first resolve reported AlreadyResolved")
	}
	// Replayed resolve is a safe no-op and must NOT re-execute the verb.
	res2, err := s.Resolve(context.Background(), id, "go", "octocat", "", "", exec)
	if err != nil {
		t.Fatalf("Resolve replay: %v", err)
	}
	if !res2.AlreadyResolved {
		t.Error("replay did not report AlreadyResolved")
	}
	if got := exec.count.Load(); got != 1 {
		t.Errorf("verb executed %d times, want exactly 1", got)
	}
	got, _, _ := s.Get(id)
	if got.Lifecycle.State != StateResolved {
		t.Errorf("state = %q, want resolved", got.Lifecycle.State)
	}
	if got.Lifecycle.Resolved == nil || got.Lifecycle.Resolved.OptionID != "go" {
		t.Error("resolved audit record missing/incorrect")
	}
}

func TestResolveRejectsUnknownOption(t *testing.T) {
	s := newTestStore(t)
	id := mustID(t)
	if _, _, err := s.Raise(validRequest(id, "cond")); err != nil {
		t.Fatalf("Raise: %v", err)
	}
	if _, err := s.Resolve(context.Background(), id, "no-such-option", "octocat", "", "", &spyExecutor{}); err == nil {
		t.Fatal("expected rejection of unknown option")
	}
	// The request must remain open — a rejected resolve does not transition.
	got, _, _ := s.Get(id)
	if got.Lifecycle.State != StateOpen {
		t.Errorf("state = %q after rejected resolve, want open", got.Lifecycle.State)
	}
}

func TestResolveLeavesRequestUntouchedWhenVerbFails(t *testing.T) {
	s := newTestStore(t)
	id := mustID(t)
	if _, _, err := s.Raise(validRequest(id, "cond")); err != nil {
		t.Fatalf("Raise: %v", err)
	}
	exec := &spyExecutor{err: &VerbExecutionError{Verb: "go", Retryable: true, Err: fmt.Errorf("no daemon reachable")}}
	if _, err := s.Resolve(context.Background(), id, "go", "octocat", "", "", exec); err == nil {
		t.Fatal("expected Resolve to return an error when the verb fails")
	}
	if got := exec.count.Load(); got != 1 {
		t.Errorf("verb executed %d times, want exactly 1", got)
	}
	got, _, err := s.Get(id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Lifecycle.State != StateOpen {
		t.Errorf("state = %q after failed verb, want open", got.Lifecycle.State)
	}
	if got.Lifecycle.Resolved != nil {
		t.Error("resolved record set despite failed verb")
	}
	entries, err := s.ReadJournal()
	if err != nil {
		t.Fatalf("ReadJournal: %v", err)
	}
	for _, e := range entries {
		if e.Action == ActionResolved {
			t.Errorf("journal contains ActionResolved despite failed verb: %+v", e)
		}
	}
}

func TestAcknowledgeIsNonBlocking(t *testing.T) {
	s := newTestStore(t)
	id := mustID(t)
	if _, _, err := s.Raise(validRequest(id, "cond")); err != nil {
		t.Fatalf("Raise: %v", err)
	}
	if _, err := s.Acknowledge(context.Background(), id, "octocat"); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	got, _, _ := s.Get(id)
	if got.Lifecycle.State != StateAcknowledged {
		t.Fatalf("state = %q, want acknowledged", got.Lifecycle.State)
	}
	// A resolve still works after acknowledge.
	if _, err := s.Resolve(context.Background(), id, "leave", "octocat", "", "", &spyExecutor{}); err != nil {
		t.Fatalf("Resolve after ack: %v", err)
	}
	got, _, _ = s.Get(id)
	if got.Lifecycle.State != StateResolved {
		t.Errorf("state = %q, want resolved", got.Lifecycle.State)
	}
}

func TestExpirySweepAppliesDefault(t *testing.T) {
	s := newTestStore(t)
	// One request already past expiry, one still valid.
	expired := validRequest(mustID(t), "stale")
	expired.ExpiresAt = time.Now().UTC().Add(-time.Minute).Format(tsLayout)
	if _, _, err := s.Raise(expired); err != nil {
		t.Fatalf("Raise expired: %v", err)
	}
	fresh := validRequest(mustID(t), "fresh")
	if _, _, err := s.Raise(fresh); err != nil {
		t.Fatalf("Raise fresh: %v", err)
	}
	n, err := s.SweepExpired(context.Background(), NoopExecutor{})
	if err != nil {
		t.Fatalf("SweepExpired: %v", err)
	}
	if n != 1 {
		t.Fatalf("swept %d, want 1", n)
	}
	got, _, _ := s.Get(expired.ID)
	if got.Lifecycle.State != StateExpired {
		t.Errorf("state = %q, want expired", got.Lifecycle.State)
	}
	if got.Lifecycle.Expired == nil || got.Lifecycle.Expired.Applied != "leave" {
		t.Error("expiry audit record missing/incorrect applied default")
	}
	// Sweep is idempotent — a second sweep expires nothing.
	if n2, _ := s.SweepExpired(context.Background(), NoopExecutor{}); n2 != 0 {
		t.Errorf("second sweep expired %d, want 0", n2)
	}
}

// TestExpirySweepRecordsVerbFailure guards #1450: SweepExpired's default_action
// verb runs after the expiry transition is already committed (see the doc
// comment on SweepExpired), so a verb failure has nowhere else to surface. It
// must not be discarded — the returned error must reflect it, and a durable
// journal record must name the request.
func TestExpirySweepRecordsVerbFailure(t *testing.T) {
	s := newTestStore(t)
	req := validRequest(mustID(t), "stale-verb")
	req.ExpiresAt = time.Now().UTC().Add(-time.Minute).Format(tsLayout)
	if _, _, err := s.Raise(req); err != nil {
		t.Fatalf("Raise: %v", err)
	}

	sentinel := errors.New("no daemon reachable")
	exec := verbFunc(func(context.Context, *DecisionRequest, Option) error {
		return sentinel
	})
	n, err := s.SweepExpired(context.Background(), exec)
	if n != 1 {
		t.Fatalf("swept %d, want 1", n)
	}
	if err == nil {
		t.Fatal("SweepExpired returned a nil error despite the default_action verb failing")
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("SweepExpired error = %v, want it to wrap the verb's sentinel error", err)
	}

	// The request itself is still expired — a verb failure changes reporting,
	// not the expired-count/state semantics (AC: unchanged).
	got, _, err := s.Get(req.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Lifecycle.State != StateExpired {
		t.Errorf("state = %q, want expired even though the verb failed", got.Lifecycle.State)
	}

	entries, rerr := s.ReadJournal()
	if rerr != nil {
		t.Fatalf("ReadJournal: %v", rerr)
	}
	var sawFailure bool
	for _, e := range entries {
		if e.ID != req.ID {
			continue
		}
		if e.Action != ActionExpired && strings.Contains(e.Error, sentinel.Error()) {
			sawFailure = true
		}
	}
	if !sawFailure {
		t.Fatalf("journal has no discoverable trace of the verb failure for %s: %+v", req.ID, entries)
	}
}

func TestListOrdersBySeverityThenNewest(t *testing.T) {
	s := newTestStore(t)
	mk := func(sev Severity, key string) {
		r := validRequest(mustID(t), key)
		r.Severity = sev
		if _, _, err := s.Raise(r); err != nil {
			t.Fatalf("Raise: %v", err)
		}
		time.Sleep(2 * time.Millisecond) // distinct created_at
	}
	mk(SeverityFYI, "a")
	mk(SeverityBlockingFleet, "b")
	mk(SeverityBlockingRun, "c")
	list, err := s.List(ListFilter{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("got %d, want 3", len(list))
	}
	want := []Severity{SeverityBlockingFleet, SeverityBlockingRun, SeverityFYI}
	for i, w := range want {
		if list[i].Severity != w {
			t.Errorf("position %d severity = %q, want %q", i, list[i].Severity, w)
		}
	}
}

func TestJournalRecordsEveryTransition(t *testing.T) {
	s := newTestStore(t)
	id := mustID(t)
	if _, _, err := s.Raise(validRequest(id, "cond")); err != nil {
		t.Fatalf("Raise: %v", err)
	}
	if _, err := s.Acknowledge(context.Background(), id, "octocat"); err != nil {
		t.Fatalf("Acknowledge: %v", err)
	}
	if _, err := s.Resolve(context.Background(), id, "go", "octocat", "", "", &spyExecutor{}); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	entries, err := s.ReadJournal()
	if err != nil {
		t.Fatalf("ReadJournal: %v", err)
	}
	var actions []string
	for _, e := range entries {
		actions = append(actions, e.Action)
	}
	want := []string{ActionCreated, ActionAcknowledged, ActionResolved}
	if len(actions) != len(want) {
		t.Fatalf("journal actions = %v, want %v", actions, want)
	}
	for i, a := range want {
		if actions[i] != a {
			t.Errorf("journal[%d] = %q, want %q", i, actions[i], a)
		}
	}
}

// TestConcurrentProducersAndResolvesNoTear stresses the single-writer
// serialization: many goroutines raise distinct conditions and resolve the same
// request concurrently. Run under -race. Invariants: every materialized file
// parses (no tear), and a given request's verb executes exactly once despite
// many concurrent resolvers.
func TestConcurrentProducersAndResolvesNoTear(t *testing.T) {
	s := newTestStore(t)

	// Pre-create one request that many goroutines will race to resolve.
	hot := mustID(t)
	if _, _, err := s.Raise(validRequest(hot, "hot")); err != nil {
		t.Fatalf("Raise hot: %v", err)
	}
	exec := &spyExecutor{}

	const producers = 40
	const resolvers = 20
	var wg sync.WaitGroup

	for i := 0; i < producers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("dr_%016x-cafe-7000-8000-000000000000", i)
			_, _, _ = s.Raise(validRequest(id, fmt.Sprintf("cond-%d", i)))
		}(i)
	}
	for i := 0; i < resolvers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = s.Resolve(context.Background(), hot, "go", "octocat", "", "", exec)
		}()
	}
	wg.Wait()

	// Every open request (including the ones just raised) must parse cleanly.
	all, err := s.List(ListFilter{IncludeTerminal: true})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(all) != producers+1 {
		t.Fatalf("got %d requests, want %d (no tear / no dup)", len(all), producers+1)
	}
	// The hot request resolved exactly once — CAS makes every other resolver a
	// no-op, so the verb ran a single time.
	if got := exec.count.Load(); got != 1 {
		t.Errorf("hot verb executed %d times, want exactly 1", got)
	}
}

// TestRaiseOutcomesCoverAllFourValues restores the coverage the #305 round-2
// fixup dropped. Round 1 exercised all four `RaiseOutcome` values through the
// IPC verb; making every raiseable producer event-shaped (correctly) made
// `refreshed` and `suppressed` unreachable from there, and the test went with
// it — leaving `OutcomeRefreshed` and `OutcomeSuppressed` asserted nowhere in
// the tree while `raiseThrough`, the only non-test caller of Raise, discards
// the outcome entirely. A swapped mapping in the standing branch would have
// passed CI.
//
// The standing producers that actually exercise that branch — stuck-epic,
// architecture-approval, the unverified-deliverable streak — are modelled here
// by a standing request whose fingerprint moves (or does not).
func TestRaiseOutcomesCoverAllFourValues(t *testing.T) {
	s := newTestStore(t)
	const key = "standing:octocat/acme#7"

	standing := func(fingerprint string) DecisionRequest {
		r := validRequest(mustID(t), key)
		r.Standing = true
		r.Fingerprint = fingerprint
		return r
	}

	// created — no live record for the key.
	outcome, firstID, err := s.Raise(standing("blockers:a,b"))
	if err != nil {
		t.Fatalf("Raise: %v", err)
	}
	if outcome != OutcomeCreated {
		t.Fatalf("first raise = %q, want %q", outcome, OutcomeCreated)
	}

	// refreshed — the SAME standing condition re-observed. Deliberately silent:
	// content is refreshed, the operator is not re-alerted.
	outcome, id, err := s.Raise(standing("blockers:a,b"))
	if err != nil {
		t.Fatalf("Raise: %v", err)
	}
	if outcome != OutcomeRefreshed {
		t.Errorf("re-observation of an unchanged standing condition = %q, want %q", outcome, OutcomeRefreshed)
	}
	if id != firstID {
		t.Errorf("refreshed id = %q, want the open card's id %q", id, firstID)
	}

	// updated — the condition itself moved, so the card re-alerts.
	outcome, id, err = s.Raise(standing("blockers:a,b,c"))
	if err != nil {
		t.Fatalf("Raise: %v", err)
	}
	if outcome != OutcomeUpdated {
		t.Errorf("moved standing condition = %q, want %q", outcome, OutcomeUpdated)
	}
	if id != firstID {
		t.Errorf("updated id = %q, want the open card's id %q", id, firstID)
	}

	// suppressed — a human resolved THIS EXACT standing condition (ADR-015 §M),
	// so re-observing it writes nothing and hands back the resolved record's id.
	if _, err := s.Resolve(context.Background(), firstID, "leave", "octocat", "", "", nil); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	outcome, id, err = s.Raise(standing("blockers:a,b,c"))
	if err != nil {
		t.Fatalf("Raise: %v", err)
	}
	if outcome != OutcomeSuppressed {
		t.Errorf("re-raise of a resolved standing condition = %q, want %q", outcome, OutcomeSuppressed)
	}
	if id != firstID {
		t.Errorf("suppressed id = %q, want the resolved record's id %q", id, firstID)
	}

	// And the four values are four DISTINCT strings — a surface that renders
	// them differently depends on that.
	seen := map[RaiseOutcome]bool{}
	for _, o := range []RaiseOutcome{OutcomeCreated, OutcomeUpdated, OutcomeRefreshed, OutcomeSuppressed} {
		if seen[o] {
			t.Errorf("RaiseOutcome %q is not distinct", o)
		}
		seen[o] = true
	}
}

// #1582: within a band the inbox orders by condition onset — the instant the
// row's age is measured from — not by when a sweep stored the card.
func TestListOrdersWithinABandByConditionOnset(t *testing.T) {
	s := newTestStore(t)
	old := validRequest(mustID(t), "old-condition")
	old.OnsetAt = time.Now().UTC().Add(-10 * time.Hour).Format(time.RFC3339)
	if _, _, err := s.Raise(old); err != nil {
		t.Fatalf("Raise: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	recent := validRequest(mustID(t), "recent-condition")
	recent.OnsetAt = time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	if _, _, err := s.Raise(recent); err != nil {
		t.Fatalf("Raise: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	// Stored last, so the newest created_at — but its onset is the oldest.
	oldest := validRequest(mustID(t), "oldest-condition")
	oldest.OnsetAt = time.Now().UTC().Add(-20 * time.Hour).Format(time.RFC3339)
	if _, _, err := s.Raise(oldest); err != nil {
		t.Fatalf("Raise: %v", err)
	}
	list, err := s.List(ListFilter{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	want := []string{"recent-condition", "old-condition", "oldest-condition"}
	for i, w := range want {
		if list[i].IdempotencyKey != w {
			t.Errorf("position %d = %q, want %q", i, list[i].IdempotencyKey, w)
		}
	}
}

func TestRaiseNormalisesOnsetAndDropsImpossibleOnes(t *testing.T) {
	s := newTestStore(t)
	cases := map[string]struct {
		onset string
		want  func(created string) string
	}{
		"utc normalised": {
			onset: "2020-01-02T03:04:05+02:00",
			want:  func(string) string { return "2020-01-02T01:04:05Z" },
		},
		"garbage dropped": {onset: "yesterday", want: func(string) string { return "" }},
		"future dropped": {
			onset: time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			want:  func(string) string { return "" },
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := validRequest(mustID(t), "onset-"+name)
			r.OnsetAt = tc.onset
			_, id, err := s.Raise(r)
			if err != nil {
				t.Fatalf("Raise: %v", err)
			}
			got, ok, err := s.Get(id)
			if err != nil || !ok {
				t.Fatalf("Get = %v, %v", ok, err)
			}
			if got.OnsetAt != tc.want(got.CreatedAt) {
				t.Errorf("onset_at = %q, want %q", got.OnsetAt, tc.want(got.CreatedAt))
			}
		})
	}
}

type queuingExec struct{}

func (queuingExec) ExecuteVerb(context.Context, *DecisionRequest, Option) error {
	return &VerbQueuedError{Repo: "o/app", Issue: 12, PR: 7}
}

// #3353: a queued verb leaves the card open; a background failure is recorded
// on the card and in the journal, and a terminal card is left alone.
func TestQueuedVerbThenRecordVerbFailure(t *testing.T) {
	s := newTestStore(t)
	id := mustID(t)
	if _, _, err := s.Raise(validRequest(id, "cond:q")); err != nil {
		t.Fatalf("Raise: %v", err)
	}
	var queued *VerbQueuedError
	if _, err := s.Resolve(context.Background(), id, "go", "tester", "", "", queuingExec{}); !errors.As(err, &queued) {
		t.Fatalf("Resolve err = %v, want *VerbQueuedError", err)
	}
	if got, _, _ := s.Get(id); got.Lifecycle.State != StateOpen {
		t.Fatalf("queued resolve transitioned the card to %q", got.Lifecycle.State)
	}
	if err := s.RecordVerbFailure(context.Background(), id, "go", "post-merge re-run", "main checks could not be read"); err != nil {
		t.Fatalf("RecordVerbFailure: %v", err)
	}
	got, _, _ := s.Get(id)
	if got.Lifecycle.State != StateOpen || got.Context.Blocker != "post-merge re-run: main checks could not be read" {
		t.Fatalf("card = %q / blocker %q", got.Lifecycle.State, got.Context.Blocker)
	}
	entries, err := s.ReadJournal()
	if err != nil {
		t.Fatalf("ReadJournal: %v", err)
	}
	found := false
	for _, e := range entries {
		if e.Action == ActionVerbFailed && e.ID == id && e.Error == "main checks could not be read" {
			found = true
		}
	}
	if !found {
		t.Fatal("no verb_failed journal entry")
	}
	if _, err := s.Resolve(context.Background(), id, "go", "tester", "", "", nil); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if err := s.RecordVerbFailure(context.Background(), id, "go", "x", "late"); err != nil {
		t.Fatalf("RecordVerbFailure on terminal: %v", err)
	}
	if got, _, _ := s.Get(id); got.Context.Blocker == "x: late" {
		t.Fatal("RecordVerbFailure rewrote a terminal card")
	}
}

// seedTerminal writes a card in the given terminal state, reached at at.
func seedTerminal(t *testing.T, s *Store, key, fp string, state State, at string) string {
	t.Helper()
	r := standingRaise(mustID(t), key, fp)
	r.SchemaVersion = SchemaVersion
	r.CreatedAt = "2026-01-01T00:00:00Z"
	r.ExpiresAt = "2026-01-01T00:30:00Z"
	switch state {
	case StateResolved:
		r.Lifecycle = Lifecycle{State: state, Resolved: &ResolvedRecord{Actor: "human:ops", At: at, OptionID: "go"}}
	case StateExpired:
		r.Lifecycle = Lifecycle{State: state, Expired: &ExpiredRecord{At: at, Applied: ExpireNoop}}
	case StateAutoResolved:
		r.Lifecycle = Lifecycle{State: state, AutoResolved: &AutoResolvedRecord{At: at, Reason: "cleared"}}
	}
	path, err := s.pathFor(r.ID)
	if err != nil {
		t.Fatalf("pathFor: %v", err)
	}
	if err := s.writeMaterializedLocked(path, &r); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return r.ID
}

func pruneStore(t *testing.T) (*Store, time.Time) {
	t.Helper()
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	return NewAt(t.TempDir()).WithClock(func() time.Time { return now }), now
}

// TestPruneTerminalRemovesOldTerminalCards (#3494, Part L).
func TestPruneTerminalRemovesOldTerminalCards(t *testing.T) {
	s, _ := pruneStore(t)
	old1, old2 := "2026-03-01T00:00:00Z", "2026-03-02T00:00:00Z"
	recent := "2026-05-25T00:00:00Z"
	goneResolved := seedTerminal(t, s, "k:r", "a", StateResolved, old1)
	keptResolved := seedTerminal(t, s, "k:r", "b", StateResolved, old2)
	goneExpired := seedTerminal(t, s, "k:e", "a", StateExpired, old1)
	keptExpired := seedTerminal(t, s, "k:e", "a", StateExpired, old2)
	goneAuto := seedTerminal(t, s, "k:a", "a", StateAutoResolved, old1)
	goneAuto2 := seedTerminal(t, s, "k:a", "a", StateAutoResolved, old2)
	keptRecent := seedTerminal(t, s, "k:n", "a", StateAutoResolved, recent)
	_, openID, err := s.Raise(validRequest(mustID(t), "k:open"))
	if err != nil {
		t.Fatalf("Raise: %v", err)
	}

	n, err := s.PruneTerminal(context.Background())
	if err != nil {
		t.Fatalf("PruneTerminal: %v", err)
	}
	if n != 4 {
		t.Errorf("pruned %d cards, want 4", n)
	}
	got := map[string]bool{}
	for _, r := range mustList(t, s, ListFilter{IncludeTerminal: true}) {
		got[r.ID] = true
	}
	for _, id := range []string{keptResolved, keptExpired, keptRecent, openID} {
		if !got[id] {
			t.Errorf("card %s was pruned, want kept", id)
		}
	}
	for _, id := range []string{goneResolved, goneExpired, goneAuto, goneAuto2} {
		if got[id] {
			t.Errorf("card %s survived, want pruned", id)
		}
	}

	// #3903: each removed card, and only those, is ledgered for the backstop.
	raw, err := os.ReadFile(filepath.Join(s.dir, PruneLedgerName))
	if err != nil {
		t.Fatalf("read prune ledger: %v", err)
	}
	ledgered := map[string]int{}
	for _, line := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
		epoch, name, ok := strings.Cut(line, "\t")
		if !ok || epoch == "" || strings.Trim(epoch, "0123456789") != "" {
			t.Fatalf("malformed ledger line %q", line)
		}
		ledgered[name]++
	}
	cardName := func(id string) string {
		p, err := s.pathFor(id)
		if err != nil {
			t.Fatalf("pathFor: %v", err)
		}
		return filepath.Base(p)
	}
	for _, id := range []string{goneResolved, goneExpired, goneAuto, goneAuto2} {
		if ledgered[cardName(id)] != 1 {
			t.Errorf("pruned card %s ledgered %d times, want 1", id, ledgered[cardName(id)])
		}
	}
	if len(ledgered) != 4 {
		t.Errorf("ledger names %v, want exactly the 4 pruned cards", ledgered)
	}
}

// TestPruneTerminalPrunesWhenTheLedgerFails pins that a ledger write failure
// never stops the prune (#3903): the backstop is left red, not the store full.
func TestPruneTerminalPrunesWhenTheLedgerFails(t *testing.T) {
	s, _ := pruneStore(t)
	seedTerminal(t, s, "k:a", "a", StateAutoResolved, "2026-03-01T00:00:00Z")
	gone := seedTerminal(t, s, "k:a", "a", StateAutoResolved, "2026-03-02T00:00:00Z")
	if err := os.Mkdir(filepath.Join(s.dir, PruneLedgerName), 0o700); err != nil {
		t.Fatal(err)
	}
	n, err := s.PruneTerminal(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("PruneTerminal = %d, %v; want 2, nil", n, err)
	}
	for _, r := range mustList(t, s, ListFilter{IncludeTerminal: true}) {
		if r.ID == gone {
			t.Errorf("card %s survived a ledger failure", gone)
		}
	}
}

// TestPruneTerminalKeepsTheCardsARaiseReads pins that suppression and revival
// still work after pruning removed everything else.
func TestPruneTerminalKeepsTheCardsARaiseReads(t *testing.T) {
	s, _ := pruneStore(t)
	resolved := seedTerminal(t, s, "k:r", "fp", StateResolved, "2026-01-02T00:00:00Z")
	expired := seedTerminal(t, s, "k:e", "fp", StateExpired, "2026-01-02T00:00:00Z")
	if n, err := s.PruneTerminal(context.Background()); err != nil || n != 0 {
		t.Fatalf("PruneTerminal = %d, %v; want 0, nil", n, err)
	}
	out, id, err := s.Raise(standingRaise(mustID(t), "k:r", "fp"))
	if err != nil || out != OutcomeSuppressed || id != resolved {
		t.Errorf("re-raise of the resolved fingerprint = %q %q %v; want suppressed %s", out, id, err, resolved)
	}
	if _, id, err := s.Raise(standingRaise(mustID(t), "k:e", "fp")); err != nil || id != expired {
		t.Errorf("re-raise of the expired key = %q %v; want revived %s", id, err, expired)
	}
}

// The retention boundary: a card that ended exactly 30 days ago is kept.
func TestPruneTerminalRetentionBoundary(t *testing.T) {
	s, now := pruneStore(t)
	at := func(d time.Duration) string { return now.Add(-terminalCardRetention + d).Format(tsLayout) }
	inside := seedTerminal(t, s, "k:in", "a", StateAutoResolved, at(time.Second))
	edge := seedTerminal(t, s, "k:edge", "a", StateAutoResolved, at(0))
	past := seedTerminal(t, s, "k:past", "a", StateAutoResolved, at(-time.Second))
	if n, err := s.PruneTerminal(context.Background()); err != nil || n != 1 {
		t.Fatalf("PruneTerminal = %d, %v; want 1, nil", n, err)
	}
	for id, want := range map[string]bool{inside: true, edge: true, past: false} {
		if _, ok, _ := s.Get(id); ok != want {
			t.Errorf("card %s present = %v, want %v", id, ok, want)
		}
	}
	if n, _ := s.PruneTerminal(context.Background()); n != 0 {
		t.Errorf("a second prune removed %d, want 0", n)
	}
}

func TestPruneTerminalKeepsAnUndatableCard(t *testing.T) {
	s, _ := pruneStore(t)
	seedTerminal(t, s, "k:x", "a", StateAutoResolved, "2026-01-01T00:00:00Z")
	bad := seedTerminal(t, s, "k:x", "a", StateAutoResolved, "not a time")
	if n, err := s.PruneTerminal(context.Background()); err != nil || n != 1 {
		t.Fatalf("PruneTerminal = %d, %v; want the datable card pruned", n, err)
	}
	if _, ok, _ := s.Get(bad); !ok {
		t.Error("a card with no parsable terminal time was pruned")
	}
}

func TestPruneTerminalReportsAStoreError(t *testing.T) {
	s := NewAt("relative")
	if _, err := s.PruneTerminal(context.Background()); err == nil || err != s.Err() {
		t.Fatalf("PruneTerminal on an errored store = %v, want %v", err, s.Err())
	}
}
