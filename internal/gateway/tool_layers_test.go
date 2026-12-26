package gateway

import (
	"context"
	"testing"

	"github.com/fastclaw-ai/fastclaw/internal/scope"
	"github.com/fastclaw-ai/fastclaw/internal/users"
)

// Tool settings resolve like models: system → the space's user → the
// agent's owner (when the owner's config applies) → the agent, each
// category and provider taken from the most specific layer that has it.
func TestToolConfigLayersOwnerAndAgentOverTheSpace(t *testing.T) {
	st := newOnDemandStore(t)
	ctx := context.Background()
	mustUser(t, st, "acct", "user", "")
	mustUser(t, st, "end_1", users.RoleAppUser, "acct")
	mustAgent(t, st, "agt_1", "acct")
	save := func(uid, aid, ns string, data map[string]any) {
		t.Helper()
		if err := scope.SaveSetting(ctx, st, uid, aid, ns, data); err != nil {
			t.Fatal(err)
		}
	}
	save("", "", NSToolCategories, map[string]any{
		"web_search": map[string]any{"primary": "searxng/default"},
		"tts":        map[string]any{"primary": "openai/tts-1"},
	})
	save("", "", NSToolProviders, map[string]any{"searxng": map[string]any{"endpoint": "http://searxng"}})
	save("end_1", "", NSToolCategories, map[string]any{"web_search": map[string]any{"primary": "duckduckgo/default"}})
	save("acct", "", NSToolCategories, map[string]any{"image_gen": map[string]any{"primary": "fal/seedream"}})
	save("acct", "", NSToolProviders, map[string]any{"fal": map[string]any{"apiKey": "fal_owner"}})
	save("", "agt_1", NSToolCategories, map[string]any{"tts": map[string]any{"primary": "none/default"}})

	base, err := assembleConfig(ctx, st, "end_1", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := base.Tools["image_gen"]; ok {
		t.Fatal("the end user's own view already has the owner's image_gen")
	}

	got := toolConfigFor(ctx, st, base, "acct", "agt_1")
	if got.Tools["image_gen"].Primary != "fal/seedream" || got.ToolProviders["fal"].APIKey != "fal_owner" {
		t.Fatalf("owner layer missing: %+v %+v", got.Tools, got.ToolProviders)
	}
	if got.Tools["web_search"].Primary != "duckduckgo/default" {
		t.Fatalf("the space user's own category was lost: %+v", got.Tools["web_search"])
	}
	if got.Tools["tts"].Primary != "none/default" {
		t.Fatalf("agent layer didn't win: %+v", got.Tools["tts"])
	}
	if got.ToolProviders["searxng"].Endpoint != "http://searxng" {
		t.Fatalf("system provider lost: %+v", got.ToolProviders)
	}
	if _, ok := base.Tools["image_gen"]; ok || base.ToolProviders["fal"].APIKey != "" {
		t.Fatal("base was modified")
	}

	// Not the owner's config (a foreign agent that doesn't share it): only
	// the agent's own layer is added.
	if got := toolConfigFor(ctx, st, base, "", "agt_1"); got.Tools["image_gen"].Primary != "" || got.Tools["tts"].Primary != "none/default" {
		t.Fatalf("without the owner: %+v", got.Tools)
	}
	// Nothing to add: the same config back.
	if got := toolConfigFor(ctx, st, base, "", "agt_none"); got != base {
		t.Fatal("expected base unchanged")
	}
}

// End-user-owned private agents (e.g. Douchat contacts created with
// owner="end_user") run inside the app_user's own UserSpace. That space
// must inherit the owning account's user-scope tool providers and
// categories (system → appOwner → appUser) just like model providers.
func TestAppUserSpaceInheritsOwnerToolSettings(t *testing.T) {
	st := newOnDemandStore(t)
	ctx := context.Background()
	mustUser(t, st, "acct", "user", "")
	mustUser(t, st, "end_1", users.RoleAppUser, "acct")
	mustAgent(t, st, "agt_end", "end_1")
	save := func(uid, aid, ns string, data map[string]any) {
		t.Helper()
		if err := scope.SaveSetting(ctx, st, uid, aid, ns, data); err != nil {
			t.Fatal(err)
		}
	}
	save("", "", NSToolCategories, map[string]any{
		"web_search": map[string]any{"primary": "searxng/default"},
	})
	save("acct", "", NSToolCategories, map[string]any{
		"image_gen": map[string]any{"primary": "grouter/nano-banana-2"},
		"video_gen": map[string]any{"primary": "grouter/happy-wan"},
	})
	save("acct", "", NSToolProviders, map[string]any{
		"grouter": map[string]any{"apiKey": "gr_owner", "endpoint": "https://api.grouter.ai/v1"},
	})
	save("end_1", "", NSToolCategories, map[string]any{
		"web_search": map[string]any{"primary": "duckduckgo/default"},
	})

	cfg, err := assembleConfig(ctx, st, "end_1", "")
	if err != nil {
		t.Fatal(err)
	}
	overlayToolSettings(ctx, st, cfg, "acct", "end_1")

	if cfg.Tools["image_gen"].Primary != "grouter/nano-banana-2" {
		t.Fatalf("missing owner image_gen: %+v", cfg.Tools)
	}
	if cfg.Tools["video_gen"].Primary != "grouter/happy-wan" {
		t.Fatalf("missing owner video_gen: %+v", cfg.Tools)
	}
	if cfg.Tools["web_search"].Primary != "duckduckgo/default" {
		t.Fatalf("end_user override lost: %+v", cfg.Tools["web_search"])
	}
	if cfg.ToolProviders["grouter"].APIKey != "gr_owner" {
		t.Fatalf("missing owner grouter provider: %+v", cfg.ToolProviders)
	}

	avail := agentToolAvailability(cfg, "agt_end")
	if !avail["image_gen"] || !avail["video_gen"] {
		t.Fatalf("expected image_gen and video_gen available for end_user agent, got %+v", avail)
	}
}
