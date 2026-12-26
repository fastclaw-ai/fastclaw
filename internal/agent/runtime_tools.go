package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	coderuntime "github.com/fastclaw-ai/fastclaw/internal/runtime"
)

// SetProjectRuntime turns this agent into a coding agent: it wires the
// project runtime manager and registers the preview tools. Called once at
// boot by attachProjectRuntimeToAgents. Passing nil is a no-op (the agent
// stays a plain assistant). Safe to call repeatedly — tool registration
// overwrites by name.
func (a *Agent) SetProjectRuntime(m *coderuntime.Manager) {
	a.projectRuntime = m
	if m == nil {
		return
	}
	a.registerProjectRuntimeTools()
}

// registerProjectRuntimeTools adds start_app_preview + app_preview_logs to
// the agent's tool registry. The closures read the in-flight turn's
// identity (user / project) off the registry at call time, so a single
// registration serves every turn.
func (a *Agent) registerProjectRuntimeTools() {
	reg := a.registry

	// Surface the registered templates so the model can pick one by name
	// (and knows the default). Built at registration time — the manager has
	// every RegisterTemplate applied before SetProjectRuntime runs.
	tmplDesc := "Template ref to scaffold from on first boot (e.g. \"shipany-tanstack\"). Optional once a runtime already exists; the deployment's default is used when omitted."
	if refs := a.projectRuntime.Templates(); len(refs) > 0 {
		tmplDesc = fmt.Sprintf("Template ref to scaffold from on first boot. Available: %s — the first is the default, used when omitted. Optional once a runtime already exists.",
			strings.Join(refs, ", "))
	}

	reg.Register(
		"start_app_preview",
		"PRIMARY tool for building or previewing a web app / website / landing page / dashboard — INCLUDING existing Next.js/Vite/React projects in the workspace (pass `dir`, e.g. `dir: \"todo-next\"`, or omit to auto-detect) and template requests like 'use template X to make Y'. "+
			"Do NOT search for skills (find-skills / `npx skills find`) and do NOT hand-run a dev server via exec — call this tool instead. "+
			"If a project already exists in the workspace (or in `dir`), it boots that project's dev server directly; otherwise it scaffolds from the template on first call, starts its dev server, and returns a live preview URL that hot-reloads as you edit files. "+
			"Works in any chat: if the chat is inside a project the app is homed there (shared/persistent); otherwise it lives in this chat's own workspace. Safe to call again to re-fetch the URL.",
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"dir": map[string]any{
					"type":        "string",
					"description": "Optional workspace subdirectory containing an existing web app (e.g. \"todo-next\") to preview directly without scaffolding a template.",
				},
				"template": map[string]any{
					"type":        "string",
					"description": tmplDesc,
				},
			},
		},
		func(ctx context.Context, raw json.RawMessage) (string, error) {
			if a.projectRuntime == nil {
				return "App preview is not enabled on this deployment.", nil
			}
			userID := reg.EffectiveUserID()
			if userID == "" {
				return "", fmt.Errorf("start_app_preview: no user resolved for this turn")
			}
			// Home the app in the project when there is one, else in this
			// chat's own session workspace — so a preview works without a
			// pre-created project.
			projectID := reg.ProjectID()
			sessionID := reg.SessionID()
			if projectID == "" && sessionID == "" {
				return "", fmt.Errorf("start_app_preview: no project or chat session to home the app in")
			}
			var args struct {
				Dir      string `json:"dir"`
				Template string `json:"template"`
			}
			_ = json.Unmarshal(raw, &args)
			rec, err := a.projectRuntime.UpWithOptions(ctx, userID, a.name, projectID, sessionID, coderuntime.UpOptions{
				TemplateRef: strings.TrimSpace(args.Template),
				AppDir:      strings.TrimSpace(args.Dir),
			})
			if err != nil {
				return "", fmt.Errorf("start_app_preview: %w", err)
			}
			// Redirect file tools into AppSubdir only on the local Docker
			// template path; pooled sandboxes and existing workspace projects
			// already operate directly in /workspace.
			if !a.projectRuntime.UsesPool() && !strings.HasPrefix(rec.TemplateRef, "workspace") {
				reg.SetCodingSubdir(coderuntime.AppSubdir)
				return fmt.Sprintf(
					"Preview is live: %s (status: %s, template: %s).\n"+
						"The app lives in the `%s/` folder of the workspace. Your file tools are already "+
						"scoped there, so just edit files normally (e.g. write_file \"src/routes/index.tsx\") — "+
						"they land in the app and the dev server hot-reloads. "+
						"Use app_preview_logs if a change doesn't show up (build error).\n"+
						"IMPORTANT: do NOT change the dev server port or the framework config's server.port "+
						"(e.g. vite.config.ts) — the preview is mapped to port %d; changing it breaks the link.",
					rec.PreviewURL, rec.Status, rec.TemplateRef, coderuntime.AppSubdir, rec.DevPort), nil
			}
			dirNote := "the workspace root"
			if strings.HasPrefix(rec.TemplateRef, "workspace:") {
				dirNote = fmt.Sprintf("`%s/`", strings.TrimPrefix(rec.TemplateRef, "workspace:"))
			}
			return fmt.Sprintf(
				"Preview is live: %s (status: %s, source: %s).\n"+
					"The dev server is serving %s on port %d and hot-reloads as you edit files. "+
					"Use app_preview_logs if a change doesn't show up (build error).",
				rec.PreviewURL, rec.Status, rec.TemplateRef, dirNote, rec.DevPort), nil
		},
	)

	reg.Register(
		"app_preview_logs",
		"Tail the dev-server log of the current project's preview. Use this to diagnose why an edit didn't render (compile error, crash) after start_app_preview.",
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tail": map[string]any{
					"type":        "integer",
					"description": "How many trailing log lines to return (default 200).",
				},
			},
		},
		func(ctx context.Context, raw json.RawMessage) (string, error) {
			if a.projectRuntime == nil {
				return "App preview is not enabled on this deployment.", nil
			}
			userID := reg.EffectiveUserID()
			projectID := reg.ProjectID()
			sessionID := reg.SessionID()
			if projectID == "" && sessionID == "" {
				return "No project or chat session, so there's no preview to read logs from.", nil
			}
			var args struct {
				Tail int `json:"tail"`
			}
			_ = json.Unmarshal(raw, &args)
			if args.Tail <= 0 {
				args.Tail = 200
			}
			out, err := a.projectRuntime.Logs(ctx, userID, a.name, projectID, sessionID, args.Tail)
			if err != nil {
				return fmt.Sprintf("Couldn't read preview logs: %v (is the preview running? call start_app_preview first).", err), nil
			}
			if strings.TrimSpace(out) == "" {
				return "Dev server log is empty so far.", nil
			}
			return out, nil
		},
	)
}
