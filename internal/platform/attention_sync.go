package platform

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	api "github.com/nightgauge/nightgauge/api/generated/go/platform"
	"github.com/nightgauge/nightgauge/internal/attention"
)

// The Action Center platform bridge — client → platform mirror (ADR 015 §C/§E,
// nightgauge/nightgauge#330). The Go binary's local attention store (the
// workspace's STATE/attention/<workspace-key>, shared by every checkout of
// the workspace, #3453) is the single authoritative writer and source of truth; this uploader is
// additive: it pushes open + resolved DecisionRequests to
// PUT /v1/attention/sync (idempotent by `id`) so multi-device surfaces (the
// dashboard) mirror the same queue. It rides the telemetry-uploader pattern:
// license-key config gating (constructed only when a platform client is
// configured — see cmd/nightgauge/main.go), watermark/dirty tracking so a
// request is pushed only when it actually changes, and offline-safety (no
// platform / offline → no-op; local-first behavior unchanged).

// attentionSyncMaxBatch bounds one PUT /v1/attention/sync body — the platform
// caps `requests` at maxItems:500.
const attentionSyncMaxBatch = 500

// attentionSyncMaxBytes bounds one PUT /v1/attention/sync body by size as well
// as by count. The platform refuses a body over 1 MiB with 413
// (BODY_SIZE_LIMIT_BYTES, packages/api/src/middleware/body-limit.ts), and a
// count alone does not keep a batch under it: on 2026-12-11 a store of 732
// cards (up to 113 KB each) failed every sweep with 413, so nothing mirrored.
// 768 KiB leaves room for the envelope and for a limit set lower than 1 MiB.
const attentionSyncMaxBytes = 768 << 10

// attentionSyncInterval is the periodic full-sweep reconciliation cadence. The
// per-transition push (OnTransition) delivers within milliseconds; the sweep is
// the safety net that recovers requests skipped while offline.
const attentionSyncInterval = 30 * time.Second

// attentionSyncBody is the PUT /v1/attention/sync request body
// The requests are the verbatim decision-request read model
// (snake_case), byte-for-byte the store's on-disk shape, so the platform mirror
// and every surface render the identical object with zero per-surface mapping.
type attentionSyncBody struct {
	AgentID   string                      `json:"agent_id,omitempty"`
	MachineID string                      `json:"machine_id,omitempty"`
	Requests  []attention.DecisionRequest `json:"requests"`
}

// attentionSyncResponse mirrors the platform's 200 body — {synced, items,
// rejected}.
//
// `Items` is the ACKNOWLEDGEMENT SET, not decoration: the endpoint accepts a
// batch per-item, so a card that fails server-side validation is skipped and
// the call still returns 200. Only ids echoed here were actually mirrored.
//
// `Rejected` is the explicit complement, added platform-side alongside #214.
// It stays optional — a server that predates it simply omits the field and the
// items-diff below still identifies the same ids.
type attentionSyncResponse struct {
	Synced   int                         `json:"synced"`
	Items    []attention.DecisionRequest `json:"items"`
	Rejected []attentionSyncRejection    `json:"rejected"`
}

// attentionSyncRejection is one server-side skip, echoed so the client can name
// the card in a log instead of reporting a phantom success.
type attentionSyncRejection struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// unackedWarnThreshold is how many consecutive sweeps an id may go
// unacknowledged before we log about it. One miss is a blip — a transient
// server-side error, a card edited mid-flight. Repeated misses are a contract
// mismatch, and the whole point of #214 is that those must not be silent.
const unackedWarnThreshold = 3

