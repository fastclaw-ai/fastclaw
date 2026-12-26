package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/fastclaw-ai/fastclaw/internal/auth"
	coderuntime "github.com/fastclaw-ai/fastclaw/internal/runtime"
	"github.com/fastclaw-ai/fastclaw/internal/store"
)

// Projects & Project Runtimes over /v1 — allows integrating SaaS products
// (e.g. ShipAny online builder) using `Authorization: Bearer fc_...` +
// `X-Fastclaw-End-User` to create per-end-user projects, boot cloud/boxlite
// dev-server sandboxes from templates, read live preview URLs/logs, and sleep
// idle sandboxes.

// SetRuntimeManager wires the coding-agent project runtime into the /v1 API.
func (s *Server) SetRuntimeManager(m *coderuntime.Manager) { s.runtimeMgr = m }

func generateV1ProjectID() string {
	var buf [10]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "proj_rngerror"
	}
	return "proj_" + hex.EncodeToString(buf[:])
}

func v1ProjectJSON(p *store.ProjectRecord) map[string]any {
	return map[string]any{
		"id":          p.ID,
		"name":        p.Name,
		"description": p.Description,
		"createdAt":   p.CreatedAt,
		"updatedAt":   p.UpdatedAt,
	}
}

func v1RuntimeJSON(rec *store.ProjectRuntimeRecord) map[string]any {
	return map[string]any{
		"projectId":   rec.ProjectID,
		"templateRef": rec.TemplateRef,
		"status":      rec.Status,
		"devPort":     rec.DevPort,
		"hostPort":    rec.HostPort,
		"previewUrl":  rec.PreviewURL,
		"gitRef":      rec.GitRef,
		"lastError":   rec.LastError,
		"createdAt":   rec.CreatedAt,
		"updatedAt":   rec.UpdatedAt,
	}
}

// resolveProjectScope resolves the authenticated caller's effective user ID
// (end user when X-Fastclaw-End-User is set, else account owner) and verifies
// that the named agent is accessible to this caller.
func (s *Server) resolveProjectScope(w http.ResponseWriter, r *http.Request) (uid, agentID string, ok bool) {
	if s.store == nil {
		writeFlatError(w, http.StatusServiceUnavailable, "store not configured")
		return "", "", false
	}
	ident, hasIdent := auth.FromContext(r.Context())
	if !hasIdent {
		writeFlatError(w, http.StatusUnauthorized, "authentication required")
		return "", "", false
	}
	uid = ident.EffectiveUserID()
	if uid == "" {
		writeFlatError(w, http.StatusUnauthorized, "authentication required")
		return "", "", false
	}
	agentID = strings.TrimSpace(r.PathValue("id"))
	ag, err := s.resolveChatAgent(r, agentID)
	if err != nil || ag == nil {
		writeFlatError(w, http.StatusNotFound, "agent not found")
		return "", "", false
	}
	return uid, ag.Name(), true
}

func (s *Server) requireV1Runtime(w http.ResponseWriter, r *http.Request) (uid, agentID, pid string, ok bool) {
	if s.runtimeMgr == nil {
		writeFlatError(w, http.StatusServiceUnavailable, "project runtime not enabled on this deployment")
		return "", "", "", false
	}
	uid, agentID, ok = s.resolveProjectScope(w, r)
	if !ok {
		return "", "", "", false
	}
	pid = strings.TrimSpace(r.PathValue("pid"))
	if pid == "" {
		writeFlatError(w, http.StatusBadRequest, "project id is required")
		return "", "", "", false
	}
	return uid, agentID, pid, true
}

// HandleListRuntimeTemplates handles GET /v1/runtime/templates.
func (s *Server) HandleListRuntimeTemplates(w http.ResponseWriter, r *http.Request) {
	if s.runtimeMgr == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled":         false,
			"templates":       []string{},
			"defaultTemplate": "",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":         true,
		"templates":       s.runtimeMgr.Templates(),
		"defaultTemplate": s.runtimeMgr.DefaultTemplate(),
	})
}

// HandleListProjects handles GET /v1/agents/{id}/projects.
func (s *Server) HandleListProjects(w http.ResponseWriter, r *http.Request) {
	uid, agentID, ok := s.resolveProjectScope(w, r)
	if !ok {
		return
	}
	rows, err := s.store.ListProjects(r.Context(), uid, agentID)
	if err != nil {
		writeFlatError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]map[string]any, 0, len(rows))
	for i := range rows {
		out = append(out, v1ProjectJSON(&rows[i]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"projects": out})
}

