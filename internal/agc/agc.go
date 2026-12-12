// Package agc is a thin, CGO-free Go SDK over the single Rust `agc-core` WebAssembly module.
//
// All group routing, silent `<agc-plan>` scheduling, member health circuit breaking,
// leader failover, incremental context projection, and direct-delegation guardrails
// execute inside the embedded `agc.wasm` binary via wazero. Safe for concurrent use
// and stateless K8s multi-replica deployments.
package agc

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

//go:embed agc.wasm
var embeddedWasm []byte

const (
	DefaultMaxSteps            = 24
	DefaultMaxRetainedMessages = 60
	DefaultMaxHops             = 6
)

var (
	defaultOnce   sync.Once
	defaultEngine *Engine
	defaultErr    error

	planTagRe = regexp.MustCompile("(?is)`*<agc-plan\\b[^>]*?/?>`*")
)

// Default returns the process-wide lazy singleton AGC engine backed by the
// embedded `agc.wasm` module. Shared across `/v1/group-chat` and web group chat
// so the WASM binary is compiled only once per process.
func Default() (*Engine, error) {
	defaultOnce.Do(func() {
		defaultEngine, defaultErr = New(context.Background())
	})
	return defaultEngine, defaultErr
}

// FilterStreamingText removes complete `<agc-plan ... />` directives and holds
// back incomplete `<agc-plan` or `[PASS]` prefixes while streaming so internal
// AGC control tokens never flash in end-user UIs or SSE streams.
func FilterStreamingText(raw string, canPlan bool) string {
	if raw == "" {
		return ""
	}
	text := raw
	if canPlan || strings.Contains(strings.ToLower(text), "<agc-plan") {
		text = planTagRe.ReplaceAllString(text, "")
		// Hold back any leading backticks or incomplete `<agc-plan` prefix when planning.
		trimmedLeft := strings.TrimLeft(text, " \t\r\n`")
		if trimmedLeft == "" {
			return ""
		}
		if strings.HasPrefix(trimmedLeft, "<") {
			lowerLeft := strings.ToLower(trimmedLeft)
			if (len(lowerLeft) < len("<agc-plan") && strings.HasPrefix("<agc-plan", lowerLeft)) ||
				strings.HasPrefix(lowerLeft, "<agc-plan") {
				return ""
			}
		}
		if idx := strings.LastIndex(text, "<"); idx >= 0 {
			tail := strings.ToLower(text[idx:])
			if (len(tail) < len("<agc-plan") && strings.HasPrefix("<agc-plan", tail)) ||
				strings.HasPrefix(tail, "<agc-plan") {
				cut := idx
				for cut > 0 && text[cut-1] == '`' {
					cut--
				}
				text = text[:cut]
			}
		}
		text = strings.TrimLeft(text, " \t\r\n")
	}

	// Suppress `[PASS]` (and partial prefixes while streaming) when it is the
	// entire reply so a passing member never flashes `[PASS]` in the chat UI.
	trimmed := strings.TrimSpace(text)
	if trimmed != "" {
		upper := strings.ToUpper(trimmed)
		if upper == "[PASS]" || (len(upper) < len("[PASS]") && strings.HasPrefix("[PASS]", upper)) {
			return ""
		}
	}
	return text
}

// Engine executes AGC coordination operations inside pooled wazero instances.
type Engine struct {
	rt       wazero.Runtime
	compiled wazero.CompiledModule
	pool     sync.Pool
	mu       sync.Mutex
	closed   bool
}

// New creates a new AGC WASM engine using the embedded `agc.wasm` binary.
func New(ctx context.Context) (*Engine, error) {
	return NewFromBytes(ctx, embeddedWasm)
}

// NewFromBytes creates an AGC WASM engine from a custom `agc.wasm` byte slice.
func NewFromBytes(ctx context.Context, wasmBytes []byte) (*Engine, error) {
	rt := wazero.NewRuntime(ctx)
	compiled, err := rt.CompileModule(ctx, wasmBytes)
	if err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("agc: compile wasm: %w", err)
	}
	return &Engine{
		rt:       rt,
		compiled: compiled,
	}, nil
}

// Close releases the underlying wazero runtime and all pooled instances.
func (e *Engine) Close(ctx context.Context) error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	e.mu.Unlock()
	return e.rt.Close(ctx)
}

type wasmInstance struct {
	mod     api.Module
	alloc   api.Function
	dealloc api.Function
	call    api.Function
}

