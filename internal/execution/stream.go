// stream.go parses NDJSON output from AI CLI adapters (Claude, Codex, Gemini,
// Grok, OpenCode) to extract token usage, tool calls, and other events.
// Supports multiple output formats with a unified TokenAccumulator.
package execution

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/nightgauge/nightgauge/internal/execution/adapters"
	"github.com/nightgauge/nightgauge/internal/intelligence/tokens"
)

// StreamEvent represents a single NDJSON event from Claude's stream-json output.
type StreamEvent struct {
	Type string `json:"type"`

	// Result is the terminal "result" event's payload, which the CLI sets to
	// the assistant's final TEXT — a JSON string, not an object. It MUST stay
	// raw: declaring it as a struct made json.Unmarshal fail on the whole line,
	// so the terminal event was dropped and every claude run booked zero
	// tokens (#300). Token usage is NOT in here; see Usage.
	// Shape verified in testdata/claude_stream_real_capture.jsonl.
	Result json.RawMessage `json:"result,omitempty"`

	// Usage is the token payload on a "result" event, which the CLI puts at
	// the TOP level of the event — not nested under `result` (#300).
	Usage *TokenUsage `json:"usage,omitempty"`

	// TotalCostUSD is set on a "result" event: what the CLI says the session
	// has cost so far. Cumulative, unlike Usage.
	TotalCostUSD *float64 `json:"total_cost_usd,omitempty"`

	// For "content_block_start" / "content_block_delta" events
	ContentBlock *ContentBlock `json:"content_block,omitempty"`

	// For "assistant" / "message" events
	Message *StreamMessage `json:"message,omitempty"`

	// Session ID for conversation resumption
	SessionID string `json:"session_id,omitempty"`

	// ParentToolUseID is set on a claude event a subagent produced: the id of
	// the Task tool call that started it. Main-thread events carry null. The
	// stage turn budget counts main-thread turns only, as --max-turns does
	// (#1652).
	ParentToolUseID string `json:"parent_tool_use_id,omitempty"`

	// Subtype for tool_use events
	Subtype string `json:"subtype,omitempty"`

	// Model is set on system/init events: the requested model, canonicalized
	// by the CLI (#91).
	Model string `json:"model,omitempty"`

	// OriginalModel/FallbackModel/RefusalCategory are set on the CLI's
	// system/model_refusal_fallback event (#91): a safety refusal makes the
	// CLI silently retry the turn on a fallback model and still exit 0.
	// See docs/FAILURE_TAXONOMY.md § Model Refusal Fallback for a captured event.
	OriginalModel   string `json:"original_model,omitempty"`
	FallbackModel   string `json:"fallback_model,omitempty"`
	RefusalCategory string `json:"api_refusal_category,omitempty"`

	// OpenCodeToolStartedAt is set only by ParseOpenCodeStreamLine on a
	// tool_use event that carries part.state.time.start (epoch
	// milliseconds): when the tool itself began, which 1.18.30 always
	// observes strictly before the tool_use event's own emission (it emits
	// tool_use only once a call has completed or errored). The Nightgauge
	// OpenCode plugin handshake's late-sentinel check (manager.go,
	// opencodeplugin.VerifyNotLate, #1635 fix round) reads this instead of
	// the time its own reader saw the line, so a sentinel written while the
	// tool was already running, but before the line reached the manager,
	// still reads as late. Zero when absent or not opencode's stream.
	OpenCodeToolStartedAt int64 `json:"-"`

	// OpenCodeStepReason is a step_finish event's part.reason, set only by
	// ParseOpenCodeStreamLine: "stop" ends the session, and anything else,
	// "tool-calls" among them, means another step follows. The stage turn
	// budget reads it (#1652). Empty when absent.
	OpenCodeStepReason string `json:"-"`

	// Event is the API stream event a "stream_event" line wraps. The CLI
	// emits these only with --include-partial-messages, which a
	// conversational turn passes (#1569) and a pipeline stage does not.
	// Shape verified in internal/conversation/testdata.
	Event *StreamAPIEvent `json:"event,omitempty"`

	// Plugins is set on system/init: the plugins this session loaded (#2723).
	// Absent and empty are different readings, so a missing key stays nil.
	Plugins []StreamPlugin `json:"plugins,omitempty"`

	// ClaudeCodeVersion is set on system/init: the CLI's own version. The
	// plugin gate names it against the supported floor on a stop (#2883).
	ClaudeCodeVersion string `json:"claude_code_version,omitempty"`

	// PerTurnEffortActive is set on system/init: whether the CLI applied the
	// --effort it was given. The CLI drops a rung the model has no axis for
	// with no warning, so this is how a turn learns what effort ran (#1568).
	PerTurnEffortActive *bool `json:"per_turn_effort_active,omitempty"`
}

// StreamPlugin is one entry of a system/init event's plugins list. Shape
// verified in testdata/claude_init_plugin_present.jsonl.
type StreamPlugin struct {
	Name    string `json:"name"`
	Source  string `json:"source,omitempty"`
	Version string `json:"version,omitempty"`
	// Path is the directory the plugin loaded from; for a --plugin-dir load it
	// is the directory given (checked live, #2883).
	Path string `json:"path,omitempty"`
}

// StreamAPIEvent is one API streaming event: message_start,
// content_block_start, content_block_delta, content_block_stop,
// message_delta or message_stop.
type StreamAPIEvent struct {
	Type string `json:"type"`
	// Index is the content block a content_block_* event belongs to.
	Index int `json:"index"`
	// Delta is a content_block_delta's delta.
	Delta *StreamAPIDelta `json:"delta,omitempty"`
	// Message is message_start's message: its id and its usage so far.
	Message *StreamMessage `json:"message,omitempty"`
	// Usage is message_delta's usage: the message's running output count.
	Usage *TokenUsage `json:"usage,omitempty"`
}

// StreamAPIDelta is a content_block_delta's delta. Only text_delta carries
// reply text; thinking and signature deltas are never reply text.
type StreamAPIDelta struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// TextDelta returns the reply text a stream_event content_block_delta carries,
// with the content block it belongs to. ok is false for every other event.
func (e *StreamEvent) TextDelta() (block int, text string, ok bool) {
	if e == nil || e.Type != "stream_event" || e.Event == nil || e.Event.Type != "content_block_delta" ||
		e.Event.Delta == nil || e.Event.Delta.Type != "text_delta" {
		return 0, "", false
	}
	return e.Event.Index, e.Event.Delta.Text, true
}

// StreamMessage contains message-level data.
type StreamMessage struct {
	Usage *TokenUsage `json:"usage,omitempty"`

	// ID is the API message id. The CLI emits one assistant event per content
	// block and repeats the turn's usage snapshot on each, so this is the key
	// that separates "another block of the same turn" from "a new turn" (#300).
	ID string `json:"id,omitempty"`

	// Model is the model that served this message. After a refusal fallback
	// every assistant message reports the fallback model, so the LAST
	// observed value is the stage's served model (#91).
	Model string `json:"model,omitempty"`

	// ContentTypes is the type of each of the message's content blocks: a
	// tool_use block means the turn asks for another, which the stage turn
	// budget reads (#1652).
	ContentTypes MessageContentTypes `json:"content,omitempty"`
}

