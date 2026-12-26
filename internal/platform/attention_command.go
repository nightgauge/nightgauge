package platform

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	api "github.com/nightgauge/nightgauge/api/generated/go/platform"
)

// Action Center resolution consumption — platform → client (ADR 015 §E,
// nightgauge/nightgauge#330). A dashboard resolve does NOT mutate the pipeline
// directly: the platform validates the option server-side, then relays an
// `attention_resolve` command to the originating agent over the existing
// dashboard-trigger → remoteRunId agent-command bus (pipeline_commands + the
// agent command stream, #3557/#3551). This binary — the single authoritative
// writer — consumes that command, re-validates the option client-side (defense
// in depth), applies the resolution through the store's CAS (a request already
// resolved locally wins; the late command is a safe no-op), executes the bound
// verb via the closed registry, and acknowledges over the same
// POST /v1/agents/:agentId/commands/:commandId/ack path. The store's existing
// attention.event push then updates every surface live — no second emitter.

// AttentionResolveCommandType is the platform commandType relayed for a dashboard
// resolve (acme-platform attention-service.ts relayResolution).
const AttentionResolveCommandType = "attention_resolve"

// AttentionResolvePayload is the attention_resolve command payload the platform
// relays (attention-service.ts relayResolution): the resolved request id, the
// chosen option, its bound verb+args (advisory — the writer re-derives the verb
// from the persisted request, never trusting the relayed verb), and actor/steer.
type AttentionResolvePayload struct {
	RequestID string         `json:"requestId"`
	OptionID  string         `json:"optionId"`
	Verb      string         `json:"verb,omitempty"`
	Args      map[string]any `json:"args,omitempty"`
	Actor     string         `json:"actor,omitempty"`
	SteerText string         `json:"steerText,omitempty"`
}

// AttentionResolveOutcome is the result of applying a relayed resolution.
type AttentionResolveOutcome struct {
	// Applied is true when a fresh resolution transitioned the request (CAS won).
	Applied bool
	// AlreadyResolved is true when the request was already terminal — the local
	// resolution won and this command is a safe no-op (ADR 015 §D).
	AlreadyResolved bool
	// NotInThisWorkspace is true when the command named a request this daemon's
	// store does not hold. The command is still acknowledged (see Consume), but
	// the outcome says so rather than reporting a bare rejection — an operator
	// reading a rejection reaches for the option or the verb, and neither is
	// the problem (#1421, ADR-019).
	NotInThisWorkspace bool
}

// ErrRelayedRequestNotHere reports that a relayed attention_resolve named a
// request that is not in this daemon's attention store.
//
// The attention store is per-WORKSPACE and the platform's agent identity is
// per-MACHINE, so on a machine running daemons for several workspaces a
// relayed resolve can be delivered to a daemon that does not own the card. It
// is a routing outcome, not a validation failure, and the two must not share
// a log line: a rejection is a defect in the option or the verb, while this is
// a defect in the addressing. The resolver classifies it; this package never
// imports the attention store (ADR 015 §E layering), so the classification
// crosses the boundary as this sentinel.
//
// Routing it to the owning daemon needs a platform-side change and is deferred
// (#1421, ADR-019 § Deferred).
var ErrRelayedRequestNotHere = errors.New("platform: relayed request is not in this daemon's attention store")

// AttentionResolver applies a relayed resolution through the attention store's
// single authoritative writer (CAS) and executes the bound verb via the verb
// registry. Implemented by the IPC server (which holds the store and IS the verb
// executor). Declared here so this package depends on no higher layer.
type AttentionResolver interface {
	ApplyRelayedResolve(ctx context.Context, requestID, optionID, actor, steerText string) (AttentionResolveOutcome, error)
}

// AgentCommandAcker acknowledges an agent-scoped command
// (POST /v1/agents/:agentId/commands/:commandId/ack). CommandService satisfies it
// via AcknowledgeAgentCommand.
type AgentCommandAcker func(ctx context.Context, agentID, commandID string) (string, error)

