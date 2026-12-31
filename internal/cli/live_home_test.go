//go:build live

package cli

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/Stonelinks/harness"
)

// Only bring across the selected providers' sign-in and model settings. The
// two copies of each TUI share the same scratch profile, locks and workspace.
func liveHome(t *testing.T, providers []string, work string) string {
	t.Helper()
	source := homeDir()
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	profile, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = profile.Close() }()
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	// On macOS the system keychain search resolves the login keychain under
	// HOME. Let the signed-in CLIs use it without exporting their credentials.
	if runtime.GOOS == "darwin" {
		keychain := "Library/Keychains/login.keychain-db"
		if _, err := os.Stat(filepath.Join(source, keychain)); err == nil {
			link := filepath.Join(home, keychain)
			if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(source, keychain), link); err != nil {
				t.Fatal(err)
			}
		}
	}
	put := func(name string, data []byte) {
		if err := profile.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := profile.WriteFile(name, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	copyFile := func(from, to string) {
		data, err := os.ReadFile(from) //nolint:gosec // fixed provider sign-in and model settings selected below
		if err == nil {
			put(to, data)
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	settings := func(from string, keys ...string) map[string]any {
		var all map[string]any
		data, err := os.ReadFile(from) //nolint:gosec // only selected fields from the provider's own settings
		if err == nil {
			if err := json.Unmarshal(data, &all); err != nil {
				t.Fatal(err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		out := map[string]any{}
		for _, k := range keys {
			if v, ok := all[k]; ok {
				out[k] = v
			}
		}
		return out
	}
	putJSON := func(name string, value any) {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		put(name, data)
	}
	for _, provider := range providers {
		exe, err := exec.LookPath(harness.Binary(provider))
		if err != nil {
			t.Fatalf("%s: install the provider CLI before running the live test: %v", provider, err)
		}
		exe, err = filepath.EvalSymlinks(exe)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(exe, filepath.Join(bin, filepath.Base(harness.Binary(provider)))); err != nil {
			t.Fatal(err)
		}
		root := providerHome(provider, os.Environ())
		switch provider {
		case harness.Claude:
			cfg := settings(filepath.Join(cmp.Or(os.Getenv("CLAUDE_CONFIG_DIR"), source), ".claude.json"), "oauthAccount", "userID", "lastOnboardingVersion", "customApiKeyResponses")
			cfg["hasCompletedOnboarding"] = true
			cfg["projects"] = map[string]any{work: map[string]bool{"hasTrustDialogAccepted": true}}
			putJSON(".claude.json", cfg)
			copyFile(filepath.Join(root, ".credentials.json"), ".claude/.credentials.json")
			putJSON(".claude/settings.json", map[string]bool{"autoUpdates": false})
		case harness.Codex:
			copyFile(filepath.Join(root, "auth.json"), ".codex/auth.json")
			put(".codex/config.toml", fmt.Appendf(nil, "check_for_update_on_startup = false\n[projects.%q]\ntrust_level = \"trusted\"\n", work))
		case harness.Kimi:
			copyFile(filepath.Join(root, "config.toml"), ".kimi-code/config.toml")
			copyFile(filepath.Join(root, "tui-mode-prompt.json"), ".kimi-code/tui-mode-prompt.json")
			copyFile(filepath.Join(root, "region.json"), ".kimi-code/region.json")
		case harness.Antigravity:
			cfg := settings(filepath.Join(root, "settings.json"), "gcp")
			cfg["trustedWorkspaces"] = []string{work}
			putJSON(".gemini/antigravity-cli/settings.json", cfg)
			// Without a keychain (Linux, or any SSH session) agy keeps its OAuth
			// token in a file under its config directory.
			for _, name := range []string{".gemini/antigravity-cli/antigravity-oauth-token", ".gemini/antigravity-cli/jetski_state.pbtxt", ".gemini/antigravity-cli/cache/onboarding.json", "Library/Application Support/antigravity/credential-user-scope", ".config/antigravity/credential-user-scope"} {
				copyFile(filepath.Join(source, name), name)
			}
		}
	}
	for key, value := range map[string]string{
		"HOME": home, "PATH": bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"XDG_DATA_HOME": filepath.Join(home, ".local/share"), "XDG_BIN_HOME": bin,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"), "XDG_CACHE_HOME": filepath.Join(home, ".cache"), "XDG_STATE_HOME": filepath.Join(home, ".local/state"),
		"CLAUDE_CONFIG_DIR": "", "CODEX_HOME": filepath.Join(home, ".codex"), "KIMI_CODE_HOME": filepath.Join(home, ".kimi-code"),
		"DISABLE_AUTOUPDATER": "1", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1", "ENABLE_CLAUDEAI_MCP_SERVERS": "false",
		"KIMI_CODE_TRUST_WORKSPACE": "1", "BROWSER": "false", "HARNESS_LIVE_TERMINAL": "1", MemoryOptionalEnv: "1", "SHELL": "/bin/sh", "TMUX": "",
	} {
		t.Setenv(key, value)
	}
	// Runs in this home start its daemon. End it with the test.
	t.Cleanup(func() {
		stop := exec.Command(filepath.Join(os.Getenv("HARNESS_LIVE_DIR"), "harness"), "serve", "stop", "--force") //nolint:gosec // the test's own CLI build
		_ = stop.Run()
	})
	return home
}
