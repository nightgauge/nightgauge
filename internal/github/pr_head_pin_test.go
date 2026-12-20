package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	pinnedHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	pushedHead = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// pinFake is a GitHub whose PR head can move between any two calls. Like
// GitHub, it refuses a merge or enqueue whose expectedHeadOid is not the head.
type pinFake struct {
	t  *testing.T
	mu sync.Mutex
	// queue makes the base branch require a merge queue.
	queue       bool
	head        string
	checks      string
	state       string
	inQueue     bool
	statusFails bool
	// after runs once the named operation (status, source, enqueue) answered.
	after map[string]func(f *pinFake)
	// merged and enqueued hold the head each accepted write acted on.
	merged, enqueued []string
	expected         []string
	dequeues         int
	reads            int
}

func newPinFake(t *testing.T, queue bool) *pinFake {
	return &pinFake{t: t, queue: queue, head: pinnedHead, checks: "SUCCESS", state: "OPEN", after: map[string]func(*pinFake){}}
}

func (f *pinFake) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	var in struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, err
	}
	reply := func(body string) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Request: req,
			Header: http.Header{"Content-Type": []string{"application/json"}},
			Body:   io.NopCloser(strings.NewReader(body))}, nil
	}
	refused := `{"errors":[{"message":"Head branch was modified. Review and try the merge again."}]}`
	op := ""
	defer func() {
		if fn := f.after[op]; fn != nil {
			fn(f)
		}
	}()
	switch q := in.Query; {
	case strings.Contains(q, "dequeuePullRequest"):
		f.dequeues++
		f.inQueue = false
		return reply(`{"data":{"dequeuePullRequest":{"mergeQueueEntry":null}}}`)
	case strings.Contains(q, "enqueuePullRequest"):
		op = "enqueue"
		want, _ := in.Variables["head"].(string)
		f.expected = append(f.expected, want)
		if want != "" && want != f.head {
			return reply(refused)
		}
		f.enqueued = append(f.enqueued, f.head)
		f.inQueue = true
		return reply(`{"data":{"enqueuePullRequest":{"mergeQueueEntry":{"state":"QUEUED","position":1}}}}`)
	case strings.Contains(q, "mergePullRequest"):
		input, _ := in.Variables["input"].(map[string]any)
		want, _ := input["expectedHeadOid"].(string)
		f.expected = append(f.expected, want)
		if want != "" && want != f.head {
			return reply(refused)
		}
		f.merged = append(f.merged, f.head)
		f.state = "MERGED"
		return reply(`{"data":{"mergePullRequest":{"pullRequest":{"mergeCommit":{"oid":"merge1"}}}}}`)
	case strings.Contains(q, "prSquashSource"):
		op = "source"
		return reply(fmt.Sprintf(`{"data":{"node":{"number":7,"title":"bump x","headRefName":"dependabot/x","headRefOid":%q,`+
			`"baseRepository":{"id":"R_1","name":"r","owner":{"login":"o"}},`+
			`"commits":{"nodes":[{"commit":{"oid":%q,"message":"bump x","tree":{"oid":"t1"},"parents":{"nodes":[{"oid":"p1"}]}}}]}}}}`,
			f.head, f.head))
	case strings.Contains(q, "isMergeQueueEnabled"):
		op = "status"
		f.reads++
		if f.statusFails {
			return reply(`{"errors":[{"message":"not readable"}]}`)
		}
		entry := "null"
		if f.inQueue {
			entry = `{"state":"QUEUED","position":1,"headCommit":null}`
		}
		return reply(fmt.Sprintf(`{"data":{"node":{"id":"PR_7","number":7,"state":%q,"baseRefName":"main",`+
			`"isMergeQueueEnabled":%t,"isInMergeQueue":%t,"mergeable":"MERGEABLE","mergeStateStatus":"CLEAN","headRefOid":%q,`+
			`"commits":{"nodes":[{"commit":{"statusCheckRollup":{"state":%q}}}]},"mergeCommit":null,"mergeQueueEntry":%s}}}`,
			f.state, f.queue, f.inQueue, f.head, f.checks, entry))
	default:
		f.t.Errorf("unexpected query: %s", q)
		return reply(`{"errors":[{"message":"unexpected"}]}`)
	}
}

func (f *pinFake) service() *PRService {
	s := NewPRService(NewClientWithHTTPClient(&http.Client{Transport: f}))
	s.QueueWait = MergeQueueWaitOptions{
		Timeout: 2 * time.Second, PollInterval: time.Millisecond,
		ReadyTimeout: 2 * time.Second, ReadyPollInterval: time.Millisecond,
		CheckSquashDefaults: func(context.Context) (bool, error) { return true, nil },
	}
	return s
}

func push(f *pinFake) { f.head = pushedHead }

