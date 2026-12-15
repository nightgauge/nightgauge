package platform

// POST /v1/analytics/events contract.
//
// The platform route takes ONE event per request:
//
//	{"eventType": "<1-255 chars>", "metadata": {...optional...}}
//
// answers 201 {"id": "<uuid>"} (or 202 with no body for a discarded account)
// and 422 for any other shape. The daemon used to post the generated
// AnalyticsIngestRequest batch shape ({run_id, issue_number, events: [...]}),
// which has no eventType and so drew a 422 every time; it also counted only a
// 200 as success, so even a valid request would have been re-buffered. Every
// refused batch went back into the buffer and was replayed on each 30-second
// flush tick for the life of the daemon. These tests pin the request body,
// the success statuses and the no-replay rule for permanent refusals.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// analyticsEventCreated answers like the platform route does on success.
func analyticsEventCreated(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write([]byte(`{"id":"00000000-0000-4000-8000-000000000001"}`))
}

// analyticsValidationError is the platform's 422 body for a body with no
// eventType — byte-for-byte what the route returns for the retired batch shape.
const analyticsValidationError = `{"code":"VALIDATION_ERROR","message":"Invalid input","fields":[{"expected":"string","code":"invalid_type","path":["eventType"],"message":"Invalid input: expected string, received undefined"}]}`

// analyticsRecorder is a stand-in for the route that records each body and
// answers with the status the test chooses.
type analyticsRecorder struct {
	mu     sync.Mutex
	bodies [][]byte
	status atomic.Int32
}

func (r *analyticsRecorder) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost || req.URL.Path != "/v1/analytics/events" {
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			http.NotFound(w, req)
			return
		}
		if ct := req.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
		b, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.bodies = append(r.bodies, b)
		r.mu.Unlock()
		switch status := int(r.status.Load()); status {
		case http.StatusCreated:
			analyticsEventCreated(w)
		case http.StatusUnprocessableEntity:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(analyticsValidationError))
		default:
			w.WriteHeader(status)
		}
	})
}

func (r *analyticsRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.bodies)
}

func (r *analyticsRecorder) body(t *testing.T, i int) map[string]interface{} {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	var m map[string]interface{}
	if err := json.Unmarshal(r.bodies[i], &m); err != nil {
		t.Fatalf("body %d is not JSON: %v (%s)", i, err, r.bodies[i])
	}
	return m
}

func newAnalyticsHarness(t *testing.T, status int) (*AnalyticsService, *Client, *analyticsRecorder) {
	t.Helper()
	rec := &analyticsRecorder{}
	rec.status.Store(int32(status))
	srv := httptest.NewServer(rec.handler(t))
	t.Cleanup(srv.Close)
	c, err := NewClient(Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	c.setMode(ModeOnline)
	return NewAnalyticsService(c), c, rec
}

func TestAnalyticsIngest_SendsOneEventPerRequestInTheRouteShape(t *testing.T) {
	svc, _, rec := newAnalyticsHarness(t, http.StatusCreated)
	at := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	svc.Ingest(context.Background(), []AnalyticsEvent{
		{Type: "pipeline_execution_completed", Timestamp: at, Data: map[string]interface{}{"schema_version": 1, "outcome": "success"}},
		{Type: "pipeline_execution_started", Timestamp: at},
	})

	if rec.count() != 2 {
		t.Fatalf("requests = %d, want 2 (one per event)", rec.count())
	}
	first := rec.body(t, 0)
	if len(first) != 2 {
		t.Errorf("body keys = %v, want exactly eventType and metadata", first)
	}
	if first["eventType"] != "pipeline_execution_completed" {
		t.Errorf("eventType = %v, want pipeline_execution_completed", first["eventType"])
	}
	for _, retired := range []string{"events", "run_id", "issue_number", "type", "data"} {
		if _, ok := first[retired]; ok {
			t.Errorf("body carries %q; the route takes only eventType and metadata: %v", retired, first)
		}
	}
	meta, ok := first["metadata"].(map[string]interface{})
	if !ok {
		t.Fatalf("metadata = %T %v, want an object", first["metadata"], first["metadata"])
	}
	if meta["outcome"] != "success" || meta["schema_version"] != float64(1) {
		t.Errorf("metadata = %v, want the event data carried through", meta)
	}
	if meta["occurredAt"] != "2026-12-14T12:00:00Z" {
		t.Errorf("metadata.occurredAt = %v, want the event time", meta["occurredAt"])
	}
	if second := rec.body(t, 1); second["eventType"] != "pipeline_execution_started" {
		t.Errorf("second eventType = %v", second["eventType"])
	}
	if svc.BufferedCount() != 0 {
		t.Errorf("buffered = %d after 201s, want 0", svc.BufferedCount())
	}
}

func TestAnalyticsIngest_KeepsAPayloadOccurredAt(t *testing.T) {
	svc, _, rec := newAnalyticsHarness(t, http.StatusCreated)
	data := map[string]interface{}{"occurredAt": "from-payload"}

	svc.Ingest(context.Background(), []AnalyticsEvent{{Type: "t", Timestamp: time.Now(), Data: data}})

	meta := rec.body(t, 0)["metadata"].(map[string]interface{})
	if meta["occurredAt"] != "from-payload" {
		t.Errorf("occurredAt = %v, want the payload's own value", meta["occurredAt"])
	}
	if len(data) != 1 {
		t.Errorf("caller's Data was mutated: %v", data)
	}
}

func TestAnalyticsIngest_AcceptedAndDiscardedIsSuccess(t *testing.T) {
	svc, _, rec := newAnalyticsHarness(t, http.StatusAccepted)

	svc.Ingest(context.Background(), []AnalyticsEvent{{Type: "t", Timestamp: time.Now()}})

	if rec.count() != 1 || svc.BufferedCount() != 0 {
		t.Errorf("requests %d buffered %d after a 202, want 1 and 0", rec.count(), svc.BufferedCount())
	}
}

func TestAnalyticsIngest_PermanentRefusalIsDroppedNotReplayed(t *testing.T) {
	svc, _, rec := newAnalyticsHarness(t, http.StatusUnprocessableEntity)

	svc.Ingest(context.Background(), []AnalyticsEvent{{Type: "t", Timestamp: time.Now()}})
	if svc.BufferedCount() != 0 {
		t.Fatalf("buffered = %d after a 422, want 0 (a contract refusal is not retryable)", svc.BufferedCount())
	}
	for i := 0; i < 3; i++ {
		svc.FlushBuffered(context.Background())
	}
	if rec.count() != 1 {
		t.Errorf("requests = %d after three flush ticks, want 1 (the refused event must not be replayed)", rec.count())
	}
}

func TestAnalyticsIngest_TransientFailureIsRetriedOnFlush(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusBadGateway} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			svc, _, rec := newAnalyticsHarness(t, status)

			svc.Ingest(context.Background(), []AnalyticsEvent{{Type: "t", Timestamp: time.Now()}})
			if svc.BufferedCount() != 1 {
				t.Fatalf("buffered = %d after %d, want 1", svc.BufferedCount(), status)
			}

			rec.status.Store(http.StatusCreated)
			if n := svc.FlushBuffered(context.Background()); n != 1 {
				t.Errorf("flushed = %d, want 1", n)
			}
			if svc.BufferedCount() != 0 || rec.count() != 2 {
				t.Errorf("buffered %d requests %d after recovery, want 0 and 2", svc.BufferedCount(), rec.count())
			}
		})
	}
}