// quarantineAfter is how many consecutive REJECTIONS-WITH-A-REASON one card may
// collect before this service stops pushing it (#1539).
//
// A rejection carrying a reason is the platform's validator speaking, and a
// validator is a pure function of the payload: the same bytes rejected now will
// be rejected identically on the next sweep, and the one after that, forever. It
// is not a retryable condition and treating it as one produced 931 identical log
// lines for a single card whose `lifecycle.resolved.actor` was two characters
// long — noise that hid the defect instead of reporting it.
//
// So a card that is refused this many times in a row is quarantined: dropped
// from the dirty set, reported ONCE with the offending field named, and left
// alone until its content changes. A changed fingerprint clears the quarantine,
// because a re-resolved or re-raised card is a genuinely new payload and
// deserves one more attempt. Nothing local is affected — quarantine governs
// what this uploader retries, never what the store holds.
const quarantineAfter = 3

// AttentionLister is the read side of the attention store the uploader sweeps.
// *attention.Store satisfies it.
type AttentionLister interface {
	List(filter attention.ListFilter) ([]attention.DecisionRequest, error)
}

// AttentionSyncService mirrors DecisionRequests to the platform, idempotent by id.
type AttentionSyncService struct {
	client    *Client
	machineID string

	mu         sync.Mutex
	agentID    string                     // platform-assigned agent id; empty = mirror-only (agent_id omitted)
	generation uint64                     // bumped on every agent-id change; guards stale watermark writes
	watermark  map[string]string          // request id -> last-synced content fingerprint
	unacked    map[string]int             // request id -> consecutive sweeps sent but not acknowledged
	rejected   map[string]int             // request id -> consecutive rejections carrying a validator reason
	quarantine map[string]quarantinedCard // request id -> the payload that was refused
}

// quarantinedCard is the terminal record for one card the mirror will never
// accept, kept so the report is written exactly once and so a later content
// change can lift the quarantine.
type quarantinedCard struct {
	fingerprint string // the payload that was refused
	field       string // the offending field, e.g. lifecycle.resolved.actor
	reason      string // the validator's verbatim message
}

// NewAttentionSyncService creates a sync service bound to the platform client.
// The `machine_id` is the client's resolved machine id (always sent, scoping the
// mirror). The `agent_id` starts EMPTY — the machine id is NOT a registered
// platform agent, and sending it as `agent_id` violates the platform's
// decision_requests → agents FK and 500s the sweep (#341). The service therefore
// begins in mirror-only mode (agent_id omitted) and the serve bridge late-binds
// the platform-assigned agent id via SetAgentID once registration succeeds.
func NewAttentionSyncService(client *Client) *AttentionSyncService {
	machineID := ""
	if client != nil {
		machineID = client.AgentID()
	}
	return &AttentionSyncService{
		client:     client,
		machineID:  machineID,
		watermark:  make(map[string]string),
		unacked:    make(map[string]int),
		rejected:   make(map[string]int),
		quarantine: make(map[string]quarantinedCard),
	}
}

// SetAgentID late-binds the platform-registered agent id onto the sync body.
// Called after POST /v1/agents/register succeeds (and again after a re-register
// on heartbeat 404). It clears the watermark so the next sweep re-pushes every
// request once, backfilling `agent_id` on rows the platform already mirrored in
// mirror-only mode — otherwise the unchanged-content watermark would suppress
// the re-push and those rows keep a null agent_id. The generation bump makes an
// in-flight pushBatch (which captured the old id) skip re-populating the cleared
// watermark, so no stale entry defeats the backfill. Thread-safe: the sweep
// goroutine reads the agent id under this same mutex.
func (s *AttentionSyncService) SetAgentID(agentID string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agentID == agentID {
		return
	}
	s.agentID = agentID
	s.generation++
	s.watermark = make(map[string]string)
	// Quarantines are cleared with the watermark (#1539): the body's identity
	// half just changed, so every card gets exactly one fresh attempt under the
	// new agent id. A card the validator still refuses re-quarantines after
	// quarantineAfter attempts — at the cost of three log lines per re-register,
	// not 931.
	s.rejected = make(map[string]int)
	s.quarantine = make(map[string]quarantinedCard)
}

