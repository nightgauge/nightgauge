package judgment

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type stubProvider struct {
	answer string
	err    error
	calls  int
	seen   string
}

func (p *stubProvider) Decide(_ context.Context, _ string, bounded string) ([]byte, error) {
	p.calls++
	p.seen = bounded
	return []byte(p.answer), p.err
}

type recordedActions struct {
	// noIssue makes FileDefect return no issue number.
	noIssue bool
	calls   []string
	err     error
}

func (a *recordedActions) ReleaseWithSteer(_ context.Context, e Event, steer string) error {
	a.calls = append(a.calls, "release:"+steer)
	return a.err
}
func (a *recordedActions) FileDefect(_ context.Context, e Event, d Defect, _ string) (int, error) {
	a.calls = append(a.calls, "file:"+d.Title)
	return a.filed(), a.err
}
func (a *recordedActions) filed() int {
	if a.noIssue {
		return 0
	}
	return 42
}

func (a *recordedActions) FoldDefect(_ context.Context, e Event, target int, note string) error {
	a.calls = append(a.calls, "fold:"+note)
	return a.err
}
func (a *recordedActions) RaiseOwnerCard(e Event, title, body string) {
	a.calls = append(a.calls, "card:"+title)
}

type memStore map[string][]byte

func (m memStore) Exists(e Event) (bool, error) { _, ok := m[e.Key()]; return ok, nil }
func (m memStore) Write(e Event, data []byte) error {
	m[e.Key()] = data
	return nil
}

var event = Event{Kind: EventUnclassifiedFailure, Repo: "octocat/acme", Issue: 7, Stage: "feature-dev",
	Detail: "exit status 1", Instance: "run-1"}

func TestBuildContextIsBoundedAndHasOnlyItsInputs(t *testing.T) {
	huge := strings.Repeat("x", 5*MaxContextBytes)
	got := BuildContext(event, []Record{{Name: "stage error", Text: huge}, {Name: "gate", Text: "verdict: fail"}},
		Issue{Title: "Add login", Body: huge})
	if len(got) > MaxContextBytes {
		t.Fatalf("context is %d bytes, cap %d", len(got), MaxContextBytes)
	}
	for _, want := range []string{"unclassified_failure", "octocat/acme", "verdict: fail", "Add login", "[truncated]"} {
		if !strings.Contains(got, want) {
			t.Errorf("context lacks %q", want)
		}
	}
	// The same inputs build the same context: nothing accumulates between calls.
	if again := BuildContext(event, []Record{{Name: "stage error", Text: huge}, {Name: "gate", Text: "verdict: fail"}},
		Issue{Title: "Add login", Body: huge}); again != got {
		t.Error("BuildContext is not a pure function of its inputs")
	}
}

func TestEachDecisionActsThroughItsCommand(t *testing.T) {
	cases := []struct {
		answer, wantCall, wantOutcome string
	}{
		{`{"decision":"release_with_steer","rationale":"r","steer":"use the v2 API"}`, "release:use the v2 API", OutcomeActed},
		{"```json\n" + `{"decision":"file_defect","rationale":"r","defect":{"title":"gate flakes","body":"b","type":"bug","priority":"high","size":"S"}}` + "\n```",
			"file:gate flakes", OutcomeActed},
		{`{"decision":"fold_defect","rationale":"r","fold_into":12,"note":"seen again"}`, "fold:seen again", OutcomeActed},
		{`{"decision":"leave_for_owner","rationale":"r","owner_question":"ship it?"}`, "card:Owner decision", OutcomeOwner},
	}
	for _, c := range cases {
		p := &stubProvider{answer: c.answer}
		a := &recordedActions{}
		store := memStore{}
		s := &Stage{Provider: p, Actions: a, Store: store}
		rec, err := s.Handle(context.Background(), event, nil, Issue{Title: "t"})
		if err != nil {
			t.Fatalf("%s: %v", c.wantCall, err)
		}
		if rec.Outcome != c.wantOutcome || len(a.calls) != 1 || !strings.HasPrefix(a.calls[0], c.wantCall) {
			t.Errorf("answer %s: outcome %s calls %v, want %s %s", c.answer, rec.Outcome, a.calls, c.wantOutcome, c.wantCall)
		}
		var written DecisionRecord
		if err := json.Unmarshal(store[event.Key()], &written); err != nil || written.Outcome != c.wantOutcome {
			t.Errorf("%s: written record %+v (%v)", c.wantCall, written, err)
		}
	}
}

func TestInvalidOrFailedAnswersBecomeOwnerCards(t *testing.T) {
	cases := map[string]struct {
		p   *stubProvider
		err error
	}{
		"prose":          {p: &stubProvider{answer: "I think we should retry"}},
		"unknown kind":   {p: &stubProvider{answer: `{"decision":"merge_it","rationale":"r"}`}},
		"steer missing":  {p: &stubProvider{answer: `{"decision":"release_with_steer","rationale":"r"}`}},
		"bad vocabulary": {p: &stubProvider{answer: `{"decision":"file_defect","rationale":"r","defect":{"title":"t","body":"b","type":"urgent","priority":"high","size":"S"}}`}},
		"action failed":  {p: &stubProvider{answer: `{"decision":"fold_defect","rationale":"r","fold_into":3,"note":"n"}`}, err: errors.New("404")},
	}
	for name, c := range cases {
		a := &recordedActions{err: c.err}
		s := &Stage{Provider: c.p, Actions: a, Store: memStore{}}
		rec, err := s.Handle(context.Background(), event, nil, Issue{})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		last := ""
		if len(a.calls) > 0 {
			last = a.calls[len(a.calls)-1]
		}
		if !strings.HasPrefix(last, "card:Judgment needed") || rec.Error == "" {
			t.Errorf("%s: outcome %s calls %v error %q, want an owner card and a recorded error", name, rec.Outcome, a.calls, rec.Error)
		}
		for _, call := range a.calls {
			if strings.HasPrefix(call, "release:") || strings.HasPrefix(call, "file:") {
				t.Errorf("%s: acted (%s) on an answer that did not validate", name, call)
			}
		}
	}
}

