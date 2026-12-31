package harness_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Stonelinks/harness"
	acp "github.com/coder/acp-go-sdk"
)

const elicitationParams = `{"mode":"form","message":"Your name?","requestedSchema":{"type":"object","properties":{"name":{"type":"string"}}},"sessionId":"s"}`

func TestACPElicitationCapabilities(t *testing.T) {
	for _, callback := range []string{"none", "typed", "raw"} {
		t.Run(callback, func(t *testing.T) {
			caps := map[string]any{
				"elicitation": map[string]any{"url": map[string]any{}},
				"session":     map[string]any{"notices": map[string]any{}},
			}
			original := map[string]any{
				"elicitation": map[string]any{"url": map[string]any{}},
				"session":     map[string]any{"notices": map[string]any{}},
			}
			opts := harness.ACPSessionOptions{ClientCapabilities: caps, Via: scripted(t, func(p peer) {
				f := p.read("initialize")
				var params struct {
					Capabilities map[string]any `json:"clientCapabilities"`
				}
				if err := json.Unmarshal(f.Params, &params); err != nil {
					t.Error(err)
				}
				want := original
				if callback != "none" {
					want = map[string]any{
						"elicitation": map[string]any{"form": map[string]any{}, "url": map[string]any{}},
						"session":     map[string]any{"notices": map[string]any{}},
					}
				}
				if !reflect.DeepEqual(params.Capabilities, want) {
					t.Errorf("clientCapabilities = %#v, want %#v", params.Capabilities, want)
				}
				p.respond(f, `{}`)
				p.respond(p.read("session/new"), `{"sessionId":"s"}`)
			})}
			answer := func(context.Context, acp.CreateElicitationRequest) acp.CreateElicitationResponse {
				return acp.CreateElicitationResponse{Decline: &acp.CreateElicitationDecline{Action: "decline"}}
			}
			switch callback {
			case "typed":
				opts.RequestElicitation = answer
			case "raw":
				opts.RequestElicitationRaw = func(context.Context, json.RawMessage) acp.CreateElicitationResponse {
					return acp.CreateElicitationResponse{Decline: &acp.CreateElicitationDecline{Action: "decline"}}
				}
			}
			s, err := harness.OpenACPSession(t.Context(), opts)
			if err != nil {
				t.Fatal(err)
			}
			_ = s.Close()
			if !reflect.DeepEqual(caps, original) {
				t.Errorf("caller's capabilities changed to %#v", caps)
			}
		})
	}
}