func (e *Engine) acquire(ctx context.Context) (*wasmInstance, error) {
	if v := e.pool.Get(); v != nil {
		return v.(*wasmInstance), nil
	}
	mod, err := e.rt.InstantiateModule(ctx, e.compiled, wazero.NewModuleConfig().WithName(""))
	if err != nil {
		return nil, fmt.Errorf("agc: instantiate wasm: %w", err)
	}
	allocFn := mod.ExportedFunction("agc_alloc")
	deallocFn := mod.ExportedFunction("agc_dealloc")
	callFn := mod.ExportedFunction("agc_call")
	if allocFn == nil || deallocFn == nil || callFn == nil {
		_ = mod.Close(ctx)
		return nil, errors.New("agc: wasm module missing required exports")
	}
	return &wasmInstance{
		mod:     mod,
		alloc:   allocFn,
		dealloc: deallocFn,
		call:    callFn,
	}, nil
}

func (e *Engine) release(inst *wasmInstance) {
	e.mu.Lock()
	closed := e.closed
	e.mu.Unlock()
	if closed {
		_ = inst.mod.Close(context.Background())
		return
	}
	e.pool.Put(inst)
}

type requestEnvelope struct {
	Op    string `json:"op"`
	Input any    `json:"input,omitempty"`
}

type responseEnvelope struct {
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data,omitempty"`
	Error string          `json:"error,omitempty"`
}

// Call invokes a raw AGC WASM operation with JSON input and decodes the response into out.
func (e *Engine) Call(ctx context.Context, op string, input any, out any) error {
	reqBytes, err := json.Marshal(requestEnvelope{Op: op, Input: input})
	if err != nil {
		return fmt.Errorf("agc: marshal %s: %w", op, err)
	}

	inst, err := e.acquire(ctx)
	if err != nil {
		return err
	}
	defer e.release(inst)

	reqLen := uint64(len(reqBytes))
	allocRes, err := inst.alloc.Call(ctx, reqLen)
	if err != nil {
		return fmt.Errorf("agc: alloc %s: %w", op, err)
	}
	reqPtr := uint32(allocRes[0])
	if reqPtr == 0 && reqLen > 0 {
		return fmt.Errorf("agc: wasm alloc returned null for %s", op)
	}
	defer func() {
		_, _ = inst.dealloc.Call(ctx, uint64(reqPtr), reqLen)
	}()

	if reqLen > 0 && !inst.mod.Memory().Write(reqPtr, reqBytes) {
		return fmt.Errorf("agc: write request memory out of range for %s", op)
	}

	callRes, err := inst.call.Call(ctx, uint64(reqPtr), reqLen)
	if err != nil {
		return fmt.Errorf("agc: call %s: %w", op, err)
	}
	packed := callRes[0]
	resPtr := uint32(packed >> 32)
	resLen := uint32(packed & 0xffffffff)
	if resPtr == 0 || resLen == 0 {
		return fmt.Errorf("agc: empty response for %s", op)
	}
	defer func() {
		_, _ = inst.dealloc.Call(ctx, uint64(resPtr), uint64(resLen))
	}()

	resBytes, ok := inst.mod.Memory().Read(resPtr, resLen)
	if !ok {
		return fmt.Errorf("agc: read response memory out of range for %s", op)
	}
	// Copy out before releasing memory back to wasm allocator.
	buf := append([]byte(nil), resBytes...)

	var env responseEnvelope
	if err := json.Unmarshal(buf, &env); err != nil {
		return fmt.Errorf("agc: decode %s envelope: %w", op, err)
	}
	if !env.OK {
		return errors.New(env.Error)
	}
	if out != nil && len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fmt.Errorf("agc: decode %s data: %w", op, err)
		}
	}
	return nil
}

// ── Domain types mirroring agc-core ─────────────────────────────────────────

type Member struct {
	ID           string         `json:"id"`
	Name         string         `json:"name"`
	Description  string         `json:"description,omitempty"`
	Instructions string         `json:"instructions,omitempty"`
	Role         string         `json:"role,omitempty"` // "lead" | "member" | "observer"
	Endpoint     map[string]any `json:"endpoint,omitempty"`
	Triggers     *MemberTriggers `json:"triggers,omitempty"`
}

type MemberTriggers struct {
	Keywords []string `json:"keywords,omitempty"`
	Patterns []string `json:"patterns,omitempty"`
}

type RoomConfig struct {
	RoutingMode   string  `json:"routing_mode"`             // "auto" | "lead" | "broadcast" | "mention_only" | "subscription"
	DispatchOrder string  `json:"dispatch_order,omitempty"` // "auto" | "sequential" | "parallel"
	LeadMemberID  *string `json:"lead_member_id,omitempty"`
	MaxHops       uint32  `json:"max_hops,omitempty"`
	MaxParallel   int     `json:"max_parallel,omitempty"`
	StickySpeaker bool    `json:"sticky_speaker"`
	BargeIn       string  `json:"barge_in,omitempty"`
	Rules         string  `json:"rules,omitempty"`
	Workspace     *string `json:"workspace,omitempty"`
}

