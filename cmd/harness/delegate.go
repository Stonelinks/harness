package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	"github.com/Stonelinks/harness/internal/cli"
)

func cmdServe(args []string, stderr io.Writer) error {
	listen := cli.DefaultGRPCAddr
	if len(args) > 0 {
		if len(args) != 2 || args[0] != "--listen" {
			return usageErr("usage: harness serve [--listen host:port]")
		}
		listen = args[1]
	}
	reg, _, err := harness.Load(harness.LoadOptions{})
	if err != nil {
		return err
	}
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
		sayf(stderr, "harness: serving %s on %s (Ctrl-C to stop)\n", strings.Join(ids, ", "), url)
	})
}

const delegateUsage = `usage: harness delegate [--on <ssh-destination>] [--dir <path>] [--safe] <harness> [tier|model] "prompt" [-- ssh flags]
       harness delegate --continue <session> [--safe] "prompt"`

// takeFlag removes --name and its value from the arguments before "--".
func takeFlag(args []string, name string) (value string, rest []string, err error) {
	i := slices.Index(args, name)
	if end := slices.Index(args, "--"); i < 0 || (end >= 0 && i > end) {
		return "", args, nil
	}
	if i+1 >= len(args) {
		return "", args, usageErr("%s needs a value", name)
	}
	return args[i+1], slices.Delete(slices.Clone(args), i, i+2), nil
}

// continueArgs reads what may accompany --continue: a prompt and --safe.
// The saved session supplies the harness, model and directory.
func continueArgs(args []string) (a runArgs, ok bool) {
	a.yolo = true
	var rest []string
	for _, arg := range args {
		switch arg {
		case "--safe":
			a.yolo = false
		case "--tui":
			a.tui = true
		case "--yolo":
		default:
			rest = append(rest, arg)
		}
	}
	if len(rest) == 1 {
		a.prompt = rest[0]
	}
	return a, len(rest) <= 1 && !slices.Contains(args, "--")
}

func saySession(stderr io.Writer, id string) {
	if id != "" {
		sayf(stderr, "harness: session %s\n", id)
	}
}

// target is where a delegation runs: the `harness serve` on this machine, or
// with on set the daemon of that remote.
type target struct {
	continueID string   // a saved session to continue where it ran; the rest is then unused
	on         string   // an ssh destination
	dir        string   // the agent's working directory there; empty means here's, or the remote's home
	sshArgs    []string // extra ssh flags
}

// delegate runs prompt on another harness through `harness serve`, sending
// the reply to out as it arrives and tool calls to progress. It returns the
// session ID that continues the conversation.
func delegate(ctx context.Context, to target, harnessID, pin, prompt string, yolo bool, out, progress io.Writer) (string, error) {
	var session *pb.Session
	var res harness.Resolution
	var err error
	if to.continueID != "" {
		if session, err = cli.SavedSession(to.continueID, !yolo); err != nil {
			return "", err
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
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	var addr string
	if to.on != "" {
		url, home, done, err := cli.Remote{Dest: to.on, SSHArgs: to.sshArgs, Out: progress}.Daemon(ctx)
		if err != nil {
			return "", err
		}
		defer done()
		addr, dir = url, home
	}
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
		_, err = cli.Continue(ctx, addr, session, prompt, observe)
		return session.Id, err
	}
	id, _, err := cli.Delegate(ctx, addr, to.on, res, dir, prompt, yolo, observe)
	return id, err
}

func cmdDelegate(args []string, stdout, stderr io.Writer) error {
	reg, _, err := harness.Load(harness.LoadOptions{})
	if err != nil {
		return err
	}
	var to target
	for name, into := range map[string]*string{"--on": &to.on, "--dir": &to.dir, "--continue": &to.continueID} {
		if *into, args, err = takeFlag(args, name); err != nil {
			return usageErr(delegateUsage)
		}
	}
	var a runArgs
	if to.continueID != "" {
		var ok bool
		if a, ok = continueArgs(args); !ok || a.prompt == "" || a.tui || to.on != "" || to.dir != "" {
			return usageErr(delegateUsage)
		}
	} else {
		a, err = parseRun(reg, args)
		if err != nil || a.harness == "" || a.prompt == "" || (len(a.extra) > 0 && to.on == "") || slices.Contains(args, "--tui") {
			return usageErr(delegateUsage)
		}
		if to.sshArgs = a.extra; to.on != "" && to.sshArgs == nil {
			to.sshArgs = cli.SavedSSHArgs(to.on)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	id, err := delegate(ctx, to, a.harness, a.pin, a.prompt, a.yolo, stdout, stderr)
	sayln(stdout)
	saySession(stderr, id)
	if err != nil {
		return &exit{code: 1, msg: err.Error()}
	}
	return nil
}

// cmdMCP is a stdio MCP server with one tool, delegate, for the agent CLIs.
func cmdMCP(args []string, in io.Reader, out io.Writer) error {
	yolo := !slices.Contains(args, "--safe")
	r := bufio.NewReaderSize(in, 1<<20)
	enc := json.NewEncoder(out)
	for {
		line, err := r.ReadBytes('\n')
		var req struct {
			ID     json.RawMessage `json:"id,omitempty"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params,omitempty"`
		}
		if len(line) > 1 && json.Unmarshal(line, &req) == nil && req.ID != nil {
			reply := map[string]any{"jsonrpc": "2.0", "id": req.ID}
			if result, rpcErr := mcpCall(req.Method, req.Params, yolo); rpcErr != "" {
				reply["error"] = map[string]any{"code": -32601, "message": rpcErr}
			} else {
				reply["result"] = result
			}
			if encErr := enc.Encode(reply); encErr != nil {
				return encErr
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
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

func mcpCall(method string, params json.RawMessage, yolo bool) (result any, rpcErr string) {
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
		}, ""
	case "ping":
		return map[string]any{}, ""
	case "tools/list":
		text := func(description string) map[string]any {
			return map[string]any{"type": "string", "description": description}
		}
		return map[string]any{"tools": []map[string]any{{
			"name":        "delegate",
			"description": "Hand a task to another coding agent, on this machine or with host on another one, and return its final reply. The agent works with its own tools and does not see this conversation, so the prompt must stand alone. The result also names a session: pass it back as session with a new prompt to continue that agent's conversation, which then remembers its earlier turns.",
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
		}}}, ""
	case "tools/call":
		var p struct {
			Name      string `json:"name"`
			Arguments struct {
				Harness, Tier, Prompt, Host, Dir, Session string
			} `json:"arguments"`
		}
		if err := json.Unmarshal(params, &p); err != nil || p.Name != "delegate" {
			return nil, "unknown tool"
		}
		if p.Arguments.Tier == "" {
			p.Arguments.Tier = "hard"
		}
		var reply strings.Builder
		to := target{continueID: p.Arguments.Session, on: p.Arguments.Host, dir: p.Arguments.Dir, sshArgs: cli.SavedSSHArgs(p.Arguments.Host)}
		id, err := delegate(context.Background(), to, p.Arguments.Harness, p.Arguments.Tier, p.Arguments.Prompt, yolo, &reply, io.Discard)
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
