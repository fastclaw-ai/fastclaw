package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOpenAIParseSSEAcceptsDataWithoutSpace(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines []string
	}{
		{
			name: "space",
			lines: []string{
				`data: {"choices":[{"delta":{"content":"hello "}}]}`,
				`data: {"choices":[{"delta":{"content":"world"},"finish_reason":"stop"}]}`,
				`data: {"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2}}`,
				`data: [DONE]`,
			},
		},
		{
			name: "no space",
			lines: []string{
				`data:{"choices":[{"delta":{"content":"hello "}}]}`,
				`data:{"choices":[{"delta":{"content":"world"},"finish_reason":"stop"}]}`,
				`data:{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2}}`,
				`data:[DONE]`,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &OpenAIProvider{}
			resp, err := p.parseSSE(strings.NewReader(strings.Join(tc.lines, "\n")))
			if err != nil {
				t.Fatalf("parseSSE: %v", err)
			}
			if resp.Content != "hello world" {
				t.Fatalf("content = %q, want %q", resp.Content, "hello world")
			}
			if resp.Usage.InputTokens != 7 || resp.Usage.OutputTokens != 2 {
				t.Fatalf("usage = %+v, want input=7 output=2", resp.Usage)
			}
		})
	}
}

func TestOpenAIChatAcceptsSSEDataWithoutSpace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data:{\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
		fmt.Fprint(w, "data:[DONE]\n\n")
	}))
	defer srv.Close()

	p := NewOpenAI("test-key", srv.URL)
	resp, err := p.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}, nil, "test-model", 123, 0)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Content != "ok" {
		t.Fatalf("content = %q, want ok", resp.Content)
	}
}
