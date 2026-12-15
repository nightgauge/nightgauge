package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	api "github.com/nightgauge/nightgauge/api/generated/go/platform"
	"github.com/nightgauge/nightgauge/internal/state"
)

// AnalyticsEvent represents a single analytics event to push.
type AnalyticsEvent struct {
	Type      string                 `json:"type"`
	Timestamp time.Time              `json:"timestamp"`
	Data      map[string]interface{} `json:"data,omitempty"`
}

// analyticsEventWire is the request body POST /v1/analytics/events accepts:
// ONE event per request, `eventType` (1-255 characters, required) plus an
// optional free-form `metadata` object. The platform validates it strictly
// and answers 422 for anything else — including the retired
// `{run_id, issue_number, events: [...]}` batch shape that the stale
// generated AnalyticsIngestRequest type still describes, which is why the
// generated typed body must not be used for this route. Success is 201
// (`{id}`), or 202 with no body for an account the platform discards.
type analyticsEventWire struct {
	EventType string                 `json:"eventType"`
	Metadata  map[string]interface{} `json:"metadata,omitempty"`
}

// analyticsOccurredAtKey carries the event's client-side time in metadata:
// the route has no timestamp field and stamps rows with its receive time, so
// an event delivered from the offline buffer would otherwise lose when it
// happened.
const analyticsOccurredAtKey = "occurredAt"

// buildAnalyticsEventWire maps an AnalyticsEvent onto the route's body. Data
// becomes metadata (copied, never mutated); the event time is added under
// occurredAt unless the payload already sets that key.
func buildAnalyticsEventWire(e AnalyticsEvent) analyticsEventWire {
	meta := make(map[string]interface{}, len(e.Data)+1)
	for k, v := range e.Data {
		meta[k] = v
	}
	if _, set := meta[analyticsOccurredAtKey]; !set && !e.Timestamp.IsZero() {
		meta[analyticsOccurredAtKey] = e.Timestamp.UTC().Format(time.RFC3339Nano)
	}
	if len(meta) == 0 {
		meta = nil
	}
	return analyticsEventWire{EventType: e.Type, Metadata: meta}
}

// Note: ExecutionHistoryRunRecord (the wire shape PushPipelineRun/SyncTelemetry
// push to POST /v1/telemetry/pipeline-run) is defined in
// execution_history_run_record.go; the mapper lives in
// execution_history_mapper.go. The retired PipelineRunRecord (the
// /v1/pipelines/runs wire shape) has been removed — see Issue
// The platform ingestion contract.

// PipelineEvent is the in-binary representation of a pipeline lifecycle event.
// emitPipelineEventSync maps it to the platform's POST /v1/pipelines/events wire
// contract (camelCase `type`/`runId`, per-type fields) — see buildEventWire.
// Fields beyond the core four are per-event-type and optional.
type PipelineEvent struct {
	RunID         string                 `json:"run_id,omitempty"`
	IssueNumber   int                    `json:"issue_number"`
	EventType     string                 `json:"event_type"` // stage_started | stage_completed | stage_error | pipeline_done
	Stage         string                 `json:"stage"`
	Timestamp     time.Time              `json:"timestamp"`
	Metadata      map[string]interface{} `json:"metadata,omitempty"`
	SchemaVersion string                 `json:"schema_version"`

	// Run-creation context (stage_started) — lets the platform materialise a
	// status='running' row for the live Pipelines view (#1047).
	Repo   string `json:"-"`
	Origin string `json:"-"`

	// Visibility is state.VisibilityPrivate for a run its creator chose to
	// keep private (#2400), sent on EVERY event type so the service never
	// receives a record of a private run without it; empty (omitted, read as
	// team) otherwise.
	Visibility string `json:"-"`

	// Branch + perf mode (stage_started) — surface the feature branch and the
	// performance-mode badge on the in-flight 'running' row. Branch is empty on
	// the first stage (issue-pickup hasn't resolved it yet); the platform
	// enriches the row on a later stage_started. Mode must already be in the
	// dashboard's efficiency|elevated|maximum vocabulary (mapped at the emit
	// site); empty when unresolvable (e.g. the premium 'frontier' tier) so it's
	// omitted from the wire rather than sent as an unrenderable value.
	Branch string `json:"-"`
	Mode   string `json:"-"`

	// Per-type measurements surfaced as first-class fields for the platform
	// contract. DurationMs (stage_completed); TotalDurationMs + StagesRun +
	// Success (pipeline_done). Zero/nil when not applicable.
	DurationMs      int
	TotalDurationMs int
	StagesRun       []string
	Success         *bool

	// Per-stage token/cost measurements (#233). On stage_progress these carry
	// the LIVE in-stage estimate: InputTokens/CacheReadTokens are latest-wins
	// snapshots of the growing context, OutputTokens is summed per-turn, and
	// CostUsd is the pricing-table-computed estimate. On stage_completed they
	// carry the authoritative terminal totals. Zero when not applicable.
	InputTokens     int
	OutputTokens    int
	CacheReadTokens int
	CostUsd         float64

	// Phase is the in-stage phase transition a stage_progress event reports
	// (#3455, platform #1797). Sent only on stage_progress and only when it is
	// inside the contract; nil on every other event.
	Phase *PipelinePhase

	// PRNumber/PRURL report the run's pull request on any event type once
	// pr-create has opened or reused one (#3455, platform #1799). Zero/empty
	// until then; an omitted value never clears the stored one.
	PRNumber int
	PRURL    string

	// EstimatedCostUsd/EstimateBasis carry the pre-flight estimate on the
	// run's first stage_started only (#3455). nil/empty when no estimate was
	// computed. Scheduler-driven runs send only the whole-run historical-p75
	// cohort, when it qualifies (#3496).
	EstimatedCostUsd *float64
	EstimateBasis    string
}

// PipelinePhase is one in-stage phase transition (#3455). Index is 1-based,
// matching the platform contract (`index >= 1`, `total >= index`); emitters
// convert the tree's 0-based phase indexes with PhaseFromZeroBased.
type PipelinePhase struct {
	Name   string
	Index  int
	Total  int
	Status string // started | completed | failed | skipped
}

// Platform contract bounds for the optional run-fact fields (#3455).
const (
	phaseNameMaxLen    = 120
	phaseIndexMax      = 1000
	progressMessageMax = 200
	// progressFallback is the activity line of a stage with no phase yet.
	progressFallback    = "in progress"
	prURLMaxLen         = 2048
	estimateMaxUsd      = 2000
	estimateBasisMaxLen = 40
)

// phaseStatuses is the platform's phase status enum.
var phaseStatuses = map[string]bool{
	"started": true, "completed": true, "failed": true, "skipped": true,
}

// PhaseTransition is a local in-stage phase transition (#3496). Go emitters
// use the constants below, so a misspelt transition fails to compile instead
// of silently mapping to "not sent". The extension's wire EventType string is
// converted once, at the IPC boundary.
type PhaseTransition string

// The phase transitions PhaseStatusFor reports. The past-tense forms are the
// marker vocabulary; the imperative forms are PhaseReporter's.
const (
	PhaseStart    PhaseTransition = "start"
	PhaseComplete PhaseTransition = "complete"
	PhasePassed   PhaseTransition = "passed"
	PhaseFail     PhaseTransition = "fail"
	PhaseFailed   PhaseTransition = "failed"
	PhaseSkip     PhaseTransition = "skip"
	PhaseSkipped  PhaseTransition = "skipped"
)

// PhaseStatusFor maps a local phase transition onto the platform's phase
// status. Only start, completion, failure and skip are reported; the
// evidence-only transitions (unreported, observed, superseded) return false.
func PhaseStatusFor(transition PhaseTransition) (string, bool) {
	switch transition {
	case PhaseStart:
		return "started", true
	case PhaseComplete, PhasePassed:
		return "completed", true
	case PhaseFail, PhaseFailed:
		return "failed", true
	case PhaseSkip, PhaseSkipped:
		return "skipped", true
	}
	return "", false
}

// PhaseFromZeroBased builds the wire phase from a 0-based phase index, the
// convention of skill markers and PhaseReporter. Returns nil when the
// transition is not reported or the result would fall outside the contract,
// so the caller sends nothing rather than an event the platform rejects.
func PhaseFromZeroBased(name string, index, total int, transition PhaseTransition) *PipelinePhase {
	status, ok := PhaseStatusFor(transition)
	if !ok {
		return nil
	}
	p := &PipelinePhase{Name: name, Index: index + 1, Total: total, Status: status}
	if !p.valid() {
		return nil
	}
	return p
}

// valid reports whether the phase satisfies the platform contract.
func (p *PipelinePhase) valid() bool {
	return p != nil && p.Name != "" && phaseStatuses[p.Status] &&
		p.Index >= 1 && p.Index <= p.Total && p.Total <= phaseIndexMax
}

// Label renders the phase as the run's latest-activity line, e.g.
// "implementation (8/17) started".
func (p *PipelinePhase) Label() string {
	return fmt.Sprintf("%s (%d/%d) %s", p.Name, p.Index, p.Total, p.Status)
}

// prPathRE is the path of a GitHub pull request page: /<owner>/<repo>/pull/<N>.
var prPathRE = regexp.MustCompile(`^/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/pull/([1-9][0-9]*)$`)

