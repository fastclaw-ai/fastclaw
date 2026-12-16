package setup

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fastclaw-ai/fastclaw/internal/agent"
	"github.com/fastclaw-ai/fastclaw/internal/store"
)

type scriptedTeamAgent struct {
	AgentHandle
	server  *Server
	id      string
	mu      sync.Mutex
	prompts []string
	reply   func(int, string) (string, bool)
}

func (a *scriptedTeamAgent) WriteSessionAttachments(context.Context, string, string, []agent.Attachment) []string {
	return nil
}

func (a *scriptedTeamAgent) HandleWebChatStream(ctx context.Context, sid, project, uid, text string, images []string, params map[string]any, events chan<- agent.ChatEvent) string {
	prompt := params["__fastclawGroupChat"].(map[string]any)["instruction"].(string)
	a.mu.Lock()
	a.prompts = append(a.prompts, prompt)
	n := len(a.prompts)
	a.mu.Unlock()
	content, failed := a.reply(n, prompt)
	if ctx.Err() != nil {
		return ""
	}
	// Deliberately fragment private & plan delimiters to test fail-closed public output.
	for _, r := range content {
		events <- agent.ChatEvent{Type: "content_delta", Data: map[string]any{"delta": string(r)}}
	}
	kind := "content"
	data := map[string]any{"content": content}
	if failed {
		kind = "error"
		data = map[string]any{"message": "failed"}
	}
	events <- agent.ChatEvent{Type: kind, Data: data}
	events <- agent.ChatEvent{Type: "done"}
	return content
}

func conversationFixture() (*Server, *teamRun, context.Context, []resolvedTeamMember, []*scriptedTeamAgent) {
	s := &Server{}
	run, ctx := testRun("topic")
	run.snapshot.Messages = []teamRunMessage{{ID: "topic-turn-user", Role: "user", Content: "报个数"}}
	run.snapshot.CompleteHistory = true
	var members []resolvedTeamMember
	var agents []*scriptedTeamAgent
	for _, id := range []string{"a", "b", "c"} {
		a := &scriptedTeamAgent{server: s, id: id, reply: func(int, string) (string, bool) { return "done", false }}
		agents = append(agents, a)
		members = append(members, resolvedTeamMember{AgentID: id, Name: strings.ToUpper(id), SessionID: "topic-" + id, Handle: a})
	}
	return s, run, ctx, members, agents
}

func executeFixture(s *Server, run *teamRun, ctx context.Context, members []resolvedTeamMember, message string) {
	s.executeTeamRun(httptest.NewRequest("POST", "/", nil).WithContext(ctx), teamChatRequest{TeamID: "team", SessionID: "topic", Message: message, Name: "Team"}, members, "user", run)
}

func TestTeamRollCallUsesSequentialSharedTranscript(t *testing.T) {
	s, run, ctx, members, agents := conversationFixture()
	agents[0].reply = func(n int, prompt string) (string, bool) {
		if n == 1 {
			if !strings.Contains(prompt, "<agc-plan") {
				t.Errorf("acting leader did not receive <agc-plan> prompt: %s", prompt)
			}
			return `<agc-plan targets="@all" order="sequential" />`, false
		}
		return "NUMBER_1", false
	}
	agents[1].reply = func(_ int, prompt string) (string, bool) {
		if !strings.Contains(prompt, "NUMBER_1") {
			t.Errorf("member B cannot see preceding count: %s", prompt)
		}
		return "NUMBER_2", false
	}
	agents[2].reply = func(_ int, prompt string) (string, bool) {
		if !strings.Contains(prompt, "NUMBER_1") || !strings.Contains(prompt, "NUMBER_2") {
			t.Errorf("member C cannot see preceding counts: %s", prompt)
		}
		return "NUMBER_3", false
	}

	executeFixture(s, run, ctx, members, "报个数")
	snap := run.read()
	if snap.Status != "completed" {
		t.Fatalf("unexpected status: %#v", snap)
	}
	if strings.Contains(teamJSON(snap), "<agc-plan") {
		t.Fatalf("raw <agc-plan> tag leaked to public snapshot: %s", teamJSON(snap))
	}
	var got []string
	for _, m := range snap.Messages {
		if m.Role == "agent" {
			got = append(got, m.AgentID+":"+m.Content)
		}
	}
	want := "a:NUMBER_1|b:NUMBER_2|c:NUMBER_3"
	if strings.Join(got, "|") != want {
		t.Fatalf("replies=%v want=%s", got, want)
	}
}

