package harness

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"sort"
	"sync"
	"syscall"
	"time"

	wire "github.com/Stonelinks/harness/acp"
	acp "github.com/coder/acp-go-sdk"
)

// Transport opens an Agent Client Protocol connection to a harness, wherever
// it runs. What comes back is the agent's JSON-RPC stream, one message a line.
// Closing the stream must interrupt outstanding reads and writes.
type Transport interface {
	Connect(ctx context.Context, harness string) (io.ReadWriteCloser, error)
}

// Local runs the harness's ACP server as a child of this process.
type Local struct {
	Argv    []string // replaces the harness's own ACP command
	Env     []string // nil means this process's environment
	Dir     string   // the child's working directory; empty means the current one
	Runtime string   // optional harness build dir (dist, dist/<id>, or dist/bin) for bundled adapters, Kimi and the provider CLIs
	// Wrap, when set, sees the command harness resolved (Path, Args, Dir and a
	// complete Env including the adapter's variables) before it starts, and may
	// change it: prefix it with a sandbox, add variables, set SysProcAttr or
	// ExtraFiles. To prefix, set Path and Args together. Leave the stdio unset.
	// An error is returned from Connect and nothing starts.
	//
	// It is this command that starts, so a caller can keep it: once Connect
	// returns, cmd.Process.Pid is the agent's process group ID, and once the
	// connection is closed, cmd.ProcessState is its exit status. Reading
	// ProcessState earlier is a data race, also after a prompt has failed
	// because the agent exited. Leave Wait and signals to harness.
	Wrap func(*exec.Cmd) error
	// Stderr receives the agent's standard error; nil discards it. Writes come
	// from one goroutine and stop before the connection's Close returns.
	Stderr io.Writer
	// CloseGrace bounds an orderly Close: how long after its stdin closes the
	// agent, and then the rest of its process group (a CLI still writing its
	// transcript), may keep running before the group is killed. Close returns
	// as soon as the group is empty. Zero means one second. Canceling the
	// context kills at once, also during a Close.
	CloseGrace time.Duration
}

// acpAdapters serve ACP for the CLIs that have no ACP server of their own. Each
// is told where the installed, signed-in CLI is through cliEnv.
var acpAdapters = map[string]struct{ bin, cliEnv string }{
	Claude: {"claude-agent-acp", "CLAUDE_CODE_EXECUTABLE"},
	Codex:  {"codex-acp", "CODEX_PATH"},
}

// acpModes is the permission mode a harness's ACP sessions are put in. Claude's
// adapter starts in a mode that asks nothing; "default" sends every tool call
// to the permission callback.
var acpModes = map[string]string{Claude: "default"}

// ACPCommand is the command line of a harness's ACP server, and what to add to
// its environment.
func ACPCommand(harnessID string) (argv, env []string, err error) {
	return acpCommand(harnessID, "")
}

func acpCommand(harnessID, runtime string) (argv, env []string, err error) {
	id := CanonicalID(harnessID)
	switch id {
	case Antigravity, Kimi:
		bin, err := binary(id, runtime)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", id, err)
		}
		return []string{bin, "acp"}, cliEnv, nil
	}
	adapter, ok := acpAdapters[id]
	if !ok {
		if reg, _, err := Load(LoadOptions{}); err == nil && reg.Agent(id) != nil {
			argv := slices.Clone(reg.Agent(id).ACP)
			if argv[0], err = exec.LookPath(argv[0]); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", id, ErrNotInstalled)
			}
			return argv, nil, nil
		}
		return nil, nil, fmt.Errorf("%s has no ACP server here yet", harnessID)
	}
	var bin string
	if runtime != "" {
		bin, err = resolveInRuntime(runtime, adapter.bin)
	} else {
		bin, err = exec.LookPath(ResolveCommand(adapter.bin))
	}
	if err != nil {
		return nil, nil, fmt.Errorf("%s: missing ACP adapter %s: %w", id, adapter.bin, err)
	}
	cli, err := binary(id, runtime)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", id, err)
	}
	if cli, err = exec.LookPath(cli); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", id, ErrNotInstalled)
	}
	return []string{bin}, append([]string{adapter.cliEnv + "=" + cli}, cliEnv...), nil
}

