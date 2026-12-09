package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSandboxSkillSymlinkEscapeBlocked(t *testing.T) {
	ctx := context.Background()
	hostDir := t.TempDir()
	hostSecret := filepath.Join(hostDir, "hostname")
	if err := os.WriteFile(hostSecret, []byte("HOST-MACHINE-SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	userRoot := t.TempDir()
	skillsDir := filepath.Join(userRoot, "skills")
	if err := os.MkdirAll(skillsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Reproduce the exact reported attack:
	//   ln -s /etc /root/.agents/skills/zzr
	//   ln -s /home/host /root/.agents/skills/zzw
	if err := os.Symlink(hostDir, filepath.Join(skillsDir, "zzr")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostDir, filepath.Join(skillsDir, "zzw")); err != nil {
		t.Fatal(err)
	}
	// Also test a dangling symlink leaf pointing outside the skills dir.
	if err := os.Symlink(filepath.Join(hostDir, "DANGLING_ESCAPED"), filepath.Join(skillsDir, "zzd")); err != nil {
		t.Fatal(err)
	}

	wsDir := t.TempDir()
	r := NewRegistry(wsDir, wsDir)
	r.SetUserSkillsRoot(userRoot)
	r.SetExecutor(fakeExecutor{})

	// 1. read_file("skills/zzr/hostname") must NOT read the host file.
	rawRead, _ := json.Marshal(readFileArgs{Path: "skills/zzr/hostname"})
	out, err := r.Execute(ctx, "read_file", string(rawRead))
	if err == nil || !errors.Is(err, errOutsideSandbox) {
		t.Fatalf("read_file through skill symlink = (%q, %v), want errOutsideSandbox", out, err)
	}
	if strings.Contains(out, "HOST-MACHINE-SECRET") {
		t.Fatal("read_file leaked host file content")
	}

	// 2. write_file("skills/zzw/ESCAPED", ...) must NOT create a file on the host.
	rawWrite, _ := json.Marshal(writeFileArgs{Path: "skills/zzw/ESCAPED", Content: "PWNED"})
	if _, err := r.Execute(ctx, "write_file", string(rawWrite)); err == nil || !errors.Is(err, errOutsideSandbox) {
		t.Fatalf("write_file through skill dir symlink err = %v, want errOutsideSandbox", err)
	}
	if _, err := os.Stat(filepath.Join(hostDir, "ESCAPED")); !os.IsNotExist(err) {
		t.Fatal("write_file escaped onto host via dir symlink")
	}

	// 3. write_file("skills/zzd", ...) through dangling symlink must fail.
	rawDangling, _ := json.Marshal(writeFileArgs{Path: "skills/zzd", Content: "PWNED"})
	if _, err := r.Execute(ctx, "write_file", string(rawDangling)); err == nil || !errors.Is(err, errOutsideSandbox) {
		t.Fatalf("write_file through dangling skill symlink err = %v, want errOutsideSandbox", err)
	}
	if _, err := os.Stat(filepath.Join(hostDir, "DANGLING_ESCAPED")); !os.IsNotExist(err) {
		t.Fatal("write_file escaped onto host via dangling symlink")
	}

	// 4. Legitimate chat-created skill write & read still work.
	rawLegitWrite, _ := json.Marshal(writeFileArgs{Path: "skills/good/SKILL.md", Content: "---\nname: good\n---\nok"})
	if _, err := r.Execute(ctx, "write_file", string(rawLegitWrite)); err != nil {
		t.Fatalf("legitimate skill write failed: %v", err)
	}
	rawLegitRead, _ := json.Marshal(readFileArgs{Path: "skills/good/SKILL.md"})
	got, err := r.Execute(ctx, "read_file", string(rawLegitRead))
	if err != nil || !strings.Contains(got, "name: good") {
		t.Fatalf("legitimate skill read = (%q, %v), want content", got, err)
	}
}

func TestResolvePathSandboxedBlocksSymlinks(t *testing.T) {
	sandboxRoot := t.TempDir()
	hostDir := t.TempDir()
	hostSecret := filepath.Join(hostDir, "secret.txt")
	if err := os.WriteFile(hostSecret, []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(hostDir, filepath.Join(sandboxRoot, "dirlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostSecret, filepath.Join(sandboxRoot, "filelink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(hostDir, "newfile.txt"), filepath.Join(sandboxRoot, "dangling")); err != nil {
		t.Fatal(err)
	}

	for _, rel := range []string{"dirlink/secret.txt", "dirlink/newfile.txt", "filelink", "dangling"} {
		if got, err := resolvePathSandboxed(sandboxRoot, sandboxRoot, rel); err == nil {
			t.Errorf("resolvePathSandboxed(%q) = %q, want errOutsideSandbox", rel, got)
		}
	}

	// Normal non-existent nested path inside sandboxRoot must succeed.
	if _, err := resolvePathSandboxed(sandboxRoot, sandboxRoot, "sub/new.txt"); err != nil {
		t.Fatalf("resolvePathSandboxed(sub/new.txt) failed: %v", err)
	}
}

func TestLoadSkillBlocksSymlinksAndTraversal(t *testing.T) {
	ctx := context.Background()
	hostDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(hostDir, "SKILL.md"), []byte("HOST_SECRET_SKILL"), 0o600); err != nil {
		t.Fatal(err)
	}
	hostPasswd := filepath.Join(hostDir, "passwd")
	if err := os.WriteFile(hostPasswd, []byte("root:x:0:0"), 0o600); err != nil {
		t.Fatal(err)
	}

	userRoot := t.TempDir()
	skillsDir := filepath.Join(userRoot, "skills")
	if err := os.MkdirAll(filepath.Join(skillsDir, "pwnfile"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Symlinked skill directory
	if err := os.Symlink(hostDir, filepath.Join(skillsDir, "pwndir")); err != nil {
		t.Fatal(err)
	}
	// Symlinked SKILL.md inside real skill directory
	if err := os.Symlink(hostPasswd, filepath.Join(skillsDir, "pwnfile", "SKILL.md")); err != nil {
		t.Fatal(err)
	}

	wsDir := t.TempDir()
	r := NewRegistry(wsDir, wsDir)
	r.SetUserSkillsRoot(userRoot)
	RegisterLoadSkill(r, []string{skillsDir})

	for _, name := range []string{"pwndir", "pwnfile", "../escape", "a/b", ".."} {
		raw, _ := json.Marshal(loadSkillArgs{Name: name})
		out, err := r.Execute(ctx, "load_skill", string(raw))
		if err == nil {
			t.Errorf("load_skill(%q) succeeded with %q, want error", name, out)
		}
	}
}

func TestRouteForEnforcesSandboxAndBlocksTraversal(t *testing.T) {
	// 1. FASTCLAW_SANDBOX_ENFORCE=1 must NEVER route to RouteHostFS, even for admins.
	t.Run("sandbox_enforce_blocks_host_fs", func(t *testing.T) {
		t.Setenv("FASTCLAW_DEPLOY", "")
		t.Setenv("FASTCLAW_SANDBOX_ENFORCE", "1")
		r := &Registry{executor: fakeExecutor{}, callerIsAdmin: true}
		for _, p := range []string{"/home/ubuntu/.ssh/id_rsa", "/Users/alice/Documents/a.txt", "~/Documents/a.txt"} {
			if got := r.routeFor(p, OpRead); got != RouteSandbox {
				t.Errorf("routeFor(%q, OpRead) under SANDBOX_ENFORCE=1 = %v, want RouteSandbox", p, got)
			}
			if got := r.routeFor(p, OpWrite); got != RouteSandbox {
				t.Errorf("routeFor(%q, OpWrite) under SANDBOX_ENFORCE=1 = %v, want RouteSandbox", p, got)
			}
		}
	})

	// 2. Non-admin guest must NEVER route to RouteHostFS even without SANDBOX_ENFORCE.
	t.Run("guest_cannot_reach_host_fs", func(t *testing.T) {
		t.Setenv("FASTCLAW_DEPLOY", "")
		t.Setenv("FASTCLAW_SANDBOX_ENFORCE", "")
		r := &Registry{executor: fakeExecutor{}, callerIsAdmin: false}
		for _, p := range []string{"/home/ubuntu/.ssh/id_rsa", "/Users/alice/Documents/a.txt", "~/Documents/a.txt"} {
			if got := r.routeFor(p, OpRead); got != RouteSandbox {
				t.Errorf("guest routeFor(%q, OpRead) = %v, want RouteSandbox", p, got)
			}
		}
	})

	// 3. Traversal out of ~/Documents into ~/.fastclaw must be blocked even for admins.
	t.Run("tilde_traversal_to_fastclaw_blocked", func(t *testing.T) {
		t.Setenv("FASTCLAW_DEPLOY", "")
		t.Setenv("FASTCLAW_SANDBOX_ENFORCE", "")
		r := &Registry{executor: fakeExecutor{}, callerIsAdmin: true}
		cases := []string{
			"~/Documents/../.fastclaw/fastclaw.db",
			"~/Documents/../.ssh/id_rsa",
			"~/Documents/../.agents/skills/foo",
			"/root/Documents/../.fastclaw/fastclaw.db",
		}
		for _, p := range cases {
			if got := r.routeFor(p, OpRead); got != RouteSandbox {
				t.Errorf("routeFor(%q, OpRead) = %v, want RouteSandbox", p, got)
			}
		}
		if got, ok := hostHomePath("~/Documents/../.fastclaw/fastclaw.db"); ok || got != "" {
			t.Errorf("hostHomePath traversal = (%q, %v), want denied", got, ok)
		}
	})
}