// Attach subscribes the uploader to the store's transition stream (push each
// raise/resolve/expire immediately) and starts the reconciliation sweep, which
// runs immediately and then every attentionSyncInterval, so a card raised while
// no bridge ran is uploaded as soon as the bridge starts (#3453). This is the
// single wiring entry point; it re-uses the store's existing listener fan-out —
// it never adds a second event emitter (ADR 015 §D).
func (s *AttentionSyncService) Attach(ctx context.Context, store AttentionLister) {
	if s == nil || store == nil {
		return
	}
	if sub, ok := store.(interface {
		Subscribe(attention.TransitionListener)
	}); ok {
		sub.Subscribe(func(_ attention.JournalEntry, req *attention.DecisionRequest) {
			s.OnTransition(ctx, req)
		})
	}
	s.StartPeriodicSync(ctx, store)
}

// OnTransition pushes a single request the moment its lifecycle changes. It runs
// as a store TransitionListener, so it MUST NOT re-enter the store or block the
// writer's mutex — it launches the HTTP push on a goroutine and returns. Offline
// → no-op (the periodic sweep re-pushes it once connectivity returns, because the
// watermark is only advanced on a successful push).
func (s *AttentionSyncService) OnTransition(ctx context.Context, req *attention.DecisionRequest) {
	if s == nil || req == nil {
		return
	}
	reqCopy := *req
	go func() {
		if err := s.syncOne(ctx, reqCopy); err != nil {
			log.Printf("attention sync: push %s failed (will retry on sweep): %v", reqCopy.ID, err)
		}
	}()
}

// StartPeriodicSync runs a background reconciliation sweep immediately and then
// every attentionSyncInterval until ctx is cancelled. The first sweep uploads
// the cards raised while no bridge ran (#3453); while offline it is a no-op and
// the next tick retries, because the watermark advances only on success.
func (s *AttentionSyncService) StartPeriodicSync(ctx context.Context, store AttentionLister) {
	if s == nil || store == nil {
		return
	}
	go func() {
		if err := s.SyncAll(ctx, store); err != nil {
			log.Printf("attention sync: initial sweep failed: %v", err)
		}
		ticker := time.NewTicker(attentionSyncInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := s.SyncAll(ctx, store); err != nil {
					log.Printf("attention sync: periodic sweep failed: %v", err)
				}
			}
		}
	}()
}

// SyncAll lists open + resolved requests and pushes every one whose content has
// changed since it was last synced (watermark diff). Idempotent and offline-safe:
// a no-op when offline or when nothing is dirty. Batches to the platform's 500
// item ceiling.
func (s *AttentionSyncService) SyncAll(ctx context.Context, store AttentionLister) error {
	if !s.online() {
		return nil
	}
	reqs, err := store.List(attention.ListFilter{IncludeTerminal: true})
	if err != nil {
		return fmt.Errorf("attention sync: list: %w", err)
	}
	var dirty []attention.DecisionRequest
	s.mu.Lock()
	for _, r := range reqs {
		fp := fingerprint(r)
		if s.watermark[r.ID] == fp {
			continue
		}
		if s.isQuarantinedLocked(r.ID, fp) {
			continue
		}
		dirty = append(dirty, r)
	}
	s.mu.Unlock()
	if len(dirty) == 0 {
		return nil
	}
	batches, oversized := attentionSyncBatches(dirty, attentionSyncMaxBatch, attentionSyncMaxBytes)
	for _, id := range oversized {
		log.Printf("attention sync: %s is larger than one sync body allows (%d bytes); not mirrored", id, attentionSyncMaxBytes)
	}
	for _, batch := range batches {
		if err := s.pushBatch(ctx, batch); err != nil {
			return err
		}
	}
	return nil
}

