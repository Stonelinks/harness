package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

var defaultEffortLine = regexp.MustCompile(`(?m)^default_effort\s*=.*$`)

// kimiHome makes a throwaway KIMI_CODE_HOME: a copy of ~/.kimi-code/config.toml
// with default_effort set (Kimi has no per-run effort flag) and, when extra
// MCP servers are given, an mcp.json with them merged in. share links
// everything else to the real home, so the TUI keeps trust, sessions and
// history; one-shot runs carry over mcp.json and the native sessions directory.
// A non-empty agents is appended to a copy of the user's AGENTS.md, which Kimi
// reads into its system prompt.
func kimiHome(effort string, share bool, mcp map[string]Server, agents string) (dir string, err error) {
	userHome, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	realHome := filepath.Join(userHome, ".kimi-code")
	cfg, err := os.ReadFile(filepath.Join(realHome, "config.toml")) //nolint:gosec // the user's own Kimi config
	if err != nil {
		return "", err
	}
	if effort != "" {
		if !defaultEffortLine.Match(cfg) {
			return "", errors.New("~/.kimi-code/config.toml has no default_effort line to override")
		}
		cfg = defaultEffortLine.ReplaceAll(cfg, fmt.Appendf(nil, "default_effort = %q", effort))
	}
	dir, err = os.MkdirTemp("", "harness-kimi-")
	if err != nil {
		return "", err
	}
	defer func(createdDir string) {
		if err != nil {
			_ = os.RemoveAll(createdDir)
		}
	}(dir)
	if err = os.MkdirAll(filepath.Join(realHome, "sessions"), 0700); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(realHome)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		name := e.Name()
		if name == "config.toml" || (name == "mcp.json" && len(mcp) > 0) || (name == "AGENTS.md" && agents != "") {
			continue
		}
		if share || name == "sessions" || name == "mcp.json" { // one-shot conversations must remain resumable
			if err = os.Symlink(filepath.Join(realHome, name), filepath.Join(dir, name)); err != nil {
				return "", err
			}
		}
	}
	if len(mcp) > 0 {
		merged := map[string]any{}
		if data, readErr := os.ReadFile(filepath.Join(realHome, "mcp.json")); readErr == nil { //nolint:gosec // the user's own Kimi config
			if err = json.Unmarshal(data, &merged); err != nil {
				return "", fmt.Errorf("~/.kimi-code/mcp.json: %w", err)
			}
			if merged == nil {
				return "", errors.New("~/.kimi-code/mcp.json: expected a JSON object")
			}
		}
		servers, _ := merged["mcpServers"].(map[string]any)
		if servers == nil {
			servers = map[string]any{}
		}
		for name, entry := range claudeServers(mcp) {
			m := entry.(map[string]any)
			delete(m, "type")
			m["startupTimeoutMs"] = 60000
			servers[name] = m
		}
		merged["mcpServers"] = servers
		data, marshalErr := json.MarshalIndent(merged, "", " ")
		if marshalErr != nil {
			return "", marshalErr
		}
		if err = os.WriteFile(filepath.Join(dir, "mcp.json"), data, 0o600); err != nil {
			return "", err
		}
	}
	if agents != "" {
		if own, readErr := os.ReadFile(filepath.Join(realHome, "AGENTS.md")); readErr == nil { //nolint:gosec // the user's own Kimi instructions
			agents = string(own) + "\n\n" + agents
		}
		if err = os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(agents), 0o600); err != nil { //nolint:gosec // dir is our own temp dir
			return "", err
		}
	}
	if err = os.WriteFile(filepath.Join(dir, "config.toml"), cfg, 0o600); err != nil { //nolint:gosec // dir is our own temp dir
		return "", err
	}
	return dir, nil
}
