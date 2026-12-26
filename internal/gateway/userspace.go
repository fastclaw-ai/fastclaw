package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fastclaw-ai/fastclaw/internal/agent"
	"github.com/fastclaw-ai/fastclaw/internal/buildinfo"
	"github.com/fastclaw-ai/fastclaw/internal/bus"
	"github.com/fastclaw-ai/fastclaw/internal/config"
	"github.com/fastclaw-ai/fastclaw/internal/plugin"
	"github.com/fastclaw-ai/fastclaw/internal/provider"
	coderuntime "github.com/fastclaw-ai/fastclaw/internal/runtime"
	"github.com/fastclaw-ai/fastclaw/internal/sandbox"
	"github.com/fastclaw-ai/fastclaw/internal/scope"
	"github.com/fastclaw-ai/fastclaw/internal/session"
	"github.com/fastclaw-ai/fastclaw/internal/skills"
	"github.com/fastclaw-ai/fastclaw/internal/store"
	"github.com/fastclaw-ai/fastclaw/internal/usage"
	"github.com/fastclaw-ai/fastclaw/internal/usermodels"
	"github.com/fastclaw-ai/fastclaw/internal/users"
	"github.com/fastclaw-ai/fastclaw/internal/workspace"
)

// loadAgentSkillEntries collects the agent-scope skills.entries rows for
// the given agents. Mirrors the same logic in the HTTP layer; kept here so
// the runtime gateway never imports the setup handlers package. Callers
// pass only the agents they are about to build: an on-demand UserSpace
// must not issue one query per agent the account owns.
func loadAgentSkillEntries(ctx context.Context, st store.Store, agentIDs []string) map[string]map[string]config.SkillEntryCfg {
	if st == nil {
		return nil
	}
	out := map[string]map[string]config.SkillEntryCfg{}
	for _, id := range agentIDs {
		rec, err := st.GetConfigByName(ctx, store.KindSetting, "", id, "skills.entries")
		if err != nil || rec == nil || len(rec.Data) == 0 {
			continue
		}
		blob, _ := json.Marshal(rec.Data)
		var entries map[string]config.SkillEntryCfg
		if json.Unmarshal(blob, &entries) == nil && len(entries) > 0 {
			out[id] = entries
		}
	}
	return out
}

// ensureAgentHome idempotently creates the agent's local FS layout. Only
// `skills/` (FS-materialized SKILL.md bundles) and `memory/` (compaction
// dumps history JSONL here for audit / recovery) live on disk; identity
// files, session messages, and MEMORY.md are all in the DB.
func ensureAgentHome(rc config.ResolvedAgent) {
	if rc.Home == "" {
		return
	}
	for _, dir := range []string{
		rc.Home,
		filepath.Join(rc.Home, "skills"),
		filepath.Join(rc.Home, "memory", "logs"),
	} {
		_ = os.MkdirAll(dir, 0o755)
	}
}

// globalSkillsDirPath returns ~/.fastclaw/skills.
func globalSkillsDirPath() (string, error) {
	home, err := config.HomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "skills"), nil
}

// buildSystemSandboxPool constructs the gateway-wide sandbox pool from
// the system-scope sandbox config. Returns nil when sandbox is not
// enabled at system scope (each user space then attaches no pool, and
// exec falls back to per-agent path roots).
//
// Lives at gateway scope, not per-UserSpace. The previous design built
// one pool per user, which (a) duplicated docker pools across users
// sharing the same image, and (b) left ad-hoc UserSpaces (notably the
// `app_user` identity that API-key callers get switched to) without
// any pool — those UserSpaces have zero of their own agents, so the
// per-user builder ran with `resolved=[]` and produced nil. Lazy-
// injected agents (super_admin chat, app-mode access) then ran exec
// with sandbox Enabled but no executor and surfaced "sandbox required
// but no executor available" to the user. Pulling the pool up to
// gateway scope makes the borrow path the default for every UserSpace.
func buildSystemSandboxPool(cfg config.SandboxCfg, ws workspace.Store) sandbox.ExecutorPool {
	buildinfo.SetSandboxEnforceSetting(cfg.Enabled && cfg.Enforce)
	if !cfg.Enabled {
		return nil
	}
	var inner sandbox.ExecutorPool
	home, _ := config.HomeDir()
	// Prefer the per-backend image field (DockerImage / E2BTemplate /
	// BoxliteSnapshot); fall back to the legacy shared Image slot for
	// configs predating the split.
	switch cfg.Backend {
	case "e2b":
		apiKey := cfg.E2BKey
		if apiKey == "" {
			apiKey = os.Getenv("E2B_API_KEY")
		}
		template := cfg.E2BTemplate
		if template == "" {
			template = cfg.Image
		}
		if template == "" {
			template = "base"
		}
		inner = sandbox.NewE2BExecutorPool(apiKey, template, home, 30*time.Minute)
		slog.Info("system sandbox executor pool created",
			"backend", "e2b", "template", template)
	case "boxlite":
		secret := cfg.BoxliteKey
		if secret == "" {
			secret = os.Getenv("BOXLITE_API_KEY")
		}
		snapshot := cfg.BoxliteSnapshot
		if snapshot == "" {
			snapshot = cfg.Image
		}
		inner = sandbox.NewBoxliteExecutorPool(
			cfg.BoxliteURL,
			cfg.BoxlitePrefix,
			secret,
			snapshot,
			home,
			30*time.Minute,
		)
		slog.Info("system sandbox executor pool created",
			"backend", "boxlite", "image", snapshot, "url", cfg.BoxliteURL)
	default:
		image := cfg.DockerImage
		if image == "" {
			image = cfg.Image
		}
		policy := &sandbox.Policy{NetMode: cfg.Network}
		inner = sandbox.NewDockerExecutorPool(image, home, policy)
		slog.Info("system sandbox executor pool created",
			"backend", "docker", "network", cfg.Network)
	}
	idle := time.Duration(cfg.IdleTTLSec) * time.Second
	if idle <= 0 {
		idle = 10 * time.Minute
	}
	lp := sandbox.NewLifecyclePool(inner, idle, 30*time.Second)
	if ws != nil {
		lp.SetWorkspace(ws)
	}
	lp.Start()
	slog.Info("system sandbox lifecycle pool enabled",
		"idleTTL", idle, "hydrate", ws != nil)
	return lp
}

// attachSandboxToAgents wires the gateway's shared sandbox pool to every
// agent in `agentMgr`. When `systemPool` is nil (sandbox disabled or
// not configured at system scope), hosted deployments fall back to the
// path-only mode: each agent's file tools are restricted to its own
// workspace dir. Self-hosted installs intentionally keep direct host file
// access in this case; without a sandbox the operator's machine is the
// execution environment, and requests such as listing ~/Desktop must work.
//
// Pool ownership stays at the gateway: UserSpace eviction MUST NOT
// close the pool. The returned reference is the same pointer the
// gateway holds — kept on UserSpace.SandboxPool so per-request hot
// paths (EnsureAgent for lazy-injected agents) can pick it up without
// reaching back into the gateway.
func attachSandboxToAgents(
	systemPool sandbox.ExecutorPool,
	userID string,
	resolved []config.ResolvedAgent,
	agentMgr *agent.Manager,
) sandbox.ExecutorPool {
	if systemPool != nil {
		for _, ag := range agentMgr.All() {
			ag.SetSandboxPool(systemPool)
		}
		if buildinfo.IsSandboxEnforced() {
			slog.Info("sandbox attached (enforced): all exec routed into sandbox", "user", userID)
		} else {
			slog.Info("sandbox attached (optional): host exec stays default, exec(sandbox:true) opts in per call", "user", userID)
		}
		return systemPool
	}
	if pathSandboxRequired() {
		for _, rc := range resolved {
			if rc.Workspace == "" {
				continue
			}
			_ = os.MkdirAll(rc.Workspace, 0o755)
			if ag := agentMgr.AgentByID(rc.ID); ag != nil {
				ag.ToolRegistry().SetSandboxRoot(rc.Workspace)
			}
		}
		slog.Info("path sandbox enabled (no system pool configured)", "user", userID)
	} else {
		slog.Info("host file access enabled (self-hosted, no system pool configured)", "user", userID)
	}
	return nil
}

func pathSandboxRequired() bool {
	return buildinfo.IsHostedDeploy()
}

