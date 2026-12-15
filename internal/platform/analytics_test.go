package platform

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAnalyticsService_Ingest_Online(t *testing.T) {
	var received bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/analytics/events" {
			received = true
			jsonResponse(w, map[string]interface{}{
				"accepted":     true,
				"events_count": 2,
			})
		}
	}))
	defer srv.Close()

	cfg := Config{BaseURL: srv.URL}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c.setMode(ModeOnline)

	svc := NewAnalyticsService(c)
	events := []AnalyticsEvent{
		{Type: "stage_start", Timestamp: time.Now()},
		{Type: "stage_complete", Timestamp: time.Now()},
	}

	svc.Ingest(context.Background(), "run-1", 42, events)

	if !received {
		t.Error("analytics not sent to server")
	}
	if svc.BufferedCount() != 0 {
		t.Errorf("buffer = %d, want 0", svc.BufferedCount())
	}
}

func TestAnalyticsService_Ingest_Offline_Buffers(t *testing.T) {
	cfg := Config{BaseURL: "http://unreachable:9999"}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}

	svc := NewAnalyticsService(c)
	events := []AnalyticsEvent{
		{Type: "stage_start", Timestamp: time.Now()},
	}

	svc.Ingest(context.Background(), "run-1", 42, events)

	if svc.BufferedCount() != 1 {
		t.Errorf("buffer = %d, want 1", svc.BufferedCount())
	}
}

func TestAnalyticsService_GetUsageSummary_Offline(t *testing.T) {
	cfg := Config{BaseURL: "http://unreachable:9999"}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}

	svc := NewAnalyticsService(c)
	summary, err := svc.GetUsageSummary(context.Background())
	if err != nil {
		t.Fatalf("GetUsageSummary offline: unexpected error: %v", err)
	}
	if summary.TotalRuns != 0 {
		t.Errorf("TotalRuns = %d, want 0", summary.TotalRuns)
	}
	if summary.TotalCostUsd != 0 {
		t.Errorf("TotalCostUsd = %f, want 0", summary.TotalCostUsd)
	}
}

func TestAnalyticsService_GetUsageSummary_Online(t *testing.T) {
	var gotRawQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/analytics/dashboard" {
			gotRawQuery = r.URL.RawQuery
			// Real platform DashboardSummary shape (period/quota/usage/team/
			// recentRuns) — NOT the prior fictional summary/by_model/by_stage.
			jsonResponse(w, map[string]interface{}{
				"period": map[string]interface{}{
					"start": "2026-06-01T00:00:00Z",
					"end":   "2026-06-28T00:00:00Z",
					"type":  "month",
				},
				"quota": map[string]interface{}{
					"runsUsedToday": 3,
					"runsLimit":     nil,
					"quotaPercent":  nil,
					"nextReset":     "2026-06-29T00:00:00Z",
				},
				"usage": map[string]interface{}{
					"tokenUsageThisPeriod":   150000,
					"pipelineRunsThisPeriod": 25,
				},
				"team":       map[string]interface{}{"activeMemberCount": 1},
				"recentRuns": []interface{}{},
			})
		}
	}))
	defer srv.Close()

	cfg := Config{BaseURL: srv.URL}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c.setMode(ModeOnline)

	svc := NewAnalyticsService(c)
	summary, err := svc.GetUsageSummary(context.Background())
	if err != nil {
		t.Fatalf("GetUsageSummary online: %v", err)
	}
	// Must use the platform's `range` query param (not the old, ignored `period`).
	if !strings.Contains(gotRawQuery, "range=7d") {
		t.Errorf("query = %q, want it to contain range=7d", gotRawQuery)
	}
	// Real data now flows from `usage` — the prior bug read a non-existent
	// `summary` object and always returned zeros.
	if summary.TotalRuns != 25 {
		t.Errorf("TotalRuns = %d, want 25 (usage.pipelineRunsThisPeriod)", summary.TotalRuns)
	}
	if summary.TotalTokens != 150000 {
		t.Errorf("TotalTokens = %d, want 150000 (usage.tokenUsageThisPeriod)", summary.TotalTokens)
	}
	if summary.Period != "month" {
		t.Errorf("Period = %q, want month (period.type)", summary.Period)
	}
	// Not provided by this license-key endpoint — must be a clean zero, not a
	// misread of some other field.
	if summary.SuccessRatePct != 0 || summary.TotalCostUsd != 0 {
		t.Errorf("SuccessRatePct/TotalCostUsd = %f/%f, want 0/0 (not on /dashboard)",
			summary.SuccessRatePct, summary.TotalCostUsd)
	}
}

func TestAnalyticsService_FlushBuffered(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		jsonResponse(w, map[string]interface{}{
			"accepted":     true,
			"events_count": 1,
		})
	}))
	defer srv.Close()

	cfg := Config{BaseURL: srv.URL}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}

	svc := NewAnalyticsService(c)

	// Buffer some events while offline
	c.setMode(ModeOffline)
	svc.Ingest(context.Background(), "run-1", 42, []AnalyticsEvent{{Type: "test", Timestamp: time.Now()}})
	svc.Ingest(context.Background(), "run-2", 43, []AnalyticsEvent{{Type: "test", Timestamp: time.Now()}})

	if svc.BufferedCount() != 2 {
		t.Fatalf("buffer = %d, want 2", svc.BufferedCount())
	}

	// Come online and flush
	c.setMode(ModeOnline)
	flushed := svc.FlushBuffered(context.Background())

	if flushed != 2 {
		t.Errorf("flushed = %d, want 2", flushed)
	}
	if svc.BufferedCount() != 0 {
		t.Errorf("buffer after flush = %d, want 0", svc.BufferedCount())
	}
}

func TestAnalyticsService_PushPipelineRun_Online(t *testing.T) {
	// Channel capture (not shared `received`/`requestBody` vars) — the
	// httptest handler runs on its own goroutine, and reading plain variables
	// after a fixed time.Sleep with no synchronization is a data race under
	// go test -race (Issue #354). A buffered channel gives the read a real
	// happens-before edge on the write.
	bodyCh := make(chan []byte, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/telemetry/pipeline-run" && r.Method == http.MethodPost {
			b := make([]byte, r.ContentLength)
			r.Body.Read(b)
			bodyCh <- b
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer srv.Close()

	cfg := Config{BaseURL: srv.URL}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c.setMode(ModeOnline)

	svc := NewAnalyticsService(c)

	// Create a test record using the V4 telemetry wire shape.
	completedAt := "2026-01-15T10:05:00Z"
	durationMs := int64(5000)
	run := ExecutionHistoryRunRecord{
		SchemaVersion: 4,
		IssueNumber:   42,
		Repo:          "nightgauge/nightgauge",
		StartedAt:     "2026-01-15T10:00:00Z",
		CompletedAt:   &completedAt,
		Outcome:       "complete",
		DurationMs:    &durationMs,
		Stages:        []ExecutionHistoryStageMetric{},
		Agents:        []any{},
		RoutingPath:   []string{"issue-pickup", "feature-planning", "feature-dev"},
	}

	svc.PushPipelineRun(context.Background(), run)

	var requestBody []byte
	select {
	case requestBody = <-bodyCh:
	case <-time.After(2 * time.Second):
		t.Fatal("PushPipelineRun: server did not receive request")
	}

	var decoded []ExecutionHistoryRunRecord
	if err := json.Unmarshal(requestBody, &decoded); err != nil {
		t.Fatalf("PushPipelineRun: could not decode request body as bare array (#261): %v", err)
	}
	if len(decoded) != 1 {
		t.Fatalf("expected 1 record in bare array, got %d", len(decoded))
	}
	if decoded[0].IssueNumber != 42 {
		t.Errorf("IssueNumber = %d, want 42", decoded[0].IssueNumber)
	}
}

func TestAnalyticsService_PushPipelineRun_Online_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/telemetry/pipeline-run" {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	cfg := Config{BaseURL: srv.URL}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c.setMode(ModeOnline)

	svc := NewAnalyticsService(c)
	run := ExecutionHistoryRunRecord{
		IssueNumber: 43,
		Repo:        "nightgauge/nightgauge",
		StartedAt:   "2026-01-15T10:00:00Z",
	}

	// Call synchronous helper directly to verify error return
	if err := svc.pushPipelineRunSync(context.Background(), run); err == nil {
		t.Error("pushPipelineRunSync: expected error on HTTP 500, got nil")
	}
}

