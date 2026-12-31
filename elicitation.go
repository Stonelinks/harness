package harness

import (
	"encoding/json"
	"errors"

	wire "github.com/Stonelinks/harness/acp"
	acp "github.com/coder/acp-go-sdk"
)

func (s *ACPSession) endElicitation(cause error) {
	s.elicitationMu.Lock()
	cancel := s.cancelElicitation
	s.elicitationCtx, s.cancelElicitation = nil, nil
	s.elicitationMu.Unlock()
	if cancel != nil {
		cancel(cause)
	}
}

func cancelledElicitation() acp.CreateElicitationResponse {
	return acp.CreateElicitationResponse{Cancel: &acp.CreateElicitationCancel{Action: "cancel"}}
}

func (s *ACPSession) requestElicitation(raw json.RawMessage) (any, *wire.Error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	typed, rawCallback := s.opts.RequestElicitation, s.opts.RequestElicitationRaw
	if typed == nil && rawCallback == nil {
		return nil, wire.MethodNotFound(acp.ClientMethodElicitationCreate)
	}
	var p acp.CreateElicitationRequest
	if err := json.Unmarshal(raw, &p); err != nil || p.Validate() != nil || p.Form == nil || p.Form.Mode != "form" || p.Form.RequestedSchema.Properties == nil || p.Form.Session == nil || p.Form.Session.SessionId == "" {
		return nil, &wire.Error{Code: -32602, Message: "invalid elicitation request"}
	}
	s.elicitationMu.Lock()
	ctx := s.elicitationCtx
	s.elicitationMu.Unlock()
	if s.ctx.Err() != nil || s.session == nil || s.text == nil || ctx == nil || ctx.Err() != nil || string(p.Form.Session.SessionId) != s.ID {
		return cancelledElicitation(), nil
	}
	if s.opts.Harness == Codex {
		var delivery struct {
			Delivery        string
			HarnessFormTurn bool
		}
		if json.Unmarshal(p.Form.Meta["codex"], &delivery) == nil && delivery.Delivery == "async" && !delivery.HarnessFormTurn {
			err := errors.New("this Codex adapter cannot confirm async form delivery; use the bundled adapter")
			s.cancel(err)
			return nil, &wire.Error{Code: -32603, Message: err.Error()}
		}
	}
	s.elicitationWG.Add(1)
	return wire.DeferredResponse(func() (any, *wire.Error) {
		defer s.elicitationWG.Done()
		if ctx.Err() != nil {
			return cancelledElicitation(), nil
		}
		var response acp.CreateElicitationResponse
		if rawCallback != nil {
			response = rawCallback(ctx, raw)
		} else {
			response = typed(ctx, p)
		}
		if ctx.Err() != nil {
			return cancelledElicitation(), nil
		}
		if !ValidElicitationResponse(response) {
			return nil, &wire.Error{Code: -32603, Message: "invalid elicitation response"}
		}
		return response, nil
	}), nil
}

// ValidElicitationResponse reports whether the reply selects exactly one matching action.
func ValidElicitationResponse(r acp.CreateElicitationResponse) bool {
	switch {
	case r.Accept != nil && r.Decline == nil && r.Cancel == nil && r.Other == nil:
		return r.Accept.Action == "accept"
	case r.Accept == nil && r.Decline != nil && r.Cancel == nil && r.Other == nil:
		return r.Decline.Action == "decline"
	case r.Accept == nil && r.Decline == nil && r.Cancel != nil && r.Other == nil:
		return r.Cancel.Action == "cancel"
	default:
		return false
	}
}