func DefaultRoomConfig() RoomConfig {
	return RoomConfig{
		RoutingMode:   "auto",
		DispatchOrder: "auto",
		MaxHops:       8,
		StickySpeaker: true,
		BargeIn:       "queue",
	}
}

type Sender struct {
	Kind     string  `json:"kind"` // "user" | "agent" | "system"
	ID       *string `json:"id,omitempty"`
	Name     *string `json:"name,omitempty"`
	MemberID string  `json:"member_id,omitempty"`
}

type RoomMessage struct {
	ID          string   `json:"id"`
	Sender      Sender   `json:"sender"`
	Text        string   `json:"text"`
	Attachments []string `json:"attachments,omitempty"`
	At          uint64   `json:"at"`
	Error       bool     `json:"error,omitempty"`
	ReplyTo     *string  `json:"reply_to,omitempty"`
}

type MemberHealth struct {
	State         string `json:"state"` // "healthy" | "degraded"
	Failures      uint32 `json:"failures,omitempty"`
	LastError     string `json:"last_error,omitempty"`
	CooldownUntil uint64 `json:"cooldown_until,omitempty"`
}

type RouteTarget struct {
	MemberID  string `json:"member_id"`
	Addressed bool   `json:"addressed"`
	CanPlan   bool   `json:"can_plan"`
	Reason    string `json:"reason"`
}

type RouteDecision struct {
	Targets       []RouteTarget `json:"targets"`
	DispatchOrder string        `json:"dispatch_order"`
	HopsConsumed  uint32        `json:"hops_consumed"`
	HopLimited    bool          `json:"hop_limited"`
}

type Room struct {
	ID             string                  `json:"id"`
	Name           string                  `json:"name"`
	Description    string                  `json:"description,omitempty"`
	Config         RoomConfig              `json:"config"`
	Members        []Member                `json:"members"`
	Messages       []RoomMessage           `json:"messages"`
	Seen           map[string]int          `json:"seen"`
	HopsRemaining  uint32                  `json:"hops_remaining"`
	LastQuestionBy *string                 `json:"last_question_by,omitempty"`
	PendingQueue   []RouteTarget           `json:"pending_queue,omitempty"`
	MemberHealth   map[string]MemberHealth `json:"member_health,omitempty"`
	CreatedAt      uint64                  `json:"created_at"`
	UpdatedAt      uint64                  `json:"updated_at"`
}

type RoomState struct {
	Room          Room     `json:"room"`
	PlanningTried []string `json:"planning_tried,omitempty"`
}

type PlanSummary struct {
	PlannerID     string   `json:"planner_id"`
	Targets       []string `json:"targets"`
	DispatchOrder string   `json:"dispatch_order"`
}

type VersionInfo struct {
	Version  string `json:"version"`
	Protocol uint32 `json:"protocol"`
}

type BeginUserTurnInput struct {
	State               RoomState `json:"state"`
	Text                string    `json:"text"`
	ReplyTo             *string   `json:"reply_to,omitempty"`
	SenderID            *string   `json:"sender_id,omitempty"`
	SenderName          *string   `json:"sender_name,omitempty"`
	MessageID           *string   `json:"message_id,omitempty"`
	NowSecs             uint64    `json:"now_secs"`
	MaxRetainedMessages *int      `json:"max_retained_messages,omitempty"`
}

type BeginUserTurnResult struct {
	State         RoomState     `json:"state"`
	Message       RoomMessage   `json:"message"`
	Decision      RouteDecision `json:"decision"`
	Dispatch      []RouteTarget `json:"dispatch"`
	DispatchOrder string        `json:"dispatch_order"`
}

type PrepareMemberTurnInput struct {
	State                     RoomState   `json:"state"`
	Target                    RouteTarget `json:"target"`
	NowSecs                   uint64      `json:"now_secs"`
	DirectMessagingAvailable  bool        `json:"direct_messaging_available"`
}

type PrepareMemberTurnResult struct {
	State        RoomState     `json:"state"`
	Skip         bool          `json:"skip"`
	Prompt       string        `json:"prompt"`
	PrevSeen     int           `json:"prev_seen"`
	NextDispatch []RouteTarget `json:"next_dispatch"`
}

