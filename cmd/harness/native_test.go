package main

import (
	"bytes"

	"errors"

	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Stonelinks/harness"
	"github.com/Stonelinks/harness/internal/cli"
)

func TestNativeHelperArgs(t *testing.T) {
	reg := harness.Embedded()
	cases := []struct {
		name    string
		in      []string
		want    []string
		wantTUI bool
	}{
		{
			name:    "bare remote tui",
			in:      []string{"--on", "box"},
			want:    []string{"_native"},
			wantTUI: true,
		},
		{
			name: "oneshot with dir and extra",
			in:   []string{"--on", "box", "--dir", "proj", "claude", "easy", "exit 3", "--", "two words", "--flag"},
			want: []string{"_native", "--dir", "proj", "claude", "easy", "exit 3", "--", "two words", "--flag"},
		},
		{
			name:    "safe tui with prompt",
			in:      []string{"--safe", "--on", "box", "--tui", "claude", "easy", "hi"},
			want:    []string{"_native", "--safe", "--tui", "claude", "easy", "hi"},
			wantTUI: true,
		},
		{
			name: "tier without harness",
			in:   []string{"--on", "box", "easy", "hi"},
			want: []string{"_native", "easy", "hi"},
		},
		{
			name: "empty extra preserves separator",
			in:   []string{"--on", "box", "claude", "easy", "hi", "--"},
			want: []string{"_native", "claude", "easy", "hi", "--"},
		},
		{
			name: "single-dash prompt",
			in:   []string{"--on", "box", "claude", "easy", "-p"},
			want: []string{"_native", "claude", "easy", "-p"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, err := parseExecFlags(tc.in)
			if err != nil {
				t.Fatalf("parseExecFlags(%q): %v", tc.in, err)
			}
			got := nativeHelperArgs(f)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("nativeHelperArgs = %q, want %q", got, tc.want)
			}
			// Round-trip through the remote parser without --on.
			remoteF, err := parseExecFlags(got[1:])
			if err != nil {
				t.Fatalf("remote parseExecFlags(%q): %v", got[1:], err)
			}
			wantF := f
			wantF.on = ""
			if !reflect.DeepEqual(remoteF, wantF) {
				t.Fatalf("round-trip execFlags = %+v, want %+v", remoteF, wantF)
			}
			pos, err := parsePositionals(reg, remoteF.rest)
			if err != nil {
				t.Fatalf("parsePositionals: %v", err)
			}
			if tui := remoteF.tui || pos.prompt == ""; tui != tc.wantTUI {
				t.Fatalf("tui = %v, want %v", tui, tc.wantTUI)
			}
		})
	}
	if got := nativeSSHFlags(true); !reflect.DeepEqual(got, []string{"-tt"}) {
		t.Fatalf("nativeSSHFlags(true) = %q", got)
	}
	if got := nativeSSHFlags(false); !reflect.DeepEqual(got, []string{"-T"}) {
		t.Fatalf("nativeSSHFlags(false) = %q", got)
	}
}

func TestRunRemoteCustomAgentRoutesToDelegate(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv(cli.MemoryOptionalEnv, "1")

	agents := filepath.Join(home, "agents.json")
	if err := os.WriteFile(agents, []byte(`{"agents": [{"id": "fake-bot", "acp": ["/nonexistent/fake-bot"]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(harness.AgentsEnv, agents)

	// Fake ssh records the remote command and fails immediately so we can see
	// whether runRemote went to delegateOut (daemon handshake) instead of _native.
	binDir := filepath.Join(home, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sshScript := filepath.Join(binDir, "ssh")
	if err := os.WriteFile(sshScript, []byte("#!/bin/sh\necho \"$*\" > \"$HOME/agent-ssh.log\"\nexit 1\n"), 0o700); err != nil { //nolint:gosec // test script
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":/usr/bin:/bin")

	var out, errOut bytes.Buffer
	var e *exit

	// No prompt => agent has no TUI.
	f, err := parseExecFlags([]string{"--on", "box", "fake-bot"})
	if err != nil {
		t.Fatal(err)
	}
	if err := runRemote(f, &out, &errOut); !errors.As(err, &e) || e.code != 2 || !strings.Contains(e.msg, "no TUI") {
		t.Fatalf("agent without prompt = %v, want no TUI usage error", err)
	}

	// Extra CLI args => rejected for ACP agent.
	f, err = parseExecFlags([]string{"--on", "box", "fake-bot", "hi", "--", "--extra"})
	if err != nil {
		t.Fatal(err)
	}
	if err := runRemote(f, &out, &errOut); !errors.As(err, &e) || e.code != 2 {
		t.Fatalf("agent with extra args = %v, want usage error", err)
	}

	// Prompt => routed through delegateOut (which connects to remote daemon, not _native).
	f, err = parseExecFlags([]string{"--on", "box", "fake-bot", "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if err := runRemote(f, &out, &errOut); !errors.As(err, &e) || e.code != 1 {
		t.Fatalf("agent with prompt = %v, want exit 1 from delegateOut", err)
	}
	logged, err := os.ReadFile(filepath.Join(home, "agent-ssh.log")) //nolint:gosec // test log
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(logged), "_native") || !strings.Contains(string(logged), "-L") {
		t.Fatalf("custom agent did not route through daemon tunnel:\n%s", logged)
	}
}

// Re-execs this test binary as the remote _native helper with a pipe stdin,
// then closes the pipe to simulate an SSH disconnect on a non-PTY one-shot run
// and verifies the provider child is terminated rather than orphaned.
func TestOneShotDisconnectKillsProvider(t *testing.T) {
	if os.Getenv("HARNESS_TEST_NATIVE_HELPER") == "1" {
		err := cmdNative([]string{os.Getenv("TEST_ID"), os.Getenv("TEST_PATH"), "claude", "easy", "wait"}, os.Stdout, os.Stderr)
		var e *exit
		if errors.As(err, &e) {
			os.Exit(e.code)
		}
		if err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}

	home := t.TempDir()
	binDir := filepath.Join(home, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv(cli.MemoryBankEnv, "off")
	id, remote, flags, finish, err := cli.NativeCallback("box", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = finish(1, nil) }()
	t.Setenv("TEST_ID", id)
	t.Setenv("TEST_PATH", strings.TrimPrefix(flags[len(flags)-1], remote+":"))
	pidFile := filepath.Join(home, "provider.pid")
	claude := "#!/bin/sh\nsleep 30 & echo $! > " + strconv.Quote(pidFile) + "\nwait\n"
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(claude), 0o700); err != nil { //nolint:gosec // test script
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestOneShotDisconnectKillsProvider$") //nolint:gosec // re-execing test binary
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(),
		"HARNESS_TEST_NATIVE_HELPER=1",
		"HOME="+home,
		"CLAUDE_CONFIG_DIR=",
		"PATH="+binDir+":/usr/bin:/bin",
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	// Wait until the fake provider records its PID.
	var pid int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(pidFile); err == nil { //nolint:gosec // test pid file
			if n, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && n > 0 {
				pid = n
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if pid == 0 {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("provider never started:\n%s", out.String())
	}

	// Simulate SSH disconnect by closing stdin pipe.
	_ = stdin.Close()

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("helper exited 0 after disconnect, want non-zero")
		}
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("helper hung after stdin EOF:\n%s", out.String())
	}

	// Provider must be terminated, not orphaned.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("provider pid %d survived one-shot disconnect", pid)
}