func TestAnalyticsService_PushPipelineRun_Offline_Buffers(t *testing.T) {
	var requestCount int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	cfg := Config{BaseURL: srv.URL}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Client starts offline by default

	svc := NewAnalyticsService(c)
	run := ExecutionHistoryRunRecord{
		IssueNumber: 44,
		Repo:        "nightgauge/nightgauge",
		StartedAt:   "2026-01-15T10:00:00Z",
	}

	svc.PushPipelineRun(context.Background(), run)

	// Give the goroutine time to complete
	time.Sleep(50 * time.Millisecond)

	if requestCount != 0 {
		t.Errorf("PushPipelineRun offline: expected 0 HTTP requests, got %d", requestCount)
	}
	if svc.RunQueueCount() != 1 {
		t.Errorf("RunQueueCount = %d, want 1", svc.RunQueueCount())
	}
}

func TestAnalyticsService_EmitPipelineEvent_Online(t *testing.T) {
	// Channel capture instead of shared `received`/`requestBody` vars — see
	// TestAnalyticsService_PushPipelineRun_Online above (Issue #354).
	bodyCh := make(chan []byte, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/pipelines/events" && r.Method == http.MethodPost {
			b := make([]byte, r.ContentLength)
			r.Body.Read(b)
			bodyCh <- b
			w.WriteHeader(http.StatusCreated)
		}
	}))
	defer srv.Close()

	cfg := Config{BaseURL: srv.URL}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c.setMode(ModeOnline)

	svc := NewAnalyticsService(c)
	event := PipelineEvent{
		IssueNumber: 42,
		EventType:   "stage_started",
		Stage:       "feature-dev",
		Timestamp:   time.Now(),
	}

	svc.EmitPipelineEvent(context.Background(), event)

	var requestBody []byte
	select {
	case requestBody = <-bodyCh:
	case <-time.After(2 * time.Second):
		t.Fatal("EmitPipelineEvent: server did not receive request")
	}

	// The wire contract is the platform's camelCase shape, not the Go struct.
	var decoded map[string]interface{}
	if err := json.Unmarshal(requestBody, &decoded); err != nil {
		t.Fatalf("EmitPipelineEvent: could not decode request body: %v", err)
	}
	if decoded["type"] != "stage_started" {
		t.Errorf("type = %v, want stage_started", decoded["type"])
	}
	if decoded["issueNumber"] != float64(42) {
		t.Errorf("issueNumber = %v, want 42", decoded["issueNumber"])
	}
	if svc.EventQueueCount() != 0 {
		t.Errorf("EventQueueCount = %d, want 0", svc.EventQueueCount())
	}
}

func TestAnalyticsService_EmitPipelineEvent_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/pipelines/events" {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	cfg := Config{BaseURL: srv.URL}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c.setMode(ModeOnline)

	svc := NewAnalyticsService(c)
	event := PipelineEvent{
		IssueNumber: 43,
		EventType:   "stage_started",
		Stage:       "feature-dev",
		Timestamp:   time.Now(),
	}

	if err := svc.emitPipelineEventSync(context.Background(), event); err == nil {
		t.Error("emitPipelineEventSync: expected error on HTTP 500, got nil")
	}
}

func TestAnalyticsService_EmitPipelineEvent_Offline_Buffers(t *testing.T) {
	cfg := Config{BaseURL: "http://unreachable:9999"}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Client starts offline by default

	svc := NewAnalyticsService(c)
	event := PipelineEvent{
		IssueNumber: 44,
		EventType:   "stage_started",
		Stage:       "feature-dev",
		Timestamp:   time.Now(),
	}

	svc.EmitPipelineEvent(context.Background(), event)

	// Give the goroutine time to complete
	time.Sleep(50 * time.Millisecond)

	if svc.EventQueueCount() != 1 {
		t.Errorf("EventQueueCount = %d, want 1", svc.EventQueueCount())
	}
}

func TestBuildEventWire_StageStarted_CarriesRunContext(t *testing.T) {
	repo := "nightgauge/acmeapp"
	w := buildEventWire(PipelineEvent{
		EventType:   "stage_started",
		RunID:       "run-1",
		Stage:       "feature-planning",
		IssueNumber: 42,
		Repo:        repo,
		Origin:      "local_cli",
		Branch:      "feat/42-add-thing",
		Mode:        "maximum",
		Timestamp:   time.Now(),
	})
	if w["type"] != "stage_started" || w["runId"] != "run-1" {
		t.Fatalf("type/runId = %v/%v", w["type"], w["runId"])
	}
	if w["issueNumber"] != 42 || w["repo"] != repo || w["origin"] != "local_cli" {
		t.Errorf("run context = %v/%v/%v", w["issueNumber"], w["repo"], w["origin"])
	}
	if w["stage"] != "feature-planning" {
		t.Errorf("stage = %v", w["stage"])
	}
	// Branch + perf mode enrich the live 'running' row.
	if w["branch"] != "feat/42-add-thing" {
		t.Errorf("branch = %v, want feat/42-add-thing", w["branch"])
	}
	if w["mode"] != "maximum" {
		t.Errorf("mode = %v, want maximum", w["mode"])
	}
}

// TestBuildEventWire_StageStarted_OmitsEmptyBranchAndMode guards the first
// stage_started (issue-pickup), where the branch isn't resolved yet, and the
// case where the perf mode is unresolvable ('frontier' maps to ""). Empty
// values must be ABSENT from the wire (not sent as ""), so the platform's
// COALESCE enrichment doesn't clobber an already-known value and the dashboard
// never renders a bad mode badge.
func TestBuildEventWire_StageStarted_OmitsEmptyBranchAndMode(t *testing.T) {
	w := buildEventWire(PipelineEvent{
		EventType:   "stage_started",
		RunID:       "run-1",
		Stage:       "issue-pickup",
		IssueNumber: 42,
		Repo:        "nightgauge/acmeapp",
		Origin:      "local_cli",
		// Branch + Mode deliberately empty.
		Timestamp: time.Now(),
	})
	if _, ok := w["branch"]; ok {
		t.Errorf("branch key should be absent when empty, got %v", w["branch"])
	}
	if _, ok := w["mode"]; ok {
		t.Errorf("mode key should be absent when empty, got %v", w["mode"])
	}
}

// TestBuildEventWire_StageProgress_CarriesTokensCost guards the #233 live
// in-stage estimate: the stage_progress wire must carry the running token/cost
// snapshot so the run-detail view can show tokens/cost accruing mid-stage.
func TestBuildEventWire_StageProgress_CarriesTokensCost(t *testing.T) {
	w := buildEventWire(PipelineEvent{
		EventType:       "stage_progress",
		RunID:           "run-1",
		Stage:           "feature-dev",
		IssueNumber:     42,
		InputTokens:     1500,
		OutputTokens:    800,
		CacheReadTokens: 200,
		CostUsd:         0.42,
		Timestamp:       time.Now(),
	})
	if w == nil {
		t.Fatal("stage_progress is a platform event type — wire must not be nil")
	}
	if w["type"] != "stage_progress" || w["stage"] != "feature-dev" {
		t.Fatalf("type/stage = %v/%v", w["type"], w["stage"])
	}
	if w["inputTokens"] != 1500 || w["outputTokens"] != 800 || w["cacheReadTokens"] != 200 {
		t.Errorf("tokens = %v/%v/%v, want 1500/800/200", w["inputTokens"], w["outputTokens"], w["cacheReadTokens"])
	}
	if w["costUsd"] != 0.42 {
		t.Errorf("costUsd = %v, want 0.42", w["costUsd"])
	}
}