// AttentionCommandConsumer consumes attention_resolve agent-commands and applies
// them locally. It ALWAYS acknowledges a well-formed command exactly once —
// whether the resolution applied, was already-resolved, was rejected, or named
// a card this daemon's store does not hold — so a consumed command is never
// redelivered forever; the distinction is logged and returned in the outcome.
type AttentionCommandConsumer struct {
	resolver    AttentionResolver
	ack         AgentCommandAcker
	agentID     string
	relay       AgentCommandRelay
	turns       AgentCommandHandler
	queueAdds   AgentCommandHandler
	onConnected func()
}

// AgentCommandHandler executes a command addressed to this daemon's agent in
// the daemon itself. It must not block the command stream: the conversation
// turn host (#1569) claims and runs each turn on its own goroutine, so a
// cancel can arrive on the same stream while the turn runs.
type AgentCommandHandler func(ctx context.Context, agentID string, cmd PendingCommand)

// AgentCommandRelay hands on a command addressed to this daemon's agent that
// the daemon does not execute itself: every type but attention_resolve, the
// conversation turn types and queue_add (#2335). The pipeline verbs and triggers the platform's router places by
// repo are carried out by the VS Code extension attached to this daemon, which
// runs the workspace's pipelines and acknowledges them under agentID, the
// agent the platform addressed. Once the daemon declares the workspace's
// repos, the router may place any of them on the daemon's agent instead of the
// extension's; without the relay they would sit unacknowledged until expiry.
type AgentCommandRelay func(agentID string, cmd PendingCommand)

// NewAttentionCommandConsumer builds a consumer bound to the resolver (the single
// writer), the agent-command ack, and this binary's agent id.
func NewAttentionCommandConsumer(resolver AttentionResolver, ack AgentCommandAcker, agentID string) *AttentionCommandConsumer {
	return &AttentionCommandConsumer{resolver: resolver, ack: ack, agentID: agentID}
}

// WithRelay sets where a command this consumer does not apply is handed on
// (see AgentCommandRelay). Without one such a command is left alone, as it
// was before #2335.
func (c *AttentionCommandConsumer) WithRelay(relay AgentCommandRelay) *AttentionCommandConsumer {
	c.relay = relay
	return c
}

// WithTurnHandler sets where the two conversation turn command types go
// (#1569). They are handled here, before any relay, and never reach the
// extension: whichever acknowledgement arrives first decides a turn, so a
// receiver that refused one would decide it. Without a handler a turn command
// is left unacknowledged, and the hosted service ends it when its ack deadline
// passes.
func (c *AttentionCommandConsumer) WithTurnHandler(h AgentCommandHandler) *AttentionCommandConsumer {
	c.turns = h
	return c
}

// WithQueueAddHandler sets where a `queue_add` command goes (#2440, ADR-018).
// The daemon adds the issue to its own local queue and acknowledges the
// command itself, before any relay; it never reaches the extension. Without a
// handler a `queue_add` is left unacknowledged, and the hosted service
// expires it.
func (c *AttentionCommandConsumer) WithQueueAddHandler(h AgentCommandHandler) *AttentionCommandConsumer {
	c.queueAdds = h
	return c
}

// WithOnConnected sets a function called each time the command stream opens,
// the first time and on every reconnect. A command published while the stream
// was down is replayed only until someone acknowledges it, so state a command
// announces (the workspace throttle, #2352) is read again here.
func (c *AttentionCommandConsumer) WithOnConnected(fn func()) *AttentionCommandConsumer {
	c.onConnected = fn
	return c
}

