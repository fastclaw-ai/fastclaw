package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
)

// OpenAIProvider implements the Provider interface for OpenAI-compatible APIs.
type OpenAIProvider struct {
	apiType      string
	apiKeyHeader bool
	apiKey       string
	apiBase      string
	client       *http.Client
	// thinkingModels remembers models whose upstream rejected a request
	// for lacking reasoning_content (see shouldRetryWithReasoningEcho), so
	// later calls send it from the start.
	thinkingModels sync.Map
}

// NewOpenAI creates a new OpenAI-compatible provider. apiBase is taken
// verbatim — the operator's configured URL is the only source of truth.
// We intentionally do NOT default to "https://api.openai.com/v1" when
// apiBase is empty: that silent default produced "why is it calling
// OpenAI" mysteries when users had only a deepseek provider configured
// but the resolution path picked up an empty cfg. An empty apiBase now
// causes calls to fail loudly, which is what we want.
func NewOpenAI(apiKey, apiBase string) *OpenAIProvider {
	return &OpenAIProvider{
		apiKey:  apiKey,
		apiBase: NormalizeAPIBase(apiBase, "openai-chat"),
		client:  newLLMHTTPClient(),
	}
}

// apiMessage is the wire format for a message sent to the OpenAI API.
// It uses json.RawMessage for Content to support both string and array formats.
//
// ReasoningContent is DeepSeek's thinking-mode field. DeepSeek requires
// it to be echoed back on subsequent turns or it returns
// `invalid_request_error: The reasoning_content in the thinking mode
// must be passed back to the API.` Pure OpenAI ignores unknown fields,
// so omitempty keeps non-DeepSeek providers unaffected.
type apiMessage struct {
	Role             string          `json:"role"`
	Content          json.RawMessage `json:"content,omitempty"`
	ReasoningContent string          `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall      `json:"tool_calls,omitempty"`
	ToolCallID       string          `json:"tool_call_id,omitempty"`
	Name             string          `json:"name,omitempty"`
}

type chatRequest struct {
	Model               string            `json:"model"`
	Messages            []json.RawMessage `json:"messages"`
	Tools               []Tool            `json:"tools,omitempty"`
	MaxTokens           int               `json:"max_tokens,omitempty"`
	MaxCompletionTokens int               `json:"max_completion_tokens,omitempty"`
	Temperature         *float64          `json:"temperature,omitempty"`
	Stream              bool              `json:"stream"`
	StreamOptions       *streamOptions    `json:"stream_options,omitempty"`
}

// streamOptions.include_usage tells OpenAI-compat APIs to emit one final
// chunk carrying total token counts before [DONE]. Without this flag the
// streaming path returns no usage at all, which breaks per-turn goal
// token accounting and admin metering.
type streamOptions struct {
	IncludeUsage bool `json:"include_usage,omitempty"`
}

// sseUsage mirrors the `usage` block returned on the final SSE chunk
// when stream_options.include_usage is set. Some OpenAI-compat APIs
// (e.g. DeepSeek) expose prompt-cache hit/miss tokens via
// prompt_tokens_details — we capture them so admin metering can split
// cache reads out of input_tokens later if needed.
type sseUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details,omitempty"`
}

// toAPIMessages converts provider Messages to wire-format apiMessages,
// handling ContentParts for multimodal messages.
//
// Defensive sanitization: OpenAI/DeepSeek reject any request where an
// assistant message with `tool_calls` is not immediately followed by a
// `tool` message answering each tool_call_id. Dirty sessions can land
// us in that state — e.g. the agent's tool-loop detector at
// loop.go:1218 appends the assistant's tool_calls then breaks out
// without executing the tools, leaving orphans behind. Old sessions
// from before the streamed-RawAssistant fix can also carry orphan
// tool_calls inside the persisted RawAssistant. Either case used to
// surface as `An assistant message with 'tool_calls' must be followed
// by tool messages`. We strip the offending tool_calls (and any
// orphan tool replies) at wire-build time so the request goes through
// — the session keeps its historical record untouched.
func toAPIMessages(msgs []Message, model string) []json.RawMessage {
	return toAPIMessagesEcho(msgs, needsReasoningEcho(msgs, model))
}

