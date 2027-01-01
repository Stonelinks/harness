package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Stonelinks/harness"
	"github.com/Stonelinks/harness/internal/cli"
)

// A tier override in the developer's environment would change the tiers the tests expect.
func init() {
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, harness.TierEnvPrefix) {
			_ = os.Unsetenv(name)
		}
	}
}

func TestParseRun(t *testing.T) {
	reg := harness.Embedded()
	for _, tc := range []struct {
		args []string
		want runTarget
	}{
		{nil, runTarget{pin: "hard"}},
		{[]string{"codex"}, runTarget{"codex", "hard", ""}},
		{[]string{"claude", "max"}, runTarget{"claude", "max", ""}},
		{[]string{"agy", "fable"}, runTarget{"antigravity", "fable", ""}},
		{[]string{"easy", "fix the lint"}, runTarget{"", "easy", "fix the lint"}},
		{[]string{"gpt-6-luna", "hi"}, runTarget{"codex", "gpt-6-luna", "hi"}},
		{[]string{"claude", "gpt-6-luna"}, runTarget{"claude", "hard", "gpt-6-luna"}},
	} {
		if got, err := parsePositionals(reg, tc.args); err != nil || got != tc.want {
			t.Errorf("parsePositionals(%q) = %+v, %v, want %+v", tc.args, got, err, tc.want)
		}
	}
	var e *exit
	if _, err := parsePositionals(reg, []string{"two", "prompts"}); !errors.As(err, &e) || e.code != 2 {
		t.Errorf("two prompts: %v", err)
	}
}

func TestRandomSafeWarning(t *testing.T) {
	if os.Getenv("HARNESS_TEST_RANDOM_SAFE") == "1" {
		os.Args = append([]string{os.Args[0]}, os.Args[3:]...)
		main()
		os.Exit(0)
	}
	home, work := t.TempDir(), t.TempDir()
	alias := filepath.Join(home, "work")
	if err := os.Symlink(work, alias); err != nil {
		t.Fatal(err)
	}
	const registry = `{"harnesses":[{"id":"claude","models":[{"id":"test-model"}],"tiers":{"easy":{},"medium":{"model":"test-model"},"hard":{},"max":{}}}]}`
	file := filepath.Join(home, "registry.json")
	if err := os.WriteFile(file, []byte(registry), 0o600); err != nil {
		t.Fatal(err)
	}
	const stub = `#!/bin/sh
if (printf ok > result.txt) 2>/dev/null; then
 printf edited
else
 printf unchanged
fi
`
	if err := os.WriteFile(filepath.Join(home, "claude"), []byte(stub), 0o700); err != nil { //nolint:gosec // test provider
		t.Fatal(err)
	}
	pwd := work
	invoke := func(want, notice string, args ...string) {
		t.Helper()
		flags := append([]string{"-test.run=^TestRandomSafeWarning$", "--", "run"}, args...)
		cmd := exec.CommandContext(t.Context(), os.Args[0], flags...) //nolint:gosec // re-execing test binary
		cmd.Dir = work
		cmd.Env = []string{"HOME=" + home, "PWD=" + pwd, "PATH=" + home, "HARNESS_PATH_CLIS=1", "HARNESS_TEST_RANDOM_SAFE=1",
			harness.RegistryEnv + "=" + file, cli.GRPCAddrEnv + "=unix:" + filepath.Join(home, "unused"), cli.HistoryEnv + "=off"}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if runtime.GOOS == "linux" && notice != "" {
			if _, miss := os.Stat("/usr/bin/bwrap"); os.IsNotExist(miss) {
				if err == nil || len(out) != 0 || !strings.Contains(stderr.String(), "bwrap") {
					t.Fatalf("missing bwrap: %v %q %s", err, out, stderr.String())
				}
				return
			}
		}
		if err != nil || string(out) != want || (notice == "" && strings.Contains(stderr.String(), "--safe picked")) || (notice != "" && (!strings.Contains(stderr.String(), notice) || !strings.Contains(stderr.String(), "warning: --safe picked"))) {
			t.Fatalf("run %v: %v, stdout %q, stderr %q", args, err, out, stderr.String())
		}
	}
	const prompt = "Write one line to result.txt"
	for range 3 {
		invoke("unchanged", "claude at random. Checkout is read-only", "--safe", "medium", prompt)
	}
	pwd = alias
	invoke("unchanged", "claude at random. Checkout is read-only", "--safe", "medium", prompt)
	pwd = work
	invoke("unchanged", "claude. Checkout is read-only", "--safe", "claude", "medium", prompt)
	invoke("unchanged", "claude. Checkout is read-only", "--safe", "test-model", prompt)
	if _, err := os.Stat(filepath.Join(work, "result.txt")); !os.IsNotExist(err) {
		t.Fatal("read-only run changed the checkout")
	}
	invoke("edited", "claude at random. Writes limited", "--safe", "--workspace-write", "medium", prompt)
	invoke("edited", "Edits and commands that need approval will be refused unattended.", "--safe", "--workspace-write", "medium", prompt)
	invoke("edited", "", "medium", prompt)
}

