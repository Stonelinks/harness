package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSyncSkill(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	paths := []string{filepath.Join(home, ".claude", "skills", "harness", "SKILL.md"), filepath.Join(home, ".agents", "skills", "harness", "SKILL.md")}
	check := func(want string) {
		t.Helper()
		for _, path := range paths {
			if got := string(read(t, path)); got != want {
				t.Fatalf("%s: %q, want %q", path, got, want)
			}
		}
	}
	// A machine with neither directory still gets both: Codex, Kimi and
	// Antigravity load from ~/.agents/skills.
	first := SkillMarker + "\nfirst"
	SyncSkill(first)
	check(first)
	before, err := os.Stat(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	SyncSkill(first)
	if after, err := os.Stat(paths[0]); err != nil || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("an unchanged skill was rewritten: %v", err)
	}
	second := SkillMarker + "\nsecond"
	SyncSkill(second)
	check(second)

	// A skill of the same name that harness did not write is not ours to replace.
	write(t, paths[0], "written by hand")
	if err := os.RemoveAll(filepath.Dir(paths[1])); err != nil {
		t.Fatal(err)
	}
	elsewhere := t.TempDir()
	write(t, filepath.Join(elsewhere, "SKILL.md"), SkillMarker+"\nlinked")
	if err := os.Symlink(elsewhere, filepath.Dir(paths[1])); err != nil {
		t.Fatal(err)
	}
	SyncSkill(SkillMarker + "\nthird")
	if got := string(read(t, paths[0])); got != "written by hand" {
		t.Fatalf("replaced a hand-written skill: %q", got)
	}
	if got := string(read(t, paths[1])); got != SkillMarker+"\nlinked" {
		t.Fatalf("wrote through a linked skill: %q", got)
	}

	// Claude's own configuration directory wins over ~/.claude.
	config := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	SyncSkill(first)
	if got := string(read(t, filepath.Join(config, "skills", "harness", "SKILL.md"))); got != first {
		t.Fatalf("CLAUDE_CONFIG_DIR skill: %q", got)
	}
}