// toAPIMessagesEcho is toAPIMessages with the reasoning_content echo
// decided by the caller.
func toAPIMessagesEcho(msgs []Message, echoReasoning bool) []json.RawMessage {
	msgs = TransformMessages(msgs)
	orphanAssistant, orphanTool := findOrphanToolCalls(msgs)
	out := make([]json.RawMessage, 0, len(msgs))
	for i, m := range msgs {
		if orphanTool[i] {
			continue
		}

		// For assistant messages with cached raw JSON, use it directly
		// to guarantee prompt cache hits (byte-identical prefix) —
		// unless the cached message has orphan tool_calls, is not an
		// OpenAI message (e.g. an Anthropic thinking block stored in
		// RawAssistant), or omits any tool_calls present on m.
		if m.Role == "assistant" && len(m.RawAssistant) > 0 && !orphanAssistant[i] {
			if raw := replayAssistant(m); raw != nil {
				if echoReasoning {
					raw = withReasoningContent(raw)
				}
				out = append(out, raw)
				continue
			}
		}

		am := apiMessage{
			Role:       m.Role,
			ToolCallID: m.ToolCallID,
			Name:       m.Name,
		}
		if m.Role == "assistant" && m.Thinking != "" {
			am.ReasoningContent = m.Thinking
		}
		if m.Role == "assistant" && !orphanAssistant[i] {
			am.ToolCalls = normalizeOpenAIToolCalls(assistantToolCalls(m))
		}
		if len(m.ContentParts) > 0 {
			am.Content, _ = json.Marshal(m.ContentParts)
		} else {
			am.Content, _ = json.Marshal(m.Content)
		}
		raw, _ := json.Marshal(am)
		if echoReasoning && m.Role == "assistant" {
			raw = withReasoningContent(raw)
		}
		out = append(out, raw)
	}
	return out
}

// Drop roleless history entries before checking adjacent tool calls and results.
func withoutRolelessMessages(msgs []Message) []Message {
	for i, m := range msgs {
		if strings.TrimSpace(m.Role) != "" {
			continue
		}
		out := make([]Message, 0, len(msgs)-1)
		out = append(out, msgs[:i]...)
		for _, remaining := range msgs[i+1:] {
			if strings.TrimSpace(remaining.Role) != "" {
				out = append(out, remaining)
			}
		}
		return out
	}
	return msgs
}

// replayAssistant returns a wire-safe OpenAI assistant message built from
// m.RawAssistant, or nil if the caller should rebuild from m's structured
// fields instead.
//
// Two cases must fall back to rebuilding from m:
//  1. Non-OpenAI payloads stored in RawAssistant — notably Anthropic's
//     thinking block `{"type":"thinking","thinking":...,"signature":...}`
//     persisted by AnthropicProvider / streamChatToResponse. Stamping
//     `"role":"assistant"` onto it drops m.Content and m.ToolCalls, which
//     leaves the following role:"tool" messages without matching tool_use
//     blocks when the session runs on an OpenAI-compatible relay in front
//     of Claude.
//  2. Cached payloads whose tool_calls omit any ID in m.ToolCalls or have
//     empty type/arguments that relays reject or skip when translating to
//     Anthropic tool_use blocks.
func replayAssistant(m Message) json.RawMessage {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(m.RawAssistant, &obj); err != nil || obj == nil {
		return nil
	}
	if _, hasType := obj["type"]; hasType {
		return nil
	}
	var rawCalls []ToolCall
	if rawTC, ok := obj["tool_calls"]; ok && len(rawTC) > 0 && string(rawTC) != "null" {
		if err := json.Unmarshal(rawTC, &rawCalls); err != nil {
			return nil
		}
		for _, tc := range rawCalls {
			if tc.Type == "" || strings.TrimSpace(tc.Function.Arguments) == "" {
				return nil
			}
		}
	}
	if len(m.ToolCalls) > 0 {
		if len(rawCalls) != len(m.ToolCalls) {
			return nil
		}
		have := make(map[string]bool, len(rawCalls))
		for _, tc := range rawCalls {
			if tc.ID != "" {
				have[tc.ID] = true
			}
		}
		for _, want := range m.ToolCalls {
			if want.ID != "" && !have[want.ID] {
				return nil
			}
		}
	}
	if string(obj["role"]) == `"assistant"` {
		return m.RawAssistant
	}
	obj["role"] = json.RawMessage(`"assistant"`)
	repaired, _ := json.Marshal(obj)
	return repaired
}

