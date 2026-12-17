package main

import (
	"bytes"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Stonelinks/harness/internal/cli"
)

func TestDelegateWithoutServe(t *testing.T) {
	// A port nothing listens on.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(cli.GRPCAddrEnv, l.Addr().String())
	_ = l.Close()
	t.Setenv(cli.MemoryOptionalEnv, "1") // the memory gate has its own test
	home := t.TempDir()                  // a delegation records history and refreshes the skill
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