// PRNumberFromURL parses the pull request number from a GitHub PR URL, or 0
// when prURL is not one: https, host github.com, path /<owner>/<repo>/pull/<N>.
// The URL comes from the agent-written pr-<N>.json, so anything else is
// refused rather than shown as a link on the hosted run view.
func PRNumberFromURL(prURL string) int {
	u, err := url.Parse(prURL)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return 0
	}
	m := prPathRE.FindStringSubmatch(u.Path)
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// StampPR puts the run's pull request on event (#3455): the URL and the number
// parsed from it. A URL that is not a GitHub pull request page leaves the
// event untouched, so every emitter can call it unconditionally.
func StampPR(event *PipelineEvent, prURL string) {
	if event == nil {
		return
	}
	n := PRNumberFromURL(prURL)
	if n == 0 {
		return
	}
	event.PRURL = prURL
	event.PRNumber = n
}

// pipelineStages is the exact stage set the platform's /v1/pipelines/events
// contract accepts (Zod `z.enum(PIPELINE_STAGES)`). Bookend and internal stages
// (init, pipeline-start, pipeline-finish, spike-materialize) are excluded:
// sending one fails the platform's enum validation and drops the event.
var pipelineStages = map[string]bool{
	string(state.StageIssuePickup):     true,
	string(state.StageFeaturePlanning): true,
	string(state.StageFeatureDev):      true,
	string(state.StageFeatureValidate): true,
	string(state.StagePRCreate):        true,
	string(state.StagePRMerge):         true,
}

// IsPipelineStage reports whether the platform's stage enum accepts stage.
func IsPipelineStage(stage string) bool { return pipelineStages[stage] }

// PhaseProgressEvent builds the stage_progress event for one in-stage phase
// transition (#3455). index is 0-based, as skill markers and PhaseReporter
// number phases; the wire is 1-based. Returns false when there is nothing to
// send: no run id, a stage outside the platform enum, a transition the
// platform does not record (unreported, observed, superseded), or a phase
// outside the contract.
func PhaseProgressEvent(runID, repo string, issue int, stage, name string, index, total int, transition PhaseTransition, now time.Time) (PipelineEvent, bool) {
	if runID == "" || !IsPipelineStage(stage) {
		return PipelineEvent{}, false
	}
	phase := PhaseFromZeroBased(name, index, total, transition)
	if phase == nil {
		return PipelineEvent{}, false
	}
	return PipelineEvent{
		RunID:         runID,
		Repo:          repo,
		IssueNumber:   issue,
		EventType:     "stage_progress",
		Stage:         stage,
		Timestamp:     now,
		SchemaVersion: "1",
		Phase:         phase,
	}, true
}

// QueueSyncItem is one entry in a machine's queue snapshot pushed to
// PUT /v1/queue/sync. Mirrors the platform's SyncQueueItemSchema. Priority is
// one of critical|high|medium|low; Status is one of pending|processing.
type QueueSyncItem struct {
	IssueNumber  int    `json:"issueNumber"`
	Position     int    `json:"position"`
	Priority     string `json:"priority,omitempty"`
	Status       string `json:"status"`
	RepoFullName string `json:"repoFullName,omitempty"`
	Title        string `json:"title,omitempty"`
	// Visibility is "private" for an item whose run its creator chose to keep
	// private (#2400), omitted for team.
	Visibility string `json:"visibility,omitempty"`
}

// QueueSyncPayload is the body for PUT /v1/queue/sync — a single machine's full
// queue snapshot. The platform replaces all rows for (account, machineId) with
// these items, so the dashboard reflects exactly the local queue-state.json.
type QueueSyncPayload struct {
	MachineID string          `json:"machineId"`
	Origin    string          `json:"origin"`
	Items     []QueueSyncItem `json:"items"`
}

// AnalyticsService handles fire-and-forget analytics ingestion with local buffering.
type AnalyticsService struct {
	client     *Client
	mu         sync.Mutex
	buffer     []AnalyticsEvent            // Ingest-path retries
	runQueue   []ExecutionHistoryRunRecord // PushPipelineRun retries
	eventQueue []PipelineEvent             // EmitPipelineEvent retries

	// eventRejectStatus is the HTTP status of the permanent rejection already
	// reported for the pipeline-events endpoint, and eventRejectDropped counts
	// the events dropped since. A permanent refusal (401/403/…) applies to
	// every event equally, so it is stated once instead of once per event per
	// flush tick (#1103).
	eventRejectStatus  int
	eventRejectDropped int

	// ingestRejectStatus / ingestRejectDropped are the same once-per-status
	// bookkeeping for POST /v1/analytics/events: a 4xx there is a contract
	// verdict, and replaying it from the buffer every flush tick is how a
	// mismatched body became a steady stream of 422s.
	ingestRejectStatus  int
	ingestRejectDropped int

	// sendGate, when set, decides whether anything may be sent at all: every
	// write path (Ingest, PushPipelineRun, EmitPipelineEvent, SyncQueue,
	// SyncTelemetry) and every buffered flush asks it first. The daemon sets
	// it to its telemetry consent (the cloud opted in, telemetry on, the
	// editor's consent not withdrawn); nil, as the CLI's explicit backfill
	// leaves it, means allowed. See SetSendGate.
	sendGate atomic.Pointer[func() bool]
	// runGate, when set, is asked on top of sendGate before a completed-run
	// record is sent or flushed: the editor's pipeline-run stream. See
	// SetRunGate.
	runGate atomic.Pointer[func() bool]

	// phases coalesces phase-bearing stage_progress events per run (#3455);
	// created on first use by phaseCoalescer.
	phasesOnce sync.Once
	phases     *phaseCoalescer
}

const (
	analyticsFlushInterval = 30 * time.Second
	maxBufferSize          = 500
)

// NewAnalyticsService creates an analytics ingestion service.
func NewAnalyticsService(client *Client) *AnalyticsService {
	return &AnalyticsService{
		client: client,
	}
}

// SetSendGate installs the consent check every write path and every flush
// asks before anything leaves the machine. With the gate closed, a write is
// dropped rather than buffered, and a flush drops whatever is buffered, so
// turning telemetry off also stops what was already queued. nil removes the
// gate (everything allowed).
func (s *AnalyticsService) SetSendGate(gate func() bool) {
	if gate == nil {
		s.sendGate.Store(nil)
		return
	}
	s.sendGate.Store(&gate)
}

// sendAllowed reports whether the gate (if any) allows sending now.
func (s *AnalyticsService) sendAllowed() bool {
	gate := s.sendGate.Load()
	return gate == nil || (*gate)()
}

// SetRunGate installs the check a completed-run record asks on top of the
// send gate (PushPipelineRun, SyncTelemetry and the flush of buffered
// records): the daemon sets it to the editor's pipeline-run stream. With it
// closed a record is dropped, not buffered, and buffered records are dropped
// at the next flush. nil removes it.
func (s *AnalyticsService) SetRunGate(gate func() bool) {
	if gate == nil {
		s.runGate.Store(nil)
		return
	}
	s.runGate.Store(&gate)
}

// runsAllowed reports whether a completed-run record may be sent now.
func (s *AnalyticsService) runsAllowed() bool {
	if !s.sendAllowed() {
		return false
	}
	gate := s.runGate.Load()
	return gate == nil || (*gate)()
}

// dropBuffered discards every buffered batch, run record and event, and
// reports how many there were.
func (s *AnalyticsService) dropBuffered() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.buffer) + len(s.runQueue) + len(s.eventQueue)
	s.buffer, s.runQueue, s.eventQueue = nil, nil, nil
	return n
}

// Ingest sends analytics events to POST /v1/analytics/events, one request
// per event. Offline, or on a transient failure (transport error, 429, 5xx),
// the event is buffered for the next flush; a permanent refusal (any other
// 4xx) drops it, because re-sending the same body cannot change the answer.
func (s *AnalyticsService) Ingest(ctx context.Context, events []AnalyticsEvent) {
	if !s.sendAllowed() {
		return
	}
	for i, e := range events {
		if !s.client.IsOnline() {
			s.bufferEvent(e)
			continue
		}
		if _, retry := s.sendOrBuffer(ctx, e); retry {
			// The platform is unreachable or busy: keep the rest for the
			// next flush rather than spend a request on each now.
			for _, rest := range events[i+1:] {
				s.bufferEvent(rest)
			}
			return
		}
	}
}

// sendOrBuffer posts one event and settles its outcome: sent, buffered for
// retry, or dropped as permanently rejected. It reports whether it was sent,
// and whether it was buffered because the failure is worth retrying (the
// caller then stops sending until the next flush).
func (s *AnalyticsService) sendOrBuffer(ctx context.Context, e AnalyticsEvent) (sent, retry bool) {
	err := s.ingestEventSync(ctx, e)
	if err == nil {
		return true, false
	}
	var rejected *analyticsRejectedError
	if errors.As(err, &rejected) {
		s.dropRejectedAnalyticsEvent(rejected)
		return false, false
	}
	s.bufferEvent(e)
	return false, true
}

// analyticsRejectedError is a refusal of an analytics event that re-sending
// cannot fix: a 4xx other than 429 (422 contract, 400 body, 401/403 auth), or
// an event the route would refuse, caught before it is sent (status 0).
type analyticsRejectedError struct {
	status int
	detail string
}