// MessageContentTypes reads a message's content as the list of its blocks'
// types. A user message's content can be a plain string; that reads as no
// blocks rather than failing the whole event.
type MessageContentTypes []string

// UnmarshalJSON keeps each block's type and ignores content of any other
// shape.
func (c *MessageContentTypes) UnmarshalJSON(data []byte) error {
	var blocks []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(data, &blocks) != nil {
		*c = nil
		return nil
	}
	types := make([]string, 0, len(blocks))
	for _, b := range blocks {
		types = append(types, b.Type)
	}
	*c = types
	return nil
}

// TokenUsage holds token count data from Claude's output.
type TokenUsage struct {
	InputTokens        int                `json:"input_tokens"`
	OutputTokens       int                `json:"output_tokens"`
	CacheCreationInput int                `json:"cache_creation_input_tokens,omitempty"`
	CacheReadInput     int                `json:"cache_read_input_tokens,omitempty"`
	CacheCreation      CacheCreationUsage `json:"cache_creation,omitempty"`
}

// CacheCreationUsage is Anthropic's cache-write breakdown by billing TTL.
// The flat CacheCreationInput count remains the authoritative total; older
// adapters may omit this nested split.
type CacheCreationUsage struct {
	Ephemeral5mInput int `json:"ephemeral_5m_input_tokens,omitempty"`
	Ephemeral1hInput int `json:"ephemeral_1h_input_tokens,omitempty"`
}

// ContentBlock represents a content block in the stream.
type ContentBlock struct {
	Type  string `json:"type"`
	ID    string `json:"id,omitempty"`
	Name  string `json:"name,omitempty"`
	Input string `json:"input,omitempty"`
}

// TokenAccumulator tracks cumulative token usage across a stage.
type TokenAccumulator struct {
	InputTokens  int
	OutputTokens int
	CacheCreated int
	// CacheCreated5m and CacheCreated1h preserve Anthropic's billable TTL
	// split. Call CacheCreationByTTL to reconcile an omitted/partial split
	// against CacheCreated before pricing or forwarding it.
	CacheCreated5m int
	CacheCreated1h int
	CacheRead      int
	// PremiumRequests is the copilot billing unit. The GitHub Copilot CLI is
	// subscription-based and emits no token counts — its measurable consumption
	// is the premium-request count from its stats footer (#52). Zero for
	// token-metered adapters (claude/codex/gemini).
	PremiumRequests int

	// turns holds the largest usage snapshot seen for each assistant turn,
	// keyed by message id, and turnTotal their running sum. Claude's assistant
	// usage is per-turn, not cumulative, and the CLI repeats a turn's snapshot
	// on every content block — so turns are deduped by id, then summed. This is
	// the only accounting a stage killed before a result event leaves behind,
	// and the only one that sees subagent turns at all (#300).
	turns     map[string]TokenUsage
	turnTotal TokenUsage

	// resultTotal sums the `usage` of every result envelope. A run can emit
	// several (in-process continuations, subagent handoffs) and their usage
	// payloads are per-envelope DELTAS — verified in
	// testdata/claude_stream_subagent_multi_result.jsonl, where the second
	// envelope is smaller than the first in every field and the two sum to the
	// main thread's turn totals. Only `total_cost_usd` is session-cumulative,
	// which is the asymmetry #256 was booked against. Matches the TS
	// TokenAccumulator.add(), which likewise sums envelope token counts.
	resultTotal TokenUsage

	// PeakStepInputTokens is the largest prompt one model step sent: its
	// input plus its cache-read and cache-write tokens. The summed pools grow
	// with every turn, so only this says how close a stage came to its
	// context window. The opencode parser and the Claude stream-json
	// parser's assistant turns (#2178) see per-step usage; 0 means not
	// observed.
	PeakStepInputTokens int

	// openCode is the opencode parser's per-run state (OpenCode).
	openCode *OpenCodeStream

	// streamMessageID is the id of the message the latest stream_event
	// message_start opened: the message a following message_delta's usage
	// belongs to.
	streamMessageID string
}

// ParseStreamLine parses a single NDJSON line from Claude's stream-json output.
// Returns the parsed event and whether token usage was updated.
func (acc *TokenAccumulator) ParseStreamLine(line string) (*StreamEvent, bool) {
	line = strings.TrimSpace(line)
	if line == "" || line[0] != '{' {
		return nil, false
	}

	var event StreamEvent
	if err := json.Unmarshal([]byte(line), &event); err != nil {
		return nil, false
	}

	tokenUpdated := false

	// Extract token usage from various event types
	switch event.Type {
	case "result":
		// This envelope's usage, on the event's top-level `usage` (#300).
		// Summed, not maxed: envelopes carry deltas, so a run that emits
		// several would otherwise book only its largest one.
		if event.Usage != nil {
			acc.addResultUsage(event.Usage)
			tokenUpdated = true
		}

	case "assistant":
		// Per-turn usage, the only accounting a stage killed/timed out before
		// the result event ever produces (#300).
		if event.Message != nil && event.Message.Usage != nil {
			acc.addTurnUsage(event.Message.ID, event.Message.Usage)
			tokenUpdated = true
		}

	case "message":
		if event.Message != nil && event.Message.Usage != nil {
			acc.updateFromUsage(event.Message.Usage)
			tokenUpdated = true
		}

	case "stream_event":
		// Partial messages (--include-partial-messages, #1569): usage
		// arrives before the message's assistant event does, so a token
		// ceiling sees a long reply grow instead of only its last block.
		// message_start carries the message id and its input; message_delta
		// carries no id and belongs to the message message_start opened.
		// Both fold into the same per-message bucket the assistant events
		// use, keyed by that id, so nothing is counted twice.
		if event.Event == nil {
			break
		}
		switch event.Event.Type {
		case "message_start":
			if event.Event.Message != nil {
				acc.streamMessageID = event.Event.Message.ID
				if event.Event.Message.Usage != nil {
					acc.addTurnUsage(acc.streamMessageID, event.Event.Message.Usage)
					tokenUpdated = true
				}
			}
		case "message_delta":
			if event.Event.Usage != nil {
				acc.addTurnUsage(acc.streamMessageID, event.Event.Usage)
				tokenUpdated = true
			}
		}
	}

	return &event, tokenUpdated
}