// A commit pushed between the check read and the merge is never merged, on the
// direct path and on the queue path, wherever in the merge it lands (#3477).
func TestMergePRAtHeadRefusesAHeadPushedAfterTheRead(t *testing.T) {
	for _, c := range []struct {
		name  string
		queue bool
		setup func(f *pinFake)
		moved bool // refused by the client's own head check
	}{
		{"direct: pushed before the status read", false, push, true},
		{"direct: pushed before the squash source read", false, func(f *pinFake) { f.after["status"] = push }, true},
		{"direct: pushed before the mutation", false, func(f *pinFake) { f.after["source"] = push }, false},
		{"queue: pushed before the status read", true, push, true},
		{"queue: pushed while waiting for readiness", true, func(f *pinFake) {
			f.checks = "PENDING"
			f.after["status"] = func(f *pinFake) { f.checks = "SUCCESS"; push(f) }
		}, true},
		{"queue: pushed before the enqueue", true, func(f *pinFake) { f.after["status"] = push }, false},
		{"queue: already queued at another head", true, func(f *pinFake) { f.inQueue = true; push(f) }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newPinFake(t, c.queue)
			c.setup(f)
			_, err := f.service().MergePRAtHead(context.Background(), "PR_7", "SQUASH", pinnedHead)
			if err == nil {
				t.Fatal("merged a head nobody read")
			}
			if c.moved && !errors.Is(err, ErrHeadMoved) {
				t.Errorf("err = %v, want ErrHeadMoved", err)
			}
			if !c.moved && (!strings.Contains(err.Error(), "Head branch was modified") || len(f.expected) != 1 || f.expected[0] != pinnedHead) {
				t.Errorf("err = %v expected = %v, want GitHub's refusal of the pinned head", err, f.expected)
			}
			if len(f.merged)+len(f.enqueued) != 0 {
				t.Errorf("merged %v enqueued %v, want neither", f.merged, f.enqueued)
			}
		})
	}
}

// A queued entry whose head moved is held and dequeued.
func TestMergePRAtHeadDequeuesAQueuedHeadThatMoved(t *testing.T) {
	f := newPinFake(t, true)
	f.after["enqueue"] = push
	_, err := f.service().MergePRAtHead(context.Background(), "PR_7", "SQUASH", pinnedHead)
	var held *MergeQueueError
	if !errors.As(err, &held) || held.Kind != MergeQueueHeld || !errors.Is(err, ErrHeadMoved) {
		t.Fatalf("err = %v, want a held entry for a moved head", err)
	}
	if f.dequeues != 1 {
		t.Errorf("dequeues = %d, want 1", f.dequeues)
	}
}

// A merge that landed on another head is not reported as this one's.
func TestMergePRAtHeadDoesNotClaimAnotherHeadsMerge(t *testing.T) {
	f := newPinFake(t, true)
	f.after["enqueue"] = func(f *pinFake) { push(f); f.inQueue = false; f.state = "MERGED" }
	if _, err := f.service().MergePRAtHead(context.Background(), "PR_7", "SQUASH", pinnedHead); !errors.Is(err, ErrHeadMoved) {
		t.Fatalf("err = %v, want ErrHeadMoved", err)
	}
}

func TestMergePRAtHeadMergesTheHeadThatWasRead(t *testing.T) {
	direct := newPinFake(t, false)
	if sha, err := direct.service().MergePRAtHead(context.Background(), "PR_7", "SQUASH", pinnedHead); err != nil || sha != "merge1" {
		t.Fatalf("direct = %q, %v", sha, err)
	}
	if len(direct.expected) != 1 || direct.expected[0] != pinnedHead {
		t.Errorf("mergePullRequest expectedHeadOid = %v, want %s", direct.expected, pinnedHead)
	}

	queued := newPinFake(t, true)
	queued.after["enqueue"] = func(f *pinFake) { f.inQueue = false; f.state = "MERGED" }
	if _, err := queued.service().MergePRAtHead(context.Background(), "PR_7", "SQUASH", pinnedHead); err != nil {
		t.Fatalf("queue: %v", err)
	}
	if len(queued.expected) != 1 || queued.expected[0] != pinnedHead {
		t.Errorf("enqueuePullRequest expectedHeadOid = %v, want %s", queued.expected, pinnedHead)
	}
}

func TestMergePRAtHeadRefusesWhenItCannotPin(t *testing.T) {
	f := newPinFake(t, false)
	if _, err := f.service().MergePRAtHead(context.Background(), "PR_7", "SQUASH", ""); err == nil {
		t.Error("merged with no head to pin")
	}
	f.statusFails = true
	if _, err := f.service().MergePRAtHead(context.Background(), "PR_7", "SQUASH", pinnedHead); err == nil {
		t.Error("merged on an unreadable head")
	}
	if len(f.merged) != 0 {
		t.Errorf("merged %v", f.merged)
	}
}

// MergePRWithStrategy, the unpinned path, sends no expected head.
func TestMergePRWithStrategyPinsNothing(t *testing.T) {
	f := newPinFake(t, false)
	if _, err := f.service().MergePRWithStrategy(context.Background(), "PR_7", "SQUASH"); err != nil {
		t.Fatal(err)
	}
	if len(f.expected) != 1 || f.expected[0] != "" {
		t.Errorf("expectedHeadOid = %v, want none", f.expected)
	}
}

// BEHAVIOURAL RED-PROOF: never take the lock and parallel direct merges race;
// take it before the queue branch and enqueues wait for each other.
func TestDirectMergeLockIsTakenOnlyWithoutAQueue(t *testing.T) {
	for _, queue := range []bool{false, true} {
		f := newPinFake(t, queue)
		if queue {
			f.after["enqueue"] = func(f *pinFake) { f.state = "MERGED" }
		}
		s := f.service()
		var locked, unlocked []string
		s.DirectMergeLock = func(base string) func() {
			locked = append(locked, base)
			return func() { unlocked = append(unlocked, base) }
		}
		if _, err := s.MergePRAtHead(context.Background(), "PR_7", "SQUASH", pinnedHead); err != nil {
			t.Fatalf("queue=%v: %v", queue, err)
		}
		if want := map[bool]int{false: 1, true: 0}[queue]; len(locked) != want || len(unlocked) != want {
			t.Errorf("queue=%v: locked %v unlocked %v", queue, locked, unlocked)
		}
	}
}
