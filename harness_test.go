package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

// A tier override in the developer's environment would change the tiers the tests expect.
func init() {
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, TierEnvPrefix) {
			_ = os.Unsetenv(name)
		}
	}
}

// fakeHome points HOME at a temp dir holding a Kimi config, and empties PATH
// so no real CLI is found.
func fakeHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", "")
	t.Setenv(RegistryEnv, "")
	kimi := filepath.Join(home, ".kimi-code")
	write(t, filepath.Join(kimi, "config.toml"), "default_model = \"k\"\ndefault_effort = \"high\"\n")
	write(t, filepath.Join(kimi, "mcp.json"), `{"mcpServers": {"real": {"url": "http://x"}}}`)
	write(t, filepath.Join(kimi, "history"), "h")
	return home
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil { //nolint:gosec // test scripts must be executable
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // a file the test made
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestEmbedded(t *testing.T) {
	r := Embedded()
	if r.Revision == "" || len(r.Harnesses) != 4 {
		t.Fatalf("embedded registry: revision %q, %d harnesses", r.Revision, len(r.Harnesses))
	}
	agy, err := r.Harness(Antigravity)
	if err != nil {
		t.Fatal(err)
	}
	if len(agy.Models) == 0 || agy.Models[0].ID != "gemini-helium-medium" {
		t.Errorf("expected gemini-helium-medium first, got %v", agy.Models)
	}
	for _, id := range []string{Claude, Codex, Kimi, Antigravity} {

		for _, tier := range Tiers {
			res, err := r.Resolve(id, tier)
			if err != nil {
				t.Errorf("%s %s: %v", id, tier, err)
			}
			if _, err := Describe(res); err != nil {
				t.Errorf("describe %s %s: %v", id, tier, err)
			}
		}
	}

}

func TestResolve(t *testing.T) {
	r := Embedded()
	cases := []struct {
		harness, pin string
		want         Resolution
		errPart      string
	}{
		{"claude", "easy", Resolution{"claude", "easy", "claude-haiku-5-5", "", ""}, ""},
		{"claude", "fable", Resolution{"claude", "max", "claude-fable-5-2", "", ""}, ""},
		// Routine model refreshes must not restore Claude 5.6 without an explicit decision (#76).
		{"claude", "medium", Resolution{"claude", "medium", "claude-sonnet-5-5", "", ""}, ""},
		{"claude", "hard", Resolution{"claude", "hard", "claude-opus-5-5", "", ""}, ""},
		{"claude", "claude-sonnet-5-5", Resolution{"claude", "", "claude-sonnet-5-5", "", ""}, ""},
		{"claude", "claude-opus-5-5", Resolution{"claude", "", "claude-opus-5-5", "", ""}, ""},
		{"claude", "claude-sonnet-5-6", Resolution{}, "is not a tier"},
		{"claude", "claude-opus-5-6", Resolution{}, "is not a tier"},
		{"codex", "opus", Resolution{"codex", "hard", "gpt-6.3-astra", "high", ""}, ""},
		{"codex", "gpt-6-luna", Resolution{"codex", "", "gpt-6-luna", "", ""}, ""},
		{"kimi", "medium", Resolution{"kimi", "medium", "", "low", ""}, ""},
		{"agy", "easy", Resolution{"antigravity", "easy", "gemini-helium-low", "", ""}, ""},
		{"agy", "medium", Resolution{"antigravity", "medium", "gemini-4-carbon-medium", "", ""}, ""},
		{"agy", "hard", Resolution{"antigravity", "hard", "gemini-4-neon-high", "", ""}, ""},
		{"agy", "max", Resolution{"antigravity", "max", "gemini-4-neon-xhigh", "", ""}, ""},
		{"agy", "gemini-helium-medium", Resolution{"antigravity", "", "gemini-helium-medium", "", ""}, ""},
		{"agy", "gemini-3.8-flash-medium", Resolution{"antigravity", "", "gemini-3.8-flash-medium", "", ""}, ""},
		{"agy", "gemini-3.8-flash-low", Resolution{"antigravity", "", "gemini-3.8-flash-low", "", ""}, ""},
		{"claude", "gpt-6-luna", Resolution{}, "is not a tier"},
		{"nope", "easy", Resolution{}, "unknown harness"},
	}
	for _, c := range cases {
		got, err := r.Resolve(c.harness, c.pin)
		if c.errPart != "" {
			if err == nil || !strings.Contains(err.Error(), c.errPart) {
				t.Errorf("Resolve(%s, %s): error %v, want %q", c.harness, c.pin, err, c.errPart)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("Resolve(%s, %s) = %+v, %v; want %+v", c.harness, c.pin, got, err, c.want)
		}
	}

	cyclic, err := Parse([]byte(`{"harnesses": [{"id": "x", "tiers": {
		"easy": {"alias_of": "medium"}, "medium": {"alias_of": "easy"}, "hard": {"alias_of": "gone"}, "max": {}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cyclic.Resolve("x", "easy"); err == nil || !strings.Contains(err.Error(), "alias cycle") {
		t.Errorf("cycle: %v", err)
	}
	if _, err := cyclic.Resolve("x", "hard"); err == nil || !strings.Contains(err.Error(), "unknown tier") {
		t.Errorf("dangling alias: %v", err)
	}
	if _, err := Parse([]byte(`{"harnesses": [{"id": "x", "tiers": {"easy": {}}}]}`)); err == nil {
		t.Error("Parse accepted a harness with missing tiers")
	}
}

// The argv shapes are the contract with each CLI.
func TestAgyStderr(t *testing.T) {
	for _, prefix := range []string{"jetski: ", "agy: "} {
		denial := prefix + agyDenialStart + "command" + agyDenialEnd
		named := func(id string) string { return strings.Replace(denial, "command", id, 1) }
		full := denial + " Add an allow-rule under permissions.allow in settings.json (e.g. command(<target>)). Alternatively, re-run with --dangerously-skip-permissions to auto-approve all tools."
		for _, tc := range []struct {
			s    string
			want bool
		}{
			{denial, true},
			{denial + "\r\n", true},
			{full, true},
			{named("read_file"), true},
			{named("read_file") + "\r\n", true},
			{strings.ReplaceAll(full, "command", "read_file"), true},
			{named("a"+strings.Repeat("1", 63)) + agyAdvice, true},
			{named("a" + strings.Repeat("1", 64)), false},
			{named(""), false},
			{named("Read_file"), false},
			{named("1read"), false},
			{named("read-file"), false},
			{named("read file"), false},
			{named(`read_file" x "`), false},
			{"wrapper: " + named("read_file"), false},
			{named("read_file") + " extra", false},
			{"log\n" + full + "\r\nmore", true},
			{"quoted: " + full, false},
			{"x" + full, false},
			{denial + " Add an allow-rule under permissions.allow in settings.jsonx", false},
			{denial + " extra\n", false},
			{denial[:len(denial)-1], false},
		} {
			for i := 0; i <= len(tc.s); i++ {
				var d agyStderr
				_, _ = d.Write([]byte(tc.s[:i]))
				_, _ = d.Write([]byte(tc.s[i:]))
				if d.denied() != tc.want {
					t.Fatalf("split %d: %q", i, tc.s)
				}
			}
		}
		var d agyStderr
		_, _ = d.Write(bytes.Repeat([]byte("x"), 1<<20))
		_, _ = d.Write([]byte(full + "\n"))
		if d.denied() {
			t.Fatal("matched suffix of long line")
		}
		for _, b := range []byte(full) {
			_, _ = d.Write([]byte{b})
		}
		if !d.denied() {
			t.Fatal("missed bytewise diagnostic after long line")
		}
	}
}

func TestCommandArgv(t *testing.T) {
	home := fakeHome(t)
	kimi := filepath.Join(home, ".kimi-code", "bin", "kimi")
	claude := Resolution{Harness: Claude, Model: "m"}
	codex := Resolution{Harness: Codex, Model: "m", Effort: "high"}
	agy := Resolution{Harness: Antigravity, Model: "m"}
	kimiRes := Resolution{Harness: Kimi, Effort: "max"}
	// A yolo run trusts its directory for that run: the directory and, since
	// it is inside a repository, the repository root.
	repo, _ := filepath.EvalSymlinks(t.TempDir())
	dir := filepath.Join(repo, "sub")
	write(t, filepath.Join(repo, ".git", "HEAD"), "")
	write(t, filepath.Join(dir, "f"), "")
	codexTrusted := `projects={"` + dir + `"={trust_level="trusted"}, "` + repo + `"={trust_level="trusted"}}`
	agyTrusted := `{"trustedWorkspaces":["` + dir + `","` + repo + `"]}`
	cases := []struct {
		name string
		res  Resolution
		opts Options
		tui  bool
		want string
	}{
		{"claude one-shot", claude, Options{Prompt: "hi"}, false, "claude|-p|--model|m|hi"},
		{"claude effort yolo extra", Resolution{Harness: Claude, Model: "m", Effort: "low"}, Options{Prompt: "hi", Yolo: true, Extra: []string{"-x"}}, false,
			"claude|-p|--model|m|--effort|low|--dangerously-skip-permissions|-x|hi"},
		{"claude probe", claude, Options{Prompt: "hi", Probe: true}, false,
			"claude|-p|--model|m|--output-format|json|--allowedTools=Bash(printf:*),Bash(shasum:*),Bash(sha1sum:*),Bash(cut:*)|hi"},
		{"claude tui", claude, Options{}, true, "claude|--model|m"},
		{"claude chrome", claude, Options{Prompt: "hi", Chrome: true}, false, "claude|-p|--model|m|--chrome|hi"},
		{"claude tui chrome", claude, Options{Chrome: true}, true, "claude|--model|m|--chrome"},
		{"claude tui prompt", claude, Options{Prompt: "hi", Yolo: true}, true, "claude|--model|m|--dangerously-skip-permissions|hi"},
		{"codex one-shot", codex, Options{Prompt: "hi", Yolo: true, Dir: dir}, false,
			"codex|exec|--skip-git-repo-check|-m|m|-c|model_reasoning_effort=high|-c|" + codexTrusted + "|--dangerously-bypass-approvals-and-sandbox|hi"},
		{"codex tui yolo", codex, Options{Yolo: true, Dir: dir}, true,
			"codex|-m|m|-c|model_reasoning_effort=high|-c|" + codexTrusted + "|--dangerously-bypass-approvals-and-sandbox"},
		{"codex safe", codex, Options{Prompt: "hi", Dir: dir}, false, "codex|exec|--skip-git-repo-check|-m|m|-c|model_reasoning_effort=high|hi"},
		{"codex probe", codex, Options{Prompt: "hi", Probe: true}, false,
			"codex|exec|--skip-git-repo-check|-m|m|-c|model_reasoning_effort=high|--sandbox|read-only|hi"},
		{"codex tui", codex, Options{}, true, "codex|-m|m|-c|model_reasoning_effort=high"},
		{"agy one-shot", agy, Options{Prompt: "hi", Yolo: true, Dir: dir}, false,
			"agy|--model|m|--settings|" + agyTrusted + "|--dangerously-skip-permissions|-p|hi"},
		{"agy tui yolo", agy, Options{Yolo: true, Dir: dir}, true, "agy|--model|m|--settings|" + agyTrusted + "|--dangerously-skip-permissions"},
		{"agy safe", agy, Options{Prompt: "hi", Dir: dir}, false, "agy|--model|m|-p|hi"},
		{"agy probe", agy, Options{Prompt: "hi", Probe: true}, false,
			`agy|--model|m|--settings|{"permissions":{"allow":["command(printf *)"]}}|-p|hi`},
		{"agy tui prompt", agy, Options{Prompt: "hi"}, true, "agy|--model|m|-i|hi"},
		{"agy tui", agy, Options{}, true, "agy|--model|m"},
		{"kimi one-shot", kimiRes, Options{Prompt: "hi", Yolo: true}, false, kimi + "|-p|hi"},
		{"kimi tui yolo", kimiRes, Options{Yolo: true}, true, kimi + "|--auto"},
	}
	for _, c := range cases {
		build := Command
		if c.tui {
			build = TUICommand
		}
		cmd, err := build(c.res, c.opts)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got := strings.Join(cmd.Argv, "|"); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
		if cmd.Dir != c.opts.Dir {
			t.Errorf("%s: Dir = %q, want %q", c.name, cmd.Dir, c.opts.Dir)
		}
		cmd.Cleanup()
	}
}

func TestKimiCommand(t *testing.T) {
	userHome := fakeHome(t)
	t.Setenv("KIMI_CODE_HOME", t.TempDir())
	t.Setenv("KIMI_CODE_TRUST_WORKSPACE", "")
	t.Setenv("KIMI_MCP_STARTUP_WAIT_MS", "")
	envOf := func(c *Cmd, key string) string {
		// Like os/exec, use the last value when the command overrides a variable.
		for _, kv := range slices.Backward(c.Env) {
			if v, ok := strings.CutPrefix(kv, key+"="); ok {
				return v
			}
		}
		return ""
	}

	// One-shot: throwaway home with the effort and only mcp.json carried over.
	c, err := Command(Resolution{Harness: Kimi, Effort: "max"}, Options{Prompt: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	home := envOf(c, "KIMI_CODE_HOME")
	cfg := read(t, filepath.Join(home, "config.toml"))
	if !strings.Contains(string(cfg), `default_effort = "max"`) || !strings.Contains(string(cfg), "default_model") {
		t.Error("missing expected effort or default model in config.toml")
	}
	if _, err := os.Stat(filepath.Join(home, "mcp.json")); err != nil {
		t.Errorf("mcp.json not linked: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "history")); err == nil {
		t.Error("a one-shot home should not share history")
	}
	if envOf(c, "KIMI_MCP_STARTUP_WAIT_MS") == "" {
		t.Error("KIMI_MCP_STARTUP_WAIT_MS not set")
	}
	if envOf(c, "KIMI_CODE_TRUST_WORKSPACE") != "" {
		t.Error("a --safe run must keep Kimi's trust dialog")
	}
	for _, build := range []func(Resolution, Options) (*Cmd, error){Command, TUICommand} {
		yolo, err := build(Resolution{Harness: Kimi}, Options{Prompt: "hi", Yolo: true})
		if err != nil {
			t.Fatal(err)
		}
		if envOf(yolo, "KIMI_CODE_TRUST_WORKSPACE") != "1" {
			t.Error("a yolo run should trust the workspace")
		}
		yolo.Cleanup()
	}
	c.Cleanup()
	c.Cleanup() // twice is fine
	if _, err := os.Stat(home); err == nil {
		t.Error("Cleanup left the throwaway home")
	}

	// TUI: everything is shared, and a first prompt goes through the relay.
	c, err = TUICommand(Resolution{Harness: Kimi, Effort: "low"}, Options{Prompt: "a\r\nb"})
	if err != nil {
		t.Fatal(err)
	}
	if c.FirstPrompt != "a\nb" {
		t.Errorf("FirstPrompt = %q", c.FirstPrompt)
	}
	if _, err := os.Stat(filepath.Join(envOf(c, "KIMI_CODE_HOME"), "history")); err != nil {
		t.Errorf("TUI home should share history: %v", err)
	}
	c.Cleanup()
	if _, err := TUICommand(Resolution{Harness: Kimi}, Options{Prompt: "a\x1bb"}); err == nil {
		t.Error("control characters in a Kimi TUI prompt were accepted")
	}

	// Per-run MCP servers are merged over the user's, in a file of the run's own.
	c, err = Command(Resolution{Harness: Kimi}, Options{Prompt: "hi", MCP: map[string]Server{"hello": {Command: "/x/hello", Env: map[string]string{"T": "1"}}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Cleanup()
	home = envOf(c, "KIMI_CODE_HOME")
	var mcp struct {
		Servers map[string]map[string]any `json:"mcpServers"`
	}
	data := read(t, filepath.Join(home, "mcp.json"))
	if err := json.Unmarshal(data, &mcp); err != nil {
		t.Fatal(err)
	}
	if mcp.Servers["real"]["url"] != "http://x" || mcp.Servers["hello"]["command"] != "/x/hello" {
		t.Error("missing expected servers in merged mcp.json")
	}
	if info, err := os.Lstat(filepath.Join(home, "mcp.json")); err != nil || info.Mode()&os.ModeSymlink != 0 {
		t.Error("merged mcp.json must be a real file, not a link to the user's")
	}
	cfg = read(t, filepath.Join(home, "config.toml"))
	if !strings.Contains(string(cfg), `default_effort = "high"`) {
		t.Error("default effort changed without an override")
	}

	// A system prompt is appended to a copy of the user's AGENTS.md, even with
	// no effort or MCP servers to carry.
	own := filepath.Join(userHome, ".kimi-code", "AGENTS.md")
	write(t, own, "mine")
	for _, build := range []func(Resolution, Options) (*Cmd, error){Command, TUICommand} {
		c, err := build(Resolution{Harness: Kimi}, Options{Prompt: "hi", SystemPrompt: "be brief"})
		if err != nil {
			t.Fatal(err)
		}
		agents := filepath.Join(envOf(c, "KIMI_CODE_HOME"), "AGENTS.md")
		if got := string(read(t, agents)); got != "mine\n\nbe brief" {
			t.Errorf("AGENTS.md = %q", got)
		}
		if info, err := os.Lstat(agents); err != nil || info.Mode()&os.ModeSymlink != 0 {
			t.Error("AGENTS.md must be a real file, not a link to the user's")
		}
		c.Cleanup()
	}
	if got := string(read(t, own)); got != "mine" {
		t.Errorf("the user's AGENTS.md changed: %q", got)
	}
}

func TestKimiHomeCleanupOnInvalidMCP(t *testing.T) {
	home := fakeHome(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	for _, data := range []string{"{", "null"} {
		write(t, filepath.Join(home, ".kimi-code", "mcp.json"), data)
		if _, err := kimiHome("", true, map[string]Server{"hello": {Command: "hello-mcp"}}, ""); err == nil {
			t.Fatalf("expected MCP config %q to fail", data)
		}
	}
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatal("failed setup left a temporary Kimi home")
	}
}

func TestKimiHomeNeedsEffortLine(t *testing.T) {
	home := fakeHome(t)
	write(t, filepath.Join(home, ".kimi-code", "config.toml"), "default_model = \"k\"\n")
	if _, err := Command(Resolution{Harness: Kimi, Effort: "max"}, Options{Prompt: "hi"}); err == nil {
		t.Error("want an error when config.toml has no default_effort line")
	}
}

func TestMCPInjection(t *testing.T) {
	fakeHome(t)
	servers := map[string]Server{
		"hello": {Command: "/x/hello", Args: []string{"a b"}, Env: map[string]string{"T": `q"1`}},
		"web":   {URL: "http://h/mcp", Headers: map[string]string{"A": "b"}},
	}
	c, err := Command(Resolution{Harness: Claude, Model: "m"}, Options{Prompt: "hi", MCP: servers})
	if err != nil {
		t.Fatal(err)
	}
	// --mcp-config takes several values: a flag, not the prompt, must follow it.
	if c.Argv[2] != "--mcp-config" || c.Argv[4] != "--model" {
		t.Fatalf("claude argv = %q", c.Argv)
	}
	var cfg struct {
		Servers map[string]map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(c.Argv[3]), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Servers["hello"]["command"] != "/x/hello" || cfg.Servers["web"]["type"] != "http" {
		t.Errorf("claude mcp config = %s", c.Argv[3])
	}

	want := []string{
		`mcp_servers.hello.command="/x/hello"`, `mcp_servers.hello.args=["a b"]`, `mcp_servers.hello.env={"T" = "q\"1"}`,
		`mcp_servers.web.url="http://h/mcp"`, `mcp_servers.web.http_headers={"A" = "b"}`,
	}
	if got := codexServers(servers); !reflect.DeepEqual(got, want) {
		t.Errorf("codexServers = %q", got)
	}
	got, _ := json.Marshal(acpServers(servers))
	wantACP := `[{"args":["a b"],"command":"/x/hello","env":[{"name":"T","value":"q\"1"}],"name":"hello"},` +
		`{"headers":[{"name":"A","value":"b"}],"name":"web","type":"http","url":"http://h/mcp"}]`
	if string(got) != wantACP {
		t.Errorf("acpServers = %s", got)
	}
	if got, _ := json.Marshal(acpServers(nil)); string(got) != "[]" {
		t.Errorf("acpServers(nil) = %s, want []", got)
	}
	if _, err := Command(Resolution{Harness: Antigravity, Model: "m"}, Options{Prompt: "hi", MCP: servers}); err == nil {
		t.Error("antigravity one-shot should refuse per-run MCP servers")
	}
	if _, err := Command(Resolution{Harness: Codex, Model: "m"}, Options{Chrome: true}); err == nil || !strings.Contains(err.Error(), "local Claude") {
		t.Errorf("chrome on codex: %v", err)
	}
	for _, h := range []string{Codex, Antigravity} {
		if _, err := Command(Resolution{Harness: h, Model: "m"}, Options{Prompt: "hi", SystemPrompt: "be brief"}); err == nil || !strings.Contains(err.Error(), "only over ACP") {
			t.Errorf("system prompt on %s: %v", h, err)
		}
	}
}

// Claude reads the system prompt from a file of the run's own.
func TestClaudeSystemPrompt(t *testing.T) {
	fakeHome(t)
	for _, build := range []func(Resolution, Options) (*Cmd, error){Command, TUICommand} {
		c, err := build(Resolution{Harness: Claude, Model: "m"}, Options{Prompt: "hi", SystemPrompt: "be brief"})
		if err != nil {
			t.Fatal(err)
		}
		i := slices.Index(c.Argv, "--append-system-prompt-file")
		if i < 0 || i+2 >= len(c.Argv) || c.Argv[len(c.Argv)-1] != "hi" {
			t.Fatalf("argv = %q", c.Argv)
		}
		path := c.Argv[i+1]
		if got := string(read(t, path)); got != "be brief" {
			t.Errorf("prompt file = %q", got)
		}
		c.Cleanup()
		if _, err := os.Stat(path); err == nil {
			t.Error("Cleanup left the prompt file")
		}
	}
}

func TestLoadAndRefresh(t *testing.T) {
	home := fakeHome(t)
	cache := filepath.Join(home, "cache")
	opts := LoadOptions{CacheDir: cache}

	_, src, err := Load(opts)
	if err != nil || src.Origin != "embedded" {
		t.Fatalf("Load = %+v, %v; want embedded", src, err)
	}

	// A fake gh serves a registry with one renamed model.
	reg := Embedded()
	reg.Revision = ""
	reg.Harnesses[0].Tiers["easy"] = Tier{Model: "fresh-model"}
	body, _ := json.Marshal(reg)
	content, _ := json.Marshal(map[string]string{"content": encodeLikeGitHub(body), "sha": "0123456789abcdef"})
	bin := filepath.Join(home, "bin")
	write(t, filepath.Join(bin, "contents.json"), string(content))
	write(t, filepath.Join(bin, "gh"), "#!/bin/sh\ncase \"$2\" in\n*commits*) echo '[{\"sha\": \"fedcba9876543210\"}]' ;;\n*) /bin/cat \"${0%/*}/contents.json\" ;;\nesac\n")
	t.Setenv("PATH", bin)

	agents := filepath.Join(home, "agents.json")
	write(t, agents, `{"agents":[{"id":"bot","acp":["fake","private-arg"]}]}`)
	t.Setenv(AgentsEnv, agents)
	r, src, err := Refresh(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if r.Agent("bot") == nil {
		t.Fatal("missing local agent after refresh")
	}
	if data, err := os.ReadFile(src.Path); err != nil || strings.Contains(string(data), "private-arg") {
		t.Fatalf("expected cache without local arguments, read error %v", err)
	}
	t.Setenv(AgentsEnv, "")
	if src.Origin != "cache" || src.Revision != "fedcba987654" || r.Harnesses[0].Tiers["easy"].Model != "fresh-model" {
		t.Errorf("Refresh = %+v", src)
	}
	r, src, err = Load(opts)
	if err != nil || src.Origin != "cache" || src.Revision != "fedcba987654" || r.Harnesses[0].Tiers["easy"].Model != "fresh-model" || r.Agent("bot") != nil {
		t.Errorf("Load after Refresh = %+v, %v", src, err)
	}
	if !strings.Contains(src.String(), "cache") {
		t.Errorf("Source.String() = %q", src)
	}

	// A named file beats the cache.
	file := filepath.Join(home, "mine.json")
	write(t, file, `{"_revision": "mine", "harnesses": [{"id": "x", "tiers": {"easy": {}, "medium": {}, "hard": {}, "max": {}}}]}`)
	t.Setenv(RegistryEnv, file)
	if _, src, err = Load(opts); err != nil || src.Origin != "file" || src.Revision != "mine" {
		t.Errorf("Load with %s = %+v, %v", RegistryEnv, src, err)
	}

	// A failing gh is an error, and leaves the cache alone.
	write(t, filepath.Join(bin, "gh"), "#!/bin/sh\necho 'HTTP 404' >&2\nexit 1\n")
	if _, _, err := Refresh(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Errorf("Refresh with failing gh: %v", err)
	}
}

func TestACPCommand(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	if _, _, err := ACPCommand(Codex); err == nil || !strings.Contains(err.Error(), "missing ACP adapter") {
		t.Errorf("no adapter: %v", err)
	}
	for _, name := range []string{"codex-acp", "codex"} {
		if _, _, err := ACPCommand(Codex); err == nil {
			t.Errorf("served without %s", name)
		}
		if err := os.WriteFile(filepath.Join(bin, name), nil, 0o755); err != nil { //nolint:gosec // a stand-in executable
			t.Fatal(err)
		}
	}
	argv, env, err := ACPCommand(Codex)
	if err != nil || !reflect.DeepEqual(argv, []string{filepath.Join(bin, "codex-acp")}) || !reflect.DeepEqual(env, append([]string{"CODEX_PATH=" + filepath.Join(bin, "codex")}, cliEnv...)) {
		t.Errorf("ACPCommand(codex) = %v, %v, %v", argv, env, err)
	}

	// A Runtime's CLIs beat PATH, and a Runtime without one is an error.
	write(t, filepath.Join(bin, "agy"), "#!/bin/sh\n")
	rt := filepath.Join(t.TempDir(), "bin")
	for _, name := range []string{"codex-acp", "codex", "agy", "claude"} {
		write(t, filepath.Join(rt, name), "#!/bin/sh\n")
	}
	resolvedRT, err := filepath.EvalSymlinks(rt)
	if err != nil {
		t.Fatal(err)
	}
	cli := func(id, want string) {
		t.Helper()
		argv, env, err := acpCommand(id, rt)
		got := ""
		if err == nil && id == Codex {
			got = strings.TrimPrefix(env[0], "CODEX_PATH=")
		} else if err == nil {
			got = argv[0]
		}
		if got != want {
			t.Errorf("acpCommand(%s, runtime) uses %q (%v), want %q", id, got, err, want)
		}
	}
	cli(Codex, filepath.Join(resolvedRT, "codex"))
	cli(Antigravity, filepath.Join(resolvedRT, "agy"))
	c, err := Command(Resolution{Harness: Claude, Model: "m"}, Options{Prompt: "x", Runtime: rt})
	if err != nil || c.Argv[0] != filepath.Join(resolvedRT, "claude") {
		t.Errorf("Command(claude, runtime) = %v, %v", c, err)
	}
	if err := os.Remove(filepath.Join(rt, "codex")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := acpCommand(Codex, rt); err == nil || !strings.Contains(err.Error(), "HARNESS_PATH_CLIS") {
		t.Errorf("runtime without codex: %v", err)
	}
	t.Setenv("HARNESS_PATH_CLIS", "1")
	cli(Codex, filepath.Join(bin, "codex"))
	cli(Antigravity, "agy")
}

// brokenPipe is an agent that stays silent and whose input is already closed.
type brokenPipe struct{ io.WriteCloser }

func (b brokenPipe) Connect(context.Context, string) (io.ReadWriteCloser, error) { return b, nil }
func (brokenPipe) Read([]byte) (int, error)                                      { select {} }

func TestACPExitBeforeFirstWrite(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = reader.Close()
	defer func() { _ = writer.Close() }()
	_, err = ACPPrompt(context.Background(), ACPRequest{Via: brokenPipe{writer}, Harness: "fixture"})
	if !errors.Is(err, syscall.EPIPE) || !strings.Contains(err.Error(), "fixture exited during initialize") {
		t.Fatalf("early adapter exit: %v", err)
	}
}

func TestPicker(t *testing.T) {
	if _, err := (RandomPicker{}).Pick(nil); err == nil {
		t.Error("Pick(nil): want an error")
	}
	if got, _ := (RandomPicker{}).Pick([]string{"only"}); got != "only" {
		t.Errorf("Pick = %q", got)
	}
	home := fakeHome(t)
	write(t, filepath.Join(home, ".kimi-code", "bin", "kimi"), "#!/bin/sh\n")
	if got := Embedded().InstalledIDs(); !reflect.DeepEqual(got, []string{Kimi}) {
		t.Errorf("InstalledIDs = %v", got)
	}
}
func TestRelay(t *testing.T) {
	// A stand-in TUI: shows the composer marker, then reads one line.
	cmd := exec.Command("/bin/sh", "-c", `printf 'booting\n'; sleep 0.2; printf 'context: 3%%\n'; read line; printf 'got<%s>\n' "$line"`)
	ptmx, err := pty.Start(cmd)
	if err != nil {
		t.Fatalf("start prompt relay in a PTY (a sandbox may block terminal access): %v", err)
	}
	defer func() { _ = ptmx.Close() }()
	var out bytes.Buffer
	if err := relay(ptmx, &out, "hello there", 10*time.Second, func() { _ = cmd.Process.Kill() }); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if !strings.Contains(out.String(), "got<\x1b[200~hello there\x1b[201~>") {
		t.Errorf("the prompt was not submitted: %q", out.String())
	}

	// No composer: the relay gives up and kills the TUI.
	cmd = exec.Command("/bin/sh", "-c", "sleep 30")
	ptmx2, err := pty.Start(cmd)
	if err != nil {
		t.Fatalf("start relay timeout test in a PTY (a sandbox may block terminal access): %v", err)
	}
	defer func() { _ = ptmx2.Close() }()
	err = relay(ptmx2, &out, "x", 200*time.Millisecond, func() { _ = cmd.Process.Kill() })
	_ = cmd.Wait()
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("relay without a composer: %v", err)
	}
}

func TestCodexStderr(t *testing.T) {
	for _, s := range []string{codexNotice, codexNotice + "error\n" + codexNotice, "other\n" + codexNotice, codexNotice[:25], codexNotice[:25] + "else\n"} {
		for i := 0; i <= len(s); i++ {
			var out bytes.Buffer
			d := codexStderr{dst: &out}
			for _, p := range []string{s[:i], s[i:]} {
				if n, err := d.Write([]byte(p)); n != len(p) || err != nil {
					t.Fatalf("write %q: %d, %v", p, n, err)
				}
			}
			if err := d.flush(); err != nil || out.String() != strings.TrimPrefix(s, codexNotice) {
				t.Fatalf("split %d of %q: %q, %v", i, s, out.String(), err)
			}
		}
	}
}

func TestRun(t *testing.T) {
	prepared := &Cmd{Argv: []string{"/bin/sh", "-c", "read -r s && test \"$s\" = provided"}, codexPrompt: true}
	obs := LaunchObserver{Prepare: func(cmd *exec.Cmd) { cmd.Stdin = strings.NewReader("provided\n") }}
	if code, err := RunObserved(prepared, false, obs); code != 0 || err != nil {
		t.Fatalf("prepared stdin: %d %v", code, err)
	}
	cleaned := false
	c := &Cmd{Argv: []string{"/bin/sh", "-c", "exit 7"}, Env: os.Environ(), cleanup: func() { cleaned = true }}
	code, err := Run(c, false)
	if code != 7 || err != nil || !cleaned {
		t.Errorf("Run = %d, %v, cleaned %v", code, err, cleaned)
	}
	if code, _ := Run(&Cmd{Argv: []string{"/bin/sh", "-c", "kill -TERM $$"}, Env: os.Environ()}, false); code != 143 {
		t.Errorf("signalled child: exit %d, want 143", code)
	}
	// SIGTERM to the harness ends a child that ignores it, and still cleans up.
	cleaned = false
	c = &Cmd{Argv: []string{"/bin/sh", "-c", "trap '' TERM; exec sleep 30"}, Env: os.Environ(), cleanup: func() { cleaned = true }}
	time.AfterFunc(300*time.Millisecond, func() { _ = syscall.Kill(os.Getpid(), syscall.SIGTERM) })
	start := time.Now()
	if code, _ := Run(c, true); code != 143 || !cleaned || time.Since(start) > 10*time.Second {
		t.Errorf("SIGTERM during a TUI run: exit %d, cleaned %v, after %s", code, cleaned, time.Since(start))
	}
	if _, err := Run(&Cmd{Argv: []string{"/no/such/binary"}}, false); err == nil {
		t.Error("missing binary: want an error")
	}
}

func TestAgents(t *testing.T) {
	file := filepath.Join(t.TempDir(), "agents.json")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(AgentsEnv, file)
	t.Setenv(RegistryEnv, "")
	write(`{"agents":[{"id":"bot","acp":["sh","-c","true"]}]}`)
	reg, _, err := Load(LoadOptions{CacheDir: t.TempDir()})
	if err != nil || reg.Agent("bot") == nil || len(reg.Harnesses) != len(Embedded().Harnesses) {
		t.Fatalf("Load = %+v, %v", reg, err)
	}
	if argv, _, err := ACPCommand("bot"); err != nil || len(argv) != 3 || !filepath.IsAbs(argv[0]) {
		t.Fatalf("ACPCommand = %q, %v", argv, err)
	}
	for _, bad := range []string{`{"agents":[{"id":"claude","acp":["x"]}]}`, `{"agents":[{"id":"agy","acp":["x"]}]}`, `{"agents":[{"id":"bot"}]}`, `{"agents":[{"id":"b","acp":["x"]},{"id":"b","acp":["x"]}]}`} {
		write(bad)
		if _, _, err := Load(LoadOptions{CacheDir: t.TempDir()}); err == nil {
			t.Errorf("Load accepted %s", bad)
		}
	}
}

func TestTierOverride(t *testing.T) {
	fakeHome(t)
	t.Setenv("HARNESS_TIER_CODEX_HARD", "gpt-next xhigh")
	t.Setenv("HARNESS_TIER_CLAUDE_EASY", "claude-next")
	t.Setenv("HARNESS_TIER_KIMI_EASY", "max")
	t.Setenv("HARNESS_TIER_KIMI_HARD", "low")
	opts := LoadOptions{CacheDir: t.TempDir()}
	reg, _, err := Load(opts)
	if err != nil {
		t.Fatal(err)
	}
	resolve := func(h, pin string) Resolution {
		t.Helper()
		res, err := reg.Resolve(h, pin)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if got, want := resolve("codex", "hard"), (Resolution{"codex", "hard", "gpt-next", "xhigh", "HARNESS_TIER_CODEX_HARD"}); got != want {
		t.Errorf("codex hard = %+v, want %+v", got, want)
	}
	if got := resolve("claude", "easy"); got.Model != "claude-next" || got.Effort != "" || got.Override != "HARNESS_TIER_CLAUDE_EASY" {
		t.Errorf("claude easy = %+v", got)
	}
	if got, want := resolve("kimi", "medium"), (Resolution{"kimi", "medium", "", "max", "HARNESS_TIER_KIMI_EASY"}); got != want {
		t.Errorf("kimi medium (alias of easy) = %+v, want %+v", got, want)
	}
	if got := resolve("codex", "easy"); got.Override != "" {
		t.Errorf("codex easy = %+v, want no override", got)
	}
	if res, err := Embedded().Resolve("codex", "hard"); err != nil || res.Model == "gpt-next" {
		t.Errorf("Embedded() saw the override: %+v %v", res, err)
	}

	t.Setenv("HARNESS_TIER_KIMI_MEDIUM", "high")
	if reg, _, err = Load(opts); err != nil {
		t.Fatal(err)
	}
	if got, want := resolve("kimi", "medium"), (Resolution{"kimi", "medium", "", "high", "HARNESS_TIER_KIMI_MEDIUM"}); got != want {
		t.Errorf("kimi medium = %+v, want %+v", got, want)
	}
	if h, err := reg.Harness("kimi"); err != nil || h.Tiers["medium"].AliasOf != "" {
		t.Errorf("an overridden alias tier keeps its alias: %v", err)
	}

	for name, value := range map[string]string{
		"HARNESS_TIER_KIMI_HARD":        "k3 max",
		"HARNESS_TIER_CODEX_HARD":       "a b c",
		"HARNESS_TIER_ANTIGRAVITY_EASY": "m low",
		"HARNESS_TIER_CLAUD_EASY":       "x",
		"HARNESS_TIER_CODEX_OPUS":       "x",
		"HARNESS_TIER_AGY_EASY":         "x",
	} {
		t.Setenv(name, value)
		if _, _, err := Load(opts); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s=%q: %v", name, value, err)
		}
		t.Setenv(name, "")
	}
	t.Setenv("HARNESS_TIER_CODEX_HARD", "gpt-next xhigh")

	agents := filepath.Join(t.TempDir(), "agents.json")
	write(t, agents, `{"agents":[{"id":"bot","acp":["x"]}]}`)
	t.Setenv(AgentsEnv, agents)
	t.Setenv("HARNESS_TIER_BOT_EASY", "x")
	if _, _, err := Load(opts); err == nil || !strings.Contains(err.Error(), "HARNESS_TIER_BOT_EASY") {
		t.Errorf("an agent tier override: %v", err)
	}
	t.Setenv("HARNESS_TIER_BOT_EASY", "")

	t.Setenv("HARNESS_TIER_CODEX_HARD", "   ")
	if reg, _, err = Load(opts); err != nil {
		t.Fatal(err)
	}
	if got := resolve("codex", "hard"); got.Override != "" {
		t.Errorf("a blank override applied: %+v", got)
	}
}

func TestEmbeddedOverrideTiers(t *testing.T) {
	t.Setenv(RegistryEnv, filepath.Join(t.TempDir(), "missing.json"))
	t.Setenv("HARNESS_TIER_CODEX_HARD", "gpt-next xhigh")
	r := Embedded()
	if err := r.OverrideTiers(); err != nil {
		t.Fatal(err)
	}
	want := Resolution{"codex", "hard", "gpt-next", "xhigh", "HARNESS_TIER_CODEX_HARD"}
	if got, err := r.Resolve("codex", "hard"); err != nil || got != want {
		t.Errorf("codex hard = %+v %v, want %+v", got, err, want)
	}

	t.Setenv("HARNESS_TIER_CODEX_HARD", "a b c")
	if err := Embedded().OverrideTiers(); err == nil || !strings.Contains(err.Error(), "HARNESS_TIER_CODEX_HARD") {
		t.Errorf("malformed override: %v", err)
	}
}

func TestLocalWrapKeepsRuntime(t *testing.T) {
	rt, pathDir := t.TempDir(), t.TempDir()
	for _, f := range []string{filepath.Join(rt, "claude-agent-acp"), filepath.Join(rt, "claude"), filepath.Join(pathDir, "claude")} {
		if err := os.WriteFile(f, nil, 0o755); err != nil { //nolint:gosec // an executable stub
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", pathDir)
	resolved, err := filepath.EvalSymlinks(rt)
	if err != nil {
		t.Fatal(err)
	}
	stop := errors.New("stop")
	var seen *exec.Cmd
	_, err = Local{Runtime: rt, Wrap: func(cmd *exec.Cmd) error { seen = cmd; return stop }}.Connect(t.Context(), Claude)
	if !errors.Is(err, stop) || seen == nil {
		t.Fatalf("Connect = %v, wrapped %v", err, seen)
	}
	if want := filepath.Join(resolved, "claude-agent-acp"); seen.Args[0] != want {
		t.Errorf("argv = %q, want %q", seen.Args, want)
	}
	if want := "CLAUDE_CODE_EXECUTABLE=" + filepath.Join(resolved, "claude"); !slices.Contains(seen.Env, want) {
		t.Errorf("env lacks %s", want)
	}
}

func TestExpiredBeforeStart(t *testing.T) {
	c := &Cmd{Argv: []string{"/usr/bin/false"}}
	code, err := RunObserved(c, false, LaunchObserver{Deadline: time.Now().Add(15 * time.Millisecond), BeforeStart: func(*exec.Cmd) error { time.Sleep(25 * time.Millisecond); return nil }})
	if code != 124 || err != nil {
		t.Fatalf("expired launch got %d, %v", code, err)
	}
}