// addResultUsage folds one result envelope's usage into the accumulator.
// Envelope usage is a delta, so envelopes sum; the running sum is then folded
// in by max against the per-turn sum, because neither source is complete on
// its own: envelopes carry the true output count but omit subagent turns,
// while turn snapshots see subagents but report output as a partial.
func (acc *TokenAccumulator) addResultUsage(usage *TokenUsage) {
	acc.resultTotal.InputTokens += usage.InputTokens
	acc.resultTotal.OutputTokens += usage.OutputTokens
	acc.resultTotal.CacheCreationInput += usage.CacheCreationInput
	acc.resultTotal.CacheCreation.Ephemeral5mInput += usage.CacheCreation.Ephemeral5mInput
	acc.resultTotal.CacheCreation.Ephemeral1hInput += usage.CacheCreation.Ephemeral1hInput
	acc.resultTotal.CacheReadInput += usage.CacheReadInput
	acc.updateFromUsage(&acc.resultTotal)
}

// addTurnUsage folds one assistant turn's usage snapshot into the accumulator.
//
// The CLI emits an assistant event per content block (thinking, tool_use,
// text), each repeating that turn's usage, so snapshots are deduped by message
// id — per-field max within a turn, summed across turns. An empty id folds
// every id-less event into one bucket: that can only under-count, never
// fabricate cost, which is the safe direction for a budget input.
func (acc *TokenAccumulator) addTurnUsage(id string, usage *TokenUsage) {
	if acc.turns == nil {
		acc.turns = make(map[string]TokenUsage)
	}
	turn := acc.turns[id]
	acc.turnTotal.InputTokens += raiseMax(&turn.InputTokens, usage.InputTokens)
	acc.turnTotal.OutputTokens += raiseMax(&turn.OutputTokens, usage.OutputTokens)
	acc.turnTotal.CacheCreationInput += raiseMax(&turn.CacheCreationInput, usage.CacheCreationInput)
	acc.turnTotal.CacheCreation.Ephemeral5mInput += raiseMax(
		&turn.CacheCreation.Ephemeral5mInput, usage.CacheCreation.Ephemeral5mInput,
	)
	acc.turnTotal.CacheCreation.Ephemeral1hInput += raiseMax(
		&turn.CacheCreation.Ephemeral1hInput, usage.CacheCreation.Ephemeral1hInput,
	)
	acc.turnTotal.CacheReadInput += raiseMax(&turn.CacheReadInput, usage.CacheReadInput)
	acc.turns[id] = turn
	// One turn's prompt is its input plus what it read from and wrote to the
	// cache (#2178): the per-step size the opencode parser already records,
	// so a claude-headless stage's peak context lands in the stage record
	// too.
	if prompt := turn.InputTokens + turn.CacheReadInput + turn.CacheCreationInput; prompt > acc.PeakStepInputTokens {
		acc.PeakStepInputTokens = prompt
	}
	acc.updateFromUsage(&acc.turnTotal)
}

// raiseMax raises *dst to v when v is larger and returns the increase, so a
// running sum can be maintained without rescanning every turn.
func raiseMax(dst *int, v int) int {
	if v <= *dst {
		return 0
	}
	delta := v - *dst
	*dst = v
	return delta
}

// updateFromUsage folds a running whole-stage total into the exposed counters.
// Its two callers each pass their own source's running sum — result envelopes
// or assistant turns — and the max keeps the better-informed of the two per
// field without ever exceeding a real observation, so a partial sum can never
// lower a total that another source already established.
func (acc *TokenAccumulator) updateFromUsage(usage *TokenUsage) {
	raiseMax(&acc.InputTokens, usage.InputTokens)
	raiseMax(&acc.OutputTokens, usage.OutputTokens)
	raiseMax(&acc.CacheCreated, usage.CacheCreationInput)
	raiseMax(&acc.CacheCreated5m, usage.CacheCreation.Ephemeral5mInput)
	raiseMax(&acc.CacheCreated1h, usage.CacheCreation.Ephemeral1hInput)
	raiseMax(&acc.CacheRead, usage.CacheReadInput)
}

// CacheCreationByTTL returns the cache-write total split into its billing
// pools. When the CLI supplies only a flat total (or a partial nested split),
// the unclassified remainder is assigned to the cheaper 5-minute tier. That
// preserves every observed token while keeping computed cost a conservative
// floor rather than inventing the more expensive 1-hour attribution.
func (acc *TokenAccumulator) CacheCreationByTTL() (fiveMinute, oneHour int) {
	return tokens.NormalizeCacheCreation(acc.CacheCreated, acc.CacheCreated5m, acc.CacheCreated1h)
}

// Total returns the total token count (input + output).
func (acc *TokenAccumulator) Total() int {
	return acc.InputTokens + acc.OutputTokens
}

// ModelRefusalFallback describes the claude CLI's internal model swap on a
// safety refusal (#91): the CLI emits a system/model_refusal_fallback event,
// silently retries the turn on the fallback model, and the session still
// exits 0. See docs/FAILURE_TAXONOMY.md § Model Refusal Fallback.
type ModelRefusalFallback struct {
	OriginalModel   string
	FallbackModel   string
	RefusalCategory string
}

// ServedModelTracker derives the model that ACTUALLY served a stage from the
// stream, which is not guaranteed to be the requested one: the CLI's refusal
// fallback swaps models mid-session without failing the run (#91).
// Attribution only — the fallback is CLI safety behavior and is never
// suppressed or retried here.
type ServedModelTracker struct {
	// ServedModel is the last model observed in the stream: seeded by
	// system/init (the canonicalized requested model), overridden by each
	// message's model and by a refusal fallback event. Empty when the stream
	// carried no model information (non-claude adapters, plain-text output).
	ServedModel string
	// Fallback is non-nil once a model_refusal_fallback event was observed.
	Fallback *ModelRefusalFallback
}

// Observe updates the tracker from one parsed stream event. It returns the
// fallback record when THIS event is a model_refusal_fallback, as the
// caller's hook for the one-time observable log line.
func (t *ServedModelTracker) Observe(event *StreamEvent) *ModelRefusalFallback {
	if t == nil || event == nil {
		return nil
	}
	switch event.Type {
	case "system":
		if event.Subtype == "model_refusal_fallback" && event.FallbackModel != "" {
			fb := &ModelRefusalFallback{
				OriginalModel:   event.OriginalModel,
				FallbackModel:   event.FallbackModel,
				RefusalCategory: event.RefusalCategory,
			}
			t.Fallback = fb
			t.ServedModel = event.FallbackModel
			return fb
		}
		if event.Subtype == "init" && event.Model != "" && t.ServedModel == "" {
			t.ServedModel = event.Model
		}
	case "assistant", "message":
		if event.Message != nil && event.Message.Model != "" {
			t.ServedModel = event.Message.Model
		}
	}
	return nil
}

// --- Codex NDJSON stream parsing ---

// codexEvent represents a Codex CLI NDJSON event.
type codexEvent struct {
	Type  string      `json:"type"`
	Item  *codexItem  `json:"item,omitempty"`
	Usage *codexUsage `json:"usage,omitempty"`
}

