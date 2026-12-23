package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Stonelinks/harness"
	acp "github.com/coder/acp-go-sdk"
)

const readRequest = `{"sessionId":"s1","toolCall":{"toolCallId":"m","kind":"other",
"name":"mcp__docs__search","title":"docs: search","rawInput":{"query":"acp"},
"_meta":{"claudeCode":{"toolName":"mcp__docs__search","mcpServer":{"name":"docs","source":"dynamic"}}}},
"options":[{"optionId":"allow-with-updates","kind":"allow_always"},
{"optionId":"allow-once","kind":"allow_once"},{"optionId":"reject","kind":"reject_once"}]}`

func TestClaudeRead(t *testing.T) {
	m := Manifest{Servers: map[string]harness.Server{"docs": {Command: "docs"}}, ReadOnly: ReadPolicy{"docs": {"search"}}}
	turn, policy := m.bindTurn()
	server := turn.ServerNames()[0]
	checkRaw := func(raw string, want bool) {
		t.Helper()
		var p acp.RequestPermissionRequest
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			t.Fatal(err)
		}
		out := policy.permission(t.Context(), p)
		wire, err := json.Marshal(p)
		if err != nil || policy.remoteAllow(t.Context(), "", wire) != want ||
			(want && (out.Selected == nil || out.Selected.OptionId != "allow-once")) ||
			(!want && out.Cancelled == nil) {
			t.Fatalf("want allow=%v for %s", want, raw)
		}
	}

	checkRaw(readRequest, false)
	other, _ := m.bindTurn()
	checkRaw(strings.ReplaceAll(readRequest, "docs", other.ServerNames()[0]), false)
	check := func(raw string, want bool) {
		t.Helper()
		checkRaw(strings.ReplaceAll(raw, "docs", server), want)
	}
	check(readRequest, true)
	check(strings.Replace(readRequest, `"name":"mcp__docs__search",`, "", 1), true)
	check(strings.ReplaceAll(readRequest, "search", "write"), false)
	check(strings.Replace(readRequest, `"title":"docs: search",`, "", 1), true)

	for _, pair := range [][2]string{
		{"dynamic", "project"}, {"dynamic", "sdk"}, {`,"source":"dynamic"`, ""},
		{"claudeCode", "unknown"}, {`"name":"docs"`, `"name":"other"`},
		{`"toolName":"mcp__docs__search"`, `"toolName":"mcp__docs__write"`},
		{"mcp__docs__search", "Bash"}, {"docs: search", "docs: search or write"},
		{"other", "execute"}, {"other", "edit"}, {"other", "delete"},
		{"query", "CommandLine"}, {"query", "ServerName"},
		{`"acp"`, `[{"shell":"x"}]`},
		{`"rawInput"`, `"content":[{"type":"terminal","terminalId":"x"}],"rawInput"`},
		{`"rawInput"`, `"content":[{"type":"diff","path":"x","newText":"y"}],"rawInput"`},
		{"allow-once", "allow-with-updates"}, {"allow_once", "allow_always"},
		{`{"optionId":"allow-once","kind":"allow_once"},`, ""},
	} {
		check(strings.Replace(readRequest, pair[0], pair[1], 1), false)
	}
	for _, call := range []string{
		`{"toolCallId":"m","title":"mcp__docs__search"}`,
		`{"toolCallId":"m","kind":"read","rawInput":{"server":"docs","tool":"search","arguments":{}}}`,
		`{"toolCallId":"m","kind":"execute","title":"MCP Tool search","rawInput":{"ServerName":"docs","ToolName":"search","Arguments":{}}}`,
	} {
		check(`{"sessionId":"s1","toolCall":`+call+
			`,"options":[{"optionId":"allow-once","kind":"allow_once"}]}`, false)
	}
}

func TestActionGrant(t *testing.T) {
	m, err := ParseManifest([]byte(`{"servers":{"docs":{"command":"docs"}},"allow_action":{"server":"docs","tool":"edit"}}`))
	if err != nil || !m.NeedsACP(harness.Claude) {
		t.Fatalf("action-only manifest: %v", err)
	}
	if _, err := ToolsCheck(t.Context(), harness.Embedded(), harness.Claude, "easy", m, ToolsOptions{}); err == nil {
		t.Fatal("tools check bypassed the action policy")
	}
	turn, policy := m.bindTurn()
	raw := strings.ReplaceAll(strings.ReplaceAll(readRequest, "docs", turn.ServerNames()[0]), "search", "edit")
	for _, bad := range []string{
		strings.ReplaceAll(raw, "edit", "decide"),
		strings.Replace(raw, "dynamic", "sdk", 1),
		strings.Replace(raw, "other", "edit", 1),
		strings.Replace(raw, "query", "command", 1),
		strings.Replace(raw, `{"optionId":"allow-once","kind":"allow_once"},`, "", 1),
	} {
		if policy.remoteAllow(t.Context(), "", []byte(bad)) {
			t.Errorf("granted %s", bad)
		}
	}
	var grants atomic.Int32
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if policy.remoteAllow(t.Context(), "", []byte(raw)) {
				grants.Add(1)
			}
		})
	}
	wg.Wait()
	if grants.Load() != 1 {
		t.Fatalf("granted %d concurrent actions", grants.Load())
	}
}

