package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	acp "github.com/coder/acp-go-sdk"
)

// ACPPrompt runs a local turn and records it in CLI history.
func ACPPrompt(ctx context.Context, req harness.ACPRequest) (harness.ACPReply, error) {
	_, reply, err := FromEnv().ACPPrompt(ctx, req)
	return reply, err
}

// Prompt runs a local turn as the configuration says: checked against the
// bank, recorded, uploaded, and with the recall tool. It returns the turn's
// history ID, which names nothing when history is off.
func (c Config) Prompt(ctx context.Context, req harness.ACPRequest) (string, harness.ACPReply, error) {
	if err := c.Validate(); err != nil {
		return "", harness.ACPReply{}, err
	}
	if err := c.RequireMemory(ctx); err != nil {
		return "", harness.ACPReply{}, err
	}
	if _, own := req.MCP["harness"]; c.Recall && !own {
		server, err := c.RecallServer()
		if err != nil {
			return "", harness.ACPReply{}, err
		}
		servers := map[string]harness.Server{"harness": server}
		maps.Copy(servers, req.MCP)
		req.MCP = servers
	}
	return c.ACPPrompt(ctx, req)
}

// ACPPrompt runs a local turn, recorded and uploaded as configured.
func (c Config) ACPPrompt(ctx context.Context, req harness.ACPRequest) (string, harness.ACPReply, error) {
	dir, err := filepath.Abs(req.Dir)
	if err != nil {
		return "", harness.ACPReply{}, err
	}
	start := newTurn(harness.Resolution{Harness: req.Harness, Model: req.Model, Effort: req.Effort}, dir, req.Prompt, false)
	reply, err := c.recordTurn(ctx, start, false, nil, func(emit emitUpdate) (acp.StopReason, error) {
		return driveACP(ctx, start, req, emit)
	})
	return start.Session.Id, reply, err
}

// AgentTurn runs one turn of a registry agent over ACP in this process,
// recorded in history. A nil session starts a conversation; one from
// SavedSession continues it. yolo approves what the agent asks.
func AgentTurn(ctx context.Context, session *pb.Session, res harness.Resolution, dir, prompt string, yolo bool, observe func(*pb.Update)) (string, harness.ACPReply, error) {
	start := &pb.Start{Session: session, Prompt: prompt}
	if session == nil {
		dir, err := filepath.Abs(dir)
		if err != nil {
			return "", harness.ACPReply{}, err
		}
		start = newTurn(res, dir, prompt, yolo)
	}
	yolo = start.Session.Yolo
	reply, err := recordTurn(ctx, start, session != nil, observe, func(emit emitUpdate) (acp.StopReason, error) {
		return driveACP(ctx, start, harness.ACPRequest{Approve: func(string) bool { return yolo }}, emit)
	})
	return start.Session.Id, reply, err
}

// RecallServer is the MCP server that gives an agent the recall tool over this
// configuration's bank: the installed harness CLI, which serves it.
func (c Config) RecallServer() (harness.Server, error) {
	if err := c.Validate(); err != nil {
		return harness.Server{}, err
	}
	bin, err := exec.LookPath(harness.ResolveCommand("harness"))
	if err != nil {
		return harness.Server{}, fmt.Errorf("the recall tool is served by the harness CLI: %w", err)
	}
	return harness.Server{Command: bin, Args: []string{"mcp", "--no-delegate"}, Env: map[string]string{MemoryBankEnv: c.Bank}}, nil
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
	h := acpEvents{session: start.Session.Id}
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
