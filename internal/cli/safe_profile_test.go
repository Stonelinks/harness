package cli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Stonelinks/harness"
)

func TestCodexSettings(t *testing.T) {
	source, root := t.TempDir(), t.TempDir()
	for _, setting := range []string{`default_permissions = "team"`, `[permissions.team]`, `profile = "special"`, `sandbox_mode = "malformed`} {
		write(t, filepath.Join(source, "config.toml"), setting)
		if err := codexSettings(source, root); err == nil {
			t.Fatal("accepted restrictive or invalid settings", setting)
		}
	}
	write(t, filepath.Join(source, "config.toml"), `approval_policy="on-request"
sandbox_mode="danger-full-access"
[sandbox_workspace_write]
exclude_tmpdir_env_var=true
network_access=true
writable_roots=["forbidden"]
[mcp_servers.local]
command="forbidden"
[shell_environment_policy]
exclude=["SECRET"]
set={KEY="forbidden"}
`)
	if err := codexSettings(source, root); err != nil {
		t.Fatal(err)
	}
	got := string(read(t, filepath.Join(root, "config.toml")))
	for _, v := range []string{"forbidden", "danger-full-access", "mcp_servers", "network_access = true"} {
		if strings.Contains(got, v) {
			t.Fatal("unsafe profile data", got)
		}
	}
	for _, v := range []string{"read-only", "on-request", "SECRET"} {
		if !strings.Contains(got, v) {
			t.Fatal("restriction lost", got)
		}
	}
}

