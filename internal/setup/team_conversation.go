package setup

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/fastclaw-ai/fastclaw/internal/agc"
	"github.com/fastclaw-ai/fastclaw/internal/agent"
)

const (
	teamMaxTurns          = agc.DefaultMaxSteps
	teamInactivityTimeout = 90 * time.Second
)

type teamPrivateDeliverer interface {
	DeliverPrivate(ctx context.Context, sessionID, userID string, source map[string]any, content string)
}

type teamPending struct {
	id       string
	triggers []string
}

type teamOutcome struct {
	member       resolvedTeamMember
	target       agc.RouteTarget
	prevSeen     int
	messages     []teamRunMessage
	private      []teamPrivateMessage
	publicForAGC string
	failed       bool
	errMsg       string
	round        int
}

func (run *teamRun) notice(text string) {
	run.mu.Lock()
	defer run.mu.Unlock()
	run.snapshot.Messages = append(run.snapshot.Messages, teamRunMessage{ID: fmt.Sprintf("notice-%d", time.Now().UnixNano()), Role: "status", Content: text, Timestamp: time.Now().UnixMilli(), GroupTurnID: run.snapshot.TurnID})
}

type teamPhase struct {
	Kind    string `json:"kind"`
	Name    string `json:"name,omitempty"`
	Attempt int    `json:"attempt,omitempty"`
	Total   int    `json:"total,omitempty"`
}

func (run *teamRun) phase(text string, detail teamPhase) {
	run.mu.Lock()
	defer run.mu.Unlock()
	run.snapshot.Phase = text // compatibility with older clients
	run.snapshot.PhaseDetail = &detail
}

func teamJSON(value any) string { b, _ := json.Marshal(value); return string(b) }

func teamProfiles(members []resolvedTeamMember) []map[string]string {
	var profiles []map[string]string
	for _, m := range members {
		profiles = append(profiles, map[string]string{"id": m.AgentID, "name": m.Name, "description": m.Description})
	}
	return profiles
}

// Keep the latest request and triggering messages before filling the remaining
// context with recent history. Use a fresh bounded view for every member turn.
func teamSharedMessages(messages []teamRunMessage, triggers []string) []teamRunMessage {
	remaining := 48000
	selected := map[string]teamRunMessage{}
	include := func(m teamRunMessage) {
		if _, ok := selected[m.ID]; ok || remaining <= 0 {
			return
		}
		if len(m.ImageURLs) > 0 {
			m.Content += fmt.Sprintf("\n[Attached images: %d]", len(m.ImageURLs))
			m.ImageURLs = nil
		}
		if len(m.Attachments) > 0 {
			for _, a := range m.Attachments {
				m.Content += "\n[Attached file: " + a.Name + "]"
			}
			m.Attachments = nil
		}
		// Private bodies reach members only through their own privateInbox.
		m.Deliveries = nil
		r := []rune(m.Content)
		r = r[:min(len(r), min(12000, remaining))]
		m.Content = string(r)
		remaining -= len(r)
		selected[m.ID] = m
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			include(messages[i])
			break
		}
	}
	for i := len(messages) - 1; i >= 0; i-- {
		for _, id := range triggers {
			if messages[i].ID == id {
				include(messages[i])
			}
		}
	}
	for i := len(messages) - 1; i >= 0; i-- {
		include(messages[i])
	}
	result := []teamRunMessage{}
	for _, m := range messages {
		if v, ok := selected[m.ID]; ok {
			result = append(result, v)
		}
	}
	return result
}