type codexItem struct {
	Type             string `json:"type"`
	Text             string `json:"text,omitempty"`
	Status           string `json:"status,omitempty"`
	Command          string `json:"command,omitempty"`
	AggregatedOutput string `json:"aggregated_output,omitempty"`
}

// codexUsage is the token payload on a `turn.completed` event. Following the
// OpenAI convention, InputTokens is the cache-inclusive prompt total and
// CachedInputTokens its cached subset (mapped onto CacheRead). @see Issue #4027
type codexUsage struct {
	InputTokens       int `json:"input_tokens"`
	CachedInputTokens int `json:"cached_input_tokens,omitempty"`
	OutputTokens      int `json:"output_tokens"`
}

// ParseCodexStreamLine parses a single NDJSON line from Codex CLI output.
// Token usage is extracted from the `turn.completed` event's `usage` payload
// (#4027, superseding the earlier "no native token counts" assumption).
func (acc *TokenAccumulator) ParseCodexStreamLine(line string) (*StreamEvent, bool) {
	line = strings.TrimSpace(line)
	if line == "" || line[0] != '{' {
		return nil, false
	}

	var raw codexEvent
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		return nil, false
	}

	// Map Codex events to unified StreamEvent
	event := &StreamEvent{Type: raw.Type}
	tokenUpdated := false
	if raw.Type == "item.completed" && raw.Item != nil {
		if raw.Item.Type == "agent_message" {
			event.Type = "message"
			event.Subtype = "text"
		} else {
			// The completed item's own type (command_execution,
			// file_change, ...), which the stage turn budget reads (#1652).
			event.Subtype = raw.Item.Type
		}
	}

	// turn.completed carries PER-TURN token usage. Unlike Claude/Gemini (which
	// report cumulative totals → max), Codex reports each turn independently, so
	// sum across turns to total the invocation. input_tokens is cache-inclusive;
	// clamp negatives, clamp the cached subset to the prompt total, and store
	// only the non-cached remainder so input/cacheRead are disjoint pools (the
	// same convention the SDK and Claude parsers use). @see Issue #4027
	if raw.Type == "turn.completed" && raw.Usage != nil {
		u := raw.Usage
		input := u.InputTokens
		if input < 0 {
			input = 0
		}
		output := u.OutputTokens
		if output < 0 {
			output = 0
		}
		cached := u.CachedInputTokens
		if cached < 0 {
			cached = 0
		}
		if cached > input {
			cached = input
		}
		acc.InputTokens += input - cached
		acc.OutputTokens += output
		acc.CacheRead += cached
		tokenUpdated = true
	}

	return event, tokenUpdated
}

// --- Gemini stream-json NDJSON parsing ---

// geminiEvent represents a Gemini CLI stream-json NDJSON event.
type geminiEvent struct {
	Type     string         `json:"type"`
	Status   string         `json:"status,omitempty"`
	Stats    map[string]int `json:"stats,omitempty"`
	Role     string         `json:"role,omitempty"`
	Content  string         `json:"content,omitempty"`
	Severity string         `json:"severity,omitempty"`
	Message  string         `json:"message,omitempty"`
	Error    *geminiError   `json:"error,omitempty"`
	Result   *geminiResult  `json:"result,omitempty"`
}

type geminiError struct {
	Message string `json:"message,omitempty"`
	Type    string `json:"type,omitempty"`
}

type geminiResult struct {
	Usage *geminiResultUsage `json:"usage,omitempty"`
}

type geminiResultUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	Input        int `json:"input,omitempty"` // alternate key
	Cached       int `json:"cached,omitempty"`
}

// normalizeCacheInclusiveInput splits a cache-INCLUSIVE prompt total into its
// disjoint (non-cached, cached) components: clamps negatives and clamps the
// cached subset to the prompt total. Gemini reports the prompt count
// cache-inclusive (it already contains the cached subset), so storing it
// verbatim alongside the cached subset would double-count cached tokens in
// TotalTokens(). Mirrors the inline #4027 Codex normalization. (#4036)
func normalizeCacheInclusiveInput(input, cached int) (nonCached, cachedClamped int) {
	if input < 0 {
		input = 0
	}
	if cached < 0 {
		cached = 0
	}
	if cached > input {
		cached = input
	}
	return input - cached, cached
}

// ParseGeminiStreamLine parses a single NDJSON line from Gemini CLI stream-json output.
// Extracts token usage from "result" events with stats or result.usage fields.
func (acc *TokenAccumulator) ParseGeminiStreamLine(line string) (*StreamEvent, bool) {
	line = strings.TrimSpace(line)
	if line == "" || line[0] != '{' {
		return nil, false
	}

	var raw geminiEvent
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		return nil, false
	}

	event := &StreamEvent{Type: raw.Type}
	tokenUpdated := false

	switch raw.Type {
	case "result":
		// Token usage from stats field (primary)
		if raw.Stats != nil {
			inputTokens := raw.Stats["input_tokens"]
			if inputTokens == 0 {
				inputTokens = raw.Stats["input"]
			}
			outputTokens := raw.Stats["output_tokens"]
			// Gemini's input count is cache-INCLUSIVE; store only the non-cached
			// remainder so input/cacheRead stay disjoint pools (no double-count
			// in TotalTokens). Mirrors the #4027 Codex normalization. (#4036)
			nonCachedInput, cached := normalizeCacheInclusiveInput(inputTokens, raw.Stats["cached"])

			if nonCachedInput > acc.InputTokens {
				acc.InputTokens = nonCachedInput
				tokenUpdated = true
			}
			if outputTokens > acc.OutputTokens {
				acc.OutputTokens = outputTokens
				tokenUpdated = true
			}
			if cached > acc.CacheRead {
				acc.CacheRead = cached
				tokenUpdated = true
			}
		}

		// Fallback: token usage from result.usage field
		if raw.Result != nil && raw.Result.Usage != nil {
			u := raw.Result.Usage
			inputTokens := u.InputTokens
			if inputTokens == 0 {
				inputTokens = u.Input
			}
			// Cache-inclusive input → disjoint (non-cached, cached). #4036
			nonCachedInput, cached := normalizeCacheInclusiveInput(inputTokens, u.Cached)
			if nonCachedInput > acc.InputTokens {
				acc.InputTokens = nonCachedInput
				tokenUpdated = true
			}
			if u.OutputTokens > acc.OutputTokens {
				acc.OutputTokens = u.OutputTokens
				tokenUpdated = true
			}
			if cached > acc.CacheRead {
				acc.CacheRead = cached
				tokenUpdated = true
			}
		}

	case "message":
		if raw.Role == "assistant" {
			event.Subtype = "text"
		}
	}

	return event, tokenUpdated
}