// normalizeOpenAIToolCalls ensures replayed tool calls always carry a valid
// type ("function") and JSON object arguments ("{}") so OpenAI-to-Anthropic
// relays never skip or reject a tool_use block while keeping its tool_result.
func normalizeOpenAIToolCalls(tcs []ToolCall) []ToolCall {
	if len(tcs) == 0 {
		return nil
	}
	out := make([]ToolCall, len(tcs))
	for i, tc := range tcs {
		if tc.Type == "" {
			tc.Type = "function"
		}
		if strings.TrimSpace(tc.Function.Arguments) == "" {
			tc.Function.Arguments = "{}"
		}
		out[i] = tc
	}
	return out
}

// needsReasoningEcho reports whether the upstream is (likely) a thinking-
// mode model that rejects any assistant message without
// `reasoning_content` — DeepSeek answers 400 "The reasoning_content in the
// thinking mode must be passed back to the API". That happens when an
// assistant turn has no reasoning to echo: the model skipped thinking for
// that step, or a routing model (e.g. "autojev/fast") served it from a
// non-thinking backend. Sending an empty reasoning_content satisfies the
// check. We only add it when the model name or the history says thinking
// mode is in play, because strict OpenAI-compatible APIs reject unknown
// message fields; a routing model that only sometimes lands on a thinking
// backend is caught by the 400 instead (shouldRetryWithReasoningEcho).
func needsReasoningEcho(msgs []Message, model string) bool {
	if strings.Contains(strings.ToLower(model), "deepseek") {
		return true
	}
	for _, m := range msgs {
		if m.Role != "assistant" {
			continue
		}
		if m.Thinking != "" || bytes.Contains(m.RawAssistant, []byte(`"reasoning_content"`)) {
			return true
		}
	}
	return false
}

// withReasoningContent adds `"reasoning_content":""` to a wire-format
// assistant message that lacks the field. Anything that isn't an
// OpenAI-shaped assistant object is returned unchanged.
func withReasoningContent(raw json.RawMessage) json.RawMessage {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return raw
	}
	if _, ok := obj["reasoning_content"]; ok || string(obj["role"]) != `"assistant"` {
		return raw
	}
	obj["reasoning_content"] = json.RawMessage(`""`)
	out, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return out
}

// findOrphanToolCalls walks msgs and flags assistant messages whose
// declared tool_calls are not fully answered by immediately-following
// tool messages, plus the tool messages that would dangle after the
// strip. Both `m.ToolCalls` and tool_calls embedded in
// `m.RawAssistant` are considered, since old sessions only stored
// them in the raw JSON.
//
// It also flags tool messages the API rejects even when every tool_call
// is answered: a second result for the same tool_call_id ("each
// tool_use must have a single result"), a result for an id the
// assistant didn't call, and a result with no assistant tool_calls
// right before it. Overlapping turns on one session leave these behind
// (one turn pads a "(stopped …)" result, another appends the real one),
// and without this every later turn of that chat failed with a 400.
// Of two results for one id, a real one wins over a stopped pad.
func findOrphanToolCalls(msgs []Message) (orphanAssistant, orphanTool map[int]bool) {
	orphanAssistant = map[int]bool{}
	orphanTool = map[int]bool{}
	answered := map[int]bool{} // tool messages in a run after tool_calls
	for i, m := range msgs {
		if m.Role != "assistant" {
			continue
		}
		want := assistantToolCallIDs(m)
		if len(want) == 0 {
			continue
		}
		wantSet := map[string]bool{}
		for _, id := range want {
			wantSet[id] = true
		}
		// The run of tool messages immediately following: keep one
		// result per called id, the first real one if there is one.
		keep := map[string]int{}
		j := i + 1
		for ; j < len(msgs) && msgs[j].Role == "tool"; j++ {
			answered[j] = true
			id := msgs[j].ToolCallID
			if !wantSet[id] {
				orphanTool[j] = true
				continue
			}
			k, seen := keep[id]
			switch {
			case !seen:
				keep[id] = j
			case isStoppedPad(msgs[k]) && !isStoppedPad(msgs[j]):
				orphanTool[k] = true
				keep[id] = j
			default:
				orphanTool[j] = true
			}
		}
		missing := false
		for _, id := range want {
			if _, ok := keep[id]; !ok {
				missing = true
				break
			}
		}
		if !missing {
			continue
		}
		orphanAssistant[i] = true
		// Drop any tool messages that referenced this assistant's
		// (now-removed) tool_calls so the API doesn't reject them as
		// dangling tool replies.
		for k := i + 1; k < j; k++ {
			orphanTool[k] = true
		}
	}
	for i, m := range msgs {
		if m.Role == "tool" && !answered[i] {
			orphanTool[i] = true
		}
	}
	return
}

