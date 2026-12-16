package agent

import (
	"testing"

	"github.com/fastclaw-ai/fastclaw/internal/provider"
	"github.com/fastclaw-ai/fastclaw/internal/session"
)

func TestCutOffAtOutputLimit(t *testing.T) {
	call := []provider.ToolCall{{ID: "c", Function: provider.FunctionCall{Name: "exec"}}}
	for _, tt := range []struct {
		resp provider.Response
		want bool
	}{
		{provider.Response{Truncated: true, ToolCalls: call}, true},
		{provider.Response{Truncated: true}, true},
		{provider.Response{Truncated: true, Content: "Most of an answer"}, false},
		{provider.Response{ToolCalls: call}, false},
	} {
		if got := cutOffAtOutputLimit(&tt.resp); got != tt.want {
			t.Errorf("%+v: %v, want %v", tt.resp, got, tt.want)
		}
	}
}

// A turn that ends without an answer leaves its reason in the conversation.
func TestRecordTurnFailure(t *testing.T) {
	a := &Agent{sessions: session.NewManager(t.TempDir())}
	sess := a.sessions.Get("web", "", "s-1", "")
	a.recordTurnFailure(sess, "the model's reply was cut off")
	msgs := a.sessions.Get("web", "", "s-1", "").GetMessages()
	if len(msgs) != 1 || msgs[0].Role != "assistant" || msgs[0].Content != "the model's reply was cut off" || msgs[0].Metadata["error"] != true {
		t.Fatalf("saved = %+v", msgs)
	}
}

func TestWithoutTurnErrorMessages(t *testing.T) {
	msgs := []provider.Message{
		{Role: "user", Content: "first"},
		{Role: "assistant", Content: "real answer"},
		{Role: "user", Content: "cron 1"},
		{Role: "assistant", Content: "Sorry, I hit an error while processing this: API error 400", Metadata: map[string]any{"error": true}},
		{Role: "user", Content: "cron 2"},
		{Role: "assistant", Content: "the model's reply was cut off", Metadata: map[string]any{"error": true}},
		{Role: "user", Content: "cron 3"},
		// Model-parroted or legacy error message without Metadata["error"].
		{Role: "assistant", Content: "Sorry, I hit an error while processing this: API error 400: toolu_123"},
		// Assistant message with tool calls is never dropped even if content matches.
		{Role: "assistant", Content: "Sorry, I hit an error while processing this:", ToolCalls: []provider.ToolCall{{ID: "c1"}}},
		{Role: "tool", ToolCallID: "c1", Content: "ok"},
		{Role: "user", Content: "now"},
	}

	got := withoutTurnErrorMessages(msgs)
	if len(got) != 8 {
		t.Fatalf("len = %d, want 8: %+v", len(got), got)
	}
	for _, m := range got {
		if m.Metadata["error"] == true {
			t.Errorf("error-flagged message leaked to LLM: %+v", m)
		}
		if m.Role == "assistant" && len(m.ToolCalls) == 0 && m.Content != "real answer" {
			t.Errorf("unexpected assistant message survived: %+v", m)
		}
	}
	// Original slice must not be mutated.
	if len(msgs) != 11 {
		t.Fatalf("input mutated: len = %d", len(msgs))
	}
}