// --- Copilot plain-text stats-footer parsing ---
//
// The GitHub Copilot CLI does NOT emit NDJSON — it prints the agent's response
// as plain text followed by a human-readable stats footer (suppressed only by
// the `-s` flag, which the adapter deliberately does not pass). The footer
// carries the CLI's own premium-request estimate and a session id, e.g.:
//
//	Session ID: 221b5571-3998-47e1-b57a-552cf9078947
//	Duration: 50s
//	Usage: Total usage est: 3 Premium requests
//	Total code changes: 12 lines added, 4 lines removed
//
// Copilot is subscription-based and reports no token counts, so the accumulator
// records the real premium-request count (the billable unit) instead of the
// silent-zero token totals the Claude parser produced when copilot fell through
// to it (#52).

// copilotPremiumRequestsRe extracts the premium-request estimate from the stats
// footer. Tolerates the "Total usage est: N" prefix and a bare "N Premium
// requests", singular/plural, and a fractional count (some models bill <1).
var copilotPremiumRequestsRe = regexp.MustCompile(`(?i)([\d]+(?:\.[\d]+)?)\s+premium\s+requests?\b`)

// copilotSessionIDRe extracts the session id from the "Session ID: <id>" footer line.
var copilotSessionIDRe = regexp.MustCompile(`(?i)^\s*session id:\s*(\S+)`)

// ParseCopilotStreamLine parses a single plain-text line from GitHub Copilot CLI
// output. It updates PremiumRequests from the stats-footer usage line and
// surfaces the session id; every line maps to a text message event so phase
// progress still starts. Copilot emits no token counts, so InputTokens/
// OutputTokens are never touched here (#52).
func (acc *TokenAccumulator) ParseCopilotStreamLine(line string) (*StreamEvent, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return nil, false
	}

	event := &StreamEvent{Type: "message", Subtype: "text"}

	if m := copilotSessionIDRe.FindStringSubmatch(trimmed); m != nil {
		event.Type = "system"
		event.Subtype = "session"
		event.SessionID = m[1]
	}

	tokenUpdated := false
	if m := copilotPremiumRequestsRe.FindStringSubmatch(trimmed); m != nil {
		if v, err := strconv.ParseFloat(m[1], 64); err == nil && v >= 0 {
			// Round to the nearest whole request for the integer accumulator; the
			// footer is cumulative for the invocation, so take the max across lines
			// (a defensive no-op — the footer prints once). Never fabricate a count.
			rounded := int(v + 0.5)
			if rounded > acc.PremiumRequests {
				acc.PremiumRequests = rounded
			}
			tokenUpdated = true
		}
	}

	return event, tokenUpdated
}

// grokUsagePayload is the usage object on streaming-json `usage` / `end` lines.
type grokUsagePayload struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	ReasoningTokens          int `json:"reasoning_tokens"`
}

type grokStreamEvent struct {
	Type              string            `json:"type"`
	Data              string            `json:"data,omitempty"`
	Text              string            `json:"text,omitempty"`
	Message           string            `json:"message,omitempty"`
	SessionID         string            `json:"sessionId,omitempty"`
	SessionIDSnake    string            `json:"session_id,omitempty"`
	Usage             *grokUsagePayload `json:"usage,omitempty"`
	UsageIsIncomplete bool              `json:"usage_is_incomplete,omitempty"`
	CostIsPartial     bool              `json:"cost_is_partial,omitempty"`
	Model             string            `json:"model,omitempty"`
}

// ParseGrokStreamLine parses one Grok Build streaming-json line (#526).
func (acc *TokenAccumulator) ParseGrokStreamLine(line string) (*StreamEvent, bool) {
	line = strings.TrimSpace(line)
	if line == "" || line[0] != '{' {
		return nil, false
	}
	var ev grokStreamEvent
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		return nil, false
	}

	event := &StreamEvent{Type: ev.Type}
	if ev.SessionID != "" {
		event.SessionID = ev.SessionID
	} else if ev.SessionIDSnake != "" {
		event.SessionID = ev.SessionIDSnake
	}
	if ev.Model != "" {
		event.Model = ev.Model
	}

	tokenUpdated := false
	if ev.Usage != nil {
		acc.InputTokens = ev.Usage.InputTokens
		acc.OutputTokens = ev.Usage.OutputTokens + ev.Usage.ReasoningTokens
		acc.CacheRead = ev.Usage.CacheReadInputTokens
		acc.CacheCreated = ev.Usage.CacheCreationInputTokens
		tokenUpdated = true
		event.Usage = &TokenUsage{
			InputTokens:        ev.Usage.InputTokens,
			OutputTokens:       ev.Usage.OutputTokens + ev.Usage.ReasoningTokens,
			CacheReadInput:     ev.Usage.CacheReadInputTokens,
			CacheCreationInput: ev.Usage.CacheCreationInputTokens,
		}
	}
	return event, tokenUpdated
}

// --- OpenCode `run --format json` parsing ---
//
// Shapes observed on opencode 1.18.30 (testdata/README.md, § OpenCode). Every
// line is one event: {type, timestamp, sessionID} plus `part`, or `error` for
// an error event. The types are step_start, step_finish, tool_use (emitted
// only once a tool call completed or failed), text, reasoning (only with
// --thinking) and error. The stream carries events of the run's own session
// only: a subagent's steps never appear in it, which is why the manager folds
// child-session usage from `opencode export` after exit (opencode_usage.go).
// There is no final usage event and no model or version field.
//
// OpenCode 2.x (2.2.7, adapters/testdata/opencode-cli/, #3305) keeps those
// types and adds `retry`, written once per attempt while a provider request
// is retried: top-level `attempt` (2 on the first retry), `nextRetryAt`
// (epoch ms) and `error` {type, message, ...}. A provider 500 or a refused
// connection retries without end, and an unknown model ends on one `error`
// event with error.type `provider.no-route`. Only error.type is read: the
// message can carry a host or a response body. 2.x also renames the `task`
// tool to `subagent` and adds part.state.metadata.providerCall and
// providerResult, each {executed: bool}: whether the provider, not opencode,
// ran the tool.

// openCodeEvent is one event of the stream.
type openCodeEvent struct {
	Type      string          `json:"type"`
	SessionID string          `json:"sessionID"`
	Part      *openCodePart   `json:"part"`
	Error     json.RawMessage `json:"error"`
	// Attempt and NextRetryAt are a 2.x retry event's own fields (#3305).
	Attempt     *int   `json:"attempt"`
	NextRetryAt *int64 `json:"nextRetryAt"`
}

// openCodeEventError is the part of an error or retry event's `error` the
// parser reads: its type, never its message.
type openCodeEventError struct {
	Type string `json:"type"`
}

// openCodeErrorType returns an error or retry event's error.type, or "" when
// the event carries none or it is not an object.
func openCodeErrorType(raw json.RawMessage) string {
	var e openCodeEventError
	if len(raw) == 0 || json.Unmarshal(raw, &e) != nil {
		return ""
	}
	return e.Type
}