// TestBuildEventWire_StageCompleted_CarriesTokensCost guards the #233 enrichment
// of stage_completed: alongside durationMs, the authoritative final token/cost
// totals ride the wire so the platform reconciles the live estimate on
// completion.
func TestBuildEventWire_StageCompleted_CarriesTokensCost(t *testing.T) {
	w := buildEventWire(PipelineEvent{
		EventType:       "stage_completed",
		RunID:           "run-1",
		Stage:           "feature-dev",
		DurationMs:      4200,
		InputTokens:     12000,
		OutputTokens:    3400,
		CacheReadTokens: 900,
		CostUsd:         1.23,
		Timestamp:       time.Now(),
	})
	if w == nil {
		t.Fatal("stage_completed wire must not be nil")
	}
	if w["durationMs"] != 4200 {
		t.Errorf("durationMs = %v, want 4200", w["durationMs"])
	}
	if w["inputTokens"] != 12000 || w["outputTokens"] != 3400 || w["cacheReadTokens"] != 900 {
		t.Errorf("tokens = %v/%v/%v, want 12000/3400/900", w["inputTokens"], w["outputTokens"], w["cacheReadTokens"])
	}
	if w["costUsd"] != 1.23 {
		t.Errorf("costUsd = %v, want 1.23", w["costUsd"])
	}
}

// TestBuildEventWire_TimestampIsUTCZulu guards the live-verified regression
// where time.Time's default marshaling emitted a numeric timezone offset
// ("...-06:00"), which the platform's Zod z.string().datetime() rejects with a
// 400 ("Invalid ISO datetime"). Every event timestamp must be UTC with a
// trailing 'Z'. Uses a deliberately non-UTC input zone to prove normalisation.
func TestBuildEventWire_TimestampIsUTCZulu(t *testing.T) {
	mountain := time.FixedZone("MDT", -6*60*60)
	local := time.Date(2026, 6, 9, 20, 24, 28, 646000000, mountain)

	for _, et := range []string{"stage_started", "stage_completed", "stage_error", "pipeline_done"} {
		w := buildEventWire(PipelineEvent{
			EventType: et,
			RunID:     "run-1",
			Stage:     "issue-pickup",
			Timestamp: local,
		})
		ts, ok := w["timestamp"].(string)
		if !ok {
			t.Fatalf("%s: timestamp not a string: %T", et, w["timestamp"])
		}
		if !strings.HasSuffix(ts, "Z") {
			t.Errorf("%s: timestamp %q must end in Z (UTC), not a numeric offset", et, ts)
		}
		if strings.Contains(ts, "+") {
			t.Errorf("%s: timestamp %q must not carry a timezone offset", et, ts)
		}
		// Must parse as RFC3339 and represent the same instant in UTC.
		parsed, err := time.Parse(time.RFC3339, ts)
		if err != nil {
			t.Errorf("%s: timestamp %q not RFC3339-parseable: %v", et, ts, err)
		}
		if !parsed.Equal(local) {
			t.Errorf("%s: timestamp %q != original instant %v", et, ts, local)
		}
	}
}

func TestBuildEventWire_PipelineDone_CarriesOutcome(t *testing.T) {
	ok := true
	w := buildEventWire(PipelineEvent{
		EventType:       "pipeline_done",
		RunID:           "run-1",
		TotalDurationMs: 1234,
		Success:         &ok,
		Timestamp:       time.Now(),
	})
	if w["success"] != true || w["totalDurationMs"] != 1234 {
		t.Errorf("success/totalDurationMs = %v/%v", w["success"], w["totalDurationMs"])
	}
	// stagesRun is required by the contract — always present (empty when unknown).
	if _, ok := w["stagesRun"].([]string); !ok {
		t.Errorf("stagesRun missing/non-array: %v", w["stagesRun"])
	}
}

func TestBuildEventWire_StageError_FillsRequiredFields(t *testing.T) {
	w := buildEventWire(PipelineEvent{
		EventType: "stage_error",
		RunID:     "run-1",
		Stage:     "",
		Metadata:  map[string]interface{}{"error": "boom"},
		Timestamp: time.Now(),
	})
	if w["stage"] != nil {
		t.Errorf("stage should be null when unknown, got %v", w["stage"])
	}
	if w["errorCode"] == "" || w["message"] != "boom" || w["retryable"] != false {
		t.Errorf("error fields = %v/%v/%v", w["errorCode"], w["message"], w["retryable"])
	}
}

func TestBuildEventWire_LocalOnlyType_Skipped(t *testing.T) {
	if w := buildEventWire(PipelineEvent{EventType: "pipeline.anomaly", RunID: "r"}); w != nil {
		t.Errorf("local-only event type should be skipped (nil), got %v", w)
	}
}

func TestAnalyticsService_PushPipelineRun_ServerError_Buffers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/telemetry/pipeline-run" {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	cfg := Config{BaseURL: srv.URL}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c.setMode(ModeOnline)

	svc := NewAnalyticsService(c)
	run := ExecutionHistoryRunRecord{
		IssueNumber: 50,
	}

	svc.PushPipelineRun(context.Background(), run)
	time.Sleep(100 * time.Millisecond)

	if svc.RunQueueCount() != 1 {
		t.Errorf("RunQueueCount = %d, want 1", svc.RunQueueCount())
	}
}

func TestAnalyticsService_EmitPipelineEvent_ServerError_Buffers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/pipelines/events" {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	cfg := Config{BaseURL: srv.URL}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c.setMode(ModeOnline)

	svc := NewAnalyticsService(c)
	event := PipelineEvent{
		IssueNumber:   50,
		EventType:     "stage_started",
		Stage:         "feature-dev",
		Timestamp:     time.Now(),
		SchemaVersion: "1",
	}

	svc.EmitPipelineEvent(context.Background(), event)
	time.Sleep(100 * time.Millisecond)

	if svc.EventQueueCount() != 1 {
		t.Errorf("EventQueueCount = %d, want 1", svc.EventQueueCount())
	}
}

func TestAnalyticsService_FlushBuffered_RetriesRunQueue(t *testing.T) {
	var received bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/telemetry/pipeline-run" && r.Method == http.MethodPost {
			received = true
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer srv.Close()

	cfg := Config{BaseURL: srv.URL}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}

	svc := NewAnalyticsService(c)

	// Buffer a run record while offline
	c.setMode(ModeOffline)
	svc.PushPipelineRun(context.Background(), ExecutionHistoryRunRecord{
		IssueNumber: 60,
	})
	time.Sleep(50 * time.Millisecond)

	if svc.RunQueueCount() != 1 {
		t.Fatalf("RunQueueCount = %d, want 1 before flush", svc.RunQueueCount())
	}

	// Come online and flush
	c.setMode(ModeOnline)
	flushed := svc.FlushBuffered(context.Background())

	if !received {
		t.Error("FlushBuffered: server did not receive run record")
	}
	if flushed < 1 {
		t.Errorf("flushed = %d, want >= 1", flushed)
	}
	if svc.RunQueueCount() != 0 {
		t.Errorf("RunQueueCount after flush = %d, want 0", svc.RunQueueCount())
	}
}

