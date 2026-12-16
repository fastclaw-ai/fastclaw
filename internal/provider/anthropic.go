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
	"strings"
)

// AnthropicProvider implements the Provider interface for Anthropic Messages API.
type AnthropicProvider struct {
	apiKey  string
	apiBase string
	client  *http.Client
}

// NewAnthropic creates a new Anthropic Messages API provider.
func NewAnthropic(apiKey, apiBase string) *AnthropicProvider {
	if strings.TrimSpace(apiBase) == "" {
		apiBase = "https://api.anthropic.com"
	}
	return &AnthropicProvider{
		apiKey:  apiKey,
		apiBase: NormalizeAPIBase(apiBase, "anthropic-messages"),
		client:  newLLMHTTPClient(),
	}
}

// anthropicMessage is the wire format for Anthropic Messages API.
type anthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type anthropicCacheControl struct {
	Type string `json:"type"`
}

type anthropicSystemBlock struct {
	Type         string                 `json:"type"`
	Text         string                 `json:"text"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicTool struct {
	Name         string                 `json:"name"`
	Description  string                 `json:"description"`
	InputSchema  interface{}            `json:"input_schema"`
	CacheControl *anthropicCacheControl `json:"cache_control,omitempty"`
}

type anthropicRequest struct {
	Model     string             `json:"model"`
	Messages  []anthropicMessage `json:"messages"`
	System    interface{}        `json:"system,omitempty"`
	MaxTokens int                `json:"max_tokens"`
	Stream    bool               `json:"stream"`
	Tools     []anthropicTool    `json:"tools,omitempty"`
}

// supportsAnthropicPromptCaching reports whether the target Anthropic endpoint
// supports structured system blocks and ephemeral cache_control breakpoints.
// Official Anthropic API and Claude models support prompt caching; third-party
// Anthropic-compat relays for non-Claude models (e.g. DeepSeek /anthropic) may
// reject array system payloads or unknown cache_control fields.
func supportsAnthropicPromptCaching(apiBase, model string) bool {
	if isDeepSeekAnthropic(apiBase, model) {
		return false
	}
	lowerBase := strings.ToLower(apiBase)
	lowerModel := strings.ToLower(StripProviderPrefix(model))
	if strings.Contains(lowerBase, "api.anthropic.com") {
		return true
	}
	return strings.HasPrefix(lowerModel, "claude")
}

// splitAnthropicSystem separates the first (static) system message from any
// trailing per-turn dynamic system notes so the static prompt gets its own
// ephemeral cache breakpoint while dynamic notes stay uncached after it.
func splitAnthropicSystem(msgs []Message) (staticPart, dynamicPart string) {
	var parts []string
	for _, m := range msgs {
		if m.Role != "system" {
			continue
		}
		if strings.TrimSpace(m.Content) == "" {
			continue
		}
		parts = append(parts, m.Content)
	}
	if len(parts) == 0 {
		return "", ""
	}
	staticPart = parts[0]
	if len(parts) > 1 {
		dynamicPart = strings.Join(parts[1:], "\n\n")
	}
	return staticPart, dynamicPart
}

// applyAnthropicMessageCacheBreakpoint attaches cache_control: ephemeral to the
// last content block of the last user message (including tool_result batches).
// In multi-step agent loops this caches the entire conversation prefix across
// consecutive tool iterations.
func applyAnthropicMessageCacheBreakpoint(msgs []anthropicMessage) {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "user" {
			continue
		}
		// Array of content blocks (e.g. tool_result or multimodal blocks).
		var blocks []map[string]interface{}
		if err := json.Unmarshal(msgs[i].Content, &blocks); err == nil && len(blocks) > 0 {
			blocks[len(blocks)-1]["cache_control"] = map[string]string{"type": "ephemeral"}
			if encoded, err := json.Marshal(blocks); err == nil {
				msgs[i].Content = encoded
			}
			return
		}
		// Plain string content -> upgrade to a single text block with cache_control.
		var text string
		if err := json.Unmarshal(msgs[i].Content, &text); err == nil && text != "" {
			upgraded := []map[string]interface{}{{
				"type":          "text",
				"text":          text,
				"cache_control": map[string]string{"type": "ephemeral"},
			}}
			if encoded, err := json.Marshal(upgraded); err == nil {
				msgs[i].Content = encoded
			}
			return
		}
	}
}

// toAnthropicMessages converts provider Messages to Anthropic wire format.
// Extracts the system message and returns the rest.
func toAnthropicMessages(msgs []Message) (string, []anthropicMessage) {
	msgs = withoutRolelessMessages(msgs)
	var system string
	var out []anthropicMessage

	// Anthropic rejects any tool_use whose tool_result doesn't appear
	// in the immediately following message. findOrphanToolCalls flags
	// assistant tool_calls without a full result run right after them,
	// and every tool message that isn't in such a run (including pads
	// that landed after intervening messages). It works by position,
	// not by id: ids can repeat in one history (recovered calls), and
	// dropping every result that shares an orphan's id also dropped the
	// real result of a later call with the same id.
	// Session history stays untouched; this only affects wire build.
	orphanAssistant, orphanTool := findOrphanToolCalls(msgs)

	for i, m := range msgs {
		if m.Role == "system" {
			// Anthropic takes one system string: join every system
			// message in order. Keeping only the last one silently
			// dropped the main prompt whenever the loop added a note
			// (channel hints, connectors, local agents, the agent
			// roster, the persistence reminder) after it.
			if c := strings.TrimSpace(m.Content); c != "" {
				if system != "" {
					system += "\n\n"
				}
				system += m.Content
			}
			continue
		}
		if orphanTool[i] {
			continue
		}
		// If stripping orphan tool_calls would leave the assistant
		// message with nothing text-shaped to say (no Content, no
		// ContentParts, no Thinking), drop it entirely. Anthropic
		// rejects content-less messages with "expected a string or a
		// list", so we can't just emit an empty hull.
		//
		// RawAssistant is intentionally NOT part of this guard: when
		// it's non-empty for an orphan turn it captured exactly the
		// tool_use blocks we're about to strip (or an OpenAI-shape
		// blob from a previous provider) — neither replays into a
		// valid Anthropic message, so keeping the message around just
		// to "preserve" RawAssistant produces `content: null` and a
		// 400 ("messages.N.content: Input should be a valid array")
		// on the next user turn. Real thinking content survives via
		// Thinking / thinkingBlockFor, which DOES round-trip.
		if orphanAssistant[i] && m.Content == "" && len(m.ContentParts) == 0 &&
			m.Thinking == "" {
			continue
		}

		am := anthropicMessage{Role: m.Role}

		// Tool results become role "user" with tool_result content blocks.
		// Anthropic requires every tool_result for a parallel tool_use batch
		// to live in the SAME user message — separate user messages, even
		// back-to-back, get rejected with "tool_use ids ... without tool_result
		// blocks immediately after". So coalesce consecutive tool messages
		// into a single user message containing one tool_result block each.
		if m.Role == "tool" {
			block := map[string]interface{}{
				"type":        "tool_result",
				"tool_use_id": m.ToolCallID,
				"content":     m.Content,
			}
			if n := len(out); n > 0 && out[n-1].Role == "user" {
				var existing []interface{}
				if err := json.Unmarshal(out[n-1].Content, &existing); err == nil && len(existing) > 0 {
					allToolResults := true
					for _, eb := range existing {
						mp, ok := eb.(map[string]interface{})
						if !ok || mp["type"] != "tool_result" {
							allToolResults = false
							break
						}
					}
					if allToolResults {
						existing = append(existing, block)
						out[n-1].Content, _ = json.Marshal(existing)
						continue
					}
				}
			}
			am.Role = "user"
			am.Content, _ = json.Marshal([]interface{}{block})
			out = append(out, am)
			continue
		}

		// Assistant messages with tool calls. orphanAssistant flags
		// the message whose tool_calls have no matching tool_result
		// run — emit text-only in that case so the API doesn't reject
		// the request for a dangling tool_use. Use assistantToolCalls
		// (the same helper findOrphanToolCalls uses) so legacy
		// RawAssistant-only tool_calls also emit tool_use blocks
		// whenever their tool replies are kept.
		if m.Role == "assistant" && !orphanAssistant[i] {
			if tcs := assistantToolCalls(m); len(tcs) > 0 {
				var blocks []interface{}
				if tb := thinkingBlockFor(m); tb != nil {
					blocks = append(blocks, tb)
				}
				if m.Content != "" {
					blocks = append(blocks, map[string]interface{}{
						"type": "text",
						"text": m.Content,
					})
				}
				for _, tc := range tcs {
					// Anthropic rejects tool_use blocks whose input isn't a
					// JSON object — `Arguments` can land here as "" (model
					// streamed a tool_use with empty input and no
					// input_json_delta events ever fired), as `null`, or as
					// a bare value like a string. Coerce all of those to an
					// empty object so the historical message replays
					// successfully. Real inputs round-trip unchanged.
					input := parseToolInput(tc.Function.Arguments)
					blocks = append(blocks, map[string]interface{}{
						"type":  "tool_use",
						"id":    tc.ID,
						"name":  tc.Function.Name,
						"input": input,
					})
				}
				am.Content, _ = json.Marshal(blocks)
				out = append(out, am)
				continue
			}
		}

		// Regular text content
		if len(m.ContentParts) > 0 {
			var blocks []interface{}
			if m.Role == "assistant" {
				if tb := thinkingBlockFor(m); tb != nil {
					blocks = append(blocks, tb)
				}
			}
			for _, part := range m.ContentParts {
				if part.Type == "text" {
					blocks = append(blocks, map[string]interface{}{
						"type": "text",
						"text": part.Text,
					})
				} else if part.Type == "image_url" && part.ImageURL != nil {
					blocks = append(blocks, map[string]interface{}{
						"type":   "image",
						"source": anthropicImageSource(part.ImageURL.URL),
					})
				}
			}
			am.Content, _ = json.Marshal(blocks)
		} else if m.Role == "assistant" {
			var blocks []interface{}
			if tb := thinkingBlockFor(m); tb != nil {
				blocks = append(blocks, tb)
			}
			if m.Content != "" {
				blocks = append(blocks, map[string]interface{}{
					"type": "text",
					"text": m.Content,
				})
			}
			if len(blocks) > 0 {
				am.Content, _ = json.Marshal(blocks)
			} else if m.Content != "" {
				am.Content, _ = json.Marshal(m.Content)
			}
		} else if m.Content != "" {
			am.Content, _ = json.Marshal(m.Content)
		} else {
			// Defensive: a content-less user/system message would marshal
			// to a wire object missing the `content` field, which
			// Anthropic rejects with "expected a string or a list". Send
			// an empty string so it round-trips even if upstream callers
			// produce a degenerate message (e.g. legacy session load
			// pre-dating ContentParts persistence).
			am.Content, _ = json.Marshal("")
		}

		if len(am.Content) == 0 {
			// Some Anthropic-compatible providers (notably z.ai) reject
			// `content: null` even though a degenerate empty assistant
			// message can appear in historical sessions after an aborted
			// or empty streamed turn. The schema accepts a string, so
			// serialize the empty content explicitly instead of letting
			// json.RawMessage's nil value become null.
			am.Content, _ = json.Marshal("")
		}
		out = append(out, am)
	}

	return system, out
}

// anthropicImageSource converts our OpenAI-style image_url value to the
// source union expected by Anthropic Messages. Remote images use a URL
// source, but a browser-pasted image arrives as a data URL and MUST be
// split into media_type + raw base64 data. Sending a data URL as
// source.type="url" is not valid Anthropic wire format; some compatible
// providers silently ignore it instead of returning a schema error, which
// makes the model hallucinate that it inspected an image it never received.
func anthropicImageSource(raw string) map[string]string {
	header, data, ok := strings.Cut(raw, ",")
	if !ok || !strings.HasPrefix(strings.ToLower(header), "data:") {
		return map[string]string{"type": "url", "url": raw}
	}

	meta := strings.Split(header[len("data:"):], ";")
	mediaType := strings.ToLower(strings.TrimSpace(meta[0]))
	isBase64 := false
	for _, flag := range meta[1:] {
		if strings.EqualFold(strings.TrimSpace(flag), "base64") {
			isBase64 = true
			break
		}
	}
	if !strings.HasPrefix(mediaType, "image/") || !isBase64 || data == "" {
		return map[string]string{"type": "url", "url": raw}
	}

	// FileReader emits one unbroken base64 line, but stripping whitespace
	// also makes persisted/legacy data URLs safe to replay.
	data = strings.Map(func(r rune) rune {
		if r == ' ' || r == '\n' || r == '\r' || r == '\t' {
			return -1
		}
		return r
	}, data)
	return map[string]string{
		"type":       "base64",
		"media_type": mediaType,
		"data":       data,
	}
}

// parseToolInput decodes a stored tool_use Arguments string into the
// JSON object Anthropic's wire format requires. Anything that isn't
// an object — empty string, null, JSON array, bare value — gets
// coerced to the empty object {} so the message replays cleanly.
// Real inputs round-trip unchanged.
//
// Why coerce: when Anthropic streams a tool_use whose input is `{}`,
// it emits the placeholder in `content_block_start` but no
// `input_json_delta` events follow (nothing to stream), so our
// argsJSON accumulator stays "". That gets persisted to
// session_messages.tool_calls and rejected on the next turn replay
// with "tool_use.input: Input should be an object". Coercing at
// wire-build time is cheap and also covers any other future shape
// drift from non-Anthropic providers serving via Claude-compat.
func parseToolInput(raw string) interface{} {
	if raw == "" {
		return map[string]interface{}{}
	}
	var v interface{}
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return map[string]interface{}{}
	}
	if _, ok := v.(map[string]interface{}); !ok {
		return map[string]interface{}{}
	}
	return v
}

// thinkingBlockFor returns a content-block map for an assistant message's
// prior thinking, or nil if nothing to replay. Extended-thinking models
// (real Anthropic, DeepSeek's /anthropic compat) reject the next turn when
// the prior `content[].thinking` is dropped, so we echo it back verbatim.
func thinkingBlockFor(m Message) map[string]interface{} {
	if m.Role != "assistant" {
		return nil
	}
	// Prefer the raw thinking block we captured on the response — preserves
	// signature for real Anthropic. Falls back to the plain text we stored
	// on Message.Thinking for sessions written before signature capture.
	if len(m.RawAssistant) > 0 {
		var raw map[string]interface{}
		if err := json.Unmarshal(m.RawAssistant, &raw); err == nil {
			if t, _ := raw["type"].(string); t == "thinking" {
				return raw
			}
		}
	}
	if m.Thinking != "" {
		return map[string]interface{}{
			"type":     "thinking",
			"thinking": m.Thinking,
		}
	}
	return nil
}

func (p *AnthropicProvider) buildRequest(ctx context.Context, messages []Message, tools []Tool, model string, maxTokens int, temperature float64, stream bool) (*http.Request, error) {
	normalized := TransformMessages(messages)
	system, anthropicMsgs := toAnthropicMessages(normalized)
	if isDeepSeekAnthropic(p.apiBase, model) {
		anthropicMsgs = withEmptyThinking(anthropicMsgs)
	}

	if maxTokens <= 0 {
		maxTokens = 4096
	}

	// Anthropic deprecated `temperature` on extended-thinking-capable
	// models (Opus 4.x, Sonnet 4.5+, Haiku 4.5) — sending it returns a
	// hard 400. Older models accept it but the system default 0.7 is
	// rarely meaningfully tuned per-agent, so drop it on the wire across
	// the board rather than gating per-model.
	_ = temperature
	useCache := supportsAnthropicPromptCaching(p.apiBase, model)

	var systemPayload interface{}
	if useCache {
		staticSys, dynamicSys := splitAnthropicSystem(normalized)
		if staticSys != "" {
			blocks := []anthropicSystemBlock{{
				Type:         "text",
				Text:         staticSys,
				CacheControl: &anthropicCacheControl{Type: "ephemeral"},
			}}
			if dynamicSys != "" {
				blocks = append(blocks, anthropicSystemBlock{
					Type: "text",
					Text: dynamicSys,
				})
			}
			systemPayload = blocks
		}
	} else if system != "" {
		systemPayload = system
	}

	if useCache {
		applyAnthropicMessageCacheBreakpoint(anthropicMsgs)
	}

	req := anthropicRequest{
		Model:     StripProviderPrefix(model),
		Messages:  anthropicMsgs,
		System:    systemPayload,
		MaxTokens: maxTokens,
		Stream:    stream,
	}

	if len(tools) > 0 {
		for _, t := range tools {
			req.Tools = append(req.Tools, anthropicTool{
				Name:        t.Function.Name,
				Description: t.Function.Description,
				InputSchema: t.Function.Parameters,
			})
		}
		if useCache {
			req.Tools[len(req.Tools)-1].CacheControl = &anthropicCacheControl{Type: "ephemeral"}
		}
	}

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	url := p.apiBase + "/v1/messages"
	slog.Info("anthropic request", "url", url, "model", req.Model, "request_bytes", len(body))
	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-api-key", p.apiKey)
	httpReq.Header.Set("anthropic-version", "2023-06-01")
	SetAppIdentityHeaders(httpReq.Header)
	return httpReq, nil
}

// Anthropic SSE event types
type anthropicSSEEvent struct {
	Type string `json:"type"`
}

type anthropicContentBlockStart struct {
	Type         string                     `json:"type"`
	Index        int                        `json:"index"`
	ContentBlock anthropicContentBlockEntry `json:"content_block"`
}

type anthropicContentBlockEntry struct {
	Type  string          `json:"type"` // "text" or "tool_use"
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Text  string          `json:"text,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
}