// isStoppedPad reports whether a tool message is the placeholder the
// agent loop appends for a tool that never returned.
func isStoppedPad(m Message) bool {
	return strings.HasPrefix(m.Content, "(stopped — ")
}

// assistantToolCalls extracts tool calls from a stored assistant Message,
// checking both the parsed ToolCalls field and tool_calls embedded in the
// raw JSON (older sessions that streamed the message only carry them inside
// RawAssistant). Shared by findOrphanToolCalls, toAPIMessagesEcho, and
// toAnthropicMessages so orphan detection and wire emission always agree.
func assistantToolCalls(m Message) []ToolCall {
	if len(m.ToolCalls) > 0 {
		return m.ToolCalls
	}
	if len(m.RawAssistant) == 0 {
		return nil
	}
	var raw struct {
		ToolCalls []ToolCall `json:"tool_calls"`
	}
	if err := json.Unmarshal(m.RawAssistant, &raw); err != nil || len(raw.ToolCalls) == 0 {
		return nil
	}
	return raw.ToolCalls
}

// assistantToolCallIDs extracts tool_call IDs from a stored assistant
// Message, checking both the parsed ToolCalls field and tool_calls
// embedded in the raw JSON.
func assistantToolCallIDs(m Message) []string {
	tcs := assistantToolCalls(m)
	if len(tcs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(tcs))
	for _, tc := range tcs {
		ids = append(ids, tc.ID)
	}
	return ids
}

// sseDelta mirrors the OpenAI streaming delta structure including tool call index.
type sseToolCallDelta struct {
	Index    int          `json:"index"`
	ID       string       `json:"id,omitempty"`
	Type     string       `json:"type,omitempty"`
	Function FunctionCall `json:"function"`
}

type sseDelta struct {
	Role             string             `json:"role,omitempty"`
	Content          string             `json:"content,omitempty"`
	ReasoningContent string             `json:"reasoning_content,omitempty"`
	ToolCalls        []sseToolCallDelta `json:"tool_calls,omitempty"`
}

type sseChoice struct {
	Delta        sseDelta `json:"delta"`
	FinishReason string   `json:"finish_reason"`
}

type sseResponse struct {
	Choices []sseChoice `json:"choices"`
	Usage   *sseUsage   `json:"usage,omitempty"` // present only on the final chunk when include_usage=true
}

type openAIRequestMode struct {
	maxCompletionTokens bool
	omitTemperature     bool
	echoReasoning       bool
}

func initialOpenAIRequestMode(model string) openAIRequestMode {
	model = strings.ToLower(StripProviderPrefix(model))
	switch {
	case strings.HasPrefix(model, "gpt-5"):
		return openAIRequestMode{maxCompletionTokens: true, omitTemperature: true}
	case strings.HasPrefix(model, "o1"), strings.HasPrefix(model, "o3"), strings.HasPrefix(model, "o4"):
		return openAIRequestMode{maxCompletionTokens: true, omitTemperature: true}
	default:
		return openAIRequestMode{}
	}
}

func (p *OpenAIProvider) buildRequest(ctx context.Context, messages []Message, tools []Tool, model string, maxTokens int, temperature float64, stream bool, mode openAIRequestMode) (*http.Request, error) {
	req := chatRequest{
		Model:    StripProviderPrefix(model),
		Messages: toAPIMessagesEcho(messages, mode.echoReasoning || needsReasoningEcho(messages, model)),
		Stream:   stream,
	}
	if !mode.omitTemperature {
		req.Temperature = &temperature
	}
	if mode.maxCompletionTokens {
		req.MaxCompletionTokens = maxTokens
	} else {
		req.MaxTokens = maxTokens
	}
	if stream {
		// include_usage adds a terminal chunk carrying the call's token
		// counts. Required for both admin metering and goal token-
		// budget accounting on every streaming turn. Providers that
		// don't honor the flag silently drop it.
		req.StreamOptions = &streamOptions{IncludeUsage: true}
	}
	if len(tools) > 0 {
		req.Tools = tools
	}

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	url := p.apiBase + "/chat/completions"
	slog.Info("openai request", "url", url, "model", req.Model, "request_bytes", len(body))
	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	SetAppIdentityHeaders(httpReq.Header)
	return httpReq, nil
}