type CompleteMemberTurnInput struct {
	State               RoomState   `json:"state"`
	Target              RouteTarget `json:"target"`
	PrevSeen            int         `json:"prev_seen"`
	ReplyText           string      `json:"reply_text"`
	MessageID           *string     `json:"message_id,omitempty"`
	NowSecs             uint64      `json:"now_secs"`
	MaxRetainedMessages *int        `json:"max_retained_messages,omitempty"`
}

type CompleteMemberTurnResult struct {
	State         RoomState      `json:"state"`
	Outcome       string         `json:"outcome"` // "plan_silent" | "plan_with_text" | "pass" | "message"
	Message       *RoomMessage   `json:"message,omitempty"`
	Plan          *PlanSummary   `json:"plan,omitempty"`
	AgentDecision *RouteDecision `json:"agent_decision,omitempty"`
	NextDispatch  []RouteTarget  `json:"next_dispatch"`
	DispatchOrder string         `json:"dispatch_order"`
}

type FailMemberTurnInput struct {
	State     RoomState   `json:"state"`
	Target    RouteTarget `json:"target"`
	PrevSeen  int         `json:"prev_seen"`
	Error     string      `json:"error"`
	MessageID *string     `json:"message_id,omitempty"`
	NowSecs   uint64      `json:"now_secs"`
}

type FailMemberTurnResult struct {
	State        RoomState     `json:"state"`
	Outcome      string        `json:"outcome"` // "failover" | "error"
	FailoverTo   *string       `json:"failover_to,omitempty"`
	ErrorMessage *RoomMessage  `json:"error_message,omitempty"`
	NextDispatch []RouteTarget `json:"next_dispatch"`
}

type DirectRequest struct {
	FromAgent string   `json:"from_agent"`
	ToAgent   string   `json:"to_agent"`
	Query     string   `json:"query"`
	Context   *string  `json:"context,omitempty"`
	RoomID    *string  `json:"room_id,omitempty"`
	Depth     uint32   `json:"depth"`
	CallChain []string `json:"call_chain,omitempty"`
}

type DirectCheckResult struct {
	Depth     uint32   `json:"depth"`
	CallChain []string `json:"call_chain"`
}

// ── Thin typed wrappers ─────────────────────────────────────────────────────

func (e *Engine) Version(ctx context.Context) (VersionInfo, error) {
	var out VersionInfo
	err := e.Call(ctx, "version", map[string]any{}, &out)
	return out, err
}

func (e *Engine) BeginUserTurn(ctx context.Context, in BeginUserTurnInput) (BeginUserTurnResult, error) {
	var out BeginUserTurnResult
	err := e.Call(ctx, "begin_user_turn", in, &out)
	return out, err
}

func (e *Engine) PrepareMemberTurn(ctx context.Context, in PrepareMemberTurnInput) (PrepareMemberTurnResult, error) {
	var out PrepareMemberTurnResult
	err := e.Call(ctx, "prepare_member_turn", in, &out)
	return out, err
}

func (e *Engine) CompleteMemberTurn(ctx context.Context, in CompleteMemberTurnInput) (CompleteMemberTurnResult, error) {
	var out CompleteMemberTurnResult
	err := e.Call(ctx, "complete_member_turn", in, &out)
	return out, err
}

func (e *Engine) FailMemberTurn(ctx context.Context, in FailMemberTurnInput) (FailMemberTurnResult, error) {
	var out FailMemberTurnResult
	err := e.Call(ctx, "fail_member_turn", in, &out)
	return out, err
}

func (e *Engine) StripPlanTags(ctx context.Context, text string) (string, error) {
	var out struct {
		Text string `json:"text"`
	}
	err := e.Call(ctx, "strip_plan_tags", map[string]any{"text": text}, &out)
	return out.Text, err
}

func (e *Engine) DirectCheck(ctx context.Context, req DirectRequest, resolvedTargetID string, maxDepth *uint32) (DirectCheckResult, error) {
	in := map[string]any{
		"request":            req,
		"resolved_target_id": resolvedTargetID,
	}
	if maxDepth != nil {
		in["max_depth"] = *maxDepth
	}
	var out DirectCheckResult
	err := e.Call(ctx, "direct_check", in, &out)
	return out, err
}

func (e *Engine) BuildDirectPrompt(ctx context.Context, fromName, toName, query string, bgContext, roomName *string) (string, error) {
	in := map[string]any{
		"from_name": fromName,
		"to_name":   toName,
		"query":     query,
	}
	if bgContext != nil {
		in["context"] = *bgContext
	}
	if roomName != nil {
		in["room_name"] = *roomName
	}
	var out struct {
		Prompt string `json:"prompt"`
	}
	err := e.Call(ctx, "build_direct_prompt", in, &out)
	return out.Prompt, err
}