// assembleConfig reads the namespaced settings rows and the scope-merged
// providers/channels for an (account, agent) and projects them into a
// runtime config.Config. Pass userID="" / agentID="" to skip those layers
// (agent boot uses the user-only view; system-only is for super_admin
// dashboards).
//
// Each setting namespace is its own configs row. assembleConfig
// reads them all in parallel-conceptually-but-serially-for-simplicity;
// the per-namespace cost is one indexed point lookup.
func assembleConfig(ctx context.Context, st store.Store, userID, agentID string) (*config.Config, error) {
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{},
		Channels:  map[string]config.ChannelConfig{},
	}
	if st == nil {
		return cfg, nil
	}
	if err := scope.SettingInto(ctx, st, NSAgentDefaults, userID, agentID, &cfg.Agents.Defaults); err != nil {
		return nil, err
	}
	if err := scope.SettingInto(ctx, st, NSSandbox, userID, agentID, &cfg.Sandbox); err != nil {
		return nil, err
	}
	if err := scope.SettingInto(ctx, st, NSObjectStore, userID, agentID, &cfg.ObjectStore); err != nil {
		return nil, err
	}
	if err := scope.SettingInto(ctx, st, NSHooks, userID, agentID, &cfg.Hooks); err != nil {
		return nil, err
	}
	if err := scope.SettingInto(ctx, st, NSPlugins, userID, agentID, &cfg.Plugins); err != nil {
		return nil, err
	}
	if err := scope.SettingInto(ctx, st, NSTaskQueue, userID, agentID, &cfg.TaskQueue); err != nil {
		return nil, err
	}
	if err := scope.SettingInto(ctx, st, NSToolProviders, userID, agentID, &cfg.ToolProviders); err != nil {
		return nil, err
	}
	if err := scope.SettingInto(ctx, st, NSToolCategories, userID, agentID, &cfg.Tools); err != nil {
		return nil, err
	}
	if err := scope.SettingInto(ctx, st, NSSkillsInstall, userID, agentID, &cfg.Skills.Install); err != nil {
		return nil, err
	}
	if err := scope.SettingInto(ctx, st, NSSkillsEntries, userID, agentID, &cfg.Skills.Entries); err != nil {
		return nil, err
	}
	// Per-agent skill env overrides persist as one scope=agent row each
	// at name=skills.entries. They are NOT collected here: loadUserSpace
	// and EnsureAgent add the rows for exactly the agents they build, so
	// assembling an account's config costs the same with 5 agents or 5000.
	if agentID != "" {
		if entries := loadAgentSkillEntries(ctx, st, []string{agentID}); len(entries) > 0 {
			cfg.Skills.AgentEntries = entries
		}
	}
	if err := scope.SettingInto(ctx, st, NSMemory, userID, agentID, &cfg.Memory); err != nil {
		return nil, err
	}
	if err := scope.SettingInto(ctx, st, NSWorkspaceHistory, userID, agentID, &cfg.WorkspaceHistory); err != nil {
		return nil, err
	}
	if err := scope.SettingInto(ctx, st, NSPrivacy, userID, agentID, &cfg.Privacy); err != nil {
		return nil, err
	}
	if err := scope.SettingInto(ctx, st, NSSkillsLearner, userID, agentID, &cfg.SkillsLearner); err != nil {
		return nil, err
	}
	if err := scope.SettingInto(ctx, st, NSHeartbeat, userID, agentID, &cfg.Heartbeat); err != nil {
		return nil, err
	}
	if err := scope.SettingInto(ctx, st, NSTeams, userID, agentID, &cfg.Teams); err != nil {
		return nil, err
	}
	if err := scope.SettingInto(ctx, st, NSBindings, userID, agentID, &cfg.Bindings); err != nil {
		return nil, err
	}
	provs, err := scope.Providers(ctx, st, userID, agentID)
	if err != nil {
		return nil, err
	}
	for k, v := range provs {
		cfg.Providers[k] = v
	}
	chs, err := scope.Channels(ctx, st, userID, agentID)
	if err != nil {
		return nil, err
	}
	for k, v := range chs {
		cfg.Channels[k] = v
	}
	return cfg, nil
}

// UserSpace holds the per-user runtime: their config snapshot, LLM
// provider, agent manager, and a sandbox pool reference. Lazy-loaded
// on first auth.
//
// SandboxPool is BORROWED from the gateway — every UserSpace shares
// the same pointer (or nil, when sandbox is disabled at system scope).
// Eviction must not call CloseAll on it; the gateway owns the
// lifecycle and tears it down once on shutdown.
type UserSpace struct {
	UserID      string
	Config      *config.Config
	Provider    provider.Provider
	Agents      *agent.Manager
	SandboxPool sandbox.ExecutorPool
	// PluginMgr is borrowed from the gateway (process-wide singleton).
	// Held here so EnsureAgent — the foreign-agent attach path — can
	// register hook plugins onto the lazy-built agent without
	// reaching back into the gateway. Nil when systemPlugins is off.
	PluginMgr *plugin.Manager
	// ProjectRuntime is borrowed from the gateway; held so EnsureAgent's
	// lazy-built agents also gain the coding-agent preview tools. Nil
	// when no runtime is configured.
	ProjectRuntime *coderuntime.Manager
	// AppOwnerUserID is set when this space belongs to an app_user (an
	// end-user namespace minted for an API key). It names the account
	// that owns the app — and therefore the agents the end-user talks to.
	// Agents owned by that account are treated as the space's own agents
	// rather than foreign ones (owner model/provider config always applies).
	AppOwnerUserID string
	// OnDemand is true when the account owns more agents than
	// eagerAgentLimit. Only pinned agents are built at load; everything
	// else is attached on first use and dropped again when idle.
	OnDemand bool
	// pinned lists agents that must stay loaded in an on-demand space:
	// agents bound to IM channels and agents with enabled cron jobs.
	pinned map[string]bool

	mu sync.Mutex
}

// defaultEagerAgentLimit is how many owned agents a UserSpace builds
// eagerly. Self-hosted installs and ordinary accounts stay well under
// it and keep loading every agent up front; an app that provisions an
// agent per end-user crosses it and switches to on-demand loading.
const defaultEagerAgentLimit = 50

