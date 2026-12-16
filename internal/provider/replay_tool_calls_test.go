package provider

import (
	"encoding/json"
	"strings"
	"testing"
)

// Reproduces the cross-provider replay bug behind:
//
//	unexpected tool_use_id found in tool_result blocks: toolu_018F5maNIA6lcVVsCW8ekZPi.
//	Each tool_result block must have a corresponding tool_use block in the previous message.
//
// An earlier turn on AnthropicProvider with extended thinking stored the
// thinking content block `{"type":"thinking",...}` in RawAssistant alongside
// ToolCalls. When the session later ran through an OpenAI-compatible relay in
// front of Claude, replayAssistant stamped `"role":"assistant"` onto the
// thinking block and emitted it verbatim — dropping tool_calls while the
// following role:"tool" message still went out.
func TestToAPIMessagesRebuildsAnthropicThinkingRawAssistantWithToolCalls(t *testing.T) {
	const callID = "toolu_018F5maNIA6lcVVsCW8ekZPi"
	history := []Message{
		{Role: "user", Content: "check schedule"},
		{
			Role:     "assistant",
			Content:  "Checking now.",
			Thinking: "Let me inspect the cron list first.",
			ToolCalls: []ToolCall{{
				ID:   callID,
				Type: "function",
				Function: FunctionCall{
					Name:      "list_cron",
					Arguments: "",
				},
			}},
			RawAssistant: json.RawMessage(`{"type":"thinking","thinking":"Let me inspect the cron list first.","signature":"sig_abc"}`),
		},
		{Role: "tool", ToolCallID: callID, Name: "list_cron", Content: "ok"},
		{Role: "user", Content: "最近咋没给我推送消息了"},
	}

	wire := toAPIMessages(history, "claude-opus-4-6")
	if len(wire) != 4 {
		t.Fatalf("wire len = %d, want 4: %s", len(wire), wire)
	}
	if strings.Contains(string(wire[1]), `"type":"thinking"`) {
		t.Fatalf("Anthropic thinking block leaked onto OpenAI wire: %s", wire[1])
	}

	var asst apiMessage
	if err := json.Unmarshal(wire[1], &asst); err != nil {
		t.Fatalf("unmarshal assistant: %v (%s)", err, wire[1])
	}
	if asst.Role != "assistant" {
		t.Errorf("role = %q, want assistant", asst.Role)
	}
	if string(asst.Content) != `"Checking now."` {
		t.Errorf("content = %s, want %q", asst.Content, "Checking now.")
	}
	if asst.ReasoningContent != "Let me inspect the cron list first." {
		t.Errorf("reasoning_content = %q, want preserved thinking", asst.ReasoningContent)
	}
	if len(asst.ToolCalls) != 1 || asst.ToolCalls[0].ID != callID {
		t.Fatalf("tool_calls = %+v, want [%s]", asst.ToolCalls, callID)
	}
	if asst.ToolCalls[0].Type != "function" {
		t.Errorf("tool_calls[0].type = %q, want function", asst.ToolCalls[0].Type)
	}
	if asst.ToolCalls[0].Function.Arguments != "{}" {
		t.Errorf("tool_calls[0].arguments = %q, want {}", asst.ToolCalls[0].Function.Arguments)
	}
}

func TestToAPIMessagesRebuildsAnthropicThinkingRawAssistantTextOnly(t *testing.T) {
	history := []Message{
		{Role: "user", Content: "hi"},
		{
			Role:         "assistant",
			Content:      "Hello there!",
			Thinking:     "Greet briefly.",
			RawAssistant: json.RawMessage(`{"type":"thinking","thinking":"Greet briefly.","signature":"sig_1"}`),
		},
		{Role: "user", Content: "next"},
	}

	wire := toAPIMessages(history, "claude-sonnet")
	if strings.Contains(string(wire[1]), `"type":"thinking"`) {
		t.Fatalf("Anthropic thinking block leaked onto OpenAI wire: %s", wire[1])
	}
	var asst apiMessage
	if err := json.Unmarshal(wire[1], &asst); err != nil {
		t.Fatalf("unmarshal assistant: %v", err)
	}
	if string(asst.Content) != `"Hello there!"` {
		t.Errorf("content = %s, want %q", asst.Content, "Hello there!")
	}
	if asst.ReasoningContent != "Greet briefly." {
		t.Errorf("reasoning_content = %q, want %q", asst.ReasoningContent, "Greet briefly.")
	}
}