type anthropicContentBlockDelta struct {
	Type  string                `json:"type"`
	Index int                   `json:"index"`
	Delta anthropicDeltaContent `json:"delta"`
}

type anthropicDeltaContent struct {
	Type        string `json:"type"` // "text_delta" | "input_json_delta" | "thinking_delta" | "signature_delta"
	Text        string `json:"text,omitempty"`
	PartialJSON string `json:"partial_json,omitempty"`
	Thinking    string `json:"thinking,omitempty"`
	Signature   string `json:"signature,omitempty"`
}

// anthropicUsage mirrors the `usage` field returned by Anthropic Messages.
// message_start carries the input tokens (and prompt-cache breakdown);
// message_delta carries the final output_tokens. We capture both and
// expose the totals on the Response / StreamChunk's provider.Usage.
type anthropicUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

type anthropicMessageStart struct {
	Message struct {
		Usage anthropicUsage `json:"usage"`
	} `json:"message"`
}

type anthropicMessageDelta struct {
	Delta struct {
		StopReason string `json:"stop_reason"`
	} `json:"delta"`
	Usage anthropicUsage `json:"usage"`
}

func (p *AnthropicProvider) Chat(ctx context.Context, messages []Message, tools []Tool, model string, maxTokens int, temperature float64) (*Response, error) {
	httpReq, err := p.buildRequest(ctx, messages, tools, model, maxTokens, temperature, true)
	if err != nil {
		return nil, err
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("API error %d: %s", resp.StatusCode, string(respBody))
	}

	return p.parseSSE(resp.Body)
}