func (p *OpenAIProvider) Chat(ctx context.Context, messages []Message, tools []Tool, model string, maxTokens int, temperature float64) (*Response, error) {
	if UsesResponses(p.apiType, StripProviderPrefix(model)) {
		return collectResponses(p.responsesStream(ctx, messages, tools, model, maxTokens))
	}
	resp, err := p.doChatRequest(ctx, messages, tools, model, maxTokens, temperature, true)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	return p.parseSSE(resp.Body)
}

// ChatStream returns a StreamReader that yields chunks as they arrive from the LLM.
func (p *OpenAIProvider) ChatStream(ctx context.Context, messages []Message, tools []Tool, model string, maxTokens int, temperature float64) (*StreamReader, error) {
	if UsesResponses(p.apiType, StripProviderPrefix(model)) {
		return p.responsesStream(ctx, messages, tools, model, maxTokens)
	}
	resp, err := p.doChatRequest(ctx, messages, tools, model, maxTokens, temperature, true)
	if err != nil {
		return nil, err
	}

	ch := make(chan StreamChunk, 64)
	reader := NewStreamReader(ch)

	go func() {
		body := wrapStreamIdleTimeout(resp.Body)
		defer body.Close()
		defer close(ch)

		scanner := bufio.NewScanner(body)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

		toolCalls := make(map[int]*ToolCall)
		var contentBuilder, reasoningBuilder strings.Builder
		var usage Usage
		truncated := false
		sawFinishReason := false

		emitDone := func() {
			tcs := orderedToolCalls(toolCalls)
			reasoning := reasoningBuilder.String()
			rawMsg := apiMessage{
				Role:             "assistant",
				ToolCalls:        tcs,
				ReasoningContent: reasoning,
			}
			rawMsg.Content, _ = json.Marshal(contentBuilder.String())
			raw, _ := json.Marshal(rawMsg)
			select {
			case ch <- StreamChunk{
				ToolCalls:    tcs,
				Done:         true,
				Thinking:     reasoning,
				Usage:        usage,
				RawAssistant: raw,
				Truncated:    truncated,
			}:
			case <-ctx.Done():
			}
		}

		for scanner.Scan() {
			line := scanner.Text()
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if data == "" {
				continue
			}
			if data == "[DONE]" {
				// Send final chunk with accumulated tool calls and a
				// fully-formed RawAssistant. DeepSeek thinking mode
				// requires reasoning_content to round-trip on the next
				// turn (or the API rejects with 400), so we serialize
				// the assistant message in the OpenAI wire format here
				// and let callers persist it verbatim.
				//
				// tool_calls MUST be included. streamChatToResponse
				// uses ChatStream for every model call (tool iterations
				// included) so the live web UI can render text deltas
				// — when the model emits tool_calls, the wire-format
				// RawAssistant must carry them too, or the next turn's
				// API call ships `assistant.RawAssistant` (no
				// tool_calls) followed by tool replies, and OpenAI
				// 400s with "Messages with role 'tool' must be a
				// response to a preceding message with 'tool_calls'".
				emitDone()
				return
			}

			var chunk sseResponse
			if err := json.Unmarshal([]byte(data), &chunk); err != nil {
				slog.Warn("parse SSE chunk", "error", err, "data", data)
				continue
			}

			// Usage rides on a terminal chunk with empty choices when
			// stream_options.include_usage=true. Capture so the [DONE]
			// chunk emits it exactly once on the StreamChunk.Usage.
			if chunk.Usage != nil {
				usage = openaiUsageToProvider(chunk.Usage)
			}

			if len(chunk.Choices) == 0 {
				continue
			}

			if chunk.Choices[0].FinishReason != "" {
				sawFinishReason = true
				if chunk.Choices[0].FinishReason == "length" {
					truncated = true
				}
			}
			delta := chunk.Choices[0].Delta

			// Accumulate tool calls
			for _, tc := range delta.ToolCalls {
				existing, ok := toolCalls[tc.Index]
				if !ok {
					toolCalls[tc.Index] = &ToolCall{
						ID:   tc.ID,
						Type: tc.Type,
						Function: FunctionCall{
							Name:      tc.Function.Name,
							Arguments: tc.Function.Arguments,
						},
					}
				} else {
					if tc.ID != "" {
						existing.ID = tc.ID
					}
					if tc.Type != "" {
						existing.Type = tc.Type
					}
					if tc.Function.Name != "" {
						existing.Function.Name += tc.Function.Name
					}
					existing.Function.Arguments += tc.Function.Arguments
				}
			}

			if delta.ReasoningContent != "" {
				reasoningBuilder.WriteString(delta.ReasoningContent)
			}

			// Yield content chunks
			if delta.Content != "" {
				contentBuilder.WriteString(delta.Content)
				select {
				case ch <- StreamChunk{Content: delta.Content}:
				case <-ctx.Done():
					return
				}
			}
		}

		if err := scanner.Err(); err != nil {
			reader.SetErr(fmt.Errorf("read stream: %w", err))
		} else if sawFinishReason {
			// Some OpenAI-compatible gateways close cleanly after sending
			// finish_reason without emitting a trailing `data: [DONE]`.
			// Flush the accumulated Done chunk so tool_calls aren't dropped.
			emitDone()
		} else if ctx.Err() == nil {
			reader.SetErr(fmt.Errorf("read stream: ended before completion: %w", io.ErrUnexpectedEOF))
		}
	}()

	return reader, nil
}

