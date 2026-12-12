package agc

import (
	"context"
	"strings"
	"sync"
	"testing"
)

func sampleRoomState() RoomState {
	return RoomState{
		Room: Room{
			ID:     "room_1",
			Name:   "Product Squad",
			Config: DefaultRoomConfig(),
			Members: []Member{
				{ID: "a", Name: "阿强", Description: "架构师", Role: "lead"},
				{ID: "b", Name: "阿华", Description: "设计师", Role: "member"},
				{ID: "c", Name: "阿狸", Description: "测试", Role: "member"},
			},
			Messages: []RoomMessage{},
			Seen:     map[string]int{},
		},
	}
}

func TestEndToEndSilentPlanAndFailover(t *testing.T) {
	ctx := context.Background()
	eng, err := New(ctx)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close(ctx)

	ver, err := eng.Version(ctx)
	if err != nil || ver.Protocol != 1 {
		t.Fatalf("Version: %+v err=%v", ver, err)
	}

	// 1. Open-ended prompt elects acting leader with can_plan=true.
	started, err := eng.BeginUserTurn(ctx, BeginUserTurnInput{
		State:   sampleRoomState(),
		Text:    "大家依次报个数",
		NowSecs: 100,
	})
	if err != nil {
		t.Fatalf("BeginUserTurn: %v", err)
	}
	if len(started.Dispatch) != 1 || started.Dispatch[0].MemberID != "a" || !started.Dispatch[0].CanPlan {
		t.Fatalf("unexpected dispatch: %+v", started.Dispatch)
	}

	// 2. Prepare leader turn -> prompt includes <agc-plan> instructions.
	prepA, err := eng.PrepareMemberTurn(ctx, PrepareMemberTurnInput{
		State:   started.State,
		Target:  started.Dispatch[0],
		NowSecs: 101,
	})
	if err != nil || prepA.Skip || !strings.Contains(prepA.Prompt, "<agc-plan") {
		t.Fatalf("PrepareMemberTurn: skip=%v err=%v", prepA.Skip, err)
	}

	// 3. Leader emits silent <agc-plan targets="@all" order="sequential" /> -> rewinds seen & dispatches a -> b -> c.
	planned, err := eng.CompleteMemberTurn(ctx, CompleteMemberTurnInput{
		State:     prepA.State,
		Target:    started.Dispatch[0],
		PrevSeen:  prepA.PrevSeen,
		ReplyText: `<agc-plan targets="@all" order="sequential" />`,
		NowSecs:   102,
	})
	if err != nil {
		t.Fatalf("CompleteMemberTurn: %v", err)
	}
	if planned.Outcome != "plan_silent" || planned.Message != nil {
		t.Fatalf("expected plan_silent, got %+v", planned)
	}
	if len(planned.NextDispatch) != 1 || planned.NextDispatch[0].MemberID != "a" || planned.NextDispatch[0].CanPlan {
		t.Fatalf("expected non-planning dispatch for a, got %+v", planned.NextDispatch)
	}

	// 4. Leader failover when acting leader errors during planning.
	started2, err := eng.BeginUserTurn(ctx, BeginUserTurnInput{
		State:   sampleRoomState(),
		Text:    "帮我看下方案",
		NowSecs: 200,
	})
	if err != nil {
		t.Fatalf("BeginUserTurn 2: %v", err)
	}
	prepFail, err := eng.PrepareMemberTurn(ctx, PrepareMemberTurnInput{
		State:   started2.State,
		Target:  started2.Dispatch[0],
		NowSecs: 201,
	})
	if err != nil {
		t.Fatalf("PrepareMemberTurn 2: %v", err)
	}
	failed, err := eng.FailMemberTurn(ctx, FailMemberTurnInput{
		State:    prepFail.State,
		Target:   started2.Dispatch[0],
		PrevSeen: prepFail.PrevSeen,
		Error:    "rate limit exceeded",
		NowSecs:  202,
	})
	if err != nil {
		t.Fatalf("FailMemberTurn: %v", err)
	}
	if failed.Outcome != "failover" || failed.FailoverTo == nil || *failed.FailoverTo != "b" {
		t.Fatalf("expected failover to b, got %+v", failed)
	}
}

