package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/fastclaw-ai/fastclaw/internal/bus"
	"github.com/fastclaw-ai/fastclaw/internal/config"
	"github.com/fastclaw-ai/fastclaw/internal/provider"
)

type scriptedStreamProvider struct {
	mu       sync.Mutex
	calls    int
	seenMsgs [][]provider.Message
	seenTool []int
	script   []provider.StreamChunk
}

func (p *scriptedStreamProvider) Chat(context.Context, []provider.Message, []provider.Tool, string, int, float64) (*provider.Response, error) {
	return nil, fmt.Errorf("unexpected nonstreaming request")
}

func (p *scriptedStreamProvider) ChatStream(_ context.Context, msgs []provider.Message, tools []provider.Tool, _ string, _ int, _ float64) (*provider.StreamReader, error) {
	p.mu.Lock()
	idx := p.calls
	p.calls++
	cp := append([]provider.Message(nil), msgs...)
	p.seenMsgs = append(p.seenMsgs, cp)
	p.seenTool = append(p.seenTool, len(tools))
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

// Reproduces the screenshot incident: the model emits a progress-only line
// ("Now building the frames.") with no tool call. Instead of ending the turn
// prematurely, HandleMessage nudges it and continues in the same turn.
func TestHandleMessageAutoContinuesUnfinishedHandoff(t *testing.T) {
	p := &scriptedStreamProvider{
		script: []provider.StreamChunk{
			{Content: "Palette picked.\n\nNow building the frames.", Done: true},
			{
				ToolCalls: []provider.ToolCall{{
					ID:   "tc_1",
					Type: "function",
					Function: provider.FunctionCall{
						Name:      "exec",
						Arguments: `{"command":"echo rendered"}`,
					},
				}},
				Done: true,
			},
			{Content: "All finished: [video](/workspace/out.mp4)", Done: true},
		},
	}

	a := NewAgent(config.ResolvedAgent{ID: "video", Home: t.TempDir(), Model: "test", MaxTokens: 1024}, p, bus.New(), t.TempDir())
	reply := a.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "web", AccountID: "bot", ChatID: "h1", UserID: "u1", Text: "render a video",
	})

	if p.calls != 3 {
		t.Fatalf("calls = %d, want 3 (handoff nudge -> exec -> final)", p.calls)
	}
	if !strings.Contains(reply, "/workspace/out.mp4") {
		t.Fatalf("reply = %q, expected final deliverable", reply)
	}
	// Verify the nudge system message was passed into call #2.
	foundNudge := false
	for _, m := range p.seenMsgs[1] {
		if m.Role == "system" && strings.Contains(m.Content, "progress update without calling any tool") {
			foundNudge = true
			break
		}
	}
	if !foundNudge {
		t.Fatal("expected unfinished-handoff nudge system message on retry")
	}
}

// A model that refuses to call tools even after nudges still terminates
// cleanly after maxUnfinishedHandoffRetries instead of looping forever.
func TestHandleMessageUnfinishedHandoffCapsRetries(t *testing.T) {
	p := &scriptedStreamProvider{
		script: []provider.StreamChunk{
			{Content: "现在开始渲染。给我几分钟。", Done: true},
			{Content: "正在渲染，请稍等。", Done: true},
			{Content: "马上就好，给我几分钟。", Done: true},
		},
	}

	a := NewAgent(config.ResolvedAgent{ID: "video", Home: t.TempDir(), Model: "test", MaxTokens: 1024}, p, bus.New(), t.TempDir())
	_ = a.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "web", AccountID: "bot", ChatID: "h2", UserID: "u1", Text: "做完了吗",
	})

	if p.calls != maxUnfinishedHandoffRetries+1 {
		t.Fatalf("calls = %d, want %d", p.calls, maxUnfinishedHandoffRetries+1)
	}
}

// Reproduces Alpine environment setup: two consecutive non-zero shell commands
// (e.g. probing python3 + apt-get) must NOT strip all tools before the agent
// runs the third command that succeeds.
func TestHandleMessageExecToleratesTwoSetupFailures(t *testing.T) {
	p := &scriptedStreamProvider{
		script: []provider.StreamChunk{
			{
				ToolCalls: []provider.ToolCall{{
					ID: "tc_1", Type: "function",
					Function: provider.FunctionCall{Name: "exec", Arguments: `{"command":"exit 127"}`},
				}},
				Done: true,
			},
			{
				ToolCalls: []provider.ToolCall{{
					ID: "tc_2", Type: "function",
					Function: provider.FunctionCall{Name: "exec", Arguments: `{"command":"exit 1"}`},
				}},
				Done: true,
			},
			{
				ToolCalls: []provider.ToolCall{{
					ID: "tc_3", Type: "function",
					Function: provider.FunctionCall{Name: "exec", Arguments: `{"command":"echo ok"}`},
				}},
				Done: true,
			},
			{Content: "Rendered successfully.", Done: true},
		},
	}

	a := NewAgent(config.ResolvedAgent{ID: "alpine", Home: t.TempDir(), Model: "test", MaxTokens: 1024}, p, bus.New(), t.TempDir())
	// Register a deterministic local test exec so this test runs cleanly without spawning external tools.
	a.registry.Register("exec", "test exec", map[string]any{"type": "object"}, func(_ context.Context, raw json.RawMessage) (string, error) {
		var args struct {
			Command string `json:"command"`
		}
		_ = json.Unmarshal(raw, &args)
		if strings.HasPrefix(args.Command, "exit ") {
			return "command failed", fmt.Errorf("%s", args.Command)
		}
		return "ok", nil
	})

	reply := a.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "web", AccountID: "bot", ChatID: "h3", UserID: "u1", Text: "setup and run",
	})

	if p.calls != 4 {
		t.Fatalf("calls = %d, want 4", p.calls)
	}
	if p.seenTool[2] == 0 {
		t.Fatal("tools were stripped after only 2 exec failures — 3rd call had 0 tools")
	}
	if reply != "Rendered successfully." {
		t.Fatalf("reply = %q, want %q", reply, "Rendered successfully.")
	}
}