func TestSafeSymlinkParent(t *testing.T) {
	parent := physicalTemp(t)
	for _, sub := range []string{"first", "second"} {
		if err := os.MkdirAll(filepath.Join(parent, sub, "work"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(parent, "alias")
	if err := os.Symlink(filepath.Join(parent, "first"), alias); err != nil {
		t.Fatal(err)
	}
	c := Cmd{Cmd: &harness.Cmd{Dir: filepath.Join(alias, "work")}}
	if err := c.SetScope(Workspace); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(parent, "second"), alias); err != nil {
		t.Fatal(err)
	}
	if c.Dir != filepath.Join(parent, "first", "work") {
		t.Fatal("session followed a mutable parent alias")
	}
}

func TestGuardedACPDeny(t *testing.T) {
	if runtime.GOOS == "linux" {
		if _, err := os.Stat("/usr/bin/bwrap"); os.IsNotExist(err) {
			t.Skip("missing file guard")
		}
	}
	home := physicalTemp(t)
	t.Setenv("HOME", home)
	t.Setenv("HARNESS_PATH_CLIS", "1")
	t.Setenv(HistoryEnv, "")
	t.Setenv(MemoryBankEnv, "off")
	t.Setenv("PATH", home+":/usr/bin:/bin")
	write(t, filepath.Join(home, "agy"), "#!/bin/sh\nexport HARNESS_TEST_HELPER=acp\nexec "+strconv.Quote(os.Args[0])+" -test.run=^TestHelperProcess$\n")
	for _, model := range []string{"denied", "denied_reply"} {
		id, reply, err := (Manifest{}).AgentTurn(t.Context(), nil, harness.Resolution{Harness: harness.Antigravity, Model: model}, t.TempDir(), "hi", false, false, "", "", nil)
		if model == "denied" && (err == nil || !strings.Contains(err.Error(), "permission denied") || reply.Text != "") {
			t.Fatalf("missing denial: %v %q", err, reply.Text)
		}
		if model == "denied_reply" && (err != nil || reply.Text == "") {
			t.Fatalf("lost answer: %v %q", err, reply.Text)
		}
		if _, err := SavedSession(id, false); err == nil {
			t.Fatal("resumed disposable ACP profile")
		}
	}
}

func TestSafeProfileLink(t *testing.T) {
	profile, work := physicalTemp(t), physicalTemp(t)
	dst := filepath.Join(work, ".credentials.json")
	write(t, dst, "synthetic")
	if err := os.Symlink(dst, filepath.Join(profile, ".credentials.json")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/true")
	cmd.Dir = work
	cmd.Env = []string{"HOME=" + t.TempDir(), "CLAUDE_CONFIG_DIR=" + profile}
	if _, err := Workspace.safeProfile(cmd, harness.Claude, physicalTemp(t), false); err == nil {
		t.Fatal("accepted a writable credential target")
	}
}

func TestSafeProfile(t *testing.T) {
	for _, tc := range []struct{ provider, auth string }{
		{harness.Claude, ".credentials.json"},
		{harness.Codex, "auth.json"},
		{harness.Kimi, "config.toml"},
		{harness.Antigravity, "antigravity-oauth-token"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			home, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			env := []string{
				"HOME=" + home, "CODEX_HOME=" + home + "/custom", "CLAUDE_CONFIG_DIR=" + home + "/custom", "KIMI_CODE_HOME=" + home + "/rendered",
				"SSH_AUTH_SOCK=forbidden", "NODE_OPTIONS=forbidden", "KIMI_CODE_TRUST_WORKSPACE=1", "HARNESS_SAFE_MCP=0",
				"XDG_CONFIG_HOME=forbidden", "CLAUDE_CODE_EXECUTABLE=/bin/true", sessionEnv + "=synthetic",
			}
			source := providerHome(tc.provider, env)
			auth := filepath.Join(source, tc.auth)
			write(t, auth, "synthetic")
			write(t, filepath.Join(source, "AGENTS.md"), "per-run prompt")
			write(t, filepath.Join(source, "mcp.json"), "forbidden")
			write(t, filepath.Join(source, "sessions", "prior"), "forbidden")
			file := filepath.Join(source, "settings.json")
			write(t, file, `{"mcpServers":{"forbidden":{}},"trustedWorkspaces":["forbidden"],"permissions":{"allow":["forbidden"],"defaultMode":"auto","deny":["blocked"],"ask":["confirm"]}}`)
			for _, acp := range []bool{false, true} {
				scratch, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command("/bin/true")
				cmd.Env = env
				root, err := ReadOnly.safeProfile(cmd, tc.provider, scratch, acp)
				if err != nil {
					t.Fatal(err)
				}
				got := cmd.Environ()
				if providerHome(tc.provider, got) != root || !strings.HasPrefix(root, scratch+"/home/") || !slices.Contains(got, "TMPDIR="+scratch+"/tmp") ||
					strings.Contains(strings.Join(got, " "), "forbidden") || slices.Contains(got, "KIMI_CODE_TRUST_WORKSPACE=1") || !slices.Contains(got, "HARNESS_SAFE_MCP=1") ||
					!slices.Contains(got, sessionEnv+"=synthetic") || slices.Contains(got, "CLAUDE_CODE_EXECUTABLE=/bin/true") != acp {
					t.Fatal("unexpected profile environment")
				}
				if link, err := os.Readlink(filepath.Join(root, tc.auth)); err != nil || link != auth {
					t.Fatalf("sign-in link: %v", err)
				}
				if _, err := os.Lstat(filepath.Join(root, "sessions")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("sessions imported: %v", err)
				}
				mcp, err := os.ReadFile(filepath.Join(root, "mcp.json")) //nolint:gosec // fixed filename under this test’s private profile
				if tc.provider == harness.Kimi && !acp {
					if err != nil || strings.Contains(string(mcp), "forbidden") || !strings.Contains(string(mcp), `["mcp","--safe","--no-delegate"]`) {
						t.Fatal("unexpected Kimi servers")
					}
					if string(read(t, filepath.Join(root, "AGENTS.md"))) != "per-run prompt" {
						t.Fatal("lost system prompt")
					}
				} else if !errors.Is(err, os.ErrNotExist) {
					t.Fatal("MCP settings imported")
				}
				if tc.provider == harness.Antigravity || tc.provider == harness.Claude {
					settings := string(read(t, filepath.Join(root, "settings.json")))
					if !strings.Contains(settings, "confirm") || !strings.Contains(settings, "blocked") || strings.Contains(settings, "forbidden") || strings.Contains(settings, "auto") {
						t.Fatal("unexpected permissions")
					}
				}
			}
			if tc.provider == harness.Claude {
				write(t, file, "malformed synthetic settings")
				cmd := exec.Command("/bin/true")
				cmd.Env = env
				if _, err := ReadOnly.safeProfile(cmd, tc.provider, t.TempDir(), false); err == nil || strings.Contains(err.Error(), "synthetic") {
					t.Fatal("expected redacted failure")
				}
			}
		})
	}
}