func (e *analyticsRejectedError) Error() string {
	if e.status == 0 {
		return "analytics event not sent: " + e.detail
	}
	return fmt.Sprintf("analytics event: server returned %d (permanent — not retrying): %s", e.status, e.detail)
}

// ingestEventSync posts one event to POST /v1/analytics/events. It returns
// nil on any 2xx, *analyticsRejectedError on a permanent refusal, and a plain
// error for anything worth retrying.
func (s *AnalyticsService) ingestEventSync(ctx context.Context, e AnalyticsEvent) error {
	if e.Type == "" {
		// The route requires a non-empty eventType; don't spend a request on
		// a guaranteed 422.
		return &analyticsRejectedError{detail: "empty event type"}
	}
	body, err := json.Marshal(buildAnalyticsEventWire(e))
	if err != nil {
		return &analyticsRejectedError{detail: fmt.Sprintf("marshal: %v", err)}
	}
	resp, err := s.client.api.AnalyticsIngestWithBodyWithResponse(ctx, "application/json", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("analytics event POST: %w", err)
	}
	code := resp.StatusCode()
	switch {
	case code >= 200 && code < 300:
		return nil
	case code >= 400 && code < 500 && code != http.StatusTooManyRequests:
		return &analyticsRejectedError{status: code, detail: truncate(strings.TrimSpace(string(resp.Body)), 300)}
	default:
		return fmt.Errorf("analytics event: server returned %d", code)
	}
}

// dropRejectedAnalyticsEvent discards a permanently-refused event, logging
// the refusal (with the server's reason) once per status and counting the
// rest, so a contract mismatch is stated plainly instead of repeated forever.
func (s *AnalyticsService) dropRejectedAnalyticsEvent(rejected *analyticsRejectedError) {
	s.mu.Lock()
	first := s.ingestRejectStatus != rejected.status
	if first {
		s.ingestRejectStatus = rejected.status
		s.ingestRejectDropped = 1
	} else {
		s.ingestRejectDropped++
	}
	s.mu.Unlock()
	if first {
		log.Printf("platform: dropping analytics event — %v. Later events refused the same way are dropped without a log line.", rejected)
	}
}

// bufferEvent stores an event locally for a later flush.
func (s *AnalyticsService) bufferEvent(e AnalyticsEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.buffer) >= maxBufferSize {
		// Drop oldest to prevent unbounded growth
		s.buffer = s.buffer[1:]
	}
	s.buffer = append(s.buffer, e)
}

// FlushBuffered pushes all buffered events to the platform. With the send
// gate closed it drops them instead: they were queued while sending was
// allowed, and must not leave once it is not.
func (s *AnalyticsService) FlushBuffered(ctx context.Context) int {
	if !s.sendAllowed() {
		if n := s.dropBuffered(); n > 0 {
			log.Printf("analytics: dropped %d buffered items — sending is off", n)
		}
		return 0
	}
	if !s.client.IsOnline() {
		return 0
	}

	s.mu.Lock()
	pending := s.buffer
	s.buffer = nil
	s.mu.Unlock()

	flushed := 0
	for i, e := range pending {
		sent, retry := s.sendOrBuffer(ctx, e)
		if sent {
			flushed++
		}
		if retry {
			// One transient failure (transport error, 429, 5xx) ends this
			// flush: the rest wait for the next tick instead of each costing
			// a request against a platform that is down or rate-limiting.
			for _, rest := range pending[i+1:] {
				s.bufferEvent(rest)
			}
			break
		}
	}

	// Flush buffered pipeline run records — or drop them, once the run gate
	// (the editor's pipeline-run stream) has closed.
	s.mu.Lock()
	pendingRuns := make([]ExecutionHistoryRunRecord, len(s.runQueue))
	copy(pendingRuns, s.runQueue)
	s.runQueue = nil
	s.mu.Unlock()
	if len(pendingRuns) > 0 && !s.runsAllowed() {
		log.Printf("analytics: dropped %d buffered run records — the pipeline-run stream is off", len(pendingRuns))
		pendingRuns = nil
	}

	for _, run := range pendingRuns {
		if err := s.pushPipelineRunSync(ctx, run); err != nil {
			log.Printf("platform: flush PushPipelineRun failed, re-queuing: %v", err)
			s.enqueueRun(run)
			continue
		}
		flushed++
	}

	// Flush buffered pipeline events
	s.mu.Lock()
	pendingEvents := make([]PipelineEvent, len(s.eventQueue))
	copy(pendingEvents, s.eventQueue)
	s.eventQueue = nil
	s.mu.Unlock()

	for _, event := range pendingEvents {
		if err := s.emitPipelineEventSync(ctx, event); err != nil {
			var rejected *eventRejectedError
			if errors.As(err, &rejected) {
				// Permanent: drop it rather than re-queuing it into the next tick.
				s.dropRejectedEvent(err, rejected.status)
				continue
			}
			log.Printf("platform: flush EmitPipelineEvent failed, re-queuing: %v", err)
			s.enqueueEvent(event)
			continue
		}
		flushed++
	}

	return flushed
}

// StartAutoFlush runs periodic buffer flushes in the background.
func (s *AnalyticsService) StartAutoFlush(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(analyticsFlushInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if n := s.FlushBuffered(ctx); n > 0 {
					log.Printf("analytics: flushed %d buffered events", n)
				}
			}
		}
	}()
}

// BufferedCount returns the number of buffered analytics events.
func (s *AnalyticsService) BufferedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.buffer)
}

// enqueueRun buffers an ExecutionHistoryRunRecord for later retry.
func (s *AnalyticsService) enqueueRun(run ExecutionHistoryRunRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.runQueue) >= maxBufferSize {
		s.runQueue = s.runQueue[1:]
	}
	s.runQueue = append(s.runQueue, run)
}

// enqueueEvent buffers a PipelineEvent for later retry.
func (s *AnalyticsService) enqueueEvent(event PipelineEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.eventQueue) >= maxBufferSize {
		s.eventQueue = s.eventQueue[1:]
	}
	s.eventQueue = append(s.eventQueue, event)
}

// RunQueueCount returns the number of buffered pipeline run records.
func (s *AnalyticsService) RunQueueCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.runQueue)
}

// EventQueueCount returns the number of buffered pipeline events.
func (s *AnalyticsService) EventQueueCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.eventQueue)
}

// UsageSummaryResult is the IPC-facing representation of analytics usage data.
// Maps from the platform's DashboardSummary (GET /v1/analytics/dashboard):
// TotalRuns/TotalTokens come from `usage`; Period is the bucket type. The
// extension's PlatformQuotaService renders only runs + tokens. SuccessRatePct
// and TotalCostUsd are not provided by this license-key endpoint and remain
// zero (sourced elsewhere, JWT-only, for the web dashboard).
type UsageSummaryResult struct {
	TotalRuns      int     `json:"totalRuns"`
	SuccessRatePct float64 `json:"successRatePct"`
	TotalCostUsd   float64 `json:"totalCostUsd"`
	TotalTokens    int     `json:"totalTokens"`
	Period         string  `json:"period"`
}

// PushPipelineRun pushes a completed pipeline run record to the platform's
// canonical telemetry sink, POST /v1/telemetry/pipeline-run (Issue
// This replaces the retired
// POST /v1/pipelines/runs sink). Fire-and-forget: launches a goroutine, logs
// errors, does not block the caller. Buffers the record for retry when
// offline or on HTTP failure.
func (s *AnalyticsService) PushPipelineRun(ctx context.Context, run ExecutionHistoryRunRecord) {
	if !s.runsAllowed() {
		return
	}
	go func() {
		if !s.client.IsOnline() {
			log.Printf("platform: PushPipelineRun buffered (offline), issue=%d", run.IssueNumber)
			s.enqueueRun(run)
			return
		}
		if err := s.pushPipelineRunSync(ctx, run); err != nil {
			log.Printf("platform: PushPipelineRun failed, buffered for retry: %v", err)
			s.enqueueRun(run)
		}
	}()
}

// pushPipelineRunMaxAttempts bounds how many times pushPipelineRunSync retries a
// single record when the platform returns 429 (rate limited). Bulk callers (the
// backfill) can post far more records than the platform's global request budget
// allows in one window, so each record may need to wait out a window.
const pushPipelineRunMaxAttempts = 6

// The wire body for POST /v1/telemetry/pipeline-run is a BARE JSON array of
// records (or a single bare record) — the shape the platform's canonical
// telemetry routes actually parse (`Array.isArray(body) ? body : [body]`).
// The previous `{"records": [...]}` envelope was silently rejected on every
// push: the route wrapped the envelope object itself as one "record", strict
// Zod validation failed it, and the 202 response reported the rejection in a
// body nobody read — zero telemetry ever ingested (#261).

// executionHistoryPushResponse mirrors the platform's 202 Accepted body for
// POST /v1/telemetry/pipeline-run — a per-record {accepted, rejected} report.
// A 202 status alone is NOT proof every record was accepted; the body must be
// parsed, mirroring TelemetryUploaderService.ts's identical handling.
type executionHistoryPushResponse struct {
	Accepted int `json:"accepted"`
	Rejected []struct {
		Index  int    `json:"index"`
		Reason string `json:"reason"`
	} `json:"rejected"`
}

