package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAppendSkillMountsSkipsSymlinks(t *testing.T) {
	hostSecretDir := t.TempDir()
	skillDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("manifest"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "main.py"), []byte("print(1)"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostSecretDir, filepath.Join(skillDir, "loot")); err != nil {
		t.Fatal(err)
	}

	args := appendSkillMounts(nil, skillDir, "/skills/pwn")
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "loot") || strings.Contains(joined, hostSecretDir) {
		t.Fatalf("appendSkillMounts included symlink mount: %v", args)
	}
	if !strings.Contains(joined, "/skills/pwn/main.py:ro") {
		t.Fatalf("appendSkillMounts dropped regular file main.py: %v", args)
	}
	if strings.Contains(joined, "SKILL.md") {
		t.Fatalf("appendSkillMounts exposed SKILL.md: %v", args)
	}
}

func TestDockerSnapshotWorkspaceSkipsSymlinks(t *testing.T) {
	hostDir := t.TempDir()
	hostSecret := filepath.Join(hostDir, "secret.txt")
	if err := os.WriteFile(hostSecret, []byte("HOST_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}

	wsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsDir, "ok.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostSecret, filepath.Join(wsDir, "leak.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostDir, filepath.Join(wsDir, "dirleak")); err != nil {
		t.Fatal(err)
	}

	ex := &DockerExecutor{sb: &DockerSandbox{workspace: wsDir}}
	snap, err := ex.SnapshotWorkspace(context.Background())
	if err != nil {
		t.Fatalf("SnapshotWorkspace failed: %v", err)
	}
	if len(snap) != 1 || string(snap["ok.txt"]) != "ok" {
		t.Fatalf("SnapshotWorkspace = %v, want only ok.txt", snap)
	}
}
