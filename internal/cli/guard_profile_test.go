package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/Stonelinks/harness"
	"github.com/Stonelinks/harness/internal/guard"
)

func TestGuardProfile(t *testing.T) {
	if runtime.GOOS == "linux" {
		if _, err := os.Stat("/usr/bin/bwrap"); os.IsNotExist(err) {
			t.Skip("missing system bubblewrap")
		}
	}
	for _, provider := range []string{harness.Claude, harness.Codex, harness.Kimi, harness.Antigravity} {
		for _, writePolicy := range []bool{false, true} {
			home := t.TempDir()
			work, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			scratch, err := os.MkdirTemp(t.TempDir(), "run-")
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", home)
			name := map[string]string{harness.Claude: ".credentials.json", harness.Codex: "auth.json", harness.Kimi: "config.toml", harness.Antigravity: "antigravity-oauth-token"}[provider]
			cmd := exec.Command("/bin/sh", "-c", `set -eu; printf yes > "$HOME/cache"; printf yes > "$TMPDIR/log"; if (printf no >> "$1"); then exit 67; fi; if (printf no > "$2"); then exit 68; fi; if (printf yes > file); then printf write; else printf read; fi`, "test")
			cmd.Dir, cmd.Env = work, []string{"HOME=" + home, "PATH=/bin:/usr/bin"}
			source := filepath.Join(providerHome(provider, cmd.Env), name)
			write(t, source, "synthetic")
			var out bytes.Buffer
			cmd.Stdout = &out
			if err := guard.Wrap(cmd, scratch, writePolicy); err != nil {
				t.Fatal(err)
			}
			root, err := ReadOnly.safeProfile(cmd, provider, scratch, false)
			if err != nil {
				t.Fatal(err)
			}
			cmd.Args = append(cmd.Args, filepath.Join(root, name), filepath.Join(home, "sibling"))
			if err := cmd.Run(); err != nil {
				t.Fatal(provider, writePolicy, err)
			}
			if (out.String() == "write") != writePolicy || string(read(t, source)) != "synthetic" {
				t.Fatal(provider, writePolicy)
			}
			if _, err := os.Stat(filepath.Join(home, "sibling")); !os.IsNotExist(err) {
				t.Fatal("outside write", err)
			}
		}
	}
}