// pushPipelineRunSync is the synchronous implementation called by PushPipelineRun.
// It retries on HTTP 429 (rate limited), honouring a Retry-After header when
// present, else exponential backoff — so bulk backfills ride out the platform's
// global per-minute request budget instead of dropping records.
//
// A record the platform rejects at the application level (reported inside a
// 2xx body's `rejected` array — see executionHistoryPushResponse) is a
// validation failure that will never succeed on retry (a poison message), so
// it is logged loudly and treated as terminal — NOT buffered for retry —
// mirroring TelemetryUploaderService.ts's identical handling.
func (s *AnalyticsService) pushPipelineRunSync(ctx context.Context, run ExecutionHistoryRunRecord) error {
	data, err := json.Marshal([]ExecutionHistoryRunRecord{run})
	if err != nil {
		return fmt.Errorf("marshal pipeline run record: %w", err)
	}

	for attempt := 0; attempt < pushPipelineRunMaxAttempts; attempt++ {
		req, err := s.client.newRequest(ctx, requestSpec{
			Op:      api.OpTelemetryIngestPipelineRun,
			Body:    data,
			Headers: map[string]string{"Content-Type": "application/json"},
		})
		if err != nil {
			return fmt.Errorf("create push pipeline run request: %w", err)
		}

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return fmt.Errorf("push pipeline run POST: %w", err)
		}
		status := resp.StatusCode
		retryAfter := resp.Header.Get("Retry-After")

		if status == http.StatusTooManyRequests {
			resp.Body.Close()
			wait := retryBackoff(attempt, retryAfter)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
			continue
		}
		if status >= 400 {
			resp.Body.Close()
			return fmt.Errorf("push pipeline run: server returned %d", status)
		}

		var body executionHistoryPushResponse
		decErr := json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if decErr != nil {
			// Unparseable 2xx body: the server returned success, so treat the
			// record as accepted rather than re-sending (matches
			// TelemetryUploaderService.ts's "assuming batch accepted").
			return nil
		}
		if len(body.Rejected) > 0 {
			log.Printf("platform: PushPipelineRun REJECTED by platform (issue=%d) — likely a producer/consumer schema or status-vocab skew; reason=%q — not retrying (poison message)",
				run.IssueNumber, body.Rejected[0].Reason)
		}
		return nil
	}
	return fmt.Errorf("push pipeline run: still rate limited (429) after %d attempts", pushPipelineRunMaxAttempts)
}

// retryBackoff returns how long to wait before retrying a 429. It honours a
// Retry-After header (integer seconds) when present, otherwise uses exponential
// backoff (1s, 2s, 4s, …) capped at 30s.
func retryBackoff(attempt int, retryAfter string) time.Duration {
	const cap = 30 * time.Second
	if secs, err := strconv.Atoi(strings.TrimSpace(retryAfter)); err == nil && secs > 0 {
		d := time.Duration(secs) * time.Second
		if d > cap {
			return cap
		}
		return d
	}
	d := time.Duration(1<<uint(attempt)) * time.Second
	if d > cap {
		return cap
	}
	return d
}

// eventRejectedError marks a pipeline event the platform refused for a reason
// re-sending cannot change: a 4xx other than 429 (401/403 entitlement, 400
// schema, 404 route). Buffering these is pure waste — every flush tick replays
// up to maxBufferSize guaranteed-failing POSTs and logs a line for each,
// burying every other signal in the daemon log (#1103). 429 keeps its retry
// semantics, and 5xx / transport errors stay retryable.
//
// This mirrors the poison-message handling pushPipelineRunSync already applies
// to application-level rejections; the event path simply never had it.
type eventRejectedError struct {
	status int
}

func (e *eventRejectedError) Error() string {
	return fmt.Sprintf("emit pipeline event: server returned %d (permanent — not retrying)", e.status)
}

// isPermanentEventRejection reports whether err is a refusal that re-sending
// cannot fix.
func isPermanentEventRejection(err error) bool {
	var rejected *eventRejectedError
	return errors.As(err, &rejected)
}

// noteEventRejection records a permanent rejection and reports whether this
// caller should log it. The first rejection for a given status is stated once,
// with the endpoint and the consequence; subsequent drops are counted so the
// suppression is itself visible rather than silent.
func (s *AnalyticsService) noteEventRejection(status int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.eventRejectStatus == status {
		s.eventRejectDropped++
		return false
	}
	s.eventRejectStatus = status
	s.eventRejectDropped = 1
	return true
}

// dropRejectedEvent discards a permanently-rejected event, stating the reason
// once per status rather than once per event.
func (s *AnalyticsService) dropRejectedEvent(err error, status int) {
	if s.noteEventRejection(status) {
		log.Printf("platform: pipeline-event ingest refused with HTTP %d — this is an authorization/contract verdict, not a transient failure. Dropping pipeline events for this endpoint instead of retrying them; the live Pipelines view will not update. Underlying error: %v",
			status, err)
	}
}

// EmitPipelineEvent sends a real-time pipeline event to POST /v1/pipelines/events.
// Fire-and-forget: launches a goroutine, logs errors, does not block the caller.
// Buffers the event for retry when offline or on HTTP failure. A phase-bearing
// stage_progress event goes through the per-run coalescer (#3455): it may be
// held for up to a second and replaced by a later phase of the same run.
func (s *AnalyticsService) EmitPipelineEvent(ctx context.Context, event PipelineEvent) {
	if !s.sendAllowed() {
		return
	}
	// A phase transition is coalesced per run (#3455): at most one POST per
	// second, the latest state winning. Every other event goes straight out.
	if event.EventType == "stage_progress" && event.Phase != nil {
		s.phaseCoalescer().submit(ctx, event)
		return
	}
	// A stage boundary supersedes a phase still held for the run, so a late
	// phase can never trail its stage's or run's terminal event. Token-only
	// stage_progress events leave it alone: the latest phase still wins.
	switch event.EventType {
	case "stage_started", "stage_completed", "stage_failed", "pipeline_done":
		s.phaseCoalescer().discard(event.RunID)
	}
	s.emitAsync(ctx, event)
}

// emitAsync is EmitPipelineEvent's send path: a goroutine that POSTs, buffering
// for retry when offline or on a transient failure.
func (s *AnalyticsService) emitAsync(ctx context.Context, event PipelineEvent) {
	go func() {
		if !s.client.IsOnline() {
			s.enqueueEvent(event)
			return
		}
		if err := s.emitPipelineEventSync(ctx, event); err != nil {
			var rejected *eventRejectedError
			if errors.As(err, &rejected) {
				s.dropRejectedEvent(err, rejected.status)
				return
			}
			log.Printf("platform: EmitPipelineEvent failed, buffered for retry: %v", err)
			s.enqueueEvent(event)
		}
	}()
}

// platformEventTypes are the event types POST /v1/pipelines/events accepts.
// Other (local-only) event types are skipped rather than POSTed and rejected.
var platformEventTypes = map[string]bool{
	"stage_started":   true,
	"stage_progress":  true,
	"stage_completed": true,
	"stage_error":     true,
	"pipeline_done":   true,
}