func TestExecutionFlags(t *testing.T) {
	for _, args := range [][]string{
		{"--on", "box", "--dir", "proj", "--safe", "codex", "hard", "--verbose is broken", "--", "--on", "-v"},
		{"codex", "--safe", "hard", "--dir", "proj", "--verbose is broken", "--on", "box", "--", "--on", "-v"},
	} {
		f, err := parseExecFlags(args)
		want := execFlags{on: "box", dir: "proj", rest: []string{"codex", "hard", "--verbose is broken"}, hasExtra: true, extra: []string{"--on", "-v"}}
		if err != nil || !reflect.DeepEqual(f, want) {
			t.Errorf("flags %q = %+v, %v", args, f, err)
		}
	}
	if f, err := parseExecFlags([]string{"--yolo", "--tui", "--chrome", "claude", "hi"}); err != nil || !f.yolo || !f.tui || !f.chrome {
		t.Errorf("flags = %+v, %v", f, err)
	}
	if f, err := parseResume([]string{"id", "--safe", "--chrome"}); err != nil || f.yolo || !f.chrome || f.rest[0] != "id" {
		t.Errorf("resume = %+v, %v", f, err)
	}
	dir := t.TempDir()
	file := func(name, text string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	prompt := file("prompt.md", "be brief\n")
	if f, err := parseResume([]string{"--system-prompt-file", prompt, "id"}); err != nil || f.systemPrompt != "be brief\n" {
		t.Errorf("system prompt = %+v, %v", f, err)
	}
	if _, err := parseExecFlags([]string{"--system-prompt-file", filepath.Join(dir, "missing")}); err == nil {
		t.Error("accepted a missing system prompt file")
	}
	for _, args := range [][]string{
		{"--system-prompt-file", file("empty.md", " \n")},
		{"--system-prompt-file", file("binary.md", "\xff\xfe")},
		{"--system-prompt-file", prompt, "--system-prompt-file", prompt},
		{"--system-prompt-file"},
		{"--title"},
		{"--title", " \n"},
		{"--title", "\xff"},
		{"--title", " -x"},
		{"--title", "a", "--title", "b"},
	} {
		var e *exit
		if _, err := parseExecFlags(args); !errors.As(err, &e) || e.code != 2 {
			t.Errorf("%q: %v", args, err)
		}
	}
	for _, args := range [][]string{{"--safe", "--yolo"}, {"--bogus"}, {"--on", "-bad"}, {"--dir", ""}, {"--continue", "id", "--on", "box"}, {"resume", "--dir", "x", "id"}, {"delegate", "--continue", "id", ""},
		{"--continue", "id", "--title", "x", "hi"}, {"resume", "--title", "x", "id"}, {"delegate", "--continue", "id", "--title", "x", "hi"}} {
		var e *exit
		var out bytes.Buffer
		if err := run(args, &out, &out); !errors.As(err, &e) || e.code != 2 {
			t.Errorf("%q: %v", args, err)
		}
	}
	if _, err := resolveLocalDir(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("accepted missing directory")
	}
}

func TestCommandHelp(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(harness.RegistryEnv, filepath.Join(t.TempDir(), "missing"))
	all := append([]string{"remote list", "remote setup", "remote status", "remote stop", "remote prune", "remote forget", "serve stop", "serve status", "mcp install"}, commands...)
	for _, flag := range []string{"--help", "-h"} {
		for _, command := range all {
			var out, stderr bytes.Buffer
			err := run(append(strings.Fields(command), flag), &out, &stderr)
			want := "usage: harness " + command
			switch command {
			case "run":
				want = "usage: harness [run]"
			case "help":
				want = usage
			}
			if err != nil || stderr.Len() != 0 || !strings.HasPrefix(out.String(), want) {
				t.Errorf("%s %s: stdout=%q stderr=%q err=%v", command, flag, out.String(), stderr.String(), err)
			}
			if strings.Contains(command, " ") && strings.Count(out.String(), "\n") != 1 {
				t.Errorf("%s %s: expected one synopsis, got %q", command, flag, out.String())
			}
		}
	}
	if got := helpUsage([]string{"run", "--safe", "--help"}); got != runUsage {
		t.Errorf("help after a flag: %q", got)
	}
	for _, args := range [][]string{
		{"run", "codex", "--", "--help"}, {"delegate", "--", "-h"}, {"remote", "setup", "box", "--", "-h"},
		{"run", "--help me"}, {"_native", "--help"}, {"_acp", "-h"},
	} {
		if got := helpUsage(args); got != "" {
			t.Errorf("unexpected help for %q: %q", args, got)
		}
	}
}

// TestStrictArgs: a mistyped command or flag is a usage error that starts nothing.
func TestStrictArgs(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(harness.RegistryEnv, "")
	t.Setenv("PATH", t.TempDir()) // no provider CLI could start
	for _, args := range [][]string{
		{"install"}, {"sakjaskjdas;ldjas"}, {"--safe", "install"}, {"fix it"}, {"--on", "box", "hi"},
		{"tiers", "--refersh"}, {"tiers", "x"}, {"skill", "x"}, {"mcp", "instal"}, {"mcp", "--bogus"},
		{"check", "--tier", "hard", "--bogus"}, {"check", "--manifest", "m.json"}, {"check", "--harness"}, {"check", "--harness", "claude,,codex"},
		{"check", "--tier", "easy", "--tier", "hard"}, {"check", "--tools", "--manifest", "m.json", "--tier", "easy,hard"}, {"check", "extra"},
		{"setup", "--harness", "claude", "--harness", "codex"}, {"setup", "box"},
		{"remote"}, {"remote", "list", "--", "-v"}, {"remote", "list", "box"}, {"remote", "forget", "box", "--force"}, {"remote", "stop", "box", "--harness", "claude"},
		{"remote", "status", "box", "--no-login"}, {"remote", "setup", "box", "--harness", "--no-login"}, {"remote", "bogus", "box"},
		{"history", "--sesion", "x"},
		{"bogus", "--help"}, {"remote", "bogus", "--help"}, {"serve", "bogus", "-h"}, {"mcp", "bogus", "--help"},
	} {
		var e *exit
		var out bytes.Buffer
		if err := run(args, &out, &out); !errors.As(err, &e) || e.code != 2 {
			t.Errorf("run(%q) = %v, want a usage error", args, err)
		}
	}
	var e *exit
	var out bytes.Buffer
	if err := run([]string{"install"}, &out, &out); !errors.As(err, &e) || !strings.Contains(e.msg, "harness run \"install\"") {
		t.Errorf("install: %v", err)
	}
	for _, args := range [][]string{{"hi"}, {"easy", "fix the lint"}, {"claude", "hi"}, {"gpt-6-luna", "hi"}} {
		f, err := parseExecFlags(args)
		if err != nil {
			t.Fatal(err)
		}
		if tgt, err := parsePositionals(harness.Embedded(), f.rest); err != nil || tgt.prompt == "" {
			t.Errorf("%q: %+v, %v", args, tgt, err)
		}
	}
	if _, pos, err := parseArgs([]string{"--safe", "--no-delegate"}, []string{"--safe", "--no-delegate"}, nil); err != nil || len(pos) != 0 {
		t.Errorf("mcp flags: %q, %v", pos, err)
	}
	if _, pos, err := parseArgs([]string{"some", "--text with spaces"}, nil, nil); err != nil || len(pos) != 2 {
		t.Errorf("history query: %q, %v", pos, err)
	}
}

func TestChromeRejections(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(cli.MemoryOptionalEnv, "1")
	for _, args := range [][]string{
		{"--chrome", "codex", "hi"},
		{"delegate", "--chrome", "codex", "hi"},
		{"--chrome", "--on", "box", "claude", "hi"},
		{"delegate", "--chrome", "--on", "box", "claude", "hi"},
	} {
		var e *exit
		var out bytes.Buffer
		if err := run(args, &out, &out); !errors.As(err, &e) || e.code != 2 || !strings.Contains(e.msg, "local Claude") {
			t.Errorf("%q: %v", args, err)
		}
	}
}

func TestSystemPromptRejections(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(cli.MemoryOptionalEnv, "1")
	prompt := filepath.Join(t.TempDir(), "prompt.md")
	if err := os.WriteFile(prompt, []byte("be brief"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--system-prompt-file", prompt, "--tui", "codex"},
		{"--system-prompt-file", prompt, "antigravity"},
		{"--system-prompt-file", prompt, "codex", "hi", "--", "-x"},
		{"--system-prompt-file", prompt, "--on", "box", "claude", "hi"},
	} {
		var e *exit
		var out bytes.Buffer
		if err := run(args, &out, &out); !errors.As(err, &e) || e.code != 2 || !strings.Contains(e.msg, "--system-prompt-file") {
			t.Errorf("%q: %v", args, err)
		}
	}
}

func TestProjectManifestRejections(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "tools.json")
	t.Setenv(cli.ProjectManifestEnv, path)
	if err := os.WriteFile(path, []byte(`{"servers":{"docs":{"command":"docs"}},"allow_read":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--tui", "claude"},
		{"antigravity"},
		{"codex", "hi", "--", "--verbose"},
		{"--on", "box", "claude", "hi"},
		{"delegate", "--on", "box", "kimi", "hi"},
	} {
		var out bytes.Buffer
		if err := run(args, &out, &out); err == nil || !strings.Contains(err.Error(), "manifest") {
			t.Errorf("%q: %v", args, err)
		}
	}
}

func TestAgentDiscovery(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(harness.RegistryEnv, "")
	file, log := filepath.Join(home, "agents.json"), filepath.Join(home, "requests")
	t.Setenv(harness.AgentsEnv, file)
	t.Setenv("REQUESTS", log)
	const script = `
: >> "$REQUESTS"
echo "$0" >&2
while IFS= read -r line; do
  echo "$line" >> "$REQUESTS"
  echo "$RESPONSE"
done`
	reg := harness.Registry{Agents: []harness.Agent{
		{ID: "desk-bot", ACP: []string{"/bin/sh", "-c", script, "private-arg"}},
		{ID: "missing", ACP: []string{filepath.Join(home, "absent")}},
	}}
	data, err := json.Marshal(reg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	invoke := func(args ...string) error {
		t.Helper()
		out.Reset()
		err := run(args, &out, &out)
		for _, private := range []string{home, "/bin/sh", "private-arg", "REQUESTS"} {
			if strings.Contains(out.String(), private) || (err != nil && strings.Contains(err.Error(), private)) {
				t.Fatalf("%q exposed private data", args)
			}
		}
		return err
	}
	if err := invoke("tiers"); err != nil || !strings.Contains(out.String(), `"desk-bot"  ACP "sh"`) {
		t.Fatalf("tiers: %v\n%s", err, &out)
	}
	if err := invoke("skill"); err != nil || strings.Contains(out.String(), "desk-bot") {
		t.Fatalf("local agent in shared skill or skill error: %v", err)
	}
	if err := invoke("resolve", "desk-bot", "easy"); err != nil || !json.Valid(out.Bytes()) {
		t.Fatalf("resolve: %v\n%s", err, &out)
	}
	for _, want := range []string{`"harness": "desk-bot"`, `"tier": "easy"`, `"model": null`, `"effort": null`, `ACP \"sh\"`, "tier ignored", "3 arguments hidden"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("resolve missing %s: %s", want, &out)
		}
	}
	for _, args := range [][]string{{"resolve", "desk-bot", "unknown"}, {"check", "desk-bot", "--tier", "easy"}, {"check", "desk-bot", "missing"}, {"check", "missing"}} {
		if invoke(args...) == nil {
			t.Errorf("accepted %q", args)
		}
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatal("discovery started the agent")
	}
	t.Setenv("RESPONSE", `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1}}`)
	if err := invoke("check", "desk-bot"); err != nil || !strings.Contains(out.String(), "PASS") {
		t.Fatalf("check: %v\n%s", err, &out)
	}
	var request struct{ Method string }
	data, err = os.ReadFile(log) //nolint:gosec // temporary test log
	if err != nil || json.Unmarshal(data, &request) != nil || request.Method != "initialize" {
		t.Fatalf("expected only initialize, got %s, %v", data, err)
	}
	for _, reply := range []string{`{"id":1,"result":null}`, `{"id":1,"result":{"protocolVersion":2}}`, `{"id":1,"error":{"code":-1,"message":"private-arg"}}`} {
		t.Setenv("RESPONSE", reply)
		if invoke("check", "desk-bot") == nil {
			t.Errorf("accepted %s", reply)
		}
	}
	t.Setenv("RESPONSE", "")
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := checkAgent(ctx, reg.Agent("desk-bot")); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("unresponsive agent: %v", err)
	}
}

