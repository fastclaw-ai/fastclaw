package setup

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/fastclaw-ai/fastclaw/internal/agent"
	"github.com/fastclaw-ai/fastclaw/internal/bus"
	"github.com/fastclaw-ai/fastclaw/internal/config"
	"github.com/fastclaw-ai/fastclaw/internal/provider"
)

type rollCallProvider struct {
	t          *testing.T
	id         string
	mu         sync.Mutex
	groupCalls int
}

func (p *rollCallProvider) answer(messages []provider.Message) string {
	var system strings.Builder
	for _, m := range messages {
		if m.Role == "system" {
			system.WriteString(m.Content)
		}
	}
	sys := system.String()
	if !strings.Contains(sys, "currentBot") {
		return "private reply"
	}
	for _, m := range messages {
		if strings.Contains(m.Content, "DIRECT_SECRET") {
			p.t.Error("private history leaked into group")
		}
	}
	if p.id == "a" && strings.Contains(sys, "Acting Lead Coordinator") {
		return `<agc-plan targets="@all" order="sequential" />`
	}
	if p.id == "b" && !strings.Contains(sys, "1 — A") {
		p.t.Error("real Agent did not receive previous member's answer")
	}
	p.mu.Lock()
	p.groupCalls++
	p.mu.Unlock()
	if p.id == "a" {
		return "1 — A"
	}
	return "2 — B"
}

func (p *rollCallProvider) Chat(_ context.Context, messages []provider.Message, _ []provider.Tool, _ string, _ int, _ float64) (*provider.Response, error) {
	return &provider.Response{Content: p.answer(messages)}, nil
}

func (p *rollCallProvider) ChatStream(_ context.Context, messages []provider.Message, _ []provider.Tool, _ string, _ int, _ float64) (*provider.StreamReader, error) {
	chunks := make(chan provider.StreamChunk, 1)
	chunks <- provider.StreamChunk{Content: p.answer(messages), Done: true}
	close(chunks)
	return provider.NewStreamReader(chunks), nil
}

func TestTeamRollCallThroughRealAgentExecutionAndSessionHistory(t *testing.T) {
	s := &Server{}
	var members []resolvedTeamMember
	for _, id := range []string{"a", "b"} {
		p := &rollCallProvider{t: t, id: id}
		a := agent.NewAgent(config.ResolvedAgent{ID: id, Home: t.TempDir(), Model: "test/" + id, MaxTokens: 512, MaxToolIterations: 2}, p, bus.New(), t.TempDir())
		a.HandleWebChatStream(context.Background(), "private-"+id, "", "user", "DIRECT_SECRET", nil, nil, nil)
		members = append(members, resolvedTeamMember{AgentID: id, Name: strings.ToUpper(id), SessionID: "topic-agent-" + id, Handle: a})
	}
	run, ctx := testRun("topic")
	run.snapshot.Messages = []teamRunMessage{{ID: "topic-turn-user", Role: "user", Content: "报个数", GroupTurnID: run.snapshot.TurnID}}
	req := teamChatRequest{TeamID: "group", SessionID: "topic", Name: "Team", Message: "报个数", Params: map[string]any{"__fastclawGroupTurnId": run.snapshot.TurnID}}
	s.executeTeamRun(httptest.NewRequest("POST", "/", nil).WithContext(ctx), req, members, "user", run)
	snapshot := run.read()
	if snapshot.Status != "completed" {
		t.Fatalf("execution failed: %s", teamJSON(snapshot))
	}
	public := teamJSON(snapshot.Messages)
	if strings.Contains(public, "<agc-plan") {
		t.Fatalf("silent <agc-plan> tag leaked to messages: %s", public)
	}
	for i, m := range members {
		if !strings.Contains(public, fmt.Sprintf("%d — %s", i+1, m.Name)) {
			t.Fatalf("missing actual member response: %s", public)
		}
		if len(m.Handle.WebChatHistory(m.SessionID)) < 2 {
			t.Fatal("Agent session did not persist user and answer")
		}
	}
}
