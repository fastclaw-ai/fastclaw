package gateway

import (
	"testing"

	"github.com/fastclaw-ai/fastclaw/internal/config"
)

func TestBuildToolChainInheritsGRouterModelCredentials(t *testing.T) {
	resolved := config.ResolvedAgent{
		Providers: map[string]config.ProviderConfig{
			"grouter": {APIKey: "gr_model_key", APIBase: "https://gw.example.com/v1"},
		},
		Tools: map[string]config.ToolCategoryCfg{
			"image_gen": {Primary: "grouter/nano-banana-2"},
			"video_gen": {Primary: "grouter/minimax-h3"},
		},
	}

	imgChain := buildToolChainFromResolved(resolved, "image_gen")
	if imgChain == nil {
		t.Fatal("expected image_gen chain to inherit grouter model credentials")
	}
	got := imgChain.GetConfig("grouter")
	if got.APIKey != "gr_model_key" || got.Endpoint != "https://gw.example.com/v1" {
		t.Fatalf("inherited grouter config = %+v", got)
	}

	vidChain := buildToolChainFromResolved(resolved, "video_gen")
	if vidChain == nil {
		t.Fatal("expected video_gen chain to inherit grouter model credentials")
	}

	// Explicit ToolProviders["grouter"] overrides model provider credentials.
	resolved.ToolProviders = map[string]config.ToolProviderCfg{
		"grouter": {APIKey: "gr_tool_key", Endpoint: "https://media.example.com/api/v1"},
	}
	override := buildToolChainFromResolved(resolved, "image_gen").GetConfig("grouter")
	if override.APIKey != "gr_tool_key" || override.Endpoint != "https://media.example.com/api/v1" {
		t.Fatalf("explicit override = %+v", override)
	}
}
