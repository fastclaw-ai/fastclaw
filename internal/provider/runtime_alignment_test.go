package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
)

func TestIsContextOverflowError(t *testing.T) {
	cases := map[string]bool{
		"API error 400: prompt is too long: 213462 tokens > 200000 maximum":         true,
		"API error 400: This model's maximum context length is 128000 tokens":       true,
		"API error 400: context_length_exceeded":                                    true,
		"API stream error (request_too_large): request exceeds the maximum size":    true,
		"API error 413: Payload Too Large":                                          true,
		"API error 400: input tokens exceed model limit":                            true,
		"API error 400: invalid tool_use_id":                                        false,
		"API error 429: rate limit exceeded":                                        false,
		"API error 502: bad gateway":                                                false,
		"read stream: unexpected EOF":                                               false,
	}
	for msg, want := range cases {
		if got := IsContextOverflowError(errors.New(msg)); got != want {
			t.Errorf("IsContextOverflowError(%q) = %v, want %v", msg, got, want)
		}
	}
	if IsContextOverflowError(nil) {
		t.Error("IsContextOverflowError(nil) = true, want false")
	}
}

func TestTransformMessagesSanitizesOrphansAndEmptyAssistants(t *testing.T) {
	in := []Message{
		{Role: "", Content: "junk"},
		{Role: "system", Content: "   "},
		{Role: "system", Content: "SYS"},
		{Role: "user", Content: "hi"},
		// Degenerate empty assistant message
		{Role: "assistant", Content: ""},
		// Orphan tool call (not followed by tool reply)
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "orphan_1", Function: FunctionCall{Name: "exec", Arguments: ""}}}},
		{Role: "user", Content: "retry"},
		// Valid tool call with empty type/args + matching tool result
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "ok_1", Function: FunctionCall{Name: "list_dir", Arguments: ""}}}},
		{Role: "tool", ToolCallID: "ok_1", Name: "list_dir", Content: "a.txt"},
		// Dangling tool result with no parent
		{Role: "tool", ToolCallID: "dangling", Name: "exec", Content: "nope"},
	}

	got := TransformMessages(in)
	if len(got) != 5 {
		t.Fatalf("len = %d, want 5: %+v", len(got), got)
	}
	if got[0].Role != "system" || got[0].Content != "SYS" {
		t.Fatalf("got[0] = %+v", got[0])
	}
	if got[1].Role != "user" || got[1].Content != "hi" {
		t.Fatalf("got[1] = %+v", got[1])
	}
	if got[2].Role != "user" || got[2].Content != "retry" {
		t.Fatalf("got[2] = %+v", got[2])
	}
	if got[3].Role != "assistant" || len(got[3].ToolCalls) != 1 {
		t.Fatalf("got[3] = %+v", got[3])
	}
	if got[3].ToolCalls[0].Type != "function" || got[3].ToolCalls[0].Function.Arguments != "{}" {
		t.Fatalf("tool call not normalized: %+v", got[3].ToolCalls[0])
	}
	if got[4].Role != "tool" || got[4].ToolCallID != "ok_1" {
		t.Fatalf("got[4] = %+v", got[4])
	}
}

func TestAnthropicPromptCachingBreakpoints(t *testing.T) {
	msgs := []Message{
		{Role: "system", Content: "STATIC SYSTEM PROMPT"},
		{Role: "system", Content: "Current date/time: 2026-12-12 10:15:00"},
		{Role: "user", Content: "hello"},
	}
	tools := []Tool{
		{Type: "function", Function: ToolFunction{Name: "read_file", Description: "read", Parameters: map[string]any{"type": "object"}}},
		{Type: "function", Function: ToolFunction{Name: "exec", Description: "run", Parameters: map[string]any{"type": "object"}}},
	}

	// Official Anthropic / Claude: cache_control on static system block, last tool, and last user message.
	p := NewAnthropic("k", "https://api.anthropic.com")
	req, err := p.buildRequest(context.Background(), msgs, tools, "claude-sonnet-4-6", 1024, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(req.Body)
	var parsed struct {
		System []struct {
			Type         string            `json:"type"`
			Text         string            `json:"text"`
			CacheControl map[string]string `json:"cache_control"`
		} `json:"system"`
		Tools []struct {
			Name         string            `json:"name"`
			CacheControl map[string]string `json:"cache_control"`
		} `json:"tools"`
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type         string            `json:"type"`
				Text         string            `json:"text"`
				CacheControl map[string]string `json:"cache_control"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("unmarshal anthropic body: %v\n%s", err, string(body))
	}
	if len(parsed.System) != 2 {
		t.Fatalf("system blocks = %d, want 2", len(parsed.System))
	}
	if parsed.System[0].CacheControl["type"] != "ephemeral" {
		t.Fatalf("static system block missing cache_control: %+v", parsed.System[0])
	}
	if len(parsed.System[1].CacheControl) != 0 {
		t.Fatalf("dynamic system block should not be cached: %+v", parsed.System[1])
	}
	if len(parsed.Tools) != 2 || len(parsed.Tools[0].CacheControl) != 0 || parsed.Tools[1].CacheControl["type"] != "ephemeral" {
		t.Fatalf("unexpected tool cache_control: %+v", parsed.Tools)
	}
	if len(parsed.Messages) != 1 || len(parsed.Messages[0].Content) != 1 || parsed.Messages[0].Content[0].CacheControl["type"] != "ephemeral" {
		t.Fatalf("user message missing cache_control: %+v", parsed.Messages)
	}

	// DeepSeek Anthropic-compat: plain string system, no cache_control.
	ds := NewAnthropic("k", "https://api.deepseek.com/anthropic")
	dsReq, err := ds.buildRequest(context.Background(), msgs, tools, "deepseek-chat", 1024, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	dsBody, _ := io.ReadAll(dsReq.Body)
	var dsParsed map[string]json.RawMessage
	if err := json.Unmarshal(dsBody, &dsParsed); err != nil {
		t.Fatal(err)
	}
	var sysStr string
	if err := json.Unmarshal(dsParsed["system"], &sysStr); err != nil {
		t.Fatalf("deepseek system should remain plain string, got %s", string(dsParsed["system"]))
	}
}