// openCodePart is the subset of an event's part the parser reads. The
// transcript fields (text, tool input and output) are deliberately not
// declared: nothing here may classify on them.
type openCodePart struct {
	Tool   string             `json:"tool"`
	Reason *string            `json:"reason"`
	Tokens *OpenCodeTokens    `json:"tokens"`
	Cost   *float64           `json:"cost"`
	State  *openCodeToolState `json:"state"`
}

// openCodeToolState is a tool_use part's outcome. Error is compared with
// OpenCode's own rejection message only; it is never copied anywhere.
type openCodeToolState struct {
	Status   string                `json:"status"`
	Error    string                `json:"error"`
	Time     *openCodeToolTiming   `json:"time"`
	Metadata *openCodeToolMetadata `json:"metadata"`
}

// openCodeToolMetadata is the part of a 2.x tool_use part.state.metadata the
// parser reads (#3305): whether the provider executed the call and returned
// its result itself, as a provider-side tool does, rather than opencode
// running it. Captured on 2.2.7 as {"executed": false} on every local tool.
// Nothing else of the metadata (tool output, raw input) is declared.
type openCodeToolMetadata struct {
	ProviderCall   *openCodeProviderExecution `json:"providerCall"`
	ProviderResult *openCodeProviderExecution `json:"providerResult"`
}

type openCodeProviderExecution struct {
	Executed bool `json:"executed"`
}

// providerExecuted reports whether the provider ran the call.
func (m *openCodeToolMetadata) providerExecuted() bool {
	return m != nil && ((m.ProviderCall != nil && m.ProviderCall.Executed) ||
		(m.ProviderResult != nil && m.ProviderResult.Executed))
}

// openCodeToolTiming is a tool_use part's state.time (#1635 fix round):
// Start is when the tool itself began, epoch milliseconds, observed earlier
// than the tool_use event's own emission — 1.18.30 emits tool_use only once
// a call completed or errored, so reading this instead of the manager's own
// wall clock at the moment it saw the line is what lets the Nightgauge
// OpenCode plugin handshake's late-sentinel check (VerifyNotLate,
// internal/execution/opencodeplugin) catch a sentinel written between a
// tool's real start and the line reaching the manager.
type openCodeToolTiming struct {
	Start int64 `json:"start"`
}

// OpenCodeTokens is OpenCode's per-step (step_finish part.tokens) and
// per-session (export info.tokens) usage. OpenCode derives Input with both
// cache pools subtracted and Output with Reasoning subtracted, so the five
// fields are disjoint and each sums on its own.
type OpenCodeTokens struct {
	Input     int `json:"input"`
	Output    int `json:"output"`
	Reasoning int `json:"reasoning"`
	Cache     struct {
		Read  int `json:"read"`
		Write int `json:"write"`
	} `json:"cache"`
}

// openCodeRejectedToolError is the error OpenCode 1.18.30 gives a tool call
// whose permission request it rejected because the permission resolved to
// "ask" and a headless run auto-rejects it (captured verbatim:
// testdata/opencode_auto_reject_stream.jsonl). Bundled source also has this
// exact text with " with the following feedback: ${this.feedback}" appended
// for an interactive human's own rejection — never a headless pipeline run's
// own path, but openCodeIsRejectedToolError's prefix match (below) still
// recognizes it, on the same reasoning as the "deny" prefix.
const openCodeRejectedToolError = "The user rejected permission to use this specific tool call."

// openCodeRuleDeniedToolErrorPrefix is the DIFFERENT error text 1.18.30 gives
// a tool call whose permission resolved to "deny" directly (bundled source:
// `The user has specified a rule which prevents you from using this specific
// tool call. Here are some of the relevant rules ${JSON.stringify(this.ruleset)}`)
// — #1638's own generated permission map never sets "ask" (ADR-022 § 9), so
// every stage running under it hits this path, never openCodeRejectedToolError's
// exact one. A bounded probe against the real binary
// (internal/execution/adapters' opencode_guard_integration_test.go,
// TestOpenCodeOutsideReadRejected) confirms the observed text matches.
// #1638 fix round finding (AC3): before this constant existed,
// RejectedToolCalls (below) never counted a "deny" rejection, and every
// classification path that depends on it (openCodeOutcome.marker's
// RejectedToolCalls fallback, opencode_usage.go's finish) silently reported
// success for a stage a permission-map "deny" actually stopped.
const openCodeRuleDeniedToolErrorPrefix = "The user has specified a rule which prevents you from using this specific tool call."

// openCodeHeadlessRejectedToolErrorPrefix is the error OpenCode 2.x gives a
// tool call whose permission resolved to "ask" in a headless run (#3305,
// captured on 2.2.7: adapters/testdata/opencode-cli/stream-tool-state.jsonl).
// It replaces 1.18.30's openCodeRejectedToolError. A 2.x "deny" removes the
// tool from the model's list instead (spike #3197 § 3), so no tool_use event
// carries a "deny" rejection on 2.x.
const openCodeHeadlessRejectedToolErrorPrefix = "This non-interactive run cannot ask the user for permission"

// openCodeSubagentFailedPrefix starts the error 1.18.30 gives the parent's
// `task` tool call when the subagent it started ended in error (#1744). The
// subagent's own failure follows the task id; the parent session receives
// all of it as an ordinary tool result and may carry on.
const openCodeSubagentFailedPrefix = "Subagent failed"

// openCodeSubagentTools are the tool names that start a subagent: 1.18.30's
// `task` and 2.x's `subagent` (spike #3197 § 3).
var openCodeSubagentTools = map[string]bool{"task": true, "subagent": true}

// SubagentOnlyRejection reports whether every error the run's own session
// saw was a failed subagent (#1744): no tool call of its own was rejected or
// otherwise failed, at least one `task` or `subagent` call failed with
// "Subagent failed", and the stream did not end on an error event. An auto-reject notice on
// stderr in such a run is the subagent's, not the session's.
func (s *OpenCodeStream) SubagentOnlyRejection() bool {
	return s.RejectedToolCalls == 0 && s.OtherToolErrors == 0 && s.SubagentFailedTasks > 0 && !s.LastEventError
}

// openCodeIsRejectedToolError reports whether errText is a tool_use event's
// error for a call OpenCode's own permission config refused — either
// rejection text above, "ask" auto-rejected or "deny" matched directly. Both
// are matched as prefixes, never exact equality: the ruleset text trails the
// "deny" text dynamically per call, and the interactive-feedback text trails
// the "ask" text the same way.
func openCodeIsRejectedToolError(errText string) bool {
	return strings.HasPrefix(errText, openCodeRejectedToolError) || strings.HasPrefix(errText, openCodeRuleDeniedToolErrorPrefix) ||
		strings.HasPrefix(errText, openCodeHeadlessRejectedToolErrorPrefix)
}

// openCodeKnownEvents are the event types opencode 1.18.30 and 2.x write.
var openCodeKnownEvents = map[string]bool{
	"step_start": true, "step_finish": true, "tool_use": true,
	"text": true, "reasoning": true, "error": true, "retry": true,
}