func (p *AnthropicProvider) ChatStream(ctx context.Context, messages []Message, tools []Tool, model string, maxTokens int, temperature float64) (*StreamReader, error) {
	httpReq, err := p.buildRequest(ctx, messages, tools, model, maxTokens, temperature, true)
	if err != nil {
		return nil, err
	}

	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("send request: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("API error %d: %s", resp.StatusCode, string(respBody))
	}

	ch := make(chan StreamChunk, 64)
	reader := NewStreamReader(ch)

	go func() {
		body := wrapStreamIdleTimeout(resp.Body)
		defer body.Close()
		defer close(ch)

		scanner := bufio.NewScanner(body)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

		type blockState struct {
			blockType string // "text" | "tool_use" | "thinking"
			id        string
			name      string
			argsJSON  strings.Builder
			thinking  strings.Builder
			signature string
		}
		blocks := make(map[int]*blockState)
		var usage Usage
		truncated := false
		sawStop := false

		for scanner.Scan() {
			line := scanner.Text()
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if data == "" {
				continue
			}

			var event anthropicSSEEvent
			if err := json.Unmarshal([]byte(data), &event); err != nil {
				continue
			}

			switch event.Type {
			case "message_start":
				var ms anthropicMessageStart
				if json.Unmarshal([]byte(data), &ms) == nil {
					usage.InputTokens = ms.Message.Usage.InputTokens
					usage.CacheReadTokens = ms.Message.Usage.CacheReadInputTokens
					usage.CacheCreationTokens = ms.Message.Usage.CacheCreationInputTokens
				}
			case "message_delta":
				var md anthropicMessageDelta
				if json.Unmarshal([]byte(data), &md) == nil {
					if md.Usage.OutputTokens > 0 {
						usage.OutputTokens = md.Usage.OutputTokens
					}
					truncated = truncated || md.Delta.StopReason == "max_tokens"
				}
			case "content_block_start":
				var cbs anthropicContentBlockStart
				if json.Unmarshal([]byte(data), &cbs) == nil {
					blocks[cbs.Index] = &blockState{
						blockType: cbs.ContentBlock.Type,
						id:        cbs.ContentBlock.ID,
						name:      cbs.ContentBlock.Name,
					}
					if cbs.ContentBlock.Text != "" {
						select {
						case ch <- StreamChunk{Content: cbs.ContentBlock.Text}:
						case <-ctx.Done():
							return
						}
					}
				}

			case "content_block_delta":
				var cbd anthropicContentBlockDelta
				if json.Unmarshal([]byte(data), &cbd) == nil {
					switch cbd.Delta.Type {
					case "text_delta":
						if cbd.Delta.Text != "" {
							select {
							case ch <- StreamChunk{Content: cbd.Delta.Text}:
							case <-ctx.Done():
								return
							}
						}
					case "input_json_delta":
						if bs, ok := blocks[cbd.Index]; ok {
							bs.argsJSON.WriteString(cbd.Delta.PartialJSON)
						}
					case "thinking_delta":
						if bs, ok := blocks[cbd.Index]; ok {
							bs.thinking.WriteString(cbd.Delta.Thinking)
						}
					case "signature_delta":
						if bs, ok := blocks[cbd.Index]; ok {
							bs.signature = cbd.Delta.Signature
						}
					}
				}

			case "error":
				var errEvt struct {
					Error struct {
						Type    string `json:"type"`
						Message string `json:"message"`
					} `json:"error"`
				}
				if json.Unmarshal([]byte(data), &errEvt) == nil && (errEvt.Error.Message != "" || errEvt.Error.Type != "") {
					reader.SetErr(fmt.Errorf("API stream error (%s): %s", errEvt.Error.Type, errEvt.Error.Message))
				} else {
					reader.SetErr(fmt.Errorf("API stream error: %s", data))
				}
				return

			case "message_stop":
				sawStop = true
				var toolCalls []ToolCall
				var thinkingText, thinkingSig string
				for i := 0; i < len(blocks); i++ {
					bs, ok := blocks[i]
					if !ok {
						continue
					}
					switch bs.blockType {
					case "tool_use":
						toolCalls = append(toolCalls, ToolCall{
							ID:   bs.id,
							Type: "function",
							Function: FunctionCall{
								Name:      bs.name,
								Arguments: bs.argsJSON.String(),
							},
						})
					case "thinking":
						if t := bs.thinking.String(); t != "" {
							thinkingText = t
						}
						if bs.signature != "" {
							thinkingSig = bs.signature
						}
					}
				}
				select {
				case ch <- StreamChunk{
					ToolCalls:         toolCalls,
					Thinking:          thinkingText,
					ThinkingSignature: thinkingSig,
					Usage:             usage,
					Done:              true,
					Truncated:         truncated,
				}:
				case <-ctx.Done():
				}
				return
			}
		}

		if err := scanner.Err(); err != nil {
			reader.SetErr(fmt.Errorf("read stream: %w", err))
		} else if !sawStop && ctx.Err() == nil {
			reader.SetErr(fmt.Errorf("read stream: ended before message_stop: %w", io.ErrUnexpectedEOF))
		}
	}()

	return reader, nil
}

