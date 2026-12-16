package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func drainStream(sr *StreamReader) (string, []ToolCall, bool, error) {
	var text strings.Builder
	var toolCalls []ToolCall
	var done bool
	for {
		c, ok := sr.Next()
		if !ok {
			break
		}
		if c.Content != "" {
			text.WriteString(c.Content)
		}
		if c.Done {
			done = true
			toolCalls = c.ToolCalls
		}
	}
	return text.String(), toolCalls, done, sr.Err()
}

func TestAnthropicStreamPrematureEOFReportsError(t *testing.T) {
	// Emits progress text and starts a tool_use block, then drops EOF before
	// message_stop. Previously this returned err==nil with ToolCalls==nil,
	// turning a mid-stream cut into a normal "completed" turn.
	events := []string{
		`{"type":"message_start","message":{"usage":{"input_tokens":10}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Now building the frames."}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"tu_1","name":"exec"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"python3"}}`,
	}
	p := NewAnthropic("k", sseServer(t, events).URL)
	sr, err := p.ChatStream(context.Background(), []Message{{Role: "user", Content: "go"}}, nil, "m", 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _, done, serr := drainStream(sr)
	if done {
		t.Fatal("premature EOF must not emit Done")
	}
	if !errors.Is(serr, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v, want io.ErrUnexpectedEOF", serr)
	}
}

func TestAnthropicStreamErrorEventReportsError(t *testing.T) {
	events := []string{
		`{"type":"message_start","message":{"usage":{"input_tokens":10}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Working..."}}`,
		`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
	}
	p := NewAnthropic("k", sseServer(t, events).URL)
	sr, err := p.ChatStream(context.Background(), []Message{{Role: "user", Content: "go"}}, nil, "m", 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, serr := drainStream(sr)
	if serr == nil || !strings.Contains(serr.Error(), "overloaded_error") {
		t.Fatalf("err = %v, want overloaded_error", serr)
	}
}

func TestOpenAIStreamPrematureEOFReportsError(t *testing.T) {
	events := []string{
		`{"choices":[{"delta":{"content":"Now building the frames."}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"exec","arguments":"{\"command\":"}}]}}]}`,
	}
	p := NewOpenAI("k", sseServer(t, events).URL)
	sr, err := p.ChatStream(context.Background(), []Message{{Role: "user", Content: "go"}}, nil, "m", 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _, done, serr := drainStream(sr)
	if done {
		t.Fatal("premature EOF must not emit Done")
	}
	if !errors.Is(serr, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v, want io.ErrUnexpectedEOF", serr)
	}
}

func TestOpenAIStreamFlushesToolCallsWhenFinishReasonWithoutDone(t *testing.T) {
	events := []string{
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"exec","arguments":"{\"command\":\"ls\"}"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
	}
	p := NewOpenAI("k", sseServer(t, events).URL)
	sr, err := p.ChatStream(context.Background(), []Message{{Role: "user", Content: "go"}}, nil, "m", 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, tcs, done, serr := drainStream(sr)
	if serr != nil {
		t.Fatalf("unexpected err: %v", serr)
	}
	if !done || len(tcs) != 1 || tcs[0].Function.Name != "exec" {
		t.Fatalf("done=%v tcs=%+v, want 1 exec tool call", done, tcs)
	}
}

func TestStreamIdleTimeoutUnblocksWedgedStream(t *testing.T) {
	prev := streamIdleTimeout
	streamIdleTimeout = 80 * time.Millisecond
	t.Cleanup(func() { streamIdleTimeout = prev })

	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-unblock
	}))
	t.Cleanup(func() {
		close(unblock)
		srv.Close()
	})

	p := NewOpenAI("k", srv.URL)
	sr, err := p.ChatStream(context.Background(), []Message{{Role: "user", Content: "go"}}, nil, "m", 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, serr := drainStream(sr)
	if !errors.Is(serr, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", serr)
	}
}
