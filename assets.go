package harness

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ResolveCommand looks for an executable beside this executable first (where
// the mock server is built), then on PATH. Agents start MCP servers without
// the login shell's PATH, so the result is absolute when it can be.
func ResolveCommand(command string) string {
	if strings.ContainsRune(command, filepath.Separator) {
		return command
	}
	if self, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(self); err == nil {
			self = resolved
		}
		beside := filepath.Join(filepath.Dir(self), command)
		if _, err := exec.LookPath(beside); err == nil {
			return beside
		}
	}
	if found, err := exec.LookPath(command); err == nil {
		if abs, err := filepath.Abs(found); err == nil {
			return abs
		}
	}
	return command
}