func (p *AnthropicProvider) parseSSE(body io.Reader) (*Response, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var contentBuilder strings.Builder

	type blockState struct {
		blockType string
		id        string
		name      string
		argsJSON  strings.Builder
		thinking  strings.Builder
		signature string
	}
	blocks := make(map[int]*blockState)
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

		var event anthropicSSEEvent
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			slog.Warn("parse anthropic SSE event", "error", err, "data", data)
			continue
		}

		switch event.Type {
		case "message_start":
			var ms anthropicMessageStart
			if json.Unmarshal([]byte(data), &ms) == nil {
				usage.InputTokens = ms.Message.Usage.InputTokens
				usage.CacheReadTokens = ms.Message.Usage.CacheReadInputTokens
				usage.CacheCreationTokens = ms.Message.Usage.CacheCreationInputTokens
			}
		case "message_delta":
			var md anthropicMessageDelta
			if json.Unmarshal([]byte(data), &md) == nil {
				if md.Usage.OutputTokens > 0 {
					usage.OutputTokens = md.Usage.OutputTokens
				}
				truncated = truncated || md.Delta.StopReason == "max_tokens"
			}
		case "content_block_start":
			var cbs anthropicContentBlockStart
			if json.Unmarshal([]byte(data), &cbs) == nil {
				blocks[cbs.Index] = &blockState{
					blockType: cbs.ContentBlock.Type,
					id:        cbs.ContentBlock.ID,
					name:      cbs.ContentBlock.Name,
				}
				if cbs.ContentBlock.Text != "" {
					contentBuilder.WriteString(cbs.ContentBlock.Text)
				}
			}

		case "content_block_delta":
			var cbd anthropicContentBlockDelta
			if json.Unmarshal([]byte(data), &cbd) == nil {
				switch cbd.Delta.Type {
				case "text_delta":
					contentBuilder.WriteString(cbd.Delta.Text)
				case "input_json_delta":
					if bs, ok := blocks[cbd.Index]; ok {
						bs.argsJSON.WriteString(cbd.Delta.PartialJSON)
					}
				case "thinking_delta":
					if bs, ok := blocks[cbd.Index]; ok {
						bs.thinking.WriteString(cbd.Delta.Thinking)
					}
				case "signature_delta":
					if bs, ok := blocks[cbd.Index]; ok {
						bs.signature = cbd.Delta.Signature
					}
				}
			}

		case "error":
			var errEvt struct {
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal([]byte(data), &errEvt) == nil && (errEvt.Error.Message != "" || errEvt.Error.Type != "") {
				return nil, fmt.Errorf("API stream error (%s): %s", errEvt.Error.Type, errEvt.Error.Message)
			}
			return nil, fmt.Errorf("API stream error: %s", data)

		case "message_stop":
			// Done
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read stream: %w", err)
	}

	result := &Response{
		Content:   contentBuilder.String(),
		Usage:     usage,
		Truncated: truncated,
	}
	var thinkingBuilder strings.Builder
	var thinkingSig string
	for i := 0; i < len(blocks); i++ {
		bs, ok := blocks[i]
		if !ok {
			continue
		}
		switch bs.blockType {
		case "tool_use":
			result.ToolCalls = append(result.ToolCalls, ToolCall{
				ID:   bs.id,
				Type: "function",
				Function: FunctionCall{
					Name:      bs.name,
					Arguments: bs.argsJSON.String(),
				},
			})
		case "thinking":
			if t := bs.thinking.String(); t != "" {
				thinkingBuilder.WriteString(t)
			}
			if bs.signature != "" {
				thinkingSig = bs.signature
			}
		}
	}
	if thinking := thinkingBuilder.String(); thinking != "" {
		result.Thinking = thinking
		// DeepSeek's Anthropic-compat endpoint (and real Anthropic extended
		// thinking) requires the thinking block to be echoed verbatim on the
		// next turn. Pack {thinking, signature} into RawAssistant so
		// toAnthropicMessages can replay it as a content block.
		type thinkingBlock struct {
			Type      string `json:"type"`
			Thinking  string `json:"thinking"`
			Signature string `json:"signature,omitempty"`
		}
		if raw, err := json.Marshal(thinkingBlock{
			Type:      "thinking",
			Thinking:  thinking,
			Signature: thinkingSig,
		}); err == nil {
			result.RawAssistant = raw
		}
	}

	// Fallback: some non-Claude models served via anthropic-compat
	// endpoints (e.g. MiMo, DeepSeek-flash) emit Claude-style tool-call
	// XML inside a text content block. Two failure modes we need to
	// guard separately:
	//
	//   1. XML INSTEAD OF a structured tool_use → we have to synthesize
	//      tool calls from the XML, otherwise the agent loop sees a
	//      text-only response and treats it as a final answer.
	//
	//   2. XML ALONGSIDE a structured tool_use (DeepSeek-flash echoes
	//      its intended call as text every iteration) → the structural
	//      calls already drive execution, but the textual DSML rides
	//      along as assistant.content. That bloats every turn's prompt
	//      and, worse, in the subagent cap-reached forced-delivery path
	//      it ships back to the parent as the subagent's "final answer"
	//      — surfacing as raw DSML in the chat UI.
	//
	// So strip the XML from content unconditionally; only synthesize
	// tool calls when there aren't already structured ones to dispatch.
	if cleaned, calls := extractLeakedToolCalls(result.Content); cleaned != result.Content {
		result.Content = cleaned
		if len(result.ToolCalls) == 0 && len(calls) > 0 {
			slog.Warn("recovered leaked tool-call XML from text content",
				"count", len(calls))
			result.ToolCalls = calls
		} else if len(calls) > 0 {
			slog.Debug("stripped leaked tool-call XML echoing a structured tool_use",
				"echo_count", len(calls), "structured_count", len(result.ToolCalls))
		}
	}

	return result, nil
}

