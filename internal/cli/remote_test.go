package cli

import (
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Stonelinks/harness"
	"github.com/Stonelinks/harness/internal/sshremote"
)

// Every harness in the registry is set up on a remote; none is left out.
func TestRemoteCoversEveryHarness(t *testing.T) {
	reg, _, err := harness.Load(harness.LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ids, err := remoteIDs(reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids, reg.IDs()) {
		t.Errorf("remote harnesses %v, registry %v", ids, reg.IDs())
	}
	if _, err := remoteIDs(reg, []string{"agy", "nope"}); err == nil {
		t.Error("an unknown harness was accepted")
	}
}

func TestParseRemoteStatus(t *testing.T) {
	got, err := parseRemoteStatus("claude\t2.1.348 (Claude Code)\tyes\ncodex\tcodex-cli 0.178.0\tno\nkimi\t\tno\n")
	want := []RemoteStatus{{"claude", "2.1.348 (Claude Code)", true}, {"codex", "codex-cli 0.178.0", false}, {"kimi", "", false}}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("got %v, %v", got, err)
	}
	if got[2].String() != "kimi\tnot installed" {
		t.Errorf("status line %q", got[2])
	}
	if _, err := parseRemoteStatus("garbage\n"); err == nil {
		t.Error("a malformed line was accepted")
	}
}

func TestRemoteRejectsFlag(t *testing.T) {
	if _, _, _, err := (Remote{Dest: "-oProxyCommand=x"}).Daemon(t.Context()); err == nil {
		t.Error("an ssh flag was accepted as a destination")
	}
}

func TestDaemonReadiness(t *testing.T) {
	// Keep the Unix socket path short, including on macOS.
	t.Chdir(t.TempDir())
	l, err := net.Listen("unix", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	write(t, "harness.sha256", "build")
	write(t, "harness", "#!/bin/sh\necho secret >&2\nexit 23\n")
	run := func(setup, want string) {
		t.Helper()
		const prelude = `R=.; S=serve.sock; A=unix:$S; B=./harness; ps() { echo "harness serve"; }; `
		cmd := exec.CommandContext(t.Context(), "sh", "-c", prelude+setup+"; "+sshremote.Locked(daemonEnsure)) //nolint:gosec // private shell fixtures
		cmd.Env = []string{"PATH=/usr/bin:/bin", "status=secret"}
		out, err := cmd.CombinedOutput()
		if (err != nil) != (want != "") || !strings.Contains(string(out), want) || strings.Contains(string(out), "secret") {
			t.Fatalf("readiness: %v, %q, want %q", err, out, want)
		}
	}
	// The previous launcher timed out after publishing the PID but before bind.
	run(`echo $$ >serve.pid; sleep() { mv fixture "$S"; }`, "")
	if _, err := os.Stat("serve.sock"); err != nil {
		t.Fatalf("forwarded before bind: %v", err)
	}
	run(`echo $$ >serve.pid; sleep() { exit 1; }`, "") // log rotated
	run(`rm serve.pid; echo previous >serve.log`, "launch exited (status 23, socket=present, log=nonempty)")
	if string(read(t, "serve.log")) != "previous\n" {
		t.Fatal("overwrote the live daemon's log")
	}
	// An interrupted launch still needs its marker, even with a leftover socket.
	run(`echo $$ >serve.pid; sleep() { echo "harness: serving fixture" >serve.starting; }`, "")
	if string(read(t, "serve.log")) != "harness: serving fixture\n" {
		t.Fatal("accepted a stale socket before confirmation")
	}
	run(`echo $$ >serve.pid; mv "$S" fixture; : >serve.log; sleep() { :; }`, "reuse timed out (socket=absent, log=empty)")
	run(`rm serve.pid; echo keep >"$S"`, "expected a Unix socket")
	run(`ln -s "$S" serve.starting`, "invalid startup log")
	if string(read(t, "serve.sock")) != "keep\n" {
		t.Fatal("modified an unrelated file")
	}
}

func TestLocalSignInNeedsKimiConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	err := (Remote{Out: io.Discard}).signIn(t.Context(), harness.Kimi)
	if err == nil || !strings.Contains(err.Error(), "~/.kimi-code/config.toml") {
		t.Errorf("local Kimi sign-in = %v, want the config file to set up", err)
	}
}

