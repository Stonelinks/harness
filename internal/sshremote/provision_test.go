package sshremote

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRemotePlatform(t *testing.T) {
	for uname, want := range map[string]string{"Linux aarch64\n": "linux-arm64", "Linux x86_64": "linux-amd64", "Darwin arm64": "darwin-arm64", "Darwin x86_64": ""} {
		got, err := platform(uname)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("platform(%q) = %q, %v; want %q", uname, got, err, want)
		}
	}
}

func TestRemoteBuild(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HARNESS_REMOTE_PAYLOADS", dir)
	if _, _, err := Build("Linux arm64"); err == nil || !strings.Contains(err.Error(), "HARNESS_REMOTE_PAYLOADS") {
		t.Errorf("no build: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "linux-arm64"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "linux-arm64", "sha256"), []byte("abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, sum, err := Build("Linux arm64"); err != nil || got != filepath.Join(dir, "linux-arm64") || sum != "abc" {
		t.Errorf("Build = %q, %q, %v", got, sum, err)
	}
}

// Run both levels of shell quoting locally, with a disposable account home.
func TestHelper(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", home+":/usr/bin:/bin")
	t.Setenv("HARNESS_REMOTE_PAYLOADS", home)
	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(home, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o700); err != nil { //nolint:gosec // executable test scripts
			t.Fatal(err)
		}
	}
	write("uname", "#!/bin/sh\necho Linux arm64\n")
	write("ssh", `#!/bin/sh
[ "$1" = -p ] && [ "$2" = 2222 ] || exit 2
shift 2
if [ "$1" = -tt ] || [ "$1" = -T ]; then shift; fi
[ "$1" = box ] && [ "$#" = 2 ] || exit 3
exec sh -c "$2"
`)
	write("linux-arm64/sha256", "current\n")
	write("linux-arm64/lib/asset", "asset")
	write("linux-arm64/bin/harness", `#!/bin/sh
printf '%s\n' "$HOME" "$PWD" "$@"
`)
	target := Target{Host: "box", Args: []string{"-p", "2222"}}
	args := []string{"_helper", "a 'quote' $HOME; $(echo wrong)", "", "two\nlines", "--flag"}
	for _, dir := range []string{filepath.Join(home, ".harness/home"), home} {
		if dir == home {
			write(".harness/use-home", "")
			// A matching deployment needs no upload.
			write("linux-arm64/bin/harness", "#!/bin/sh\nexit 1\n")
		}
		cmd, err := target.Helper(t.Context(), args, "-tt")
		if err != nil {
			t.Fatal(err)
		}
		if cmd.Args[3] != "-tt" || cmd.Args[4] != "box" {
			t.Fatalf("ssh args: %q", cmd.Args)
		}
		out, err := cmd.CombinedOutput()
		if want := dir + "\n" + dir + "\n" + strings.Join(args, "\n") + "\n"; err != nil || string(out) != want {
			t.Fatalf("helper: %v, got %q, want %q", err, out, want)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".harness/serve.pid")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected daemon pid file: %v", err)
	}
	cmd, err := target.Helper(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	write(".harness/harness.sha256", "other\n")
	if err := cmd.Run(); err == nil {
		t.Error("ran the wrong build")
	}
	write("tar", "#!/bin/sh\nexit 1\n")
	socket := "/tmp/harness-" + rand.Text() + "/callback.sock"
	if _, err := target.Helper(WithCallback(t.Context(), Callback{Path: socket}), nil); err == nil {
		t.Error("ignored failed upload")
	}
	if _, err := os.Stat(filepath.Dir(socket)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("callback directory survived failed upload: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := target.Helper(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled provisioning: %v", err)
	}
}
