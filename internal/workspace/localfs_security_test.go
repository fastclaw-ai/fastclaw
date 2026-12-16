package workspace

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalFSBlocksSymlinkEscapes(t *testing.T) {
	ctx := context.Background()
	wsBase := t.TempDir()
	hostDir := t.TempDir()
	hostSecret := filepath.Join(hostDir, "secret.txt")
	if err := os.WriteFile(hostSecret, []byte("HOST_SECRET_DATA"), 0o600); err != nil {
		t.Fatal(err)
	}

	fsStore := NewLocalFS(wsBase)

	// Seed a legitimate file so the session dir exists.
	if err := fsStore.Put(ctx, "agent1", "", "sess1", "ok.txt", strings.NewReader("hello"), 5, ""); err != nil {
		t.Fatalf("seed Put failed: %v", err)
	}
	sessDir := fsStore.scopeDir("agent1", "", "sess1")

	// Simulate an in-container symlink pointing to host dir and host file.
	if err := os.Symlink(hostDir, filepath.Join(sessDir, "zzr")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostSecret, filepath.Join(sessDir, "leak.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(hostDir, "ESCAPED"), filepath.Join(sessDir, "dangling.txt")); err != nil {
		t.Fatal(err)
	}

	// 1. Read through directory symlink must fail.
	if _, err := fsStore.Get(ctx, "agent1", "", "sess1", "zzr/secret.txt"); err == nil {
		t.Fatal("Get through dir symlink succeeded, want error")
	}
	// 2. Read through file symlink must fail.
	if _, err := fsStore.Get(ctx, "agent1", "", "sess1", "leak.txt"); err == nil {
		t.Fatal("Get through file symlink succeeded, want error")
	}
	// 3. Stat through symlink must fail.
	if _, err := fsStore.Stat(ctx, "agent1", "", "sess1", "zzr/secret.txt"); err == nil {
		t.Fatal("Stat through dir symlink succeeded, want error")
	}
	// 4. Write through dir symlink must fail and not touch hostDir.
	if err := fsStore.Put(ctx, "agent1", "", "sess1", "zzr/ESCAPED", strings.NewReader("pwn"), 3, ""); err == nil {
		t.Fatal("Put through dir symlink succeeded, want error")
	}
	if _, err := os.Stat(filepath.Join(hostDir, "ESCAPED")); !os.IsNotExist(err) {
		t.Fatal("host file was created through dir symlink")
	}
	// 5. Write through dangling symlink must fail and not create target on host.
	if err := fsStore.Put(ctx, "agent1", "", "sess1", "dangling.txt", strings.NewReader("pwn"), 3, ""); err == nil {
		t.Fatal("Put through dangling symlink succeeded, want error")
	}
	if _, err := os.Stat(filepath.Join(hostDir, "ESCAPED")); !os.IsNotExist(err) {
		t.Fatal("host file was created through dangling symlink")
	}
	// 6. Delete through dir symlink must fail and not remove hostSecret.
	if err := fsStore.Delete(ctx, "agent1", "", "sess1", "zzr/secret.txt"); err == nil {
		t.Fatal("Delete through dir symlink succeeded, want error")
	}
	if _, err := os.Stat(hostSecret); err != nil {
		t.Fatalf("hostSecret should still exist: %v", err)
	}
	// 7. List must skip all symlinks and only return regular file ok.txt.
	objs, err := fsStore.List(ctx, "agent1", "", "sess1")
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(objs) != 1 || objs[0].Path != "ok.txt" {
		t.Fatalf("List returned %+v, want only ok.txt", objs)
	}
}

func TestLocalFSBlocksCrossSessionAndScopeDirSymlinks(t *testing.T) {
	ctx := context.Background()
	wsBase := t.TempDir()
	hostDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(hostDir, "etc_host"), []byte("HOST"), 0o600); err != nil {
		t.Fatal(err)
	}
	fsStore := NewLocalFS(wsBase)

	// Two sessions of the same agent.
	if err := fsStore.Put(ctx, "agent1", "", "s1", "a.txt", strings.NewReader("a"), 1, ""); err != nil {
		t.Fatal(err)
	}
	if err := fsStore.Put(ctx, "agent1", "", "s2", "secret.txt", strings.NewReader("other-session"), 13, ""); err != nil {
		t.Fatal(err)
	}
	// Relative symlink inside s1 pointing into sibling session s2.
	s1Dir := fsStore.scopeDir("agent1", "", "s1")
	if err := os.Symlink("../s2/secret.txt", filepath.Join(s1Dir, "cross.txt")); err != nil {
		t.Fatal(err)
	}
	// Even when accessed at the agent-root level (as HTTP handlers do),
	// reading through the symlink must be denied.
	if _, err := fsStore.Get(ctx, "agent1", "", "", "sessions/s1/cross.txt"); err == nil {
		t.Fatal("cross-session symlink Get via agent root succeeded, want error")
	}

	// Simulate a project container replacing its session subdir with a symlink
	// to a host directory.
	projDir := fsStore.scopeDir("agent1", "p1", "")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostDir, filepath.Join(projDir, "evil_sess")); err != nil {
		t.Fatal(err)
	}
	if _, err := fsStore.Get(ctx, "agent1", "p1", "evil_sess", "etc_host"); err == nil {
		t.Fatal("Get through symlinked scope dir succeeded, want error")
	}
	if err := fsStore.Put(ctx, "agent1", "p1", "evil_sess", "pwn.txt", strings.NewReader("x"), 1, ""); err == nil {
		t.Fatal("Put through symlinked scope dir succeeded, want error")
	}

	// Direct ".." traversal must be rejected.
	if _, err := fsStore.Get(ctx, "agent1", "", "s1", "../s2/secret.txt"); err == nil {
		t.Fatal("Get with .. traversal succeeded, want error")
	}
	if _, err := fsStore.Get(ctx, "agent1", "", "s1", "/../s2/secret.txt"); err == nil {
		t.Fatal("Get with /.. traversal succeeded, want error")
	}
}
