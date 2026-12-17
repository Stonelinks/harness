package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	acp "github.com/coder/acp-go-sdk"
)

// Transport opens an Agent Client Protocol connection to a harness, wherever
// it runs. What comes back is the agent's JSON-RPC stream, one message a line.
type Transport interface {
	Connect(ctx context.Context, harness string) (io.ReadWriteCloser, error)
}

// Local runs the harness's ACP server as a child of this process.
type Local struct {
	Argv []string // replaces the harness's own ACP command
	Env  []string // nil means this process's environment
	Dir  string   // the child's working directory; empty means the current one
}

// acpAdapters serve ACP for the CLIs that have no ACP server of their own. Each
// is told where the installed, signed-in CLI is through cliEnv.
var acpAdapters = map[string]struct{ bin, cliEnv string }{
	Claude: {"claude-agent-acp", "CLAUDE_CODE_EXECUTABLE"},
	Codex:  {"codex-acp", "CODEX_PATH"},
}

// acpModes is the permission mode a harness's ACP sessions are put in. Claude's
// adapter starts in a mode that asks nothing; "default" sends every tool call
// to ACPRequest.Approve, as the other harnesses do.
var acpModes = map[string]string{Claude: "default"}

// ACPCommand is the command line of a harness's ACP server, and what to add to
// its environment.
func ACPCommand(harnessID string) (argv, env []string, err error) {
	id := CanonicalID(harnessID)
	switch id {
	case Antigravity:
		return []string{"agy", "acp"}, nil, nil
	case Kimi:
		return []string{kimiBin(), "acp"}, nil, nil
	}
	adapter, ok := acpAdapters[id]
	if !ok {
		return nil, nil, fmt.Errorf("%s has no ACP server here yet", harnessID)
	}
	bin, err := exec.LookPath(ResolveCommand(adapter.bin))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: missing ACP adapter %s: %w", id, adapter.bin, err)
	}
	cli, err := exec.LookPath(Binary(id))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", id, ErrNotInstalled)
	}
	return []string{bin}, []string{adapter.cliEnv + "=" + cli}, nil
}

