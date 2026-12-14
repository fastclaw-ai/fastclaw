package main

import (
	"context"
	"testing"

	"github.com/fastclaw-ai/fastclaw/internal/api"
	"github.com/fastclaw-ai/fastclaw/internal/store"
)

// Guard against silent type-assertion misses in internal/setup and internal/api:
// every optional hook that Gateway exposes and handlers type-assert on
// api.UserResolver must be forwarded by apiResolver.
func TestAPIResolverImplementsOptionalHooks(t *testing.T) {
	var r api.UserResolver = &apiResolver{}

	if _, ok := r.(interface{ InvalidateUser(string) }); !ok {
		t.Error("apiResolver must implement InvalidateUser(string)")
	}
	if _, ok := r.(interface{ InvalidateAccount(string) }); !ok {
		t.Error("apiResolver must implement InvalidateAccount(string)")
	}
	if _, ok := r.(interface{ InvalidateAgent(string) }); !ok {
		t.Error("apiResolver must implement InvalidateAgent(string)")
	}
	if _, ok := r.(interface{ ReloadAgents() error }); !ok {
		t.Error("apiResolver must implement ReloadAgents() error")
	}
	if _, ok := r.(interface{ ReloadSandbox() error }); !ok {
		t.Error("apiResolver must implement ReloadSandbox() error")
	}
	if _, ok := r.(interface {
		EnsureAgent(context.Context, string, string) error
	}); !ok {
		t.Error("apiResolver must implement EnsureAgent")
	}
	if _, ok := r.(interface {
		RegisterChannelFromConfig(store.ConfigRecord) error
	}); !ok {
		t.Error("apiResolver must implement RegisterChannelFromConfig")
	}
	if _, ok := r.(interface {
		RegisterChannel(store.ChannelRecord) error
	}); !ok {
		t.Error("apiResolver must implement RegisterChannel")
	}
	if _, ok := r.(interface {
		UnregisterChannel(string, string)
	}); !ok {
		t.Error("apiResolver must implement UnregisterChannel")
	}
}