func TestOneDecisionPerEvent(t *testing.T) {
	p := &stubProvider{answer: `{"decision":"leave_for_owner","rationale":"r","owner_question":"q"}`}
	s := &Stage{Provider: p, Actions: &recordedActions{}, Store: memStore{}}
	if _, err := s.Handle(context.Background(), event, nil, Issue{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Handle(context.Background(), event, nil, Issue{}); !errors.Is(err, ErrAlreadyDecided) {
		t.Errorf("second Handle err = %v, want ErrAlreadyDecided", err)
	}
	if p.calls != 1 {
		t.Errorf("model calls = %d, want exactly 1 per event", p.calls)
	}
}

func TestPromptCarriesTheSchemaAndAsksForTheReplyOnly(t *testing.T) {
	got := Prompt("## Event\n\n{}")
	for _, want := range []string{"release_with_steer", "leave_for_owner", "Reply with only", "## Event"} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if strings.Contains(got, "output file") {
		t.Error("the prompt names an output file to a run with no tool to write one")
	}
}

func TestAFailedModelCallIsNotADecision(t *testing.T) {
	p := &stubProvider{err: errors.New("adapter timed out")}
	a := &recordedActions{}
	store := memStore{}
	s := &Stage{Provider: p, Actions: a, Store: store}
	if _, err := s.Handle(context.Background(), event, nil, Issue{}); err == nil {
		t.Fatal("a failed model call must return an error")
	}
	if len(a.calls) != 1 || !strings.HasPrefix(a.calls[0], "card:Judgment needed") {
		t.Errorf("calls = %v, want one owner card", a.calls)
	}
	if decided, _ := store.Exists(event); decided {
		t.Fatal("a failed model call wrote a decision record: the event could never be judged again")
	}
	// The next occurrence asks the model again.
	p.err = nil
	p.answer = `{"decision":"leave_for_owner","rationale":"r","owner_question":"q"}`
	if _, err := s.Handle(context.Background(), event, nil, Issue{}); err != nil {
		t.Fatalf("retry after a failed call: %v", err)
	}
}

// A seeded credential reaches neither the prompt, the record nor a card.
//
// BEHAVIOURAL RED-PROOF: drop the redaction on either side and it appears.
func TestACredentialCrossesNeitherSideOfTheModel(t *testing.T) {
	secret := "ghp_" + strings.Repeat("Z9y8", 9)
	e := Event{Kind: EventReviewCap, Repo: "octocat/acme", Issue: 7, Detail: "push failed with " + secret}
	prompt := BuildContext(e, []Record{{Name: "tail " + secret, Text: "token=" + secret}}, Issue{Title: secret, Body: secret})
	if strings.Contains(prompt, secret) {
		t.Fatal("the credential reached the prompt")
	}

	ans, err := json.Marshal(Answer{Decision: DecisionFileDefect, Rationale: "saw " + secret,
		Defect: &Defect{Title: "leak " + secret, Body: "it was " + secret, Type: "bug", Priority: "high", Size: "S"}})
	if err != nil {
		t.Fatal(err)
	}
	actions := &leakActions{}
	store := &leakStore{}
	s := &Stage{Provider: leakProvider(ans), Actions: actions, Store: store}
	rec, err := s.Handle(context.Background(), e, nil, Issue{})
	if err != nil {
		t.Fatal(err)
	}
	if rec.Outcome != OutcomeFailed {
		t.Fatalf("outcome = %s: a defect with no issue is not acted", rec.Outcome)
	}
	for name, text := range map[string]string{"record": store.written, "action": actions.seen, "card": actions.card} {
		if text == "" || strings.Contains(text, secret) {
			t.Errorf("%s = %q: want it written and free of the credential", name, text)
		}
	}
}

type leakProvider []byte

func (p leakProvider) Decide(context.Context, string, string) ([]byte, error) { return p, nil }

type leakStore struct{ written string }

func (s *leakStore) Exists(Event) (bool, error) { return false, nil }
func (s *leakStore) Write(_ Event, data []byte) error {
	s.written = string(data)
	return nil
}

type leakActions struct{ seen, card string }

func (a *leakActions) ReleaseWithSteer(context.Context, Event, string) error { return nil }
func (a *leakActions) FoldDefect(context.Context, Event, int, string) error  { return nil }
func (a *leakActions) FileDefect(_ context.Context, e Event, d Defect, why string) (int, error) {
	a.seen = e.Detail + d.Title + d.Body + why
	return 0, nil
}
func (a *leakActions) RaiseOwnerCard(_ Event, title, body string) { a.card = title + body }
