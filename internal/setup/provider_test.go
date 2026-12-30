package setup

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestRunProviderTestRetriesMaxCompletionTokens(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := atomic.AddInt32(&calls, 1)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if call == 1 {
			if _, ok := body["max_tokens"]; !ok {
				t.Fatalf("first request missing max_tokens: %#v", body)
			}
			http.Error(w, `{"error":{"message":"Unsupported parameter: 'max_tokens' is not supported with this model. Use 'max_completion_tokens' instead."}}`, http.StatusBadRequest)
			return
		}
		if _, ok := body["max_completion_tokens"]; !ok {
			t.Fatalf("retry missing max_completion_tokens: %#v", body)
		}
		if _, ok := body["max_tokens"]; ok {
			t.Fatalf("retry still sent max_tokens: %#v", body)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"chatcmpl-test","choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer srv.Close()

	got := runProviderTest(context.Background(), testProviderRequest{
		APIBase: srv.URL,
		APIKey:  "test-key",
		Model:   "gpt-5.5",
		APIType: "openai-chat",
	})
	if ok, _ := got["ok"].(bool); !ok {
		t.Fatalf("runProviderTest ok = false, got %#v", got)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
}

func TestResponsesProviderTestRequiresToolCall(t *testing.T) {
	for _, tc := range []struct {
		api, model string
		tool       bool
	}{
		{"openai-chat", "gpt-6.3-astra", true},
		{"openai-responses", "custom/deployment", true},
		{"openai-responses", "text-only", false},
	} {
		t.Run(tc.model, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req map[string]any
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				if r.URL.Path != "/v1/responses" || req["model"] != tc.model || req["tools"] == nil || r.Header.Get("api-key") != "test-key" {
					t.Errorf("bad probe: %s %+v", r.URL, req)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				item := `{"type":"message","content":[{"type":"output_text","text":"OK"}]}`
				if tc.tool {
					item = `{"type":"function_call","call_id":"test","name":"connection_test","arguments":"{}"}`
				}
				fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":%s}\n\n", item)
				fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
			}))
			defer srv.Close()
			got := runProviderTest(context.Background(), testProviderRequest{APIBase: srv.URL, APIKey: "test-key", Model: tc.model, APIType: tc.api, AuthType: "api-key"})
			if got["ok"] != tc.tool {
				t.Fatalf("probe result: %v", got)
			}
		})
	}
}
