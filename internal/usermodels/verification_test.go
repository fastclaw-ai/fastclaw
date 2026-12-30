package usermodels

import (
	"context"
	"testing"

	"github.com/fastclaw-ai/fastclaw/internal/provider"
	"github.com/fastclaw-ai/fastclaw/internal/store"
)

type probeModels struct {
	fail          string
	supportsTools bool
}

func (p probeModels) Chat(_ context.Context, _ []provider.Message, tools []provider.Tool, model string, _ int, _ float64) (*provider.Response, error) {
	if provider.StripProviderPrefix(model) == p.fail {
		return &provider.Response{}, nil
	}
	if p.supportsTools && len(tools) == 1 {
		return &provider.Response{ToolCalls: []provider.ToolCall{{ID: "call_test", Type: "function", Function: provider.FunctionCall{Name: tools[0].Function.Name, Arguments: "{}"}}}}, nil
	}
	return &provider.Response{Content: "OK"}, nil
}

func TestBYOKRequiresVerificationOfEveryModel(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewDBStore("sqlite", "file:"+t.TempDir()+"/models.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	p := Provider{ID: "mine", Name: "Mine", APIBase: "https://api.example.com/v1",
		APIType: "openai-completions", APIKey: "test-key", Models: []string{"first", "org/second"}}
	c := Config{Providers: []Provider{p}}
	run := func(fail string) string {
		t.Helper()
		failed, err := testConnection(ctx, st, "alice", p, func(Provider) modelChat {
			return probeModels{fail: fail}
		})
		if err != nil {
			t.Fatal(err)
		}
		return failed
	}
	if failed := run("org/second"); failed != "org/second" {
		t.Fatalf("failed model = %q", failed)
	}
	if err := SaveVerified(ctx, st, "alice", c); err == nil {
		t.Fatal("saved after partial verification")
	}
	if failed := run(""); failed != "" {
		t.Fatalf("unexpected failed model: %s", failed)
	}
	if err := SaveVerified(ctx, st, "bob", c); err == nil {
		t.Fatal("used another user's verification")
	}
	c.Providers[0].APIKey = "different-test-key"
	if err := SaveVerified(ctx, st, "alice", c); err == nil {
		t.Fatal("saved with a different key")
	}
	c.Providers[0] = p
	if err := SaveVerified(ctx, st, "alice", c); err != nil {
		t.Fatal(err)
	}
	c = View(c)
	c.DefaultModel = "mine/org/second"
	if err := SaveVerified(ctx, st, "alice", c); err != nil {
		t.Fatalf("changing the active model should not require retesting: %v", err)
	}
}

func TestBYOKResponsesVerification(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewDBStore("sqlite", "file:"+t.TempDir()+"/models.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	p := Provider{ID: "mix", Name: "Mixed", APIBase: "https://api.openai.com/v1", APIKey: "fake", Models: []string{"gpt-5.4-mini", "gpt-6.3-astra"}}
	probe := func(supportsTools bool) string {
		t.Helper()
		failed, err := testConnection(ctx, st, "alice", p, func(Provider) modelChat { return probeModels{supportsTools: supportsTools} })
		if err != nil {
			t.Fatal(err)
		}
		return failed
	}
	p.APIType = "openai-completions"
	if failed := probe(false); failed != "gpt-6.3-astra" {
		t.Fatalf("expected auto detection for GPT-6, got %s", failed)
	}
	p.APIType = provider.ResponsesAPI
	if failed := probe(false); failed != "gpt-5.4-mini" {
		t.Fatalf("expected forced Responses for every model, got %s", failed)
	}
	if failed := probe(true); failed != "" {
		t.Fatalf("unexpected failure: %s", failed)
	}
	if err := SaveVerified(ctx, st, "alice", Config{Providers: []Provider{p}, DefaultModel: "mix/gpt-6.3-astra"}); err != nil {
		t.Fatal(err)
	}
	saved, err := Load(ctx, st, "alice")
	if err != nil || len(saved.Providers) != 1 || saved.Providers[0].APIType != provider.ResponsesAPI {
		t.Fatalf("failed to persist Responses mode: %v", err)
	}
}
