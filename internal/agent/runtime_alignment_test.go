package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fastclaw-ai/fastclaw/internal/bus"
	"github.com/fastclaw-ai/fastclaw/internal/config"
	"github.com/fastclaw-ai/fastclaw/internal/provider"
)

type ctxCheckingSummarizer struct {
	mu         sync.Mutex
	gotNilCtx  bool
	gotPrompts []string
}

func (c *ctxCheckingSummarizer) Chat(ctx context.Context, msgs []provider.Message, _ []provider.Tool, _ string, _ int, _ float64) (*provider.Response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx == nil {
		c.gotNilCtx = true
		return nil, errors.New("net/http: nil Context")
	}
	if len(msgs) >= 2 {
		c.gotPrompts = append(c.gotPrompts, msgs[1].Content)
	}
	return &provider.Response{Content: "## Goal\nFinish migration\n## Progress\n### Done\n- [x] Step 1"}, nil
}

func (c *ctxCheckingSummarizer) ChatStream(context.Context, []provider.Message, []provider.Tool, string, int, float64) (*provider.StreamReader, error) {
	return nil, errors.New("unused")
}

// Regression test for the production nil-ctx bug in compaction.go where
// prov.Chat(nil, ...) always failed in net/http with "net/http: nil Context".
func TestCompactMessagesPassesNonNilContextAndTracksFiles(t *testing.T) {
	var msgs []provider.Message
	// Prior summary to verify incremental update mode.
	msgs = append(msgs, provider.Message{
		Role:    "user",
		Content: "[Conversation Summary]\n## Goal\nOld goal",
	})
	msgs = append(msgs,
		provider.Message{
			Role: "assistant",
			ToolCalls: []provider.ToolCall{
				{ID: "t1", Type: "function", Function: provider.FunctionCall{Name: "read_file", Arguments: `{"path":"README.md"}`}},
				{ID: "t2", Type: "function", Function: provider.FunctionCall{Name: "edit_file", Arguments: `{"path":"main.go"}`}},
			},
		},
		provider.Message{Role: "tool", ToolCallID: "t1", Name: "read_file", Content: "readme body"},
		provider.Message{Role: "tool", ToolCallID: "t2", Name: "edit_file", Content: "ok"},
	)
	for i := 0; i < PruneTurnAge+4; i++ {
		msgs = append(msgs,
			provider.Message{Role: "user", Content: fmt.Sprintf("turn %d", i)},
			provider.Message{Role: "assistant", Content: fmt.Sprintf("reply %d", i)},
		)
	}

	prov := &ctxCheckingSummarizer{}
	res, err := CompactMessagesWithContext(context.Background(), msgs, t.TempDir(), prov, "test-model", CompactOptions{Force: true})
	if err != nil {
		t.Fatalf("CompactMessagesWithContext: %v", err)
	}
	if prov.gotNilCtx {
		t.Fatal("compaction passed nil context to Provider.Chat")
	}
	if !res.Pruned || len(res.Messages) >= len(msgs) {
		t.Fatalf("expected compacted history, before=%d after=%d pruned=%v", len(msgs), len(res.Messages), res.Pruned)
	}
	if len(prov.gotPrompts) == 0 || !strings.Contains(prov.gotPrompts[0], "<previous-summary>") {
		t.Fatalf("expected incremental previous-summary prompt, got: %v", prov.gotPrompts)
	}
	summary := res.Messages[0].Content
	if !strings.Contains(summary, "<read-files>\nREADME.md\n</read-files>") {
		t.Fatalf("summary missing tracked read-files:\n%s", summary)
	}
	if !strings.Contains(summary, "<modified-files>\nmain.go\n</modified-files>") {
		t.Fatalf("summary missing tracked modified-files:\n%s", summary)
	}
}

type overflowRecoveryProvider struct {
	mu           sync.Mutex
	streamCalls  int
	summaryCalls int
}

func (p *overflowRecoveryProvider) Chat(ctx context.Context, _ []provider.Message, _ []provider.Tool, _ string, _ int, _ float64) (*provider.Response, error) {
	p.mu.Lock()
	p.summaryCalls++
	p.mu.Unlock()
	if ctx == nil {
		return nil, errors.New("nil ctx")
	}
	return &provider.Response{Content: "## Goal\nRecover from overflow"}, nil
}