// eagerAgentLimit returns the eager-load ceiling, overridable through
// FASTCLAW_EAGER_AGENT_LIMIT (0 forces on-demand loading for everyone).
func eagerAgentLimit() int {
	if v := strings.TrimSpace(os.Getenv("FASTCLAW_EAGER_AGENT_LIMIT")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return defaultEagerAgentLimit
}

// IsPinned reports whether agentID must stay loaded in this space.
// pinned is fixed at load, so this takes no lock — it runs inside
// Manager.EvictIdle, which holds the manager lock, and must not order
// against sp.mu (EnsureAgent takes sp.mu, then the manager lock).
func (sp *UserSpace) IsPinned(agentID string) bool {
	if sp == nil {
		return false
	}
	return sp.pinned[agentID]
}

// ownsAgent reports whether rec belongs to this space's account — either
// directly or, for an app_user space, through the app owner.
func (sp *UserSpace) ownsAgent(rec *store.AgentRecord) bool {
	if rec == nil || rec.UserID == "" {
		return false
	}
	return rec.UserID == sp.UserID || (sp.AppOwnerUserID != "" && rec.UserID == sp.AppOwnerUserID)
}

// EnsureOwnedAgent attaches agentID only when this space's account owns
// it. Routing paths (cron, web chat targets) use it to load an on-demand
// agent without opening a path to arbitrary foreign agents.
func (sp *UserSpace) EnsureOwnedAgent(ctx context.Context, st store.Store, mb *bus.MessageBus, ws workspace.Store, agentID string) error {
	if sp == nil || sp.Agents == nil || agentID == "" {
		return fmt.Errorf("EnsureOwnedAgent: nil UserSpace or empty agent id")
	}
	if sp.Agents.AgentByID(agentID) != nil {
		return nil
	}
	if st == nil {
		return fmt.Errorf("EnsureOwnedAgent: store required")
	}
	rec, err := st.GetAgent(ctx, agentID)
	if err != nil || rec == nil || !sp.ownsAgent(rec) {
		return fmt.Errorf("EnsureOwnedAgent: agent %q not owned by %q", agentID, sp.UserID)
	}
	return sp.EnsureAgent(ctx, st, mb, ws, agentID)
}

// readUserScopeAgentDefaults reads the (user=X, agent=”) agents.defaults
// row raw — distinct from assembleConfig, which merges system + user and
// can't tell apart "user explicitly chose the system value" from "no
// user-scope row at all". EnsureAgent uses this to detect a chatter's
// *explicit* model preference, so it can win over owner / agent-scope
// overrides for foreign agents. Returns the zero value when there's no
// row, the row's data can't be unmarshaled, or userID is empty (system
// caller — no per-user pin to honor).
func readUserScopeAgentDefaults(ctx context.Context, st store.Store, userID string) config.AgentDefaults {
	var out config.AgentDefaults
	if userID == "" || st == nil {
		return out
	}
	rec, err := st.GetConfigByName(ctx, store.KindSetting, userID, "", NSAgentDefaults)
	if err != nil || rec == nil {
		return out
	}
	blob, err := json.Marshal(rec.Data)
	if err != nil {
		return out
	}
	_ = json.Unmarshal(blob, &out)
	return out
}

// EnsureAgent attaches an agent the user does not own to this UserSpace.
// Used by super_admin chat: the admin operates on a foreign agent under
// their own user_id namespace (sessions, memory, mem0 scope all stay
// caller-keyed) while the agent's persistent identity — system prompt,
// agent-scope config (`agents.defaults`), skills, and agent_files —
// is reused because those are agent_id-keyed in the store, not
// user_id-keyed.
//
// Idempotent: returns nil if the agent is already loaded.
func (sp *UserSpace) EnsureAgent(ctx context.Context, st store.Store, mb *bus.MessageBus, ws workspace.Store, agentID string) error {
	if sp == nil || sp.Agents == nil {
		return fmt.Errorf("EnsureAgent: nil UserSpace")
	}
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if sp.Agents.AgentByID(agentID) != nil {
		return nil
	}
	if st == nil {
		return fmt.Errorf("EnsureAgent: store required")
	}
	rec, err := st.GetAgent(ctx, agentID)
	if err != nil || rec == nil {
		return fmt.Errorf("EnsureAgent: agent %q not found", agentID)
	}
	resolved := config.ResolveAgents(sp.Config, []config.AgentEntry{{ID: rec.ID, UserID: rec.UserID, Name: rec.Name}})
	if len(resolved) != 1 {
		return fmt.Errorf("EnsureAgent: ResolveAgents returned %d entries", len(resolved))
	}
	rc := resolved[0]
	// Owner-fallback layer: when the calling UserSpace isn't the agent
	// owner (super_admin, public-link viewer, apikey-shared user), pull
	// the OWNER's user-scope settings/providers so the agent runs with
	// the credentials and model the owner actually intended. Without
	// this, a viewer with no providers of their own falls through to
	// either the system shared provider (often a free-tier key that
	// runs out) or no provider at all → 429 / "no provider configured".
	// Order: viewer's resolved cfg → owner's user-scope (this block) →
	// agent-scope `agents.defaults` → agent-scope providers. Agent-
	// scope still wins, matching the precedence the owner's own
	// loadUserSpace path uses.
	//
	// shareModelConfig (agent record) gates this: default true —
	// chatters inherit the owner's keys + model selection out of the
	// box, matching the "owner already pays for the agent, they're the
	// one sharing it" mental model. Setting it to false explicitly
	// opts out, in which case the owner-fallback + agent-scope
	// overlays are skipped entirely for chatters and they see only
	// their own user-scope + system. Owner's own loadUserSpace path
	// (sp.UserID == rec.UserID) is unaffected and still gets the full
	// agent-scope overlay. The default lives in
	// setup.agentShareModelConfig — read it via the same helper here
	// (inlined to avoid a package cycle).
	//
	// Exception: when the viewer (chatter) has *explicitly* set their
	// own user-scope agents.defaults.model row, that choice wins over
	// both the owner's user-scope and the agent-scope override —
	// "MY tokens, MY model". We detect this by reading the chatter's
	// raw row directly (not the merged cfg, which can't distinguish
	// "explicit user-scope = system default" from "no user-scope row")
	// and re-pin the field after the overlay chain. Only Model is
	// pinned today — fields like MaxTokens / Temp / Thinking still
	// fall through the owner/agent overlays since the chatter doesn't
	// have UI to set them per-agent.
	chatterPin := readUserScopeAgentDefaults(ctx, st, sp.UserID)
	// An app_user's agents belong to the app owner; they are the space's
	// own agents, not foreign ones, so the owner's config always applies.
	isForeign := rec.UserID != "" && !sp.ownsAgent(rec)
	// Default true when the key is absent — keep aligned with
	// setup.agentShareModelConfig.
	shareCfg := true
	if v, ok := rec.Config["shareModelConfig"].(bool); ok {
		shareCfg = v
	}
	applyOwnerOverlays := !isForeign || shareCfg
	// The owner's user-scope settings and providers aren't in this space's
	// config whenever the space user isn't the owner — a foreign viewer,
	// or an app's end-user (app_user) space running the app's agent.
	if rec.UserID != "" && rec.UserID != sp.UserID && applyOwnerOverlays {
		if ownerCfg, err := assembleConfig(ctx, st, rec.UserID, ""); err == nil && ownerCfg != nil {
			ovr := ownerCfg.Agents.Defaults
			if ovr.Model != "" {
				rc.Model = ovr.Model
			}
			if ovr.MaxTokens > 0 {
				rc.MaxTokens = ovr.MaxTokens
			}
			if ovr.Temperature > 0 {
				rc.Temperature = ovr.Temperature
			}
			if ovr.MaxToolIterations > 0 {
				rc.MaxToolIterations = ovr.MaxToolIterations
			}
			if ovr.MaxParallelToolCalls > 0 {
				rc.MaxParallelToolCalls = ovr.MaxParallelToolCalls
			}
			if ovr.Thinking != "" {
				rc.Thinking = ovr.Thinking
			}
			if ovr.PolicyPreset != "" {
				rc.PolicyPreset = ovr.PolicyPreset
			}
		}
		// Pull only the owner's user-scope provider rows (not the
		// owner's full merged view) so we don't re-apply system rows
		// over the viewer's already-merged set. Owner's user-scope
		// keys then sit between viewer's user-scope and the
		// agent-scope overlay below — same precedence the owner's
		// own UserSpace would have built.
		if ownerProvs, err := scope.UserScopeProviders(ctx, st, rec.UserID); err == nil {
			for k, v := range ownerProvs {
				if rc.Providers == nil {
					rc.Providers = make(map[string]config.ProviderConfig)
				}
				rc.Providers[k] = v
			}
		}
	}
	if applyOwnerOverlays {
		if cfgRec, err := st.GetConfigByName(ctx, store.KindSetting, "", rc.ID, "agents.defaults"); err == nil && cfgRec != nil {
			var ovr config.AgentDefaults
			blob, _ := json.Marshal(cfgRec.Data)
			_ = json.Unmarshal(blob, &ovr)
			if ovr.Model != "" {
				rc.Model = ovr.Model
			}
			if ovr.MaxTokens > 0 {
				rc.MaxTokens = ovr.MaxTokens
			}
			if ovr.Temperature > 0 {
				rc.Temperature = ovr.Temperature
			}
			if ovr.MaxToolIterations > 0 {
				rc.MaxToolIterations = ovr.MaxToolIterations
			}
			if ovr.MaxParallelToolCalls > 0 {
				rc.MaxParallelToolCalls = ovr.MaxParallelToolCalls
			}
			if ovr.Thinking != "" {
				rc.Thinking = ovr.Thinking
			}
			if ovr.PolicyPreset != "" {
				rc.PolicyPreset = ovr.PolicyPreset
			}
			// Keep this overlay aligned with the owner-path equivalent in
			// loadUserSpace — missing fields silently break per-agent
			// settings for chatters who lazy-attach the agent via a
			// channel binding (e.g. wechat multi-bubble hint never fires
			// because rc.SplitReplies stays nil; chatbot persona renders
			// in agent-prompt mode because rc.PromptMode stays "").
			if ovr.PromptMode != "" {
				rc.PromptMode = ovr.PromptMode
			}
			if ovr.SplitReplies != nil {
				v := *ovr.SplitReplies
				rc.SplitReplies = &v
			}
			if ovr.AutoPersist != nil {
				v := *ovr.AutoPersist
				rc.AutoPersist = &v
			}
			if ovr.WorkspaceHistory != nil {
				v := *ovr.WorkspaceHistory
				rc.WorkspaceHistory = &v
			}
		}
	}
	if chatterPin.Model != "" {
		rc.Model = chatterPin.Model
	}
	// Overlay agent-scope providers — sp.Config.Providers carries only
	// system+user rows (assembleConfig in loadUserSpace runs with
	// agentID=""). Without this overlay, providerForAgent can't see the
	// agent's own credentials and falls back to the shared provider,
	// firing the agent's chosen model id at the wrong base URL.
	//
	// Same gate as the agents.defaults overlay above: when a chatter
	// uses a foreign agent whose owner hasn't opted into sharing,
	// agent-scope provider rows stay private to the owner. The chatter
	// runs on whatever their own user-scope providers (plus system)
	// can offer.
	if applyOwnerOverlays {
		if agentProvs, err := scope.AgentScopeProviders(ctx, st, rc.ID); err == nil {
			for k, v := range agentProvs {
				if rc.Providers == nil {
					rc.Providers = make(map[string]config.ProviderConfig)
				}
				rc.Providers[k] = v
			}
		}
	}
	if err := usermodels.Apply(ctx, st, sp.UserID, &rc); err != nil {
		return err
	}
	ensureAgentHome(rc)
	if ws != nil {
		if err := skills.HydrateSkillsDown(ctx, ws, rc.ID, filepath.Join(rc.Home, "skills")); err != nil {
			slog.Warn("skill hydrate failed", "agent", rc.ID, "error", err)
		}
	}
	// Build a one-shot skills cfg that injects this agent's own
	// agent-scope skill env (e.g. image-tool's REPLICATE_API_TOKEN)
	// into the SkillsLoader closure the new agent will use.
	//
	// Why we can't just patch sp.Config: the manager's globalSkillsCfg
	// is captured by-value at manager-construction time and again by
	// the per-agent SkillsLoader on agent build, so patching sp.Config
	// after the fact never reaches the closure. AddAgentWithSkillsCfg
	// swaps the override only for the duration of this build.
	//
	// Symptom this fixes: web chat under the agent's owner works (the
	// owner's user-space cfg already carries the agent's skill env),
	// but API calls under an apikey/app_user that lands here silently
	// fall through to whatever keyless path the skill provides (e.g.
	// image-tool → pollinations, or "no provider configured" when
	// edit mode has no free fallback).
	//
	// Scope is deliberately tight: only the agent-scope row keyed by
	// rc.ID. We do NOT pull the owner's user-scope global skill env —
	// that would leak the owner's API keys into another user's session
	// for skills they may not even be invoking.
	skillsCfg := sp.Config.Skills
	if cfgRec, err := st.GetConfigByName(ctx, store.KindSetting, "", rc.ID, "skills.entries"); err == nil && cfgRec != nil && len(cfgRec.Data) > 0 {
		blob, _ := json.Marshal(cfgRec.Data)
		var entries map[string]config.SkillEntryCfg
		if json.Unmarshal(blob, &entries) == nil && len(entries) > 0 {
			if skillsCfg.AgentEntries == nil {
				skillsCfg.AgentEntries = map[string]map[string]config.SkillEntryCfg{}
			} else {
				// Copy-on-write: don't mutate the shared map the rest
				// of UserSpace.Config still points at.
				cp := make(map[string]map[string]config.SkillEntryCfg, len(skillsCfg.AgentEntries)+1)
				for k, v := range skillsCfg.AgentEntries {
					cp[k] = v
				}
				skillsCfg.AgentEntries = cp
			}
			skillsCfg.AgentEntries[rc.ID] = entries
		}
	}
	if err := sp.Agents.AddAgentWithSkillsCfg(rc, sp.Provider, mb, skillsCfg); err != nil {
		return fmt.Errorf("EnsureAgent: add agent: %w", err)
	}
	// Same per-agent tool chains (web_search, image_gen, …) the eager
	// load path registers, so an on-demand agent has identical tools —
	// with the owner's tool settings when the owner's config applies (an
	// app's end user runs the app account's image_gen, like its models).
	if ag := sp.Agents.AgentByID(rc.ID); ag != nil {
		owner := ""
		if rec.UserID != sp.UserID && applyOwnerOverlays {
			owner = rec.UserID
		}
		registerAgentToolChains(toolConfigFor(ctx, st, sp.Config, owner, rc.ID), []*agent.Agent{ag})
	}
	if sp.SandboxPool != nil {
		if ag := sp.Agents.AgentByID(rc.ID); ag != nil {
			ag.SetSandboxPool(sp.SandboxPool)
		}
	} else if rc.Workspace != "" && pathSandboxRequired() {
		_ = os.MkdirAll(rc.Workspace, 0o755)
		if ag := sp.Agents.AgentByID(rc.ID); ag != nil {
			ag.ToolRegistry().SetSandboxRoot(rc.Workspace)
		}
	}
	// Independent of sandbox mode: hand the lazy-built agent the
	// coding-agent preview tools when a runtime is configured.
	if sp.ProjectRuntime != nil {
		if ag := sp.Agents.AgentByID(rc.ID); ag != nil {
			ag.SetProjectRuntime(sp.ProjectRuntime)
		}
	}
	// Wire hook plugins onto the freshly-attached agent. Mirrors what
	// loadUserSpace does for owner agents — without this, hook
	// plugins would only fire for the agent's owner and never for
	// chatters who reach the agent through a foreign-attach (channel
	// binding, public link, super_admin browse).
	if sp.PluginMgr != nil {
		if ag := sp.Agents.AgentByID(rc.ID); ag != nil {
			registerHookPluginsForAgent(ctx, sp.PluginMgr, st, ag)
		}
	}
	if isForeign {
		slog.Info("agent injected into foreign user space",
			"caller", sp.UserID, "agent", rc.ID, "owner", rec.UserID)
	} else {
		slog.Info("agent loaded on demand", "user", sp.UserID, "agent", rc.ID)
	}
	return nil
}

// toolConfigFor is base (system → space user, already merged) with the
// tool settings of the agent's owner (owner != "": the space user runs an
// agent whose owner's config applies) and then of the agent itself laid
// over it, category by category and provider by provider — the same
// precedence as models: the most specific layer wins. Base is returned
// as-is when there is nothing to add; it is never modified.
func toolConfigFor(ctx context.Context, st store.Store, base *config.Config, owner, agentID string) *config.Config {
	if st == nil || base == nil {
		return base
	}
	type layer struct{ uid, aid string }
	var layers []layer
	if owner != "" {
		layers = append(layers, layer{owner, ""})
	}
	if agentID != "" {
		layers = append(layers, layer{"", agentID})
		if owner != "" {
			layers = append(layers, layer{owner, agentID})
		}
	}
	var providers map[string]config.ToolProviderCfg
	var tools map[string]config.ToolCategoryCfg
	for _, l := range layers {
		var p map[string]config.ToolProviderCfg
		if readToolRow(ctx, st, NSToolProviders, l.uid, l.aid, &p) && len(p) > 0 {
			if providers == nil {
				providers = maps.Clone(base.ToolProviders)
				if providers == nil {
					providers = map[string]config.ToolProviderCfg{}
				}
			}
			maps.Copy(providers, p)
		}
		var t map[string]config.ToolCategoryCfg
		if readToolRow(ctx, st, NSToolCategories, l.uid, l.aid, &t) && len(t) > 0 {
			if tools == nil {
				tools = maps.Clone(base.Tools)
				if tools == nil {
					tools = map[string]config.ToolCategoryCfg{}
				}
			}
			maps.Copy(tools, t)
		}
	}
	if providers == nil && tools == nil {
		return base
	}
	cp := *base
	if providers != nil {
		cp.ToolProviders = providers
	}
	if tools != nil {
		cp.Tools = tools
	}
	return &cp
}

// readToolRow reads one layer's own row of a tool namespace (not merged).
func readToolRow(ctx context.Context, st store.Store, ns, uid, aid string, dst any) bool {
	rec, err := st.GetConfigByName(ctx, store.KindSetting, uid, aid, ns)
	if err != nil || rec == nil || len(rec.Data) == 0 {
		return false
	}
	blob, err := json.Marshal(rec.Data)
	if err != nil {
		return false
	}
	return json.Unmarshal(blob, dst) == nil
}

// overlayToolSettings layers an app owner's user-scope tool providers and
// tool categories between system and app_user (system → appOwner → appUser),
// mirroring how loadUserSpace inherits model providers and agent defaults.
func overlayToolSettings(ctx context.Context, st store.Store, cfg *config.Config, appOwner, userID string) {
	if st == nil || cfg == nil || appOwner == "" {
		return
	}
	var ownerProviders map[string]config.ToolProviderCfg
	if readToolRow(ctx, st, NSToolProviders, appOwner, "", &ownerProviders) && len(ownerProviders) > 0 {
		if cfg.ToolProviders == nil {
			cfg.ToolProviders = map[string]config.ToolProviderCfg{}
		}
		maps.Copy(cfg.ToolProviders, ownerProviders)
		var userProviders map[string]config.ToolProviderCfg
		if readToolRow(ctx, st, NSToolProviders, userID, "", &userProviders) && len(userProviders) > 0 {
			maps.Copy(cfg.ToolProviders, userProviders)
		}
	}
	var ownerTools map[string]config.ToolCategoryCfg
	if readToolRow(ctx, st, NSToolCategories, appOwner, "", &ownerTools) && len(ownerTools) > 0 {
		if cfg.Tools == nil {
			cfg.Tools = map[string]config.ToolCategoryCfg{}
		}
		maps.Copy(cfg.Tools, ownerTools)
		var userTools map[string]config.ToolCategoryCfg
		if readToolRow(ctx, st, NSToolCategories, userID, "", &userTools) && len(userTools) > 0 {
			maps.Copy(cfg.Tools, userTools)
		}
	}
}

func overlayAgentDefaults(dst *config.AgentDefaults, ovr config.AgentDefaults) {
	if ovr.Model != "" {
		dst.Model = ovr.Model
	}
	if ovr.MaxTokens > 0 {
		dst.MaxTokens = ovr.MaxTokens
	}
	if ovr.Temperature > 0 {
		dst.Temperature = ovr.Temperature
	}
	if ovr.MaxToolIterations > 0 {
		dst.MaxToolIterations = ovr.MaxToolIterations
	}
	if ovr.MaxParallelToolCalls > 0 {
		dst.MaxParallelToolCalls = ovr.MaxParallelToolCalls
	}
	if ovr.Thinking != "" {
		dst.Thinking = ovr.Thinking
	}
	if ovr.PolicyPreset != "" {
		dst.PolicyPreset = ovr.PolicyPreset
	}
	if ovr.PromptMode != "" {
		dst.PromptMode = ovr.PromptMode
	}
}

// loadUserSpace builds a UserSpace by:
//  1. snapshotting the system config (system_settings + system providers/
//     channels)
//  2. layering the user's own providers + channels rows on top
//  3. listing the user's agent rows from the DB
//  4. building an agent.Manager that owns those agents
//
// `systemSandboxPool` is the gateway-wide pool — borrowed, not owned,
// by the resulting UserSpace. Pass nil when sandbox is disabled at
// system scope; agents will run with path-only file roots in that
// case.
func loadUserSpace(ctx context.Context, userID string, mb *bus.MessageBus, st store.Store, ws workspace.Store, meter usage.Meter, quotaStore usage.QuotaStore, systemSandboxPool sandbox.ExecutorPool, pluginMgr *plugin.Manager, projectRuntime *coderuntime.Manager) (*UserSpace, error) {
	if userID == "" {
		return nil, fmt.Errorf("loadUserSpace: userID required")
	}
	if st == nil {
		return nil, fmt.Errorf("loadUserSpace: store required")
	}
	// An app_user belongs to a paying product account (OwnerUserID). Resolve
	// the owner up front so the app_user's space inherits the account's
	// user-scope providers and default agent settings (layer order:
	// system → appOwner → appUser → agent), allowing private end-user agents
	// to run on the product account's configured models out of the box.
	appOwner, appExternalID := "", ""
	if u, uerr := st.GetUser(ctx, userID); uerr == nil && u != nil && u.Role == users.RoleAppUser {
		appOwner = u.OwnerUserID
		appExternalID = u.ExternalID
	}

	cfg, err := assembleConfig(ctx, st, userID, "")
	if err != nil {
		return nil, fmt.Errorf("assemble config: %w", err)
	}
	if appOwner != "" {
		if ownerProvs, perr := scope.UserScopeProviders(ctx, st, appOwner); perr == nil && len(ownerProvs) > 0 {
			for k, v := range ownerProvs {
				if cfg.Providers == nil {
					cfg.Providers = make(map[string]config.ProviderConfig)
				}
				cfg.Providers[k] = v
			}
			// Re-apply any app_user-specific provider overrides on top.
			if userProvs, uperr := scope.UserScopeProviders(ctx, st, userID); uperr == nil {
				for k, v := range userProvs {
					cfg.Providers[k] = v
				}
			}
		}
		overlayAgentDefaults(&cfg.Agents.Defaults, readUserScopeAgentDefaults(ctx, st, appOwner))
		overlayAgentDefaults(&cfg.Agents.Defaults, readUserScopeAgentDefaults(ctx, st, userID))
		// Inherit the owning account's user-scope tool providers and
		// tool category chains (layer order: system → appOwner → appUser),
		// matching model providers and agent defaults so end_user-owned
		// private agents (e.g. Douchat contacts) also receive the
		// account's image_gen / video_gen / web_search / tts tools.
		overlayToolSettings(ctx, st, cfg, appOwner, userID)
	}
	config.LoadEnv().ApplyToConfig(cfg)
	config.ApplyDefaults(cfg)

	prov := newProviderFromConfig(cfg)

	// Pull the user's agents from the DB. ResolveAgents merges in the
	// system+user defaults; per-agent overrides come from the configs
	// table via the agent-scope `agents.defaults` row that the create /
	// update agent handlers write to.
	agentRecords, err := st.ListAgents(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("list agents: %w", err)
	}

	// Public agents owned by other users are NOT loaded eagerly here —
	// they get lazy-attached via UserSpace.EnsureAgent the first time
	// the chatter hits the public-agent chat URL (see resolveAgent).
	// Sessions / memory / agent_files stay keyed by the chatter's
	// user_id so each visitor gets a private history while the
	// agent identity (SOUL/IDENTITY/skills) is shared from the
	// owner's row.

	// Bindings used to live in their own kind=setting/name=bindings
	// row. After the configs schema refactor, channel rows carry
	// agent_id directly, so we synthesize Bindings from the channel
	// table itself — every row whose agent_id == one of this user's
	// owned agents contributes one Binding per Account in its data.
	cfg.Bindings = append(cfg.Bindings, bindingsFromChannelRows(ctx, st, userID, agentRecords)...)

	// Accounts with many agents (an app provisioning one per end-user)
	// load on demand: only agents that must work with nobody watching —
	// channel-bound or cron-scheduled — are built now. The rest attach
	// via EnsureAgent on first use and are evicted when idle.
	onDemand := len(agentRecords) > eagerAgentLimit()
	var pinned map[string]bool
	eager := agentRecords
	if onDemand {
		pinned = backgroundAgents(ctx, st, userID, cfg.Bindings)
		eager = make([]store.AgentRecord, 0, len(pinned))
		for _, ar := range agentRecords {
			if pinned[ar.ID] {
				eager = append(eager, ar)
			}
		}
	}
	entries := make([]config.AgentEntry, 0, len(eager))
	eagerIDs := make([]string, 0, len(eager))
	for _, ar := range eager {
		entries = append(entries, config.AgentEntry{ID: ar.ID, UserID: ar.UserID, Name: ar.Name})
		eagerIDs = append(eagerIDs, ar.ID)
	}
	if ae := loadAgentSkillEntries(ctx, st, eagerIDs); len(ae) > 0 {
		cfg.Skills.AgentEntries = ae
	}
	resolved := config.ResolveAgents(cfg, entries)
	for i := range resolved {
		// Layer the agent-scope agents.defaults on top of the
		// system→user merge that ResolveAgents already applied. We
		// read the agent-scope row directly (not via SettingInto
		// system+user, which would re-merge those layers and clobber
		// the user-scoped Model already in cfg.Agents.Defaults).
		//
		// Index into resolved (not range-by-value) so the writes
		// land on the slice element the manager later reads —
		// otherwise the agent-scope Model never reaches NewManager
		// and chat silently uses the system/user default.
		rc := &resolved[i]
		var agentOverride config.AgentDefaults
		if rec, err := st.GetConfigByName(ctx, store.KindSetting, "", rc.ID, "agents.defaults"); err == nil && rec != nil {
			blob, _ := json.Marshal(rec.Data)
			_ = json.Unmarshal(blob, &agentOverride)
			if agentOverride.Model != "" {
				rc.Model = agentOverride.Model
			}
			if agentOverride.MaxTokens > 0 {
				rc.MaxTokens = agentOverride.MaxTokens
			}
			if agentOverride.Temperature > 0 {
				rc.Temperature = agentOverride.Temperature
			}
			if agentOverride.MaxToolIterations > 0 {
				rc.MaxToolIterations = agentOverride.MaxToolIterations
			}
			if agentOverride.MaxParallelToolCalls > 0 {
				rc.MaxParallelToolCalls = agentOverride.MaxParallelToolCalls
			}
			if agentOverride.Thinking != "" {
				rc.Thinking = agentOverride.Thinking
			}
			if agentOverride.PolicyPreset != "" {
				rc.PolicyPreset = agentOverride.PolicyPreset
			}
			if agentOverride.PromptMode != "" {
				rc.PromptMode = agentOverride.PromptMode
			}
			// Per-agent WeChat split-replies — pointer semantics so
			// "absent" (no row, or row without the key) is distinct
			// from "explicitly false". Non-nil from the row means the
			// operator made a deliberate choice; nil falls through to
			// system WeChatCfg.SplitReplies later in NewAgentWithFullCfg.
			if agentOverride.SplitReplies != nil {
				v := *agentOverride.SplitReplies
				rc.SplitReplies = &v
			}
			// Per-agent autoPersist — same pointer semantics. Non-nil
			// here overrides the system/user memory.autoPersist.enabled
			// for this agent specifically. Used most by chatbot-mode
			// personas where the LLM can't write_file directly so the
			// background distill pass is the only persistence path.
			if agentOverride.AutoPersist != nil {
				v := *agentOverride.AutoPersist
				rc.AutoPersist = &v
			}
			if agentOverride.WorkspaceHistory != nil {
				v := *agentOverride.WorkspaceHistory
				rc.WorkspaceHistory = &v
			}
		}
		// Same story for providers: assembleConfig was called with
		// agentID="" so cfg.Providers (now in rc.Providers) only
		// carries system+user rows. Without this, a per-agent
		// provider key (e.g. an agent-scoped OpenRouter credential)
		// is invisible to providerForAgent, which falls back to the
		// shared provider — chat fires the agent's chosen model id
		// at the wrong base URL and gets a 400 from the wrong vendor.
		if agentProvs, err := scope.AgentScopeProviders(ctx, st, rc.ID); err == nil {
			for k, v := range agentProvs {
				if rc.Providers == nil {
					rc.Providers = make(map[string]config.ProviderConfig)
				}
				rc.Providers[k] = v
			}
		}
		if err := usermodels.Apply(ctx, st, userID, rc); err != nil {
			return nil, err
		}
		ensureAgentHome(*rc)
		if ws != nil {
			if err := skills.HydrateSkillsDown(
				ctx, ws, rc.ID, filepath.Join(rc.Home, "skills"),
			); err != nil {
				slog.Warn("skill hydrate failed", "agent", rc.ID, "error", err)
			}
		}
	}
	if ws != nil {
		if dir, gerr := globalSkillsDirPath(); gerr == nil {
			if err := skills.HydrateSkillsDown(
				ctx, ws, skills.GlobalSkillOwner, dir,
				agent.BundledSkillNames()...,
			); err != nil {
				slog.Warn("global skill hydrate failed", "error", err)
			}
		}
	}

	// Assigned once the space is built; message_agent only runs during a
	// turn, which is after that.
	var space *UserSpace
	managerOpts := []agent.ManagerOption{
		agent.WithUserID(userID),
		agent.WithGlobalSkillsCfg(cfg.Skills),
		agent.WithSessionStore(session.NewStoreAdapter(st, userID)),
		agent.WithMemoryStore(agent.NewMemoryStoreAdapter(st)),
		agent.WithDataStore(st),
		// Capability probe for check_agent. Only this layer can answer
		// it: provider-backed tools (image_gen, web_search, tts) are
		// registered per agent from the merged config, so "does agent X
		// have image_gen" is a config question, not a runtime one — and
		// it is precisely the question that decides whether a freshly
		// provisioned illustration agent can draw anything at all.
		agent.WithToolAvailability(func(_ context.Context, agentID string) (map[string]bool, error) {
			return agentToolAvailability(cfg, agentID), nil
		}),
		// message_agent's lookup, scoped to this space's owner.
		agent.WithAgentResolver(messageAgentResolver(func() *UserSpace { return space }, st, mb, ws, userID, appOwner, appExternalID)),
		agent.WithAgentLister(messageAgentLister(st, userID, appOwner, appExternalID)),
		agent.WithEndUserConnectors(endUserConnectorGate(st, userID, appOwner, appExternalID)),
	}
	if ws != nil {
		managerOpts = append(managerOpts, agent.WithWorkspaceStore(ws))
	}
	if meter != nil {
		managerOpts = append(managerOpts, agent.WithMeter(meter))
	}
	if quotaStore != nil {
		managerOpts = append(managerOpts, agent.WithQuotaStore(quotaStore))
	}
	agentMgr, err := agent.NewManager(resolved, prov, mb, managerOpts...)
	if err != nil {
		return nil, fmt.Errorf("create agent manager for user %q: %w", userID, err)
	}

	if onDemand {
		agentMgr.ClearDefaultAgent()
	}

	for _, ag := range agentMgr.All() {
		registerAgentToolChains(toolConfigFor(ctx, st, cfg, "", ag.Name()), []*agent.Agent{ag})
	}

	pool := attachSandboxToAgents(systemSandboxPool, userID, resolved, agentMgr)

	// Coding-agent runtime: hand every agent the preview tools. Nil when
	// no runtime is configured, in which case agents stay plain
	// assistants (no preview tools, per-chat file isolation unchanged).
	if projectRuntime != nil {
		for _, ag := range agentMgr.All() {
			ag.SetProjectRuntime(projectRuntime)
		}
	}

	// Wire hook plugins onto each agent's HookRegistry. Per-agent
	// enable comes from the configs row at (scope=agent, agent_id=X,
	// name=plugins.enabled) — falling back to the plugin manifest's
	// boot-time enabled state when there's no per-agent override.
	if pluginMgr != nil {
		for _, ag := range agentMgr.All() {
			registerHookPluginsForAgent(ctx, pluginMgr, st, ag)
		}
	}

	if onDemand {
		slog.Info("loaded user space (on-demand agents)", "user", userID,
			"owned", len(agentRecords), "pinned", agentMgr.Names())
	} else {
		slog.Info("loaded user space", "user", userID, "agents", agentMgr.Names())
	}

	space = &UserSpace{
		UserID:         userID,
		Config:         cfg,
		Provider:       prov,
		Agents:         agentMgr,
		SandboxPool:    pool,
		PluginMgr:      pluginMgr,
		ProjectRuntime: projectRuntime,
		AppOwnerUserID: appOwner,
		OnDemand:       onDemand,
		pinned:         pinned,
	}
	return space, nil
}

// registerHookPluginsForAgent walks every running hook-type plugin
// and attaches it to ag.HookRegistry IF this agent has explicitly
// opted in via the per-agent plugins.enabled row.
//
// Default is OPT-IN: a plugin being enabled system-wide only means
// its process runs and is available to attach. Each agent must
// individually set `plugins.enabled[<id>] = true` (via the dashboard
// Plugins card or directly in the configs table) for the plugin's
// hooks to fire on its turns. System-wide enable without per-agent
// opt-in = plugin idle for that agent.
//
// Rationale: hook plugins can change agent behavior in surprising
// ways (extra messages, modified prompts, recorded conversation
// data). Default-deny avoids accidentally affecting agents the
// operator didn't intend.
//
// Idempotent at the manager level (Process is already running), but
// the HookRegistry side accumulates — call sites must not double-
// register for the same agent. Today the only call sites are
// loadUserSpace (once per UserSpace boot) and EnsureAgent (once per
// foreign attach), neither of which fires twice for the same agent.
func registerHookPluginsForAgent(ctx context.Context, pluginMgr *plugin.Manager, st store.Store, ag *agent.Agent) {
	overrides := readAgentScopePluginsEnabled(ctx, st, ag.Name())
	if len(overrides) == 0 {
		return // fast path: no opt-ins for this agent
	}
	for _, inst := range pluginMgr.HookPlugins() {
		id := inst.Manifest.ID
		// Opt-in: only attach if this agent explicitly set true.
		// Missing key or explicit false → skip.
		if !overrides[id] {
			continue
		}
		if inst.Process == nil || !inst.Process.IsRunning() {
			slog.Warn("plugin: agent opted in but plugin not running",
				"plugin", id, "agent", ag.Name())
			continue
		}
		if err := plugin.RegisterPluginHooks(ctx, pluginMgr, id, ag.HookRegistry(), ag.Name()); err != nil {
			slog.Warn("plugin: hook register failed",
				"plugin", id, "agent", ag.Name(), "error", err)
		}
	}
}

// readAgentScopePluginsEnabled reads the per-agent plugin enable
// overlay from the configs table: scope=agent, name=plugins.enabled,
// data = {"<pluginID>": true|false, ...}. Missing row / missing key
// means "no override; use system default". Returns nil on lookup
// error (callers treat nil as "no overrides").
func readAgentScopePluginsEnabled(ctx context.Context, st store.Store, agentID string) map[string]bool {
	if st == nil || agentID == "" {
		return nil
	}
	rec, err := st.GetConfigByName(ctx, store.KindSetting, "", agentID, "plugins.enabled")
	if err != nil || rec == nil {
		return nil
	}
	out := make(map[string]bool, len(rec.Data))
	for k, v := range rec.Data {
		if b, ok := v.(bool); ok {
			out[k] = b
		}
	}
	return out
}

// newProviderFromConfig picks an LLM provider for the resolved default
// model. Returns nil (with a clear log line) when nothing matches; the
// agent loop surfaces the missing-provider state as an error on the
// first turn rather than silently making bogus calls.
func newProviderFromConfig(cfg *config.Config) provider.Provider {
	defaultModel := cfg.Agents.Defaults.Model
	parts := strings.SplitN(defaultModel, "/", 2)
	if len(parts) != 2 {
		slog.Warn("no provider configured: default model is missing the '<provider>/<model>' prefix",
			"defaultModel", defaultModel, "providerCount", len(cfg.Providers))
		return nil
	}
	key := parts[0]
	p, ok := cfg.Providers[key]
	if !ok {
		slog.Warn("no provider configured: default model references a provider key that isn't in cfg.Providers",
			"key", key, "defaultModel", defaultModel,
			"availableKeys", providerKeyList(cfg.Providers))
		return nil
	}
	if p.APIKey == "" {
		slog.Warn("provider matched but its APIKey is empty",
			"key", key, "apiBase", p.APIBase)
		return nil
	}
	slog.Info("provider selected",
		"key", key, "apiBase", p.APIBase, "apiType", p.APIType,
		"defaultModel", defaultModel,
	)
	return provider.NewProvider(p.APIKey, p.APIBase, p.APIType)
}

func providerKeyList(m map[string]config.ProviderConfig) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// userSpaceRegistry is a thread-safe lazy-loaded map of user spaces. There
// are no preloaded / pinned spaces; every user is loaded on first auth and
// evicted after idleTTL of inactivity.
//
// `systemSandboxPool` is held as a borrowed reference and handed to
// each UserSpace at load time. The gateway owns its lifecycle.
type userSpaceRegistry struct {
	mu                sync.RWMutex
	spaces            map[string]*userSpaceEntry
	bus               *bus.MessageBus
	store             store.Store
	workspace         workspace.Store
	meter             usage.Meter
	quotaStore        usage.QuotaStore
	systemSandboxPool sandbox.ExecutorPool
	// pluginMgr is the shared (process-wide) plugin manager. Nil
	// when systemPlugins is disabled. Used by loadUserSpace and
	// EnsureAgent to register hook-type plugins onto each agent's
	// HookRegistry, gated by per-agent plugins.enabled config.
	pluginMgr *plugin.Manager
	idleTTL   time.Duration
	// projectRuntime is the coding-agent runtime manager, attached to
	// every agent at load time so they gain the preview tools. Nil unless
	// the gateway was given one via SetProjectRuntime; set after
	// construction (the manager is built later in boot than the
	// registry), hence the mutable field + mutex rather than a ctor arg.
	projectRuntime *coderuntime.Manager
}

// setProjectRuntime records the manager so subsequent loadUserSpace calls
// attach it. Guarded by mu since it races with concurrent getOrLoad.
func (r *userSpaceRegistry) setProjectRuntime(m *coderuntime.Manager) {
	r.mu.Lock()
	r.projectRuntime = m
	r.mu.Unlock()
}

// setSystemSandboxPool swaps the gateway-owned pool reference used for
// future UserSpace loads, then drops already-loaded spaces so active agents
// reattach to the new pool on their next request.
func (r *userSpaceRegistry) setSystemSandboxPool(p sandbox.ExecutorPool) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.systemSandboxPool = p
	evicted := len(r.spaces)
	r.spaces = make(map[string]*userSpaceEntry)
	return evicted
}