func TestAnalyticsService_FlushBuffered_RetriesEventQueue(t *testing.T) {
	var received bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/pipelines/events" && r.Method == http.MethodPost {
			received = true
			w.WriteHeader(http.StatusCreated)
		}
	}))
	defer srv.Close()

	cfg := Config{BaseURL: srv.URL}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}

	svc := NewAnalyticsService(c)

	// Buffer an event while offline
	c.setMode(ModeOffline)
	svc.EmitPipelineEvent(context.Background(), PipelineEvent{
		IssueNumber:   61,
		EventType:     "stage_started",
		Stage:         "feature-dev",
		Timestamp:     time.Now(),
		SchemaVersion: "1",
	})
	time.Sleep(50 * time.Millisecond)

	if svc.EventQueueCount() != 1 {
		t.Fatalf("EventQueueCount = %d, want 1 before flush", svc.EventQueueCount())
	}

	// Come online and flush
	c.setMode(ModeOnline)
	flushed := svc.FlushBuffered(context.Background())

	if !received {
		t.Error("FlushBuffered: server did not receive event")
	}
	if flushed < 1 {
		t.Errorf("flushed = %d, want >= 1", flushed)
	}
	if svc.EventQueueCount() != 0 {
		t.Errorf("EventQueueCount after flush = %d, want 0", svc.EventQueueCount())
	}
}

func TestExecutionHistoryRunRecord_JSONFieldNames(t *testing.T) {
	completedAt := "2026-01-15T10:05:00Z"
	durationMs := int64(5000)
	costUsd := 0.5
	complexity := 3

	run := ExecutionHistoryRunRecord{
		SchemaVersion:   4,
		IssueNumber:     42,
		Repo:            "owner/repo",
		StartedAt:       "2026-01-15T10:00:00Z",
		CompletedAt:     &completedAt,
		Outcome:         "complete",
		ComplexityScore: &complexity,
		Retries:         2,
		DurationMs:      &durationMs,
		TotalCostUsd:    &costUsd,
		Stages:          []ExecutionHistoryStageMetric{},
		Agents:          []any{},
		RoutingPath:     []string{"issue-pickup", "feature-planning"},
	}

	data, err := json.Marshal(run)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}

	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}

	// Verify all camelCase keys are present
	camelCaseKeys := []string{
		"schemaVersion", "issueNumber", "repo", "startedAt", "completedAt",
		"outcome", "complexityScore", "retries", "durationMs", "totalCostUsd",
		"stages", "agents", "routingPath",
	}
	for _, key := range camelCaseKeys {
		if _, ok := m[key]; !ok {
			t.Errorf("expected camelCase key %q in JSON output, not found", key)
		}
	}

	// Verify PascalCase variants are NOT present
	pascalCaseKeys := []string{
		"SchemaVersion", "IssueNumber", "Repo", "StartedAt", "CompletedAt",
		"Outcome", "ComplexityScore", "Retries", "DurationMs", "TotalCostUsd",
		"Stages", "Agents", "RoutingPath",
	}
	for _, key := range pascalCaseKeys {
		if _, ok := m[key]; ok {
			t.Errorf("unexpected PascalCase key %q in JSON output — should be camelCase", key)
		}
	}

	if v, ok := m["issueNumber"].(float64); !ok || int(v) != 42 {
		t.Errorf("issueNumber = %v, want 42", m["issueNumber"])
	}

	routingPath, ok := m["routingPath"].([]interface{})
	if !ok {
		t.Fatalf("routingPath is not an array: %T", m["routingPath"])
	}
	if len(routingPath) != 2 {
		t.Errorf("routingPath len = %d, want 2", len(routingPath))
	}
}

func TestPushPipelineRunSync_JSONFieldNames(t *testing.T) {
	var requestBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/telemetry/pipeline-run" && r.Method == http.MethodPost {
			requestBody = make([]byte, r.ContentLength)
			r.Body.Read(requestBody)
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer srv.Close()

	cfg := Config{BaseURL: srv.URL}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c.setMode(ModeOnline)

	svc := NewAnalyticsService(c)

	run := ExecutionHistoryRunRecord{
		SchemaVersion: 4,
		IssueNumber:   42,
		Repo:          "owner/repo",
		StartedAt:     "2026-01-15T10:00:00Z",
		Outcome:       "complete",
		Stages:        []ExecutionHistoryStageMetric{},
		Agents:        []any{},
		RoutingPath:   []string{"issue-pickup", "feature-planning"},
	}

	if err := svc.pushPipelineRunSync(context.Background(), run); err != nil {
		t.Fatalf("pushPipelineRunSync: %v", err)
	}

	var batch []ExecutionHistoryRunRecord
	if err := json.Unmarshal(requestBody, &batch); err != nil {
		t.Fatalf("unmarshal request body as bare array (#261): %v", err)
	}
	if len(batch) != 1 {
		t.Fatalf("expected 1 record in bare array, got %d", len(batch))
	}

	var recordsRaw []interface{}
	if err := json.Unmarshal(requestBody, &recordsRaw); err != nil {
		t.Fatalf("unmarshal request body as bare top-level array (#261): %v", err)
	}
	if len(recordsRaw) != 1 {
		t.Fatalf("expected bare top-level array with 1 entry, got %d", len(recordsRaw))
	}
	rm, ok := recordsRaw[0].(map[string]interface{})
	if !ok {
		t.Fatalf("record entry is not an object: %T", recordsRaw[0])
	}

	if v, ok := rm["issueNumber"].(float64); !ok || int(v) != 42 {
		t.Errorf("issueNumber = %v, want 42", rm["issueNumber"])
	}
	startedAt, ok := rm["startedAt"].(string)
	if !ok {
		t.Fatalf("startedAt is not a string: %T", rm["startedAt"])
	}
	if _, err := time.Parse(time.RFC3339, startedAt); err != nil {
		t.Errorf("startedAt %q is not RFC3339: %v", startedAt, err)
	}
	routingPath, ok := rm["routingPath"].([]interface{})
	if !ok {
		t.Fatalf("routingPath is not an array: %T", rm["routingPath"])
	}
	if len(routingPath) != 2 {
		t.Errorf("routingPath len = %d, want 2", len(routingPath))
	}
}

func TestPushPipelineRunSync_RejectedRecordIsNotRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"accepted": 0,
			"rejected": []map[string]interface{}{
				{"index": 0, "reason": "schema validation failed"},
			},
		})
	}))
	defer srv.Close()

	c, err := NewClient(Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	c.setMode(ModeOnline)
	svc := NewAnalyticsService(c)

	run := ExecutionHistoryRunRecord{IssueNumber: 1, Repo: "owner/repo", StartedAt: "2026-01-15T10:00:00Z"}

	// A platform-rejected record is a permanent validation failure (poison
	// message) — pushPipelineRunSync must NOT return an error for it (that
	// would cause PushPipelineRun to buffer it for a retry that can never
	// succeed).
	if err := svc.pushPipelineRunSync(context.Background(), run); err != nil {
		t.Errorf("pushPipelineRunSync should not error on a rejected record, got: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("expected exactly 1 POST attempt (no retry on rejection), got %d", got)
	}
}

func TestAnalyticsService_RunQueue_DropOldestAtCapacity(t *testing.T) {
	cfg := Config{BaseURL: "http://unreachable:9999"}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}

	svc := NewAnalyticsService(c)

	// Enqueue maxBufferSize + 1 records directly
	for i := 0; i <= maxBufferSize; i++ {
		svc.enqueueRun(ExecutionHistoryRunRecord{
			IssueNumber: i,
		})
	}

	if svc.RunQueueCount() != maxBufferSize {
		t.Errorf("RunQueueCount = %d, want %d (oldest should be dropped)", svc.RunQueueCount(), maxBufferSize)
	}
}

