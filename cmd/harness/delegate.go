package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/Stonelinks/harness"
	wire "github.com/Stonelinks/harness/acp"
	pb "github.com/Stonelinks/harness/harness/v1"
	"github.com/Stonelinks/harness/internal/cli"
	acp "github.com/coder/acp-go-sdk"
)

const serveUsage = `usage: harness serve status
       harness serve stop [--force]
       harness serve [--listen host:port|unix:path]`

// ensureDaemon brings up this machine's daemon on this build, so the agent
// about to start can delegate. A run goes ahead without it.
func ensureDaemon(stderr io.Writer) {
	_, _, done, err := cli.Remote{Out: stderr}.Daemon(context.Background())
	if err != nil {
		sayf(stderr, "harness: no daemon, so this run cannot delegate: %v\n", err)
		return
	}
	done()
}

func cmdServe(args []string, stdout, stderr io.Writer) error {
	// The daemon harness keeps running on this machine, as `harness remote` has it for another.
	if len(args) > 0 && (args[0] == "status" || args[0] == "stop") {
		local := cli.Remote{Out: stderr, Force: slices.Contains(args[1:], "--force")}
		if len(args) > 2 || (len(args) == 2 && (args[0] == "status" || !local.Force)) {
			return usageErr(serveUsage)
		}
		if args[0] == "stop" {
			if err := local.Stop(context.Background()); err != nil {
				return err
			}
		}
		status, err := local.DaemonStatus(context.Background())
		if err != nil {
			return err
		}
		sayln(stdout, status)
		return nil
	}
	// --detach is how the daemon scripts start it: in a session of its own, out
	// of reach of a Ctrl-C in the terminal of the command that needed it.
	if i := slices.Index(args, "--detach"); i >= 0 {
		args = slices.Delete(slices.Clone(args), i, i+1)
		_, _ = syscall.Setsid()
	}
	listen := cli.DefaultGRPCAddr
	if len(args) > 0 {
		if len(args) != 2 || args[0] != "--listen" {
			return usageErr(serveUsage)
		}
		listen = args[1]
	}
	reg, _, err := harness.Load(harness.LoadOptions{})
	if err != nil {
		return err
	}
	syncSkill() // the agents this daemon starts load it from this machine's home
	// Ctrl-C stops at once. SIGTERM drains: no new agents, running ones finish.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	term, drain := make(chan os.Signal, 1), make(chan struct{})
	signal.Notify(term, syscall.SIGTERM)
	defer signal.Stop(term)
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-term:
		}
		sayf(stderr, "harness: draining: no new delegations; exits when the running ones finish\n")
		close(drain)
	}()
	return cli.ListenAndServe(ctx, drain, listen, reg, func(url string, ids []string) {
		sayf(stderr, "harness: serving %s on %s (Ctrl-C to stop; %s=%s uses this daemon)\n", strings.Join(ids, ", "), url, cli.GRPCAddrEnv, url)
	})
}

const delegateUsage = `usage: harness delegate [--on <ssh-destination>] [--dir <path>] [--safe] [--chrome] [--system-prompt-file <path>] [--title <text>] <harness> [tier|model] "prompt" [-- ssh flags]
       harness delegate --continue <session> [--chrome] [--system-prompt-file <path>] "prompt"`

func saySession(stderr io.Writer, id string) {
	if id != "" {
		sayf(stderr, "harness: session %s\n", id)
	}
}

// target is where a delegation runs: the `harness serve` on this machine, or
// with on set the daemon of that remote.
type target struct {
	session    *pb.Session // preloaded saved session to continue; when set, continueID is unused
	continueID string      // a saved session to continue where it ran; the rest is then unused
	on         string      // an ssh destination
	dir        string      // the agent's working directory there; empty means here's, or the remote's home
	sshArgs    []string    // extra ssh flags
	title      string      // labels a new conversation; empty derives a title
}