func TestStripPlanTagsAndDirectGuardConcurrency(t *testing.T) {
	ctx := context.Background()
	eng, err := New(ctx)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close(ctx)

	cleaned, err := eng.StripPlanTags(ctx, `好的 <agc-plan targets="@all"`)
	if err != nil || cleaned != "好的" {
		t.Fatalf("StripPlanTags: got %q err=%v", cleaned, err)
	}

	if _, err := eng.DirectCheck(ctx, DirectRequest{
		FromAgent: "a", ToAgent: "a", Query: "hi",
	}, "a", nil); err == nil {
		t.Fatalf("expected self-call rejection")
	}

	// Verify pooled instances are safe under concurrent goroutines (K8s multi-request).
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := eng.StripPlanTags(ctx, "hello <agc-plan targets=\"@all\" />")
			if err != nil || out != "hello" {
				t.Errorf("concurrent StripPlanTags failed: %q err=%v", out, err)
			}
		}()
	}
	wg.Wait()
}

func TestFilterStreamingTextAndDefaultEngine(t *testing.T) {
	eng1, err := Default()
	if err != nil {
		t.Fatalf("Default: %v", err)
	}
	eng2, err := Default()
	if err != nil || eng1 != eng2 {
		t.Fatalf("Default did not return singleton engine")
	}

	// Silent plan must never flash a single character.
	silent := "<agc-plan targets=\"@all\" order=\"sequential\" />"
	for i := 0; i <= len(silent); i++ {
		if got := FilterStreamingText(silent[:i], true); got != "" {
			t.Fatalf("silent plan leaked at %d: %q", i, got)
		}
	}

	// Backtick-wrapped silent plan must also stay hidden.
	fenced := "`<agc-plan targets=\"@B\" />`"
	for i := 0; i <= len(fenced); i++ {
		if got := FilterStreamingText(fenced[:i], true); got != "" {
			t.Fatalf("backtick plan leaked at %d: %q", i, got)
		}
	}

	// [PASS] must never flash while streaming.
	pass := "[PASS]"
	for i := 0; i <= len(pass); i++ {
		if got := FilterStreamingText(pass[:i], false); got != "" {
			t.Fatalf("[PASS] leaked at %d: %q", i, got)
		}
	}

	// Normal HTML / brackets stream through.
	if got := FilterStreamingText("<div>hello</div>", true); got != "<div>hello</div>" {
		t.Fatalf("html stripped unexpectedly: %q", got)
	}
	if got := FilterStreamingText("[Note] hello", false); got != "[Note] hello" {
		t.Fatalf("bracket text stripped unexpectedly: %q", got)
	}

	// Leading or trailing plan with text preserves only the clean text.
	if got := FilterStreamingText("<agc-plan targets=\"@B\" />\n好的，交给你", true); got != "好的，交给你" {
		t.Fatalf("plan_with_text leading = %q", got)
	}
	if got := FilterStreamingText("好的 <agc-plan targets=\"@B\"", true); got != "好的 " {
		t.Fatalf("plan_with_text trailing partial = %q", got)
	}
}

func TestHopLimitStopsPingPong(t *testing.T) {
	ctx := context.Background()
	eng, err := Default()
	if err != nil {
		t.Fatal(err)
	}
	st := sampleRoomState()
	st.Room.Config.MaxHops = 2
	started, err := eng.BeginUserTurn(ctx, BeginUserTurnInput{State: st, Text: "@阿强 start", NowSecs: 100})
	if err != nil {
		t.Fatal(err)
	}
	st = started.State
	batch := started.Dispatch
	steps := 0
	for steps < 10 && len(batch) > 0 {
		target := batch[0]
		prep, err := eng.PrepareMemberTurn(ctx, PrepareMemberTurnInput{State: st, Target: target, NowSecs: uint64(101 + steps)})
		if err != nil {
			t.Fatal(err)
		}
		st = prep.State
		reply := "@阿华 ping"
		if target.MemberID == "b" {
			reply = "@阿强 pong"
		}
		comp, err := eng.CompleteMemberTurn(ctx, CompleteMemberTurnInput{State: st, Target: target, PrevSeen: prep.PrevSeen, ReplyText: reply, NowSecs: uint64(101 + steps)})
		if err != nil {
			t.Fatal(err)
		}
		st = comp.State
		batch = comp.NextDispatch
		steps++
	}
	if steps != 3 || st.Room.HopsRemaining != 0 || len(batch) != 0 {
		t.Fatalf("ping-pong was not bounded by MaxHops=2: steps=%d hops=%d next=%+v", steps, st.Room.HopsRemaining, batch)
	}
}