func TestPipelineEvent_RunID_Serialization(t *testing.T) {
	// RunID is serialized as run_id when set, omitted when empty.
	event := PipelineEvent{
		RunID:         "01966b4c-1234-7000-a000-000000000001",
		IssueNumber:   42,
		EventType:     "stage_started",
		Stage:         "feature-dev",
		Timestamp:     time.Now(),
		SchemaVersion: "1",
	}
	data, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	if got, ok := m["run_id"]; !ok || got != "01966b4c-1234-7000-a000-000000000001" {
		t.Errorf("run_id = %v, want 01966b4c-1234-7000-a000-000000000001", got)
	}

	// Without RunID, run_id must be omitted (omitempty).
	eventNoRun := PipelineEvent{
		IssueNumber:   42,
		EventType:     "stage_started",
		Stage:         "feature-dev",
		Timestamp:     time.Now(),
		SchemaVersion: "1",
	}
	data2, _ := json.Marshal(eventNoRun)
	var m2 map[string]interface{}
	_ = json.Unmarshal(data2, &m2)
	if _, ok := m2["run_id"]; ok {
		t.Error("run_id should be omitted when empty")
	}
}

func TestRetryBackoff(t *testing.T) {
	// Retry-After (integer seconds) is honoured when present and positive.
	if got := retryBackoff(0, "2"); got != 2*time.Second {
		t.Errorf("retryBackoff(_, \"2\") = %v, want 2s", got)
	}
	// Retry-After is capped at 30s.
	if got := retryBackoff(0, "120"); got != 30*time.Second {
		t.Errorf("retryBackoff(_, \"120\") = %v, want 30s (capped)", got)
	}
	// No / invalid / non-positive header → exponential backoff on the attempt.
	for _, ra := range []string{"", "abc", "0", "-5"} {
		if got := retryBackoff(0, ra); got != 1*time.Second {
			t.Errorf("retryBackoff(0, %q) = %v, want 1s (exponential)", ra, got)
		}
		if got := retryBackoff(2, ra); got != 4*time.Second {
			t.Errorf("retryBackoff(2, %q) = %v, want 4s (exponential)", ra, got)
		}
	}
	// Exponential backoff is also capped at 30s.
	if got := retryBackoff(20, ""); got != 30*time.Second {
		t.Errorf("retryBackoff(20, \"\") = %v, want 30s (capped)", got)
	}
}

func TestPushPipelineRunSync_RetriesOn429(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/telemetry/pipeline-run" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		// Rate-limit the first attempt, accept the retry. Retry-After: 0 forces the
		// fast exponential path (1s) so the test stays quick and deterministic.
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	c, err := NewClient(Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	c.setMode(ModeOnline)
	svc := NewAnalyticsService(c)

	run := ExecutionHistoryRunRecord{IssueNumber: 1, Repo: "nightgauge/nightgauge", StartedAt: "2026-01-15T10:00:00Z"}

	if err := svc.pushPipelineRunSync(context.Background(), run); err != nil {
		t.Fatalf("pushPipelineRunSync should succeed after a 429 retry, got: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("expected 2 POST attempts (429 then 201), got %d", got)
	}
}

func livePipelineHealthScore() map[string]interface{} {
	dim := func(score float64, grade string, finding, rec string) map[string]interface{} {
		return map[string]interface{}{
			"score":           score,
			"grade":           grade,
			"findings":        []string{finding},
			"recommendations": []string{rec},
		}
	}
	return map[string]interface{}{
		"compositeScore":      87.5,
		"compositeGrade":      "B",
		"computedAt":          "2026-04-16T12:00:00Z",
		"periodDays":          30,
		"totalRunsAnalyzed":   24,
		"tokenEconomics":      dim(90, "A", "Cache hit rate is 62%", "Keep prompt prefixes stable"),
		"costHealth":          dim(70, "C", "Cost per run is rising", "Pin cheaper models on medium issues"),
		"stageEffectiveness":  dim(92, "A", "Stage success rate is 96%", "Consider increasing parallelism"),
		"modelRouting":        dim(81, "B", "Routing mostly matches complexity", "Review frontier pins"),
		"reliability":         dim(88, "B", "Retry rate is 8%", "Triage feature-validate flakes"),
		"selfImprovementLoop": dim(75, "C", "Few outcomes recorded", "Run retro after each batch"),
		"pipelineVelocity":    dim(94, "A", "Median cycle time is under target", "Hold the current batch size"),
	}
}

func TestMapPipelineHealthScore_LivePlatformShape(t *testing.T) {
	raw, err := json.Marshal(livePipelineHealthScore())
	if err != nil {
		t.Fatal(err)
	}
	var wire pipelineHealthScoreWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("decode live shape: %v", err)
	}
	got := mapPipelineHealthScore(wire)
	if got.OverallScore != 87.5 {
		t.Errorf("OverallScore = %v, want 87.5 (compositeScore)", got.OverallScore)
	}
	if got.GeneratedAt != "2026-04-16T12:00:00Z" {
		t.Errorf("GeneratedAt = %q, want computedAt", got.GeneratedAt)
	}
	if got.PeriodDays != 30 {
		t.Errorf("PeriodDays = %d, want 30", got.PeriodDays)
	}
	if got.TotalRuns != 24 {
		t.Errorf("TotalRuns = %d, want 24 (totalRunsAnalyzed)", got.TotalRuns)
	}
	if len(got.Dimensions) != 7 {
		t.Fatalf("Dimensions len = %d, want 7", len(got.Dimensions))
	}
	if got.Dimensions[0].Name != "token_economics" || got.Dimensions[0].Label != "Token Economics" {
		t.Errorf("first dimension = %+v, want token_economics / Token Economics", got.Dimensions[0])
	}
	cost := got.Dimensions[1]
	if cost.Name != "cost_health" || cost.Score != 70 {
		t.Errorf("cost_health = %+v, want score 70", cost)
	}
	if len(cost.Findings) != 1 {
		t.Fatalf("cost_health findings = %d, want 1", len(cost.Findings))
	}
	if cost.Findings[0].Severity != "warning" {
		t.Errorf("grade C severity = %q, want warning", cost.Findings[0].Severity)
	}
	if cost.Findings[0].Title != "Cost per run is rising" {
		t.Errorf("finding title = %q", cost.Findings[0].Title)
	}
	if cost.Findings[0].Recommendation != "Pin cheaper models on medium issues" {
		t.Errorf("recommendation = %q", cost.Findings[0].Recommendation)
	}
}

func TestMapPipelineHealthScore_FictionalSnakeCaseDoesNotPopulate(t *testing.T) {
	// The shape the Health tab used to decode. A 200 body like this must not
	// be mistaken for a live PipelineHealthScore — that is how the tab
	// rendered zeros / hung on loading against production.
	raw := []byte(`{
		"overall_score": 78.4,
		"dimensions": [{"name":"reliability","score":82.1,"label":"Good","findings":[]}],
		"generated_at": "2026-08-11T17:04:22Z",
		"period_days": 30,
		"total_runs": 214
	}`)
	var wire pipelineHealthScoreWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("decode: %v", err)
	}
	got := mapPipelineHealthScore(wire)
	if got.OverallScore != 0 || got.TotalRuns != 0 || len(got.Dimensions) != 0 {
		t.Errorf("fictional shape mapped to %+v; want zeros and no dimensions", got)
	}
}

func TestAnalyticsService_GetAnalyticsHealth_MapsLivePlatformShape(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if r.URL.Path != "/v1/analytics/health" {
			http.NotFound(w, r)
			return
		}
		jsonResponse(w, livePipelineHealthScore())
	}))
	defer srv.Close()

	c, err := NewClient(Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	c.setMode(ModeOnline)
	c.SetSessionToken("header.payload.signature")

	svc := NewAnalyticsService(c)
	got, err := svc.GetAnalyticsHealth(context.Background())
	if err != nil {
		t.Fatalf("GetAnalyticsHealth: %v", err)
	}
	if gotPath != "/v1/analytics/health" {
		t.Errorf("path = %q, want /v1/analytics/health", gotPath)
	}
	if got.OverallScore != 87.5 {
		t.Errorf("OverallScore = %v, want 87.5", got.OverallScore)
	}
	if got.TotalRuns != 24 {
		t.Errorf("TotalRuns = %d, want 24", got.TotalRuns)
	}
	if len(got.Dimensions) != 7 {
		t.Errorf("Dimensions len = %d, want 7", len(got.Dimensions))
	}
	if got.Dimensions[0].Findings == nil {
		t.Error("first dimension findings is nil; IPC would serialize null and crash the tab renderer")
	}
}