func teamHandoffs(messages []teamRunMessage, private []teamPrivateMessage, members []resolvedTeamMember, scheduled map[string]bool) []teamPending {
	result := []teamPending{}
	positions := map[string]int{}
	add := func(id, trigger, sender string) {
		if id == sender || scheduled[id] {
			return
		}
		if i, ok := positions[id]; ok {
			result[i].triggers = append(result[i].triggers, trigger)
		} else {
			positions[id] = len(result)
			result = append(result, teamPending{id, []string{trigger}})
		}
	}
	for _, message := range messages {
		if message.Role != "agent" {
			continue
		}
		mentioned, all := teamMentions(message.Content, members)
		if all {
			mentioned = members
		}
		for _, m := range mentioned {
			add(m.AgentID, message.ID, message.AgentID)
		}
	}
	for _, p := range private {
		// Information-only deliveries never activate the recipient.
		if p.Recipient != "human" && p.Intent != "inform" {
			add(p.Recipient, p.ID, p.Sender)
		}
	}
	return result
}

func hasOtherTeamMention(text, senderID string, members []resolvedTeamMember) bool {
	mentioned, all := teamMentions(text, members)
	if all {
		return len(members) > 1
	}
	for _, m := range mentioned {
		if m.AgentID != senderID {
			return true
		}
	}
	return false
}

func visibleTeamStreamText(raw string, canPlan bool) string {
	public, _, _ := parseTeamPrivate(raw)
	return agc.FilterStreamingText(public, canPlan)
}

func memberPrivateInbox(member resolvedTeamMember, private []teamPrivateMessage) []teamPrivateMessage {
	inbox := []teamPrivateMessage{}
	remaining := 24000
	for i := len(private) - 1; i >= 0 && remaining > 0; i-- {
		p := private[i]
		if p.Sender == member.AgentID || p.Recipient == member.AgentID {
			r := []rune(p.Content)
			p.Content = string(r[:min(len(r), remaining)])
			remaining -= len([]rune(p.Content))
			inbox = append(inbox, p)
		}
	}
	// Restore chronological order.
	for i, j := 0, len(inbox)-1; i < j; i, j = i+1, j-1 {
		inbox[i], inbox[j] = inbox[j], inbox[i]
	}
	return inbox
}

func buildTeamAGCInstruction(agcPrompt string, req teamChatRequest, member resolvedTeamMember, members []resolvedTeamMember, private []teamPrivateMessage, canPlan bool) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(agcPrompt))
	b.WriteString("\n\n")
	b.WriteString(`Formatting & private delivery:
- Ordinary text is public; use <|split|> on its own line for separate messages. Your normal skills and tools remain available.
- Private delivery: [[private:MEMBER_ID]]message[[/private]] sends to a member id; [[private:human]]message[[/private]] sends to the human in your direct chat with an unread notification. Use [[private-info:MEMBER_ID]]information[[/private]] for information-only delivery that must NOT activate the recipient. Private blocks are stripped from the public stream and visible only to sender and recipient.
- Confidentiality: for confidential assignments or secrets, deliver each secret ONLY to its intended recipient via private blocks and keep it out of public text entirely. Normal public collaboration belongs in the public group.`)
	if canPlan {
		b.WriteString("\n- When delegating silently with `<agc-plan ... />`, output ONLY the `<agc-plan ... />` tag with no other text.")
	}
	payload := map[string]any{
		"human":      map[string]string{"id": "human", "name": req.HumanName},
		"currentBot": map[string]string{"id": member.AgentID, "name": member.Name},
		"members":    teamProfiles(members),
	}
	if inbox := memberPrivateInbox(member, private); len(inbox) > 0 {
		payload["privateInbox"] = inbox
	}
	b.WriteString("\n")
	b.WriteString(teamJSON(payload))
	return b.String()
}