// delegate runs prompt on another harness through `harness serve`, sending
// the reply to out as it arrives and tool calls to progress. It returns the
// session ID that continues the conversation.
func delegate(ctx context.Context, to target, harnessID, pin, prompt string, yolo, chrome bool, systemPrompt string, out, progress io.Writer) (string, error) {
	session := to.session
	var res harness.Resolution
	if chrome && to.on != "" {
		return "", usageErr("chrome is only supported for local Claude sessions")
	}
	var err error
	if session == nil && to.continueID != "" {
		if session, err = cli.SavedSession(to.continueID, !yolo); err != nil {
			return "", err
		}
	}
	if session != nil {
		if chrome && (session.Host != "" || session.Provider != harness.Claude) {
			return "", usageErr("chrome is only supported for local Claude sessions")
		}
		session.Chrome = chrome
		if session.Host != "" || !session.Yolo {
			native, err := cli.IsNative(session.Id)
			if err != nil {
				return "", err
			}
			if native {
				return "", fmt.Errorf("use harness --continue %s to continue this native session", session.Id)
			}
		}
		to.on, to.sshArgs, harnessID = session.Host, cli.SavedSSHArgs(session.Host), session.Provider
	} else {
		reg, _, err := harness.Load(harness.LoadOptions{})
		if err != nil {
			return "", err
		}
		if res, err = reg.Resolve(harnessID, pin); err != nil {
			return "", err
		}
		harnessID = res.Harness
	}
	if chrome && harnessID != harness.Claude {
		return "", usageErr("chrome is only supported for local Claude sessions")
	}
	if to.on != "" && os.Getenv(cli.ProjectManifestEnv) != "" {
		return "", usageErr("project manifests are local only")
	}
	var manifest cli.Manifest
	if !yolo {
		if to.on != "" {
			return "", usageErr("remote delegation cannot enforce --safe. Use harness run --safe --on with a native provider")
		}
		if session != nil {
			return "", usageErr("safe ACP sessions are isolated. Start a fresh --safe delegation")
		}
		_, customErr := harness.Embedded().Harness(harnessID)
		manifest, err = cli.ProjectManifest()
		if err != nil {
			return "", err
		}
		f := execFlags{chrome: chrome}
		if err := f.validateScope(false, customErr != nil, !manifest.SafeTools(), true, prompt); err != nil {
			return "", err
		}
		f.reportScope(progress, harnessID, false, false)
	}
	if err := prepare(ctx); err != nil {
		return "", err
	}
	if !yolo {
		id, _, err := manifest.AgentTurn(ctx, nil, res, to.dir, prompt, false, false, systemPrompt, to.title, func(u *pb.Update) {
			if u.Append != nil {
				sayf(out, "%s", u.Append.Body)
			}
		})
		return id, err
	}
	// The machine's daemon, here or over ssh, and where a turn starts on it.
	addr, dir, done, err := cli.Remote{Dest: to.on, SSHArgs: to.sshArgs, Out: progress}.Daemon(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	if filepath.IsAbs(to.dir) {
		dir = to.dir
	} else {
		dir = filepath.Join(dir, to.dir)
	}
	observe := func(u *pb.Update) {
		switch {
		case u.Append != nil:
			sayf(out, "%s", u.Append.Body)
		case u.ToolTitle != nil:
			sayf(progress, "[%s] %s\n", harnessID, *u.ToolTitle)
		}
	}
	if session != nil {
		_, err = cli.Continue(ctx, addr, session, prompt, systemPrompt, observe)
		return session.Id, err
	}
	id, _, err := cli.DelegateWithTitle(ctx, addr, to.on, res, dir, prompt, yolo, chrome, systemPrompt, to.title, observe)
	return id, err
}

func cmdDelegate(args []string, stdout, stderr io.Writer) error {
	f, err := parseExecFlags(args)
	if err != nil {
		return err
	}
	if f.workspaceWrite {
		return usageErr("--workspace-write needs a native one-shot run")
	}
	if f.tui {
		return usageErr(delegateUsage)
	}
	if f.chrome && f.on != "" {
		return usageErr("chrome is only supported for local Claude sessions")
	}
	if f.continueID != "" {
		if f.on != "" || f.dir != "" || f.title != "" || f.hasExtra || len(f.rest) != 1 || f.rest[0] == "" {
			return usageErr(delegateUsage)
		}
		return continueSession(f.continueID, f.rest[0], f, true, stdout, stderr)
	}
	if f.hasExtra && f.on == "" {
		return usageErr(delegateUsage)
	}
	if f.on == "" {
		if f.dir, err = resolveLocalDir(f.dir); err != nil {
			return err
		}
	}
	reg, _, err := harness.Load(harness.LoadOptions{})
	if err != nil {
		return err
	}
	t, err := parsePositionals(reg, f.rest)
	if err != nil || t.harness == "" || t.prompt == "" {
		return usageErr(delegateUsage)
	}
	if f.chrome && t.harness != harness.Claude {
		return usageErr("chrome is only supported for local Claude sessions")
	}
	to := target{on: f.on, dir: f.dir, sshArgs: f.extra, title: f.title}
	if to.on != "" && !f.hasExtra {
		to.sshArgs = cli.SavedSSHArgs(to.on)
	}
	return delegateOut(to, t.harness, t.pin, t.prompt, f.yolo, f.chrome, f.systemPrompt, stdout, stderr)
}

// delegateOut runs delegate for the command line: the reply to stdout, the
// session to stderr and a failure as exit status 1.
func delegateOut(to target, harnessID, pin, prompt string, yolo, chrome bool, systemPrompt string, stdout, stderr io.Writer) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	id, err := delegate(ctx, to, harnessID, pin, prompt, yolo, chrome, systemPrompt, stdout, stderr)
	sayln(stdout)
	saySession(stderr, id)
	if err != nil {
		return &exit{code: 1, msg: err.Error()}
	}
	return nil
}

