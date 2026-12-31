package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	"github.com/Stonelinks/harness/internal/bundle"
	"github.com/Stonelinks/harness/internal/sshremote"
	acp "github.com/coder/acp-go-sdk"
)

// ACPPrompt runs an ACP turn and records it in CLI history.
func ACPPrompt(ctx context.Context, req harness.ACPRequest) (harness.ACPReply, error) {
	_, reply, err := FromEnv().ACPPrompt(ctx, req)
	return reply, err
}

// Prompt runs an ACP turn as the configuration says: checked against the
// bank, recorded, uploaded, and with the recall tool. It returns the turn's
// history ID, which names nothing when history is off.
func (c Config) Prompt(ctx context.Context, req harness.ACPRequest) (string, harness.ACPReply, error) {
	return c.PromptWithTitle(ctx, req, "")
}

// PromptWithTitle is Prompt with a label for the turn's session. An empty
// title derives one.
func (c Config) PromptWithTitle(ctx context.Context, req harness.ACPRequest, title string) (string, harness.ACPReply, error) {
	if err := c.Validate(); err != nil {
		return "", harness.ACPReply{}, err
	}
	if err := c.RequireMemory(ctx); err != nil {
		return "", harness.ACPReply{}, err
	}
	_, own := req.MCP["harness"]
	return c.acpPrompt(ctx, req, c.Recall && !own, title)
}

// ACPPrompt runs an ACP turn, recorded and uploaded as configured.
func (c Config) ACPPrompt(ctx context.Context, req harness.ACPRequest) (string, harness.ACPReply, error) {
	return c.acpPrompt(ctx, req, false, "")
}

func (c Config) acpPrompt(ctx context.Context, req harness.ACPRequest, recall bool, title string) (string, harness.ACPReply, error) {
	var host string
	if ssh, remote := req.Via.(interface{ SSHHost() string }); remote {
		if s, ok := req.Via.(*harness.SSH); ok && s == nil {
			return "", harness.ACPReply{}, errors.New("nil SSH transport")
		}
		host = ssh.SSHHost()
		if err := sshremote.Validate(host); err != nil {
			return "", harness.ACPReply{}, err
		}
		if !filepath.IsAbs(req.Dir) {
			return "", harness.ACPReply{}, fmt.Errorf("a remote session needs an absolute directory, got %q", req.Dir)
		}
	}
	dir, err := filepath.Abs(req.Dir)
	if err != nil {
		return "", harness.ACPReply{}, err
	}
	if c.Runtime != "" {
		switch via := req.Via.(type) {
		case nil:
			req.Via = harness.Local{Dir: dir, Runtime: c.Runtime}
		case harness.Local:
			if via.Runtime == "" {
				via.Runtime = c.Runtime
				req.Via = via
			}
		case harness.SSH:
			if via.Runtime == "" {
				via.Runtime = c.Runtime
				req.Via = via
			}
		case *harness.SSH:
			if via.Runtime == "" {
				copySSH := *via
				copySSH.Runtime = c.Runtime
				req.Via = &copySSH
			}
		}
	}
	start := newTurn(harness.Resolution{Harness: req.Harness, Model: req.Model, Effort: req.Effort}, dir, req.Prompt, false)
	if err := setTitle(start.Session, title); err != nil {
		return "", harness.ACPReply{}, err
	}
	start.Session.Host = host
	if recall {
		server := harness.Server{}
		if host == "" {
			server, err = c.RecallServer()
		} else {
			// The remote recall tool reaches this process's search through
			// a reverse forward, never the bank itself.
			var path string
			var flags []string
			var done func()
			path, flags, done, err = openCallback(start.Session.Id, c.Search, nil)
			if err == nil {
				defer done()
				ctx = sshremote.WithCallback(ctx, sshremote.Callback{Path: path, Flags: flags})
				server = harness.Server{Command: "harness", Args: []string{"mcp", "--no-delegate"},
					Env: map[string]string{GRPCAddrEnv: "unix:" + path, recallTurnEnv: start.Session.Id, MemoryBankEnv: "off"}}
			}
		}
		if err != nil {
			return "", harness.ACPReply{}, err
		}
		servers := map[string]harness.Server{"harness": server}
		maps.Copy(servers, req.MCP)
		req.MCP = servers
	}
	reply, err := c.recordTurn(ctx, start, false, nil, func(emit emitUpdate) (acp.StopReason, error) {
		return driveACP(ctx, start, req, emit)
	})
	return start.Session.Id, reply, err
}