func (p *overflowRecoveryProvider) ChatStream(_ context.Context, _ []provider.Message, _ []provider.Tool, _ string, _ int, _ float64) (*provider.StreamReader, error) {
	p.mu.Lock()
	p.streamCalls++
	call := p.streamCalls
	p.mu.Unlock()

	if call == 1 {
		return nil, errors.New("API error 400: prompt is too long: 210000 tokens > 200000 maximum")
	}
	ch := make(chan provider.StreamChunk, 1)
	ch <- provider.StreamChunk{Content: "Recovered after compaction!", Done: true}
	close(ch)
	return provider.NewStreamReader(ch), nil
}

func TestHandleMessageOverflowAutoCompactsAndRetries(t *testing.T) {
	p := &overflowRecoveryProvider{}
	a := NewAgent(config.ResolvedAgent{ID: "ov", Home: t.TempDir(), Model: "test", MaxTokens: 1024}, p, bus.New(), t.TempDir())

	// Seed history so forced compaction has older turns to summarize.
	sess := a.sessions.Get("web", "bot", "ov1", "")
	for i := 0; i < 6; i++ {
		sess.Append(provider.Message{Role: "user", Content: fmt.Sprintf("old msg %d %s", i, strings.Repeat("x", 400))})
		sess.Append(provider.Message{Role: "assistant", Content: fmt.Sprintf("old reply %d", i)})
	}

	reply := a.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "web", AccountID: "bot", ChatID: "ov1", UserID: "u1", Text: "continue",
	})
	if reply != "Recovered after compaction!" {
		t.Fatalf("reply = %q, want recovered reply", reply)
	}
	if p.streamCalls != 2 {
		t.Fatalf("streamCalls = %d, want 2 (1 overflow + 1 recovered retry)", p.streamCalls)
	}
	if p.summaryCalls != 1 {
		t.Fatalf("summaryCalls = %d, want 1", p.summaryCalls)
	}
}

type toolListRecorderProvider struct {
	mu        sync.Mutex
	calls     int
	seenTools [][]string
	script    []provider.StreamChunk
}

func (p *toolListRecorderProvider) Chat(context.Context, []provider.Message, []provider.Tool, string, int, float64) (*provider.Response, error) {
	return nil, errors.New("unexpected non-streaming Chat call")
}

func (p *toolListRecorderProvider) ChatStream(_ context.Context, _ []provider.Message, tools []provider.Tool, _ string, _ int, _ float64) (*provider.StreamReader, error) {
	p.mu.Lock()
	idx := p.calls
	p.calls++
	names := make([]string, 0, len(tools))
	for _, tl := range tools {
		names = append(names, tl.Function.Name)
	}
	p.seenTools = append(p.seenTools, names)
	var chunk provider.StreamChunk
	if idx < len(p.script) {
		chunk = p.script[idx]
	} else {
		chunk = provider.StreamChunk{Content: "done", Done: true}
	}
	p.mu.Unlock()

	ch := make(chan provider.StreamChunk, 1)
	ch <- chunk
	close(ch)
	return provider.NewStreamReader(ch), nil
}