// agyServers is where Antigravity keeps the MCP servers "agy mcp add" saves.
func agyServers() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".gemini", "config", "mcp_config.json")
}

// recallInstalled reports whether Antigravity's own configuration has the
// harness server. Its CLI takes servers for one run only over ACP.
func recallInstalled() bool {
	var cfg struct {
		Servers map[string]json.RawMessage `json:"mcpServers"`
	}
	data, err := os.ReadFile(agyServers())
	return err == nil && json.Unmarshal(data, &cfg) == nil && cfg.Servers["harness"] != nil
}

// installMCP saves the harness server in Antigravity's configuration.
func installMCP(stderr io.Writer) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(harness.Binary(harness.Antigravity), "mcp", "add", "harness", "--", self, "mcp") //nolint:gosec // this binary's own path
	cmd.Stdout, cmd.Stderr = stderr, stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("agy mcp add: %w", err)
	}
	sayf(stderr, "harness: Antigravity now has the harness tools in every session (saved in %s; undo with: agy mcp remove harness)\n", agyServers())
	return nil
}

// cmdMCP is a stdio MCP server for the agent CLIs. Its tools are recall and,
// unless --no-delegate says no daemon takes turns, delegate.
func cmdMCP(args []string, in io.Reader, out io.Writer) error {
	yolo, delegates := os.Getenv(cli.SafeMCPEnv) != "1" && !slices.Contains(args, "--safe"), !slices.Contains(args, "--no-delegate")
	conn := wire.NewConn(out)
	ctx, cancel := context.WithCancel(context.Background())
	var pending sync.WaitGroup
	defer pending.Wait()
	defer cancel()
	forms := false
	var calls sync.Map // active delegate request ID -> cancel function
	notify := func(method string, raw json.RawMessage) {
		var params struct{ RequestID json.RawMessage }
		if method == "notifications/cancelled" && json.Unmarshal(raw, &params) == nil {
			if stop, ok := calls.Load(string(params.RequestID)); ok {
				stop.(context.CancelFunc)()
			}
		}
	}
	return conn.ServeWithIDs(in, wire.MaxLine, notify, func(id json.RawMessage, method string, params json.RawMessage) (any, *wire.Error) {
		if method == "initialize" {
			var init struct {
				Capabilities struct{ Elicitation map[string]json.RawMessage }
			}
			forms = json.Unmarshal(params, &init) == nil && init.Capabilities.Elicitation != nil && (len(init.Capabilities.Elicitation) == 0 || strings.HasPrefix(string(init.Capabilities.Elicitation["form"]), "{"))
		}
		call := func(ctx context.Context) (any, *wire.Error) {
			result, msg := mcpCall(ctx, method, params, yolo, delegates)
			if msg != "" {
				return nil, &wire.Error{Code: -32601, Message: msg}
			}
			return result, nil
		}
		var p struct{ Name string }
		if forms && delegates && method == "tools/call" && json.Unmarshal(params, &p) == nil && p.Name == "delegate" {
			// Leave the reader free for replies to the delegate's forms.
			task, stop := context.WithCancel(ctx)
			if _, loaded := calls.LoadOrStore(string(id), stop); loaded {
				stop()
				return nil, &wire.Error{Code: -32600, Message: "duplicate delegation id"}
			}
			pending.Add(1)
			return wire.DeferredResponse(func() (any, *wire.Error) {
				defer pending.Done()
				defer stop()
				defer calls.Delete(string(id))
				return call(cli.WithElicitation(task, mcpElicitation(conn)))
			}), nil
		}
		return call(ctx)
	})
}

