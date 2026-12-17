package cli

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	acp "github.com/coder/acp-go-sdk"
)

// ACPPrompt runs a local turn and records it in CLI history.
func ACPPrompt(ctx context.Context, req harness.ACPRequest) (harness.ACPReply, error) {
	dir, err := filepath.Abs(req.Dir)
	if err != nil {
		return harness.ACPReply{}, err
	}
	start := newTurn(harness.Resolution{Harness: req.Harness, Model: req.Model, Effort: req.Effort}, dir, req.Prompt, false)
	return recordTurn(ctx, start, false, nil, func(emit emitUpdate) (acp.StopReason, error) {
		return driveACP(ctx, start, req, emit)
	})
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
	req.ResumeID = start.Session.Native // set only on a continued turn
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
