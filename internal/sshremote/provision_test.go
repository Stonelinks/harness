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
	write("linux-arm64/sha256", "next\n")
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

func TestBuildFromRuntime(t *testing.T) {
	envDir := t.TempDir()
	runtimeDir := t.TempDir()
	t.Setenv("HARNESS_REMOTE_PAYLOADS", envDir)
	for _, entry := range []struct{ dir, sum string }{
		{filepath.Join(envDir, "linux-arm64"), "from-env"},
		{filepath.Join(runtimeDir, "remote", "linux-arm64"), "from-runtime"},
	} {
		if err := os.MkdirAll(entry.dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(entry.dir, "sha256"), []byte(entry.sum+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, sum, err := BuildFrom(runtimeDir, "Linux arm64"); err != nil || sum != "from-runtime" {
		t.Fatalf("BuildFrom(runtime) = %q, %v; want from-runtime", sum, err)
	}
	if _, _, err := BuildFrom(runtimeDir, "Linux x86_64"); err == nil {
		t.Fatal("missing platform in explicit runtime fell back instead of failing")
	}
}

func TestHelperIsolatedAndMultiClient(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", home+":/usr/bin:/bin")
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
if [ "$1" = -T ]; then shift; fi
[ "$1" = box ] && [ "$#" = 2 ] || exit 3
exec sh -c "$2"
`)
	// Two distinct payload bundles representing CLI build vs library build.
	write("cli-runtime/remote/linux-arm64/sha256", "cli-sha\n")
	write("cli-runtime/remote/linux-arm64/lib/asset", "cli")
	write("cli-runtime/remote/linux-arm64/bin/harness", "#!/bin/sh\nprintf 'cli:%s:%s\\n' \"$HOME\" \"$*\"\n")

	write("lib-runtime/remote/linux-arm64/sha256", "lib-sha\n")
	write("lib-runtime/remote/linux-arm64/lib/asset", "lib")
	write("lib-runtime/remote/linux-arm64/bin/harness", "#!/bin/sh\nprintf 'lib:%s:%s\\n' \"$HOME\" \"$*\"\n")

	alice := Target{Host: "box", ClientID: "alice-11111111", Runtime: filepath.Join(home, "cli-runtime")}
	bob := Target{Host: "box", ClientID: "bob-22222222", Runtime: filepath.Join(home, "cli-runtime")}

	run := func(target Target, args ...string) string {
		t.Helper()
		cmd, err := target.Helper(t.Context(), args)
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("helper %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	// Alice and Bob SSHing as the same OS user each get their own isolated home.
	gotAlice := run(alice, "hi")
	gotBob := run(bob, "hi")
	wantAlice := "cli:" + filepath.Join(home, ".harness/clients/alice-11111111/home") + ":hi"
	wantBob := "cli:" + filepath.Join(home, ".harness/clients/bob-22222222/home") + ":hi"
	if gotAlice != wantAlice || gotBob != wantBob {
		t.Fatalf("multi-client homes:\nalice=%q (want %q)\nbob  =%q (want %q)", gotAlice, wantAlice, gotBob, wantBob)
	}

	// Library Isolated target deploys lib-sha without overwriting Alice's active cli-sha or touching her daemon files.
	write(".harness/clients/alice-11111111/serve.pid", "999999\n")
	libTarget := Target{Host: "box", ClientID: "alice-11111111", Runtime: filepath.Join(home, "lib-runtime"), Isolated: true}
	gotLib := run(libTarget, "_acp")
	wantLib := "lib:" + filepath.Join(home, ".harness/clients/alice-11111111/home") + ":_acp"
	if gotLib != wantLib {
		t.Fatalf("isolated lib = %q, want %q", gotLib, wantLib)
	}
	active, err := os.ReadFile(filepath.Join(home, ".harness/clients/alice-11111111/harness.sha256")) //nolint:gosec // test temp dir
	if err != nil || strings.TrimSpace(string(active)) != "cli-sha" {
		t.Fatalf("isolated library changed Alice's active CLI build: %q, %v", active, err)
	}
	pid, err := os.ReadFile(filepath.Join(home, ".harness/clients/alice-11111111/serve.pid")) //nolint:gosec // test temp dir
	if err != nil || strings.TrimSpace(string(pid)) != "999999" {
		t.Fatalf("isolated library touched Alice's daemon pid: %q, %v", pid, err)
	}
	if _, err := os.Stat(filepath.Join(home, ".harness/builds/cli-sha/bin/harness")); err != nil {
		t.Fatalf("cli build missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".harness/builds/lib-sha/bin/harness")); err != nil {
		t.Fatalf("lib build missing: %v", err)
	}
}
