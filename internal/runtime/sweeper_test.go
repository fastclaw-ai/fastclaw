package runtime

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/fastclaw-ai/fastclaw/internal/sandbox"
	"github.com/fastclaw-ai/fastclaw/internal/store"
)

type fakePool struct {
	released []string
}

func (p *fakePool) Get(context.Context, string, string, string) (sandbox.Executor, error) {
	return nil, nil
}
func (p *fakePool) Release(agentID, projectID, sessionID string) error {
	p.released = append(p.released, agentID+"|"+projectID+"|"+sessionID)
	return nil
}
func (p *fakePool) CloseAll()       {}
func (p *fakePool) Backend() string { return "boxlite" }

type fakeRuntimeStore struct {
	store.Store
	rows map[string]store.ProjectRuntimeRecord
}

func (s *fakeRuntimeStore) key(userID, agentID, projectID string) string {
	return userID + "|" + agentID + "|" + projectID
}
func (s *fakeRuntimeStore) GetProjectRuntime(_ context.Context, userID, agentID, projectID string) (*store.ProjectRuntimeRecord, error) {
	r, ok := s.rows[s.key(userID, agentID, projectID)]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := r
	return &cp, nil
}
func (s *fakeRuntimeStore) SaveProjectRuntime(_ context.Context, r *store.ProjectRuntimeRecord) error {
	s.rows[s.key(r.UserID, r.AgentID, r.ProjectID)] = *r
	return nil
}
func (s *fakeRuntimeStore) ListAllProjectRuntimes(_ context.Context) ([]store.ProjectRuntimeRecord, error) {
	out := make([]store.ProjectRuntimeRecord, 0, len(s.rows))
	for _, r := range s.rows {
		out = append(out, r)
	}
	return out, nil
}

func TestSweepIdleReleasesPooledSandbox(t *testing.T) {
	st := &fakeRuntimeStore{rows: map[string]store.ProjectRuntimeRecord{}}
	now := time.Now()
	st.rows["u1|builder|proj_old"] = store.ProjectRuntimeRecord{
		UserID:     "u1",
		AgentID:    "builder",
		ProjectID:  "proj_old",
		Status:     StatusRunning,
		PreviewURL: "https://3000-box_1.proxy.boxlite.ai",
		UpdatedAt:  now.Add(-30 * time.Minute),
	}
	st.rows["u1|builder|proj_fresh"] = store.ProjectRuntimeRecord{
		UserID:     "u1",
		AgentID:    "builder",
		ProjectID:  "proj_fresh",
		Status:     StatusRunning,
		PreviewURL: "https://3000-box_2.proxy.boxlite.ai",
		UpdatedAt:  now.Add(-2 * time.Minute),
	}

	pool := &fakePool{}
	mgr := NewManager(st, t.TempDir(), "", nil, "", "boxlite", pool)

	slept := mgr.SweepIdle(context.Background(), 15*time.Minute)
	if slept != 1 {
		t.Fatalf("expected 1 runtime swept, got %d", slept)
	}
	if len(pool.released) != 1 || pool.released[0] != "builder|proj_old|" {
		t.Fatalf("unexpected released sandboxes: %v", pool.released)
	}
	if got := st.rows["u1|builder|proj_old"]; got.Status != StatusSleeping || got.PreviewURL != "" {
		t.Fatalf("old runtime should be sleeping with empty previewUrl: %+v", got)
	}
	if got := st.rows["u1|builder|proj_fresh"]; got.Status != StatusRunning {
		t.Fatalf("fresh runtime should stay running: %+v", got)
	}
}

func TestValidateTemplateURL(t *testing.T) {
	if err := validateTemplateURL("https://r2.example.com/tpl.tar.gz"); err != nil {
		t.Fatalf("valid https URL rejected: %v", err)
	}
	if err := validateTemplateURL("file:///etc/passwd"); err == nil {
		t.Fatalf("file URL should be rejected")
	}
	cmd := buildTemplateURLScaffold("https://r2.example.com/tpl.tar.gz?sig=1&a=2")
	if !strings.Contains(cmd, "'https://r2.example.com/tpl.tar.gz?sig=1&a=2'") {
		t.Fatalf("URL not properly shell-quoted in scaffold command: %s", cmd)
	}
}

type fakePooledExecutor struct {
	sandbox.Executor
	cmds      []string
	onExec    func(cmd string) (string, error)
	exposeURL string
}

