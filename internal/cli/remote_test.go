package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Stonelinks/harness"
)

func TestRemotePlatform(t *testing.T) {
	for uname, want := range map[string]string{"Linux aarch64\n": "linux-arm64", "Linux x86_64": "linux-amd64", "Darwin arm64": "darwin-arm64", "Darwin x86_64": ""} {
		got, err := remotePlatform(uname)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("remotePlatform(%q) = %q, %v; want %q", uname, got, err, want)
		}
	}
}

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

// A daemon is only delegated to when it runs this checkout's build.
func TestRemoteBuild(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HARNESS_REMOTE_PAYLOADS", dir)
	if _, _, err := remoteBuild("linux-arm64"); err == nil || !strings.Contains(err.Error(), "HARNESS_REMOTE_PAYLOADS") {
		t.Errorf("no build: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "linux-arm64"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "linux-arm64", "sha256"), []byte("abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, sum, err := remoteBuild("linux-arm64"); err != nil || got != filepath.Join(dir, "linux-arm64") || sum != "abc" {
		t.Errorf("remoteBuild = %q, %q, %v", got, sum, err)
	}
	if _, _, _, err := (Remote{Dest: "-oProxyCommand=x"}).Daemon(t.Context()); err == nil {
		t.Error("an ssh flag was accepted as a destination")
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
		dir, sum, err := remoteBuild("linux-arm64")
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
	t.Setenv("HARNESS_TEST_BUNDLE", "1")
	if out, err := exec.Command(link, "-test.run=^TestBundledAssets$").CombinedOutput(); err != nil { //nolint:gosec // link points to this test's executable
		t.Fatalf("bundle lookup: %v\n%s", err, out)
	}
}