// Preserve the provider's form fields. Session and tool IDs belong to ACP,
// so carry those in metadata rather than as MCP parameters.
func mcpElicitation(conn *wire.Conn) func(context.Context, json.RawMessage) acp.CreateElicitationResponse {
	return func(ctx context.Context, raw json.RawMessage) acp.CreateElicitationResponse {
		var form struct {
			SessionID       string
			ToolCallID      string
			Message         string
			RequestedSchema json.RawMessage
			Meta            json.RawMessage `json:"_meta"`
		}
		var answer acp.CreateElicitationResponse
		if json.Unmarshal(raw, &form) == nil {
			params := map[string]any{
				"mode": "form", "message": "A delegated agent asks " + form.Message, "requestedSchema": form.RequestedSchema,
				"_meta": map[string]any{"harness": map[string]any{"sessionId": form.SessionID, "toolCallId": form.ToolCallID, "providerMeta": form.Meta}},
			}
			if conn.Call(ctx, "elicitation/create", params, &answer) == nil && harness.ValidElicitationResponse(answer) {
				return answer
			}
		}
		return acp.CreateElicitationResponse{Cancel: &acp.CreateElicitationCancel{Action: "cancel"}}
	}
}

// knownHosts names the machines set up from here, for the delegate tool.
func knownHosts() string {
	remotes, _ := cli.Remotes()
	if len(remotes) == 0 {
		return ""
	}
	names := make([]string, len(remotes))
	for i, r := range remotes {
		names[i] = r.Dest
	}
	return ". Set up now: " + strings.Join(names, ", ")
}