// Connect implements Transport. Closing the connection kills the agent.
func (l Local) Connect(ctx context.Context, harnessID string) (io.ReadWriteCloser, error) {
	argv := l.Argv
	var env []string
	if argv == nil {
		var err error
		if argv, env, err = ACPCommand(harnessID); err != nil {
			return nil, err
		}
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // running the caller's agent is the point
	cmd.Dir, cmd.Env = l.Dir, l.Env
	if env != nil {
		cmd.Env = append(cmd.Environ(), env...)
	}
	if id, ok := ctx.Value(sessionContextKey{}).(string); ok {
		cmd.Env = append(cmd.Environ(), sessionEnv+"="+id)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &localConn{Reader: stdout, WriteCloser: stdin, cmd: cmd}, nil
}

type localConn struct {
	io.Reader
	io.WriteCloser
	cmd  *exec.Cmd
	once sync.Once
}

func (c *localConn) Close() error {
	c.once.Do(func() {
		_ = c.WriteCloser.Close()
		_ = c.cmd.Process.Kill()
		_ = c.cmd.Wait()
	})
	return nil
}

// ACPRequest is one prompt sent to a harness over the Agent Client Protocol.
type ACPRequest struct {
	Via     Transport // how to reach the harness; nil means Local{Dir: Dir}
	Harness string
	Dir     string // the session's working directory
	Model   string // optional
	Effort  string // optional
	Prompt  string
	MCP     map[string]Server
	// Approve decides each permission request from the shell command it is
	// for (empty when the request is not a command). nil refuses everything.
	Approve func(command string) bool
	// OnUpdate, when set, sees each of the session's updates as it arrives.
	OnUpdate func(acp.SessionUpdate)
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
	var text strings.Builder
	onUpdate := req.OnUpdate
	req.OnUpdate = func(u acp.SessionUpdate) {
		if chunk := u.AgentMessageChunk; chunk != nil && chunk.Content.Text != nil {
			text.WriteString(chunk.Content.Text.Text)
		}
		if onUpdate != nil {
			onUpdate(u)
		}
	}
	_, err := DriveACP(ctx, req, ACPObserver{Native: func(id string) error { reply.Session = id; return nil }})
	reply.Text = text.String()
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
	dir, err := filepath.Abs(req.Dir)
	if err != nil {
		return "", err
	}
	req.Dir = dir
	req.Harness = CanonicalID(req.Harness)
	if observer.SessionID != "" {
		ctx = context.WithValue(ctx, sessionContextKey{}, observer.SessionID)
		req.MCP = withDelegateSession(req.MCP, observer.SessionID)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	via := req.Via
	if via == nil {
		via = Local{Dir: req.Dir}
	}
	rw, err := via.Connect(ctx, req.Harness)
	if err != nil {
		return "", err
	}
	defer func() { _ = rw.Close() }()
	s := &acpSession{approve: req.Approve, onUpdate: req.OnUpdate, name: req.Harness, observer: &observer, cancel: cancel, out: &failingWriter{w: rw}, drained: make(chan struct{})}
	// A final notification lets us consume accepted updates when the agent exits mid-turn.
	s.conn = acp.NewConnection(s.handle, s.out, io.MultiReader(untilError{rw}, strings.NewReader("\n"+acpEOF+"\n")))
	s.conn.SetLogger(slog.New(slog.DiscardHandler))
	err = s.turn(ctx, req)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observer = nil // a late notification cannot touch the caller's closed history or stream
	if cause := context.Cause(ctx); cause != nil {
		return s.stop, cause
	}
	return s.stop, err
}

const (
	acpEOFMethod = "_harness/eof"
	acpEOF       = `{"jsonrpc":"2.0","method":"` + acpEOFMethod + `"}`
)

// untilError ends the stream at the first read error: a killed agent's pipe
// reports "file already closed", which is the end of its output all the same.
type untilError struct{ r io.Reader }

func (u untilError) Read(p []byte) (int, error) {
	n, err := u.r.Read(p)
	if err != nil {
		err = io.EOF
	}
	return n, err
}

// failingWriter remembers why a write to the agent failed; the SDK reports
// only the error's text.
type failingWriter struct {
	w   io.Writer
	err atomic.Pointer[error]
}

func (f *failingWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if err != nil {
		f.err.CompareAndSwap(nil, &err)
	}
	return n, err
}

type acpSession struct {
	stop     acp.StopReason
	conn     *acp.Connection
	out      *failingWriter
	approve  func(string) bool
	onUpdate func(acp.SessionUpdate)
	name     string
	drained  chan struct{}

	mu       sync.Mutex // guards the fields below: updates arrive on the connection's goroutine
	id       string
	observer *ACPObserver
	cancel   context.CancelCauseFunc
}

// acpCall sends one request and waits for its response; the agent's own
// requests and notifications are served by handle meanwhile.
func acpCall[T any](ctx context.Context, s *acpSession, method string, params any) (T, error) {
	result, err := acp.SendRequest[T](s.conn, ctx, method, params)
	if err == nil {
		return result, nil
	}
	if werr := s.out.err.Load(); werr != nil {
		return result, fmt.Errorf("%s exited during %s: %w", s.name, method, *werr)
	}
	select {
	case <-s.conn.Done():
		select {
		case <-s.drained:
		case <-ctx.Done():
		case <-time.After(5 * time.Second): // the SDK's drain window when a long line or full queue dropped the EOF marker
		}
		return result, fmt.Errorf("%s exited during %s: %w", s.name, method, err)
	default:
	}
	var rpc *acp.RequestError
	if errors.As(err, &rpc) {
		return result, fmt.Errorf("%s: %s", method, rpc.Message)
	}
	return result, fmt.Errorf("%s: %w", method, err)
}

func (s *acpSession) handle(_ context.Context, method string, params json.RawMessage) (any, *acp.RequestError) {
	switch method {
	case acp.ClientMethodSessionUpdate:
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.observer == nil {
			return nil, nil
		}
		var envelope struct {
			ID string `json:"sessionId"`
		}
		if s.id == "" || json.Unmarshal(params, &envelope) != nil || envelope.ID != s.id {
			return nil, nil
		}
		if s.observer.Update != nil {
			if err := s.observer.Update(params); err != nil {
				s.cancel(err)
				return nil, nil
			}
		}
		var n acp.SessionNotification
		if s.onUpdate != nil && json.Unmarshal(params, &n) == nil {
			s.onUpdate(n.Update)
		}
		return nil, nil
	case acp.ClientMethodSessionRequestPermission:
		var p acp.RequestPermissionRequest
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, acp.NewInvalidParams(err.Error())
		}
		return acp.RequestPermissionResponse{Outcome: s.permission(p)}, nil
	case acpEOFMethod:
		select {
		case <-s.drained:
		default:
			close(s.drained)
		}
		return nil, nil
	}
	return nil, acp.NewMethodNotFound(method)
}

func (s *acpSession) turn(ctx context.Context, req ACPRequest) error {
	_, err := acpCall[acp.InitializeResponse](ctx, s, acp.AgentMethodInitialize, acp.InitializeRequest{
		ProtocolVersion: acp.ProtocolVersionNumber,
		ClientInfo:      &acp.Implementation{Name: "harness", Version: "1"},
	})
	if err != nil {
		return err
	}
	session, err := acpCall[acp.NewSessionResponse](ctx, s, acp.AgentMethodSessionNew, acp.NewSessionRequest{Cwd: req.Dir, McpServers: acpServers(req.MCP)})
	if err != nil {
		return err
	}
	if session.SessionId == "" {
		return errors.New("session/new: no sessionId")
	}
	if s.observer.Native != nil {
		if err := s.observer.Native(string(session.SessionId)); err != nil {
			return err
		}
	}
	// Model, effort and mode are whichever options the agent files under those
	// categories; running at a setting nobody asked for is worse than failing.
	want := map[acp.SessionConfigOptionCategory]string{
		acp.SessionConfigOptionCategoryMode:         acpModes[req.Harness],
		acp.SessionConfigOptionCategoryModel:        req.Model,
		acp.SessionConfigOptionCategoryThoughtLevel: req.Effort,
	}
	for _, o := range session.ConfigOptions {
		if o.Select == nil || o.Select.Category == nil || want[*o.Select.Category] == "" {
			continue
		}
		value := want[*o.Select.Category]
		delete(want, *o.Select.Category)
		_, err := acpCall[json.RawMessage](ctx, s, acp.AgentMethodSessionSetConfigOption, acp.SetSessionConfigOptionRequest{ValueId: &acp.SetSessionConfigOptionValueId{
			SessionId: session.SessionId, ConfigId: o.Select.Id, Value: acp.SessionConfigValueId(value),
		}})
		if err != nil {
			return err
		}
	}
	for category, value := range want {
		if value != "" {
			return fmt.Errorf("%s offers no %s option over ACP, so %q cannot be set", s.name, category, value)
		}
	}

	s.mu.Lock()
	s.id = string(session.SessionId)
	if s.observer.Prompt != nil {
		err = s.observer.Prompt()
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	result, err := acpCall[acp.PromptResponse](ctx, s, acp.AgentMethodSessionPrompt, acp.PromptRequest{
		SessionId: session.SessionId, Prompt: []acp.ContentBlock{acp.TextBlock(req.Prompt)},
	})
	s.stop = result.StopReason
	return err
}

func (s *acpSession) permission(p acp.RequestPermissionRequest) acp.RequestPermissionOutcome {
	var raw map[string]any
	if input, ok := p.ToolCall.RawInput.Value(); ok {
		_ = json.Unmarshal(input, &raw)
	}
	command := ""
	for _, key := range []string{"command", "cmd", "CommandLine"} {
		if v, ok := raw[key].(string); ok && v != "" {
			command = v
			break
		}
	}
	kinds := []acp.PermissionOptionKind{acp.PermissionOptionKindRejectOnce, acp.PermissionOptionKindRejectAlways}
	if s.approve != nil && s.approve(strings.TrimSpace(command)) {
		kinds = []acp.PermissionOptionKind{acp.PermissionOptionKindAllowOnce}
	}
	for _, o := range p.Options {
		for _, k := range kinds {
			if o.Kind == k {
				return acp.NewRequestPermissionOutcomeSelected(o.OptionId)
			}
		}
	}
	return acp.NewRequestPermissionOutcomeCancelled()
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

var ErrNotInstalled = errors.New("not installed")
