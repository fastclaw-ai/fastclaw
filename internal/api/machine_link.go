package api

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"time"
)

// Explicit opt-in per product account. Never expose the daemon protocol to
// dashboard sessions, agent keys, or other products using tool mode.
func (s *Server) handleMachineLink(w http.ResponseWriter, r *http.Request) {
	ident, ms, ok := s.requireMachineAPI(w, r)
	if !ok {
		return
	}
	allowed := ident.AuthMethod == "apikey" && linkEnabled(ident.AccountID())
	if !allowed {
		writeFlatError(w, 403, "product link not enabled")
		return
	}
	m, err := ms.GetMachine(r.Context(), r.PathValue("id"))
	if err != nil || m.UserID != ident.UserID || m.Revoked() {
		writeFlatError(w, 404, "machine not found")
		return
	}
	var in struct {
		Method  string         `json:"method"`
		Params  map[string]any `json:"params"`
		Session string         `json:"session"`
		After   int64          `json:"after"`
		Wait    int            `json:"wait"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&in) != nil {
		writeFlatError(w, 400, "invalid request")
		return
	}
	switch in.Method {
	case "events":
		if in.Session == "" || len(in.Session) > 128 || in.After < -1 {
			writeFlatError(w, 400, "invalid cursor")
			return
		}
		events, e := s.aglHub.ReadEvents(r.Context(), m.ID, in.Session, in.After, time.Duration(min(max(in.Wait, 0), 15000))*time.Millisecond)
		if e != nil {
			writeFlatError(w, 409, "device offline")
			return
		}
		writeJSON(w, 200, map[string]any{"events": events})
		return
	case "machine.info", "agents.list", "agents.models", "session.create", "session.get", "session.prompt", "session.approve", "session.abort", "session.history", "session.configure", "session.close", "fs.list", "fs.stat", "fs.read":
	default:
		writeFlatError(w, 400, "method not allowed")
		return
	}
	if !s.aglHub.WatchLink(m.ID) {
		writeFlatError(w, 409, "device offline")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	result, e := s.aglHub.Request(ctx, m.ID, in.Method, in.Params)
	if e != nil {
		writeFlatError(w, 400, e.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"result": result})
}

func linkEnabled(id string) bool {
	for _, account := range strings.Split(os.Getenv("FASTCLAW_MACHINE_LINK_ACCOUNTS"), ",") {
		if id != "" && id == strings.TrimSpace(account) {
			return true
		}
	}
	return false
}