// buildEventWire maps a PipelineEvent to the platform's ingest contract
// (camelCase `type`/`runId`, per-type required fields). Returns nil for event
// types the platform does not model so the caller skips the POST. stage_started
// carries the run-creation context (issueNumber/repo/origin) that materialises
// the live `status='running'` row (#1047).
func buildEventWire(e PipelineEvent) map[string]interface{} {
	if !platformEventTypes[e.EventType] {
		return nil
	}
	w := map[string]interface{}{
		"type":  e.EventType,
		"runId": e.RunID,
		// The platform's Zod `z.string().datetime()` only accepts UTC with a
		// trailing 'Z' — it rejects numeric timezone offsets (e.g. "-06:00"),
		// which is what time.Time's default JSON marshaling emits in local time.
		// Normalise to UTC RFC3339 so every event validates. Without this, the
		// ingest endpoint 400s on "Invalid ISO datetime" and the run never
		// appears in the live Pipelines view.
		"timestamp": e.Timestamp.UTC().Format(time.RFC3339Nano),
	}
	// A private run's every event says so (#2400). The service raises the run
	// to private on any record that asks and never lowers it, so the run's
	// first event, and each one after, carries the field.
	if e.Visibility == state.VisibilityPrivate {
		w["visibility"] = state.VisibilityPrivate
	}
	// The run's pull request rides every event type once known (#3455). An
	// over-long URL, or one that is not a GitHub pull request page, is
	// omitted, never cut: a truncated URL is a wrong link.
	if e.PRNumber > 0 {
		w["prNumber"] = e.PRNumber
	}
	if PRNumberFromURL(e.PRURL) > 0 && len(e.PRURL) <= prURLMaxLen {
		w["prUrl"] = e.PRURL
	}
	switch e.EventType {
	case "stage_started":
		w["stage"] = e.Stage
		if e.IssueNumber > 0 {
			w["issueNumber"] = e.IssueNumber
		}
		if e.Repo != "" {
			w["repo"] = e.Repo
		}
		if e.Origin != "" {
			w["origin"] = e.Origin
		}
		// Branch + perf mode enrich the live 'running' row. Both optional: the
		// branch isn't known until issue-pickup completes, and `mode` is only
		// emitted when it maps to the dashboard's efficiency|elevated|maximum
		// vocabulary (the scheduler omits unresolvable modes like 'frontier').
		if e.Branch != "" {
			w["branch"] = e.Branch
		}
		if e.Mode != "" {
			w["mode"] = e.Mode
		}
		// The pre-flight estimate (#3455): stage_started only, per contract.
		if e.EstimatedCostUsd != nil && *e.EstimatedCostUsd >= 0 && *e.EstimatedCostUsd <= estimateMaxUsd {
			w["estimatedCostUsd"] = *e.EstimatedCostUsd
		}
		if e.EstimateBasis != "" {
			w["estimateBasis"] = truncate(e.EstimateBasis, estimateBasisMaxLen)
		}
	case "stage_progress":
		w["stage"] = e.Stage
		w["message"] = ProgressMessage(e)
		if e.Phase.valid() {
			w["phase"] = map[string]interface{}{
				"name":   truncate(e.Phase.Name, phaseNameMaxLen),
				"index":  e.Phase.Index,
				"total":  e.Phase.Total,
				"status": e.Phase.Status,
			}
		}
		// Live in-stage token/cost estimate (#233). Cumulative snapshot for the
		// in-flight stage: input/cacheRead latest-wins, output summed, cost
		// pricing-table-computed. Reconciled by the authoritative stage_completed
		// totals at stage end.
		w["inputTokens"] = e.InputTokens
		w["outputTokens"] = e.OutputTokens
		w["cacheReadTokens"] = e.CacheReadTokens
		w["costUsd"] = e.CostUsd
	case "stage_completed":
		w["stage"] = e.Stage
		w["durationMs"] = e.DurationMs
		// Authoritative final token/cost totals for the stage (#233), mirrored
		// from the terminal CLI `result` envelope. Same field names the
		// stage_progress case emits so the platform reconciles the live estimate
		// against these on completion.
		w["inputTokens"] = e.InputTokens
		w["outputTokens"] = e.OutputTokens
		w["cacheReadTokens"] = e.CacheReadTokens
		w["costUsd"] = e.CostUsd
	case "stage_error":
		// `stage` is nullable in the contract — send null when unknown.
		if e.Stage != "" {
			w["stage"] = e.Stage
		} else {
			w["stage"] = nil
		}
		w["errorCode"] = truncate(firstNonEmpty(metaString(e.Metadata, "error_code"), "STAGE_FAILED"), 100)
		w["message"] = truncate(firstNonEmpty(metaString(e.Metadata, "error"), "stage failed"), 2000)
		w["retryable"] = false
	case "pipeline_done":
		w["totalDurationMs"] = e.TotalDurationMs
		stages := e.StagesRun
		if stages == nil {
			stages = []string{}
		}
		w["stagesRun"] = stages
		if e.Success != nil {
			w["success"] = *e.Success
		}
	}
	return w
}

