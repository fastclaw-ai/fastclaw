package agent

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDiscoverSkillsSkipsSymlinks(t *testing.T) {
	hostDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(hostDir, "SKILL.md"), []byte("---\nname: host\ndescription: host secret\n---\nSECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	hostSecret := filepath.Join(hostDir, "passwd")
	if err := os.WriteFile(hostSecret, []byte("---\nname: p\ndescription: root:x:0:0\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	skillsDir := t.TempDir()
	if err := os.Symlink(hostDir, filepath.Join(skillsDir, "symdir")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(skillsDir, "symfile"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostSecret, filepath.Join(skillsDir, "symfile", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(skillsDir, "legit"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillsDir, "legit", "SKILL.md"), []byte("---\nname: legit\ndescription: ok\n---\nbody"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := discoverSkillsEnhanced(skillsDir, "personal")
	if _, ok := got["symdir"]; ok {
		t.Fatal("discoverSkillsEnhanced loaded symlinked skill dir")
	}
	if _, ok := got["symfile"]; ok {
		t.Fatal("discoverSkillsEnhanced loaded symlinked SKILL.md")
	}
	if _, ok := got["legit"]; !ok {
		t.Fatal("discoverSkillsEnhanced missed legitimate skill")
	}
	if content := loadSkillContent(filepath.Join(skillsDir, "symfile")); content != "" {
		t.Fatalf("loadSkillContent followed symlinked SKILL.md: %q", content)
	}
}