type userSpaceEntry struct {
	space    *UserSpace
	lastUsed time.Time
}

func newUserSpaceRegistry(mb *bus.MessageBus, st store.Store, ws workspace.Store, meter usage.Meter, quotaStore usage.QuotaStore, systemSandboxPool sandbox.ExecutorPool, pluginMgr *plugin.Manager) *userSpaceRegistry {
	return &userSpaceRegistry{
		spaces:            make(map[string]*userSpaceEntry),
		bus:               mb,
		store:             st,
		workspace:         ws,
		meter:             meter,
		quotaStore:        quotaStore,
		systemSandboxPool: systemSandboxPool,
		pluginMgr:         pluginMgr,
		idleTTL:           30 * time.Minute,
	}
}

func (r *userSpaceRegistry) get(userID string) (*UserSpace, bool) {
	r.mu.RLock()
	e, ok := r.spaces[userID]
	r.mu.RUnlock()
	if !ok {
		return nil, false
	}
	r.mu.Lock()
	e.lastUsed = time.Now()
	r.mu.Unlock()
	return e.space, true
}

func (r *userSpaceRegistry) getOrLoad(ctx context.Context, userID string) (*UserSpace, error) {
	if sp, ok := r.get(userID); ok {
		return sp, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.spaces[userID]; ok {
		e.lastUsed = time.Now()
		return e.space, nil
	}
	sp, err := loadUserSpace(ctx, userID, r.bus, r.store, r.workspace, r.meter, r.quotaStore, r.systemSandboxPool, r.pluginMgr, r.projectRuntime)
	if err != nil {
		return nil, err
	}
	r.spaces[userID] = &userSpaceEntry{space: sp, lastUsed: time.Now()}
	return sp, nil
}

// invalidate drops a user's space so the next access reloads it. Used after
// admin mutations (creating an agent, rotating a provider, etc.) so the
// in-memory copy doesn't lag behind the DB.
func (r *userSpaceRegistry) invalidate(userID string) {
	r.mu.Lock()
	delete(r.spaces, userID)
	r.mu.Unlock()
}

func (r *userSpaceRegistry) all() []*UserSpace {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*UserSpace, 0, len(r.spaces))
	for _, e := range r.spaces {
		out = append(out, e.space)
	}
	return out
}

