package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const ResponsesAPI = "openai-responses"

// UsesResponses takes the upstream ID, without FastClaw's provider prefix.
// Select per model so existing providers can mix Chat and Responses models.
func UsesResponses(apiType, modelID string) bool {
	switch apiType {
	case ResponsesAPI:
		return true
	case "anthropic-messages":
		return false
	}
	id := strings.TrimPrefix(strings.ToLower(modelID), "openai/")
	return id == "gpt-6" || strings.HasPrefix(id, "gpt-6.") || strings.HasPrefix(id, "gpt-6-")
}

// ProbeResponses asks for a harmless function call. No tool is actually run.
func ProbeResponses(ctx context.Context, client interface {
	Chat(context.Context, []Message, []Tool, string, int, float64) (*Response, error)
}, model string) error {
	const name = "connection_test"
	tool := Tool{Type: "function", Function: ToolFunction{
		Name: name, Description: "Verify the connection.",
		Parameters: map[string]any{"type": "object", "properties": map[string]any{}},
	}}
	resp, err := client.Chat(ctx, []Message{{Role: "user", Content: "Call connection_test once with no arguments. Do not reply with text."}}, []Tool{tool}, model, 1024, 1)
	if err != nil {
		return err
	}
	if resp == nil || resp.Truncated || len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Function.Name != name {
		return fmt.Errorf("Responses API did not return the expected function call")
	}
	return nil
}

// Only keep the extra state needed for stateless reasoning. The agent owns
// text and tool calls, which can be edited, redacted or pruned before replay.
// The type discriminator also keeps this out of Chat Completions replays.
type responsesState struct {
	Type      string            `json:"type"`
	Model     string            `json:"model"`
	Phase     string            `json:"phase,omitempty"`
	Reasoning []json.RawMessage `json:"reasoning,omitempty"`
}

func responsesInput(messages []Message, model string) []any {
	input := make([]any, 0, len(messages))
	for _, m := range TransformMessages(messages) {
		switch m.Role {
		case "assistant":
			var state responsesState
			if len(m.RawAssistant) > 0 && json.Unmarshal(m.RawAssistant, &state) == nil && state.Type == ResponsesAPI && state.Model == model {
				for _, item := range state.Reasoning {
					input = append(input, item)
				}
			} else {
				state = responsesState{}
			}
			if text := m.TextContent(); text != "" {
				msg := map[string]any{"role": "assistant", "content": text}
				if state.Phase != "" {
					msg["phase"] = state.Phase
				}
				input = append(input, msg)
			}
			for _, call := range normalizeOpenAIToolCalls(assistantToolCalls(m)) {
				input = append(input, map[string]string{"type": "function_call", "call_id": call.ID, "name": call.Function.Name, "arguments": call.Function.Arguments})
			}
		case "tool":
			input = append(input, map[string]string{"type": "function_call_output", "call_id": m.ToolCallID, "output": m.Content})
		default:
			var content any = m.Content
			if len(m.ContentParts) > 0 {
				parts := make([]map[string]string, 0, len(m.ContentParts))
				for _, part := range m.ContentParts {
					switch part.Type {
					case "text":
						parts = append(parts, map[string]string{"type": "input_text", "text": part.Text})
					case "image_url":
						if img := part.ImageURL; img != nil {
							image := map[string]string{"type": "input_image", "image_url": img.URL}
							if img.Detail != "" {
								image["detail"] = img.Detail
							}
							parts = append(parts, image)
						}
					}
				}
				if len(parts) > 0 {
					content = parts
				}
			}
			input = append(input, map[string]any{"role": m.Role, "content": content})
		}
	}
	return input
}