func TestProjectManifest(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(GRPCAddrEnv, "")
	path := filepath.Join(t.TempDir(), "tools.json")
	t.Setenv(ProjectManifestEnv, path)
	const docs = `{"servers":{"docs":{"command":"docs"}}`
	for _, bad := range []string{
		`{"skills":["x"]}`, `{"servers":{"harness":{"command":"x"}}}`,
		docs + `,"allow_reads":{}}`, docs + `} {}`,
		docs + `,"allow_read":null}`, docs + `,"allow_read":{"other":["read"]}}`,
		docs + `,"allow_read":{"docs":["a__b"]}}`, docs + `,"allow_read":{"docs":["search","search"]}}`,
		docs + `,"allow_action":null}`, docs + `,"allow_action":{}}`,
		docs + `,"allow_action":{"server":"docs"}}`,
		docs + `,"allow_action":{"server":"other","tool":"edit"}}`,
		docs + `,"allow_action":{"server":"docs","tool":"bad__tool"}}`,
		docs + `,"allow_action":{"server":"docs","tool":"edit","target":"x"}}`,
		docs + `,"allow_action":{"server":"docs","tool":"edit"},"allow_read":{"docs":["edit"]}}`,
	} {
		write(t, path, bad)
		if _, err := ProjectManifest(); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	write(t, path, docs+"}")
	m, err := ProjectManifest()
	if err != nil {
		t.Fatal(err)
	}
	tools := m.Tools(false)
	if len(tools) != 2 || tools["harness"].Command == "" || tools["docs"].Command != "docs" || len(m.Servers) != 1 {
		t.Fatalf("merged servers: %v", tools)
	}
	for _, provider := range []string{harness.Claude, harness.Codex, harness.Kimi, harness.Antigravity} {
		if m.NeedsACP(provider) != (provider == harness.Antigravity) {
			t.Errorf("wrong route for %s", provider)
		}
	}
	write(t, path, docs+`,"allow_read":{}}`)
	if m, err := ProjectManifest(); err != nil || !m.NeedsACP(harness.Claude) {
		t.Fatalf("empty allowlist did not restrict the turn: %v", err)
	} else if _, err := ToolsCheck(t.Context(), harness.Embedded(), harness.Claude, "easy", &m, ToolsOptions{}); err == nil || !strings.Contains(err.Error(), "allow_read") {
		t.Fatalf("restricted tools check: %v", err)
	}
	cmd, err := Command(harness.Resolution{Harness: harness.Claude}, harness.Options{Prompt: "go"})
	if err != nil {
		t.Fatal(err)
	}
	defer cmd.Cleanup()
	if strings.Contains(strings.Join(cmd.Env, "\n"), ProjectManifestEnv+"=") || os.Getenv(ProjectManifestEnv) != path {
		t.Fatal("manifest did not stay with the caller")
	}
}

func TestProjectTurns(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(MemoryBankEnv, "off")
	t.Setenv(delegateDepthEnv, "")
	path := filepath.Join(t.TempDir(), "tools.json")
	write(t, path, `{"servers":{"docs":{"command":"docs"}},"allow_read":{"docs":["search"]},"allow_action":{"server":"docs","tool":"edit"}}`)
	t.Setenv(ProjectManifestEnv, path)
	d := testDaemonOn(t, localAddr())
	m, err := ProjectManifest()
	if err != nil {
		t.Fatal(err)
	}

	bound := regexp.MustCompile(` servers=(docs-[0-9a-f]{24}),harness search=allow-once edit=allow-once$`)
	seen := map[string]bool{}
	check := func(reply harness.ACPReply, err error) {
		t.Helper()
		match := bound.FindStringSubmatch(reply.Text)
		if err != nil || match == nil || seen[match[1]] || !strings.Contains(reply.Text, "good= evil= ") {
			t.Fatalf("restricted turn: %q, %v", reply.Text, err)
		}
		seen[match[1]] = true
	}
	dir := t.TempDir()
	res := harness.Resolution{Harness: harness.Claude, Model: "project"}
	turn, policy := m.bindTurn()
	_, direct, err := (Config{}).Prompt(t.Context(), harness.ACPRequest{
		Via: d.local, Harness: res.Harness, Model: res.Model, Dir: dir, Prompt: "one",
		MCP: turn.Tools(false), Approve: func(string) bool { return true }, RequestPermission: policy.permission,
	})
	check(direct, err)
	id, first, err := Delegate(t.Context(), d.addr, "", res, dir, "one", true, false, "", nil)
	check(first, err)
	saved, err := SavedSession(id, false)
	if err != nil || saved.Yolo {
		t.Fatalf("restricted session: %+v, %v", saved, err)
	}
	check(Continue(t.Context(), d.addr, saved, "two", "", nil))
	// Even perfect Claude-shaped metadata cannot authorize a different adapter.
	for _, provider := range []string{harness.Codex, harness.Kimi, harness.Antigravity} {
		other := harness.Resolution{Harness: provider, Model: "project"}
		_, reply, err := Delegate(t.Context(), d.addr, "", other, dir, "one", true, false, "", nil)
		if err != nil || !strings.Contains(reply.Text, "servers=docs-") || strings.Contains(reply.Text, "allow-once") {
			t.Errorf("%s accepted an unverified identity: %q, %v", provider, reply.Text, err)
		}
	}
	for _, tc := range []struct{ addr, host string }{{"127.0.0.1:1", ""}, {d.addr, "remote"}} {
		if _, _, err := Delegate(t.Context(), tc.addr, tc.host, res, dir, "one", false, false, "", nil); err == nil || !strings.Contains(err.Error(), "local Unix") {
			t.Errorf("manifest permitted outside a local socket: %v", err)
		}
	}
	t.Setenv(ProjectManifestEnv, "")
	reply, err := Continue(t.Context(), d.addr, saved, "three", "", nil)
	if err != nil || strings.Contains(reply.Text, "allow-once") || !strings.Contains(reply.Text, "servers=harness") {
		t.Fatalf("inherited another turn's policy: %q, %v", reply.Text, err)
	}
}
