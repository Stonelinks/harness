package cli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"

	"github.com/Stonelinks/harness"
	"github.com/Stonelinks/harness/internal/guard"
)

// Scope applies only to explicit unattended CLI runs. A Go caller's Yolo=false
// continues to mean that it supplies its own permission checks.
type Scope uint8

// CLI file access levels for a single turn.
const (
	Unscoped Scope = iota
	ReadOnly
	Workspace
)

// CheckProvider refuses modes whose local tools cannot start under the file guard.
func (scope Scope) CheckProvider(provider string) error {
	if scope == Workspace && provider == harness.Codex {
		return errors.New("unsupported request: Codex file tools cannot run inside the unattended sandbox. Use --safe for text-only tasks or another provider for --workspace-write")
	}
	return nil
}

// SetScope records the physical directory before a local or remote launch.
func (c *Cmd) SetScope(scope Scope, readOnlyDirs ...string) error {
	c.Scope = scope
	c.readOnlyDirs = readOnlyDirs
	if scope == Unscoped {
		return nil
	}
	work, err := filepath.Abs(c.Dir)
	if err != nil {
		return err
	}
	if info, err := os.Lstat(work); err != nil || !info.IsDir() {
		return errors.New("safe workspace must be a directory, not a link")
	}
	c.Dir, err = filepath.EvalSymlinks(work)
	return err
}

// SafeTools accepts only explicitly reviewed read tools started as child processes.
func (m Manifest) SafeTools() bool {
	if len(m.Servers) == 0 {
		return true
	}
	if m.ReadOnly == nil || m.Action != (ActionPolicy{}) {
		return false
	}
	for name, s := range m.Servers {
		if s.Command == "" || s.URL != "" || len(m.ReadOnly[name]) == 0 {
			return false
		}
	}
	return true
}

// ReadTools keeps guide and recall without giving a child a path to an unguarded daemon.
func ReadTools() map[string]harness.Server {
	tools := ToolsMCP(false)
	if server, ok := tools["harness"]; ok {
		server.Args = []string{"mcp", "--safe", "--no-delegate"}
		server.Delegates = false
		tools["harness"] = server
	}
	return tools
}

func (scope Scope) wrap(cmd *exec.Cmd, provider, scratch string, acp bool, readOnlyDirs ...string) (string, error) {
	if scope != ReadOnly && scope != Workspace || acp && scope != ReadOnly {
		return "", errors.New("unsupported --safe file policy")
	}
	if err := scope.CheckProvider(provider); err != nil {
		return "", err
	}
	if cmd.Dir == "" {
		dir, err := os.Getwd()
		if err != nil {
			return "", err
		}
		cmd.Dir = dir
	}
	switch provider {
	case harness.Claude:
		if !acp {
			cmd.Args = slices.Insert(cmd.Args, 1, "--strict-mcp-config")
		}
	case harness.Codex:
		if !acp {
			cmd.Args = slices.Insert(cmd.Args, 1, "--no-daemon")
		}
	case harness.Kimi:
	case harness.Antigravity:
		if acp {
			cmd.Args = append(cmd.Args, "--include-default-customizations=false")
		} else {
			cmd.Args = slices.Insert(cmd.Args, 1, "--no-server")
		}
	default:
		return "", errors.New("unsupported --safe provider")
	}
	if scope == Workspace {
		if physical, err := filepath.EvalSymlinks(cmd.Dir); err != nil || physical != cmd.Dir {
			return "", errors.New("safe workspace directory changed")
		}
	}
	if err := guard.Wrap(cmd, scratch, scope == Workspace, readOnlyDirs...); err != nil {
		return "", err
	}
	if scope == Workspace {
		protected := []string{stateDir(), FromEnv().History, providerHome(provider, cmd.Environ())}
		for _, id := range harness.Embedded().IDs() {
			protected = append(protected, providerHome(id, os.Environ()))
		}
		for _, path := range protected {
			if path != "" && guard.Overlaps(path, cmd.Dir) {
				return "", errors.New("safe workspace overlaps a provider profile or Harness state")
			}
		}
	}
	scratch, err := filepath.EvalSymlinks(scratch)
	if err != nil {
		return "", err
	}
	return scope.safeProfile(cmd, provider, scratch, acp)
}
