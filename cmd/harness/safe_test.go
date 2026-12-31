package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	"github.com/Stonelinks/harness/internal/cli"
)

func TestSafeNativeHelper(t *testing.T) {
	if os.Getenv("HARNESS_TEST_SAFE_HELPER") == "1" {
		os.Args = append([]string{os.Args[0]}, os.Args[3:]...)
		main()
		os.Exit(0)
	}
	if !fixtureSafe() {
		t.Skip("no system file guard")
	}
	home := t.TempDir()
	work := filepath.Join(home, "checkout")
	if err := os.Mkdir(work, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("HARNESS_PATH_CLIS", "1")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv(cli.MemoryBankEnv, "off")
	t.Setenv(cli.HistoryEnv, "")
	t.Setenv(cli.GRPCAddrEnv, "unix:"+filepath.Join(home, "unused"))
	t.Setenv("PATH", home+":/usr/bin:/bin")
	const stub = `#!/bin/sh
set -eu
if [ "$1" != --strict-mcp-config ]; then exit 41; fi
case " $* " in *" --dangerously-skip-permissions "*) exit 42;; esac
mkdir -p "$HOME/.claude/projects/work"
printf '%s\n' '{"type":"user","message":{"role":"user","content":"hello"}}' >> "$HOME/.claude/projects/work/$HARNESS_SESSION_ID.jsonl"
printf scratch > "$TMPDIR/ok"
if (printf no > ../sibling) 2>/dev/null; then exit 43; fi
if (printf ok >> marker) 2>/dev/null; then printf edited; else printf readonly; fi
`
	if err := os.WriteFile(filepath.Join(home, "claude"), []byte(stub), 0700); err != nil { //nolint:gosec // executable fixture in a private directory
		t.Fatal(err)
	}
	var saved *pb.Session
	for _, tc := range []struct {
		write    bool
		expected string
	}{{true, "edited"}, {false, "readonly"}, {true, "edited"}} {
		id, remote, flags, finish, err := cli.NativeCallback(t.Context(), "box", saved, false)
		if err != nil {
			t.Fatal(err)
		}
		f := execFlags{workspaceWrite: tc.write, dir: work, rest: []string{harness.Claude, "easy", "hello"}}
		argv := []string{"-test.run=^TestSafeNativeHelper$", "--", "_native", id, strings.TrimPrefix(flags[len(flags)-1], remote+":")}
		if saved != nil {
			f.dir = ""
			f.rest = []string{"hello"}
			argv = append(argv, "--continue", id)
		}
		cmd := exec.CommandContext(t.Context(), os.Args[0], append(argv, nativeHelperArgs(f)[1:]...)...) //nolint:gosec // test binary as the remote helper
		cmd.Env = append(os.Environ(), "HARNESS_TEST_SAFE_HELPER=1")
		input, err := cmd.StdinPipe()
		if err != nil {
			_, _ = finish(1, err)
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		_ = input.Close()
		recorded, err := finish(cmd.ProcessState.ExitCode(), err)
		if err != nil || recorded != id || string(out) != tc.expected {
			t.Fatalf("native helper %v, stdout %q, stderr %s", err, out, stderr.String())
		}
		saved, err = cli.SavedSession(id, false)
		if err != nil || saved.Yolo {
			t.Fatal("lost safe policy", err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(work, "marker")); err != nil || string(data) != "okok" { //nolint:gosec // fixed marker in the test directory
		t.Fatal("write scope was not per turn")
	}
	if _, err := os.Stat(filepath.Join(home, "sibling")); !os.IsNotExist(err) {
		t.Fatal("sibling changed")
	}
}

func TestSafeTools(t *testing.T) {
	for _, tc := range []struct {
		raw     string
		allowed bool
	}{
		{`{"servers":{"docs":{"command":"docs-server"}},"allow_read":{"docs":["search"]}}`, true},
		{`{"servers":{"docs":{"command":"docs-server"}}}`, false},
		{`{"servers":{"docs":{"url":"https://example.invalid"}},"allow_read":{"docs":["search"]}}`, false},
		{`{"servers":{"docs":{"command":"docs-server"}},"allow_read":{"docs":["search"]},"allow_action":{"server":"docs","tool":"edit"}}`, false},
	} {
		m, err := cli.ParseManifest([]byte(tc.raw))
		if err != nil || m.SafeTools() != tc.allowed {
			t.Fatalf("%s: got %t, %v", tc.raw, m.SafeTools(), err)
		}
	}
}

func TestSafePolicy(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"run", "--safe", "--workspace-write", "codex", "edit"}, "Codex file tools"},
		{[]string{"run", "--safe", "--workspace-write", "--on", "box", "codex", "edit"}, "Codex file tools"},
		{[]string{"run", "--read-only-dir", "cache", "claude", "hi"}, "requires --safe"},
		{[]string{"run", "--safe", "--workspace-write", "--read-only-dir", "../external", "claude", "hi"}, "relative directory"},
		{[]string{"run", "--workspace-write", "claude", "edit"}, "requires --safe"},
		{[]string{"run", "--safe", "--workspace-write", "claude"}, "one-shot"},
		{[]string{"run", "--safe", "--workspace-write", "--tui", "claude", "hi"}, "one-shot"},
		{[]string{"run", "--safe", "--chrome", "claude", "hi"}, "--chrome"},
		{[]string{"run", "--safe", "claude", "--permission-mode bypassPermissions"}, "provider flag"},
		{[]string{"run", "--safe", "codex", "hi", "--", "--verbose"}, "extra"},
		{[]string{"--continue", "fake", "--safe", "--workspace-write"}, "one-shot"},
		{[]string{"delegate", "--safe", "--workspace-write", "claude", "hi"}, "one-shot"},
		{[]string{"delegate", "--on", "box", "--safe", "claude", "hi"}, "remote delegation"},
		{[]string{"run", "--on", "box", "--safe", "--dir", "work", "claude", "hi", "--", "--verbose"}, "extra"},
	} {
		var out bytes.Buffer
		if err := run(tc.args, &out, &out); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: got %v want %s", tc.args, err, tc.want)
		}
	}
	args := []string{"--safe", "--workspace-write", "--read-only-dir", "cache", "--on", "box", "--dir", "work", "--read-only-dir", "project/store", "kimi", "hi"}
	f, err := parseExecFlags(args)
	if err != nil || f.scope(false) != cli.Workspace {
		t.Fatal(f, err)
	}
	handoff := nativeHelperArgs(f)
	if _, err := parseExecFlags(handoff[1:]); err == nil {
		t.Fatal("legacy helper would have accepted scope")
	}
	dest, err := parseHelperFlags(handoff[1:])
	if err != nil || dest.scope(false) != cli.Workspace || !slices.Equal(dest.readOnlyDirs, []string{"cache", "project/store"}) {
		t.Fatal(dest, err)
	}
	if scope := (execFlags{}).scope(false); scope != cli.ReadOnly {
		t.Fatal(scope)
	}
	if scope := (execFlags{yolo: true}).scope(false); scope != cli.Unscoped {
		t.Fatal(scope)
	}
}