func (e *fakePooledExecutor) Exec(_ context.Context, cmd string, _ time.Duration) (string, error) {
	e.cmds = append(e.cmds, cmd)
	if e.onExec != nil {
		return e.onExec(cmd)
	}
	return "", nil
}
func (e *fakePooledExecutor) Close() error    { return nil }
func (e *fakePooledExecutor) Backend() string { return "boxlite" }
func (e *fakePooledExecutor) ExposePort(_ context.Context, _ int) (string, error) {
	return e.exposeURL, nil
}

type fakeExecPool struct {
	fakePool
	ex sandbox.Executor
}

func (p *fakeExecPool) Get(context.Context, string, string, string) (sandbox.Executor, error) {
	return p.ex, nil
}

func TestWaitForDevServerExecFailsFastOnProcessExit(t *testing.T) {
	ex := &fakePooledExecutor{
		onExec: func(cmd string) (string, error) {
			if strings.Contains(cmd, "kill -0") {
				return "EXITED\n", nil
			}
			if strings.Contains(cmd, "tail -n 40") {
				return "Error: Command \"dev\" not found\n", nil
			}
			return "", nil
		},
	}
	mgr := NewManager(nil, t.TempDir(), "", nil, "", "boxlite", &fakeExecPool{ex: ex})
	start := time.Now()
	err := mgr.waitForDevServerExec(context.Background(), ex, 3000, 5*time.Minute)
	if err == nil {
		t.Fatal("expected fail-fast error, got nil")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("fail-fast took too long: %s", time.Since(start))
	}
	if !strings.Contains(err.Error(), "exited before listening on port 3000") || !strings.Contains(err.Error(), `Command "dev" not found`) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestUpViaPoolAutoDetectsExistingSubdirProject(t *testing.T) {
	st := &fakeRuntimeStore{rows: map[string]store.ProjectRuntimeRecord{}}
	ex := &fakePooledExecutor{
		exposeURL: "https://3000-box_todo.proxy.boxlite.ai",
		onExec: func(cmd string) (string, error) {
			switch {
			case strings.Contains(cmd, "/workspace/*/package.json"):
				return "todo-next\n", nil
			case strings.Contains(cmd, "kill -0"):
				return "UP:200\n", nil
			case strings.Contains(cmd, "127.0.0.1:3000/"):
				return "000\n", nil
			default:
				return "started\n", nil
			}
		},
	}
	mgr := NewManager(st, t.TempDir(), "", nil, "", "boxlite", &fakeExecPool{ex: ex})
	mgr.RegisterTemplate("shipany-tanstack", TemplateSpec{
		DevPort:     3000,
		ScaffoldCmd: "echo SHOULD_NOT_SCAFFOLD && exit 1",
		DevCmd:      "echo SHOULD_NOT_USE_TEMPLATE_DEV",
	})

	rec, err := mgr.UpWithOptions(context.Background(), "u1", "agt_1", "", "sess_1", UpOptions{})
	if err != nil {
		t.Fatalf("UpWithOptions failed: %v", err)
	}
	if rec.Status != StatusRunning || rec.PreviewURL != "https://3000-box_todo.proxy.boxlite.ai" {
		t.Fatalf("unexpected runtime record: %+v", rec)
	}
	if rec.TemplateRef != "workspace:todo-next" {
		t.Fatalf("want TemplateRef=workspace:todo-next, got %q", rec.TemplateRef)
	}
	var launchedExisting bool
	for _, cmd := range ex.cmds {
		if strings.Contains(cmd, "SHOULD_NOT_SCAFFOLD") {
			t.Fatalf("template scaffold should not run for existing workspace project: %s", cmd)
		}
		if strings.Contains(cmd, "/workspace/todo-next") && strings.Contains(cmd, "next dev -H 0.0.0.0 -p 3000") {
			launchedExisting = true
		}
	}
	if !launchedExisting {
		t.Fatalf("expected dev launch targeting /workspace/todo-next, commands were: %v", ex.cmds)
	}
}

func TestCleanAppDir(t *testing.T) {
	if got, err := cleanAppDir("todo-next/"); err != nil || got != "todo-next" {
		t.Fatalf("cleanAppDir(todo-next/) = %q, %v", got, err)
	}
	if got, err := cleanAppDir("."); err != nil || got != "" {
		t.Fatalf("cleanAppDir(.) = %q, %v", got, err)
	}
	for _, bad := range []string{"../etc", "/etc", "a/../../b", "a\\b"} {
		if _, err := cleanAppDir(bad); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
}
