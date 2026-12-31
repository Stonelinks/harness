package harness_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/Stonelinks/harness"
	acp "github.com/coder/acp-go-sdk"
)

func TestDismissProviderForms(t *testing.T) {
	for _, provider := range []string{harness.Claude, harness.Kimi, harness.Codex, harness.Antigravity} {
		raw, err := os.ReadFile("internal/cli/testdata/forms/" + provider + ".json") //nolint:gosec // fixed fixtures
		if err != nil {
			t.Fatal(err)
		}
		raw, err = json.Marshal(json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		for _, action := range []string{"decline", "cancel"} {
			t.Run(provider+"/"+action, func(t *testing.T) {
				via := scripted(t, func(p peer) {
					p.handshake(false)
					prompt := p.read("session/prompt")
					p.send(`{"id":44,"method":"elicitation/create","params":{"mode":"form","sessionId":"s","message":"Choose","requestedSchema":%s}}`, raw)
					if answer := p.read(""); string(answer.ID) != "44" || !strings.Contains(string(answer.Result), `"action":"`+action+`"`) {
						t.Errorf("answer: %+v", answer)
					}
					p.respond(prompt, `{"stopReason":"end_turn"}`)
				})
				_, err := harness.ACPPrompt(t.Context(), harness.ACPRequest{Harness: "fixture", Via: via, Prompt: "go", RequestElicitation: func(_ context.Context, _ acp.CreateElicitationRequest) acp.CreateElicitationResponse {
					if action == "decline" {
						return acp.CreateElicitationResponse{Decline: &acp.CreateElicitationDecline{Action: action}}
					}
					return acp.CreateElicitationResponse{Cancel: &acp.CreateElicitationCancel{Action: action}}
				}})
				if err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// An upstream adapter can report success before its follow-up has even
// started. Do not collect an answer when delivery cannot be confirmed.
func TestRejectUnmanagedCodexForms(t *testing.T) {
	via := scripted(t, func(p peer) {
		init := p.read("initialize")
		if !strings.Contains(string(init.Params), `"formTurns":true`) || !strings.Contains(string(init.Params), `"keep":true`) {
			t.Errorf("capabilities %s", init.Params)
		}
		p.respond(init, `{"protocolVersion":1}`)
		p.respond(p.read("session/new"), `{"sessionId":"s"}`)
		p.read("session/prompt")
		p.send(`{"id":47,"method":"elicitation/create","params":{"sessionId":"s","message":"Choose","mode":"form","requestedSchema":{"type":"object","properties":{}},"_meta":{"codex":{"delivery":"async"}}}}`)
		_, _ = p.in.Token()
	})
	_, err := harness.ACPPrompt(t.Context(), harness.ACPRequest{Harness: harness.Codex, Via: via, Prompt: "go", ClientCapabilities: map[string]any{"elicitation": map[string]any{"form": map[string]any{"keep": true}}}, RequestElicitation: func(_ context.Context, _ acp.CreateElicitationRequest) acp.CreateElicitationResponse {
		t.Error("asked for answer without delivery support")
		return acp.CreateElicitationResponse{}
	}})
	if err == nil || !strings.Contains(err.Error(), "async form delivery") {
		t.Fatal(err)
	}
}