func (r *userSpaceRegistry) evictIdle() int {
	if r.idleTTL <= 0 {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cutoff := time.Now().Add(-r.idleTTL)
	evicted := 0
	for uid, e := range r.spaces {
		if e.lastUsed.Before(cutoff) {
			delete(r.spaces, uid)
			evicted++
			slog.Info("evicted idle user space", "user", uid,
				"idle", time.Since(e.lastUsed).Round(time.Second))
			continue
		}
		// A busy on-demand space stays loaded, but agents in it that
		// nobody has used for idleTTL are dropped; pinned (channel /
		// cron) agents are never dropped.
		if sp := e.space; sp != nil && sp.OnDemand && sp.Agents != nil {
			if ids := sp.Agents.EvictIdle(cutoff, sp.IsPinned); len(ids) > 0 {
				slog.Info("evicted idle on-demand agents", "user", uid, "agents", ids)
			}
		}
	}
	return evicted
}

func (r *userSpaceRegistry) startEvictor(ctx context.Context) {
	if r.idleTTL <= 0 {
		return
	}
	interval := r.idleTTL / 3
	if interval < time.Minute {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if n := r.evictIdle(); n > 0 {
				slog.Info("user space eviction sweep", "evicted", n, "remaining", len(r.spaces))
			}
		}
	}
}

