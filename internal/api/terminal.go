package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fastclaw-ai/fastclaw/internal/sandbox"
	"github.com/gorilla/websocket"
)

var terminalUpgrader = websocket.Upgrader{
	ReadBufferSize:  8192,
	WriteBufferSize: 8192,
	CheckOrigin:     func(*http.Request) bool { return true },
}

func (s *Server) resolveSessionSandbox(ctx context.Context, r *http.Request, ns, agentID, projectID, sessionKey string) (sandbox.Executor, error) {
	if s.resolver == nil {
		return nil, fmt.Errorf("runtime resolver unavailable")
	}
	space, err := s.resolver.UserSpaceFor(ns)
	if err != nil || space == nil || space.Agents == nil {
		return nil, fmt.Errorf("agent workspace unavailable")
	}
	ag := space.Agents.AgentByID(agentID)
	if ag == nil {
		if injector, ok := s.resolver.(AgentInjector); ok {
			if err := injector.EnsureAgent(ctx, ns, agentID); err != nil {
				return nil, fmt.Errorf("failed to load agent: %w", err)
			}
			ag = space.Agents.AgentByID(agentID)
			if ag == nil {
				if space, err = s.resolver.UserSpaceFor(ns); err == nil && space != nil && space.Agents != nil {
					ag = space.Agents.AgentByID(agentID)
				}
			}
		}
	}
	if ag == nil {
		return nil, fmt.Errorf("agent not loaded")
	}
	ex, err := ag.SandboxExecutor(ctx, projectID, sessionKey)
	if err != nil {
		return nil, err
	}
	if ex == nil {
		return nil, fmt.Errorf("sandbox is not enabled for this agent")
	}
	return ex, nil
}