// mcpTools is what the server offers: the tools/list reply and the guide's
// tool list come from this one place.
func mcpTools(delegates bool) []map[string]any {
	text := func(description string) map[string]any {
		return map[string]any{"type": "string", "description": description}
	}
	tools := []map[string]any{{
		"name":        "recall",
		"description": "Search the long-term memory shared by every coding agent on this machine: facts, decisions and outcomes from earlier conversations with any of them. Call it before starting work that may have history, such as a project's conventions, an earlier decision or how a problem was solved before.",
		"inputSchema": map[string]any{
			"type":       "object",
			"properties": map[string]any{"query": text("What to look for, as a question or a topic")},
			"required":   []string{"query"},
		},
	}, {
		"name":        "guide",
		"description": "How to use harness well: when to delegate, how to pick an agent and tier, verifying with a different agent, continuing a conversation, remote machines, and every command. Read it once before your first delegation.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
	}}
	if !delegates {
		return tools
	}
	return append(tools, map[string]any{
		"name":        "delegate",
		"description": "Hand a task to another coding agent, on this machine or with host on another one, and return its final reply. The agent works with its own tools and does not see this conversation, so the prompt must stand alone. A normal session can continue with a new prompt. Agents can ask questions through clients that support form elicitation. This tool uses the server's permission mode. A server started with --safe accepts only fresh local read-only tasks. With Codex these are text-only because its file tools cannot run in the sandbox. To authorize workspace edits use harness run --safe --workspace-write in a shell.",
		"inputSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"harness": text("Which agent: claude, codex, kimi or antigravity. Required unless session is given"),
				"session": text("Continue an earlier delegation: the session its result named. Give only prompt with it; the agent, tier, host and directory stay as they were"),
				"tier":    text("Effort tier: easy, medium, hard or max (default hard)"),
				"prompt":  text("The complete task"),
				"host":    text("Optional ssh destination of a machine set up with harness remote setup; the agent runs there" + knownHosts()),
				"dir":     text("Optional directory the agent works in; default the current one, or on a host its home directory"),
			},
			"required": []string{"prompt"},
		},
	})
}

// The live test observes guide calls separately from skill installation.
var toolGuide = guide

func mcpCall(ctx context.Context, method string, params json.RawMessage, yolo, delegates bool) (result any, rpcErr string) {
	switch method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2025-06-18"
		}
		return map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "harness", "version": "1"},
			"instructions":    mcpInstructions,
		}, ""
	case "ping":
		return map[string]any{}, ""
	case "tools/list":
		tools := mcpTools(delegates)
		if !cli.FromEnv().Recall { // no bank configured here
			tools = slices.DeleteFunc(tools, func(tool map[string]any) bool { return tool["name"] == "recall" })
		}
		return map[string]any{"tools": tools}, ""
	case "tools/call":
		var p struct {
			Name      string `json:"name"`
			Arguments struct {
				Harness, Tier, Prompt, Host, Dir, Session, Query string
			} `json:"arguments"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, "unknown tool"
		}
		if p.Name == "guide" {
			text, err := toolGuide()
			if err != nil {
				text = fmt.Sprintf("guide unavailable: %v", err)
			}
			return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": err != nil}, ""
		}
		if p.Name == "recall" {
			found, err := cli.Recall(ctx, p.Arguments.Query)
			if err != nil {
				found = fmt.Sprintf("recall failed: %v", err)
			}
			return map[string]any{"content": []map[string]any{{"type": "text", "text": found}}, "isError": err != nil}, ""
		}
		if p.Name != "delegate" || !delegates {
			return nil, "unknown tool"
		}
		if p.Arguments.Tier == "" {
			p.Arguments.Tier = "hard"
		}
		var reply strings.Builder
		to := target{continueID: p.Arguments.Session, on: p.Arguments.Host, dir: p.Arguments.Dir, sshArgs: cli.SavedSSHArgs(p.Arguments.Host)}
		progress := io.Discard
		if !yolo && p.Arguments.Harness == harness.Codex {
			progress = &reply
		}
		id, err := delegate(ctx, to, p.Arguments.Harness, p.Arguments.Tier, p.Arguments.Prompt, yolo, false, "", &reply, progress)
		if err != nil {
			fmt.Fprintf(&reply, "\ndelegation failed: %v", err)
		}
		content := []map[string]any{{"type": "text", "text": reply.String()}}
		if id != "" {
			content = append(content, map[string]any{"type": "text", "text": "session: " + id})
		}
		return map[string]any{"content": content, "isError": err != nil}, ""
	}
	return nil, "method not found: " + method
}