// attentionSyncBatches splits the dirty set into batches of at most maxItems
// cards whose encoded size stays under maxBytes, in order. A card that alone
// exceeds maxBytes can never be accepted, so it is left out and its id
// returned: sending it would fail its whole batch with 413, sweep after sweep.
func attentionSyncBatches(reqs []attention.DecisionRequest, maxItems, maxBytes int) ([][]attention.DecisionRequest, []string) {
	var (
		batches   [][]attention.DecisionRequest
		oversized []string
		cur       []attention.DecisionRequest
		size      int
	)
	for _, r := range reqs {
		n := maxBytes + 1
		if b, err := json.Marshal(r); err == nil {
			n = len(b) + 1 // the comma between array elements
		}
		if n > maxBytes {
			oversized = append(oversized, r.ID)
			continue
		}
		if len(cur) > 0 && (len(cur) >= maxItems || size+n > maxBytes) {
			batches = append(batches, cur)
			cur, size = nil, 0
		}
		cur = append(cur, r)
		size += n
	}
	if len(cur) > 0 {
		batches = append(batches, cur)
	}
	return batches, oversized
}

// syncOne pushes exactly one request when it is dirty. Offline or unchanged → a
// no-op returning nil.
func (s *AttentionSyncService) syncOne(ctx context.Context, req attention.DecisionRequest) error {
	if !s.online() {
		return nil
	}
	fp := fingerprint(req)
	s.mu.Lock()
	skip := s.watermark[req.ID] == fp || s.isQuarantinedLocked(req.ID, fp)
	s.mu.Unlock()
	if skip {
		return nil
	}
	return s.pushBatch(ctx, []attention.DecisionRequest{req})
}

// pushBatch PUTs a batch to /v1/attention/sync and, on success, advances the
// watermark for every pushed request so an unchanged request is not re-sent.
func (s *AttentionSyncService) pushBatch(ctx context.Context, reqs []attention.DecisionRequest) error {
	// Read the late-bound agent id (and the generation it belongs to) under the
	// lock so a concurrent SetAgentID cannot tear the body/watermark accounting.
	s.mu.Lock()
	agentID := s.agentID
	gen := s.generation
	s.mu.Unlock()

	body := attentionSyncBody{AgentID: agentID, MachineID: s.machineID, Requests: reqs}
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("attention sync: marshal: %w", err)
	}

	httpReq, err := s.client.newRequest(ctx, requestSpec{
		Op:   api.OpAttentionSync,
		Body: data,
		Headers: map[string]string{
			"Content-Type": "application/json",
			"Accept":       "application/json",
		},
	})
	if err != nil {
		return fmt.Errorf("attention sync: request: %w", err)
	}

	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("attention sync: PUT: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return fmt.Errorf("attention sync: server returned %d", resp.StatusCode)
	}

	// A 2xx does NOT mean the batch was accepted (#214). The endpoint validates
	// per item: a card it rejects is skipped and the call still returns 200. The
	// echoed `items` is the acknowledgement set, and watermarking anything
	// absent from it tells this service a card is mirrored when it was thrown
	// away — which disarms the 30-second reconciliation sweep, the one mechanism
	// that would have corrected it. That is how every `auto_resolved` card went
	// missing for months while both sides reported success.
	var parsed attentionSyncResponse
	acked, parseOK := acknowledgedIDs(respBody, &parsed)

	s.mu.Lock()
	// Skip the advance if the agent id changed mid-flight (SetAgentID bumped the
	// generation and cleared the map): this batch carried the OLD id, so leaving
	// it unwatermarked lets the next sweep re-push it under the new agent id (FK
	// backfill), rather than re-populating the just-cleared watermark with a
	// stale entry.
	reasonByID := make(map[string]string, len(parsed.Rejected))
	for _, rej := range parsed.Rejected {
		reasonByID[rej.ID] = rej.Reason
	}
	if s.generation == gen {
		for _, r := range reqs {
			if !parseOK || acked[r.ID] {
				s.watermark[r.ID] = fingerprint(r)
				delete(s.unacked, r.ID)
				delete(s.rejected, r.ID)
				continue
			}
			// Sent, 2xx, not echoed: leave it dirty so the next sweep retries.
			s.unacked[r.ID]++
			// …unless the server said WHY. A reason is a validator verdict and
			// verdicts do not change on their own, so these are counted
			// separately and quarantined (#1539).
			if reasonByID[r.ID] != "" {
				s.rejected[r.ID]++
			} else {
				delete(s.rejected, r.ID)
			}
		}
	}
	quarantined := s.quarantineLocked(reqs, acked, reasonByID, parseOK)
	stuck := s.stuckIDsLocked(reqs, acked, parsed.Rejected, parseOK)
	s.mu.Unlock()

	if !parseOK {
		// Unparseable body on a 2xx. Fall back to trusting the status — a
		// re-push storm every 30s is a worse failure than a stale card, and an
		// unreadable response means something is wrong that this service cannot
		// reason about. Loud, because it silently disables the guard above.
		log.Printf("attention sync: 2xx with an unreadable body — cannot confirm which cards were mirrored; assuming all %d accepted", len(reqs))
	}
	for _, msg := range quarantined {
		log.Printf("attention sync: %s", msg)
	}
	for _, msg := range stuck {
		log.Printf("attention sync: %s", msg)
	}
	return nil
}