func TestRemoteList(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, r := range []Remote{{Dest: "zeta"}, {Dest: "alpha", SSHArgs: []string{"-p", "22"}}, {Dest: "zeta", SSHArgs: []string{"-4"}}} {
		if err := r.remember(); err != nil {
			t.Fatal(err)
		}
	}
	got, err := Remotes()
	want := []Remote{{Dest: "alpha", SSHArgs: []string{"-p", "22"}}, {Dest: "zeta", SSHArgs: []string{"-4"}}}
	if err != nil || len(got) != 2 || got[0].Dest != "alpha" || !slices.Equal(got[0].SSHArgs, want[0].SSHArgs) || got[1].Dest != "zeta" || !slices.Equal(got[1].SSHArgs, want[1].SSHArgs) {
		t.Fatalf("Remotes() = %+v, %v", got, err)
	}
	if !slices.Equal(SavedSSHArgs("alpha"), []string{"-p", "22"}) || SavedSSHArgs("nowhere") != nil {
		t.Error("saved ssh flags")
	}
	if known, err := ForgetRemote("alpha"); err != nil || !known {
		t.Errorf("forget alpha: %v, %v", known, err)
	}
	if known, _ := ForgetRemote("alpha"); known {
		t.Error("alpha was forgotten twice")
	}
}