// OpenCodeDriftMarker prefixes every drift marker: evidence that OpenCode's
// output did not have the shape this parser was written against. A marker is
// logged and kept on the RunResult. It is never success evidence, and a run
// with one is not a clean run (#1639 asserts there are none).
const OpenCodeDriftMarker = "[opencode-drift]"

// OpenCodeStream is what ParseOpenCodeStreamLine learns from one run's stream
// besides the token pools it adds to the accumulator. Get it with
// TokenAccumulator.OpenCode.
type OpenCodeStream struct {
	// SessionID is the run's own session, from the first event naming one.
	SessionID string
	// StepFinishes counts step_finish events: one per model step.
	StepFinishes int
	// ReportedCostUSD sums step_finish part.cost. It is OpenCode's figure
	// from its bundled catalog, not a bill (ADR-022 § 3).
	ReportedCostUSD float64
	// RejectedToolCalls counts tool_use events OpenCode failed with its
	// permission-rejection error. Stderr, not this count, names the
	// permission: this is only the cross-check that stderr said so.
	RejectedToolCalls int
	// RejectedTool is the FIRST rejected tool_use event's own part.tool
	// (opencode's own lowercase name: "bash", "edit", "apply_patch", ...),
	// empty when the event named none. It is opencode_usage.go's own
	// fallback source for the classification marker (AC3, #1638 fix round)
	// when stderr carried no auto-reject notice at all — a "deny" match
	// never prints one (ADR-022 § 9's "The permission map's pattern
	// matching" amendment), so this is the only source for every dispatch
	// under a generated permission map.
	RejectedTool string
	// RecoveredRejections counts rejected tool calls the session recovered
	// from (#2168): a later tool call completed and its step finished, so the
	// rejection did not end the run. Only a rejection that is still open when
	// the stream ends is terminal (TerminalRejection).
	RecoveredRejections int
	// LastEventError is true when the stream's last event was an "error"
	// event: the session ended on an error, not a finished step.
	LastEventError bool
	// SubagentFailedTasks counts the run's own `task` (1.x) or `subagent`
	// (2.x) tool calls that failed
	// with OpenCode's "Subagent failed" error (#1744): a subagent the parent
	// delegated to ended in error — on 1.18.30, when its own tool call was
	// auto-rejected — and the parent session received that as a tool result
	// it can continue past.
	SubagentFailedTasks int
	// OtherToolErrors counts the run's own tool calls that failed with any
	// error other than a permission rejection or a subagent failure.
	OtherToolErrors int
	// ProviderExecutedToolCalls counts the run's own 2.x tool calls whose
	// part.state.metadata says the provider executed them (#3305).
	ProviderExecutedToolCalls int
	// ToolEvidence is one redacted record per tool_use event (#3305), at
	// most adapters.OpenCodeToolEvidenceMaxCalls; ToolEvidenceDropped counts
	// the calls past it. The manager writes them into the run root.
	ToolEvidence        []adapters.OpenCodeToolEvidence
	ToolEvidenceDropped int

	// RetryEvents counts every 2.x `retry` event (#3305), and
	// RetriesSinceProgress those since the last finished step or tool call:
	// a provider that recovers resets it. MaxRetryAttempt is the highest
	// `attempt` any of them carried.
	RetryEvents          int
	RetriesSinceProgress int
	MaxRetryAttempt      int
	// ProviderErrorType is the error.type of the last `error` event, or of
	// the last `retry` event that carried one when no error event followed,
	// such as provider.transport or provider.no-route. It is OpenCode's classification of the provider
	// failure; the message beside it is never read.
	ProviderErrorType string

	// openRejections counts rejections not yet followed by recovery;
	// completedSinceRejection is set by a completed tool call after one and
	// turns into recovery at the next step_finish.
	openRejections          int
	completedSinceRejection bool

	drift driftLog
}

// TerminalRejection reports whether a rejected tool call ended the session
// (#2168): it was the last tool activity, or no later step finished after a
// tool call that completed. Only this classifies adapter_permission_rejected;
// a recovered rejection is a warning.
func (s *OpenCodeStream) TerminalRejection() bool {
	return s.openRejections > 0
}

// RecoverableExit reports whether a non-zero exit carried only errors the
// session recovered from (#2168): at least one step finished, no rejection
// is still open, and the stream did not end on an error event. Such an exit
// is handed to the stage's post-condition gate, which decides.
func (s *OpenCodeStream) RecoverableExit() bool {
	return s.StepFinishes > 0 && !s.TerminalRejection() && !s.LastEventError
}

// OpenCode returns the accumulator's opencode stream state.
func (acc *TokenAccumulator) OpenCode() *OpenCodeStream {
	if acc.openCode == nil {
		acc.openCode = &OpenCodeStream{}
	}
	return acc.openCode
}

// Drift records a drift marker from outside the stream, such as a line the
// reader had to drop or a usage fold that failed. Safe for concurrent use.
func (s *OpenCodeStream) Drift(format string, args ...any) {
	s.drift.add(format, args...)
}

// Finish closes the stream once the process has exited. A run that exits 0
// without a single step_finish recorded no usage at all, which on 1.18.30
// only a format change explains.
func (s *OpenCodeStream) Finish(exitCode int) {
	if exitCode == 0 && s.StepFinishes == 0 {
		s.Drift("the run exited 0 without a step_finish event, so it recorded no token usage")
	}
}

// DriftMarkers returns the run's drift markers, each once, in the order first
// seen. A marker seen more than once says how often.
func (s *OpenCodeStream) DriftMarkers() []string {
	return s.drift.list()
}

