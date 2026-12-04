package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/fastclaw-ai/fastclaw/internal/bus"
	"github.com/fastclaw-ai/fastclaw/internal/store"
	"github.com/fastclaw-ai/fastclaw/internal/users"
)

// privateAgentFixture: account "app" with a platform agent, end-users
// alice and bob, each owning private agents (agents.user_id = app_user).
func privateAgentFixture(t *testing.T) store.Store {
	t.Helper()
	st := newOnDemandStore(t)
	mustUser(t, st, "app", users.RoleUser, "")
	mustUser(t, st, "u_alice", users.RoleAppUser, "app")
	mustUser(t, st, "u_bob", users.RoleAppUser, "app")
	ctx := context.Background()
	for _, a := range []store.AgentRecord{
		{ID: "agt_plat", UserID: "app", Name: "Support"},
		{ID: "agt_plat2", UserID: "app", Name: "Billing"},
		{ID: "agt_a1", UserID: "u_alice", Name: "Writer"},
		{ID: "agt_a2", UserID: "u_alice", Name: "Reviewer"},
		{ID: "agt_b1", UserID: "u_bob", Name: "Spy"},
	} {
		a := a
		if err := st.SaveAgent(ctx, &a); err != nil {
			t.Fatal(err)
		}
	}
	return st
}