func prepareTeamAGCState(run *teamRun, req teamChatRequest, members []resolvedTeamMember, userMsgID string, nowSecs uint64) agc.RoomState {
	roomID := strings.TrimSpace(req.SessionID)
	if roomID == "" {
		roomID = "team-" + strings.TrimSpace(req.TeamID)
	}
	roomName := strings.TrimSpace(req.Name)
	if roomName == "" {
		roomName = "Group Chat"
	}
	humanName := strings.TrimSpace(req.HumanName)
	if humanName == "" {
		humanName = "用户"
	}

	run.mu.Lock()
	existing := cloneAGCRoomState(run.agcState)
	priorSnapshotMsgs := append([]teamRunMessage{}, run.snapshot.Messages...)
	run.mu.Unlock()

	var state agc.RoomState
	if existing != nil {
		state = *existing
	} else {
		cfg := agc.DefaultRoomConfig()
		cfg.MaxHops = agc.DefaultMaxHops
		state = agc.RoomState{
			Room: agc.Room{
				ID:            roomID,
				Name:          roomName,
				Config:        cfg,
				Messages:      []agc.RoomMessage{},
				Seen:          map[string]int{},
				HopsRemaining: cfg.MaxHops,
				MemberHealth:  map[string]agc.MemberHealth{},
				CreatedAt:     nowSecs,
				UpdatedAt:     nowSecs,
			},
		}
		// Seed prior messages from legacy topics created before AGC so
		// multi-turn history carries over seamlessly.
		var seeded []agc.RoomMessage
		for _, m := range priorSnapshotMsgs {
			if m.ID == userMsgID || strings.TrimSpace(m.Content) == "" {
				continue
			}
			ts := nowSecs
			if m.Timestamp > 0 {
				ts = uint64(m.Timestamp / 1000)
			}
			switch m.Role {
			case "user":
				nameCopy := humanName
				seeded = append(seeded, agc.RoomMessage{
					ID:     m.ID,
					Sender: agc.Sender{Kind: "user", Name: &nameCopy},
					Text:   m.Content,
					At:     ts,
				})
			case "agent":
				if m.AgentID == "" {
					continue
				}
				seeded = append(seeded, agc.RoomMessage{
					ID:     m.ID,
					Sender: agc.Sender{Kind: "agent", MemberID: m.AgentID},
					Text:   m.Content,
					At:     ts,
				})
			}
		}
		maxSeed := agc.DefaultMaxRetainedMessages - 1
		if len(seeded) > maxSeed {
			seeded = seeded[len(seeded)-maxSeed:]
		}
		if len(seeded) > 0 {
			state.Room.Messages = seeded
			for _, m := range members {
				state.Room.Seen[m.AgentID] = len(seeded)
			}
		}
	}

	// Sync latest room metadata & member roster while preserving seen cursors,
	// circuit-breaker health, sticky speaker, and retained message history.
	state.Room.ID = roomID
	state.Room.Name = roomName
	state.Room.Description = strings.TrimSpace(req.Description)
	state.Room.Config.RoutingMode = "auto"
	state.Room.Config.Rules = strings.TrimSpace(req.Description)
	if state.Room.Config.MaxHops == 0 {
		state.Room.Config.MaxHops = agc.DefaultMaxHops
	}
	leadID := members[0].AgentID
	state.Room.Config.LeadMemberID = &leadID

	agcMembers := make([]agc.Member, 0, len(members))
	for i, m := range members {
		role := "member"
		if i == 0 {
			role = "lead"
		}
		agcMembers = append(agcMembers, agc.Member{
			ID:          m.AgentID,
			Name:        m.Name,
			Description: m.Description,
			Role:        role,
		})
	}
	state.Room.Members = agcMembers
	if state.Room.Messages == nil {
		state.Room.Messages = []agc.RoomMessage{}
	}
	if state.Room.Seen == nil {
		state.Room.Seen = map[string]int{}
	}
	if state.Room.MemberHealth == nil {
		state.Room.MemberHealth = map[string]agc.MemberHealth{}
	}
	return state
}

