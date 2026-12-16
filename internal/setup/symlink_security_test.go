package setup

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOpenWorkspaceFileNoSymlinkBlocksEscapes(t *testing.T) {
	hostDir := t.TempDir()
	hostSecret := filepath.Join(hostDir, "secret.txt")
	if err := os.WriteFile(hostSecret, []byte("HOST_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}

	wsRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsRoot, "ok.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostDir, filepath.Join(wsRoot, "dirlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostSecret, filepath.Join(wsRoot, "filelink")); err != nil {
		t.Fatal(err)
	}

	for _, bad := range []string{"dirlink/secret.txt", "filelink", "../secret.txt", "/../secret.txt"} {
		if f, _, err := openWorkspaceFileNoSymlink(wsRoot, bad); err == nil {
			f.Close()
			t.Errorf("openWorkspaceFileNoSymlink(%q) succeeded, want error", bad)
		}
	}

	f, info, err := openWorkspaceFileNoSymlink(wsRoot, "ok.txt")
	if err != nil {
		t.Fatalf("openWorkspaceFileNoSymlink(ok.txt) failed: %v", err)
	}
	f.Close()
	if info.Name() != "ok.txt" {
		t.Fatalf("got name %q, want ok.txt", info.Name())
	}
}

func TestScanAndReadMySkillsSkipSymlinks(t *testing.T) {
	hostDir := t.TempDir()
	hostMD := filepath.Join(hostDir, "SKILL.md")
	if err := os.WriteFile(hostMD, []byte("---\nname: leak\ndescription: HOST_LEAK\n---\nsecret"), 0o600); err != nil {
		t.Fatal(err)
	}

	skillsDir := t.TempDir()
	if err := os.Symlink(hostDir, filepath.Join(skillsDir, "symdir")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(skillsDir, "symfile"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostMD, filepath.Join(skillsDir, "symfile", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(skillsDir, "good"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillsDir, "good", "SKILL.md"), []byte("---\nname: good\ndescription: legit\n---\nbody"), 0o644); err != nil {
		t.Fatal(err)
	}

	scanned := scanSkillsDir(skillsDir)
	for _, entry := range scanned {
		if entry["name"] == "symdir" {
			t.Fatalf("scanSkillsDir included symlinked skill dir: %+v", entry)
		}
		if entry["name"] == "symfile" && entry["description"] == "HOST_LEAK" {
			t.Fatalf("scanSkillsDir read symlinked SKILL.md: %+v", entry)
		}
	}

	mine := readMySkills(skillsDir, "mine")
	if len(mine) != 1 || mine[0].Name != "good" {
		t.Fatalf("readMySkills = %+v, want only good", mine)
	}
}
