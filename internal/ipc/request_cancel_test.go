package ipc

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// cancelOutput is a goroutine-safe writer the tests can read while handlers run.
type cancelOutput struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *cancelOutput) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *cancelOutput) responses(t *testing.T) map[int]Response {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[int]Response{}
	for _, line := range strings.Split(strings.TrimSpace(b.buf.String()), "\n") {
		if line == "" {
			continue
		}
		var r Response
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("unparseable output line %q: %v", line, err)
		}
		out[r.ID] = r
	}
	return out
}

func newCancelTestServer() (*Server, *cancelOutput) {
	out := &cancelOutput{}
	s := &Server{writer: out, methods: map[string]Handler{}}
	s.methods[methodIpcCancel] = s.handleIpcCancel
	return s, out
}

func inflightCount(s *Server) int {
	s.inflightMu.Lock()
	defer s.inflightMu.Unlock()
	return len(s.inflight)
}

const cancelTestTimeout = 5 * time.Second

func cancelWaitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(cancelTestTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func cancelReq(id, target int) Request {
	return Request{ID: id, Method: methodIpcCancel, Params: json.RawMessage(`{"id":` + strconv.Itoa(target) + `}`)}
}

// An ipc.cancel stops the matching handler's context and suppresses its
// response, while the cancel itself is answered with a null result.
func TestIpcCancel_InflightRequestIsCancelledAndSilent(t *testing.T) {
	s, out := newCancelTestServer()
	started := make(chan struct{})
	returned := make(chan error, 1)
	s.methods["test.block"] = func(ctx context.Context, _ json.RawMessage) (interface{}, error) {
		close(started)
		<-ctx.Done()
		returned <- ctx.Err()
		return "late result", nil
	}
	ctx := context.Background()

	s.dispatch(ctx, Request{ID: 7, Method: "test.block"})
	<-started
	s.dispatch(ctx, cancelReq(8, 7))

	select {
	case err := <-returned:
		if err == nil {
			t.Fatal("handler context was not cancelled")
		}
	case <-time.After(cancelTestTimeout):
		t.Fatal("handler did not return after ipc.cancel")
	}
	cancelWaitFor(t, "registry to drain", func() bool { return inflightCount(s) == 0 })
	cancelWaitFor(t, "cancel response", func() bool { _, ok := out.responses(t)[8]; return ok })

	resp := out.responses(t)
	if r, ok := resp[7]; ok {
		t.Fatalf("cancelled request 7 still wrote a response: %+v", r)
	}
	if r := resp[8]; r.Error != nil || r.Result != nil {
		t.Fatalf("ipc.cancel response = %+v, want null result and no error", r)
	}
}

// A cancel naming an unknown or already-completed id is a successful no-op.
func TestIpcCancel_UnknownAndCompletedIDsAreNoOps(t *testing.T) {
	s, out := newCancelTestServer()
	s.methods["test.quick"] = func(context.Context, json.RawMessage) (interface{}, error) {
		return "ok", nil
	}
	ctx := context.Background()

	s.dispatch(ctx, Request{ID: 1, Method: "test.quick"})
	cancelWaitFor(t, "quick response", func() bool { _, ok := out.responses(t)[1]; return ok })
	cancelWaitFor(t, "registry to drain", func() bool { return inflightCount(s) == 0 })

	s.dispatch(ctx, cancelReq(2, 1))   // completed id
	s.dispatch(ctx, cancelReq(3, 999)) // unknown id
	cancelWaitFor(t, "cancel responses", func() bool {
		r := out.responses(t)
		_, a := r[2]
		_, b := r[3]
		return a && b
	})

	resp := out.responses(t)
	if resp[1].Result != "ok" {
		t.Fatalf("completed request response = %+v, want result ok", resp[1])
	}
	for _, id := range []int{2, 3} {
		if r := resp[id]; r.Error != nil || r.Result != nil {
			t.Fatalf("ipc.cancel %d response = %+v, want null result and no error", id, r)
		}
	}
	if n := inflightCount(s); n != 0 {
		t.Fatalf("registry holds %d entries after handlers returned", n)
	}
}

// A shutdown (parent context cancelled) is not a client cancel: the handler's
// response is still written.
func TestIpcCancel_ParentCancelStillResponds(t *testing.T) {
	s, out := newCancelTestServer()
	started := make(chan struct{})
	s.methods["test.block"] = func(ctx context.Context, _ json.RawMessage) (interface{}, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.dispatch(ctx, Request{ID: 4, Method: "test.block"})
	<-started
	cancel()
	cancelWaitFor(t, "shutdown response", func() bool { _, ok := out.responses(t)[4]; return ok })
	if r := out.responses(t)[4]; r.Error == nil {
		t.Fatalf("response = %+v, want an error response", r)
	}
}

// A finished request releasing its id must not remove a newer in-flight entry
// that reuses the same id (backend restart): the newer one stays cancellable.
func TestIpcCancel_ReusedIDReleaseKeepsNewerEntry(t *testing.T) {
	s, out := newCancelTestServer()
	secondStarted := make(chan struct{})
	secondDone := make(chan struct{})
	s.methods["test.block"] = func(ctx context.Context, _ json.RawMessage) (interface{}, error) {
		close(secondStarted)
		<-ctx.Done()
		close(secondDone)
		return "second", nil
	}
	ctx := context.Background()
	// The first request with id 5: tracked, then finished after the reuse.
	_, releaseFirst := s.trackRequest(ctx, Request{ID: 5, Method: "test.block"})
	s.dispatch(ctx, Request{ID: 5, Method: "test.block"}) // overwrites the entry
	<-secondStarted
	releaseFirst() // the stale release must leave the newer entry in place
	if n := inflightCount(s); n != 1 {
		t.Fatalf("stale release removed the newer entry: registry holds %d", n)
	}
	s.dispatch(ctx, cancelReq(6, 5))
	select {
	case <-secondDone:
	case <-time.After(cancelTestTimeout):
		t.Fatal("newer request with the reused id was not cancelled")
	}
	cancelWaitFor(t, "cancel response", func() bool { _, ok := out.responses(t)[6]; return ok })
	cancelWaitFor(t, "registry to drain", func() bool { return inflightCount(s) == 0 })
	if r, ok := out.responses(t)[5]; ok {
		t.Fatalf("cancelled request 5 still wrote a response: %+v", r)
	}
}

// A handler that panics after being cancelled writes no panic error either.
func TestIpcCancel_PanicAfterCancelIsSilent(t *testing.T) {
	s, out := newCancelTestServer()
	started := make(chan struct{})
	s.methods["test.panic"] = func(ctx context.Context, _ json.RawMessage) (interface{}, error) {
		close(started)
		<-ctx.Done()
		panic("after cancel")
	}
	ctx := context.Background()
	s.dispatch(ctx, Request{ID: 9, Method: "test.panic"})
	<-started
	s.dispatch(ctx, cancelReq(10, 9))
	cancelWaitFor(t, "registry to drain", func() bool { return inflightCount(s) == 0 })
	cancelWaitFor(t, "cancel response", func() bool { _, ok := out.responses(t)[10]; return ok })
	if r, ok := out.responses(t)[9]; ok {
		t.Fatalf("cancelled panicking request wrote an error: %+v", r)
	}
}

// A socket caller cannot reach ipc.cancel: socket ids are their own space, so
// a cancel arriving there must leave the stdio request with that id running.
func TestIpcCancel_SocketTransportCannotCancelStdioRequest(t *testing.T) {
	s, out := newCancelTestServer()
	started := make(chan struct{})
	release := make(chan struct{})
	s.methods["test.block"] = func(ctx context.Context, _ json.RawMessage) (interface{}, error) {
		close(started)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return "done", nil
		}
	}
	ctx := context.Background()
	s.dispatch(ctx, Request{ID: 7, Method: "test.block"})
	<-started

	var sock strings.Builder
	s.handleRequestOnWriter(ctx, cancelReq(7, 7), nopFlusher{&sock})
	var sresp Response
	if err := json.Unmarshal([]byte(strings.TrimSpace(sock.String())), &sresp); err != nil {
		t.Fatalf("socket response: %v (%q)", err, sock.String())
	}
	if sresp.Error == nil || sresp.Error.Code != ErrMethodNotFound {
		t.Fatalf("socket ipc.cancel = %+v, want method-not-found", sresp)
	}

	close(release)
	cancelWaitFor(t, "stdio response", func() bool { _, ok := out.responses(t)[7]; return ok })
	if r := out.responses(t)[7]; r.Error != nil || r.Result != "done" {
		t.Fatalf("stdio request 7 = %+v, want result \"done\"", r)
	}
}