// isQuarantinedLocked reports whether id is quarantined AT THIS CONTENT. A card
// whose fingerprint has moved since it was quarantined is a different payload,
// so the quarantine is lifted and it gets a fresh attempt — an operator who
// re-resolves a card with a valid actor must see it reach the mirror without
// restarting the daemon.
//
// Caller holds s.mu.
func (s *AttentionSyncService) isQuarantinedLocked(id, fp string) bool {
	q, ok := s.quarantine[id]
	if !ok {
		return false
	}
	if q.fingerprint != fp {
		delete(s.quarantine, id)
		delete(s.rejected, id)
		delete(s.unacked, id)
		return false
	}
	return true
}

// quarantineLocked promotes ids that have now been rejected with a reason
// quarantineAfter times running, returning the ONE line each is reported with.
//
// Caller holds s.mu.
func (s *AttentionSyncService) quarantineLocked(reqs []attention.DecisionRequest, acked map[string]bool, reasonByID map[string]string, parseOK bool) []string {
	if !parseOK {
		return nil
	}
	var msgs []string
	for _, r := range reqs {
		if acked[r.ID] {
			continue
		}
		reason := reasonByID[r.ID]
		if reason == "" || s.rejected[r.ID] < quarantineAfter {
			continue
		}
		if _, already := s.quarantine[r.ID]; already {
			continue
		}
		field := rejectedField(reason)
		s.quarantine[r.ID] = quarantinedCard{fingerprint: fingerprint(r), field: field, reason: reason}
		msgs = append(msgs, fmt.Sprintf(
			"card %s (state=%s) QUARANTINED after %d rejections — the mirror refuses it on field %s: %s. "+
				"This is a schema verdict, not an outage: it would be refused identically forever, so it will not be retried "+
				"until the card's content changes. The local store is unaffected.",
			r.ID, r.Lifecycle.State, s.rejected[r.ID], field, reason))
	}
	return msgs
}

// rejectedField extracts the field path a validator names in its message —
// `lifecycle.resolved.actor: Too small: expected string …` → the path before
// the first colon. A reason that names no field reports as "(unnamed)" rather
// than inventing one.
func rejectedField(reason string) string {
	head, _, found := strings.Cut(reason, ":")
	head = strings.TrimSpace(head)
	if !found || head == "" || strings.ContainsAny(head, " \t") {
		return "(unnamed)"
	}
	return head
}