// HandleCreateProject handles POST /v1/agents/{id}/projects.
func (s *Server) HandleCreateProject(w http.ResponseWriter, r *http.Request) {
	uid, agentID, ok := s.resolveProjectScope(w, r)
	if !ok {
		return
	}
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32*1024)).Decode(&req); err != nil {
		writeFlatError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	name := strings.TrimSpace(req.Name)
	if len(name) > 200 {
		name = name[:200]
	}
	if name == "" {
		writeFlatError(w, http.StatusBadRequest, "name is required")
		return
	}
	desc := strings.TrimSpace(req.Description)
	if len(desc) > 4000 {
		desc = desc[:4000]
	}
	rec := &store.ProjectRecord{
		UserID:      uid,
		AgentID:     agentID,
		ID:          generateV1ProjectID(),
		Name:        name,
		Description: desc,
	}
	if err := s.store.SaveProject(r.Context(), rec); err != nil {
		writeFlatError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if saved, err := s.store.GetProject(r.Context(), uid, agentID, rec.ID); err == nil && saved != nil {
		writeJSON(w, http.StatusCreated, v1ProjectJSON(saved))
		return
	}
	writeJSON(w, http.StatusCreated, v1ProjectJSON(rec))
}

// HandleDeleteProject handles DELETE /v1/agents/{id}/projects/{pid}.
func (s *Server) HandleDeleteProject(w http.ResponseWriter, r *http.Request) {
	uid, agentID, ok := s.resolveProjectScope(w, r)
	if !ok {
		return
	}
	pid := strings.TrimSpace(r.PathValue("pid"))
	if pid == "" {
		writeFlatError(w, http.StatusBadRequest, "project id is required")
		return
	}
	if s.runtimeMgr != nil {
		_ = s.runtimeMgr.Stop(r.Context(), uid, agentID, pid, "")
	}
	if err := s.store.DeleteProject(r.Context(), uid, agentID, pid); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeFlatError(w, http.StatusNotFound, "project not found")
			return
		}
		writeFlatError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// HandleGetProjectRuntime handles GET /v1/agents/{id}/projects/{pid}/runtime.
func (s *Server) HandleGetProjectRuntime(w http.ResponseWriter, r *http.Request) {
	uid, agentID, pid, ok := s.requireV1Runtime(w, r)
	if !ok {
		return
	}
	rec, err := s.runtimeMgr.Get(r.Context(), uid, agentID, pid, "")
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeFlatError(w, http.StatusNotFound, "no runtime for this project")
			return
		}
		writeFlatError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, v1RuntimeJSON(rec))
}

// HandleProjectRuntimeUp handles POST /v1/agents/{id}/projects/{pid}/runtime/up.
func (s *Server) HandleProjectRuntimeUp(w http.ResponseWriter, r *http.Request) {
	uid, agentID, pid, ok := s.requireV1Runtime(w, r)
	if !ok {
		return
	}
	if proj, err := s.store.GetProject(r.Context(), uid, agentID, pid); err != nil || proj == nil {
		writeFlatError(w, http.StatusNotFound, "project not found")
		return
	}
	var req struct {
		TemplateRef string `json:"templateRef"`
		TemplateURL string `json:"templateUrl"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&req)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	rec, err := s.runtimeMgr.UpWithOptions(ctx, uid, agentID, pid, "", coderuntime.UpOptions{
		TemplateRef: req.TemplateRef,
		TemplateURL: req.TemplateURL,
	})
	if err != nil {
		writeFlatError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, v1RuntimeJSON(rec))
}

// HandleProjectRuntimeSleep handles POST /v1/agents/{id}/projects/{pid}/runtime/sleep.
func (s *Server) HandleProjectRuntimeSleep(w http.ResponseWriter, r *http.Request) {
	uid, agentID, pid, ok := s.requireV1Runtime(w, r)
	if !ok {
		return
	}
	if err := s.runtimeMgr.Sleep(r.Context(), uid, agentID, pid, ""); err != nil {
		writeFlatError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": coderuntime.StatusSleeping})
}

// HandleProjectRuntimeWake handles POST /v1/agents/{id}/projects/{pid}/runtime/wake.
func (s *Server) HandleProjectRuntimeWake(w http.ResponseWriter, r *http.Request) {
	uid, agentID, pid, ok := s.requireV1Runtime(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	rec, err := s.runtimeMgr.Wake(ctx, uid, agentID, pid, "")
	if err != nil {
		writeFlatError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, v1RuntimeJSON(rec))
}

// HandleProjectRuntimeDelete handles DELETE /v1/agents/{id}/projects/{pid}/runtime.
func (s *Server) HandleProjectRuntimeDelete(w http.ResponseWriter, r *http.Request) {
	uid, agentID, pid, ok := s.requireV1Runtime(w, r)
	if !ok {
		return
	}
	if err := s.runtimeMgr.Stop(r.Context(), uid, agentID, pid, ""); err != nil {
		writeFlatError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// HandleProjectPreview handles GET /v1/agents/{id}/projects/{pid}/preview.
func (s *Server) HandleProjectPreview(w http.ResponseWriter, r *http.Request) {
	uid, agentID, pid, ok := s.requireV1Runtime(w, r)
	if !ok {
		return
	}
	rec, err := s.runtimeMgr.Get(r.Context(), uid, agentID, pid, "")
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusOK, map[string]any{
				"status":     coderuntime.StatusNone,
				"previewUrl": "",
				"lastError":  "",
			})
			return
		}
		writeFlatError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":      rec.Status,
		"previewUrl":  rec.PreviewURL,
		"templateRef": rec.TemplateRef,
		"lastError":   rec.LastError,
	})
}

// HandleProjectRuntimeLogs handles GET /v1/agents/{id}/projects/{pid}/runtime/logs.
func (s *Server) HandleProjectRuntimeLogs(w http.ResponseWriter, r *http.Request) {
	uid, agentID, pid, ok := s.requireV1Runtime(w, r)
	if !ok {
		return
	}
	tail := 200
	if raw := r.URL.Query().Get("tail"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 2000 {
			tail = n
		}
	}
	logs, err := s.runtimeMgr.Logs(r.Context(), uid, agentID, pid, "", tail)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"logs": "", "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": logs})
}