// isDeepSeekAnthropic reports whether requests go to DeepSeek's
// Anthropic-compatible endpoint (or a DeepSeek model behind another base).
func isDeepSeekAnthropic(apiBase, model string) bool {
	return strings.Contains(strings.ToLower(apiBase), "deepseek") ||
		strings.Contains(strings.ToLower(model), "deepseek")
}

// withEmptyThinking gives every assistant message that has no thinking
// block an empty one. DeepSeek's thinking mode answers 400 "The
// `content[].thinking` in the thinking mode must be passed back to the
// API" when a replayed assistant step has none, which happens whenever
// the model skipped thinking for a step (often a tool call). An empty
// block satisfies it. Never for real Anthropic: its thinking blocks
// need a signature.
func withEmptyThinking(msgs []anthropicMessage) []anthropicMessage {
	empty := map[string]interface{}{"type": "thinking", "thinking": ""}
	for i, m := range msgs {
		if m.Role != "assistant" || len(m.Content) == 0 {
			continue
		}
		var blocks []interface{}
		if err := json.Unmarshal(m.Content, &blocks); err != nil {
			var text string
			if err := json.Unmarshal(m.Content, &text); err != nil {
				continue
			}
			blocks = []interface{}{map[string]interface{}{"type": "text", "text": text}}
		}
		has := false
		for _, b := range blocks {
			if mp, ok := b.(map[string]interface{}); ok && mp["type"] == "thinking" {
				has = true
				break
			}
		}
		if has {
			continue
		}
		if raw, err := json.Marshal(append([]interface{}{empty}, blocks...)); err == nil {
			msgs[i].Content = raw
		}
	}
	return msgs
}
