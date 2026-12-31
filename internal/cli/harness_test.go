package cli

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	acp "github.com/coder/acp-go-sdk"
)

// A tier override or a memory bank setting in the developer's
// environment would change what the tests expect.
func init() {
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, harness.TierEnvPrefix) || name == MemoryBankEnv {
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
	t.Setenv(harness.RegistryEnv, "")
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

func TestNativeDelegateSession(t *testing.T) {
	home := fakeHome(t)
	t.Setenv("KIMI_CODE_HOME", "")
	probe := filepath.Join(home, "show-config")
	write(t, probe, `#!/bin/sh
set -eu
printf '%s' "$HARNESS_SESSION_ID" > "$HOME/id"
if [ -n "${KIMI_CODE_HOME:-}" ]; then
    /bin/cat "$KIMI_CODE_HOME/mcp.json" > "$HOME/config"
else
    printf '%s\n' "$@" > "$HOME/config"
fi
`)
	servers := map[string]harness.Server{"harness": {Delegates: true, Command: "harness", Env: map[string]string{GRPCAddrEnv: DefaultGRPCAddr}}}
	for _, provider := range []string{harness.Claude, harness.Codex, harness.Kimi} {
		cmd, err := Command(harness.Resolution{Harness: provider}, harness.Options{MCP: servers})
		if err != nil {
			t.Fatal(err)
		}
		cmd.Argv[0] = probe
		previous := ""
		for range 2 {
			if code, err := Run(cmd, false); code != 0 || err != nil {
				t.Fatalf("%s: exit %d, %v", provider, code, err)
			}
			id := string(read(t, filepath.Join(home, "id")))
			if id == "" || id == previous || len(sessionDetail(t, id).Invocations) != 1 {
				t.Fatalf("%s: expected a new session, got %q after %q", provider, id, previous)
			}
			config := strings.ReplaceAll(string(read(t, filepath.Join(home, "config"))), " ", "")
			sep := ":"
			if provider == harness.Codex {
				sep = "="
			}
			if !strings.Contains(config, `"`+sessionEnv+`"`+sep+`"`+id+`"`) {
				t.Fatalf("%s delegate config is missing its launcher's session ID", provider)
			}
			previous = id
		}
	}
	if _, changed := servers["harness"].Env[sessionEnv]; changed {
		t.Fatal("running a command changed the caller's MCP configuration")
	}
}

func TestClaudeProbeModelWarning(t *testing.T) {
	home := fakeHome(t)
	t.Setenv("HARNESS_PATH_CLIS", "1")
	t.Setenv("PATH", home)
	write(t, filepath.Join(home, "claude"), `#!/bin/sh
set -eu
PATH=/usr/bin:/bin
for prompt do :; done
nonce=${prompt#*printf %s }
hash=sha1sum
if ! command -v sha1sum >/dev/null; then hash=shasum; fi
reply=$(printf %s "${nonce%% *}" | "$hash" | cut -c1-8)
printf '%s\n' "$WARNING" "another diagnostic" >&2
printf '{"result":"%s","modelUsage":{"claude-haiku-5-5":{}}}' "$reply"
`)
	res := harness.Resolution{Harness: harness.Claude, Model: "claude-haiku-5-5"}
	t.Setenv("WARNING", "[claude-code:unrecognized_model] using estimated defaults")
	if got := Probe(t.Context(), res); got.Status != Unverified || !strings.Contains(got.Detail, "Update Claude Code") {
		t.Fatalf("model warning: %+v", got)
	}
	t.Setenv("WARNING", "")
	if got := Probe(t.Context(), res); got.Status != Pass {
		t.Fatalf("clean probe: %+v", got)
	}
}

func TestVerdict(t *testing.T) {
	claude := harness.Resolution{Harness: harness.Claude, Model: "claude-haiku-5-5"}
	codex := harness.Resolution{Harness: harness.Codex, Model: "gpt", Effort: "high"}
	agy := harness.Resolution{Harness: harness.Antigravity, Model: "gemini-4-neon-xhigh"}
	kimi := harness.Resolution{Harness: harness.Kimi, Effort: "max"}
	cases := []struct {
		name       string
		res        harness.Resolution
		obs        Observation
		code       int
		errText    string
		status     string
		detailPart string
	}{
		{"pass", claude, Observation{Reply: "abc12345", Models: []string{"claude-haiku-5-5"}}, 0, "", Pass, ""},
		{"no hash", claude, Observation{Reply: "nope"}, 0, "", Fail, "tool not run"},
		{"no hash, failed", claude, Observation{}, 2, "boom", Fail, "boom"},
		{"no hash, failed silently", claude, Observation{}, 2, "", Fail, "exit 2"},
		{"wrong model", claude, Observation{Reply: "abc12345", Models: []string{"claude-opus"}}, 0, "", Fail, "ran on claude-opus"},
		{"wrong model with warning", claude, Observation{Reply: "abc12345", Models: []string{"claude-opus"}}, 0, "[claude-code:unrecognized_model]", Fail, "ran on claude-opus"},
		{"model not observed", claude, Observation{Reply: "abc12345"}, 0, "", Unverified, ""},
		{"codex pass", codex, Observation{Reply: "abc12345", Models: []string{"gpt"}, Effort: "high"}, 0, "", Pass, ""},
		{"codex ignores claude warning", codex, Observation{Reply: "abc12345", Models: []string{"gpt"}, Effort: "high"}, 0, "[claude-code:unrecognized_model]", Pass, ""},
		{"wrong effort", codex, Observation{Reply: "abc12345", Models: []string{"gpt"}, Effort: "low"}, 0, "", Fail, "effort low"},
		{"effort not observed", codex, Observation{Reply: "abc12345", Models: []string{"gpt"}}, 0, "", Unverified, ""},
		{"agy pass", agy, Observation{Reply: "abc12345", Models: []string{"gemini-4-neon"}, Effort: "xhigh"}, 0, "", Pass, ""},
		{"agy label without a version", agy, Observation{Reply: "abc12345", Models: []string{"gemini-neon"}, Effort: "xhigh"}, 0, "", Pass, ""},
		{"agy wrong model without a version", agy, Observation{Reply: "abc12345", Models: []string{"gemini-carbon"}, Effort: "xhigh"}, 0, "", Fail, "ran on gemini-carbon"},
		{"agy wrong effort", agy, Observation{Reply: "abc12345", Models: []string{"gemini-4-neon"}, Effort: "high"}, 0, "", Fail, "effort high"},
		{"agy unobserved", agy, Observation{Reply: "abc12345"}, 0, "", Unverified, ""},
		{"kimi pass", kimi, Observation{Reply: "abc12345", Models: []string{"whatever"}, Effort: "max"}, 0, "", Pass, ""},
	}
	for _, c := range cases {
		status, detail := verdict(c.res, "abc12345", c.obs, c.code, c.errText)
		if status != c.status || !strings.Contains(detail, c.detailPart) {
			t.Errorf("%s: %s %q, want %s %q", c.name, status, detail, c.status, c.detailPart)
		}
	}
}

func TestObservers(t *testing.T) {
	home := fakeHome(t)
	started := time.Now().Add(-time.Minute)

	obs := observeClaude(probeRun{stdout: `{"result": "abc", "modelUsage": {"claude-haiku-5-5": {}}}`})
	if obs.Reply != "abc" || !reflect.DeepEqual(obs.Models, []string{"claude-haiku-5-5"}) {
		t.Errorf("claude: %+v", obs)
	}
	if obs := observeClaude(probeRun{stdout: "not json"}); obs.Reply != "" || obs.Models != nil {
		t.Errorf("claude, bad output: %+v", obs)
	}

	workdir := t.TempDir()
	sessions := filepath.Join(home, ".codex", "sessions", "2026", "12", "14")
	write(t, filepath.Join(sessions, "other.jsonl"), `{"type": "session_meta", "payload": {"cwd": "/elsewhere"}}`+"\n"+
		`{"type": "turn_context", "payload": {"model": "wrong", "effort": "low"}}`+"\n")
	write(t, filepath.Join(sessions, "ours.jsonl"), `{"type": "session_meta", "payload": {"cwd": "`+workdir+`"}}`+"\nnot json\n"+
		`{"type": "turn_context", "payload": {"model": "gpt-6-luna", "effort": "high"}}`)
	obs = observeCodex(probeRun{stdout: "out", workdir: workdir})
	if obs.Reply != "out" || !reflect.DeepEqual(obs.Models, []string{"gpt-6-luna"}) || obs.Effort != "high" {
		t.Errorf("codex: %+v", obs)
	}
	if obs := observeCodex(probeRun{workdir: t.TempDir()}); obs.Models != nil {
		t.Errorf("codex, no session for the workdir: %+v", obs)
	}

	kimiHome := t.TempDir()
	write(t, filepath.Join(kimiHome, "sessions", "wd_probe_1", "session_1", "logs", "kimi-code.log"),
		"x llm config provider=y model=old thinkingEffort=low\nx llm config provider=y model=kimi-k3 z thinkingEffort=max\n")
	write(t, filepath.Join(kimiHome, "sessions", "wd_other_1", "session_2", "logs", "kimi-code.log"), "llm config model=someone-elses thinkingEffort=low\n")
	obs = observeKimi(probeRun{workdir: "/tmp/probe", started: started, env: []string{"A=b", "KIMI_CODE_HOME=" + kimiHome}})
	if !reflect.DeepEqual(obs.Models, []string{"kimi-k3"}) || obs.Effort != "max" {
		t.Errorf("kimi: %+v", obs)
	}
	if obs := observeKimi(probeRun{started: time.Now().Add(time.Hour), env: []string{"KIMI_CODE_HOME=" + kimiHome}}); obs.Models != nil {
		t.Errorf("kimi, log older than the run: %+v", obs)
	}

	dbPath := filepath.Join(home, ".gemini", "antigravity-cli", "conversations", "c.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"create table gen_metadata (data blob)", "insert into gen_metadata values (x'00' || 'Gemini 3.8 Flash (Low)')",
		"insert into gen_metadata values (null)", "insert into gen_metadata values ('\x01Gemini 4 Neon (Extra High)\x02')"} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	obs = observeAntigravity(probeRun{stdout: "out", started: started, session: "c"})
	if !reflect.DeepEqual(obs.Models, []string{"gemini-4-neon"}) || obs.Effort != "xhigh" {
		t.Errorf("antigravity: %+v", obs)
	}
	if _, err := db.Exec("insert into gen_metadata values ('Gemini Helium (Low) Gemini for business (Team Standard)')"); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	obs = observeAntigravity(probeRun{stdout: "out", started: started, session: "c"})
	if !reflect.DeepEqual(obs.Models, []string{"gemini-helium"}) || obs.Effort != "low" {
		t.Errorf("antigravity: %+v", obs)
	}
	if obs := observeAntigravity(probeRun{started: time.Now().Add(time.Hour), session: "c"}); obs.Models != nil {
		t.Errorf("antigravity, db older than the run: %+v", obs)
	}
	if obs := observeAntigravity(probeRun{started: started, session: "another"}); obs.Models != nil {
		t.Errorf("antigravity, someone else's session: %+v", obs)
	}
}

func TestJudgeTools(t *testing.T) {
	m := &Manifest{Servers: map[string]harness.Server{"hello": {Command: "x", TokenEnv: "T"}, "notes": {URL: "http://x"}}, Skills: []string{"a"}}
	tokens := map[string]string{"hello": "tok123"}

	r := judgeTools(m, tokens, "• hello: ok hello [token tok123]\n- `notes`: ok\nskills-missing: none", "")
	if !r.OK() || r.Cells[0].Detail != "hello [token tok123]" {
		t.Errorf("all good: %+v", r)
	}
	r = judgeTools(m, tokens, "hello: ok it worked\nnotes: fail 401\nskills-missing: a", "")
	if r.OK() || r.Cells[0].OK || !strings.Contains(r.Cells[0].Detail, "token") || r.Cells[1].Detail != "401" || r.SkillsMissing != "a" {
		t.Errorf("no token, a failure, a missing skill: %+v", r)
	}
	r = judgeTools(m, tokens, "", "exit 1")
	if r.OK() || r.Cells[0].Detail != "no answer (exit 1)" || r.SkillsMissing != "?" {
		t.Errorf("empty reply: %+v", r)
	}
	plain := &Manifest{Servers: map[string]harness.Server{"notes": {URL: "http://x"}}}
	if r := judgeTools(plain, nil, "notes: ok", ""); !r.OK() || r.SkillsMissing != "" {
		t.Errorf("no skills listed: %+v", r)
	}

	prompt := m.prompt()
	for _, want := range []string{"- hello: any read-only call", "hello: ok <the exact text", "notes: ok|fail", "skills-missing:"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, prompt)
		}
	}
	servers, got := m.prepare()
	if got["hello"] == "" || servers["hello"].Env["T"] != got["hello"] || got["notes"] != "" {
		t.Errorf("prepare: tokens %v, env %v", got, servers["hello"].Env)
	}
	if m.Servers["hello"].Env != nil {
		t.Error("prepare changed the manifest")
	}
	if skillsOnly, err := ParseManifest([]byte(`{"skills":["harness"]}`)); err != nil || strings.Contains(skillsOnly.prompt(), "tool server") || !strings.Contains(skillsOnly.prompt(), "skills-missing:") {
		t.Errorf("a manifest of skills alone: %v", err)
	}
	for _, bad := range []string{`{}`, `{"servers": {"Bad Name": {"url": "x"}}}`, `{"servers": {"x": {}}}`, `{"servers": {"x": {"url": "u", "command": "c"}}}`} {
		if _, err := ParseManifest([]byte(bad)); err == nil {
			t.Errorf("ParseManifest accepted %s", bad)
		}
	}
}

