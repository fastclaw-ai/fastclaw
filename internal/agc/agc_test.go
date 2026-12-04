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
