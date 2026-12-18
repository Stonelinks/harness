package harness

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Stonelinks/harness/internal/bundle"
)

// ResolveCommand looks beside the running executable (directly or in a private
// .harness bundle directory) and then on PATH. An absolute path also works when
// the agent starts a tool outside the login shell.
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
	if bin := bundle.Bin(bundle.BesideExecutable()); bin != "" {
		bundled := filepath.Join(bin, command)
		if _, err := exec.LookPath(bundled); err == nil {
			return bundled
		}
	}
	if found, err := exec.LookPath(command); err == nil {
		if abs, err := filepath.Abs(found); err == nil {
			return abs
		}
	}
	return command
}

func resolveInRuntime(runtime, command string) (string, error) {
	bin := bundle.Bin(runtime)
	if bin == "" {
		return "", fmt.Errorf("harness runtime %q has no bin directory", runtime)
	}
	candidate := filepath.Join(bin, command)
	if _, err := exec.LookPath(candidate); err != nil {
		return "", fmt.Errorf("harness runtime %q is missing %s: %w", runtime, command, err)
	}
	return candidate, nil
}