func TestAnalyticsService_GetAnalyticsHealth_Offline(t *testing.T) {
	c, err := NewClient(Config{BaseURL: "http://unreachable:9999"})
	if err != nil {
		t.Fatal(err)
	}
	svc := NewAnalyticsService(c)
	got, err := svc.GetAnalyticsHealth(context.Background())
	if err != nil {
		t.Fatalf("offline: %v", err)
	}
	if got.OverallScore != 0 {
		t.Errorf("OverallScore = %v, want 0", got.OverallScore)
	}
	if got.Dimensions == nil {
		t.Error("offline Dimensions is nil")
	}
}

func TestAnalyticsService_GetAnalyticsHealth_LicenseKeyRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("request must not leave the process with only a license key")
	}))
	defer srv.Close()

	c, err := NewClient(Config{BaseURL: srv.URL, LicenseKey: "ng_live_conformance0000000000"})
	if err != nil {
		t.Fatal(err)
	}
	c.setMode(ModeOnline)
	_, err = NewAnalyticsService(c).GetAnalyticsHealth(context.Background())
	if err == nil {
		t.Fatal("expected ErrCredentialInsufficient")
	}
	if !strings.Contains(err.Error(), "credential insufficient") {
		t.Errorf("error = %v, want credential insufficient", err)
	}
}

// ---------------------------------------------------------------------------
// GetCostAnalytics — query contract (#800)
// ---------------------------------------------------------------------------
//
// /v1/analytics/cost declares startDate and endDate as `format: date-time`.
// The extension asks for whole days, and the bare "2026-07-23" it used to send
// failed that validation with 422 — reported to the user as a transient error
// worth retrying, which it never was. These tests assert on what actually
// reaches the wire, because the platform smoke only ever called this endpoint
// with no query string at all and so could not see the defect.

func newCostTestServer(t *testing.T, capture *url.Values) (*AnalyticsService, func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		*capture = q
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"totalTokens":1}`))
	}))
	c := &Client{base: srv.URL, sessionToken: "jwt.test", mode: ModeOnline}
	return &AnalyticsService{client: c}, srv.Close
}

func TestGetCostAnalyticsSendsRFC3339Bounds(t *testing.T) {
	var got url.Values
	svc, closeFn := newCostTestServer(t, &got)
	defer closeFn()

	if _, err := svc.GetCostAnalytics(context.Background(), "2026-07-23", "2026-08-22"); err != nil {
		t.Fatalf("GetCostAnalytics: %v", err)
	}

	start := got.Get("startDate")
	end := got.Get("endDate")

	if _, err := time.Parse(time.RFC3339Nano, start); err != nil {
		t.Errorf("startDate %q is not RFC3339 date-time: %v", start, err)
	}
	if _, err := time.Parse(time.RFC3339Nano, end); err != nil {
		t.Errorf("endDate %q is not RFC3339 date-time: %v", end, err)
	}

	// The requested window must stay inclusive at both ends: a 7d range that
	// silently drops its final day is a data bug rather than a validation one.
	if !strings.HasPrefix(start, "2026-07-23T00:00:00") {
		t.Errorf("startDate %q should be the first instant of the requested day", start)
	}
	if !strings.HasPrefix(end, "2026-08-22T23:59:59") {
		t.Errorf("endDate %q should be the last instant of the requested day", end)
	}
}

func TestGetCostAnalyticsPassesThroughExplicitTimestamps(t *testing.T) {
	var got url.Values
	svc, closeFn := newCostTestServer(t, &got)
	defer closeFn()

	const ts = "2026-07-23T11:22:33Z"
	if _, err := svc.GetCostAnalytics(context.Background(), ts, ts); err != nil {
		t.Fatalf("GetCostAnalytics: %v", err)
	}
	if got.Get("startDate") != ts || got.Get("endDate") != ts {
		t.Errorf("explicit timestamps must pass through untouched, got start=%q end=%q",
			got.Get("startDate"), got.Get("endDate"))
	}
}

func TestGetCostAnalyticsOmitsEmptyBounds(t *testing.T) {
	var got url.Values
	svc, closeFn := newCostTestServer(t, &got)
	defer closeFn()

	if _, err := svc.GetCostAnalytics(context.Background(), "", ""); err != nil {
		t.Fatalf("GetCostAnalytics: %v", err)
	}
	if _, ok := got["startDate"]; ok {
		t.Error("an empty startDate must be omitted, not sent as an empty value")
	}
	if _, ok := got["endDate"]; ok {
		t.Error("an empty endDate must be omitted, not sent as an empty value")
	}
}

func TestGetCostAnalyticsSurfacesServerStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"code":"VALIDATION_ERROR","message":"invalid startDate"}`))
	}))
	defer srv.Close()
	svc := &AnalyticsService{client: &Client{base: srv.URL, sessionToken: "j", mode: ModeOnline}}

	_, err := svc.GetCostAnalytics(context.Background(), "2026-07-23", "2026-08-22")
	if err == nil {
		t.Fatal("a 422 must be reported, not swallowed")
	}
	if !strings.Contains(err.Error(), "422") {
		t.Errorf("error must carry the status so the UI can classify it, got %q", err)
	}
}