func (p *OpenAIProvider) doChatRequest(ctx context.Context, messages []Message, tools []Tool, model string, maxTokens int, temperature float64, stream bool) (*http.Response, error) {
	mode := initialOpenAIRequestMode(model)
	_, mode.echoReasoning = p.thinkingModels.Load(model)
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		httpReq, err := p.buildRequest(ctx, messages, tools, model, maxTokens, temperature, stream, mode)
		if err != nil {
			return nil, err
		}

		resp, err := p.client.Do(httpReq)
		if err != nil {
			return nil, fmt.Errorf("send request: %w", err)
		}
		if resp.StatusCode == http.StatusOK {
			return resp, nil
		}

		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		body := string(respBody)
		lastErr = fmt.Errorf("API error %d: %s", resp.StatusCode, body)

		if !mode.maxCompletionTokens && shouldRetryWithMaxCompletionTokens(resp.StatusCode, body) {
			mode.maxCompletionTokens = true
			continue
		}
		if !mode.omitTemperature && shouldRetryWithoutTemperature(resp.StatusCode, body) {
			mode.omitTemperature = true
			continue
		}
		if !mode.echoReasoning && shouldRetryWithReasoningEcho(resp.StatusCode, body) {
			slog.Warn("upstream wants reasoning_content echoed — retrying with it", "model", model)
			p.thinkingModels.Store(model, true)
			mode.echoReasoning = true
			continue
		}

		return nil, lastErr
	}
	return nil, lastErr
}

func shouldRetryWithMaxCompletionTokens(status int, body string) bool {
	if status < 400 || status >= 500 {
		return false
	}
	lower := strings.ToLower(body)
	return strings.Contains(lower, "max_tokens") && strings.Contains(lower, "max_completion_tokens")
}

// shouldRetryWithReasoningEcho matches DeepSeek's thinking-mode 400 for
// an assistant message without reasoning_content ("The `reasoning_content`
// in the thinking mode must be passed back to the API"). A routing model
// can send one step to a plain backend and the next to DeepSeek thinking
// mode, so the model name alone can't predict it.
func shouldRetryWithReasoningEcho(status int, body string) bool {
	if status < 400 || status >= 500 {
		return false
	}
	lower := strings.ToLower(body)
	return strings.Contains(lower, "reasoning_content") && strings.Contains(lower, "passed back")
}

func shouldRetryWithoutTemperature(status int, body string) bool {
	if status < 400 || status >= 500 {
		return false
	}
	lower := strings.ToLower(body)
	return strings.Contains(lower, "temperature") && strings.Contains(lower, "only the default")
}