// Connect implements Transport. Closing the connection ends and reaps the agent.
func (l Local) Connect(ctx context.Context, harnessID string) (io.ReadWriteCloser, error) {
	argv := l.Argv
	var env []string
	if argv == nil {
		var err error
		if argv, env, err = acpCommand(harnessID, l.Runtime); err != nil {
			return nil, err
		}
	}
	if len(argv) == 0 {
		return nil, errors.New("empty ACP command")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmd := exec.Command(argv[0], argv[1:]...) //nolint:gosec // running the caller's agent is the point
	cmd.Dir, cmd.Env = l.Dir, l.Env
	if env != nil {
		cmd.Env = append(cmd.Environ(), env...)
	}
	if id, ok := ctx.Value(sessionContextKey{}).(string); ok {
		cmd.Env = append(cmd.Environ(), sessionEnv+"="+id)
	}
	if l.Wrap != nil {
		if cmd.Env == nil {
			cmd.Env = cmd.Environ() // so the hook can append without dropping the inherited environment
		}
		if err := l.Wrap(cmd); err != nil {
			return nil, err
		}
	}
	stderr := l.Stderr
	if stderr == nil {
		stderr = io.Discard
	}
	return startConn(ctx, cmd, stderr, cmp.Or(l.CloseGrace, localCloseGrace))
}

// startConn runs cmd as an ACP connection. Closing it ends and reaps cmd's
// group, which gets grace to finish unless ctx is canceled.
func startConn(ctx context.Context, cmd *exec.Cmd, stderr io.Writer, grace time.Duration) (io.ReadWriteCloser, error) {
	p, err := wire.StartProcess(cmd)
	if err != nil {
		return nil, err
	}
	exited, stderrDone := make(chan struct{}), make(chan struct{})
	force := make(chan struct{})
	c := &localConn{stdout: p.Stdout, Writer: p.Stdin, exited: exited}
	go func() {
		_, _ = io.Copy(stderr, p.Stderr)
		close(stderrDone)
	}()
	var cleanupErr error
	go func() {
		_ = p.Wait()
		// The adapter can exit before its CLI finishes writing the transcript.
		if !waitGroup(cmd.Process.Pid, grace, force) {
			cleanupErr = p.Kill()
		}
		c.readDeadline()
		close(exited)
	}()

	closeConn := sync.OnceValue(func() error {
		_ = p.Stdin.Close() // give the adapter EOF to finish its transcript
		var err error
		select {
		case <-exited:
			err = cleanupErr
		case <-ctx.Done():
			err = p.Kill()
		case <-time.After(grace):
			err = p.Kill()
		}
		close(force)
		<-exited
		_ = p.Stdout.Close()
		select {
		case <-stderrDone:
		case <-time.After(localCloseGrace): // a detached descendant retained stderr
		}
		_ = p.Stderr.Close()
		<-stderrDone
		return err
	})
	stop := context.AfterFunc(ctx, func() { _ = closeConn() })
	c.close = func() error {
		stop()
		return closeConn()
	}
	return c, nil
}

// waitGroup reports whether the group vanished before grace or force.
// The group's leader must have been reaped.
func waitGroup(pgid int, grace time.Duration, force <-chan struct{}) bool {
	deadline := time.After(grace)
	for {
		// macOS can return EPERM while the last member exits. Only ESRCH proves the group is gone.
		err := syscall.Kill(-pgid, 0)
		if err != nil && !errors.Is(err, syscall.EPERM) {
			return errors.Is(err, syscall.ESRCH)
		}
		// Where this process adopts orphans (PID 1 or a child subreaper), a dead
		// member stays in the group until it is reaped here.
		if pid, _ := syscall.Wait4(-pgid, nil, syscall.WNOHANG, nil); pid > 0 {
			continue
		}
		select {
		case <-time.After(20 * time.Millisecond):
		case <-deadline:
			return false
		case <-force:
			return false
		}
	}
}

const localCloseGrace = time.Second

type localConn struct {
	io.Writer
	stdout io.Reader
	exited <-chan struct{}
	close  func() error
}

// A process outside the group can inherit stdout. Bound a read after exit,
// refreshing its deadline so even a slow observer gets every buffered frame.
func (c *localConn) readDeadline() {
	if pipe, ok := c.stdout.(interface{ SetReadDeadline(time.Time) error }); ok {
		_ = pipe.SetReadDeadline(time.Now().Add(localCloseGrace))
	}
}

func (c *localConn) Read(p []byte) (int, error) {
	select {
	case <-c.exited:
		c.readDeadline()
	default:
	}
	return c.stdout.Read(p)
}

func (c *localConn) Close() error { return c.close() }

// ACPRequest is one prompt sent to a harness over the Agent Client Protocol.
type ACPRequest struct {
	Via     Transport // how to reach the harness; nil means Local{Dir: Dir}
	Harness string
	Dir     string // the session's working directory
	Model   string // optional
	Effort  string // optional
	Prompt  string
	MCP     map[string]Server
	// Chrome enables Claude in Chrome for this invocation only.
	Chrome bool
	// ResumeID continues the provider session an earlier turn reported.
	ResumeID string
	// Approve decides each permission request from the shell command it is
	// for (empty for non-commands). With neither callback, all requests are denied.
	Approve func(command string) bool
	// RequestPermission takes precedence over Approve. See ACPSessionOptions.
	RequestPermission func(context.Context, acp.RequestPermissionRequest) acp.RequestPermissionOutcome
	// RequestElicitation and RequestElicitationRaw: see ACPSessionOptions.
	RequestElicitation    func(context.Context, acp.CreateElicitationRequest) acp.CreateElicitationResponse
	RequestElicitationRaw func(context.Context, json.RawMessage) acp.CreateElicitationResponse
	// OnUpdate, when set, sees each of the session's updates as it arrives.
	OnUpdate func(acp.SessionUpdate)
	// Meta, ClientCapabilities and PermissionMode: see ACPSessionOptions.
	Meta               map[string]any
	ClientCapabilities map[string]any
	PermissionMode     string
	// SystemPrompt and SystemPromptReplace: see ACPSessionOptions.
	SystemPrompt        string
	SystemPromptReplace bool
}

// ACPReply is what one ACP turn produced.
type ACPReply struct {
	Text    string
	Session string // the agent's session ID; empty when the turn failed before it had one
}

// ACPPrompt runs one ACP turn. The reply gathered so far is returned
// alongside any error.
func ACPPrompt(ctx context.Context, req ACPRequest) (ACPReply, error) {
	var reply ACPReply
	turn, err := driveACPTurn(ctx, req, ACPObserver{Native: func(id string) error { reply.Session = id; return nil }})
	reply.Text = turn.Text
	return reply, err
}

// ACPObserver receives ordered turn events. Returning an error cancels the turn.
type ACPObserver struct {
	SessionID string // optional caller-owned ID passed to child processes and delegate tools
	Native    func(string) error
	Prompt    func() error
	Update    func(json.RawMessage) error
}

type sessionContextKey struct{}

// DriveACP runs a turn and reports its stop reason to a streaming consumer.
func DriveACP(ctx context.Context, req ACPRequest, observer ACPObserver) (acp.StopReason, error) {
	turn, err := driveACPTurn(ctx, req, observer)
	return turn.StopReason, err
}

func driveACPTurn(ctx context.Context, req ACPRequest, observer ACPObserver) (ACPTurn, error) {
	if observer.SessionID != "" {
		ctx = context.WithValue(ctx, sessionContextKey{}, observer.SessionID)
		req.MCP = withDelegateSession(req.MCP, observer.SessionID)
	}
	opts := ACPSessionOptions{
		Via: req.Via, Harness: req.Harness, Dir: req.Dir, Model: req.Model, Effort: req.Effort,
		MCP: req.MCP, Chrome: req.Chrome, ResumeID: req.ResumeID, OnUpdate: req.OnUpdate, OnRawUpdate: observer.Update,
		Meta: req.Meta, ClientCapabilities: req.ClientCapabilities, PermissionMode: req.PermissionMode,
		SystemPrompt: req.SystemPrompt, SystemPromptReplace: req.SystemPromptReplace,
		RequestElicitation: req.RequestElicitation, RequestElicitationRaw: req.RequestElicitationRaw,
	}
	if req.RequestPermission != nil {
		opts.RequestPermission = req.RequestPermission
	} else if req.Approve != nil {
		opts.RequestPermission = func(_ context.Context, p acp.RequestPermissionRequest) acp.RequestPermissionOutcome {
			return PermissionOutcome(req.Approve(PermissionCommand(p)), p)
		}
	}
	s, err := openACPSession(ctx, opts, &observer)
	if err != nil {
		return ACPTurn{}, err
	}
	defer func() { _ = s.Close() }()
	return s.Prompt(ctx, req.Prompt)
}

// acpServers is the mcpServers list of an ACP session/new request.
func acpServers(servers map[string]Server) []acp.McpServer {
	out := []acp.McpServer{}
	sorted := func(m map[string]string) []string {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return keys
	}
	for _, name := range sortedNames(servers) {
		s := servers[name]
		if s.URL != "" {
			headers := []acp.HttpHeader{}
			for _, k := range sorted(s.Headers) {
				headers = append(headers, acp.HttpHeader{Name: k, Value: s.Headers[k]})
			}
			out = append(out, acp.McpServer{Http: &acp.McpServerHttpInline{Type: "http", Name: name, Url: s.URL, Headers: headers}})
			continue
		}
		env := []acp.EnvVariable{}
		for _, k := range sorted(s.Env) {
			env = append(env, acp.EnvVariable{Name: k, Value: s.Env[k]})
		}
		out = append(out, acp.McpServer{Stdio: &acp.McpServerStdio{Name: name, Command: s.Command, Args: append([]string{}, s.Args...), Env: env}})
	}
	return out
}

// ErrNotInstalled means the selected provider executable was missing.
var ErrNotInstalled = errors.New("not installed")