func (s *Server) executeTeamMemberAGC(
	r *http.Request,
	uid string,
	req teamChatRequest,
	m resolvedTeamMember,
	members []resolvedTeamMember,
	run *teamRun,
	target agc.RouteTarget,
	agcPrompt string,
	prevSeen int,
	round int,
	includeAttachments bool,
) teamOutcome {
	run.mu.Lock()
	private := append([]teamPrivateMessage{}, run.private...)
	delete(run.open, m.AgentID)
	beforeIDs := make(map[string]bool, len(run.snapshot.Messages))
	for _, msg := range run.snapshot.Messages {
		beforeIDs[msg.ID] = true
	}
	run.mu.Unlock()

	if !target.CanPlan {
		run.setActiveAgent(m.AgentID, true)
	}
	defer func() {
		run.setActiveAgent(m.AgentID, false)
		run.mu.Lock()
		delete(run.open, m.AgentID)
		run.mu.Unlock()
	}()

	memberReq := req
	if !includeAttachments {
		memberReq.Images = nil
		memberReq.ImageURLs = nil
		memberReq.Attachments = nil
	}
	params := teamMemberParams(memberReq.Params, m, members)
	params["__fastclawGroupChat"].(map[string]any)["instruction"] = buildTeamAGCInstruction(agcPrompt, req, m, members, private, target.CanPlan)
	memberReq.Params = params

	out := teamOutcome{
		member:   m,
		target:   target,
		prevSeen: prevSeen,
		round:    round,
	}

	raw := ""
	allRaw := ""
	var emitted []string
	var callbackMu sync.Mutex
	emit := func(env agent.EventEnvelope) {
		callbackMu.Lock()
		defer callbackMu.Unlock()
		e := env.Event
		if e.Type == "tool_call" || e.Type == "tool_result" {
			run.setActiveAgent(m.AgentID, true)
			run.toolEvent(m.AgentID, round, e)
			return
		}
		if e.Type == "error" {
			out.failed = true
			if msg, _ := e.Data["message"].(string); strings.TrimSpace(msg) != "" {
				out.errMsg = strings.TrimSpace(msg)
			}
			return
		}
		if e.Type == "content_delta" {
			delta, _ := e.Data["delta"].(string)
			raw += delta
		} else if e.Type == "content" {
			raw, _ = e.Data["content"].(string)
		} else {
			return
		}
		visible := visibleTeamStreamText(raw, target.CanPlan)
		if e.Type == "content" {
			allRaw += raw + "\n"
			raw = ""
			if strings.TrimSpace(visible) != "" {
				run.setActiveAgent(m.AgentID, true)
				emitted = append(emitted, visible)
				run.event(m.AgentID, agent.EventEnvelope{Event: agent.ChatEvent{Type: "content", Data: map[string]any{"content": visible}}})
			} else {
				run.discardOpen(m.AgentID)
			}
			return
		}
		if strings.TrimSpace(visible) != "" {
			run.setActiveAgent(m.AgentID, true)
			run.event(m.AgentID, agent.EventEnvelope{Event: agent.ChatEvent{Type: "group_partial", Data: map[string]any{"content": visible}}})
		}
	}

	success, returned := s.runTeamAgentTurn(r, uid, memberReq, m, members, emit)
	callbackMu.Lock()
	defer callbackMu.Unlock()
	if !success {
		out.failed = true
		if out.errMsg == "" {
			if r.Context().Err() != nil {
				out.errMsg = r.Context().Err().Error()
			} else {
				out.errMsg = "member turn failed"
			}
		}
	}
	if out.failed {
		run.discardOpen(m.AgentID)
		return out
	}
	if len(emitted) == 0 {
		if strings.TrimSpace(allRaw) == "" && returned != "" {
			allRaw = returned
		}
		visible := visibleTeamStreamText(allRaw, target.CanPlan)
		if strings.TrimSpace(visible) != "" {
			run.event(m.AgentID, agent.EventEnvelope{Event: agent.ChatEvent{Type: "content", Data: map[string]any{"content": visible}}})
		} else {
			run.discardOpen(m.AgentID)
		}
	}

	out.private, _ = resolveTeamPrivate(allRaw, m, members, fmt.Sprintf("%s-%s-%d", run.read().TurnID, m.AgentID, round))
	if _, err := resolveTeamPrivate(allRaw, m, members, "check"); err != nil {
		run.notice(m.Name + "：" + err.Error())
	}
	publicForAGC, _, _ := parseTeamPrivate(allRaw)
	out.publicForAGC = strings.TrimSpace(publicForAGC)

	for _, message := range run.read().Messages {
		if message.Role == "agent" && message.AgentID == m.AgentID && !beforeIDs[message.ID] {
			out.messages = append(out.messages, message)
		}
	}
	return out
}

