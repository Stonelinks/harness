package main

import (
	"bytes"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	"github.com/Stonelinks/harness/internal/cli"
	"github.com/Stonelinks/harness/internal/store"
)

// A saved session continues on the machine it ran on, even a registry agent's.
func TestContinueOnSavedHost(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(cli.GRPCAddrEnv, l.Addr().String()) // no local daemon
	_ = l.Close()
	t.Setenv(cli.MemoryOptionalEnv, "1")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	// Run here, the agent would fail to start rather than reach the saved host.
	agents := filepath.Join(t.TempDir(), "agents.json")
	if err := os.WriteFile(agents, []byte(`{"agents": [{"id": "fake-bot", "acp": ["/nonexistent/fake-bot"]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(harness.AgentsEnv, agents)
	path := cli.FromEnv().History
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	// An invalid saved host fails at the ssh boundary, before any network use.
	err = store.New(db).CreateSession(t.Context(), &pb.Session{Id: "remote-1", Yolo: true, Provider: "fake-bot", Dir: "/srv", Native: "n1", Host: "bad host", Updated: 1})
	if err == nil {
		err = store.New(db).CreateSession(t.Context(), &pb.Session{Id: "remote-2", Provider: harness.Claude, Dir: "/srv", Native: "n2", Host: "box", Updated: 1})
	}
	if err == nil {
		err = store.New(db).CreateSession(t.Context(), &pb.Session{Id: "remote-3", Provider: harness.Claude, Dir: "/srv", Native: "n3", Host: "box", Updated: 1})
	}
	if err == nil {
		_, err = store.New(db).StartInvocation(t.Context(), &pb.Invocation{Session: "remote-3", Kind: "run", StartedAt: 1})
	}
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	var e *exit
	var out bytes.Buffer
	if err := run([]string{"--safe", "--continue", "remote-1", "hi"}, &out, &out); !errors.As(err, &e) || e.code != 2 || !strings.Contains(e.msg, "safe ACP continuation") {
		t.Errorf("custom agent must reject safe continuation: %v", err)
	}
	if err := run([]string{"--continue", "remote-1", "hi"}, &out, &out); !errors.As(err, &e) || e.code != 1 || !strings.Contains(e.msg, "not an ssh destination") {
		t.Errorf("continue with a prompt: %v", err)
	}
	if err := run([]string{"--continue", "remote-1"}, &out, &out); err == nil || !strings.Contains(err.Error(), "ran on bad host") {
		t.Errorf("continue in a TUI: %v", err)
	}
	for _, args := range [][]string{{"--continue", "remote-2", "--chrome", "hi"}, {"delegate", "--continue", "remote-2", "--chrome", "hi"}} {
		if err := run(args, &out, &out); !errors.As(err, &e) || e.code != 2 || !strings.Contains(e.msg, "local Claude") {
			t.Errorf("%q: %v", args, err)
		}
	}
	prompt := filepath.Join(t.TempDir(), "prompt.md")
	if err := os.WriteFile(prompt, []byte("be brief"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"--continue", "remote-3", "--system-prompt-file", prompt, "hi"}, &out, &out); !errors.As(err, &e) || e.code != 2 || !strings.Contains(e.msg, "native session on box") {
		t.Errorf("native continuation with a system prompt: %v", err)
	}
}

func TestSafeNativeCannotSwitchToACP(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(cli.HistoryEnv, "")
	path := cli.FromEnv().History
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(cli.MemoryBankEnv, "off")
	t.Setenv(cli.ProjectManifestEnv, "")
	db, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	q := store.New(db)
	for _, p := range []string{harness.Codex, harness.Antigravity} {
		if err := q.CreateSession(t.Context(), &pb.Session{Id: p, Provider: p, Dir: home, Native: "n", Updated: 1}); err != nil {
			t.Fatal(err)
		}
		if _, err := q.StartInvocation(t.Context(), &pb.Invocation{Session: p, Kind: "run", StartedAt: 1}); err != nil {
			t.Fatal(err)
		}
		for _, yolo := range []bool{false, true} {
			var out bytes.Buffer
			if err := continueSession(p, "hi", execFlags{yolo: yolo, systemPrompt: "brief"}, false, &out, &out); err == nil || !strings.Contains(err.Error(), "cannot continue over ACP") {
				t.Fatalf("%s yolo=%t: %v", p, yolo, err)
			}
		}
	}
}

func TestDelegateWithoutServe(t *testing.T) {
	// A port nothing listens on.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(cli.GRPCAddrEnv, l.Addr().String())
	_ = l.Close()
	t.Setenv(cli.MemoryOptionalEnv, "1") // the memory gate has its own test
	// Not in init: this package's test binary is the live suite's CLI, and its
	// MCP servers are passed the bank setting on purpose.
	t.Setenv(cli.MemoryBankEnv, "")
	home := t.TempDir() // a delegation records history and refreshes the skill
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")

	var e *exit
	var out bytes.Buffer
	err = run([]string{"delegate", "kimi", "easy", "hi"}, &out, &out)
	if !errors.As(err, &e) || e.code != 1 || !strings.Contains(e.msg, "harness serve") {
		t.Errorf("delegate with no server: %v", err)
	}
	for _, args := range [][]string{{"delegate", "kimi"}, {"delegate", "easy", "hi"}, {"delegate", "--tui", "kimi", "hi"}, {"delegate", "kimi", "hi", "--on"}, {"delegate", "kimi", "hi", "--", "-v"}, {"serve", "--listen"},
		{"delegate", "--continue"}, {"delegate", "--continue", "id"}, {"delegate", "--continue", "id", "kimi", "hi"}, {"delegate", "--continue", "id", "--on", "host", "hi"},
		{"delegate", "--on", "--dir", "project", "box", "kimi", "hi"}, {"delegate", "--on", "", "kimi", "hi"}, {"delegate", "--on", "--dir", "x", "kimi", "hi"}, {"delegate", "--on", "a", "--on", "b", "kimi", "hi"},
		{"delegate", "--dir", "", "kimi", "hi"}, {"delegate", "--on", "user@-oProxyCommand=x", "kimi", "hi"}, {"delegate", "--on", "ssh://box/path", "kimi", "hi"},
		{"run", "--continue", "--safe", "hi"}, {"remote", "setup", ""}, {"remote", "status", "-oProxyCommand=x"}, {"remote", "stop", "bad host"},
		{"run", "--continue"}, {"run", "--continue", "id", "--tui", "hi"}, {"run", "--continue", "id", "kimi", "hi"}} {
		if err := run(args, &out, &out); !errors.As(err, &e) || e.code != 2 {
			t.Errorf("run(%q) = %v, want a usage error", args, err)
		}
	}

	// The MCP server lists the tool and reports a failed delegation as a tool error.
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"delegate","arguments":{"harness":"kimi","tier":"easy","prompt":"hi"}}}
{"jsonrpc":"2.0","id":4,"method":"nope"}
{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"guide","arguments":{}}}
`)
	out.Reset()
	if err := cmdMCP(nil, in, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	want, err := guide()
	if err != nil {
		t.Fatal(err)
	}
	for _, skills := range []string{".claude", ".agents"} {
		installed, err := os.ReadFile(filepath.Join(home, skills, "skills", "harness", "SKILL.md")) //nolint:gosec // in the test's own home
		if err != nil || string(installed) != want {
			t.Errorf("the delegation left no current skill under ~/%s: %v", skills, err)
		}
	}
	if len(lines) != 5 || !strings.Contains(lines[0], `"instructions":"harness runs other coding agents`) || !strings.Contains(lines[1], `"name":"guide"`) ||
		!strings.Contains(lines[4], "## Verify with a different agent") || !strings.Contains(lines[4], "## Tiers") || !strings.Contains(lines[1], `"name":"recall"`) || !strings.Contains(lines[1], `"name":"delegate"`) || !strings.Contains(lines[1], `"session":`) ||
		!strings.Contains(lines[2], `"isError":true`) || !strings.Contains(lines[2], "harness serve") || !strings.Contains(lines[3], `"error"`) {
		t.Errorf("mcp replies:\n%s", out.String())
	}

	// With no daemon to take turns the server offers recall alone.
	out.Reset()
	in = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"delegate","arguments":{"harness":"kimi","prompt":"hi"}}}
`)
	if err := cmdMCP([]string{"--no-delegate"}, in, &out); err != nil {
		t.Fatal(err)
	}
	lines = strings.Split(strings.TrimSpace(out.String()), "\n")
	// With memory off there is nothing to recall from.
	t.Setenv(cli.MemoryBankEnv, "off")
	var off bytes.Buffer
	if err := cmdMCP(nil, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n"), &off); err != nil || strings.Contains(off.String(), `"name":"recall"`) || !strings.Contains(off.String(), `"name":"delegate"`) {
		t.Errorf("tools with memory off: %v\n%s", err, off.String())
	}
	if len(lines) != 2 || !strings.Contains(lines[0], `"name":"recall"`) || !strings.Contains(lines[0], `"name":"guide"`) || strings.Contains(lines[0], `"name":"delegate"`) || !strings.Contains(lines[1], "unknown tool") {
		t.Errorf("mcp --no-delegate replies:\n%s", out.String())
	}
}
