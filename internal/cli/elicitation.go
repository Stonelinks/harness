package cli

import (
	"context"
	"encoding/json"

	acp "github.com/coder/acp-go-sdk"
)

type elicitationKey struct{}

type askForm = func(context.Context, json.RawMessage) acp.CreateElicitationResponse

// WithElicitation routes this caller's delegated forms back to it. The handler
// may run concurrently and must return when its context ends.
func WithElicitation(ctx context.Context, ask func(context.Context, json.RawMessage) acp.CreateElicitationResponse) context.Context {
	return context.WithValue(ctx, elicitationKey{}, ask)
}

func elicitationHandler(ctx context.Context) askForm {
	ask, _ := ctx.Value(elicitationKey{}).(askForm)
	return ask
}

func noResponder(context.Context, json.RawMessage) acp.CreateElicitationResponse {
	return acp.CreateElicitationResponse{Decline: &acp.CreateElicitationDecline{
		Action: "decline", Meta: acp.Meta{"harness": json.RawMessage(`{"reason":"no_responder"}`)},
	}}
}