// AgentTurn runs one turn of an agent over ACP in this process,
// recorded in history. A nil session starts a conversation; one from
// SavedSession continues it. yolo approves what the agent asks.
// title labels a new conversation; an empty one is derived.
func (m Manifest) AgentTurn(ctx context.Context, session *pb.Session, res harness.Resolution, dir, prompt string, yolo, chrome bool, systemPrompt, title string, observe func(*pb.Update)) (string, harness.ACPReply, error) {
	start := &pb.Start{Session: session, Prompt: prompt}
	if session == nil {
		dir, err := filepath.Abs(dir)
		if err != nil {
			return "", harness.ACPReply{}, err
		}
		start = newTurn(res, dir, prompt, yolo)
		if err := setTitle(start.Session, title); err != nil {
			return "", harness.ACPReply{}, err
		}
	}
	guarded := session == nil && !yolo
	turn, policy := m.bindTurn()
	if policy != nil {
		start.Session.Yolo = false
	}
	var denied atomic.Bool
	req := harness.ACPRequest{Chrome: chrome, SystemPrompt: systemPrompt, Approve: func(string) bool {
		if !start.Session.Yolo {
			denied.Store(true)
		}
		return start.Session.Yolo
	}}
	req.RequestElicitationRaw = elicitationHandler(ctx)
	if req.RequestElicitationRaw == nil {
		req.RequestElicitationRaw = noResponder
	}
	if guarded {
		if chrome || !m.SafeTools() {
			return "", harness.ACPReply{}, errors.New("safe ACP requires a new built-in task and only verified read-only stdio tools")
		}
		scratch, err := os.MkdirTemp("", "harness-safe-")
		if err != nil {
			return "", harness.ACPReply{}, err
		}
		defer func() { _ = os.RemoveAll(scratch) }()
		req.MCP = ReadTools()
		maps.Copy(req.MCP, turn.Servers)
		req.Via = harness.Local{Dir: start.Session.Dir, Wrap: func(cmd *exec.Cmd) error {
			_, err := ReadOnly.wrap(cmd, start.Session.Provider, scratch, true)
			return err
		}}
	} else if len(turn.Servers) > 0 {
		req.MCP = turn.Tools(start.Session.Yolo)
		req.Via = harness.Local{Dir: start.Session.Dir, Env: withoutManifest(os.Environ())}
	}
	if policy != nil {
		req.RequestPermission = func(ctx context.Context, p acp.RequestPermissionRequest) acp.RequestPermissionOutcome {
			if start.Session.Provider != harness.Claude {
				denied.Store(true)
				return acp.NewRequestPermissionOutcomeCancelled()
			}
			return policy.permission(ctx, p)
		}
	}
	reply, err := recordTurn(ctx, start, session != nil, observe, func(emit emitUpdate) (acp.StopReason, error) {
		if !guarded {
			return driveACP(ctx, start, req, emit)
		}
		var answered atomic.Bool
		stop, err := driveACP(ctx, start, req, func(u *pb.Update) error {
			// The isolated ACP profile is discarded at the end of this turn.
			if u.Native != "" {
				return nil
			}
			if u.Append != nil && strings.TrimSpace(u.Append.Body) != "" {
				answered.Store(true)
			}
			return emit(u)
		})
		if err == nil && stop == acp.StopReasonEndTurn && start.Session.Provider == harness.Antigravity && denied.Load() && !answered.Load() {
			return stop, errors.New("permission denied and no answer from antigravity")
		}
		return stop, err
	})
	if FromEnv().History == "" { // nothing was saved to continue
		return "", reply, err
	}
	return start.Session.Id, reply, err
}

// RecallServer is the MCP server that gives an agent the recall tool over this
// configuration's bank: the installed harness CLI, or the one in Config.Runtime.
func (c Config) RecallServer() (harness.Server, error) {
	if err := c.Validate(); err != nil {
		return harness.Server{}, err
	}
	var bin string
	var err error
	if c.Runtime != "" {
		binDir := bundle.Bin(c.Runtime)
		if binDir == "" {
			return harness.Server{}, fmt.Errorf("harness runtime %q has no bin directory", c.Runtime)
		}
		bin, err = exec.LookPath(filepath.Join(binDir, "harness"))
	} else {
		bin, err = exec.LookPath(harness.ResolveCommand("harness"))
	}
	if err != nil {
		return harness.Server{}, fmt.Errorf("the recall tool is served by the harness CLI: %w", err)
	}
	return harness.Server{Command: bin, Args: []string{"mcp", "--no-delegate"}, Env: map[string]string{MemoryBankEnv: c.Bank, recallTurnEnv: "off"}}, nil
}

func acpOutcome(stop acp.StopReason, err, ctxErr error) string {
	if err != nil {
		switch {
		case errors.Is(ctxErr, context.Canceled):
			return "cancelled"
		case errors.Is(ctxErr, context.DeadlineExceeded):
			return "timed_out"
		default:
			return "failed"
		}
	}
	switch stop {
	case acp.StopReasonEndTurn:
		return "succeeded"
	case acp.StopReasonCancelled, acp.StopReasonRefusal, acp.StopReasonMaxTokens, acp.StopReasonMaxTurnRequests:
		return string(stop)
	default:
		return "unknown"
	}
}

func driveACP(ctx context.Context, start *pb.Start, req harness.ACPRequest, emit emitUpdate) (acp.StopReason, error) {
	h := acpEvents{session: start.Session.Id, systemPrompt: req.SystemPrompt}
	req.Harness, req.Dir, req.Model, req.Effort, req.Prompt = start.Session.Provider, start.Session.Dir, start.Session.Model, start.Session.Effort, start.Prompt
	if start.Session.Native != "" { // a continued turn; otherwise keep the caller's ResumeID
		req.ResumeID = start.Session.Native
	}
	return harness.DriveACP(ctx, req, harness.ACPObserver{
		SessionID: start.Session.Id,
		Native:    func(id string) error { return emit(&pb.Update{Native: id}) },
		Prompt:    func() error { return emit(&pb.Update{Replace: []*pb.Event{h.event(h.sequence(), "user", req.Prompt)}}) },
		Update: func(raw json.RawMessage) error {
			u := h.update(raw)
			if u != nil {
				return emit(u)
			}
			return nil
		},
	})
}