// A launcher on PATH may be a symlink outside the installed release.
func TestBundledAssets(t *testing.T) {
	if os.Getenv("HARNESS_TEST_BUNDLE") == "1" {
		dir, sum, err := sshremote.Build("Linux arm64")
		if err != nil || sum != "test" {
			t.Fatalf("remote payload %q: %q, %v", dir, sum, err)
		}
		bin := filepath.Join(filepath.Dir(filepath.Dir(dir)), "bin")
		argv, _, err := harness.ACPCommand(harness.Codex)
		if err != nil || argv[0] != filepath.Join(bin, "codex-acp") {
			t.Fatalf("adapter: %v, %v", argv, err)
		}
		if got := harness.ResolveCommand("bundled-tool"); got != filepath.Join(bin, "bundled-tool") {
			t.Fatalf("fixture: %s", got)
		}
		return
	}
	release := t.TempDir()
	bin := filepath.Join(release, "bin")
	for _, name := range []string{"codex-acp", "bundled-tool"} {
		write(t, filepath.Join(bin, name), "#!/bin/sh\n")
	}
	write(t, filepath.Join(release, "remote", "linux-arm64", "sha256"), "test\n")
	links := t.TempDir()
	write(t, filepath.Join(links, "codex"), "#!/bin/sh\n")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(bin, "harness")
	if err := os.Link(self, installed); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(links, "harness")
	if err := os.Symlink(installed, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", links)
	t.Setenv("HARNESS_REMOTE_PAYLOADS", "")
	// A Go consumer with no payloads beside it uses the CLI found on PATH.
	if _, sum, err := sshremote.Build("Linux arm64"); err != nil || sum != "test" {
		t.Fatalf("PATH payload: %q, %v", sum, err)
	}
	t.Setenv("HARNESS_TEST_BUNDLE", "1")
	if out, err := exec.Command(link, "-test.run=^TestBundledAssets$").CombinedOutput(); err != nil { //nolint:gosec // link points to this test's executable
		t.Fatalf("bundle lookup: %v\n%s", err, out)
	}
}

// An application with a private <exe-dir>/.harness bundle resolves adapters,
// payloads, and recall helpers without putting harness on PATH, and beats any
// conflicting CLI on PATH. Explicit Local.Runtime isolates strictly to that dir.
func TestPrivateBundleAndRuntime(t *testing.T) {
	if os.Getenv("HARNESS_TEST_PRIVATE_BUNDLE") == "1" {
		wantBin := os.Getenv("HARNESS_TEST_WANT_BIN")
		if got := harness.ResolveCommand("codex-acp"); got != filepath.Join(wantBin, "codex-acp") {
			t.Fatalf("ResolveCommand(codex-acp) = %q, want %q", got, filepath.Join(wantBin, "codex-acp"))
		}
		if got := harness.ResolveCommand("harness"); got != filepath.Join(wantBin, "harness") {
			t.Fatalf("ResolveCommand(harness) = %q, want %q", got, filepath.Join(wantBin, "harness"))
		}
		if got := harness.Binary(harness.Claude); got != filepath.Join(wantBin, "claude") {
			t.Fatalf("Binary(claude) = %q, want %q", got, filepath.Join(wantBin, "claude"))
		}
		if _, sum, err := sshremote.Build("Linux arm64"); err != nil || sum != "private" {
			t.Fatalf("sshremote.Build = %q, %v; want private", sum, err)
		}
		return
	}

	root := t.TempDir()
	// Conflicting CLI on PATH must never shadow the private bundle.
	pathCLI := filepath.Join(root, "path-cli")
	write(t, filepath.Join(pathCLI, "bin", "harness"), "#!/bin/sh\n")
	write(t, filepath.Join(pathCLI, "bin", "codex-acp"), "#!/bin/sh\n")
	write(t, filepath.Join(pathCLI, "bin", "codex"), "#!/bin/sh\n")
	write(t, filepath.Join(pathCLI, "bin", "claude"), "#!/bin/sh\n")
	write(t, filepath.Join(pathCLI, "remote", "linux-arm64", "sha256"), "path-cli\n")

	// Private bundle laid out like scripts/build dist/ (with dist/bin -> <id>/bin).
	dist := filepath.Join(root, "private-dist")
	release := filepath.Join(dist, "darwin-arm64-priv")
	privBin := filepath.Join(release, "bin")
	for _, name := range []string{"harness", "codex-acp", "kimi", "claude"} {
		write(t, filepath.Join(privBin, name), "#!/bin/sh\n")
	}
	write(t, filepath.Join(release, "remote", "linux-arm64", "sha256"), "private\n")
	if err := os.Symlink(filepath.Join("darwin-arm64-priv", "bin"), filepath.Join(dist, "bin")); err != nil {
		t.Fatal(err)
	}

	// App binary lives in appDir (which would be on PATH) alongside appDir/.harness (not on PATH).
	appDir := filepath.Join(root, "app-bin")
	if err := os.MkdirAll(appDir, 0o700); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	appExe := filepath.Join(appDir, "myapp")
	if err := os.Link(self, appExe); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dist, filepath.Join(appDir, ".harness")); err != nil {
		t.Fatal(err)
	}

	resolvedPrivBin, err := filepath.EvalSymlinks(privBin)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(appExe, "-test.run=^TestPrivateBundleAndRuntime$") //nolint:gosec // test executable link
	cmd.Env = append(os.Environ(),
		"PATH="+filepath.Join(pathCLI, "bin"),
		"HARNESS_REMOTE_PAYLOADS=",
		"HARNESS_TEST_PRIVATE_BUNDLE=1",
		"HARNESS_TEST_WANT_BIN="+resolvedPrivBin,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("private bundle lookup failed: %v\n%s", err, out)
	}

	// Explicit Local.Runtime rejects a missing adapter instead of falling back to PATH.
	t.Setenv("PATH", filepath.Join(pathCLI, "bin"))
	emptyRuntime := t.TempDir()
	if _, err := (harness.Local{Runtime: emptyRuntime}).Connect(t.Context(), harness.Codex); err == nil {
		t.Fatal("Local{Runtime: empty} fell back to PATH adapter")
	}
	// Explicit Options.Runtime uses bundled kimi strictly.
	c, err := harness.Command(harness.Resolution{Harness: harness.Kimi}, harness.Options{Prompt: "hi", Runtime: dist})
	if err != nil || c.Argv[0] != filepath.Join(resolvedPrivBin, "kimi") {
		t.Fatalf("Command with Runtime: argv=%v, err=%v", c, err)
	}
}