func TestHandleMessageSingleToolStreakIsolatesOnlyBrokenTool(t *testing.T) {
	p := &toolListRecorderProvider{
		script: []provider.StreamChunk{
			{ToolCalls: []provider.ToolCall{{ID: "1", Type: "function", Function: provider.FunctionCall{Name: "flaky_tool", Arguments: `{"n":1}`}}}, Done: true},
			{ToolCalls: []provider.ToolCall{{ID: "2", Type: "function", Function: provider.FunctionCall{Name: "flaky_tool", Arguments: `{"n":2}`}}}, Done: true},
			{ToolCalls: []provider.ToolCall{{ID: "3", Type: "function", Function: provider.FunctionCall{Name: "flaky_tool", Arguments: `{"n":3}`}}}, Done: true},
			{ToolCalls: []provider.ToolCall{{ID: "4", Type: "function", Function: provider.FunctionCall{Name: "healthy_tool", Arguments: `{}`}}}, Done: true},
			{Content: "Finished using healthy_tool", Done: true},
		},
	}

	a := NewAgent(config.ResolvedAgent{ID: "iso", Home: t.TempDir(), Model: "test", MaxTokens: 1024}, p, bus.New(), t.TempDir())
	a.registry.Register("flaky_tool", "always fails", map[string]any{"type": "object"}, func(context.Context, json.RawMessage) (string, error) {
		return "", errors.New("HTTP 503 service unavailable")
	})
	a.registry.Register("healthy_tool", "always succeeds", map[string]any{"type": "object"}, func(context.Context, json.RawMessage) (string, error) {
		return "healthy result", nil
	})

	reply := a.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "web", AccountID: "bot", ChatID: "iso1", UserID: "u1", Text: "do it",
	})
	if reply != "Finished using healthy_tool" {
		t.Fatalf("reply = %q, want healthy completion", reply)
	}
	if len(p.seenTools) < 4 {
		t.Fatalf("expected at least 4 LLM calls, got %d", len(p.seenTools))
	}
	// On call #4 (after 3 flaky_tool failures), flaky_tool must be disabled
	// while healthy_tool stays available.
	hasFlaky, hasHealthy := false, false
	for _, name := range p.seenTools[3] {
		if name == "flaky_tool" {
			hasFlaky = true
		}
		if name == "healthy_tool" {
			hasHealthy = true
		}
	}
	if hasFlaky {
		t.Fatal("flaky_tool should have been removed after hitting its streak limit")
	}
	if !hasHealthy {
		t.Fatal("healthy_tool should have remained available when only flaky_tool failed")
	}
}

func TestHandleMessageStreamSingleLLMCallNoDoubleBilling(t *testing.T) {
	p := &toolListRecorderProvider{
		script: []provider.StreamChunk{
			{Content: "Streamed once!", Done: true},
		},
	}
	a := NewAgent(config.ResolvedAgent{ID: "stream1", Home: t.TempDir(), Model: "test", MaxTokens: 1024}, p, bus.New(), t.TempDir())

	sr := a.HandleMessageStream(context.Background(), bus.InboundMessage{
		Channel: "acp", AccountID: "bot", ChatID: "s1", UserID: "u1", Text: "hi",
	})
	var got strings.Builder
	for {
		c, ok := sr.Next()
		if !ok {
			break
		}
		got.WriteString(c.Content)
		if c.Done {
			break
		}
	}
	if err := sr.Err(); err != nil {
		t.Fatalf("stream err: %v", err)
	}
	if got.String() != "Streamed once!" {
		t.Fatalf("streamed = %q, want %q", got.String(), "Streamed once!")
	}
	if p.calls != 1 {
		t.Fatalf("LLM calls = %d, want 1 (no Chat + ChatStream double call)", p.calls)
	}
}

func TestCapToolResultForToolBiasesShellTailAndReadHead(t *testing.T) {
	dir := t.TempDir()
	big := "HEAD_START_" + strings.Repeat("m", 100<<10) + "_TAIL_ERROR_SUMMARY"

	shellOut := capToolResultForTool("exec", big, dir, "c_shell")
	if !strings.HasSuffix(shellOut, "_TAIL_ERROR_SUMMARY") {
		t.Fatal("shell cap lost tail error")
	}
	// Shell truncation allocates ~52KB to tail vs ~8KB to head.
	markerIdx := strings.Index(shellOut, "[… output truncated:")
	if markerIdx <= 0 || markerIdx > shellResultHeadBytes+256 {
		t.Fatalf("shell head slice too large: markerIdx=%d (limit=%d)", markerIdx, shellResultHeadBytes)
	}

	readOut := capToolResultForTool("read_file", big, dir, "c_read")
	readMarker := strings.Index(readOut, "[… output truncated:")
	if readMarker < readResultHeadBytes-256 {
		t.Fatalf("read_file head slice too small: markerIdx=%d (want ~%d)", readMarker, readResultHeadBytes)
	}
}