func TestTeamHandoffReturnsToEarlierSpeaker(t *testing.T) {
	s, run, ctx, members, agents := conversationFixture()
	agents[0].reply = func(n int, prompt string) (string, bool) {
		if n == 1 {
			return "@B check this", false
		}
		if !strings.Contains(prompt, "checked result") {
			t.Error("handoff result absent")
		}
		return "final verified result", false
	}
	agents[1].reply = func(int, string) (string, bool) { return "@A checked result", false }
	executeFixture(s, run, ctx, members, "@A start")
	if len(agents[0].prompts) != 2 || len(agents[1].prompts) != 1 || len(agents[2].prompts) != 0 || run.read().Limited {
		t.Fatalf("handoff did not return: %#v", run.read())
	}
}

func TestTeamPrivateDeliveryIsolationAndHandoff(t *testing.T) {
	s, run, ctx, members, agents := conversationFixture()
	agents[0].reply = func(int, string) (string, bool) { return "public [[private:b]]SECRET_B[[/private]]", false }
	agents[1].reply = func(_ int, prompt string) (string, bool) {
		if !strings.Contains(prompt, "SECRET_B") {
			t.Error("recipient did not receive private body")
		}
		return "private task completed", false
	}
	executeFixture(s, run, ctx, members, "@A start")
	if strings.Contains(teamJSON(run.read()), "SECRET_B") {
		t.Fatal("private body leaked to public snapshot")
	}
	if strings.Contains(teamJSON(run.agcState), "SECRET_B") {
		t.Fatal("private body leaked to AGC room state")
	}
	if len(agents[1].prompts) != 1 || len(agents[2].prompts) != 0 {
		t.Fatalf("private handoff was not routed: b=%d c=%d", len(agents[1].prompts), len(agents[2].prompts))
	}
	observer := buildTeamAGCInstruction("prompt", teamChatRequest{}, members[2], members, run.private, false)
	if strings.Contains(observer, "SECRET_B") {
		t.Fatal("observer saw private body")
	}
}

func TestTeamAGCLeaderFailoverAndBareNameRouting(t *testing.T) {
	t.Run("leader failover", func(t *testing.T) {
		s, run, ctx, members, agents := conversationFixture()
		agents[0].reply = func(int, string) (string, bool) { return "", true }
		agents[1].reply = func(int, string) (string, bool) { return "B took over cleanly", false }
		executeFixture(s, run, ctx, members, "帮我看下这个方案")
		snap := run.read()
		if snap.Status != "completed" {
			t.Fatalf("leader failover failed: %#v", snap)
		}
		if len(agents[0].prompts) != 1 || len(agents[1].prompts) != 1 || len(agents[2].prompts) != 0 {
			t.Fatalf("unexpected calls: a=%d b=%d c=%d", len(agents[0].prompts), len(agents[1].prompts), len(agents[2].prompts))
		}
		if !strings.Contains(teamJSON(snap.Messages), "B took over cleanly") {
			t.Fatalf("missing failover reply: %#v", snap.Messages)
		}
	})

	t.Run("bare name routing", func(t *testing.T) {
		s := &Server{}
		run, ctx := testRun("topic")
		run.snapshot.Messages = []teamRunMessage{{ID: "topic-turn-user", Role: "user", Content: "阿华帮我看下这个页面"}}
		run.snapshot.CompleteHistory = true
		a := &scriptedTeamAgent{server: s, id: "a", reply: func(int, string) (string, bool) { return "A reply", false }}
		b := &scriptedTeamAgent{server: s, id: "b", reply: func(int, string) (string, bool) { return "阿华已查看", false }}
		members := []resolvedTeamMember{
			{AgentID: "a", Name: "阿强", SessionID: "topic-a", Handle: a},
			{AgentID: "b", Name: "阿华", SessionID: "topic-b", Handle: b},
		}
		executeFixture(s, run, ctx, members, "阿华帮我看下这个页面")
		if len(a.prompts) != 0 || len(b.prompts) != 1 {
			t.Fatalf("bare name routing failed: a=%d b=%d", len(a.prompts), len(b.prompts))
		}
	})
}