// acknowledgedIDs decodes the response and returns the set of ids the server
// confirmed it mirrored. ok=false means the body could not be read as a sync
// response at all, which callers must treat as "cannot tell" rather than
// "nothing was accepted" — the latter would re-push the whole set forever.
func acknowledgedIDs(body []byte, out *attentionSyncResponse) (map[string]bool, bool) {
	if err := json.Unmarshal(body, out); err != nil {
		return nil, false
	}
	acked := make(map[string]bool, len(out.Items))
	for _, item := range out.Items {
		acked[item.ID] = true
	}
	return acked, true
}

// stuckIDsLocked builds the log lines for ids the server has now declined
// unackedWarnThreshold times running. Repeated non-acknowledgement is a
// contract mismatch — a lifecycle state, field shape, or schema version this
// client emits and the mirror refuses — and it is invisible from the server
// side too, because there it looks like one warn line per sweep forever.
//
// Caller holds s.mu.
func (s *AttentionSyncService) stuckIDsLocked(reqs []attention.DecisionRequest, acked map[string]bool, rejections []attentionSyncRejection, parseOK bool) []string {
	if !parseOK {
		return nil
	}
	reason := make(map[string]string, len(rejections))
	for _, rej := range rejections {
		reason[rej.ID] = rej.Reason
	}
	var msgs []string
	for _, r := range reqs {
		if acked[r.ID] {
			continue
		}
		if _, quarantined := s.quarantine[r.ID]; quarantined {
			// Already reported, terminally, with the field named. Repeating the
			// "N consecutive sweeps" line is the 931-line noise this fixes.
			continue
		}
		n := s.unacked[r.ID]
		if n < unackedWarnThreshold || n%unackedWarnThreshold != 0 {
			continue
		}
		msg := fmt.Sprintf("card %s (state=%s) rejected by the mirror on %d consecutive sweeps — it is NOT visible on any remote surface",
			r.ID, r.Lifecycle.State, n)
		if why := reason[r.ID]; why != "" {
			msg += ": " + why
		}
		msgs = append(msgs, msg)
	}
	return msgs
}

// online reports whether a push should be attempted. A nil client (no platform
// configured) or an offline client is a no-op — local-first behavior is unchanged.
func (s *AttentionSyncService) online() bool {
	return s != nil && s.client != nil && s.client.IsOnline()
}

// fingerprint is a stable content hash of a request's MATERIAL state. Any
// change an operator could act on — a lifecycle transition, an in-place
// re-raise payload edit, a moved standing fingerprint — changes it, so the
// watermark diff pushes exactly the requests that actually changed.
//
// `expires_at` is deliberately COARSENED to its calendar day rather than
// hashed verbatim (#1244). A standing condition that is still true has its
// expiry rewritten to now+StandingExpiry on EVERY sweep observation
// (attention.Store.prepareObservations — "a condition that is still true must
// never age out"), even when the sweep reports `refreshed`, i.e. the domain
// fingerprint did not move and nothing material happened. Hashing that
// nanosecond timestamp made every such no-op look dirty, so every standing
// card re-pushed on every sweep, the platform mirrored it as an `updated` row,
// and the dashboard's Live Activity printed a content-free `attention.event`
// row per card per sweep — 7k of them in one journal. Day-bucketing keeps the
// mirror's expiry within a day of the local value (nothing platform-side acts
// on it; the local store is the authority) while collapsing the churn.
func fingerprint(req attention.DecisionRequest) string {
	req.ExpiresAt = expiryDay(req.ExpiresAt)
	data, err := json.Marshal(req)
	if err != nil {
		// Fall back to a per-call unique value so a marshal failure forces a push
		// rather than silently skipping the request.
		return fmt.Sprintf("unmarshalable-%d", time.Now().UnixNano())
	}
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%x", sum[:])
}

// expiryDay truncates an RFC3339Nano expiry to its calendar day. An
// unparseable value is returned verbatim — a timestamp this function cannot
// read is not one it may claim is unchanged.
func expiryDay(ts string) string {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return ts
	}
	return t.UTC().Format("2006-01-02")
}