func (p *OpenAIProvider) responsesStream(ctx context.Context, messages []Message, tools []Tool, model string, maxTokens int) (*StreamReader, error) {
	payload := map[string]any{
		"model":  StripProviderPrefix(model),
		"input":  responsesInput(messages, model),
		"stream": true, "store": false,
	}
	if maxTokens > 0 {
		payload["max_output_tokens"] = maxTokens
	}
	if len(tools) > 0 {
		functions := make([]map[string]any, 0, len(tools))
		for _, t := range tools {
			// Chat tools can have optional fields. Responses defaults to strict schemas.
			functions = append(functions, map[string]any{
				"type": "function", "name": t.Function.Name, "description": t.Function.Description,
				"parameters": t.Function.Parameters, "strict": false,
			})
		}
		payload["tools"] = functions
		payload["include"] = []string{"reasoning.encrypted_content"}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal Responses request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.apiBase+"/responses", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.apiKeyHeader {
		req.Header.Set("api-key", p.apiKey)
	} else {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	SetAppIdentityHeaders(req.Header)
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("send Responses request: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("API error %d: %s", resp.StatusCode, data)
	}
	ch := make(chan StreamChunk, 16)
	reader := NewStreamReader(ch)
	go func() {
		defer close(ch)
		defer resp.Body.Close()
		emit := func(chunk StreamChunk) error {
			select {
			case ch <- chunk:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		reader.SetErr(readResponses(wrapStreamIdleTimeout(resp.Body), model, emit))
	}()
	return reader, nil
}

func collectResponses(reader *StreamReader, err error) (*Response, error) {
	if err != nil {
		return nil, err
	}
	var text strings.Builder
	var result Response
	for chunk, ok := reader.Next(); ok; chunk, ok = reader.Next() {
		text.WriteString(chunk.Content)
		if chunk.Done {
			result = Response{Content: text.String(), ToolCalls: chunk.ToolCalls, RawAssistant: chunk.RawAssistant, Usage: chunk.Usage, Truncated: chunk.Truncated}
		}
	}
	if err := reader.Err(); err != nil {
		return nil, err
	}
	return &result, nil
}

type responsesResult struct {
	Status string            `json:"status"`
	Output []json.RawMessage `json:"output"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
	Incomplete struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Usage struct {
		Input   int `json:"input_tokens"`
		Output  int `json:"output_tokens"`
		Details struct {
			Cached int `json:"cached_tokens"`
		} `json:"input_tokens_details"`
	} `json:"usage"`
}

// Text streams immediately, but only a terminal event can authorize tool
// execution. Never hand a partial argument buffer to the agent on disconnect.
func readResponses(r io.Reader, model string, emit func(StreamChunk) error) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), 16<<20)
	var items []json.RawMessage
	streamed := map[int]bool{}
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(line[len("data:"):])
		if string(data) == "[DONE]" {
			break
		}
		var event struct {
			Type     string           `json:"type"`
			Delta    string           `json:"delta"`
			Index    int              `json:"output_index"`
			Item     json.RawMessage  `json:"item"`
			Response *responsesResult `json:"response"`
			Message  string           `json:"message"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			return fmt.Errorf("decode Responses event: %w", err)
		}
		switch event.Type {
		case "response.output_text.delta", "response.refusal.delta":
			if event.Delta != "" {
				streamed[event.Index] = true
				if err := emit(StreamChunk{Content: event.Delta}); err != nil {
					return err
				}
			}
		case "response.output_item.done":
			// Some compatible servers omit output on the terminal event.
			items = append(items, event.Item)
		case "error":
			return fmt.Errorf("Responses error: %s", event.Message)
		case "response.failed", "response.cancelled", "response.incomplete", "response.completed":
			result := event.Response
			if result == nil {
				return fmt.Errorf("missing response in %s", event.Type)
			}
			if result.Error != nil {
				return fmt.Errorf("Responses error: %s", result.Error.Message)
			}
			if event.Type == "response.failed" || event.Type == "response.cancelled" || result.Status == "failed" || result.Status == "cancelled" {
				return fmt.Errorf("Responses request failed (%s)", event.Type)
			}
			incomplete := event.Type == "response.incomplete" || result.Status == "incomplete"
			if incomplete && result.Incomplete.Reason != "max_output_tokens" {
				return fmt.Errorf("incomplete Responses request: %s", result.Incomplete.Reason)
			}
			if len(result.Output) == 0 {
				result.Output = items
			}
			return result.finish(model, streamed, incomplete, emit)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read Responses stream: %w", err)
	}
	return fmt.Errorf("Responses stream ended before completion: %w", io.ErrUnexpectedEOF)
}

func (r *responsesResult) finish(model string, streamed map[int]bool, truncated bool, emit func(StreamChunk) error) error {
	state := responsesState{Type: ResponsesAPI, Model: model}
	cached := r.Usage.Details.Cached
	done := StreamChunk{Done: true, Truncated: truncated, Usage: Usage{
		InputTokens: max(0, r.Usage.Input-cached), OutputTokens: r.Usage.Output, CacheReadTokens: cached,
	}}
	seen := map[string]bool{}
	for index, raw := range r.Output {
		var item struct {
			Type      string `json:"type"`
			Phase     string `json:"phase"`
			Encrypted string `json:"encrypted_content"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
			Status    string `json:"status"`
			Content   []struct {
				Type    string `json:"type"`
				Text    string `json:"text"`
				Refusal string `json:"refusal"`
			} `json:"content"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return fmt.Errorf("decode Responses output: %w", err)
		}
		switch item.Type {
		case "reasoning":
			if item.Encrypted != "" {
				state.Reasoning = append(state.Reasoning, raw)
			}
		case "message":
			state.Phase = item.Phase
			if !streamed[index] {
				for _, part := range item.Content {
					text := part.Text
					if part.Type == "refusal" {
						text = part.Refusal
					}
					if text != "" {
						if err := emit(StreamChunk{Content: text}); err != nil {
							return err
						}
						streamed[index] = true
					}
				}
			}
		case "function_call":
			if truncated {
				continue
			}
			if item.CallID == "" || seen[item.CallID] || item.Name == "" ||
				(item.Status != "" && item.Status != "completed") ||
				!strings.HasPrefix(strings.TrimSpace(item.Arguments), "{") || !json.Valid([]byte(item.Arguments)) {
				return fmt.Errorf("invalid or incomplete Responses function call")
			}
			seen[item.CallID] = true
			done.ToolCalls = append(done.ToolCalls, ToolCall{ID: item.CallID, Type: "function", Function: FunctionCall{Name: item.Name, Arguments: item.Arguments}})
		}
	}
	if len(streamed) == 0 && len(done.ToolCalls) == 0 && !truncated {
		return fmt.Errorf("Responses returned no text or function calls")
	}
	if len(state.Reasoning) > 0 || state.Phase != "" {
		done.RawAssistant, _ = json.Marshal(state)
	}
	return emit(done)
}
