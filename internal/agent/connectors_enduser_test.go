package agent

import (
	"context"
	"testing"

	"github.com/fastclaw-ai/fastclaw/internal/bus"
)

func TestOwnAccountsTurnPrivateEndUserAgentOverAPI(t *testing.T) {
	ag := &Agent{
		agentID:      "agt_priv",
		name:         "agt_priv",
		agentOwnerID: "u_alice",
		endUserConnectors: func(_ context.Context, agentID, chatterUID string) bool {
			return agentID == "agt_priv" && chatterUID == "u_alice"
		},
	}

	// Private end_user agent over /v1/chat/completions (channel="api") with no
	// ConnectorsURLParam: mounts connectors in card mode (links == nil).
	links, ok := ag.ownAccountsTurn(context.Background(), bus.InboundMessage{
		Channel:  "api",
		PeerKind: "dm",
		Source:   bus.SourceUser,
	}, "u_alice")
	if !ok || links != nil {
		t.Fatalf("card mode: got ok=%v links=%+v, want ok=true links=nil", ok, links)
	}

	// With __fastclawConnectorsURL (IM relay): mounts connectors in link mode.
	links, ok = ag.ownAccountsTurn(context.Background(), bus.InboundMessage{
		Channel:  "api",
		PeerKind: "dm",
		Source:   bus.SourceUser,
		Params:   map[string]any{ConnectorsURLParam: "https://clawbot.example/connectors"},
	}, "u_alice")
	if !ok || links == nil || links.PageURL != "https://clawbot.example/connectors" {
		t.Fatalf("link mode: got ok=%v links=%+v", ok, links)
	}

	// Group turns and other users stay blocked.
	if _, ok := ag.ownAccountsTurn(context.Background(), bus.InboundMessage{
		Channel:  "api",
		PeerKind: "group",
		Source:   bus.SourceUser,
	}, "u_alice"); ok {
		t.Fatal("group turn must not mount connectors")
	}
	if _, ok := ag.ownAccountsTurn(context.Background(), bus.InboundMessage{
		Channel:  "api",
		PeerKind: "dm",
		Source:   bus.SourceUser,
	}, "u_bob"); ok {
		t.Fatal("other user must not mount connectors")
	}
}

func TestConnectorsURLParam(t *testing.T) {
	for raw, want := range map[string]string{
		"https://weclaw.im/devices":      "https://weclaw.im/devices",
		" http://localhost:3000/devices": "http://localhost:3000/devices",
		"javascript:alert(1)":            "",
		"https://u:p@weclaw.im/x":        "",
		"/devices":                       "",
		"":                               "",
	} {
		if got := urlParam(map[string]any{ConnectorsURLParam: raw}, ConnectorsURLParam); got != want {
			t.Errorf("urlParam(%q) = %q, want %q", raw, got, want)
		}
	}
	if got := urlParam(nil, ConnectorsURLParam); got != "" {
		t.Errorf("nil params = %q", got)
	}
}

func TestConnectLinks(t *testing.T) {
	if l := connectLinks(map[string]any{}); l != nil {
		t.Fatalf("no page: want cards, got %+v", l)
	}
	l := connectLinks(map[string]any{ConnectorsURLParam: "https://weclaw.im/connectors"})
	if l == nil || l.ReturnURL != "https://weclaw.im/connectors" {
		t.Fatalf("return defaults to the page: %+v", l)
	}
	l = connectLinks(map[string]any{
		ConnectorsURLParam:       "https://weclaw.im/connectors",
		ConnectorsReturnURLParam: "https://weclaw.im/connectors/done",
	})
	if l == nil || l.ReturnURL != "https://weclaw.im/connectors/done" || l.PageURL != "https://weclaw.im/connectors" {
		t.Fatalf("got %+v", l)
	}
}
