package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fastclaw-ai/fastclaw/internal/auth"
	"github.com/fastclaw-ai/fastclaw/internal/provider"
	"github.com/fastclaw-ai/fastclaw/internal/turns"
	"github.com/fastclaw-ai/fastclaw/internal/turns/testutil"
)

func TestProductTurnRoutes(t *testing.T) {
	h := newV1Harness(t)
	resolver, err := auth.NewResolver(h.st)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s := NewServer(nil, resolver, nil)
	s.RegisterRoutes(mux)
	for _, target := range []string{"POST /v1/turns", "POST /v1/turn-runs/job/claim", "GET /v1/turns/job/stream", "DELETE /v1/turns/job"} {
		method, path, _ := strings.Cut(target, " ")
		check := func(key string, want int) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(method, path, nil)
			req.Header.Set("Authorization", "Bearer "+key)
			mux.ServeHTTP(w, req)
			if w.Code != want {
				t.Errorf("%s got %d want %d", target, w.Code, want)
			}
		}
		s.TurnBroker = nil
		check(h.keyA, 503)
		s.TurnBroker = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ident, ok := auth.FromContext(r.Context())
			if !ok || ident.AccountID() != h.appA {
				t.Fatal("incorrect tenant")
			}
			w.WriteHeader(204)
		})
		check("invalid", 401)
		check(h.keyA, 204)
	}
}

// Exercise the real chat handlers, including the embedded AGC engine,
// through the Redis-backed async API. Only the model provider is scripted.
func TestNativeTurnIntegration(t *testing.T) {
	h := newV1Harness(t)
	a := h.createAgent(h.keyA, "Alpha", nil)
	b := h.createAgent(h.keyA, "Beta", nil)
	resolver, err := auth.NewResolver(h.st)
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(h.rt, resolver, nil)
	s.SetStore(h.st)
	s.SetWorkspaceStore(h.ws)
	broker, err := turns.New(testutil.Redis(t), "native", s.ExecuteTurn)
	if err != nil {
		t.Fatal(err)
	}
	s.TurnBroker = broker
	h.mux = http.NewServeMux()
	s.RegisterRoutes(h.mux)
	h.rt.prov.mu.Lock()
	h.rt.prov.script = []provider.Response{{Content: "solo-reply"}, {Content: `<agc-plan targets="@all" order="sequential" />`}, {Content: "alpha-reply"}, {Content: "beta-reply"}}
	h.rt.prov.mu.Unlock()
	for _, tc := range []struct {
		kind    string
		payload map[string]any
		want    []string
	}{
		{"chat", map[string]any{"agent_id": a, "stream": true, "messages": []map[string]string{{"role": "user", "content": "hello"}}}, []string{"solo-reply", "[DONE]"}},
		{"group", map[string]any{"room_id": "async-room", "lead_agent_id": a, "members": []map[string]any{{"agent_id": a, "name": "Alpha", "role": "lead"}, {"agent_id": b, "name": "Beta", "role": "member"}}, "message": "everyone, introduce yourselves"}, []string{"alpha-reply", "beta-reply"}},
	} {
		code, job := h.do("POST", "/v1/turns", h.keyA, map[string]any{"user": "alice", "session": "s", "sessionKey": "test:s", "nonce": tc.kind, "kind": tc.kind, "payload": tc.payload})
		if code != 200 || job["id"] == nil {
			t.Fatalf("submit %d %v", code, job)
		}
		id := job["id"].(string)
		req := httptest.NewRequest("GET", "/v1/turns/"+id+"/stream", nil)
		req.Header.Set("Authorization", "Bearer "+h.keyA)
		w := httptest.NewRecorder()
		h.mux.ServeHTTP(w, req)
		for _, want := range tc.want {
			if w.Code != 200 || !strings.Contains(w.Body.String(), want) {
				t.Fatalf("%s missing %s in %d %s", tc.kind, want, w.Code, w.Body)
			}
		}
		resultReq := httptest.NewRequest("GET", "/v1/turns/"+id+"/result", nil)
		resultReq.Header.Set("Authorization", "Bearer "+h.keyA)
		result := httptest.NewRecorder()
		h.mux.ServeHTTP(result, resultReq)
		if result.Code != 200 || result.Body.String() != w.Body.String() {
			t.Fatal("completed result doesn't match original stream")
		}
		code, status := h.do("GET", "/v1/turns/"+id, h.keyA, nil)
		if code != 200 || status["state"] != "completed" {
			data, _ := json.Marshal(status)
			t.Fatalf("status %s", data)
		}
	}
}