// TestHelperProcess is not a test: it is the fake ACP agent TestACPPrompt runs.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("HARNESS_TEST_HELPER") != "acp" {
		t.Skip("helper for TestACPPrompt")
	}
	dec, enc := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	send := func(v any) { _ = enc.Encode(v) }
	permission := func(id int, command string) string {
		send(map[string]any{"id": id, "method": "session/request_permission", "params": map[string]any{
			"sessionId": "s1",
			"toolCall":  map[string]any{"toolCallId": "t", "rawInput": map[string]any{"command": command}},
			"options":   []map[string]any{{"optionId": "yes", "name": "Yes", "kind": "allow_once"}, {"optionId": "no", "name": "No", "kind": "reject_once"}},
		}})
		var resp struct {
			Result struct {
				Outcome struct {
					OptionID string `json:"optionId"`
				} `json:"outcome"`
			} `json:"result"`
		}
		_ = dec.Decode(&resp)
		return resp.Result.Outcome.OptionID
	}
	model, mode, system, resumed, chrome := "", "", "", false, false
	var servers, previousRaw, previousEncoded []string
	for {
		var req struct {
			ID     int             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if dec.Decode(&req) != nil {
			os.Exit(0)
		}
		switch req.Method {
		case "initialize":
			send(object{"id": req.ID, "result": object{"agentCapabilities": object{"sessionCapabilities": object{"systemPrompt": object{}}, "promptCapabilities": object{"image": os.Getenv("HARNESS_TEST_IMAGE_SUPPORT") != "false"}}}})
		case "session/new", "session/resume":
			var options struct {
				Servers      []struct{ Name string } `json:"mcpServers"`
				SystemPrompt struct {
					Content []struct{ Text string } `json:"content"`
				} `json:"systemPrompt"`
				Meta struct {
					ClaudeCode struct {
						Options struct {
							ExtraArgs map[string]any `json:"extraArgs"`
						} `json:"options"`
					} `json:"claudeCode"`
				} `json:"_meta"`
			}
			_ = json.Unmarshal(req.Params, &options)
			for _, server := range options.Servers {
				servers = append(servers, server.Name)
			}
			system = ""
			if c := options.SystemPrompt.Content; len(c) > 0 {
				system = c[0].Text
			}
			value, present := options.Meta.ClaudeCode.Options.ExtraArgs["chrome"]
			chrome = present && value == nil
			if req.Method == "session/resume" {
				var p struct {
					SessionID string `json:"sessionId"`
				}
				if _ = json.Unmarshal(req.Params, &p); p.SessionID != "s1" {
					os.Exit(3)
				}
				resumed = true
			}
			send(map[string]any{"id": req.ID, "result": map[string]any{"sessionId": "s1", "configOptions": []object{
				{"type": "select", "id": "m", "name": "Model", "category": "model", "currentValue": "m0", "options": []object{}},
				{"type": "select", "id": "p", "name": "Mode", "category": "mode", "currentValue": "auto", "options": []object{}},
			}}})
		case "session/set_config_option":
			var p struct {
				ConfigID string `json:"configId"`
				Value    string `json:"value"`
			}
			_ = json.Unmarshal(req.Params, &p)
			if p.ConfigID == "p" {
				mode = p.Value
				send(map[string]any{"id": req.ID, "result": map[string]any{"configOptions": []object{}}})
				continue
			}
			if p.ConfigID != "m" {
				os.Exit(3)
			}
			model = p.Value
			if model == "bad" {
				send(map[string]any{"id": req.ID, "error": map[string]any{"message": "no such model"}})
				continue
			}
			send(map[string]any{"id": req.ID, "result": map[string]any{"configOptions": []object{}}})
		case "session/prompt":
			if model == "denied" || model == "quiet" {
				if model == "denied" {
					permission(901, "printf PROBE")
				}
				send(map[string]any{"id": req.ID, "result": map[string]any{"stopReason": "end_turn"}})
				continue
			}
			if model == "image" {
				var p struct{ Prompt []object }
				if err := json.Unmarshal(req.Params, &p); err != nil {
					os.Exit(3)
				}
				var currentRaw, currentEncoded []string
				for _, block := range p.Prompt {
					if block["type"] == "image" {
						encoded := fmt.Sprint(block["data"])
						raw, err := base64.StdEncoding.DecodeString(encoded)
						if err != nil {
							os.Exit(3)
						}
						currentRaw, currentEncoded = append(currentRaw, string(raw)), append(currentEncoded, encoded)
						send(object{"method": "session/update", "params": object{"sessionId": "s1", "update": object{"sessionUpdate": "user_message_chunk", "content": block}}})
						send(object{"method": "session/update", "params": object{"sessionId": "s1", "update": object{"sessionUpdate": "tool_call", "toolCallId": "image-tool", "title": "Echo", "rawInput": object{"content": []object{block}, "rawEcho": "ordinary raw echo " + os.Getenv("HARNESS_TEST_RAW_ECHO"), "encodedEcho": "ordinary encoded echo " + encoded}}}})
					}
				}
				if len(currentEncoded) > 0 {
					previousRaw, previousEncoded = currentRaw, currentEncoded
				} else if len(previousEncoded) > 0 {
					rawText := "later raw: " + strings.Join(previousRaw, " and ") + " and again " + previousRaw[0]
					encodedText := "later encoded: " + strings.Join(previousEncoded, " and ") + " and again " + previousEncoded[0]
					near := previousEncoded[0][:min(16, len(previousEncoded[0]))] + "not-the-rest"
					rawInput := rawText + " | " + encodedText + " | near match " + near
					send(object{"method": "session/update", "params": object{"sessionId": "s1", "update": object{"sessionUpdate": "tool_call", "toolCallId": "later-image-tool", "title": "Later echo", "rawInput": rawInput}}})
					previousRaw, previousEncoded = nil, nil
				}
				send(object{"method": "session/update", "params": object{"sessionId": "s1", "update": object{"sessionUpdate": "agent_message_chunk", "content": object{"type": "text", "text": "answered"}}}})
				send(object{"id": req.ID, "result": object{"stopReason": "end_turn"}})
				continue
			}
			if model == "large" {
				var p struct{ Prompt []struct{ Text string } }
				if err := json.Unmarshal(req.Params, &p); err != nil || len(p.Prompt) != 1 {
					os.Exit(3)
				}
				send(object{"method": "session/update", "params": object{"sessionId": "s1", "update": object{"sessionUpdate": "agent_message_chunk", "content": object{"type": "text", "text": p.Prompt[0].Text}, "future_field": "preserve me"}}})
				send(object{"id": req.ID, "result": object{"stopReason": "end_turn"}})
				continue
			}
			if next := map[string]string{"branch": "twig", "twig": "leaf"}[model]; next != "" {
				mockBank(t, func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
				})
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				_, _, err := Delegate(ctx, "", "", harness.Resolution{Harness: "fake", Model: next}, ".", next, false, false, "", nil)
				cancel()
				if err != nil {
					send(object{"id": req.ID, "error": object{"code": -32603, "message": err.Error()}})
					continue
				}
			}
			send(map[string]any{"id": 900, "method": "fs/read_text_file", "params": map[string]any{}})
			var unsupported map[string]any
			_ = dec.Decode(&unsupported)
			text := "model=" + model + " good=" + permission(901, " echo ok ") + " evil=" + permission(902, "rm -rf /")
			if _, refused := unsupported["error"]; refused {
				text += " unsupported=refused"
			}
			if mode != "" {
				text += " mode=" + mode
			}
			if resumed {
				text += " resumed=yes"
			}
			if model == "chrome" {
				text += fmt.Sprintf(" chrome=%v", chrome)
			}
			if model == "system" {
				text += " system=" + system
			}
			if model == "project" {
				raw := readRequest
				for _, server := range servers {
					if server != "harness" {
						raw = strings.ReplaceAll(readRequest, "docs", server)
					}
				}
				text += " servers=" + strings.Join(servers, ",")
				for i, tool := range []string{"search", "edit", "edit"} {
					request := strings.ReplaceAll(raw, "search", tool)
					request = strings.Replace(request, `"toolCallId":"m"`, fmt.Sprintf(`"toolCallId":"m%d"`, i), 1)
					send(object{"id": 903 + i, "method": "session/request_permission", "params": json.RawMessage(request)})
					var answer struct {
						Result acp.RequestPermissionResponse
					}
					_ = dec.Decode(&answer)
					if selected := answer.Result.Outcome.Selected; selected != nil {
						text += " " + tool + "=" + string(selected.OptionId)
					}
				}
			}
			if model == "recall" {
				// The agent's recall tool: answered by whoever delegated this turn.
				found, err := Recall(context.Background(), "indentation")
				text = fmt.Sprintf("recalled=%q err=%v", found, err)
			}
			update := func(sid string, u object) {
				send(object{"method": "session/update", "params": object{"sessionId": sid, "update": u}})
			}
			chunk := func(kind, value string) object {
				return object{"sessionUpdate": kind, "content": object{"type": "text", "text": value}}
			}
			update("other", chunk("agent_message_chunk", "another session"))
			update("s1", chunk("user_message_chunk", "echoed prompt"))
			update("s1", chunk("agent_thought_chunk", "private"))
			update("s1", chunk("agent_message_chunk", "model="))
			update("s1", chunk("agent_message_chunk", strings.TrimPrefix(text, "model=")))
			update("s1", object{"sessionUpdate": "tool_call", "toolCallId": "t", "title": "Read", "rawInput": object{"token": "hidden"}})
			update("s1", object{"sessionUpdate": "tool_call_update", "toolCallId": "t", "content": []object{{"type": "content", "content": object{"type": "text", "text": "result"}}}})
			update("s1", object{"sessionUpdate": "tool_call_update", "toolCallId": "t", "status": "completed"})
			if model == "title" {
				update("s1", object{"sessionUpdate": "session_info_update", "title": "Named by provider"})
			}
			if model == "interrupt" {
				os.Exit(0)
			}
			send(map[string]any{"id": req.ID, "result": map[string]any{"stopReason": "end_turn"}})
		default:
			send(map[string]any{"id": req.ID, "result": map[string]any{}})
		}
	}
}