func TestEffectiveMaxTokensLiftsLegacyDefaultsForReasoningModels(t *testing.T) {
	a := &Agent{model: "grouter/claude-opus-5-5", maxTokens: 8192}
	if got := a.effectiveMaxTokens(); got != 16384 {
		t.Fatalf("claude-opus-5-5 with legacy 8192 = %d, want 16384", got)
	}

	b := &Agent{model: "grouter/claude-opus-5-5", maxTokens: 32768}
	if got := b.effectiveMaxTokens(); got != 32768 {
		t.Fatalf("claude-opus-5-5 with explicit 32768 = %d, want 32768", got)
	}

	c := &Agent{model: "deepseek/deepseek-chat", maxTokens: 8192}
	if got := c.effectiveMaxTokens(); got != 8192 {
		t.Fatalf("deepseek-chat with 8192 = %d, want 8192 (must not exceed lower-ceiling models)", got)
	}
}

type slowEOFRecoveryProvider struct {
	mu           sync.Mutex
	calls        int
	seenNudge    bool
	seenMaxToks  int
}

func (p *slowEOFRecoveryProvider) Chat(context.Context, []provider.Message, []provider.Tool, string, int, float64) (*provider.Response, error) {
	return nil, errors.New("unused")
}

func (p *slowEOFRecoveryProvider) ChatStream(_ context.Context, msgs []provider.Message, _ []provider.Tool, _ string, maxTokens int, _ float64) (*provider.StreamReader, error) {
	p.mu.Lock()
	p.calls++
	p.seenMaxToks = maxTokens
	hasNudge := false
	for _, m := range msgs {
		if m.Role == "system" && strings.Contains(m.Content, "cut off mid-stream by the upstream gateway") {
			hasNudge = true
			break
		}
	}
	if hasNudge {
		p.seenNudge = true
	}
	p.mu.Unlock()

	if !hasNudge {
		// Simulate slow upstream generation that hits hidden output cap and returns empty EOF.
		time.Sleep(15 * time.Millisecond)
		return nil, fmt.Errorf("read stream: ended before completion: %w", io.ErrUnexpectedEOF)
	}
	ch := make(chan provider.StreamChunk, 1)
	ch <- provider.StreamChunk{Content: "Completed in smaller steps!", Done: true}
	close(ch)
	return provider.NewStreamReader(ch), nil
}

// Reproduces s-1797044213631-g1i4gm: slow premature EOF stops after 2 identical
// retries instead of 6, injects a chunked-work nudge, and completes the turn.
func TestHandleMessageSlowStreamEOFNudgesChunkedRetry(t *testing.T) {
	prevThresh := slowStreamEOFThreshold
	prevBackoff := llmRetryBackoff
	slowStreamEOFThreshold = 10 * time.Millisecond
	llmRetryBackoff = func(int) time.Duration { return time.Millisecond }
	t.Cleanup(func() {
		slowStreamEOFThreshold = prevThresh
		llmRetryBackoff = prevBackoff
	})

	p := &slowEOFRecoveryProvider{}
	a := NewAgent(config.ResolvedAgent{
		ID: "video", Home: t.TempDir(), Model: "grouter/claude-opus-5-5", MaxTokens: 8192,
	}, p, bus.New(), t.TempDir())

	reply := a.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "web", AccountID: "bot", ChatID: "eof1", UserID: "u1", Text: "make promo video",
	})
	if reply != "Completed in smaller steps!" {
		t.Fatalf("reply = %q, want recovered chunked reply", reply)
	}
	if !p.seenNudge {
		t.Fatal("expected premature-EOF chunked-steps nudge on retry")
	}
	if p.calls != maxSlowStreamEOFAttempts+1 {
		t.Fatalf("calls = %d, want %d (2 slow EOFs + 1 nudged success, NOT 6 blind retries)", p.calls, maxSlowStreamEOFAttempts+1)
	}
	if p.seenMaxToks != 16384 {
		t.Fatalf("maxTokens sent to provider = %d, want 16384", p.seenMaxToks)
	}
}
