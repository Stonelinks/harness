package cli

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SkillMarker identifies a skill file harness wrote and may replace.
const SkillMarker = "<!-- generated-by: harness -->"

// SyncSkill keeps the harness skill current where the agent CLIs load user
// skills: Claude's own directory, and ~/.agents/skills for Codex, Kimi and
// Antigravity. A problem is reported and never stops a run.
func SyncSkill(content string) {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	claude := cmp.Or(os.Getenv("CLAUDE_CONFIG_DIR"), filepath.Join(home, ".claude"))
	for _, skills := range []string{filepath.Join(claude, "skills"), filepath.Join(home, ".agents", "skills")} {
		if err := writeSkill(filepath.Join(skills, "harness"), content); err != nil {
			fmt.Fprintln(os.Stderr, "harness: skill:", err)
		}
	}
}

// writeSkill replaces only a file harness wrote. A skill someone linked or
// wrote under the same name stays as it is.
func writeSkill(dir, content string) error {
	if info, err := os.Lstat(dir); err == nil && info.Mode()&os.ModeSymlink != 0 { //nolint:gosec // a fixed name under the user's skill directories
		return fmt.Errorf("%s is a link harness did not make; left as it is", dir)
	}
	path := filepath.Join(dir, "SKILL.md")
	switch old, err := os.ReadFile(path); { //nolint:gosec // a fixed name under the user's skill directories
	case err == nil && string(old) == content:
		return nil
	case err == nil && !strings.Contains(string(old), SkillMarker):
		return fmt.Errorf("%s was not written by harness; left as it is", path)
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // skill directories are readable like the rest of the CLI's configuration
		return err
	}
	// Two runs may refresh at once; a rename leaves no half-written skill.
	tmp, err := os.CreateTemp(dir, "SKILL.md.*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() //nolint:gosec // the temporary file created above
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path) //nolint:gosec // as above
}