func TestSafeCandidates(t *testing.T) {
	for _, write := range []bool{false, true} {
		f := execFlags{workspaceWrite: write}
		ids := f.eligible([]string{harness.Codex, harness.Kimi}, false)
		if len(ids) != 1 || ids[0] != harness.Kimi {
			t.Fatal(ids)
		}
		if len(f.eligible([]string{harness.Codex}, false)) != 0 {
			t.Fatal("picked Codex without a supported sandbox")
		}
	}
	defaults := execFlags{yolo: true}
	if len(defaults.eligible([]string{harness.Codex}, false)) != 1 {
		t.Fatal("changed unguarded selection")
	}
	var out bytes.Buffer
	(execFlags{}).reportScope(&out, harness.Codex, false, false)
	if !strings.Contains(out.String(), "Text-only") {
		t.Fatal(out.String())
	}
}

func TestSafeMCPRejectsRemote(t *testing.T) {
	params := json.RawMessage(`{"name":"delegate","arguments":{"host":"box","harness":"claude","prompt":"test"}}`)
	result, rpcErr := mcpCall(t.Context(), "tools/call", params, false, true)
	if rpcErr != "" || result.(map[string]any)["isError"] != true {
		t.Fatal(result, rpcErr)
	}
	result, rpcErr = mcpCall(t.Context(), "tools/call", params, false, false)
	if rpcErr == "" || result != nil {
		t.Fatal(result, rpcErr)
	}
}
