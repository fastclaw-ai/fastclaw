package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestResponsesRouting(t *testing.T) {
	for _, tc := range []struct {
		api, model string
		want       bool
	}{
		{"openai-completions", "gpt-6.3-astra", true},
		{"openai-chat", "gpt-6-luna", true},
		{"", "GPT-6.2-Sol", true},
		{"openai-chat", "openai/gpt-6.3-astra", true},
		{ResponsesAPI, "my-deployment", true},
		{"openai-chat", "gpt-5.4-mini", false},
		{"openai-chat", "gpt-60", false},
		{"openai-completions", "custom/gpt-6.3-astra", false},
		{"anthropic-messages", "gpt-6.3-astra", false},
	} {
		if got := UsesResponses(tc.api, tc.model); got != tc.want {
			t.Errorf("%s %s: got %v", tc.api, tc.model, got)
		}
	}
}

func TestResponsesToolRoundTrip(t *testing.T) {
	const model = "byok-openai/gpt-6.3-astra"
	const reasoning = `{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"opaque"}`
	const call = `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"weather","arguments":"{\"city\":\"Shanghai\"}","status":"completed"}`
	requests := make(chan map[string]any, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer fake" {
			t.Errorf("wrong URL/auth: %s", r.URL)
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		requests <- req
		w.Header().Set("Content-Type", "text/event-stream")
		if len(req["input"].([]any)) == 2 {
			fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":%s}\n\n", reasoning)
			fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"output_index\":1,\"item\":%s}\n\n", call)
			fmt.Fprintf(w, `data: {"type":"response.completed","response":{"status":"completed","output":[%s,%s],"usage":{"input_tokens":20,"input_tokens_details":{"cached_tokens":7},"output_tokens":9}}}

`, reasoning, call)
			return
		}
		fmt.Fprint(w, `event: response.output_text.delta
data: {"type":"response.output_text.delta","output_index":0,"delta":"晴"}

data: {"type":"response.output_text.delta","output_index":0,"delta":"天"}

data: {"type":"response.completed","response":{"status":"completed","output":[{"type":"message","phase":"final_answer","content":[{"type":"output_text","text":"晴天"}]}]}}

`)
	}))
	defer srv.Close()
	p := NewProvider("fake", srv.URL+"/v1/", "openai-completions")
	msgs := []Message{{Role: "system", Content: "Help."}, {Role: "user", ContentParts: []ContentPart{{Type: "text", Text: "Weather?"}, {Type: "image_url", ImageURL: &ImageURL{URL: "https://example.com/photo", Detail: "low"}}}}}
	tools := []Tool{{Type: "function", Function: ToolFunction{Name: "weather", Parameters: map[string]any{"type": "object"}}}}
	sr, err := p.ChatStream(context.Background(), msgs, tools, model, 4096, 0.7)
	if err != nil {
		t.Fatal(err)
	}
	done, ok := sr.Next()
	if !ok || !done.Done || len(done.ToolCalls) != 1 || done.ToolCalls[0].ID != "call_1" || done.ToolCalls[0].Function.Arguments != `{"city":"Shanghai"}` {
		t.Fatalf("tool result: %+v", done)
	}
	if _, more := sr.Next(); more || sr.Err() != nil {
		t.Fatalf("unexpected stream end: %v", sr.Err())
	}
	if done.Usage != (Usage{InputTokens: 13, CacheReadTokens: 7, OutputTokens: 9}) {
		t.Fatal(done.Usage)
	}
	req := <-requests
	if req["model"] != "gpt-6.3-astra" || req["store"] != false || req["stream"] != true || req["max_output_tokens"] != float64(4096) {
		t.Fatal(req)
	}
	for _, key := range []string{"temperature", "messages", "max_tokens", "max_completion_tokens", "stream_options"} {
		if _, ok := req[key]; ok {
			t.Errorf("unexpected %s", key)
		}
	}
	fn := req["tools"].([]any)[0].(map[string]any)
	if fn["name"] != "weather" || fn["strict"] != false || fn["type"] != "function" || fn["parameters"] == nil || req["include"].([]any)[0] != "reasoning.encrypted_content" {
		t.Fatal(req)
	}
	parts := req["input"].([]any)[1].(map[string]any)["content"].([]any)
	if parts[0].(map[string]any)["type"] != "input_text" || parts[1].(map[string]any)["image_url"] != "https://example.com/photo" {
		t.Fatal(parts)
	}
	msgs = append(msgs, Message{Role: "assistant", RawAssistant: done.RawAssistant, ToolCalls: done.ToolCalls}, Message{Role: "tool", ToolCallID: "call_1", Content: "sunny"})
	result, err := p.Chat(context.Background(), msgs, tools, model, 4096, 0.7)
	if err != nil || result.Content != "晴天" {
		t.Fatalf("%+v %v", result, err)
	}
	input := (<-requests)["input"].([]any)
	if len(input) != 5 || input[2].(map[string]any)["encrypted_content"] != "opaque" || input[3].(map[string]any)["type"] != "function_call" || input[3].(map[string]any)["call_id"] != "call_1" || input[4].(map[string]any)["type"] != "function_call_output" || input[4].(map[string]any)["call_id"] != "call_1" || input[4].(map[string]any)["output"] != "sunny" {
		t.Fatal(input)
	}
	if input := responsesInput(msgs[:3], model); len(input) != 2 {
		t.Fatalf("orphaned call replayed: %v", input)
	}
	if input := responsesInput(msgs, "another/model"); len(input) != 4 {
		t.Fatalf("reasoning leaked to another model: %v", input)
	}
}

func TestResponsesStreamTermination(t *testing.T) {
	for _, tc := range []struct{ name, data, want string }{
		{"disconnect", `data: {"type":"response.output_item.done","item":{"type":"function_call","call_id":"a","name":"run","arguments":"{}"}}`, "EOF"},
		{"failed", `data: {"type":"response.failed","response":{"error":{"message":"failed upstream"}}}`, "failed upstream"},
		{"error", `data: {"type":"error","message":"bad model"}`, "bad model"},
		{"invalid", `data: {"type":"response.completed","response":{"output":[{"type":"function_call","call_id":"a","name":"run","arguments":"{"}]}}`, "invalid"},
		{"truncated", `data: {"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"function_call","call_id":"a","name":"run","arguments":"{"}]}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var last StreamChunk
			err := readResponses(strings.NewReader(tc.data), "test", func(c StreamChunk) error { last = c; return nil })
			if len(last.ToolCalls) > 0 {
				t.Fatal("partial tool call")
			}
			if tc.want == "" {
				if err != nil || !last.Done || !last.Truncated {
					t.Fatalf("%+v %v", last, err)
				}
			} else if last.Done || err == nil || !strings.Contains(err.Error(), tc.want) || (tc.want == "EOF" && !errors.Is(err, io.ErrUnexpectedEOF)) {
				t.Fatalf("%+v %v", last, err)
			}
		})
	}
}