// ParseOpenCodeStreamLine parses one line of `opencode run --format json`.
//
// Every step_finish adds its part.tokens to the pools: input, output with
// reasoning folded in (as the grok parser does), cache read and cache write.
// The stream has no final usage event, so the sum over steps is the run's
// usage, and PeakStepInputTokens keeps the largest single step's prompt.
// Anything this version did not emit is a drift marker: a line that is not a
// JSON event, an unknown event type, and a step_finish without part.tokens or
// part.reason. Text and tool output are never inspected.
func (acc *TokenAccumulator) ParseOpenCodeStreamLine(line string) (*StreamEvent, bool) {
	s := acc.OpenCode()
	line = strings.TrimSpace(line)
	if line == "" {
		return nil, false
	}
	var ev openCodeEvent
	if line[0] != '{' || json.Unmarshal([]byte(line), &ev) != nil {
		s.Drift("a stdout line is not a JSON event")
		return nil, false
	}
	if s.SessionID == "" {
		s.SessionID = ev.SessionID
	}
	event := &StreamEvent{Type: ev.Type, SessionID: ev.SessionID}
	if ev.Type == "tool_use" && ev.Part != nil && ev.Part.State != nil && ev.Part.State.Time != nil {
		event.OpenCodeToolStartedAt = ev.Part.State.Time.Start
	}
	if !openCodeKnownEvents[ev.Type] {
		s.Drift("unknown event type %s", quotedEventType(ev.Type))
		return event, false
	}
	s.LastEventError = ev.Type == "error"
	switch ev.Type {
	case "error":
		// An error event's own type replaces any earlier retry's, even when
		// it has none: the session ended on this error, not on those retries.
		s.ProviderErrorType = openCodeErrorType(ev.Error)
	case "retry":
		s.RetryEvents++
		s.RetriesSinceProgress++
		if ev.Attempt == nil {
			s.Drift("a retry event has no attempt")
		} else if *ev.Attempt > s.MaxRetryAttempt {
			s.MaxRetryAttempt = *ev.Attempt
		}
		if t := openCodeErrorType(ev.Error); t == "" {
			s.Drift("a retry event has no error.type")
		} else {
			s.ProviderErrorType = t
		}
	case "tool_use":
		s.RetriesSinceProgress = 0
		if len(s.ToolEvidence) >= adapters.OpenCodeToolEvidenceMaxCalls {
			s.ToolEvidenceDropped++
		} else if rec, ok := adapters.ReadOpenCodeToolEvidence([]byte(line)); ok {
			s.ToolEvidence = append(s.ToolEvidence, rec)
		}
		if ev.Part != nil && ev.Part.State != nil && ev.Part.State.Metadata.providerExecuted() {
			s.ProviderExecutedToolCalls++
		}
		if ev.Part != nil && ev.Part.State != nil && ev.Part.State.Status == "error" &&
			openCodeIsRejectedToolError(ev.Part.State.Error) {
			s.RejectedToolCalls++
			// RejectedTool names the first rejection of the currently open
			// run of rejections: after a recovery it is the next one's tool.
			if s.openRejections == 0 {
				s.RejectedTool = ev.Part.Tool
			}
			s.openRejections++
			s.completedSinceRejection = false
		} else if ev.Part != nil && ev.Part.State != nil && ev.Part.State.Status == "error" {
			if openCodeSubagentTools[ev.Part.Tool] && strings.HasPrefix(ev.Part.State.Error, openCodeSubagentFailedPrefix) {
				s.SubagentFailedTasks++
			} else {
				s.OtherToolErrors++
			}
		} else if s.openRejections > 0 && ev.Part != nil && ev.Part.State != nil && ev.Part.State.Status == "completed" {
			s.completedSinceRejection = true
		}
	case "step_finish":
		s.StepFinishes++
		s.RetriesSinceProgress = 0
		if s.completedSinceRejection {
			s.RecoveredRejections += s.openRejections
			s.openRejections = 0
			s.completedSinceRejection = false
		}
		if ev.Part == nil || ev.Part.Reason == nil {
			s.Drift("a step_finish event has no part.reason")
		} else {
			event.OpenCodeStepReason = *ev.Part.Reason
		}
		if ev.Part == nil || ev.Part.Tokens == nil {
			s.Drift("a step_finish event has no part.tokens")
			return event, false
		}
		if ev.Part.Cost != nil && *ev.Part.Cost > 0 {
			s.ReportedCostUSD += *ev.Part.Cost
		}
		acc.addOpenCodeTokens(*ev.Part.Tokens)
		if prompt := nonNegative(ev.Part.Tokens.Input) + nonNegative(ev.Part.Tokens.Cache.Read) +
			nonNegative(ev.Part.Tokens.Cache.Write); prompt > acc.PeakStepInputTokens {
			acc.PeakStepInputTokens = prompt
		}
		return event, true
	}
	return event, false
}

// addOpenCodeTokens adds one step's or one session's usage to the pools.
// OpenCode reports the five fields disjoint, so each adds to its own pool.
func (acc *TokenAccumulator) addOpenCodeTokens(t OpenCodeTokens) {
	acc.InputTokens += nonNegative(t.Input)
	acc.OutputTokens += nonNegative(t.Output) + nonNegative(t.Reasoning)
	acc.CacheRead += nonNegative(t.Cache.Read)
	acc.CacheCreated += nonNegative(t.Cache.Write)
}

func nonNegative(n int) int {
	if n < 0 {
		return 0
	}
	return n
}

// quotedEventType renders an unknown event type for a marker: quoted, and
// cut short, so a marker line stays one bounded line whatever the stream held.
func quotedEventType(t string) string {
	const max = 40
	if len(t) > max {
		t = t[:max] + "..."
	}
	return strconv.Quote(t)
}

// driftLog collects drift markers: each distinct one once, with a count.
type driftLog struct {
	mu     sync.Mutex
	order  []string
	counts map[string]int
}

func (d *driftLog) add(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.counts == nil {
		d.counts = map[string]int{}
	}
	if d.counts[msg] == 0 {
		d.order = append(d.order, msg)
	}
	d.counts[msg]++
}

func (d *driftLog) list() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, 0, len(d.order))
	for _, msg := range d.order {
		marker := OpenCodeDriftMarker + " " + msg
		if n := d.counts[msg]; n > 1 {
			marker += fmt.Sprintf(" (%d times)", n)
		}
		out = append(out, marker)
	}
	return out
}

// AdapterStreamFormat identifies which stream parser to use.
type AdapterStreamFormat string

const (
	StreamFormatClaude   AdapterStreamFormat = "claude"
	StreamFormatCodex    AdapterStreamFormat = "codex"
	StreamFormatGemini   AdapterStreamFormat = "gemini"
	StreamFormatCopilot  AdapterStreamFormat = "copilot"
	StreamFormatGrok     AdapterStreamFormat = "grok"
	StreamFormatOpenCode AdapterStreamFormat = "opencode"
)

// ParseLine dispatches to the correct stream parser based on adapter format.
func (acc *TokenAccumulator) ParseLine(format AdapterStreamFormat, line string) (*StreamEvent, bool) {
	switch format {
	case StreamFormatCodex:
		return acc.ParseCodexStreamLine(line)
	case StreamFormatGemini:
		return acc.ParseGeminiStreamLine(line)
	case StreamFormatCopilot:
		return acc.ParseCopilotStreamLine(line)
	case StreamFormatGrok:
		return acc.ParseGrokStreamLine(line)
	case StreamFormatOpenCode:
		return acc.ParseOpenCodeStreamLine(line)
	default:
		return acc.ParseStreamLine(line)
	}
}

// StreamFormatForAdapter returns the stream format for a given adapter name.
func StreamFormatForAdapter(adapterName string) AdapterStreamFormat {
	switch {
	case strings.HasPrefix(adapterName, "codex"):
		return StreamFormatCodex
	case strings.HasPrefix(adapterName, "gemini"):
		return StreamFormatGemini
	case strings.HasPrefix(adapterName, "copilot"):
		return StreamFormatCopilot
	case adapterName == "grok" || strings.HasPrefix(adapterName, "grok-"):
		return StreamFormatGrok
	case adapterName == "opencode":
		return StreamFormatOpenCode
	default:
		return StreamFormatClaude
	}
}