func (s *Server) runTeamConversation(r *http.Request, uid string, req teamChatRequest, members []resolvedTeamMember, run *teamRun) {
	if len(members) == 0 {
		return
	}

	fail := func(err error) {
		run.notice(err.Error())
		run.mu.Lock()
		run.snapshot.Status = "failed"
		run.mu.Unlock()
	}

	eng, err := agc.Default()
	if err != nil {
		fail(fmt.Errorf("群聊引擎初始化失败：%v", err))
		return
	}

	byID := make(map[string]resolvedTeamMember, len(members))
	for _, m := range members {
		byID[m.AgentID] = m
	}

	userID := run.read().TurnID + "-user"
	nowSecs := uint64(time.Now().Unix())
	state := prepareTeamAGCState(run, req, members, userID, nowSecs)

	humanName := strings.TrimSpace(req.HumanName)
	if humanName == "" {
		humanName = "用户"
	}
	var senderIDPtr *string
	if uid != "" {
		uidCopy := uid
		senderIDPtr = &uidCopy
	}
	maxKeep := agc.DefaultMaxRetainedMessages

	started, err := eng.BeginUserTurn(r.Context(), agc.BeginUserTurnInput{
		State:               state,
		Text:                req.Message,
		SenderID:            senderIDPtr,
		SenderName:          &humanName,
		MessageID:           &userID,
		NowSecs:             nowSecs,
		MaxRetainedMessages: &maxKeep,
	})
	if err != nil {
		if r.Context().Err() == nil {
			fail(fmt.Errorf("群聊路由失败：%v", err))
		}
		return
	}
	state = started.State
	run.mu.Lock()
	run.agcState = cloneAGCRoomState(&state)
	run.mu.Unlock()

	type preparedRun struct {
		target   agc.RouteTarget
		member   resolvedTeamMember
		prompt   string
		prevSeen int
	}

	batch := started.Dispatch
	firstWave := true
	steps := 0
	planAttempt := 0
	planTotal := min(len(members), 3)
	if planTotal < 1 {
		planTotal = 1
	}
	succeededCount := 0
	failedCount := 0
	hopLimited := false

	for len(batch) > 0 && steps < teamMaxTurns && r.Context().Err() == nil {
		// Prepare every target in this wave sequentially so `seen` cursors advance cleanly.
		prepared := make([]preparedRun, 0, len(batch))
		var skippedNext []agc.RouteTarget
		for _, target := range batch {
			rm, ok := byID[target.MemberID]
			if !ok {
				continue
			}
			prepRes, prepErr := eng.PrepareMemberTurn(r.Context(), agc.PrepareMemberTurnInput{
				State:                    state,
				Target:                   target,
				NowSecs:                  uint64(time.Now().Unix()),
				DirectMessagingAvailable: false,
			})
			if prepErr != nil {
				if r.Context().Err() == nil {
					fail(fmt.Errorf("群聊调度准备失败：%v", prepErr))
				}
				return
			}
			state = prepRes.State
			if prepRes.Skip {
				skippedNext = append(skippedNext, prepRes.NextDispatch...)
				continue
			}
			prepared = append(prepared, preparedRun{
				target:   target,
				member:   rm,
				prompt:   prepRes.Prompt,
				prevSeen: prepRes.PrevSeen,
			})
		}
		if len(prepared) == 0 {
			batch = skippedNext
			continue
		}

		// Bound wave size to remaining step budget.
		truncated := false
		if steps+len(prepared) > teamMaxTurns {
			prepared = prepared[:teamMaxTurns-steps]
			truncated = true
		}

		if len(prepared) == 1 && prepared[0].target.CanPlan {
			planAttempt++
			total := max(planTotal, planAttempt)
			run.phase(
				fmt.Sprintf("%s 正在协调（%d/%d）", prepared[0].member.Name, planAttempt, total),
				teamPhase{Kind: "coordinating", Name: prepared[0].member.Name, Attempt: planAttempt, Total: total},
			)
		} else {
			run.phase("成员正在回复", teamPhase{Kind: "replying"})
		}

		// Execute single target directly, or multiple targets concurrently.
		results := make([]teamOutcome, len(prepared))
		if len(prepared) == 1 {
			steps++
			results[0] = s.executeTeamMemberAGC(r, uid, req, prepared[0].member, members, run, prepared[0].target, prepared[0].prompt, prepared[0].prevSeen, steps, firstWave)
		} else {
			var wg sync.WaitGroup
			for i, p := range prepared {
				steps++
				round := steps
				wg.Add(1)
				go func(idx int, item preparedRun, round int) {
					defer wg.Done()
					results[idx] = s.executeTeamMemberAGC(r, uid, req, item.member, members, run, item.target, item.prompt, item.prevSeen, round, firstWave)
				}(i, p, round)
			}
			wg.Wait()
		}
		firstWave = false

		if r.Context().Err() != nil {
			break
		}

		// Commit every outcome through agc.wasm and collect next dispatch wave.
		nextBatch := append([]agc.RouteTarget{}, skippedNext...)

		for _, out := range results {
			now := uint64(time.Now().Unix())
			if out.failed {
				failedCount++
				errMsg := out.errMsg
				if errMsg == "" {
					errMsg = "member turn failed"
				}
				failRes, failErr := eng.FailMemberTurn(r.Context(), agc.FailMemberTurnInput{
					State:    state,
					Target:   out.target,
					PrevSeen: out.prevSeen,
					Error:    errMsg,
					NowSecs:  now,
				})
				if failErr != nil {
					run.notice(out.member.Name + " 回复失败。")
					continue
				}
				state = failRes.State
				if failRes.Outcome != "failover" {
					run.notice(out.member.Name + " 回复失败。")
				}
				nextBatch = append(nextBatch, failRes.NextDispatch...)
				continue
			}

			// Deliver human-addressed private messages and persist private history.
			for i, p := range out.private {
				if p.Recipient == "human" {
					if deliverer, ok := out.member.Handle.(teamPrivateDeliverer); ok {
						sessionID := latestDirectSession(out.member.Handle)
						source := map[string]any{"kind": "group", "id": req.TeamID, "name": req.Name}
						deliverer.DeliverPrivate(r.Context(), sessionID, uid, source, p.Content)
						out.private[i].Session = sessionID
						s.chatEventHub().Publish(uid, out.member.AgentID, sessionID, agent.EventEnvelope{Seq: -1, Event: agent.ChatEvent{Type: "content", Data: map[string]any{"content": p.Content, "metadata": map[string]any{"privateFrom": source}}}})
						s.chatEventHub().Publish(uid, out.member.AgentID, sessionID, agent.EventEnvelope{Seq: -1, Event: agent.ChatEvent{Type: "done"}})
					} else {
						run.notice(out.member.Name + " 的私信未能投递")
					}
				}
			}
			if len(out.private) > 0 {
				run.mu.Lock()
				run.private = append(run.private, out.private...)
				if len(run.private) > 200 {
					run.private = append([]teamPrivateMessage{}, run.private[len(run.private)-200:]...)
				}
				run.mu.Unlock()
			}

			// Commit public text (never private bodies!) to AGC.
			replyForAGC := out.publicForAGC
			if replyForAGC == "" && len(out.private) > 0 {
				replyForAGC = "[PASS]"
			}
			compRes, compErr := eng.CompleteMemberTurn(r.Context(), agc.CompleteMemberTurnInput{
				State:               state,
				Target:              out.target,
				PrevSeen:            out.prevSeen,
				ReplyText:           replyForAGC,
				NowSecs:             now,
				MaxRetainedMessages: &maxKeep,
			})
			if compErr != nil {
				run.notice(fmt.Sprintf("%s 状态提交失败：%v", out.member.Name, compErr))
				continue
			}
			state = compRes.State

			switch compRes.Outcome {
			case "plan_silent":
				run.discardOpen(out.member.AgentID)
			case "pass":
				succeededCount++
				run.discardOpen(out.member.AgentID)
			case "plan_with_text", "message":
				succeededCount++
				if compRes.Message != nil && strings.TrimSpace(compRes.Message.Text) != "" && len(out.messages) == 0 {
					run.event(out.member.AgentID, agent.EventEnvelope{Event: agent.ChatEvent{Type: "content", Data: map[string]any{"content": compRes.Message.Text}}})
					for _, message := range run.read().Messages {
						if message.Role == "agent" && message.AgentID == out.member.AgentID {
							out.messages = []teamRunMessage{message}
						}
					}
				}
			}

			// Attach private delivery receipts after final message bubble exists.
			run.attachDeliveries(out, members, humanName)

			if compRes.AgentDecision != nil && compRes.AgentDecision.HopLimited {
				hopLimited = true
			} else if state.Room.HopsRemaining == 0 && compRes.AgentDecision == nil && compRes.Message != nil && hasOtherTeamMention(compRes.Message.Text, out.member.AgentID, members) {
				hopLimited = true
			}
			nextBatch = append(nextBatch, compRes.NextDispatch...)

			// Route non-inform agent-to-agent private requests as handoffs.
			if len(out.private) > 0 {
				queued := make(map[string]bool, len(nextBatch)+len(state.Room.PendingQueue))
				for _, t := range nextBatch {
					queued[t.MemberID] = true
				}
				for _, t := range state.Room.PendingQueue {
					queued[t.MemberID] = true
				}
				for _, p := range out.private {
					if p.Recipient == "human" || p.Intent == "inform" || queued[p.Recipient] {
						continue
					}
					if _, ok := byID[p.Recipient]; !ok {
						continue
					}
					if state.Room.HopsRemaining == 0 {
						hopLimited = true
						break
					}
					state.Room.HopsRemaining--
					queued[p.Recipient] = true
					nextBatch = append(nextBatch, agc.RouteTarget{
						MemberID:  p.Recipient,
						Addressed: true,
						CanPlan:   false,
						Reason:    "private_chat",
					})
				}
			}
		}

		run.mu.Lock()
		run.snapshot.Rounds = steps
		run.agcState = cloneAGCRoomState(&state)
		run.mu.Unlock()
		s.persistTeamTopic(uid, req.TeamID, run)

		if truncated || (steps >= teamMaxTurns && len(nextBatch) > 0) {
			run.mu.Lock()
			run.snapshot.Limited = true
			run.mu.Unlock()
			run.notice("自动回复已达到最大轮次，发送消息可继续。")
			return
		}

		batch = nextBatch
	}

	if r.Context().Err() == nil && hopLimited {
		run.mu.Lock()
		run.snapshot.Limited = true
		run.mu.Unlock()
		run.notice("自动回复已达到最大轮次，发送消息可继续。")
	}

	if r.Context().Err() == nil && succeededCount == 0 && failedCount > 0 {
		fail(fmt.Errorf("所有可用成员均未能完成回复，请检查模型配置后重试。"))
	}
}

func (run *teamRun) toolEvent(member string, round int, e agent.ChatEvent) {
	run.mu.Lock()
	defer run.mu.Unlock()
	id, _ := e.Data["id"].(string)
	id = fmt.Sprintf("%s-%s-%d-tool-%s", run.snapshot.TurnID, member, round, id)
	text := teamJSON(e.Data)
	text, _, _ = parseTeamPrivate(text)
	runes := []rune(text)
	text = string(runes[:min(12000, len(runes))])
	for i, message := range run.snapshot.Messages {
		if message.ID == id {
			run.snapshot.Messages[i].Content += "\n" + text
			return
		}
	}
	run.snapshot.Messages = append(run.snapshot.Messages, teamRunMessage{ID: id, Role: "tool", AgentID: member, Content: text, Timestamp: time.Now().UnixMilli(), GroupTurnID: run.snapshot.TurnID})
}