// bindingsFromChannelRows synthesizes the (channel, accountID) →
// agentID routing table from channel rows themselves. It replaces the
// old kind=setting/name=bindings indirection: every channel row whose
// agent_id points at an agent this user can route contributes a Binding
// per Account.
//
// Pulls rows from three ownership corners this user can route:
//   - (user_id=”, agent_id=Y): the agent's "official" rows for any
//     agent Y the user owns (legacy / pre-refactor data)
//   - (user_id=userID, agent_id=Y) where user owns Y: this user's
//     bindings on their own agent (the normal post-refactor pattern)
//   - (user_id=userID, agent_id=Z) where user does NOT own Z: this
//     user authored a channel overlay on a foreign agent (e.g. a
//     chatter binding their WeChat bot to a public agent). Without
//     this reverse-lookup, resolveChannelOwner correctly routes
//     inbound DMs to the binder's UserSpace but matchAgent finds an
//     empty Bindings list because the agent isn't in ListAgents(userID).
//     The matchAgent path then lazy-attaches the foreign agent via
//     ensureForeignAgent on first match.
//
// Granted-agent bindings without an explicit channel-row overlay stay
// outside — they live in the agent owner's space, not every grantee's.
func bindingsFromChannelRows(ctx context.Context, st store.Store, userID string, agents []store.AgentRecord) []config.Binding {
	if st == nil {
		return nil
	}
	var out []config.Binding
	covered := make(map[string]bool, len(agents))

	// Try the new channels table first — build bindings from ChannelRecords.
	hasNewRows := false
	for _, ar := range agents {
		covered[ar.ID] = true
		if chRows, err := st.ListChannels(ctx, "", ar.ID); err == nil && len(chRows) > 0 {
			hasNewRows = true
			out = append(out, expandChannelRecordBindings(chRows, ar.ID)...)
		}
		if userID != "" {
			if chRows, err := st.ListChannels(ctx, userID, ar.ID); err == nil && len(chRows) > 0 {
				hasNewRows = true
				out = append(out, expandChannelRecordBindings(chRows, ar.ID)...)
			}
		}
	}
	// Reverse-lookup from the new table: any channel this user bound
	// to an agent they don't own.
	if userID != "" {
		if allUserCh, err := st.ListAllChannels(ctx); err == nil {
			for _, ch := range allUserCh {
				if ch.UserID != userID || ch.AgentID == "" || covered[ch.AgentID] {
					continue
				}
				hasNewRows = true
				out = append(out, expandChannelRecordBindings([]store.ChannelRecord{ch}, ch.AgentID)...)
			}
		}
	}
	if hasNewRows {
		return out
	}

	// Fallback: read from configs for pre-migration installs.
	for _, ar := range agents {
		rows, err := st.ListConfigs(ctx, store.KindChannel, "", ar.ID)
		if err == nil {
			out = append(out, expandChannelBindings(rows, ar.ID)...)
		}
		if userID != "" {
			rows, err := st.ListConfigs(ctx, store.KindChannel, userID, ar.ID)
			if err == nil {
				out = append(out, expandChannelBindings(rows, ar.ID)...)
			}
		}
	}
	// Reverse-lookup: any channel row this user wrote against an agent
	// they don't own. matchAgent will lazy-attach the agent on first hit.
	if userID != "" {
		foreignRows, err := st.ListConfigsByUser(ctx, store.KindChannel, userID)
		if err == nil {
			for i := range foreignRows {
				rec := foreignRows[i]
				if rec.AgentID == "" || covered[rec.AgentID] {
					continue
				}
				out = append(out, expandChannelBindings([]store.ConfigRecord{rec}, rec.AgentID)...)
			}
		}
	}
	return out
}