// HandleExecSessionCommand handles
// POST /v1/agents/{id}/sessions/{session}/exec: runs one command in the
// conversation's isolated sandbox workspace.
func (s *Server) HandleExecSessionCommand(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireAgentAPI(w, r)
	if !ok {
		return
	}
	rec, err := s.appAgent(r, r.PathValue("id"))
	if err != nil {
		writeAgentNotFound(w)
		return
	}
	sessionKey := r.PathValue("session")
	projectID := strings.TrimSpace(r.URL.Query().Get("project_id"))
	if sessionKey == "" {
		writeAPIError(w, http.StatusNotFound, errTypeNotFound, codeFileNotFound, "session not found")
		return
	}
	ns := ident.EffectiveUserID()
	ctx := r.Context()
	if projectID != "" {
		if proj, err := s.store.GetProject(ctx, ns, rec.ID, projectID); err != nil || proj == nil {
			writeAPIError(w, http.StatusNotFound, errTypeNotFound, codeFileNotFound, "project not found")
			return
		}
	}

	var req struct {
		Command        string `json:"command"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeBadRequest(w, "invalid exec request body")
		return
	}
	if strings.TrimSpace(req.Command) == "" {
		writeBadRequest(w, "command is required")
		return
	}
	timeoutSec := req.TimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = 30
	}
	if timeoutSec > 120 {
		timeoutSec = 120
	}

	ex, err := s.resolveSessionSandbox(ctx, r, ns, rec.ID, projectID, sessionKey)
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, errTypeServer, codeNotConfigured, err.Error())
		return
	}
	out, execErr := ex.Exec(ctx, req.Command, time.Duration(timeoutSec)*time.Second)
	res := map[string]any{
		"output":    out,
		"exit_code": 0,
		"backend":   ex.Backend(),
	}
	if execErr != nil {
		res["exit_code"] = 1
		res["error"] = execErr.Error()
	}
	writeJSON(w, http.StatusOK, res)
}

// HandleSessionTerminal handles
// GET /v1/agents/{id}/sessions/{session}/terminal: upgrades to a WebSocket
// terminal attached to the conversation's isolated sandbox. Uses a real PTY
// when the sandbox backend implements PTYSpawner, otherwise runs an interactive
// shell loop over Executor.Exec so every backend works seamlessly with xterm.js.
func (s *Server) HandleSessionTerminal(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireAgentAPI(w, r)
	if !ok {
		return
	}
	rec, err := s.appAgent(r, r.PathValue("id"))
	if err != nil {
		writeAgentNotFound(w)
		return
	}
	sessionKey := r.PathValue("session")
	projectID := strings.TrimSpace(r.URL.Query().Get("project_id"))
	if sessionKey == "" {
		writeAPIError(w, http.StatusNotFound, errTypeNotFound, codeFileNotFound, "session not found")
		return
	}
	ns := ident.EffectiveUserID()
	ctx := r.Context()
	if projectID != "" {
		if proj, err := s.store.GetProject(ctx, ns, rec.ID, projectID); err != nil || proj == nil {
			writeAPIError(w, http.StatusNotFound, errTypeNotFound, codeFileNotFound, "project not found")
			return
		}
	}

	cols, _ := strconv.Atoi(r.URL.Query().Get("cols"))
	rows, _ := strconv.Atoi(r.URL.Query().Get("rows"))
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}

	ex, err := s.resolveSessionSandbox(ctx, r, ns, rec.ID, projectID, sessionKey)
	if err != nil {
		slog.Warn("terminal sandbox resolve failed", "user", ns, "agent", rec.ID, "session", sessionKey, "error", err)
		writeAPIError(w, http.StatusServiceUnavailable, errTypeServer, codeNotConfigured, err.Error())
		return
	}

	conn, err := terminalUpgrader.Upgrade(w, r, nil)
	if err != nil {
		slog.Warn("terminal websocket upgrade failed", "user", ns, "agent", rec.ID, "error", err)
		return
	}
	defer conn.Close()

	// Try native PTY first when the sandbox backend supports it.
	if spawner, ok := ex.(sandbox.PTYSpawner); ok {
		ptySess, ptyErr := spawner.SpawnPTY(ctx, cols, rows)
		if ptyErr == nil {
			bridgeWSToPTY(conn, ptySess)
			return
		}
	}

	// Fallback: interactive shell loop backed by Executor.Exec.
	runExecFallbackShell(ctx, conn, ex)
}

func bridgeWSToPTY(conn *websocket.Conn, ptySess sandbox.PTYSession) {
	defer ptySess.Close()
	var writeMu sync.Mutex
	sendBin := func(b []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return conn.WriteMessage(websocket.BinaryMessage, b)
	}
	sendJSON := func(v any) {
		raw, _ := json.Marshal(v)
		writeMu.Lock()
		_ = conn.WriteMessage(websocket.TextMessage, raw)
		writeMu.Unlock()
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 8192)
		for {
			n, err := ptySess.Read(buf)
			if n > 0 {
				if werr := sendBin(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				if err != io.EOF {
					sendJSON(map[string]any{"error": err.Error()})
				}
				sendJSON(map[string]any{"exit": true})
				return
			}
		}
	}()

	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			_ = ptySess.Close()
			<-done
			return
		}
		switch msgType {
		case websocket.BinaryMessage:
			if len(data) > 0 {
				_, _ = ptySess.Write(data)
			}
		case websocket.TextMessage:
			var msg struct {
				Resize *struct {
					Cols int `json:"cols"`
					Rows int `json:"rows"`
				} `json:"resize"`
			}
			if json.Unmarshal(data, &msg) == nil && msg.Resize != nil {
				_ = ptySess.Resize(msg.Resize.Cols, msg.Resize.Rows)
			}
		}
	}
}

func runExecFallbackShell(ctx context.Context, conn *websocket.Conn, ex sandbox.Executor) {
	var writeMu sync.Mutex
	writeText := func(s string) {
		writeMu.Lock()
		_ = conn.WriteMessage(websocket.BinaryMessage, []byte(s))
		writeMu.Unlock()
	}

	cwd := "/workspace"
	prompt := func() {
		writeText(fmt.Sprintf("\r\n\x1b[36m%s\x1b[0m \x1b[32m$\x1b[0m ", cwd))
	}

	writeText(fmt.Sprintf("\x1b[90mConnected to %s sandbox\x1b[0m", ex.Backend()))
	prompt()

	var lineBuf []rune
	var runningCancel context.CancelFunc
	var runMu sync.Mutex

	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			runMu.Lock()
			if runningCancel != nil {
				runningCancel()
			}
			runMu.Unlock()
			return
		}
		if msgType != websocket.BinaryMessage {
			continue
		}
		for _, ch := range string(data) {
			switch ch {
			case '\x03': // Ctrl+C
				runMu.Lock()
				if runningCancel != nil {
					runningCancel()
					runningCancel = nil
				}
				runMu.Unlock()
				lineBuf = nil
				writeText("^C")
				prompt()
			case '\x0c': // Ctrl+L
				writeText("\x1b[2J\x1b[H")
				prompt()
				if len(lineBuf) > 0 {
					writeText(string(lineBuf))
				}
			case '\x7f', '\b': // Backspace
				if len(lineBuf) > 0 {
					lineBuf = lineBuf[:len(lineBuf)-1]
					writeText("\b \b")
				}
			case '\r', '\n':
				cmd := strings.TrimSpace(string(lineBuf))
				lineBuf = nil
				writeText("\r\n")
				if cmd == "" {
					prompt()
					continue
				}
				if cmd == "clear" {
					writeText("\x1b[2J\x1b[H")
					prompt()
					continue
				}
				if cmd == "exit" {
					writeText("exit\r\n")
					raw, _ := json.Marshal(map[string]any{"exit": true})
					writeMu.Lock()
					_ = conn.WriteMessage(websocket.TextMessage, raw)
					writeMu.Unlock()
					return
				}
				if cmd == "cd" || strings.HasPrefix(cmd, "cd ") {
					target := strings.TrimSpace(strings.TrimPrefix(cmd, "cd"))
					if target == "" || target == "~" {
						target = "/workspace"
					}
					next := target
					if !strings.HasPrefix(next, "/") {
						next = path.Clean(cwd + "/" + next)
					}
					checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
					out, cerr := ex.Exec(checkCtx, fmt.Sprintf("cd %q && pwd", next), 10*time.Second)
					cancel()
					if cerr != nil {
						writeText(fmt.Sprintf("\x1b[31mcd: %s\x1b[0m\r\n", strings.TrimSpace(out)))
					} else if resolved := strings.TrimSpace(out); resolved != "" {
						cwd = resolved
					}
					prompt()
					continue
				}
				runCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
				runMu.Lock()
				runningCancel = cancel
				runMu.Unlock()
				wrapped := fmt.Sprintf("cd %q 2>/dev/null; %s", cwd, cmd)
				out, execErr := ex.Exec(runCtx, wrapped, 120*time.Second)
				cancel()
				runMu.Lock()
				runningCancel = nil
				runMu.Unlock()
				if out != "" {
					formatted := strings.ReplaceAll(strings.ReplaceAll(out, "\r\n", "\n"), "\n", "\r\n")
					writeText(formatted)
					if !strings.HasSuffix(formatted, "\r\n") {
						writeText("\r\n")
					}
				}
				if execErr != nil && out == "" {
					writeText(fmt.Sprintf("\x1b[31m%s\x1b[0m\r\n", execErr.Error()))
				}
				prompt()
			default:
				if ch >= 0x20 {
					lineBuf = append(lineBuf, ch)
					writeText(string(ch))
				}
			}
		}
	}
}