func TestAnalyticsIngest_EmptyEventTypeIsNeverSent(t *testing.T) {
	svc, _, rec := newAnalyticsHarness(t, http.StatusCreated)

	svc.Ingest(context.Background(), []AnalyticsEvent{{Type: "", Timestamp: time.Now()}})
	svc.FlushBuffered(context.Background())

	if rec.count() != 0 || svc.BufferedCount() != 0 {
		t.Errorf("requests %d buffered %d for an empty event type, want 0 and 0", rec.count(), svc.BufferedCount())
	}
}

func TestAnalyticsIngest_OfflineBuffersEachEvent(t *testing.T) {
	svc, c, rec := newAnalyticsHarness(t, http.StatusCreated)
	c.setMode(ModeOffline)

	svc.Ingest(context.Background(), []AnalyticsEvent{{Type: "a", Timestamp: time.Now()}, {Type: "b", Timestamp: time.Now()}})
	if svc.BufferedCount() != 2 || rec.count() != 0 {
		t.Fatalf("offline: buffered %d requests %d, want 2 and 0", svc.BufferedCount(), rec.count())
	}

	c.setMode(ModeOnline)
	if n := svc.FlushBuffered(context.Background()); n != 2 {
		t.Errorf("flushed = %d, want 2", n)
	}
	if rec.body(t, 0)["eventType"] != "a" || rec.body(t, 1)["eventType"] != "b" {
		t.Errorf("flush order/shape wrong: %v, %v", rec.body(t, 0), rec.body(t, 1))
	}
}

// A platform that is down or rate-limiting must not be sent one request per
// buffered event on every flush tick: the first transient failure ends the
// flush, the rest stay buffered in order, and the next tick resumes.
func TestAnalyticsIngest_TransientFailureEndsTheFlush(t *testing.T) {
	svc, c, rec := newAnalyticsHarness(t, http.StatusCreated)
	c.setMode(ModeOffline)
	svc.Ingest(context.Background(), []AnalyticsEvent{
		{Type: "a", Timestamp: time.Now()}, {Type: "b", Timestamp: time.Now()}, {Type: "c", Timestamp: time.Now()}})
	c.setMode(ModeOnline)

	rec.status.Store(http.StatusServiceUnavailable)
	if n := svc.FlushBuffered(context.Background()); n != 0 {
		t.Errorf("flushed = %d during a 503, want 0", n)
	}
	if rec.count() != 1 || svc.BufferedCount() != 3 {
		t.Fatalf("during a 503: requests %d buffered %d, want 1 and 3", rec.count(), svc.BufferedCount())
	}

	rec.status.Store(http.StatusCreated)
	if n := svc.FlushBuffered(context.Background()); n != 3 {
		t.Errorf("flushed = %d after recovery, want 3", n)
	}
	for i, want := range []string{"a", "a", "b", "c"} {
		if got := rec.body(t, i)["eventType"]; got != want {
			t.Errorf("request %d eventType = %v, want %s (order kept)", i, got, want)
		}
	}
}

// The same holds inside one Ingest call with several events.
func TestAnalyticsIngest_TransientFailureBuffersTheRestOfTheCall(t *testing.T) {
	svc, _, rec := newAnalyticsHarness(t, http.StatusTooManyRequests)
	svc.Ingest(context.Background(), []AnalyticsEvent{
		{Type: "a", Timestamp: time.Now()}, {Type: "b", Timestamp: time.Now()}})
	if rec.count() != 1 || svc.BufferedCount() != 2 {
		t.Errorf("after a 429: requests %d buffered %d, want 1 and 2", rec.count(), svc.BufferedCount())
	}
}