func (p *OpenAIProvider) parseSSE(reader io.Reader) (*Response, error) {
	scanner := bufio.NewScanner(reader)
	// Increase buffer size for large SSE chunks
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var contentBuilder strings.Builder
	var reasoningBuilder strings.Builder
	toolCalls := make(map[int]*ToolCall)
	var usage Usage
	truncated := false

	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}

		var chunk sseResponse
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			slog.Warn("parse SSE chunk", "error", err, "data", data)
			continue
		}

		// Stream usage arrives on a terminal chunk with choices=[] when
		// stream_options.include_usage=true. Non-streaming chunks also
		// carry it; either path lands here.
		if chunk.Usage != nil {
			usage = openaiUsageToProvider(chunk.Usage)
		}

		if len(chunk.Choices) == 0 {
			continue
		}

		if chunk.Choices[0].FinishReason == "length" {
			truncated = true
		}
		delta := chunk.Choices[0].Delta

		if delta.Content != "" {
			contentBuilder.WriteString(delta.Content)
		}
		if delta.ReasoningContent != "" {
			reasoningBuilder.WriteString(delta.ReasoningContent)
		}

		for _, tc := range delta.ToolCalls {
			existing, ok := toolCalls[tc.Index]
			if !ok {
				toolCalls[tc.Index] = &ToolCall{
					ID:   tc.ID,
					Type: tc.Type,
					Function: FunctionCall{
						Name:      tc.Function.Name,
						Arguments: tc.Function.Arguments,
					},
				}
			} else {
				if tc.ID != "" {
					existing.ID = tc.ID
				}
				if tc.Type != "" {
					existing.Type = tc.Type
				}
				if tc.Function.Name != "" {
					existing.Function.Name += tc.Function.Name
				}
				existing.Function.Arguments += tc.Function.Arguments
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read stream: %w", err)
	}

	reasoning := reasoningBuilder.String()
	result := &Response{
		Content:   contentBuilder.String(),
		Thinking:  reasoning,
		Usage:     usage,
		Truncated: truncated,
	}
	result.ToolCalls = orderedToolCalls(toolCalls)

	// Same leaked-XML recovery the Anthropic provider does — DeepSeek-flash
	// served via api.deepseek.com (openai-chat compat, not the anthropic
	// route) emits its tool calls as DSML-style text instead of, or in
	// addition to, the structured tool_calls field. Strip the XML from
	// content unconditionally; synthesize tool calls from it only when
	// the structured channel was empty.
	if cleaned, calls := extractLeakedToolCalls(result.Content); cleaned != result.Content {
		result.Content = cleaned
		if len(result.ToolCalls) == 0 && len(calls) > 0 {
			slog.Warn("recovered leaked tool-call XML from text content (openai-chat)",
				"count", len(calls))
			result.ToolCalls = calls
		} else if len(calls) > 0 {
			slog.Debug("stripped leaked tool-call XML echoing a structured tool_use (openai-chat)",
				"echo_count", len(calls), "structured_count", len(result.ToolCalls))
		}
	}

	// Capture raw assistant message for cache-safe replay.
	// Reconstruct the exact message format the API would expect back.
	// reasoning_content must round-trip for DeepSeek's thinking mode
	// (otherwise the next turn fails with `The reasoning_content in
	// the thinking mode must be passed back to the API.`).
	rawMsg := apiMessage{
		Role:             "assistant",
		ToolCalls:        result.ToolCalls,
		ReasoningContent: reasoning,
	}
	rawMsg.Content, _ = json.Marshal(result.Content)
	result.RawAssistant, _ = json.Marshal(rawMsg)

	return result, nil
}

// openaiUsageToProvider folds an OpenAI-style usage block into the
// provider-neutral Usage. Cached prompt tokens (if reported) are
// surfaced as CacheReadTokens, and input_tokens is the *uncached*
// remainder so input+cache_read still sums to total prompt size.
func openaiUsageToProvider(u *sseUsage) Usage {
	out := Usage{
		InputTokens:  u.PromptTokens,
		OutputTokens: u.CompletionTokens,
	}
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
		out.CacheReadTokens = u.PromptTokensDetails.CachedTokens
		out.InputTokens -= u.PromptTokensDetails.CachedTokens
		if out.InputTokens < 0 {
			out.InputTokens = 0
		}
	}
	return out
}

// orderedToolCalls returns streamed tool calls sorted by their delta
// index. The index is not guaranteed to start at 0 or be contiguous:
// OpenAI-compatible relays in front of Claude reuse the Anthropic
// content-block index, so after a thinking block the first tool call
// arrives as index 1. Walking 0..len-1 dropped the last call — and a
// lone call entirely, which surfaced as "model returned an empty
// response".
func orderedToolCalls(m map[int]*ToolCall) []ToolCall {
	if len(m) == 0 {
		return nil
	}
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	out := make([]ToolCall, 0, len(keys))
	for _, k := range keys {
		tc := *m[k]
		if tc.Type == "" {
			tc.Type = "function"
		}
		out = append(out, tc)
	}
	return out
}