// message_agent from a private agent reaches only its owner's other
// agents: never another end-user's, never the account's platform agents;
// and platform agents running in an end-user's space reach none of the
// end-user's private agents.
func TestMessageAgentStaysWithinOwner(t *testing.T) {
	st := privateAgentFixture(t)
	ctx := context.Background()
	mb := bus.New()

	alice, err := loadUserSpace(ctx, "u_alice", mb, st, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !alice.Agents.Has("agt_a1") || !alice.Agents.Has("agt_a2") || alice.Agents.Has("agt_b1") {
		t.Fatalf("alice's space loaded %v, want exactly her private agents", alice.Agents.Names())
	}
	resolve := messageAgentResolver(func() *UserSpace { return alice }, st, mb, nil, "u_alice", "app", "u_alice")

	for _, ref := range []string{"agt_a2", "reviewer"} {
		ag, err := resolve(ctx, "u_alice", ref)
		if err != nil || ag == nil || ag.Name() != "agt_a2" {
			t.Fatalf("alice's agent → %q: %v %v", ref, ag, err)
		}
	}
	for _, c := range []struct{ caller, ref, why string }{
		{"u_alice", "agt_b1", "another end-user's agent by id"},
		{"u_alice", "Spy", "another end-user's agent by name"},
		{"u_alice", "agt_plat", "a platform agent by id"},
		{"u_alice", "Support", "a platform agent by name"},
		{"app", "agt_a2", "platform agent in alice's space → her private agent"},
		{"app", "agt_plat2", "platform agent in alice's space → another platform agent"},
		{"u_bob", "agt_a1", "bob's agent → alice's agent"},
	} {
		if ag, err := resolve(ctx, c.caller, c.ref); err == nil {
			t.Fatalf("%s resolved to %v", c.why, ag.Name())
		}
	}
	if err := alice.EnsureOwnedAgent(ctx, st, mb, nil, "agt_b1"); err == nil {
		t.Fatal("alice's space must not attach bob's private agent")
	}

	// The account's own space is unchanged: platform agents reach each
	// other and never an end-user's private agent.
	app, err := loadUserSpace(ctx, "app", mb, st, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if app.Agents.Has("agt_a1") || app.Agents.Has("agt_b1") {
		t.Fatalf("account space loaded private agents: %v", app.Agents.Names())
	}
	resolveApp := messageAgentResolver(func() *UserSpace { return app }, st, mb, nil, "app", "", "")
	if ag, err := resolveApp(ctx, "app", "Billing"); err != nil || ag.Name() != "agt_plat2" {
		t.Fatalf("platform → platform: %v %v", ag, err)
	}
	for _, ref := range []string{"agt_a1", "Writer", "agt_b1"} {
		if ag, err := resolveApp(ctx, "app", ref); err == nil {
			t.Fatalf("platform agent reached private agent %s", ag.Name())
		}
	}
}

// Cron jobs and channels attached to a private agent belong to its owner:
// they live in the owner's (app_user) space and keep the agent loaded
// there, never in the account's.
func TestPrivateAgentBackgroundWorkBelongsToOwner(t *testing.T) {
	st := privateAgentFixture(t)
	ctx := context.Background()
	t.Setenv("FASTCLAW_EAGER_AGENT_LIMIT", "0")
	next := time.Now().Add(time.Hour)
	if err := st.SaveCronJob(ctx, &store.CronJobRecord{
		ID: "job_a", UserID: "u_alice", AgentID: "agt_a1", Name: "daily", Type: "cron",
		Schedule: "0 9 * * *", Message: "report", Channel: "web", Enabled: true, NextRun: &next,
	}); err != nil {
		t.Fatal(err)
	}
	mb := bus.New()
	alice, err := loadUserSpace(ctx, "u_alice", mb, st, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !alice.IsPinned("agt_a1") || !alice.Agents.Has("agt_a1") {
		t.Fatalf("cron-bound private agent must stay loaded in its owner's space: pinned=%v loaded=%v",
			alice.IsPinned("agt_a1"), alice.Agents.Names())
	}
	app, err := loadUserSpace(ctx, "app", mb, st, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if app.IsPinned("agt_a1") || app.Agents.Has("agt_a1") {
		t.Fatal("the account's space must not run its end-users' private agents")
	}
}

// An account's agents marked for its end users (endUserVisibility /
// endUserOwner) are reachable through message_agent in an end user's
// space: public ones by everyone, an owned one (e.g. a draft) only by its
// end user, unmarked ones by no one; and the account's agents running
// there still never reach the end user's own private agents.
func TestMessageAgentReachesMarkedAccountAgents(t *testing.T) {
	st := privateAgentFixture(t)
	ctx := context.Background()
	for _, a := range []store.AgentRecord{
		{ID: "agt_pub", UserID: "app", Name: "小微", Config: map[string]any{store.AgentCfgEndUserVisibility: store.EndUserVisibilityPublic}},
		{ID: "agt_adraft", UserID: "app", Name: "Alice Draft", Config: map[string]any{store.AgentCfgEndUserVisibility: store.EndUserVisibilityPrivate, store.AgentCfgEndUserOwner: "u_alice"}},
		{ID: "agt_bdraft", UserID: "app", Name: "Bob Draft", Config: map[string]any{store.AgentCfgEndUserVisibility: store.EndUserVisibilityPrivate, store.AgentCfgEndUserOwner: "u_bob"}},
	} {
		a := a
		if err := st.SaveAgent(ctx, &a); err != nil {
			t.Fatal(err)
		}
	}
	mb := bus.New()
	alice, err := loadUserSpace(ctx, "u_alice", mb, st, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	resolve := messageAgentResolver(func() *UserSpace { return alice }, st, mb, nil, "u_alice", "app", "u_alice")

	for _, c := range []struct{ caller, ref, want string }{
		{"app", "小微", "agt_pub"},
		{"app", "agt_pub", "agt_pub"},
		{"app", "alice draft", "agt_adraft"},
		{"u_alice", "小微", "agt_pub"},
		{"u_alice", "Reviewer", "agt_a2"},
	} {
		ag, err := resolve(ctx, c.caller, c.ref)
		if err != nil || ag == nil || ag.Name() != c.want {
			t.Fatalf("%s → %q: got %v, %v; want %s", c.caller, c.ref, ag, err, c.want)
		}
	}
	for _, c := range []struct{ caller, ref, why string }{
		{"app", "Bob Draft", "bob's draft by name"},
		{"app", "agt_bdraft", "bob's draft by id"},
		{"u_alice", "agt_bdraft", "bob's draft from alice's own agent"},
		{"app", "Billing", "an unmarked account agent"},
		{"app", "agt_a2", "account agent → alice's private agent"},
		{"app", "Writer", "account agent → alice's private agent by name"},
		{"u_bob", "小微", "a caller that isn't this space's"},
	} {
		if ag, err := resolve(ctx, c.caller, c.ref); err == nil {
			t.Fatalf("%s resolved to %v", c.why, ag.Name())
		}
	}
	// An unknown name lists what may be reached, and nothing more.
	_, err = resolve(ctx, "app", "nobody")
	if err == nil || !strings.Contains(err.Error(), "小微") || !strings.Contains(err.Error(), "Alice Draft") ||
		strings.Contains(err.Error(), "Bob Draft") || strings.Contains(err.Error(), "Billing") || strings.Contains(err.Error(), "Writer") {
		t.Fatalf("unknown-name error = %v", err)
	}
}

// The roster matches what message_agent resolves: in alice's space an
// account agent sees the marked account agents (hers first, then public),
// never bob's draft, unmarked ones or her private agents; her own agent
// also sees her other own agents, listed first.
func TestMessageAgentRoster(t *testing.T) {
	st := privateAgentFixture(t)
	ctx := context.Background()
	for _, a := range []store.AgentRecord{
		{ID: "agt_pub", UserID: "app", Name: "小微", Config: map[string]any{store.AgentCfgEndUserVisibility: store.EndUserVisibilityPublic, "description": "爱夸人的陪聊"}},
		{ID: "agt_adraft", UserID: "app", Name: "Alice Draft", Config: map[string]any{store.AgentCfgEndUserVisibility: store.EndUserVisibilityPrivate, store.AgentCfgEndUserOwner: "u_alice"}},
		{ID: "agt_bdraft", UserID: "app", Name: "Bob Draft", Config: map[string]any{store.AgentCfgEndUserOwner: "u_bob"}},
	} {
		a := a
		if err := st.SaveAgent(ctx, &a); err != nil {
			t.Fatal(err)
		}
	}
	list := messageAgentLister(st, "u_alice", "app", "u_alice")
	names := func(caller string) []string {
		got, err := list(ctx, caller)
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, a := range got {
			out = append(out, a.Name)
		}
		return out
	}
	if got := strings.Join(names("app"), ","); got != "Alice Draft,小微" {
		t.Fatalf("account agent's roster = %s", got)
	}
	got := names("u_alice")
	if len(got) != 4 || got[2] != "Alice Draft" || got[3] != "小微" ||
		!strings.Contains(strings.Join(got[:2], ","), "Writer") || !strings.Contains(strings.Join(got[:2], ","), "Reviewer") {
		t.Fatalf("alice's own agent's roster = %v", got)
	}
	if got := names("u_bob"); len(got) != 0 {
		t.Fatalf("foreign caller's roster = %v", got)
	}
}

// An app_user's private agent runs in the app_user's space and must inherit
// the paying product account's user-scope providers and default model so it
// can answer turns without duplicating provider credentials per end user.
func TestPrivateAgentInheritsAccountProvidersAndDefaults(t *testing.T) {
	st := privateAgentFixture(t)
	ctx := context.Background()
	if err := st.SaveConfig(ctx, &store.ConfigRecord{
		ID:     "prov_grouter",
		Kind:   store.KindProvider,
		UserID: "app",
		Name:   "grouter",
		Data: map[string]any{
			"apiKey":  "sk-test-grouter",
			"apiBase": "https://api.grouter.ai/v1",
			"apiType": "openai-chat",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveConfig(ctx, &store.ConfigRecord{
		ID:     "cfg_defaults_app",
		Kind:   store.KindSetting,
		UserID: "app",
		Name:   NSAgentDefaults,
		Data: map[string]any{
			"model": "grouter/deepseek-flash",
		},
	}); err != nil {
		t.Fatal(err)
	}

	mb := bus.New()
	alice, err := loadUserSpace(ctx, "u_alice", mb, st, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := alice.Config.Providers["grouter"]; !ok {
		t.Fatalf("app_user space did not inherit parent account provider: %+v", alice.Config.Providers)
	}
	ag := alice.Agents.AgentByID("agt_a1")
	if ag == nil {
		t.Fatal("expected alice's private agent agt_a1 to be loaded")
	}
	if ag.Model() != "grouter/deepseek-flash" {
		t.Fatalf("private agent model = %q, want %q", ag.Model(), "grouter/deepseek-flash")
	}
	if _, ok := ag.ResolveTurnModel("grouter/claude-opus-5-5"); !ok {
		t.Fatal("private agent ResolveTurnModel rejected a model from inherited parent account provider")
	}
}
