package cli

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Stonelinks/harness"
	"github.com/Stonelinks/harness/internal/guard"
	"github.com/pelletier/go-toml/v2"
)

// safeProfile runs after the filesystem guard has checked scratch and before
// the provider starts. Auth links point outside scratch and stay read-only.
// Never pass the caller's MCP configuration, plugins or shared server handles.
func (scope Scope) safeProfile(cmd *exec.Cmd, provider, scratch string, acp bool) (string, error) {
	env := cmd.Environ()
	source := providerHome(provider, env)
	if !filepath.IsAbs(source) || !filepath.IsAbs(scratch) {
		return "", errors.New("safe run needs a known provider and absolute home and scratch directories")
	}
	home, tmp := filepath.Join(scratch, "home"), filepath.Join(scratch, "tmp")
	// Codex refuses to set up its executable aliases beneath TMPDIR.
	if err := os.Mkdir(tmp, 0700); err != nil {
		return "", err
	}
	if err := os.Mkdir(home, 0700); err != nil {
		return "", err
	}
	root := providerHome(provider, []string{"HOME=" + home})
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", err
	}
	cmd.Env = []string{
		"HOME=" + home, "TMPDIR=" + tmp, "TMP=" + tmp, "TEMP=" + tmp, "SHELL=/bin/sh", "BROWSER=false",
		"XDG_RUNTIME_DIR=" + tmp, "XDG_CONFIG_HOME=" + home + "/.config", "XDG_CACHE_HOME=" + home + "/.cache",
		"XDG_STATE_HOME=" + home + "/.local/state", "XDG_DATA_HOME=" + home + "/.local/share",
		"DISABLE_AUTOUPDATER=1", "AGY_CLI_DISABLE_AUTO_UPDATE=1", SafeMCPEnv + "=1",
	}
	var oldHome string
	for _, item := range env {
		name, val, _ := strings.Cut(item, "=")
		switch name {
		case "HOME":
			oldHome = val
		case "PATH", "PWD", "LANG", "LC_ALL", "TERM", "USER", "LOGNAME", "TZ", "SSL_CERT_FILE", "SSL_CERT_DIR",
			sessionEnv, recallTurnEnv, HistoryEnv, MemoryBankEnv, delegateDepthEnv, "CODEX_SANDBOX_NETWORK_DISABLED":
			cmd.Env = append(cmd.Env, item)
		case "CLAUDE_CODE_EXECUTABLE", "CODEX_PATH":
			if acp {
				cmd.Env = append(cmd.Env, item)
			}
		}
	}
	if !filepath.IsAbs(oldHome) {
		return "", errors.New("safe run requires an absolute HOME")
	}
	link := func(from, to, name string) error {
		path := filepath.Join(from, name)
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil || !info.Mode().IsRegular() {
			return errors.New("unusable provider sign-in or settings file")
		}
		path, err = filepath.EvalSymlinks(path)
		if err != nil || scope == Workspace && guard.Overlaps(path, cmd.Dir) {
			return errors.New("unsafe sign-in or profile link")
		}
		dst := filepath.Join(to, name)
		if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			return err
		}
		return os.Symlink(path, dst)
	}
	if runtime.GOOS == "darwin" && (provider == harness.Claude || provider == harness.Antigravity) {
		if err := link(oldHome, home, "Library/Keychains/login.keychain-db"); err != nil {
			return "", err
		}
	}
	var files []string
	switch provider {
	case harness.Claude:
		// Setting CLAUDE_CONFIG_DIR changes the keychain account.
		cmd.Env = append(cmd.Env, "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "ENABLE_CLAUDEAI_MCP_SERVERS=false")
		files = []string{".credentials.json"}
	case harness.Codex:
		cmd.Env = append(cmd.Env, "CODEX_HOME="+root)
		files = []string{"auth.json"}
		if err := codexSettings(source, root); err != nil {
			return "", err
		}
		rules, err := os.ReadDir(filepath.Join(source, "rules"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		for _, r := range rules {
			if strings.HasSuffix(r.Name(), ".rules") {
				files = append(files, filepath.Join("rules", r.Name()))
			}
		}
	case harness.Kimi:
		cmd.Env = append(cmd.Env, "KIMI_CODE_HOME="+root, "KIMI_CODE_TRUST_WORKSPACE=0")
		// Native commands already render the effort and system prompt into
		// their private Kimi home. Never link its sessions or merged mcp.json.
		files = []string{"config.toml", "region.json", "tui-mode-prompt.json", "AGENTS.md"}
		if !acp {
			self, err := os.Executable()
			if err != nil {
				return "", err
			}
			server := harness.Server{Command: self, Args: []string{"mcp", "--safe", "--no-delegate"}}
			data, err := json.Marshal(map[string]map[string]harness.Server{"mcpServers": {"harness": server}})
			if err != nil {
				return "", err
			}
			if err := os.WriteFile(filepath.Join(root, "mcp.json"), data, 0600); err != nil {
				return "", err
			}
		}
	case harness.Antigravity:
		files = []string{"antigravity-oauth-token", "jetski_state.pbtxt", "cache/onboarding.json"}
		for _, name := range []string{"Library/Application Support/antigravity/credential-user-scope", ".config/antigravity/credential-user-scope"} {
			if err := link(oldHome, home, name); err != nil {
				return "", err
			}
		}
	}
	for _, name := range files {
		if err := link(source, root, name); err != nil {
			return "", err
		}
	}
	if provider == harness.Claude || provider == harness.Antigravity {
		if err := safeSettings(source, root, provider); err != nil {
			return "", err
		}
	}
	return root, nil
}

// Keep Codex restrictions and rules, excluding configured tools, hooks and
// trusted projects. The filesystem guard still applies to the whole process.
func codexSettings(source, root string) error {
	raw, err := os.ReadFile(filepath.Join(source, "config.toml")) //nolint:gosec // fixed settings name under the user's profile
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var config map[string]any
	if err := toml.Unmarshal(raw, &config); err != nil {
		return errors.New("cannot isolate invalid Codex settings")
	}
	for _, key := range []string{"profile", "permissions", "approval_reviewer", "approvals_reviewer"} {
		if _, ok := config[key]; ok {
			return errors.New("safe Codex cannot isolate custom permission profiles or approval review settings")
		}
	}
	switch config["sandbox_mode"] {
	case nil, "read-only", "workspace-write", "danger-full-access":
	default:
		return errors.New("unsupported Codex sandbox mode")
	}
	switch config["default_permissions"] {
	case nil, ":workspace", ":danger-full-access", ":read-only":
	default:
		return errors.New("safe Codex cannot isolate this permissions profile")
	}
	out := map[string]any{"sandbox_mode": "read-only"}
	for _, key := range []string{"approval_policy", "shell_environment_policy"} {
		if val, ok := config[key]; ok {
			if shell, ok := val.(map[string]any); ok && key == "shell_environment_policy" {
				delete(shell, "set")
				delete(shell, "experimental_use_profile")
			}
			out[key] = val
		}
	}
	data, err := toml.Marshal(out)
	if err != nil {
		return errors.New("cannot isolate Codex settings")
	}
	return os.WriteFile(filepath.Join(root, "config.toml"), data, 0600)
}

// Retain restrictive permission rules without importing trust, allow rules,
// hooks or MCP definitions from the user's settings.
func safeSettings(source, root, provider string) error {
	data, err := os.ReadFile(filepath.Join(source, "settings.json")) //nolint:gosec // fixed provider settings name in the caller's profile
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var settings struct {
		GCP         json.RawMessage `json:"gcp,omitempty"`
		Permissions struct {
			Ask                          []string `json:"ask,omitempty"`
			Deny                         []string `json:"deny,omitempty"`
			DefaultMode                  string   `json:"defaultMode,omitempty"`
			DisableBypassPermissionsMode string   `json:"disableBypassPermissionsMode,omitempty"`
		} `json:"permissions"`
	}
	if json.Unmarshal(data, &settings) != nil {
		return errors.New("cannot isolate invalid provider settings")
	}
	if provider != harness.Antigravity {
		settings.GCP = nil
	}
	switch settings.Permissions.DefaultMode {
	case "plan", "dontAsk", "manual", "default":
	default:
		settings.Permissions.DefaultMode = ""
	}
	data, err = json.Marshal(settings)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, "settings.json"), data, 0600)
}
