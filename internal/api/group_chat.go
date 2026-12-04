package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/fastclaw-ai/fastclaw/internal/agc"
	"github.com/fastclaw-ai/fastclaw/internal/agent"
	"github.com/fastclaw-ai/fastclaw/internal/agl"
	"github.com/fastclaw-ai/fastclaw/internal/auth"
	"github.com/fastclaw-ai/fastclaw/internal/bus"
	"github.com/fastclaw-ai/fastclaw/internal/store"
	"github.com/fastclaw-ai/fastclaw/internal/usage"
)

const (
	agcRoomStateKind          = "agc_room_state"
	groupChatMaxSteps         = 24
	groupChatMaxMembers       = 16
	groupChatMaxRetainedMsgs  = 60
	groupChatDefaultMaxHops   = 6
)

type groupChatMemberInput struct {
	AgentID     string `json:"agent_id"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Role        string `json:"role,omitempty"` // "lead" | "member" | "observer"
	Model       string `json:"model,omitempty"`
}

type groupChatCompletionRequest struct {
	RoomID      string                 `json:"room_id"`
	RoomName    string                 `json:"room_name,omitempty"`
	Rules       string                 `json:"rules,omitempty"`
	LeadAgentID string                 `json:"lead_agent_id,omitempty"`
	MaxHops     uint32                 `json:"max_hops,omitempty"`
	Members     []groupChatMemberInput `json:"members"`
	User        string                 `json:"user,omitempty"`
	Message     string                 `json:"message"`
	MessageID   string                 `json:"message_id,omitempty"`
	ReplyTo     string                 `json:"reply_to,omitempty"`
	Images      []string               `json:"images,omitempty"`
	ImageURLs   []string               `json:"imageUrls,omitempty"`
	Attachments []attachmentRequest    `json:"attachments,omitempty"`
	ReturnFiles string                 `json:"return_files,omitempty"`
}

type resolvedGroupMember struct {
	Input agc.Member
	Agent *agent.Agent
	Model string
}

type groupSSEEvent struct {
	Type          string           `json:"type"`
	RoomID        string           `json:"room_id,omitempty"`
	AgentID       string           `json:"agent_id,omitempty"`
	Name          string           `json:"name,omitempty"`
	CanPlan       bool             `json:"can_plan,omitempty"`
	MessageID     string           `json:"message_id,omitempty"`
	Content       string           `json:"content,omitempty"`
	Text          string           `json:"text,omitempty"`
	Model         string           `json:"model,omitempty"`
	TurnID        string           `json:"turn_id,omitempty"`
	Tool          *chunkTool       `json:"tool,omitempty"`
	Files         []turnFile       `json:"files,omitempty"`
	Usage         *completionUsage `json:"usage,omitempty"`
	Decision      *agc.RouteDecision `json:"decision,omitempty"`
	Plan          *agc.PlanSummary `json:"plan,omitempty"`
	FailedAgentID string           `json:"failed_agent_id,omitempty"`
	NextLeaderID  string           `json:"next_leader_id,omitempty"`
	Reason        string           `json:"reason,omitempty"`
	Code          string           `json:"code,omitempty"`
	Message       string           `json:"message,omitempty"`
}

func (s *Server) getAGCEngine() (*agc.Engine, error) {
	s.agcOnce.Do(func() {
		s.agcEngine, s.agcErr = agc.New(context.Background())
	})
	return s.agcEngine, s.agcErr
}

func groupStateOwnerKey(ident auth.Identity) string {
	if ident.EndUser != "" {
		return ident.EffectiveUserID()
	}
	return ident.AccountID()
}

func (s *Server) loadGroupState(ctx context.Context, ownerKey, roomID string) (agc.RoomState, bool, error) {
	if s.store == nil {
		s.groupMemMu.Lock()
		defer s.groupMemMu.Unlock()
		if s.groupMem == nil {
			return agc.RoomState{}, false, nil
		}
		st, ok := s.groupMem[ownerKey+"\x00"+roomID]
		return st, ok, nil
	}

	rec, err := s.store.GetConfigByName(ctx, agcRoomStateKind, ownerKey, "", roomID)
	if errors.Is(err, store.ErrNotFound) {
		return agc.RoomState{}, false, nil
	}
	if err != nil {
		return agc.RoomState{}, false, err
	}
	b, err := json.Marshal(rec.Data)
	if err != nil {
		return agc.RoomState{}, false, err
	}
	var st agc.RoomState
	if err := json.Unmarshal(b, &st); err != nil {
		return agc.RoomState{}, false, err
	}
	return st, true, nil
}

func (s *Server) saveGroupState(ctx context.Context, ownerKey, roomID string, st agc.RoomState) error {
	if s.store == nil {
		s.groupMemMu.Lock()
		defer s.groupMemMu.Unlock()
		if s.groupMem == nil {
			s.groupMem = make(map[string]agc.RoomState)
		}
		s.groupMem[ownerKey+"\x00"+roomID] = st
		return nil
	}

	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	var data map[string]any
	if err := json.Unmarshal(b, &data); err != nil {
		return err
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return s.store.SaveConfig(saveCtx, &store.ConfigRecord{
		Kind:    agcRoomStateKind,
		Name:    roomID,
		UserID:  ownerKey,
		Data:    data,
		Enabled: true,
	})
}

func (s *Server) HandleDeleteGroupChatState(w http.ResponseWriter, r *http.Request) {
	if endUser := strings.TrimSpace(r.Header.Get("X-Fastclaw-End-User")); endUser != "" && s.authResolver != nil {
		if ident, ok := auth.FromContext(r.Context()); ok {
			if next, err := s.authResolver.SwitchToAppUser(r.Context(), ident, endUser); err == nil {
				r = r.WithContext(auth.WithIdentity(r.Context(), next))
			}
		}
	}
	ident, ok := auth.FromContext(r.Context())
	if !ok {
		writeUnauth(w, "unauthorized")
		return
	}
	roomID := strings.TrimSpace(r.PathValue("id"))
	if roomID == "" {
		writeBadRequest(w, "room id is required")
		return
	}
	ownerKey := groupStateOwnerKey(ident)
	if s.store == nil {
		s.groupMemMu.Lock()
		delete(s.groupMem, ownerKey+"\x00"+roomID)
		s.groupMemMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
		return
	}
	rec, err := s.store.GetConfigByName(r.Context(), agcRoomStateKind, ownerKey, "", roomID)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, errTypeServer, "internal_error", err.Error())
		return
	}
	if err := s.store.DeleteConfig(r.Context(), rec.ID); err != nil {
		writeAPIError(w, http.StatusInternalServerError, errTypeServer, "internal_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

// HandleGroupChatCompletions runs one multi-agent group chat turn coordinated
// by the embedded Rust `agc.wasm` engine and streams events over SSE.
//
// Stateless across K8s replicas: all room coordination state (seen cursors,
// circuit-breaker health, sticky speaker, bounded message history) is loaded
// from and persisted to `s.store` on every turn.
func (s *Server) HandleGroupChatCompletions(w http.ResponseWriter, r *http.Request) {
	var req groupChatCompletionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeBadRequest(w, "invalid request body: "+err.Error())
		return
	}

	if req.User != "" && s.authResolver != nil {
		if ident, ok := auth.FromContext(r.Context()); ok {
			if next, swErr := s.authResolver.SwitchToAppUser(r.Context(), ident, req.User); swErr == nil {
				r = r.WithContext(auth.WithIdentity(r.Context(), next))
			}
		}
	}
	ident, ok := auth.FromContext(r.Context())
	if !ok {
		writeUnauth(w, "unauthorized")
		return
	}
	if s.store != nil {
		if hold, _, err := s.store.GetBillingHold(r.Context(), ident.AccountID()); err == nil && hold {
			writeAPIError(w, http.StatusPaymentRequired, "billing_error", codePaymentRequired,
				"this account is on billing hold; top up its balance to continue")
			return
		}
	}

	roomID := strings.TrimSpace(req.RoomID)
	if roomID == "" || len(roomID) > 191 {
		writeBadRequest(w, "room_id is required")
		return
	}
	if len(req.Members) == 0 {
		writeBadRequest(w, "at least one member is required")
		return
	}
	if len(req.Members) > groupChatMaxMembers {
		writeBadRequest(w, fmt.Sprintf("too many group members (max %d)", groupChatMaxMembers))
		return
	}
	allImages := append(append([]string{}, req.Images...), req.ImageURLs...)
	if strings.TrimSpace(req.Message) == "" && len(allImages) == 0 && len(req.Attachments) == 0 {
		writeBadRequest(w, "message or attachment is required")
		return
	}

	// Resolve and ACL-check every member agent before starting the SSE stream.
	resolved := make([]resolvedGroupMember, 0, len(req.Members))
	byID := make(map[string]resolvedGroupMember, len(req.Members))
	seenIDs := make(map[string]bool, len(req.Members))
	for _, m := range req.Members {
		agentID := strings.TrimSpace(m.AgentID)
		if agentID == "" || seenIDs[agentID] {
			continue
		}
		seenIDs[agentID] = true

		ag, err := s.resolveChatAgent(r, agentID)
		if err != nil {
			if errors.Is(err, errAgentNotFound) {
				writeAgentNotFound(w)
				return
			}
			if errors.Is(err, errPrivateAgentNeedsOwner) {
				writeBadRequest(w, err.Error())
				return
			}
			writeUnauth(w, err.Error())
			return
		}
		if s.store != nil {
			if rec, err := s.store.GetAgent(r.Context(), ag.Name()); err == nil && agl.IsAglAgent(rec) {
				writeBadRequest(w, "local agl agents cannot participate in cloud group chat")
				return
			}
		}

		name := strings.TrimSpace(m.Name)
		if name == "" {
			name = ag.Name()
		}
		role := strings.TrimSpace(strings.ToLower(m.Role))
		if role != "lead" && role != "observer" {
			role = "member"
		}
		model := ag.Model()
		if reqModel := strings.TrimSpace(m.Model); reqModel != "" && reqModel != model {
			if _, ok := ag.ResolveTurnModel(reqModel); ok {
				model = reqModel
			}
		}
		rm := resolvedGroupMember{
			Input: agc.Member{
				ID:          agentID,
				Name:        name,
				Description: strings.TrimSpace(m.Description),
				Role:        role,
			},
			Agent: ag,
			Model: model,
		}
		resolved = append(resolved, rm)
		byID[agentID] = rm
	}
	if len(resolved) == 0 {
		writeBadRequest(w, "no valid members provided")
		return
	}

	eng, err := s.getAGCEngine()
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, errTypeServer, "agc_init_error", err.Error())
		return
	}

	ownerKey := groupStateOwnerKey(ident)
	nowSecs := uint64(time.Now().Unix())
	state, found, err := s.loadGroupState(r.Context(), ownerKey, roomID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, errTypeServer, "group_state_load_error", err.Error())
		return
	}
	if !found {
		cfg := agc.DefaultRoomConfig()
		cfg.MaxHops = groupChatDefaultMaxHops
		state = agc.RoomState{
			Room: agc.Room{
				ID:            roomID,
				Name:          strings.TrimSpace(req.RoomName),
				Config:        cfg,
				Messages:      []agc.RoomMessage{},
				Seen:          map[string]int{},
				HopsRemaining: cfg.MaxHops,
				MemberHealth:  map[string]agc.MemberHealth{},
				CreatedAt:     nowSecs,
				UpdatedAt:     nowSecs,
			},
		}
	}

	// Sync latest room metadata & roster while preserving seen cursors, health & history.
	if name := strings.TrimSpace(req.RoomName); name != "" {
		state.Room.Name = name
	}
	if state.Room.Name == "" {
		state.Room.Name = "Group Chat"
	}
	state.Room.Config.RoutingMode = "auto"
	state.Room.Config.Rules = strings.TrimSpace(req.Rules)
	if req.MaxHops > 0 {
		state.Room.Config.MaxHops = req.MaxHops
	} else if state.Room.Config.MaxHops == 0 {
		state.Room.Config.MaxHops = groupChatDefaultMaxHops
	}
	if lead := strings.TrimSpace(req.LeadAgentID); lead != "" {
		state.Room.Config.LeadMemberID = &lead
	} else {
		state.Room.Config.LeadMemberID = nil
	}
	members := make([]agc.Member, 0, len(resolved))
	for _, rm := range resolved {
		members = append(members, rm.Input)
	}
	state.Room.Members = members
	if state.Room.Seen == nil {
		state.Room.Seen = map[string]int{}
	}
	if state.Room.MemberHealth == nil {
		state.Room.MemberHealth = map[string]agc.MemberHealth{}
	}

	var replyToPtr, msgIDPtr *string
	if rt := strings.TrimSpace(req.ReplyTo); rt != "" {
		replyToPtr = &rt
	}
	if mid := strings.TrimSpace(req.MessageID); mid != "" {
		msgIDPtr = &mid
	}
	maxKeep := groupChatMaxRetainedMsgs
	started, err := eng.BeginUserTurn(r.Context(), agc.BeginUserTurnInput{
		State:               state,
		Text:                req.Message,
		ReplyTo:             replyToPtr,
		MessageID:           msgIDPtr,
		NowSecs:             nowSecs,
		MaxRetainedMessages: &maxKeep,
	})
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, errTypeServer, "agc_route_error", err.Error())
		return
	}
	state = started.State
	if err := s.saveGroupState(r.Context(), ownerKey, roomID, state); err != nil {
		slog.Warn("group chat: failed to persist initial state", "room", roomID, "error", err)
	}

	// Open SSE stream.
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(http.StatusOK)

	flusher, _ := w.(http.Flusher)
	var sseMu sync.Mutex
	writeEvent := func(evt groupSSEEvent) {
		sseMu.Lock()
		defer sseMu.Unlock()
		b, err := json.Marshal(evt)
		if err != nil {
			return
		}
		fmt.Fprintf(w, "data: %s\n\n", b)
		if flusher != nil {
			flusher.Flush()
		}
	}
	writePing := func() {
		sseMu.Lock()
		defer sseMu.Unlock()
		fmt.Fprint(w, ": ping\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}

	writeEvent(groupSSEEvent{
		Type:      "routing",
		RoomID:    roomID,
		MessageID: started.Message.ID,
		Decision:  &started.Decision,
	})

	channel := r.Header.Get("x-fastclaw-channel")
	if channel == "" {
		channel = "api"
	}
	chatter := "api-user"
	if ident.EndUser != "" {
		chatter = ident.EffectiveUserID()
	}

	// Build attachment list once (passed to the first wave of speakers).
	var attachments []agent.Attachment
	for _, u := range allImages {
		attachments = append(attachments, agent.Attachment{URL: u})
	}
	for _, a := range req.Attachments {
		if a.URL != "" {
			attachments = append(attachments, agent.Attachment{URL: a.URL, Name: a.Name})
		}
	}
	inlineFiles := req.ReturnFiles == "inline"

	type preparedRun struct {
		target   agc.RouteTarget
		member   resolvedGroupMember
		prompt   string
		prevSeen int
	}
	type executedRun struct {
		prep  preparedRun
		reply string
		err   string
	}

	runOne := func(ctx context.Context, prep preparedRun, includeImages bool) executedRun {
		rm := prep.member
		memberSessionKey := fmt.Sprintf("group:%s:%s", roomID, rm.Input.ID)

		memberCtx := ctx
		if rm.Model != "" && rm.Model != rm.Agent.Model() {
			memberCtx = agent.WithTurnModel(memberCtx, rm.Model)
		}
		turnCtx, turnID, deny := rm.Agent.AuthorizeTurn(memberCtx, bus.InboundMessage{
			Channel: channel, ChatID: memberSessionKey, UserID: chatter, PeerKind: "group",
		})
		if deny != "" {
			return executedRun{prep: prep, err: deny}
		}

		collector := &usage.Collector{}
		turnCtx = usage.WithCollector(turnCtx, collector)

		wsBefore := s.snapshotWorkspace(turnCtx, rm.Agent.Name(), "", memberSessionKey)
		promptText := prep.prompt
		var attachmentPaths []string
		var photoURLs []string
		if includeImages {
			if len(attachments) > 0 {
				attachmentPaths = rm.Agent.WriteSessionAttachments(turnCtx, memberSessionKey, "", attachments)
				if len(attachmentPaths) > 0 {
					var b strings.Builder
					for _, p := range attachmentPaths {
						b.WriteString("[Attached: /workspace/")
						b.WriteString(p)
						b.WriteString("]\n")
					}
					b.WriteString(promptText)
					promptText = b.String()
				}
			}
			photoURLs = allImages
		}

		writeEvent(groupSSEEvent{
			Type:    "member_started",
			RoomID:  roomID,
			AgentID: rm.Input.ID,
			Name:    rm.Input.Name,
			CanPlan: prep.target.CanPlan,
		})

		msg := bus.InboundMessage{
			Channel:   channel,
			ChatID:    memberSessionKey,
			UserID:    chatter,
			Text:      promptText,
			PeerKind:  "group",
			PhotoURLs: photoURLs,
		}

		var rawStreamed strings.Builder
		var emittedCleanLen int
		roundOpen := false
		var turnErr string

		emitVisibleDelta := func(chunk string) {
			if chunk == "" {
				return
			}
			if !roundOpen && rawStreamed.Len() > 0 {
				chunk = "\n\n" + chunk
			}
			roundOpen = true
			rawStreamed.WriteString(chunk)

			if !prep.target.CanPlan {
				writeEvent(groupSSEEvent{
					Type:    "content",
					RoomID:  roomID,
					AgentID: rm.Input.ID,
					Content: chunk,
				})
				return
			}

			// When `can_plan == true`, suppress any leading `<agc-plan ... />` directive
			// so silent scheduling never flashes raw XML tags in the user's UI.
			full := rawStreamed.String()
			trimmedLeft := strings.TrimLeft(full, " \t\r\n`")
			if strings.HasPrefix(trimmedLeft, "<") && len(trimmedLeft) < len("<agc-plan") {
				return
			}
			if strings.HasPrefix(strings.ToLower(trimmedLeft), "<agc-plan") {
				return
			}
			// Hold back a trailing partial `<agc-plan` fragment at the end of the buffer.
			visible := full
			if idx := strings.LastIndex(full, "<"); idx >= 0 {
				tail := strings.ToLower(full[idx:])
				if strings.HasPrefix("<agc-plan", tail) || strings.HasPrefix(tail, "<agc-plan") {
					visible = full[:idx]
				}
			}
			if len(visible) > emittedCleanLen {
				delta := visible[emittedCleanLen:]
				emittedCleanLen = len(visible)
				writeEvent(groupSSEEvent{
					Type:    "content",
					RoomID:  roomID,
					AgentID: rm.Input.ID,
					Content: delta,
				})
			}
		}

		reply := runAgentTurn(turnCtx, rm.Agent, msg, func(evt agent.ChatEvent) {
			switch evt.Type {
			case "error":
				turnErr = eventMessage(evt)
			case "content_delta":
				if d, _ := evt.Data["delta"].(string); d != "" {
					emitVisibleDelta(d)
				}
			case "content":
				if c, _ := evt.Data["content"].(string); !roundOpen && strings.TrimSpace(c) != "" {
					emitVisibleDelta(replyTextFor(msg, c))
				}
				roundOpen = false
			case "tool_call", "tool_result":
				id, _ := evt.Data["id"].(string)
				name, _ := evt.Data["name"].(string)
				step := &chunkTool{ID: id, Name: name, Status: "running"}
				if evt.Type == "tool_result" {
					step.Status = "done"
					result, _ := evt.Data["result"].(string)
					step.Result, step.Truncated = clipToolDetail(result)
				} else {
					args, _ := evt.Data["arguments"].(string)
					step.Arguments, step.Truncated = clipToolDetail(args)
				}
				roundOpen = false
				writeEvent(groupSSEEvent{
					Type:    evt.Type,
					RoomID:  roomID,
					AgentID: rm.Input.ID,
					Tool:    step,
				})
			}
		}, writePing)

		if u := usageFromCollector(collector); u.TotalTokens > 0 || u.ModelCalls > 0 {
			writeEvent(groupSSEEvent{
				Type:    "usage",
				RoomID:  roomID,
				AgentID: rm.Input.ID,
				TurnID:  turnID,
				Model:   rm.Model,
				Usage:   &u,
			})
		}

		if turnErr != "" {
			return executedRun{prep: prep, err: turnErr}
		}
		if ctx.Err() != nil {
			return executedRun{prep: prep, err: ctx.Err().Error()}
		}

		if files := s.turnFiles(turnCtx, r, rm.Agent.Name(), "", memberSessionKey, wsBefore, reply, attachmentPaths, inlineFiles); len(files) > 0 {
			writeEvent(groupSSEEvent{
				Type:    "files",
				RoomID:  roomID,
				AgentID: rm.Input.ID,
				Files:   files,
			})
		}

		return executedRun{prep: prep, reply: reply}
	}

	batch := started.Dispatch
	firstWave := true
	steps := 0

	for len(batch) > 0 && steps < groupChatMaxSteps && r.Context().Err() == nil {
		// Prepare every target in this batch sequentially so `seen` cursors advance cleanly.
		prepared := make([]preparedRun, 0, len(batch))
		var skippedNext []agc.RouteTarget
		for _, target := range batch {
			rm, ok := byID[target.MemberID]
			if !ok {
				continue
			}
			prepRes, err := eng.PrepareMemberTurn(r.Context(), agc.PrepareMemberTurnInput{
				State:                    state,
				Target:                   target,
				NowSecs:                  uint64(time.Now().Unix()),
				DirectMessagingAvailable: false,
			})
			if err != nil {
				writeEvent(groupSSEEvent{
					Type:    "error",
					RoomID:  roomID,
					Code:    "agc_prepare_error",
					Message: err.Error(),
				})
				break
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

		// Execute single target directly, or multiple targets in parallel goroutines.
		results := make([]executedRun, len(prepared))
		if len(prepared) == 1 {
			results[0] = runOne(r.Context(), prepared[0], firstWave)
		} else {
			var wg sync.WaitGroup
			for i, p := range prepared {
				wg.Add(1)
				go func(idx int, item preparedRun) {
					defer wg.Done()
					results[idx] = runOne(r.Context(), item, firstWave)
				}(i, p)
			}
			wg.Wait()
		}
		firstWave = false
		steps += len(prepared)

		if r.Context().Err() != nil {
			break
		}

		// Commit every result through agc.wasm and collect the next dispatch batch.
		var nextBatch []agc.RouteTarget
		for _, res := range results {
			now := uint64(time.Now().Unix())
			if res.err != "" {
				failRes, err := eng.FailMemberTurn(r.Context(), agc.FailMemberTurnInput{
					State:    state,
					Target:   res.prep.target,
					PrevSeen: res.prep.prevSeen,
					Error:    res.err,
					NowSecs:  now,
				})
				if err != nil {
					writeEvent(groupSSEEvent{
						Type:    "error",
						RoomID:  roomID,
						Code:    "agc_fail_error",
						Message: err.Error(),
					})
					continue
				}
				state = failRes.State
				if failRes.Outcome == "failover" && failRes.FailoverTo != nil {
					writeEvent(groupSSEEvent{
						Type:          "leader_failover",
						RoomID:        roomID,
						FailedAgentID: res.prep.target.MemberID,
						NextLeaderID:  *failRes.FailoverTo,
						Reason:        res.err,
					})
				} else {
					writeEvent(groupSSEEvent{
						Type:    "member_error",
						RoomID:  roomID,
						AgentID: res.prep.target.MemberID,
						Code:    codeAgentError,
						Message: res.err,
					})
				}
				nextBatch = append(nextBatch, failRes.NextDispatch...)
				continue
			}

			compRes, err := eng.CompleteMemberTurn(r.Context(), agc.CompleteMemberTurnInput{
				State:               state,
				Target:              res.prep.target,
				PrevSeen:            res.prep.prevSeen,
				ReplyText:           res.reply,
				NowSecs:             now,
				MaxRetainedMessages: &maxKeep,
			})
			if err != nil {
				writeEvent(groupSSEEvent{
					Type:    "error",
					RoomID:  roomID,
					Code:    "agc_complete_error",
					Message: err.Error(),
				})
				continue
			}
			state = compRes.State

			switch compRes.Outcome {
			case "plan_silent":
				writeEvent(groupSSEEvent{
					Type:   "plan_executed",
					RoomID: roomID,
					Plan:   compRes.Plan,
				})
			case "plan_with_text":
				if compRes.Message != nil {
					writeEvent(groupSSEEvent{
						Type:      "member_finished",
						RoomID:    roomID,
						AgentID:   res.prep.target.MemberID,
						MessageID: compRes.Message.ID,
						Text:      compRes.Message.Text,
					})
				}
				writeEvent(groupSSEEvent{
					Type:   "plan_executed",
					RoomID: roomID,
					Plan:   compRes.Plan,
				})
			case "pass":
				writeEvent(groupSSEEvent{
					Type:    "member_passed",
					RoomID:  roomID,
					AgentID: res.prep.target.MemberID,
				})
			case "message":
				if compRes.Message != nil {
					writeEvent(groupSSEEvent{
						Type:      "member_finished",
						RoomID:    roomID,
						AgentID:   res.prep.target.MemberID,
						MessageID: compRes.Message.ID,
						Text:      compRes.Message.Text,
					})
				}
			}
			nextBatch = append(nextBatch, compRes.NextDispatch...)
		}

		if err := s.saveGroupState(r.Context(), ownerKey, roomID, state); err != nil {
			slog.Warn("group chat: failed to persist step state", "room", roomID, "error", err)
		}
		batch = nextBatch
	}

	sseMu.Lock()
	fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
	sseMu.Unlock()
}