func TestACPElicitationResponses(t *testing.T) {
	rawParams := strings.TrimSuffix(elicitationParams, "}") + `,"_meta":{"private":"preserved"}}`
	for _, c := range []struct {
		name   string
		params string
		action string
		raw    bool
		drive  bool
	}{
		{name: "typed accept", params: elicitationParams, action: "accept"},
		{name: "raw accept preserves meta", params: rawParams, action: "accept", raw: true, drive: true},
		{name: "decline", params: elicitationParams, action: "decline"},
		{name: "cancel", params: elicitationParams, action: "cancel", raw: true, drive: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			response := cancelledResponse()
			var wantContent map[string]string
			switch c.action {
			case "accept":
				wantContent = map[string]string{"name": "Ada"}
				response = acp.CreateElicitationResponse{Accept: &acp.CreateElicitationAccept{
					Action: "accept", Content: map[string]acp.ElicitationContentValue{"name": acp.NewElicitationContentValueString("Ada")},
				}}
			case "decline":
				response = acp.CreateElicitationResponse{Decline: &acp.CreateElicitationDecline{Action: "decline"}}
			}
			opts := harness.ACPSessionOptions{Via: scripted(t, func(p peer) {
				p.handshake(false)
				prompt := p.read("session/prompt")
				p.send(`{"id":"elicit","method":"elicitation/create","params":%s}`, c.params)
				f := p.read("")
				var got struct {
					Action  string
					Content map[string]string
				}
				if string(f.ID) != `"elicit"` || f.Error != nil || json.Unmarshal(f.Result, &got) != nil || got.Action != c.action || !reflect.DeepEqual(got.Content, wantContent) {
					t.Errorf("elicitation reply = %+v", f)
				}
				p.respond(prompt, `{"stopReason":"end_turn"}`)
			})}
			opts.RequestElicitation = func(_ context.Context, r acp.CreateElicitationRequest) acp.CreateElicitationResponse {
				if c.raw {
					t.Error("raw callback did not take precedence")
				}
				if r.Form == nil || r.Form.Session == nil || string(r.Form.Session.SessionId) != "s" || r.Form.Session.ToolCallId != nil || r.Form.Message != "Your name?" {
					t.Errorf("decoded request = %#v", r)
				}
				return response
			}
			if c.raw {
				opts.RequestElicitationRaw = func(_ context.Context, raw json.RawMessage) acp.CreateElicitationResponse {
					if string(raw) != c.params {
						t.Errorf("raw params = %s", raw)
					}
					return response
				}
			}
			if c.drive {
				_, err := harness.DriveACP(t.Context(), harness.ACPRequest{
					Via: opts.Via, RequestElicitation: opts.RequestElicitation, RequestElicitationRaw: opts.RequestElicitationRaw,
				}, harness.ACPObserver{})
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			s, err := harness.OpenACPSession(t.Context(), opts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			if _, err := s.Prompt(t.Context(), "go"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestACPElicitationNoCallback(t *testing.T) {
	s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{Via: scripted(t, func(p peer) {
		p.handshake(false)
		prompt := p.read("session/prompt")
		p.send(`{"id":"elicit","method":"elicitation/create","params":%s}`, elicitationParams)
		f := p.read("")
		if f.Error == nil || f.Error.Code != -32601 {
			t.Errorf("no-callback reply = %+v", f)
		}
		p.respond(prompt, `{"stopReason":"end_turn"}`)
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.Prompt(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
}

func TestACPElicitationValidation(t *testing.T) {
	s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{
		Via: scripted(t, func(p peer) {
			p.handshake(false)
			prompt := p.read("session/prompt")
			for _, params := range []string{
				elicitationParams,
				`{"mode":"url","message":"private-user-data","url":"https://invalid","requestId":"r"}`,
				strings.Replace(elicitationParams, `"s"}`, `"other"}`, 1),
			} {
				p.send(`{"id":"elicit","method":"elicitation/create","params":%s}`, params)
				f := p.read("")
				switch {
				case params == elicitationParams:
					if f.Error == nil || f.Error.Code != -32603 || strings.Contains(f.Error.Message, "private-user-data") {
						t.Errorf("invalid response reply = %+v", f)
					}
				case strings.Contains(params, "private-user-data"):
					if f.Error == nil || f.Error.Code != -32602 || strings.Contains(f.Error.Message, "private-user-data") {
						t.Errorf("invalid request reply = %+v", f)
					}
				default:
					if f.Error != nil || !strings.Contains(string(f.Result), `"action":"cancel"`) {
						t.Errorf("foreign session reply = %+v", f)
					}
				}
			}
			p.respond(prompt, `{"stopReason":"end_turn"}`)
		}),
		RequestElicitation: func(_ context.Context, r acp.CreateElicitationRequest) acp.CreateElicitationResponse {
			if r.Form != nil && r.Form.Session != nil && string(r.Form.Session.SessionId) != "s" {
				t.Error("foreign session reached callback")
			}
			return acp.CreateElicitationResponse{Accept: &acp.CreateElicitationAccept{Action: "private-user-data"}}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.Prompt(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
}

func TestACPElicitationBlockedCallbackKeepsServing(t *testing.T) {
	started, updated, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{
		Via: scripted(t, func(p peer) {
			p.handshake(false)
			prompt := p.read("session/prompt")
			p.send(`{"id":"elicit","method":"elicitation/create","params":%s}`, elicitationParams)
			<-started
			p.update("s", "while waiting")
			p.send(`{"id":"other","method":"fs/read_text_file","params":{}}`)
			if f := p.read(""); string(f.ID) != `"other"` || f.Error == nil || f.Error.Code != -32601 {
				t.Errorf("concurrent request reply = %+v", f)
			}
			<-updated
			close(release)
			if f := p.read(""); string(f.ID) != `"elicit"` || f.Error != nil || !strings.Contains(string(f.Result), `"action":"accept"`) {
				t.Errorf("elicitation reply = %+v", f)
			}
			p.respond(prompt, `{"stopReason":"end_turn"}`)
		}),
		OnUpdate: func(acp.SessionUpdate) { close(updated) },
		RequestElicitation: func(context.Context, acp.CreateElicitationRequest) acp.CreateElicitationResponse {
			close(started)
			<-release
			return acp.CreateElicitationResponse{Accept: &acp.CreateElicitationAccept{Action: "accept"}}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.Prompt(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
}

func TestACPElicitationCancellation(t *testing.T) {
	for _, end := range []string{"cancel", "prompt context", "EOF", "close"} {
		t.Run(end, func(t *testing.T) {
			started, stopped := make(chan struct{}), make(chan struct{})
			ctx, cancelPrompt := context.WithCancel(t.Context())
			defer cancelPrompt()
			s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{
				Via: scripted(t, func(p peer) {
					p.handshake(false)
					prompt := p.read("session/prompt")
					p.send(`{"id":"elicit","method":"elicitation/create","params":%s}`, elicitationParams)
					if end == "EOF" {
						<-started
						return
					}
					// The form reply can beat session/cancel or transport shutdown.
					var notification, reply bool
					for !notification || !reply {
						var f packet
						err := p.in.Decode(&f)
						if errors.Is(err, io.EOF) && end != "cancel" {
							return
						}
						if err != nil {
							t.Error(err)
							return
						}
						switch {
						case end == "cancel" && !notification && f.Method == "session/cancel":
							notification = true
						case !reply && string(f.ID) == `"elicit"` && f.Error == nil && strings.Contains(string(f.Result), `"action":"cancel"`):
							reply = true
						default:
							t.Errorf("unexpected packet on cancellation: %+v", f)
							return
						}
					}
					p.respond(prompt, `{"stopReason":"cancelled"}`)
				}),
				RequestElicitation: func(ctx context.Context, _ acp.CreateElicitationRequest) acp.CreateElicitationResponse {
					close(started)
					<-ctx.Done()
					close(stopped)
					return acp.CreateElicitationResponse{}
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			prompted := make(chan error, 1)
			go func() {
				turn, err := s.Prompt(ctx, "go")
				if end == "cancel" && (err != nil || turn.StopReason != acp.StopReasonCancelled) {
					err = errors.New("unexpected cancellation result")
				}
				prompted <- err
			}()
			<-started
			switch end {
			case "cancel":
				if err := s.Cancel(); err != nil {
					t.Fatal(err)
				}
			case "prompt context":
				cancelPrompt()
			case "close":
				_ = s.Close()
			}
			err = <-prompted
			if end == "cancel" && err != nil {
				t.Error(err)
			}
			if end == "prompt context" && !errors.Is(err, context.Canceled) {
				t.Errorf("prompt context error = %v", err)
			}
			if end != "cancel" && err == nil {
				t.Error("prompt unexpectedly succeeded")
			}
			<-stopped
			select {
			case <-s.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("session did not finish after callback")
			}
		})
	}
}

func cancelledResponse() acp.CreateElicitationResponse {
	return acp.CreateElicitationResponse{Cancel: &acp.CreateElicitationCancel{Action: "cancel"}}
}