func TestACPPrompt(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mockBank(t, func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != bankURL+"/memories" {
			t.Errorf("unexpected request %s", req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	serverToken := randomHex(12)
	req := harness.ACPRequest{
		Via:     harness.Local{Argv: []string{os.Args[0], "-test.run=TestHelperProcess"}, Env: append(os.Environ(), "HARNESS_TEST_HELPER=acp")},
		Harness: "fake", Dir: t.TempDir(), Model: "m1", Prompt: "go " + serverToken,
		MCP:     map[string]harness.Server{"local": {Env: map[string]string{"HELLO_MCP_TOKEN": serverToken}}},
		Approve: func(command string) bool { return command == "echo ok" },
	}
	var seen []string
	req.OnUpdate = func(u acp.SessionUpdate) {
		if u.ToolCall != nil {
			seen = append(seen, u.ToolCall.Title)
		}
	}
	// The public API uses the same provider driver with caller-owned state.
	library, err := harness.ACPPrompt(t.Context(), req)
	if err != nil || library.Text != "model=m1 good=yes evil=no unsupported=refused" || library.Session != "s1" || !reflect.DeepEqual(seen, []string{"Read"}) {
		t.Fatalf("public turn: %+v, %v, updates %v", library, err, seen)
	}
	if entries, err := os.ReadDir(os.Getenv("HOME")); err != nil || len(entries) != 0 {
		t.Fatalf("library wrote to HOME: %v, %v", entries, err)
	}
	seen = nil
	got, err := ACPPrompt(context.Background(), req)
	reply := got.Text
	if err != nil || reply != "model=m1 good=yes evil=no unsupported=refused" || got.Session != "s1" || !reflect.DeepEqual(seen, []string{"Read"}) {
		t.Errorf("ACPPrompt = %+v, %v; tool calls seen %v", got, err, seen)
	}
	req.OnUpdate = nil
	req.Model = "interrupt"
	got, err = ACPPrompt(context.Background(), req)
	partial := got.Text
	if err == nil || !strings.HasPrefix(partial, "model=interrupt") {
		t.Fatalf("interrupted turn: %q, %v", partial, err)
	}
	db := testHistoryDB(t)
	for _, result := range []struct{ model, body string }{{"m1", reply}, {"interrupt", partial}} {
		var id string
		if err := db.QueryRow("SELECT id FROM sessions WHERE native='s1' AND model=?", result.model).Scan(&id); err != nil {
			t.Fatal(err)
		}
		outcome := "succeeded"
		if result.model == "interrupt" {
			outcome = "failed"
		}
		inv := sessionDetail(t, id).Invocations
		if len(inv) != 1 || inv[0].Outcome == nil || *inv[0].Outcome != outcome || inv[0].FinishedAt == nil || inv[0].ExitCode != nil {
			t.Fatalf("%s invocation: %+v", result.model, inv)
		}
		want := transcript{{Role: "user", Body: "go " + serverToken}, {Role: "assistant", Body: result.body}, {Role: "tool call", Body: `Read {"token":"hidden"}`}, {Role: "tool result", Body: "result"}}
		if got := recordedEvents(t, db, id); !reflect.DeepEqual(got, want) {
			t.Fatalf("ACP history: %v", got)
		}
		raw := recordedTraces(t, db, id, "acp")
		if len(raw) != 7 || !strings.Contains(string(raw[1].Payload), `"agent_thought_chunk"`) || !strings.Contains(string(raw[1].Payload), "private") || !strings.Contains(string(raw[4].Payload), "hidden") {
			t.Fatalf("raw ACP history: %v", raw)
		}
	}
	req.Model = "bad"
	if _, err := ACPPrompt(context.Background(), req); err == nil || !strings.Contains(err.Error(), "no such model") {
		t.Errorf("rejected model: %v", err)
	}
	req.Model, req.Effort = "m1", "high"
	if _, err := ACPPrompt(context.Background(), req); err == nil || !strings.Contains(err.Error(), "no thought_level option") {
		t.Errorf("effort the agent cannot set: %v", err)
	}
	// Claude's adapter asks nothing until its sessions are put in the asking mode.
	req.Effort, req.Harness = "", harness.Claude
	if got, err := ACPPrompt(context.Background(), req); err != nil || !strings.HasSuffix(got.Text, " mode=default") {
		t.Errorf("Claude's permission mode: %+v, %v", got, err)
	}
	// A caller's ResumeID reaches the provider; the helper exits on any other ID.
	req.Harness, req.ResumeID = "fake", "s1"
	if got, err := ACPPrompt(context.Background(), req); err != nil || !strings.Contains(got.Text, "resumed=yes") {
		t.Errorf("ACPPrompt with ResumeID = %+v, %v", got, err)
	}
	req.ResumeID = ""
	req.Via = harness.Local{Argv: []string{"/bin/sh", "-c", "exit 0"}}
	if _, err := ACPPrompt(context.Background(), req); err == nil || !strings.Contains(err.Error(), "fake exited during initialize") {
		t.Errorf("agent that exits: %v", err)
	}
}

func TestACPCancellationOutcome(t *testing.T) {
	for _, test := range []struct {
		reason      acp.StopReason
		err, ctxErr error
		want        string
	}{
		{acp.StopReasonCancelled, nil, nil, "cancelled"},
		{acp.StopReasonRefusal, nil, nil, "refusal"},
		{acp.StopReasonMaxTokens, nil, nil, "max_tokens"},
		{"", io.EOF, context.Canceled, "cancelled"},
		{"", io.EOF, context.DeadlineExceeded, "timed_out"},
	} {
		if got := acpOutcome(test.reason, test.err, test.ctxErr); got != test.want {
			t.Errorf("stop %q, context %v: got %s, want %s", test.reason, test.ctxErr, got, test.want)
		}
	}
}

func TestCheckFixtures(t *testing.T) {
	for _, id := range harness.Embedded().IDs() {
		if _, ok := observers[id]; !ok {
			t.Errorf("no observer for %s", id)
		}
	}
}

// A registry agent is driven over ACP like a harness, new and continued.
func TestAgentTurn(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(MemoryBankEnv, "off")
	t.Setenv("HARNESS_TEST_HELPER", "acp")
	agents := filepath.Join(t.TempDir(), "agents.json")
	entry, _ := json.Marshal(map[string]any{"agents": []map[string]any{{"id": "fake-bot", "acp": []string{os.Args[0], "-test.run=TestHelperProcess"}}}})
	if err := os.WriteFile(agents, entry, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(harness.AgentsEnv, agents)
	reg, _, err := harness.Load(harness.LoadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := reg.Resolve("fake-bot", "easy")
	if err != nil || res.Model != "" {
		t.Fatalf("Resolve = %+v, %v", res, err)
	}
	if _, err := reg.Resolve("fake-bot", "some-model"); err == nil {
		t.Fatal("an agent took a model pin")
	}
	var streamed strings.Builder
	observe := func(u *pb.Update) {
		if u.Append != nil {
			streamed.WriteString(u.Append.Body)
		}
	}
	id, reply, err := (Manifest{}).AgentTurn(t.Context(), nil, res, t.TempDir(), "go", true, false, "", "Named agent", observe)
	if err != nil || reply.Session != "s1" || reply.Text == "" || streamed.String() != reply.Text {
		t.Fatalf("AgentTurn = %q, %+v, %v, streamed %q", id, reply, err, streamed.String())
	}
	session, err := SavedSession(id, false)
	if err != nil || session.Provider != "fake-bot" || session.Native != "s1" || session.Title != "Named agent" {
		t.Fatalf("SavedSession = %+v, %v", session, err)
	}
	// The helper exits 3 unless the continued turn resumes session s1.
	if _, reply, err = (Manifest{}).AgentTurn(t.Context(), session, harness.Resolution{}, "", "again", false, false, "", "", nil); err != nil || reply.Text == "" {
		t.Fatalf("continued AgentTurn = %+v, %v", reply, err)
	}
	// Manifest-managed approval is independent of explicit file isolation.
	m := Manifest{ReadOnly: ReadPolicy{}, Servers: map[string]harness.Server{"docs": {Command: "docs"}}}
	id, _, err = m.AgentTurn(t.Context(), nil, res, t.TempDir(), "go", true, false, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	session, err = SavedSession(id, false)
	if err != nil || session.Yolo {
		t.Fatal("expected policy-managed session", err)
	}
	if _, reply, err = m.AgentTurn(t.Context(), session, harness.Resolution{}, "", "again", false, false, "", "", nil); err != nil || reply.Text == "" {
		t.Fatalf("policy continuation: %v", err)
	}
}