// Consume applies one command and acknowledges it. It returns a non-nil error
// ONLY for a malformed command (a parse/validation failure of the envelope
// itself) — an apply rejection (unknown option / unregistered verb) is a valid,
// acknowledged outcome, not a transport error, so the poller does not retry it.
func (c *AttentionCommandConsumer) Consume(ctx context.Context, cmd PendingCommand) (AttentionResolveOutcome, error) {
	if cmd.Type != AttentionResolveCommandType {
		return AttentionResolveOutcome{}, nil // not ours — leave for another consumer
	}
	var p AttentionResolvePayload
	if err := json.Unmarshal(cmd.Payload, &p); err != nil {
		c.acknowledge(ctx, cmd.ID) // consume the poison command so it is not redelivered
		return AttentionResolveOutcome{}, fmt.Errorf("attention_resolve: parse payload: %w", err)
	}
	if p.RequestID == "" || p.OptionID == "" {
		c.acknowledge(ctx, cmd.ID)
		return AttentionResolveOutcome{}, fmt.Errorf("attention_resolve: requestId and optionId are required")
	}

	outcome, err := c.resolver.ApplyRelayedResolve(ctx, p.RequestID, p.OptionID, p.Actor, p.SteerText)
	// Acknowledge in every case — the command is consumed exactly once.
	c.acknowledge(ctx, cmd.ID)
	if err != nil {
		if errors.Is(err, ErrRelayedRequestNotHere) {
			// NOT a rejection. This daemon was handed a resolve for a card it
			// does not own, because the command is addressed to a per-machine
			// agent identity while the store is per-workspace (#1421). The ack
			// stays — declining it would redeliver onto the SAME agent channel
			// that just misrouted it, which is an unbounded retry, not a fix,
			// and the three always-ack tests below exist for that reason. What
			// changes is that the loss is now named and greppable instead of
			// reading as a bad option or a broken verb.
			log.Printf("attention_resolve: id=%s option=%s NOT IN THIS DAEMON'S STORE — acked and dropped; "+
				"the card belongs to another workspace on this machine and no daemon will retry it (#1421): %v",
				p.RequestID, p.OptionID, err)
			return AttentionResolveOutcome{NotInThisWorkspace: true}, nil
		}
		// Rejected client-side (defense in depth) or verb failed: the platform
		// should have validated server-side, and a verb failure now short-circuits
		// ApplyRelayedResolve into this same error return (no resolution is
		// persisted on either path, though a refusal may be noted on the open
		// card), so a rejection here is logged and acked (as an error outcome)
		// rather than retried into a redelivery loop (ADR 015 §J).
		log.Printf("attention_resolve: rejected or verb failed id=%s option=%s — acked as error: %v", p.RequestID, p.OptionID, err)
		return AttentionResolveOutcome{}, nil
	}
	switch {
	case outcome.AlreadyResolved:
		log.Printf("attention_resolve: id=%s already resolved locally — acked as already-resolved (local resolution wins)", p.RequestID)
	default:
		log.Printf("attention_resolve: id=%s option=%s applied + verb executed + acked", p.RequestID, p.OptionID)
	}
	return outcome, nil
}

// Execute drives Consume from the agent-command stream loop. Consume already
// acknowledges and logs, so Execute always returns nil. A conversation turn
// command goes to the turn handler (#1569), and a `queue_add` to the queue-add
// handler (#2440); neither is ever relayed. Any other command type goes to the
// relay, whose receiver acknowledges it.
func (c *AttentionCommandConsumer) Execute(ctx context.Context, cmd PendingCommand) error {
	if IsConversationTurnCommand(cmd.Type) {
		if c.turns != nil {
			c.turns(ctx, c.agentID, cmd)
		}
		return nil
	}
	if cmd.Type == QueueAddCommandType {
		if c.queueAdds != nil {
			c.queueAdds(ctx, c.agentID, cmd)
		}
		return nil
	}
	if cmd.Type != AttentionResolveCommandType {
		if c.relay != nil {
			c.relay(c.agentID, cmd)
		}
		return nil
	}
	_, _ = c.Consume(ctx, cmd)
	return nil
}

func (c *AttentionCommandConsumer) acknowledge(ctx context.Context, commandID string) {
	if c.ack == nil || c.agentID == "" || commandID == "" {
		return
	}
	if _, err := c.ack(ctx, c.agentID, commandID); err != nil {
		log.Printf("attention_resolve: ack failed agentId=%s commandId=%s: %v", c.agentID, commandID, err)
	}
}