func TestToAPIMessagesRebuildsRawAssistantMissingToolCalls(t *testing.T) {
	history := []Message{
		{Role: "user", Content: "run it"},
		{
			Role: "assistant",
			ToolCalls: []ToolCall{{
				ID:       "toolu_missing_from_raw",
				Type:     "",
				Function: FunctionCall{Name: "exec", Arguments: ""},
			}},
			// Cached RawAssistant from an older build omitted tool_calls.
			RawAssistant: json.RawMessage(`{"role":"assistant","content":""}`),
		},
		{Role: "tool", ToolCallID: "toolu_missing_from_raw", Content: "done"},
	}

	wire := toAPIMessages(history, "claude-sonnet")
	if len(wire) != 3 {
		t.Fatalf("wire len = %d, want 3", len(wire))
	}
	var asst apiMessage
	if err := json.Unmarshal(wire[1], &asst); err != nil {
		t.Fatalf("unmarshal assistant: %v", err)
	}
	if len(asst.ToolCalls) != 1 || asst.ToolCalls[0].ID != "toolu_missing_from_raw" {
		t.Fatalf("rebuilt tool_calls = %+v, want toolu_missing_from_raw", asst.ToolCalls)
	}
	if asst.ToolCalls[0].Type != "function" || asst.ToolCalls[0].Function.Arguments != "{}" {
		t.Errorf("normalized tool call = %+v, want type=function args={}", asst.ToolCalls[0])
	}
}

func TestToAPIMessagesNormalizesLegacyRawAssistantToolCalls(t *testing.T) {
	history := []Message{
		{Role: "user", Content: "ping"},
		{
			Role:         "assistant",
			Content:      "checking",
			RawAssistant: json.RawMessage(`{"role":"assistant","content":"checking","tool_calls":[{"id":"toolu_empty_type","type":"","function":{"name":"ping","arguments":""}}]}`),
		},
		{Role: "tool", ToolCallID: "toolu_empty_type", Content: "pong"},
	}

	wire := toAPIMessages(history, "claude-sonnet")
	var asst apiMessage
	if err := json.Unmarshal(wire[1], &asst); err != nil {
		t.Fatalf("unmarshal assistant: %v", err)
	}
	if len(asst.ToolCalls) != 1 || asst.ToolCalls[0].ID != "toolu_empty_type" {
		t.Fatalf("tool_calls = %+v", asst.ToolCalls)
	}
	if asst.ToolCalls[0].Type != "function" || asst.ToolCalls[0].Function.Arguments != "{}" {
		t.Errorf("tool_call not normalized: %+v", asst.ToolCalls[0])
	}
}

// Legacy sessions that stored tool_calls only inside RawAssistant (with empty
// Message.ToolCalls) must emit tool_use blocks in toAnthropicMessages whenever
// findOrphanToolCalls keeps their following tool messages.
func TestToAnthropicMessagesReplaysLegacyRawAssistantToolCalls(t *testing.T) {
	history := []Message{
		{Role: "user", Content: "lookup"},
		{
			Role:         "assistant",
			Content:      "Let me look.",
			RawAssistant: json.RawMessage(`{"role":"assistant","content":"Let me look.","tool_calls":[{"id":"toolu_legacy_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"test\"}"}}]}`),
		},
		{Role: "tool", ToolCallID: "toolu_legacy_1", Content: "found"},
		{Role: "user", Content: "thanks"},
	}

	_, out := toAnthropicMessages(history)
	if len(out) != 4 {
		t.Fatalf("anthropic len = %d, want 4: %+v", len(out), out)
	}
	if !strings.Contains(string(out[1].Content), `"type":"tool_use"`) ||
		!strings.Contains(string(out[1].Content), `"id":"toolu_legacy_1"`) {
		t.Fatalf("assistant missing tool_use block: %s", out[1].Content)
	}
	if !strings.Contains(string(out[2].Content), `"type":"tool_result"`) ||
		!strings.Contains(string(out[2].Content), `"tool_use_id":"toolu_legacy_1"`) {
		t.Fatalf("tool_result missing: %s", out[2].Content)
	}
}