func TestTiersAndResolve(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir()) // the command shows the bare CLI name when none is installed
	t.Setenv(harness.RegistryEnv, "")
	var out, errOut bytes.Buffer
	if err := run([]string{"tiers"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"(embedded)", "harness", "gpt-6.3-astra high", "Kimi K3.1 Pro low (=easy)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("tiers lacks %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	if err := run([]string{"resolve", "agy", "opus"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"harness": "antigravity"`, `"tier": "hard"`, `"effort": null`, `"command": "agy --model gemini-4-neon-high -p <prompt>"`, `"override": null`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("resolve lacks %s:\n%s", want, out.String())
		}
	}
	t.Setenv("HARNESS_TIER_CODEX_HARD", "gpt-next xhigh")
	out.Reset()
	if err := run([]string{"tiers"}, &out, &errOut); err != nil || !strings.Contains(out.String(), "gpt-next xhigh (override)") {
		t.Errorf("tiers with an override: %v\n%s", err, out.String())
	}
	out.Reset()
	if err := run([]string{"resolve", "codex", "hard"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"model": "gpt-next"`, `"effort": "xhigh"`, `"override": "HARNESS_TIER_CODEX_HARD"`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("resolve lacks %s:\n%s", want, out.String())
		}
	}
	t.Setenv("HARNESS_TIER_CODEX_HUGE", "x")
	if err := run([]string{"tiers"}, &out, &errOut); err == nil || !strings.Contains(err.Error(), "HARNESS_TIER_CODEX_HUGE") {
		t.Errorf("tiers with an unknown override: %v", err)
	}
	t.Setenv("HARNESS_TIER_CODEX_HUGE", "")
	var e *exit
	if err := run([]string{"resolve", "codex"}, &out, &errOut); !errors.As(err, &e) || e.code != 2 {
		t.Errorf("resolve with one argument: %v", err)
	}
	if err := run([]string{"check", "--tier", "huge"}, &out, &errOut); !errors.As(err, &e) || e.code != 2 {
		t.Errorf("check with a bad tier: %v", err)
	}
	if err := run([]string{"check", "--harness", "nope"}, &out, &errOut); err == nil {
		t.Error("check with an unknown harness: want an error")
	}
	// The tool check has no built-in manifest: it stops before any provider runs.
	t.Setenv("PATH", t.TempDir())
	if err := run([]string{"check", "--tools"}, &out, &errOut); !errors.As(err, &e) || e.code != 2 || !strings.Contains(e.msg, "--manifest") {
		t.Errorf("check --tools without a manifest: %v", err)
	}
	if err := run([]string{"check", "--tools", "--manifest", filepath.Join(t.TempDir(), "none.json")}, &out, &errOut); err == nil {
		t.Error("check --tools with a missing manifest: want an error")
	}
	out.Reset()
	if err := run([]string{"--help"}, &out, &errOut); err != nil || !strings.Contains(out.String(), "harness check --tools") {
		t.Errorf("help: %v\n%s", err, out.String())
	}
}

func TestFormCheckUsage(t *testing.T) {
	for _, flags := range [][]string{{"--tools"}, {"--manifest", "file"}, {"--tier", "easy,hard"}} {
		var out bytes.Buffer
		if err := run(append([]string{"check", "--forms"}, flags...), &out, &out); err == nil {
			t.Errorf("accepted incompatible flags %q", flags)
		}
	}
}