// --- Agent-command SSE transport (GET /v1/agents/:agentId/commands) ----------
//
// The platform delivers agent-scoped commands as a long-lived Server-Sent Events
// stream (acme-platform packages/api/src/routes/agents.ts): it subscribes
// to the redis channel `agent:<id>:commands` and writes each command as an
// `event: command` frame whose `data:` line is the JSON envelope, interspersed
// with `:ping` keepalive comments. There is NO one-shot poll endpoint — SSE is
// the only delivery path (#341 follow-up). This consumer holds the stream open,
// parses frames incrementally, dispatches each `command` event to the consumer,
// and reconnects with capped backoff. Duplicate delivery is safe — the store's
// CAS + idempotency make a re-applied resolution a no-op — which matters because
// the platform replays un-acked commands on reconnect.

// attentionStreamInitialBackoff / attentionStreamMaxBackoff bound the reconnect
// backoff: it doubles from the initial value, is capped at the max, and resets
// to the initial value after a frame is received on a healthy connection.
const (
	attentionStreamInitialBackoff = 1 * time.Second
	attentionStreamMaxBackoff     = 30 * time.Second
)

// attentionStreamHTTPClient has no request timeout — the command stream is
// long-lived, so a Client.Timeout would sever a healthy idle connection. Idle
// death is handled by the platform's `:ping` keepalive plus the reconnect loop.
var attentionStreamHTTPClient = &http.Client{Timeout: 0}

// agentCommandEnvelope is one SSE `data:` frame — the command the platform
// relays (attention-service.ts relayResolution). It tolerates both the
// id/commandId and type/commandType spellings the platform uses.
type agentCommandEnvelope struct {
	ID          string          `json:"id"`
	CommandID   string          `json:"commandId"`
	Type        string          `json:"type"`
	CommandType string          `json:"commandType"`
	Payload     json.RawMessage `json:"payload"`
	CreatedAt   time.Time       `json:"createdAt"`
}

func (e agentCommandEnvelope) toPending() PendingCommand {
	id := e.ID
	if id == "" {
		id = e.CommandID
	}
	typ := e.Type
	if typ == "" {
		typ = e.CommandType
	}
	return PendingCommand{ID: id, Type: typ, Payload: e.Payload, CreatedAt: e.CreatedAt}
}

// StartAttentionCommandStream opens the agent-command SSE stream and dispatches
// each attention_resolve command to the consumer, reconnecting with capped
// backoff until ctx is cancelled. On an HTTP 404 (the agent no longer exists —
// evicted after its TTL) it invokes onAgentGone once and returns, so the caller
// can re-register and restart the stream against the new agent id. onAgentGone
// may be nil.
func StartAttentionCommandStream(ctx context.Context, client *Client, consumer *AttentionCommandConsumer, agentID string, onAgentGone func()) {
	if client == nil || consumer == nil || agentID == "" {
		return
	}
	go runAttentionCommandStream(ctx, client, consumer, agentID, onAgentGone, attentionStreamInitialBackoff, attentionStreamMaxBackoff)
}