func TestTeamAGCStickySpeakerPersistsAcrossRestart(t *testing.T) {
	db, err := store.NewDBStore("sqlite", "file:"+filepath.Join(t.TempDir(), "agc-topics.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}

	s1 := &Server{dataStore: db}
	a1 := &scriptedTeamAgent{server: s1, id: "a", reply: func(int, string) (string, bool) { return "A should not answer", false }}
	b1 := &scriptedTeamAgent{server: s1, id: "b", reply: func(int, string) (string, bool) { return "还有其他问题吗？", false }}
	members1 := []resolvedTeamMember{
		{AgentID: "a", Name: "阿强", SessionID: "topic-a", Handle: a1},
		{AgentID: "b", Name: "阿华", SessionID: "topic-b", Handle: b1},
	}

	run1, ctx1 := testRun("topic")
	run1.snapshot.CompleteHistory = true
	run1.snapshot.Messages = []teamRunMessage{{ID: run1.snapshot.TurnID + "-user", Role: "user", Content: "@阿华 帮我查一下"}}
	executeFixture(s1, run1, ctx1, members1, "@阿华 帮我查一下")
	if run1.read().Status != "completed" || len(b1.prompts) != 1 {
		t.Fatalf("turn 1 failed: %#v", run1.read())
	}

	// Simulate pod restart: load topic from SQLite into a brand new Server.
	s2 := &Server{dataStore: db}
	loaded, err := s2.loadTeamTopic(context.Background(), "user", "team", "topic")
	if err != nil || loaded == nil || loaded.agcState == nil {
		t.Fatalf("failed to restore agcState across restart: loaded=%#v err=%v", loaded, err)
	}

	a2 := &scriptedTeamAgent{server: s2, id: "a", reply: func(int, string) (string, bool) { return "A wrong", false }}
	b2 := &scriptedTeamAgent{server: s2, id: "b", reply: func(int, string) (string, bool) { return "好的收到", false }}
	members2 := []resolvedTeamMember{
		{AgentID: "a", Name: "阿强", SessionID: "topic-a", Handle: a2},
		{AgentID: "b", Name: "阿华", SessionID: "topic-b", Handle: b2},
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	run2 := &teamRun{
		cancel:   cancel2,
		open:     map[string]int{},
		agcState: cloneAGCRoomState(loaded.agcState),
		private:  loaded.private,
		snapshot: teamRunSnapshot{
			SessionID:       "topic",
			TurnID:          "topic-turn-2",
			Status:          "running",
			CompleteHistory: true,
			Messages:        append(loaded.read().Messages, teamRunMessage{ID: "topic-turn-2-user", Role: "user", Content: "没有了"}),
		},
	}
	executeFixture(s2, run2, ctx2, members2, "没有了")
	if len(a2.prompts) != 0 || len(b2.prompts) != 1 {
		t.Fatalf("sticky speaker failed after restart: a=%d b=%d", len(a2.prompts), len(b2.prompts))
	}
	if !strings.Contains(teamJSON(run2.read().Messages), "好的收到") {
		t.Fatalf("missing sticky speaker reply: %#v", run2.read().Messages)
	}
}

func TestTeamAGCPassDoesNotCreateVisibleBubble(t *testing.T) {
	s, run, ctx, members, agents := conversationFixture()
	agents[0].reply = func(int, string) (string, bool) { return "[PASS]", false }
	executeFixture(s, run, ctx, members, "@A ping")
	snap := run.read()
	if snap.Status != "completed" {
		t.Fatalf("status=%s", snap.Status)
	}
	for _, m := range snap.Messages {
		if m.Role == "agent" {
			t.Fatalf("[PASS] created unexpected agent message: %#v", m)
		}
	}
}

func TestTeamStopDuringCoordinationDoesNotStartMembers(t *testing.T) {
	s, run, ctx, members, agents := conversationFixture()
	started := make(chan struct{})
	release := make(chan struct{})
	agents[0].reply = func(int, string) (string, bool) {
		close(started)
		<-release
		return `<agc-plan targets="@all" order="sequential" />`, false
	}
	done := make(chan struct{})
	go func() { defer close(done); executeFixture(s, run, ctx, members, "task") }()
	<-started
	run.cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancellation did not stop coordination")
	}
	close(release)
	if run.read().Status != "stopped" || len(agents[1].prompts) > 0 || len(agents[2].prompts) > 0 {
		t.Fatalf("members ran after cancellation: status=%s b=%d c=%d", run.read().Status, len(agents[1].prompts), len(agents[2].prompts))
	}
}

func TestTeamPrivateParserNeverPublishesPartialMarkers(t *testing.T) {
	full := "hello [[private:b]]SECRET[[/private]] world"
	for i := 0; i <= len(full); i++ {
		public, _, _ := parseTeamPrivate(full[:i])
		if strings.Contains(public, "SECRET") || strings.Contains(public, "[[") {
			t.Fatalf("leak at %d: %q", i, public)
		}
	}
	for _, bad := range []string{"[[private:no-one]]secret[[/private]]", "[[private:b]]unfinished"} {
		_, err := resolveTeamPrivate(bad, resolvedTeamMember{AgentID: "a"}, []resolvedTeamMember{{AgentID: "b"}}, "reply")
		if err == nil {
			t.Fatal("invalid private delivery accepted")
		}
	}
}