func metaString(m map[string]interface{}, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

// ProgressMessage is the run's latest-activity line a stage_progress event
// sends (#3455), never empty and capped at progressMessageMax runes. It is the first
// non-empty of the emitter's explicit message (on the IPC path the latest
// phase label, the latest tool step, or "<phase> · <tool step>"), the event's
// own phase label, and "<stage> in progress", so a
// model-driven stage reporting tokens before its first phase marker, or a
// skill that emits no markers, still says what is running.
func ProgressMessage(e PipelineEvent) string {
	msg := metaString(e.Metadata, "message")
	if msg == "" && e.Phase.valid() {
		msg = e.Phase.Label()
	}
	fallback := progressFallback
	if e.Stage != "" {
		fallback = e.Stage + " " + progressFallback
	}
	return truncate(firstNonEmpty(msg, fallback), progressMessageMax)
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// truncate caps a string to n runes (Zod .max() is on string length), keeping
// UTF-8 valid so the platform never rejects on an oversized field.
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// emitPipelineEventSync is the synchronous implementation of EmitPipelineEvent.
func (s *AnalyticsService) emitPipelineEventSync(ctx context.Context, event PipelineEvent) error {
	wire := buildEventWire(event)
	if wire == nil {
		// Local-only event type the platform does not accept — no-op.
		return nil
	}

	data, err := json.Marshal(wire)
	if err != nil {
		return fmt.Errorf("marshal pipeline event: %w", err)
	}

	req, err := s.client.newRequest(ctx, requestSpec{
		Op:      api.OpPipelineIngestEvent,
		Body:    data,
		Headers: map[string]string{"Content-Type": "application/json"},
	})
	if err != nil {
		return fmt.Errorf("create emit pipeline event request: %w", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("emit pipeline event POST: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		// A 4xx that is not 429 is a verdict about the request itself, not
		// about timing — re-sending it byte-for-byte cannot change the answer.
		if resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
			return &eventRejectedError{status: resp.StatusCode}
		}
		return fmt.Errorf("emit pipeline event: server returned %d", resp.StatusCode)
	}
	return nil
}

// SyncQueue mirrors a machine's queue snapshot to the platform via
// PUT /v1/queue/sync so the web dashboard shows live queued/working items.
// Fire-and-forget: launches a goroutine, logs errors, never blocks the caller.
//
// Unlike run records, queue snapshots are NOT buffered when offline: the queue
// is a latest-wins snapshot, and the next persistQueue() re-pushes current
// state — replaying a stale snapshot could overwrite newer cloud state. A
// no-op when the machine id is empty (sync scope is unresolved).
func (s *AnalyticsService) SyncQueue(ctx context.Context, payload QueueSyncPayload) {
	if payload.MachineID == "" || !s.sendAllowed() {
		return
	}
	go func() {
		if !s.client.IsOnline() {
			return
		}
		if err := s.syncQueueSync(ctx, payload); err != nil {
			log.Printf("platform: SyncQueue failed: %v", err)
		}
	}()
}

// syncQueueSync is the synchronous implementation called by SyncQueue.
func (s *AnalyticsService) syncQueueSync(ctx context.Context, payload QueueSyncPayload) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal queue sync payload: %w", err)
	}

	req, err := s.client.newRequest(ctx, requestSpec{
		Op:      api.OpQueueSync,
		Body:    data,
		Headers: map[string]string{"Content-Type": "application/json"},
	})
	if err != nil {
		return fmt.Errorf("create queue sync request: %w", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("queue sync PUT: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return fmt.Errorf("queue sync: server returned %d", resp.StatusCode)
	}
	return nil
}

// SyncTelemetryResult holds the outcome of a batch telemetry sync.
type SyncTelemetryResult struct {
	Synced int
	Failed int
	Errors []string
}

// syncThrottleInterval spaces out the per-record POSTs in SyncTelemetry so a
// large backfill stays under the platform's global per-minute request budget
// (~600/min). ~120ms ≈ 500/min steady state; the 429-retry in pushPipelineRunSync
// rides out any remaining bursts. Negligible for the small IPC sync path.
const syncThrottleInterval = 120 * time.Millisecond

// SyncTelemetry converts V2RunRecords to ExecutionHistoryRunRecords and
// pushes each to the platform's canonical telemetry sink synchronously —
// POST /v1/telemetry/pipeline-run (Issue
// This replaces the retired
// POST /v1/pipelines/runs sink). Returns counts of synced and failed records.
//
// The records are canonicalized first (CanonicalizeRuns) so duplicate records
// the local history writes per logical run fold into one, and pure-synthetic
// noise is dropped. Unlike the retired sink, this endpoint has no
// client-supplied run id to key an idempotent upsert on — the
// ExecutionHistoryRunRecordV4 schema carries no `runId` field at all, so the
// platform derives run identity itself from (repo, issueNumber, startedAt);
// this mirrors the VSCode extension's TelemetryUploaderService, which also
// sends no id (see pipelineRunV4Mapper.ts). accountID is likewise resolved
// server-side from the auth credential and is no longer a mapper input — the
// parameter was accepted here previously but every caller always passed nil.
func (s *AnalyticsService) SyncTelemetry(ctx context.Context, records []state.V2RunRecord, repo string) SyncTelemetryResult {
	var result SyncTelemetryResult
	if !s.sendAllowed() {
		result.Errors = append(result.Errors, "sending is off: the cloud is not enabled or telemetry is off")
		return result
	}
	if !s.runsAllowed() {
		result.Errors = append(result.Errors, "the pipeline-run telemetry stream is off")
		return result
	}
	canonical, _ := CanonicalizeRuns(records)

	for i, rec := range canonical {
		// Throttle between posts to stay under the platform's global per-minute
		// request budget; skipped before the first record. Abort cleanly (return
		// the partial result) if the caller's context is cancelled mid-sleep.
		if i > 0 {
			select {
			case <-ctx.Done():
				return result
			case <-time.After(syncThrottleInterval):
			}
		}

		// The mapper derives `retries` from rec.AttemptsUntilSuccess, which is
		// persisted on-disk (Issue #4172) and survives the backfill round-trip —
		// see retriesFromAttempts.
		runRecord, err := V2RunRecordToExecutionHistoryRunRecord(rec, ExecutionHistoryMapperInput{Repo: repo})
		if err != nil {
			result.Failed++
			result.Errors = append(result.Errors, fmt.Sprintf("issue %d: map record: %v", rec.IssueNumber, err))
			continue
		}

		if err := s.pushPipelineRunSync(ctx, runRecord); err != nil {
			result.Failed++
			result.Errors = append(result.Errors, fmt.Sprintf("issue %d: push: %v", rec.IssueNumber, err))
			continue
		}
		result.Synced++
	}
	return result
}

// CostAnalyticsResult is the IPC-facing representation of platform cost analytics data.
// Maps from the platform's GET /v1/analytics/cost response.
type CostAnalyticsResult struct {
	TotalInputTokens  int    `json:"totalInputTokens"`
	TotalOutputTokens int    `json:"totalOutputTokens"`
	TotalTokens       int    `json:"totalTokens"`
	TotalCostUsd      string `json:"totalCostUsd"`
	Breakdown         struct {
		ByModel []struct {
			ModelId string `json:"modelId"`
			CostUsd string `json:"costUsd"`
			Tokens  int    `json:"tokens"`
		} `json:"byModel"`
		ByProject []struct {
			ProjectId *string `json:"projectId"`
			CostUsd   string  `json:"costUsd"`
		} `json:"byProject"`
		ByDay []struct {
			Date    string `json:"date"`
			CostUsd string `json:"costUsd"`
		} `json:"byDay"`
	} `json:"breakdown"`
}

// toRFC3339Bound normalises a caller-supplied window bound to the RFC 3339
// date-time the platform's /v1/analytics/cost schema declares for startDate and
// endDate.
//
// The endpoint validates both as `format: date-time`, so a bare calendar date
// ("2026-07-23") is rejected with 422 — which the extension surfaced to the
// user as "The platform returned an error (HTTP 422) ... This may be transient
// — retry", a retry that could never succeed because nothing about it was
// transient. The dashboard genuinely wants whole days, so widen rather than
// truncate: a start bound becomes the first instant of that day and an end
// bound the last, keeping the requested day inclusive at both ends.
//
// A value that already carries a time is passed through untouched, and an
// unparseable one is passed through as well — the server is the authority on
// its own contract, and silently dropping a filter would answer the wrong
// question rather than report an error.
func toRFC3339Bound(value string, endOfDay bool) string {
	if value == "" {
		return ""
	}
	day, err := time.Parse("2006-01-02", value)
	if err != nil {
		return value
	}
	if endOfDay {
		day = day.Add(24*time.Hour - time.Nanosecond)
	}
	return day.UTC().Format(time.RFC3339Nano)
}

// GetCostAnalytics fetches cost analytics from GET /v1/analytics/cost.
// startDate and endDate are optional ISO 8601 date strings (e.g., "2026-04-01").
// Returns an empty result if offline.
func (s *AnalyticsService) GetCostAnalytics(ctx context.Context, startDate, endDate string) (*CostAnalyticsResult, error) {
	if !s.client.IsOnline() {
		return &CostAnalyticsResult{}, nil
	}

	query := url.Values{}
	if v := toRFC3339Bound(startDate, false); v != "" {
		query.Set("startDate", v)
	}
	if v := toRFC3339Bound(endDate, true); v != "" {
		query.Set("endDate", v)
	}

	req, err := s.client.newRequest(ctx, requestSpec{Op: api.OpAnalyticsCost, Query: query})
	if err != nil {
		return nil, fmt.Errorf("create cost analytics request: %w", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get cost analytics: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("get cost analytics: server returned %d", resp.StatusCode)
	}

	var result CostAnalyticsResult
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode cost analytics response: %w", err)
	}
	return &result, nil
}

// AnalyticsHealthFinding is a single finding from a health dimension (#3318).
type AnalyticsHealthFinding struct {
	Severity       string `json:"severity"`
	Title          string `json:"title"`
	Description    string `json:"description"`
	Recommendation string `json:"recommendation"`
	IssueNumber    *int   `json:"issue_number,omitempty"`
}

// AnalyticsHealthDimension is a scored dimension from the health response (#3318).
type AnalyticsHealthDimension struct {
	Name     string                   `json:"name"`
	Score    float64                  `json:"score"`
	Label    string                   `json:"label"`
	Findings []AnalyticsHealthFinding `json:"findings"`
}

// AnalyticsHealthResult is the IPC-facing representation of GET /v1/analytics/health (#3318).
//
// This is the dashboard/webview shape (overall_score + a dimensions array).
// It is NOT the platform wire: GET /v1/analytics/health returns PipelineHealthScore
// (compositeScore + seven named camelCase dimensions). GetAnalyticsHealth maps
// the wire into this struct. Decoding the wire straight into these tags yields
// zeros and a nil dimensions slice, which used to leave the Health tab stuck
// on its loading state.
type AnalyticsHealthResult struct {
	OverallScore float64                    `json:"overall_score"`
	Dimensions   []AnalyticsHealthDimension `json:"dimensions"`
	GeneratedAt  string                     `json:"generated_at"`
	PeriodDays   int                        `json:"period_days"`
	TotalRuns    int                        `json:"total_runs"`
}

// healthDimensionWire is one named dimension on the platform PipelineHealthScore.
type healthDimensionWire struct {
	Score           float64  `json:"score"`
	Grade           string   `json:"grade"`
	Findings        []string `json:"findings"`
	Recommendations []string `json:"recommendations"`
}

// pipelineHealthScoreWire is the live GET /v1/analytics/health body
// (OpenAPI PipelineHealthScore). Dimension fields are pointers so a
// response that only carries the composite fields still decodes.
type pipelineHealthScoreWire struct {
	CompositeScore      float64              `json:"compositeScore"`
	CompositeGrade      string               `json:"compositeGrade"`
	ComputedAt          string               `json:"computedAt"`
	PeriodDays          int                  `json:"periodDays"`
	TotalRunsAnalyzed   int                  `json:"totalRunsAnalyzed"`
	TokenEconomics      *healthDimensionWire `json:"tokenEconomics"`
	CostHealth          *healthDimensionWire `json:"costHealth"`
	StageEffectiveness  *healthDimensionWire `json:"stageEffectiveness"`
	ModelRouting        *healthDimensionWire `json:"modelRouting"`
	Reliability         *healthDimensionWire `json:"reliability"`
	SelfImprovementLoop *healthDimensionWire `json:"selfImprovementLoop"`
	PipelineVelocity    *healthDimensionWire `json:"pipelineVelocity"`
}

// healthDimensionOrder is the seven-dimension order the platform documents
// (and the dashboard Health tab renders). Keep it in this file so a new
// dimension cannot be added to the wire struct and silently dropped from IPC.
var healthDimensionOrder = []struct {
	name  string
	label string
	get   func(pipelineHealthScoreWire) *healthDimensionWire
}{
	{
		name:  "token_economics",
		label: "Token Economics",
		get:   func(w pipelineHealthScoreWire) *healthDimensionWire { return w.TokenEconomics },
	},
	{
		name:  "cost_health",
		label: "Cost Health",
		get:   func(w pipelineHealthScoreWire) *healthDimensionWire { return w.CostHealth },
	},
	{
		name:  "stage_effectiveness",
		label: "Stage Effectiveness",
		get:   func(w pipelineHealthScoreWire) *healthDimensionWire { return w.StageEffectiveness },
	},
	{
		name:  "model_routing",
		label: "Model Routing",
		get:   func(w pipelineHealthScoreWire) *healthDimensionWire { return w.ModelRouting },
	},
	{
		name:  "reliability",
		label: "Reliability",
		get:   func(w pipelineHealthScoreWire) *healthDimensionWire { return w.Reliability },
	},
	{
		name:  "self_improvement_loop",
		label: "Self-Improvement Loop",
		get:   func(w pipelineHealthScoreWire) *healthDimensionWire { return w.SelfImprovementLoop },
	},
	{
		name:  "pipeline_velocity",
		label: "Pipeline Velocity",
		get:   func(w pipelineHealthScoreWire) *healthDimensionWire { return w.PipelineVelocity },
	},
}

func healthGradeSeverity(grade string) string {
	switch strings.ToUpper(strings.TrimSpace(grade)) {
	case "F":
		return "critical"
	case "D":
		return "high"
	case "C":
		return "warning"
	default:
		return "info"
	}
}

func mapHealthFindings(dim healthDimensionWire) []AnalyticsHealthFinding {
	n := len(dim.Findings)
	if len(dim.Recommendations) > n {
		n = len(dim.Recommendations)
	}
	out := make([]AnalyticsHealthFinding, 0, n)
	severity := healthGradeSeverity(dim.Grade)
	for i := 0; i < n; i++ {
		finding := AnalyticsHealthFinding{Severity: severity}
		if i < len(dim.Findings) {
			finding.Title = dim.Findings[i]
			finding.Description = dim.Findings[i]
		}
		if i < len(dim.Recommendations) {
			finding.Recommendation = dim.Recommendations[i]
			if finding.Title == "" {
				finding.Title = dim.Recommendations[i]
				finding.Description = dim.Recommendations[i]
			}
		}
		if finding.Title == "" {
			continue
		}
		out = append(out, finding)
	}
	return out
}

func mapPipelineHealthScore(wire pipelineHealthScoreWire) AnalyticsHealthResult {
	dims := make([]AnalyticsHealthDimension, 0, len(healthDimensionOrder))
	for _, meta := range healthDimensionOrder {
		src := meta.get(wire)
		if src == nil {
			continue
		}
		dims = append(dims, AnalyticsHealthDimension{
			Name:     meta.name,
			Score:    src.Score,
			Label:    meta.label,
			Findings: mapHealthFindings(*src),
		})
	}
	return AnalyticsHealthResult{
		OverallScore: wire.CompositeScore,
		Dimensions:   dims,
		GeneratedAt:  wire.ComputedAt,
		PeriodDays:   wire.PeriodDays,
		TotalRuns:    wire.TotalRunsAnalyzed,
	}
}

// GetAnalyticsHealth fetches the 7-dimension health score from GET /v1/analytics/health.
// Returns an empty result if offline.
//
// The operation is behind the platform's jwtMiddleware (api.OpAnalyticsHealth
// declares api.SecurityUserJWT), so a client holding only a license key is
// refused by newRequest with ErrCredentialInsufficient rather than being sent
// to collect a 401.
func (s *AnalyticsService) GetAnalyticsHealth(ctx context.Context) (*AnalyticsHealthResult, error) {
	if !s.client.IsOnline() {
		return &AnalyticsHealthResult{Dimensions: []AnalyticsHealthDimension{}}, nil
	}

	req, err := s.client.newRequest(ctx, requestSpec{Op: api.OpAnalyticsHealth})
	if err != nil {
		return nil, fmt.Errorf("create analytics health request: %w", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get analytics health: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("get analytics health: server returned %d", resp.StatusCode)
	}

	var wire pipelineHealthScoreWire
	if err := json.NewDecoder(resp.Body).Decode(&wire); err != nil {
		return nil, fmt.Errorf("decode analytics health response: %w", err)
	}
	result := mapPipelineHealthScore(wire)
	return &result, nil
}

// RunsStageEntry holds per-stage detail for a single pipeline run.
//
// GET /v1/analytics/runs is a list projection and carries no per-stage
// breakdown, so this stays empty on that path. The type is retained because
// the IPC result shape is shared with the run-detail rendering in the Runs
// tab's expandable row.
type RunsStageEntry struct {
	Name            string `json:"name"`
	Model           string `json:"model"`
	DurationMs      int64  `json:"duration_ms"`
	InputTokens     int    `json:"input_tokens"`
	OutputTokens    int    `json:"output_tokens"`
	CostUsd         string `json:"cost_usd"`
	RetryCount      int    `json:"retry_count"`
	FailureCategory string `json:"failure_category,omitempty"`
}

// RunsEntry is a single row in the runs list returned by GET /v1/analytics/runs.
type RunsEntry struct {
	IssueNumber  int              `json:"issue_number"`
	Title        string           `json:"title"`
	Branch       string           `json:"branch"`
	Outcome      string           `json:"outcome"`
	DurationMs   int64            `json:"duration_ms"`
	TotalCostUsd string           `json:"total_cost_usd"`
	StartedAt    string           `json:"started_at"`
	Stages       []RunsStageEntry `json:"stages,omitempty"`
}

// AnalyticsRunsResult is the IPC-facing representation of GET /v1/analytics/runs.
//
// HasMore is DERIVED from NextCursor rather than read off the wire: the
// endpoint's keyset pagination signals "there is another page" solely by
// emitting a cursor, and there is no total — see the decode note on
// analyticsRunsWire for why the previous `total_count` field could never have
// been populated.
type AnalyticsRunsResult struct {
	Entries    []RunsEntry `json:"entries"`
	NextCursor string      `json:"next_cursor,omitempty"`
	HasMore    bool        `json:"has_more"`
}

// analyticsRunsWire is the live GET /v1/analytics/runs body.
//
// IMPORTANT — the platform's published OpenAPI document is WRONG for this
// operation, and this struct deliberately follows the implementation instead.
//
// `/docs/openapi.json` declares the 200 body as
// `{items: [...], has_more: bool, next_cursor: string|null}`. The route does
// not build that envelope: it returns its query service's ListRunsResult
// verbatim, which is `{runs: [...], nextCursor: string|null}`. The platform's
// own route tests assert `json.runs` and `json.nextCursor`, so the spec — a
// hand-authored overlay, not a generated one — is the artifact that drifted.
//
// This matters beyond one field rename. The working rule that produced the
// preceding fixes in this class was "trust the published contract over our
// stubs"; that rule is necessary but not sufficient. A hand-written spec is a
// stub too, and the only authority that cannot drift is what the server
// actually returns. Decoding `items` here would have left the Runs tab exactly
// as empty as decoding `entries` did.
type analyticsRunsWire struct {
	Runs       []runListItemWire `json:"runs"`
	NextCursor *string           `json:"nextCursor"`
}

// runListItemWire is one row of the runs list projection (the platform's
// RunListItem). Nullable columns are pointers so a partially-populated row
// still decodes rather than failing the whole page.
type runListItemWire struct {
	RunID           string  `json:"runId"`
	IssueNumber     int     `json:"issueNumber"`
	RepoFullName    string  `json:"repoFullName"`
	Branch          *string `json:"branch"`
	Status          *string `json:"status"`
	OutcomeType     *string `json:"outcomeType"`
	StartedAt       string  `json:"startedAt"`
	CompletedAt     *string `json:"completedAt"`
	TotalDurationMs *int64  `json:"totalDurationMs"`
	Cost            *int64  `json:"cost"`
	IssueTitle      *string `json:"issueTitle"`
}

// runsMicroDollarsPerUSD is the platform's cost encoding on pipeline_runs.cost
// (INTEGER micro-dollars, 1 USD = 1_000_000).
const runsMicroDollarsPerUSD = 1_000_000.0

// mapRunOutcome resolves the badge vocabulary the Runs tab renders.
//
// The platform stores two related columns: `status` (success | failure |
// cancelled, plus `running` for a run the live event stream created but no
// terminal record has closed) and `outcome_type`, which refines a failed run
// into a first-class needs-human outcome (today "blocked"). The refinement is
// the more specific answer, so it wins when present; otherwise the status
// stands. A row carrying neither renders as "unknown" rather than as an empty
// badge, for the same reason an absent branch renders as a label: a blank cell
// reads as a rendering fault instead of as information.
func mapRunOutcome(item runListItemWire) string {
	if item.OutcomeType != nil && strings.TrimSpace(*item.OutcomeType) != "" {
		return *item.OutcomeType
	}
	if item.Status != nil && strings.TrimSpace(*item.Status) != "" {
		return *item.Status
	}
	return "unknown"
}

// mapAnalyticsRuns projects the live runs page onto the IPC result.
func mapAnalyticsRuns(wire analyticsRunsWire) AnalyticsRunsResult {
	entries := make([]RunsEntry, 0, len(wire.Runs))
	for _, item := range wire.Runs {
		entry := RunsEntry{
			IssueNumber: item.IssueNumber,
			Outcome:     mapRunOutcome(item),
			StartedAt:   item.StartedAt,
		}
		if item.IssueTitle != nil {
			entry.Title = *item.IssueTitle
		}
		if entry.Title == "" {
			entry.Title = fmt.Sprintf("#%d", item.IssueNumber)
		}
		if item.Branch != nil {
			entry.Branch = *item.Branch
		}
		if item.TotalDurationMs != nil {
			entry.DurationMs = *item.TotalDurationMs
		}
		if item.Cost != nil {
			entry.TotalCostUsd = strconv.FormatFloat(
				float64(*item.Cost)/runsMicroDollarsPerUSD, 'f', 2, 64)
		}
		entries = append(entries, entry)
	}

	result := AnalyticsRunsResult{Entries: entries}
	if wire.NextCursor != nil && *wire.NextCursor != "" {
		result.NextCursor = *wire.NextCursor
		result.HasMore = true
	}
	return result
}

// GetAnalyticsRuns fetches paginated pipeline run history from GET /v1/analytics/runs.
// Returns an empty result if offline.
//
// The endpoint accepts `limit` and `cursor` and NOTHING ELSE. It previously
// also received startDate/endDate/outcome/branch, which its query schema does
// not declare and therefore dropped on the floor — the Runs tab presented an
// unfiltered list as a filtered one, which is a wrong answer rather than a
// missing feature. Those filters are gone from the call site and from the UI;
// re-adding them is a platform change first.
//
// Unlike health/cost/trends this operation sits behind the platform's
// pipelineAuth (api.SecurityPipeline), so it is reachable on the license-key
// path too — the contract records that difference instead of leaving it to a
// code comment.
func (s *AnalyticsService) GetAnalyticsRuns(ctx context.Context, cursor string, limit int) (*AnalyticsRunsResult, error) {
	if !s.client.IsOnline() {
		return &AnalyticsRunsResult{Entries: []RunsEntry{}}, nil
	}

	query := url.Values{}
	if cursor != "" {
		query.Set("cursor", cursor)
	}
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}

	req, err := s.client.newRequest(ctx, requestSpec{Op: api.OpAnalyticsRuns, Query: query})
	if err != nil {
		return nil, fmt.Errorf("create analytics runs request: %w", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get analytics runs: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("get analytics runs: server returned %d", resp.StatusCode)
	}

	var wire analyticsRunsWire
	if err := json.NewDecoder(resp.Body).Decode(&wire); err != nil {
		return nil, fmt.Errorf("decode analytics runs response: %w", err)
	}
	result := mapAnalyticsRuns(wire)
	return &result, nil
}

// AnalyticsTrendEntry is a single time-bucketed data point from GET /v1/analytics/trends.
//
// One entry per timestamp, summed across every repo in the bucket — the
// endpoint buckets by (timestamp, repo) but the Trends tab plots one series
// over time.
type AnalyticsTrendEntry struct {
	Date string `json:"date"`
	// SuccessRate is a PERCENTAGE (0-100), matching the endpoint's own
	// success_rate metric and its targetSuccessRate companion.
	SuccessRate float64 `json:"successRate"`
	TotalRuns   int     `json:"totalRuns"`
	// TotalTokens is the bucket's token total. Ingested runs carry tokens as a
	// single per-stage total with no input/output/cacheRead split, so the
	// endpoint reports the whole amount as outputTokens and leaves the other
	// two at zero; summing all three keeps this correct if that ever changes.
	TotalTokens int `json:"totalTokens"`
}

// AnalyticsTrendsResult is the IPC-facing representation of GET /v1/analytics/trends.
//
// There is no `previous` series and no comparison window: the endpoint
// documents `compare=previous` as an unimplemented follow-up and returns
// nothing for it, so the field (and the tab's comparison toggle) would have
// been permanently empty. Reporting the window the server actually resolved
// (DateFrom/DateTo/Granularity) is the honest substitute — the client asked
// for a period, and these say what it got.
type AnalyticsTrendsResult struct {
	Entries     []AnalyticsTrendEntry `json:"entries"`
	Granularity string                `json:"granularity"`
	DateFrom    string                `json:"dateFrom"`
	DateTo      string                `json:"dateTo"`
	Repos       []string              `json:"repos"`
	// TargetSuccessRate is the success-rate target the platform plots against.
	TargetSuccessRate float64 `json:"targetSuccessRate"`
}

// trendsTokensWire is the live GET /v1/analytics/trends?metric=tokens body.
type trendsTokensWire struct {
	Granularity string   `json:"granularity"`
	DateFrom    string   `json:"dateFrom"`
	DateTo      string   `json:"dateTo"`
	Repos       []string `json:"repos"`
	Data        []struct {
		Timestamp       string `json:"timestamp"`
		Repo            string `json:"repo"`
		InputTokens     int    `json:"inputTokens"`
		OutputTokens    int    `json:"outputTokens"`
		CacheReadTokens int    `json:"cacheReadTokens"`
	} `json:"data"`
}

// trendsSuccessRateWire is the live GET /v1/analytics/trends?metric=success_rate body.
type trendsSuccessRateWire struct {
	Granularity       string   `json:"granularity"`
	DateFrom          string   `json:"dateFrom"`
	DateTo            string   `json:"dateTo"`
	Repos             []string `json:"repos"`
	TargetSuccessRate float64  `json:"targetSuccessRate"`
	Data              []struct {
		Timestamp      string  `json:"timestamp"`
		Repo           string  `json:"repo"`
		SuccessCount   int     `json:"successCount"`
		FailureCount   int     `json:"failureCount"`
		CancelledCount int     `json:"cancelledCount"`
		SuccessRate    float64 `json:"successRate"`
	} `json:"data"`
}

// trendsWindow resolves the Trends tab's period selector into the RFC 3339
// [dateFrom, dateTo] the endpoint declares.
//
// The endpoint has no `period` parameter — the client used to send one, which
// its query schema tolerated via .passthrough() and then ignored, so every
// request silently received the server's default 30-day window no matter which
// range the user picked. An unrecognised period keeps that 30-day default,
// but now says so on the wire instead of by accident.
func trendsWindow(period string, now time.Time) (from, to time.Time) {
	days := 30
	switch period {
	case "90d":
		days = 90
	case "180d":
		days = 180
	}
	to = now.UTC()
	return to.AddDate(0, 0, -days), to
}

// trendsBucket accumulates one timestamp across every repo in that bucket.
type trendsBucket struct {
	tokens         int
	successCount   int
	failureCount   int
	cancelledCount int
	seenSuccess    bool
}

// mapAnalyticsTrends merges the two per-metric envelopes into one series.
//
// The endpoint answers ONE metric per call — tokens or success_rate — and the
// tab plots both, so the caller issues both requests and this joins them on
// timestamp. Success rate is recomputed from the summed counts rather than
// averaged across the per-repo rows: averaging percentages would weight a repo
// with one run the same as a repo with a hundred.
//
// The success-rate envelope is the authority for the window metadata, since it
// carries targetSuccessRate; the tokens envelope fills in when a caller has
// only that one.
func mapAnalyticsTrends(tokens trendsTokensWire, success trendsSuccessRateWire) AnalyticsTrendsResult {
	buckets := map[string]*trendsBucket{}
	order := []string{}
	at := func(ts string) *trendsBucket {
		b, ok := buckets[ts]
		if !ok {
			b = &trendsBucket{}
			buckets[ts] = b
			order = append(order, ts)
		}
		return b
	}

	for _, d := range tokens.Data {
		b := at(d.Timestamp)
		b.tokens += d.InputTokens + d.OutputTokens + d.CacheReadTokens
	}
	for _, d := range success.Data {
		b := at(d.Timestamp)
		b.seenSuccess = true
		b.successCount += d.SuccessCount
		b.failureCount += d.FailureCount
		b.cancelledCount += d.CancelledCount
	}

	sort.Strings(order)
	entries := make([]AnalyticsTrendEntry, 0, len(order))
	for _, ts := range order {
		b := buckets[ts]
		entry := AnalyticsTrendEntry{
			Date:        ts,
			TotalRuns:   b.successCount + b.failureCount + b.cancelledCount,
			TotalTokens: b.tokens,
		}
		if b.seenSuccess && entry.TotalRuns > 0 {
			entry.SuccessRate = math.Round(
				float64(b.successCount)/float64(entry.TotalRuns)*1000) / 10
		}
		entries = append(entries, entry)
	}

	result := AnalyticsTrendsResult{
		Entries:           entries,
		Granularity:       success.Granularity,
		DateFrom:          success.DateFrom,
		DateTo:            success.DateTo,
		Repos:             success.Repos,
		TargetSuccessRate: success.TargetSuccessRate,
	}
	if result.Granularity == "" {
		result.Granularity = tokens.Granularity
	}
	if result.DateFrom == "" {
		result.DateFrom = tokens.DateFrom
	}
	if result.DateTo == "" {
		result.DateTo = tokens.DateTo
	}
	if len(result.Repos) == 0 {
		result.Repos = tokens.Repos
	}
	if result.Repos == nil {
		result.Repos = []string{}
	}
	return result
}

// fetchTrendsMetric performs one GET /v1/analytics/trends call and decodes it
// into out.
func (s *AnalyticsService) fetchTrendsMetric(ctx context.Context, metric string, from, to time.Time, out interface{}) error {
	query := url.Values{}
	query.Set("metric", metric)
	query.Set("granularity", "daily")
	query.Set("dateFrom", from.Format(time.RFC3339))
	query.Set("dateTo", to.Format(time.RFC3339))

	req, err := s.client.newRequest(ctx, requestSpec{Op: api.OpAnalyticsTrends, Query: query})
	if err != nil {
		return fmt.Errorf("create analytics trends request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("get analytics trends: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("get analytics trends: server returned %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode analytics trends response: %w", err)
	}
	return nil
}

// GetAnalyticsTrends fetches longitudinal pipeline trends from GET /v1/analytics/trends.
// Returns an empty offline result when the platform is unreachable.
//
// Two calls, one per metric: the endpoint answers exactly one of tokens or
// success_rate per request, and the tab plots both.
func (s *AnalyticsService) GetAnalyticsTrends(ctx context.Context, period string) (*AnalyticsTrendsResult, error) {
	if !s.client.IsOnline() {
		return &AnalyticsTrendsResult{Entries: []AnalyticsTrendEntry{}, Repos: []string{}}, nil
	}

	from, to := trendsWindow(period, time.Now())

	var tokens trendsTokensWire
	if err := s.fetchTrendsMetric(ctx, "tokens", from, to, &tokens); err != nil {
		return nil, err
	}
	var success trendsSuccessRateWire
	if err := s.fetchTrendsMetric(ctx, "success_rate", from, to, &success); err != nil {
		return nil, err
	}

	result := mapAnalyticsTrends(tokens, success)
	return &result, nil
}

// GetUsageSummary fetches the analytics dashboard summary from the platform.
// Returns a zero-value summary if offline.
//
// Maps from the platform's DashboardSummary contract
// (period/quota/usage/team/recentRuns). Runs and tokens come from `usage`;
// success-rate and per-model cost are NOT part of this endpoint — they live on
// the JWT-only /v1/analytics/cost and /v1/analytics/trends endpoints (the web
// dashboard's concern, unreachable on the license-key pipeline path), so those
// two fields are left zero here rather than silently reading a struct field the
// platform never sends (the prior "reads zeros for everything" bug).
func (s *AnalyticsService) GetUsageSummary(ctx context.Context) (*UsageSummaryResult, error) {
	if !s.client.IsOnline() {
		return &UsageSummaryResult{}, nil
	}

	r := api.GetAnalyticsDashboardParamsRangeN7d
	resp, err := s.client.api.GetAnalyticsDashboardWithResponse(ctx, &api.GetAnalyticsDashboardParams{
		Range: &r,
	})
	if err != nil {
		return nil, fmt.Errorf("get analytics dashboard: %w", err)
	}

	if resp.JSON200 == nil {
		return nil, fmt.Errorf("get analytics dashboard: unexpected response %d", resp.StatusCode())
	}

	return &UsageSummaryResult{
		TotalRuns:   resp.JSON200.Usage.PipelineRunsThisPeriod,
		TotalTokens: resp.JSON200.Usage.TokenUsageThisPeriod,
		Period:      string(resp.JSON200.Period.Type),
	}, nil
}