// runAttentionCommandStream is the reconnect loop. initialBackoff/maxBackoff are
// parameters (not the package consts) so tests can drive it with tiny delays.
func runAttentionCommandStream(ctx context.Context, client *Client, consumer *AttentionCommandConsumer, agentID string, onAgentGone func(), initialBackoff, maxBackoff time.Duration) {
	backoff := initialBackoff
	for {
		if ctx.Err() != nil {
			return
		}
		gone, gotFrame, err := streamAgentCommands(ctx, client, consumer, agentID)
		if gone {
			// Only signal if we are still the live stream — a caller-driven
			// cancel (ctx done) races with a genuine 404 and must not re-fire.
			if ctx.Err() == nil && onAgentGone != nil {
				onAgentGone()
			}
			return
		}
		if gotFrame {
			backoff = initialBackoff // healthy connection — reset backoff
		}
		if err != nil && ctx.Err() == nil {
			log.Printf("attention command stream: disconnected (agent=%s), reconnecting in %s: %v", agentID, backoff, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff = backoff * 2; backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// streamAgentCommands opens ONE SSE connection and dispatches command frames
// until the stream ends, ctx is cancelled, or an error occurs. It returns
// (agentGone, gotFrame, err): agentGone is true on HTTP 404; gotFrame is true if
// at least one command frame was dispatched (used to reset the reconnect
// backoff). A ctx-cancelled read is not an error.
func streamAgentCommands(ctx context.Context, client *Client, consumer *AttentionCommandConsumer, agentID string) (agentGone bool, gotFrame bool, err error) {
	req, reqErr := client.newRequest(ctx, requestSpec{
		Op:       api.OpAgentsStreamCommands,
		PathArgs: []string{agentID},
		Headers: map[string]string{
			"Accept":        "text/event-stream",
			"Cache-Control": "no-cache",
		},
	})
	if reqErr != nil {
		return false, false, fmt.Errorf("attention command stream: request: %w", reqErr)
	}

	resp, doErr := attentionStreamHTTPClient.Do(req)
	if doErr != nil {
		if ctx.Err() != nil {
			return false, false, nil // cancelled during connect
		}
		return false, false, fmt.Errorf("attention command stream: connect: %w", doErr)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return true, false, nil
	}
	if resp.StatusCode >= 400 {
		return false, false, fmt.Errorf("attention command stream: server returned %d", resp.StatusCode)
	}
	if consumer != nil && consumer.onConnected != nil {
		go consumer.onConnected()
	}

	reader := bufio.NewReader(resp.Body)
	var eventType string
	var data strings.Builder
	// dispatch delivers the accumulated frame at an event boundary (blank line)
	// and resets the frame accumulators.
	dispatch := func() {
		event := eventType
		payload := data.String()
		eventType = ""
		data.Reset()
		if event != "command" || payload == "" {
			return
		}
		var env agentCommandEnvelope
		if e := json.Unmarshal([]byte(payload), &env); e != nil {
			log.Printf("attention command stream: skipping unparseable frame: %v", e)
			return
		}
		cmd := env.toPending()
		if cmd.ID == "" || cmd.Type == "" {
			return
		}
		cmd.Frame = json.RawMessage(payload)
		gotFrame = true
		_ = consumer.Execute(ctx, cmd)
	}

	for {
		line, readErr := reader.ReadString('\n')
		if line != "" {
			applySSELine(strings.TrimRight(line, "\r\n"), &eventType, &data, dispatch)
		}
		if readErr != nil {
			if ctx.Err() != nil || readErr == io.EOF {
				// Clean close / cancel: do NOT dispatch a partial trailing frame.
				return false, gotFrame, nil
			}
			return false, gotFrame, fmt.Errorf("attention command stream: read: %w", readErr)
		}
	}
}

// applySSELine folds one SSE line into the in-progress frame: a blank line ends
// the event (dispatch), a ':'-prefixed line is a comment/keepalive (ignored),
// and a `field: value` line updates the event type or appends a data line.
func applySSELine(line string, eventType *string, data *strings.Builder, dispatch func()) {
	switch {
	case line == "":
		dispatch()
	case strings.HasPrefix(line, ":"):
		// comment / keepalive (":ping") — ignore.
	default:
		field, value := splitSSEField(line)
		switch field {
		case "event":
			*eventType = value
		case "data":
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(value)
		}
		// "id" / "retry" / unknown fields are ignored.
	}
}

// splitSSEField splits a `field: value` SSE line, stripping a single optional
// leading space from the value (per the SSE spec). A line with no colon is a
// field name with an empty value.
func splitSSEField(line string) (field, value string) {
	idx := strings.IndexByte(line, ':')
	if idx < 0 {
		return line, ""
	}
	return line[:idx], strings.TrimPrefix(line[idx+1:], " ")
}