// rfc3339QueryRe mirrors the RFC 3339 date-time the platform validates
// startDate/endDate against on /v1/analytics/cost.
var rfc3339QueryRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}[Tt]\d{2}:\d{2}:\d{2}(\.\d+)?([Zz]|[+-]\d{2}:\d{2})$`)

// TestCostAnalyticsAgainstContractEnforcingServer is the regression test for
// #800, driven end to end through the same call the Cost tab makes.
//
// The stub here validates the way the platform documents itself rather than the
// way we assumed it behaves: startDate and endDate are `format: date-time`, and
// anything else is the documented 422. That distinction is the entire bug — the
// previous stubs accepted whatever we sent, so they agreed with the client and
// disagreed with production. Reverting toRFC3339Bound turns every case below
// into "server returned 422", which is verbatim what users saw.
func TestCostAnalyticsAgainstContractEnforcingServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		for _, k := range []string{"startDate", "endDate"} {
			if v := q.Get(k); v != "" && !rfc3339QueryRe.MatchString(v) {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"code":"VALIDATION_ERROR","message":"invalid ` + k + `"}`))
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"totalTokens":160000,"totalCostUsd":"12.34"}`))
	}))
	defer srv.Close()

	svc := &AnalyticsService{client: &Client{base: srv.URL, sessionToken: "jwt", mode: ModeOnline}}

	// The windows the Cost tab's 7d / 30d / 90d selectors actually produce.
	for _, tc := range []struct{ name, start, end string }{
		{"7d", "2026-08-15", "2026-08-22"},
		{"30d", "2026-07-23", "2026-08-22"},
		{"90d", "2026-05-24", "2026-08-22"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := svc.GetCostAnalytics(context.Background(), tc.start, tc.end)
			if err != nil {
				t.Fatalf("Cost tab %s range rejected by the real contract: %v", tc.name, err)
			}
			if res.TotalTokens != 160000 {
				t.Fatalf("response decoded wrong: %+v", res)
			}
		})
	}
}

// wireKeys returns the sorted key set of a wire map.
func wireKeys(w map[string]interface{}) []string {
	keys := make([]string, 0, len(w))
	for k := range w {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// TestBuildEventWire_LegacyStageProgress_KeySetUnchanged pins that a
// stage_progress with none of the #3455 fields set keeps its pre-#3455 shape.
func TestBuildEventWire_LegacyStageProgress_KeySetUnchanged(t *testing.T) {
	w := buildEventWire(PipelineEvent{EventType: "stage_progress", RunID: "r", Stage: "feature-dev", Timestamp: time.Now()})
	got := strings.Join(wireKeys(w), ",")
	want := "cacheReadTokens,costUsd,inputTokens,message,outputTokens,runId,stage,timestamp,type"
	if got != want {
		t.Fatalf("keys = %s, want %s", got, want)
	}
	if w["message"] != "feature-dev in progress" {
		t.Errorf("message = %q, want the stage fallback", w["message"])
	}
}

// TestBuildEventWire_StageProgress_MessageNeverEmpty pins the #3455 activity
// line: explicit message, then phase label, then "<stage> in progress".
func TestBuildEventWire_StageProgress_MessageNeverEmpty(t *testing.T) {
	ph := PhaseFromZeroBased("implementation", 7, 17, "start")
	cases := []struct {
		name string
		ev   PipelineEvent
		want string
	}{
		{"no phase no message", PipelineEvent{Stage: "feature-dev"}, "feature-dev in progress"},
		{"empty metadata message", PipelineEvent{Stage: "pr-create", Metadata: map[string]interface{}{"message": ""}}, "pr-create in progress"},
		{"phase label", PipelineEvent{Stage: "feature-dev", Phase: ph}, "implementation (8/17) started"},
		{"explicit message wins over phase", PipelineEvent{Stage: "feature-dev", Phase: ph, Metadata: map[string]interface{}{"message": "testing (9/17) started"}}, "testing (9/17) started"},
		{"no stage", PipelineEvent{}, "in progress"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.ev.EventType, tc.ev.RunID, tc.ev.Timestamp = "stage_progress", "r", time.Now()
			if got := buildEventWire(tc.ev)["message"]; got != tc.want {
				t.Errorf("message = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBuildEventWire_StageProgress_FallbackCappedAt200(t *testing.T) {
	w := buildEventWire(PipelineEvent{EventType: "stage_progress", RunID: "r", Stage: strings.Repeat("s", 300), Timestamp: time.Now()})
	if m := w["message"].(string); len(m) != 200 {
		t.Errorf("message length = %d, want 200", len(m))
	}
}

// TestBuildEventWire_PhaseSources_WireShape pins the wire for the 0-based
// phases both sources hand PhaseProgressEvent (#3455): skill markers relayed
// by IPC and PhaseReporter phases from the scheduler. The emitters themselves
// are covered by TestExtensionRun_PhaseTransitionsReachThePlatform and
// internal/orchestrator/deterministic_phases_test.go.
func TestBuildEventWire_PhaseSources_WireShape(t *testing.T) {
	cases := []struct {
		source            string
		name              string
		index, total      int
		transition        PhaseTransition
		wantIndex         int
		wantStatus, wantM string
	}{
		{"marker start", "implementation", 7, 17, PhaseStart, 8, "started", "implementation (8/17) started"},
		{"reporter complete", "push-branch", 2, 4, PhaseComplete, 3, "completed", "push-branch (3/4) completed"},
		{"reporter skip", "post-merge-hook", 3, 4, PhaseSkip, 4, "skipped", "post-merge-hook (4/4) skipped"},
	}
	for _, tc := range cases {
		t.Run(tc.source, func(t *testing.T) {
			ev, ok := PhaseProgressEvent("run-1", "o/r", 7, "pr-merge", tc.name, tc.index, tc.total, tc.transition, time.Now())
			if !ok {
				t.Fatal("event not built")
			}
			w := buildEventWire(ev)
			ph, ok := w["phase"].(map[string]interface{})
			if !ok {
				t.Fatalf("phase missing: %v", w)
			}
			if len(ph) != 4 || ph["name"] != tc.name || ph["index"] != tc.wantIndex || ph["total"] != tc.total || ph["status"] != tc.wantStatus {
				t.Errorf("phase = %v", ph)
			}
			if w["message"] != tc.wantM {
				t.Errorf("message = %q, want %q", w["message"], tc.wantM)
			}
		})
	}
}

func TestBuildEventWire_StageProgress_CarriesPhase(t *testing.T) {
	w := buildEventWire(PipelineEvent{
		EventType: "stage_progress", RunID: "r", Stage: "feature-dev", Timestamp: time.Now(),
		Phase: PhaseFromZeroBased("implementation", 7, 17, "start"),
	})
	ph, ok := w["phase"].(map[string]interface{})
	if !ok {
		t.Fatalf("phase missing: %v", w)
	}
	if ph["name"] != "implementation" || ph["index"] != 8 || ph["total"] != 17 || ph["status"] != "started" {
		t.Errorf("phase = %v, want implementation 8/17 started", ph)
	}
	if w["message"] != "implementation (8/17) started" {
		t.Errorf("message = %q, want the phase label", w["message"])
	}
}

func TestBuildEventWire_Phase_ExplicitMessageWinsAndIsCapped(t *testing.T) {
	long := strings.Repeat("x", 500)
	w := buildEventWire(PipelineEvent{
		EventType: "stage_progress", RunID: "r", Stage: "feature-dev", Timestamp: time.Now(),
		Metadata: map[string]interface{}{"message": long},
		Phase:    PhaseFromZeroBased("testing", 0, 3, "complete"),
	})
	if m := w["message"].(string); len(m) != 200 {
		t.Errorf("message length = %d, want 200", len(m))
	}
}

func TestBuildEventWire_Phase_InvalidOmittedNotDropped(t *testing.T) {
	cases := map[string]*PipelinePhase{
		"index zero":       {Name: "a", Index: 0, Total: 3, Status: "started"},
		"index past total": {Name: "a", Index: 4, Total: 3, Status: "started"},
		"total too big":    {Name: "a", Index: 1, Total: 1001, Status: "started"},
		"empty name":       {Name: "", Index: 1, Total: 3, Status: "started"},
		"bad status":       {Name: "a", Index: 1, Total: 3, Status: "running"},
	}
	for name, ph := range cases {
		w := buildEventWire(PipelineEvent{EventType: "stage_progress", RunID: "r", Stage: "feature-dev", Timestamp: time.Now(), Phase: ph})
		if w == nil {
			t.Fatalf("%s: event dropped", name)
		}
		if _, has := w["phase"]; has {
			t.Errorf("%s: invalid phase sent: %v", name, w["phase"])
		}
		if w["message"] != "feature-dev in progress" {
			t.Errorf("%s: message = %q, want the stage fallback", name, w["message"])
		}
	}
}

func TestBuildEventWire_Phase_NameTruncatedTo120(t *testing.T) {
	w := buildEventWire(PipelineEvent{
		EventType: "stage_progress", RunID: "r", Stage: "feature-dev", Timestamp: time.Now(),
		Phase: &PipelinePhase{Name: strings.Repeat("n", 300), Index: 1, Total: 1, Status: "skipped"},
	})
	if n := w["phase"].(map[string]interface{})["name"].(string); len(n) != 120 {
		t.Errorf("name length = %d, want 120", len(n))
	}
}

func TestBuildEventWire_Phase_OnlyOnStageProgress(t *testing.T) {
	ph := &PipelinePhase{Name: "a", Index: 1, Total: 2, Status: "started"}
	for _, typ := range []string{"stage_started", "stage_completed", "stage_error", "pipeline_done"} {
		w := buildEventWire(PipelineEvent{EventType: typ, RunID: "r", Stage: "feature-dev", Timestamp: time.Now(), Phase: ph})
		if _, has := w["phase"]; has {
			t.Errorf("%s carries phase; the platform 400s on it", typ)
		}
	}
}

func TestBuildEventWire_PR_OnEveryTypeWhenSet(t *testing.T) {
	for _, typ := range []string{"stage_started", "stage_progress", "stage_completed", "stage_error", "pipeline_done"} {
		w := buildEventWire(PipelineEvent{
			EventType: typ, RunID: "r", Stage: "pr-create", Timestamp: time.Now(),
			PRNumber: 12, PRURL: "https://github.com/o/r/pull/12",
		})
		if w["prNumber"] != 12 || w["prUrl"] != "https://github.com/o/r/pull/12" {
			t.Errorf("%s: pr = %v/%v", typ, w["prNumber"], w["prUrl"])
		}
		w = buildEventWire(PipelineEvent{EventType: typ, RunID: "r", Stage: "pr-create", Timestamp: time.Now()})
		if _, has := w["prNumber"]; has {
			t.Errorf("%s: absent prNumber sent", typ)
		}
		if _, has := w["prUrl"]; has {
			t.Errorf("%s: absent prUrl sent", typ)
		}
	}
}

func TestBuildEventWire_PR_BadURLOmitted(t *testing.T) {
	for _, u := range []string{"http://github.com/o/r/pull/1", "github.com/o/r/pull/1", "https://x/" + strings.Repeat("a", 2048)} {
		w := buildEventWire(PipelineEvent{EventType: "pipeline_done", RunID: "r", Timestamp: time.Now(), PRURL: u})
		if _, has := w["prUrl"]; has {
			t.Errorf("prUrl %q sent; want omitted", u)
		}
	}
}

func TestBuildEventWire_Estimate_StageStartedOnly(t *testing.T) {
	cost := 3.25
	w := buildEventWire(PipelineEvent{
		EventType: "stage_started", RunID: "r", Stage: "issue-pickup", Timestamp: time.Now(),
		EstimatedCostUsd: &cost, EstimateBasis: strings.Repeat("b", 60),
	})
	if w["estimatedCostUsd"] != 3.25 {
		t.Errorf("estimatedCostUsd = %v, want 3.25", w["estimatedCostUsd"])
	}
	if b := w["estimateBasis"].(string); len(b) != 40 {
		t.Errorf("estimateBasis length = %d, want 40", len(b))
	}
	for _, typ := range []string{"stage_progress", "stage_completed", "stage_error", "pipeline_done"} {
		w := buildEventWire(PipelineEvent{EventType: typ, RunID: "r", Stage: "feature-dev", Timestamp: time.Now(), EstimatedCostUsd: &cost, EstimateBasis: "historical"})
		if _, has := w["estimatedCostUsd"]; has {
			t.Errorf("%s carries estimatedCostUsd; the platform 400s on it", typ)
		}
		if _, has := w["estimateBasis"]; has {
			t.Errorf("%s carries estimateBasis", typ)
		}
	}
}

func TestBuildEventWire_Estimate_AbsentOrOutOfRangeOmitted(t *testing.T) {
	over := 2500.0
	neg := -1.0
	for _, c := range []*float64{nil, &over, &neg} {
		w := buildEventWire(PipelineEvent{EventType: "stage_started", RunID: "r", Stage: "issue-pickup", Timestamp: time.Now(), EstimatedCostUsd: c})
		if _, has := w["estimatedCostUsd"]; has {
			t.Errorf("estimate %v sent; want omitted", c)
		}
		if _, has := w["estimateBasis"]; has {
			t.Error("empty estimateBasis sent")
		}
	}
}

func TestPhaseStatusFor(t *testing.T) {
	cases := map[PhaseTransition]string{PhaseStart: "started", PhaseComplete: "completed", PhasePassed: "completed",
		PhaseFail: "failed", PhaseFailed: "failed", PhaseSkip: "skipped", PhaseSkipped: "skipped"}
	for in, want := range cases {
		if got, ok := PhaseStatusFor(in); !ok || got != want {
			t.Errorf("PhaseStatusFor(%q) = %q,%v want %q", in, got, ok, want)
		}
	}
	for _, in := range []PhaseTransition{"unreported", "observed", "superseded", "running", ""} {
		if _, ok := PhaseStatusFor(in); ok {
			t.Errorf("PhaseStatusFor(%q) reported; want not sent", in)
		}
	}
}

func TestPRNumberFromURL(t *testing.T) {
	if n := PRNumberFromURL("https://github.com/o/r/pull/3455"); n != 3455 {
		t.Errorf("got %d, want 3455", n)
	}
	for _, u := range []string{
		"", "https://github.com/o/r/issues/1", "https://github.com/o/r/pull/0",
		"http://github.com/o/r/pull/1", "https://evil.example/o/r/pull/1",
		"https://evil.example/x?u=/pull/1", "https://github.com/o/r/pull/1/files",
		"https://user@github.com/o/r/pull/1", "https://github.com/o/r/pull/1#frag",
	} {
		if n := PRNumberFromURL(u); n != 0 {
			t.Errorf("PRNumberFromURL(%q) = %d, want 0", u, n)
		}
	}
}

func TestStampPR(t *testing.T) {
	var e PipelineEvent
	StampPR(&e, "")
	if e.PRURL != "" || e.PRNumber != 0 {
		t.Fatalf("empty url stamped %+v", e)
	}
	StampPR(&e, "https://github.com/nightgauge/nightgauge/pull/3460")
	if e.PRURL != "https://github.com/nightgauge/nightgauge/pull/3460" || e.PRNumber != 3460 {
		t.Fatalf("got url=%q number=%d", e.PRURL, e.PRNumber)
	}
	var phish PipelineEvent
	StampPR(&phish, "https://evil.example/o/r/pull/1")
	if phish.PRURL != "" || phish.PRNumber != 0 {
		t.Fatalf("non-GitHub url stamped %+v", phish)
	}
	StampPR(nil, "https://github.com/o/r/pull/1") // must not panic
}

func TestPhaseProgressEvent(t *testing.T) {
	now := time.Unix(1700000000, 0)
	ev, ok := PhaseProgressEvent("run-1", "o/r", 7, "feature-dev", "implementation", 7, 17, "start", now)
	if !ok {
		t.Fatal("start on feature-dev must map to an event")
	}
	if ev.EventType != "stage_progress" || ev.RunID != "run-1" || ev.Repo != "o/r" || ev.IssueNumber != 7 || ev.Stage != "feature-dev" {
		t.Fatalf("unexpected event %+v", ev)
	}
	want := PipelinePhase{Name: "implementation", Index: 8, Total: 17, Status: "started"}
	if ev.Phase == nil || *ev.Phase != want {
		t.Fatalf("phase = %+v, want %+v (1-based)", ev.Phase, want)
	}
	for _, tc := range []struct {
		name, runID, stage string
		transition         PhaseTransition
		index, total       int
	}{
		{"no run id", "", "feature-dev", "start", 0, 3},
		{"bookend stage", "run-1", "pipeline-start", "start", 0, 3},
		{"unreported", "run-1", "feature-dev", "unreported", 0, 3},
		{"observed", "run-1", "feature-dev", "observed", 0, 3},
		{"superseded", "run-1", "feature-dev", "superseded", 0, 3},
		{"index past total", "run-1", "feature-dev", "start", 3, 3},
		{"no total", "run-1", "feature-dev", "complete", 0, 0},
	} {
		if _, ok := PhaseProgressEvent(tc.runID, "o/r", 7, tc.stage, "p", tc.index, tc.total, tc.transition, now); ok {
			t.Errorf("%s: want no event", tc.name)
		}
	}
}

func TestIsPipelineStage(t *testing.T) {
	for _, s := range []string{"issue-pickup", "feature-planning", "feature-dev", "feature-validate", "pr-create", "pr-merge"} {
		if !IsPipelineStage(s) {
			t.Errorf("%s must be a platform stage", s)
		}
	}
	for _, s := range []string{"", "init", "pipeline-start", "pipeline-finish", "spike-materialize"} {
		if IsPipelineStage(s) {
			t.Errorf("%q must not be a platform stage", s)
		}
	}
}
