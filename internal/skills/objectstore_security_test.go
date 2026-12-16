package skills

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fastclaw-ai/fastclaw/internal/workspace"
)

func TestSkillObjectStoreSyncBlocksSymlinks(t *testing.T) {
	ctx := context.Background()
	hostDir := t.TempDir()
	hostSecret := filepath.Join(hostDir, "secret.txt")
	if err := os.WriteFile(hostSecret, []byte("HOST_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}

	skillsRoot := t.TempDir()
	ws := workspace.NewLocalFS(t.TempDir())

	// 1. Symlinked skill directory must be rejected by SyncSkillUp and skipped by MirrorSkillsUp.
	if err := os.Symlink(hostDir, filepath.Join(skillsRoot, "symdir")); err != nil {
		t.Fatal(err)
	}
	if err := SyncSkillUp(ctx, ws, "_user_u1", "symdir", skillsRoot); err == nil {
		t.Fatal("SyncSkillUp on symlinked skill dir succeeded, want error")
	}

	// 2. Real skill directory with symlinked SKILL.md must be skipped by MirrorSkillsUp
	// and symlinked file skipped by SyncSkillUp.
	realSkill := filepath.Join(skillsRoot, "mixed")
	if err := os.MkdirAll(realSkill, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostSecret, filepath.Join(realSkill, "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if err := MirrorSkillsUp(ctx, ws, "_user_u1", skillsRoot); err != nil {
		t.Fatalf("MirrorSkillsUp failed: %v", err)
	}
	objs, err := ws.List(ctx, "_user_u1", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 0 {
		t.Fatalf("MirrorSkillsUp uploaded symlinked skill files: %+v", objs)
	}

	// 3. HydrateSkillsDown must refuse to write through a symlink pre-planted in skillsRoot.
	if err := ws.Put(ctx, "_user_u2", "", "", "skills/evil/ESCAPED", strings.NewReader("PWN"), 3, ""); err != nil {
		t.Fatal(err)
	}
	hydrateRoot := t.TempDir()
	if err := os.Symlink(hostDir, filepath.Join(hydrateRoot, "evil")); err != nil {
		t.Fatal(err)
	}
	if err := HydrateSkillsDown(ctx, ws, "_user_u2", hydrateRoot); err != nil {
		t.Fatalf("HydrateSkillsDown returned unexpected error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(hostDir, "ESCAPED")); !os.IsNotExist(err) {
		t.Fatal("HydrateSkillsDown wrote to host dir through pre-planted symlink")
	}
}