// expandChannelRecordBindings builds Binding entries from ChannelRecord rows.
func expandChannelRecordBindings(rows []store.ChannelRecord, agentID string) []config.Binding {
	var out []config.Binding
	for _, r := range rows {
		if !r.Enabled {
			continue
		}
		cc := config.ChannelConfig{}
		if blob, err := json.Marshal(r.Data); err == nil {
			_ = json.Unmarshal(blob, &cc)
		}
		// Each ChannelRecord is one (type, account_id) — but the Data
		// blob may still carry an Accounts map from the migration. Use
		// the top-level AccountID as the primary binding key.
		if len(cc.Accounts) == 0 {
			out = append(out, config.Binding{
				AgentID: agentID,
				Match:   config.Match{Channel: r.Type, AccountID: r.AccountID},
			})
			continue
		}
		for accountID := range cc.Accounts {
			out = append(out, config.Binding{
				AgentID: agentID,
				Match:   config.Match{Channel: r.Type, AccountID: accountID},
			})
		}
	}
	return out
}

func expandChannelBindings(rows []store.ConfigRecord, agentID string) []config.Binding {
	var out []config.Binding
	for _, r := range rows {
		if !r.Enabled {
			continue
		}
		cc := config.ChannelConfig{}
		if blob, err := json.Marshal(r.Data); err == nil {
			_ = json.Unmarshal(blob, &cc)
		}
		// One Binding per account on the row; an empty Accounts map
		// means a single bot whose accountID is implicit (older
		// adapters that didn't index by username yet).
		if len(cc.Accounts) == 0 {
			out = append(out, config.Binding{
				AgentID: agentID,
				Match:   config.Match{Channel: r.Name},
			})
			continue
		}
		for accountID := range cc.Accounts {
			out = append(out, config.Binding{
				AgentID: agentID,
				Match:   config.Match{Channel: r.Name, AccountID: accountID},
			})
		}
	}
	return out
}

// backgroundAgents returns the agents that must keep working while no
// client is connected: agents bound to an IM channel and agents with an
// enabled cron job. An on-demand UserSpace builds these at load and never
// evicts them, so a restart doesn't leave a bot silent until someone
// happens to open its chat.
func backgroundAgents(ctx context.Context, st store.Store, userID string, bindings []config.Binding) map[string]bool {
	out := map[string]bool{}
	for _, b := range bindings {
		if b.AgentID != "" {
			out[b.AgentID] = true
		}
	}
	if st != nil {
		if jobs, err := st.ListCronJobsByOwner(ctx, userID); err == nil {
			for _, j := range jobs {
				if j.Enabled && j.AgentID != "" {
					out[j.AgentID] = true
				}
			}
		} else {
			slog.Warn("list cron jobs for pinning failed", "user", userID, "error", err)
		}
	}
	return out
}

// messageAgentResolver is message_agent's lookup for the space of userID:
// another agent by id or display name, loaded on demand (agents may be
// evicted when idle).
//
// In a plain account space the target is owned by userID. In an end
// user's (app_user, appOwner != "") space the caller is one of the end
// user's own agents or one of the account's agents running for them, and
// the target is one the end user may reach: the account's agents the
// product marked public to its end users or as this end user's
// (store.AgentReachableByEndUser, keyed by externalID, their
// X-Fastclaw-End-User value), plus — for the end user's own agents only —
// their other own agents. Never another end user's private agents, and an
// account agent never reaches the end user's own private agents.
func messageAgentResolver(space func() *UserSpace, st store.Store, mb *bus.MessageBus, ws workspace.Store, userID, appOwner, externalID string) agent.AgentResolver {
	return func(ctx context.Context, callerOwner, ref string) (*agent.Agent, error) {
		sp := space()
		if sp == nil {
			return nil, fmt.Errorf("user space is still loading")
		}
		if callerOwner != userID && (appOwner == "" || callerOwner != appOwner) {
			return nil, fmt.Errorf("no agent named %q exists", ref)
		}
		id, err := resolveReachableAgentRef(ctx, st, userID, appOwner, externalID, callerOwner == userID, ref)
		if err != nil {
			return nil, err
		}
		if err := sp.EnsureOwnedAgent(ctx, st, mb, ws, id); err != nil {
			return nil, err
		}
		if ag := sp.Agents.AgentByID(id); ag != nil {
			return ag, nil
		}
		return nil, fmt.Errorf("agent %q is not available", ref)
	}
}

// messageAgentLister is message_agent's roster for the space of userID:
// what messageAgentResolver would resolve for a caller owned by
// callerOwner, the end user's own agents first (their own private agents,
// then the account's agents marked as theirs, then the public ones).
func messageAgentLister(st store.Store, userID, appOwner, externalID string) agent.AgentLister {
	return func(ctx context.Context, callerOwner string) ([]agent.AgentBrief, error) {
		if st == nil {
			return nil, nil
		}
		if callerOwner != userID && (appOwner == "" || callerOwner != appOwner) {
			return nil, nil
		}
		recs, err := reachableAgents(ctx, st, userID, appOwner, externalID, callerOwner == userID)
		if err != nil {
			return nil, err
		}
		rank := func(rec *store.AgentRecord) int {
			switch {
			case rec.UserID == userID:
				return 0
			case externalID != "" && store.AgentEndUserOwner(rec) == externalID:
				return 1
			default:
				return 2
			}
		}
		sort.SliceStable(recs, func(i, j int) bool { return rank(&recs[i]) < rank(&recs[j]) })
		out := make([]agent.AgentBrief, 0, len(recs))
		for _, rec := range recs {
			desc, _ := rec.Config["description"].(string)
			out = append(out, agent.AgentBrief{ID: rec.ID, Name: rec.Name, Description: desc})
		}
		return out, nil
	}
}

// reachableAgents lists the agents message_agent may reach in the space
// of userID (see messageAgentResolver).
// ownAgents: include userID's own agents (false for an account agent
// calling from an end user's space).
func reachableAgents(ctx context.Context, st store.Store, userID, appOwner, externalID string, ownAgents bool) ([]store.AgentRecord, error) {
	var recs []store.AgentRecord
	if ownAgents || appOwner == "" {
		own, err := st.ListAgents(ctx, userID)
		if err != nil {
			return nil, err
		}
		recs = own
	}
	if appOwner == "" {
		return recs, nil
	}
	shared, err := st.ListAgents(ctx, appOwner)
	if err != nil {
		return nil, err
	}
	for i := range shared {
		if store.AgentReachableByEndUser(&shared[i], externalID) {
			recs = append(recs, shared[i])
		}
	}
	return recs, nil
}

// resolveReachableAgentRef maps a message_agent target — an agent id or a
// case-insensitive display name — to the id of an agent the space may
// reach. The error for an unknown name lists the reachable ones, so the
// model can retry with a real name instead of guessing.
func resolveReachableAgentRef(ctx context.Context, st store.Store, userID, appOwner, externalID string, ownAgents bool, ref string) (string, error) {
	if st == nil {
		return "", fmt.Errorf("agent lookup unavailable")
	}
	recs, err := reachableAgents(ctx, st, userID, appOwner, externalID, ownAgents)
	if err != nil {
		return "", err
	}
	ref = strings.TrimSpace(ref)
	for _, rec := range recs {
		if rec.ID == ref {
			return rec.ID, nil
		}
	}
	match := ""
	for _, rec := range recs {
		if strings.EqualFold(strings.TrimSpace(rec.Name), ref) {
			if match != "" {
				return "", fmt.Errorf("more than one agent is named %q; use its id", ref)
			}
			match = rec.ID
		}
	}
	if match == "" {
		names := make([]string, 0, len(recs))
		for _, rec := range recs {
			if len(names) == 30 {
				break
			}
			names = append(names, rec.Name)
		}
		if len(names) == 0 {
			return "", fmt.Errorf("no agent named %q exists, and there are no other agents to message", ref)
		}
		return "", fmt.Errorf("no agent named %q exists. Agents you can message: %s", ref, strings.Join(names, ", "))
	}
	return match, nil
}

// endUserConnectorGate lets an app's end user (this space: userID, known
// to the app as externalID) use their own connected accounts — and the
// custom MCP servers an agent offers, with their own sign-in — on any of
// the app's agents (and on their own), in their own 1:1 chat. Whoever
// made an agent picks what it offers; each person authorizes their own
// accounts. Not on another account's agents. Nil outside an end user's
// space.
func endUserConnectorGate(st store.Store, userID, appOwner, externalID string) agent.EndUserConnectorGate {
	if st == nil || appOwner == "" || strings.TrimSpace(externalID) == "" {
		return nil
	}
	return func(ctx context.Context, agentID, chatterUID string) bool {
		if chatterUID != userID || agentID == "" {
			return false
		}
		rec, err := st.GetAgent(ctx, agentID)
		return err == nil && rec != nil && (rec.UserID == appOwner || rec.UserID == userID)
	}
}
