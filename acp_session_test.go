package harness_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Stonelinks/harness"
	wire "github.com/Stonelinks/harness/acp"
	acp "github.com/coder/acp-go-sdk"
)

type hookedConn struct{ net.Conn }

func (c hookedConn) Connect(context.Context, string) (io.ReadWriteCloser, error) { return c.Conn, nil }

type packet struct {
	ID     json.RawMessage
	Method string
	Params json.RawMessage
	Result json.RawMessage
	Error  *wire.Error
}

type peer struct {
	t   *testing.T
	in  *json.Decoder
	out io.Writer
}

func scripted(t *testing.T, script func(peer)) harness.Transport {
	t.Helper()
	client, agent := net.Pipe()
	if err := agent.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = agent.Close() }()
		script(peer{t, json.NewDecoder(agent), agent})
	}()
	t.Cleanup(func() {
		// The script sees EOF. Closing agent here too could make a read that has
		// not begun yet report a closed pipe instead.
		_ = client.Close()
		<-done
	})
	return hookedConn{client}
}

func (p peer) read(method string) packet {
	p.t.Helper()
	var f packet
	if err := p.in.Decode(&f); err != nil || f.Method != method {
		p.t.Errorf("reading %q: got %+v, err %v", method, f, err)
	}
	return f
}

func (p peer) send(format string, args ...any) {
	p.t.Helper()
	if _, err := fmt.Fprintf(p.out, format+"\n", args...); err != nil {
		p.t.Error(err)
	}
}

func (p peer) respond(f packet, raw string) {
	p.send(`{"id":%s,"result":%s}`, f.ID, raw)
}

func (p peer) handshake(resume bool) {
	p.respond(p.read("initialize"), `{"protocolVersion":1,"adapterField":123}`)
	if resume {
		f := p.read("session/resume")
		if !strings.Contains(string(f.Params), `"sessionId":"s"`) {
			p.t.Errorf("resume params = %s", f.Params)
		}
		p.respond(f, `{"actualModel":"reported"}`)
		return
	}
	p.respond(p.read("session/new"), `{"sessionId":"s"}`)
}

func (p peer) update(id, text string) {
	p.send(`{"method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%q},"providerField":4}}}`, id, text)
}

func (p peer) permission(id, want string) {
	p.send(`{"id":"perm","method":"session/request_permission","params":{"sessionId":%q,"toolCall":{"toolCallId":"t","rawInput":{"command":"inspect"}},"options":[{"kind":"allow_once","optionId":"yes"},{"kind":"reject_once","optionId":"no"}]}}`, id)
	f := p.read("")
	if string(f.ID) != `"perm"` || !strings.Contains(string(f.Result), `"optionId":"`+want+`"`) {
		p.t.Errorf("permission for %s = %s, err %v", id, f.Result, f.Error)
	}
}

func TestReusableACPSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	var events []string
	opts := harness.ACPSessionOptions{
		Harness: "fixture", ResumeID: "s",
		Via: scripted(t, func(p peer) {
			p.handshake(true)
			first := p.read("session/prompt")
			p.update("other", "foreign")
			p.permission("other", "no")
			p.update("s", "one")
			p.permission("s", "yes")
			p.send(`{"method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"future_usage","actualCost":12}}}`)
			p.respond(first, `{"stopReason":"end_turn","usage":{"output":42}}`)
			second := p.read("session/prompt")
			p.update("s", "two")
			p.respond(second, `{"stopReason":"max_tokens"}`)
		}),
		OnRawUpdate: func(raw json.RawMessage) error {
			switch {
			case strings.Contains(string(raw), `"providerField":4`):
				events = append(events, "raw")
			case strings.Contains(string(raw), `"actualCost":12`):
				events = append(events, "cost")
			default:
				t.Errorf("unexpected raw update %s", raw)
			}
			return nil
		},
		OnUpdate: func(u acp.SessionUpdate) {
			if chunk := u.AgentMessageChunk; chunk != nil {
				events = append(events, chunk.Content.Text.Text)
			}
		},
		RequestPermission: func(_ context.Context, r acp.RequestPermissionRequest) acp.RequestPermissionOutcome {
			events = append(events, "tool "+string(r.ToolCall.ToolCallId))
			return acp.NewRequestPermissionOutcomeSelected("yes")
		},
	}
	s, err := harness.OpenACPSession(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if s.ID != "s" || string(s.OpenResult) != `{"actualModel":"reported"}` || !strings.Contains(string(s.InitializeResult), "adapterField") {
		t.Fatalf("open = %q, %s, %s", s.ID, s.InitializeResult, s.OpenResult)
	}
	first, err := s.Prompt(t.Context(), "first")
	if err != nil || first.Text != "one" || first.StopReason != acp.StopReasonEndTurn || !strings.Contains(string(first.Raw), `"output":42`) {
		t.Fatalf("first turn = %+v, %v", first, err)
	}
	second, err := s.Prompt(t.Context(), "second")
	if err != nil || second.Text != "two" || second.StopReason != acp.StopReasonMaxTokens {
		t.Fatalf("second turn = %+v, %v", second, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(events, []string{"raw", "one", "tool t", "cost", "raw", "two"}) {
		t.Errorf("callbacks = %v", events)
	}
	if _, err := s.Prompt(t.Context(), "closed"); !errors.Is(err, wire.ErrClosed) {
		t.Errorf("prompt after Close = %v", err)
	}
	if files, err := os.ReadDir(home); err != nil || len(files) != 0 {
		t.Errorf("session wrote to HOME: %v, %v", files, err)
	}
}

func TestACPChromeWire(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run(fmt.Sprintf("resume=%v", resume), func(t *testing.T) {
			opts := harness.ACPSessionOptions{Harness: harness.Claude, Chrome: true, Via: scripted(t, func(p peer) {
				p.respond(p.read("initialize"), `{}`)
				method := "session/new"
				if resume {
					method = "session/resume"
				}
				f := p.read(method)
				var params struct {
					Meta struct {
						ClaudeCode struct {
							Options struct {
								ExtraArgs map[string]any `json:"extraArgs"`
							} `json:"options"`
						} `json:"claudeCode"`
					} `json:"_meta"`
				}
				if err := json.Unmarshal(f.Params, &params); err != nil {
					t.Fatal(err)
				}
				if chrome, ok := params.Meta.ClaudeCode.Options.ExtraArgs["chrome"]; !ok || chrome != nil {
					t.Errorf("chrome extraArg = %#v, present %v; want null", chrome, ok)
				}
				p.respond(f, `{"sessionId":"s","configOptions":[{"type":"select","id":"p","name":"Mode","category":"mode","currentValue":"auto","options":[]}]}`)
				p.respond(p.read("session/set_config_option"), `{}`)
				if !resume {
					p.respond(p.read("session/prompt"), `{"stopReason":"end_turn"}`)
				}
			})}
			if resume {
				opts.ResumeID = "s"
				s, err := harness.OpenACPSession(t.Context(), opts)
				if err != nil {
					t.Fatal(err)
				}
				_ = s.Close()
			} else {
				_, err := harness.ACPPrompt(t.Context(), harness.ACPRequest{Harness: opts.Harness, Chrome: opts.Chrome, Via: opts.Via})
				if err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	if _, err := harness.ACPPrompt(t.Context(), harness.ACPRequest{Harness: harness.Codex, Chrome: true}); err == nil || !strings.Contains(err.Error(), "local Claude") {
		t.Errorf("chrome on codex: %v", err)
	}
}

func TestACPSessionSteeringSupport(t *testing.T) {
	for _, c := range []struct {
		raw              string
		supported, known bool
	}{
		{`{"_meta":{"steering":{"supported":true}}}`, true, true},
		{`{"_meta":{"steering":{"supported":false}}}`, false, true},
		{`{"protocolVersion":1}`, false, false},
		{`{"_meta":{"steering":{}}}`, false, false},
		{`{"_meta":{"steering":{"supported":"yes"}}}`, false, false},
		{`{"_meta":{"steering":true}}`, false, false},
		{`not json`, false, false},
	} {
		s := &harness.ACPSession{InitializeResult: json.RawMessage(c.raw)}
		if supported, known := s.SteeringSupport(); supported != c.supported || known != c.known {
			t.Errorf("%q = %v, %v, want %v, %v", c.raw, supported, known, c.supported, c.known)
		}
	}
}

func TestACPSessionSupportsImages(t *testing.T) {
	for _, c := range []struct {
		raw  string
		want bool
	}{
		{`{"agentCapabilities":{"promptCapabilities":{"image":true}}}`, true},
		{`{"agentCapabilities":{"promptCapabilities":{"image":false}}}`, false},
		{`{"agentCapabilities":{"promptCapabilities":{}}}`, false},
		{`{"agentCapabilities":{"promptCapabilities":{"image":"true"}}}`, false},
		{`{"agentCapabilities":{}}`, false},
		{`not json`, false},
	} {
		s := &harness.ACPSession{InitializeResult: json.RawMessage(c.raw)}
		if got := s.SupportsImages(); got != c.want {
			t.Errorf("%q = %v, want %v", c.raw, got, c.want)
		}
	}
}

func TestACPSessionPromptWithImages(t *testing.T) {
	for _, resume := range []bool{false, true} {
		t.Run(fmt.Sprintf("resume=%v", resume), func(t *testing.T) {
			received := make(chan struct{})
			resumeID := ""
			if resume {
				resumeID = "s"
			}
			s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{
				SystemPrompt: "be brief",
				ResumeID:     resumeID,
				Via: scripted(t, func(p peer) {
					p.respond(p.read("initialize"), `{"agentCapabilities":{"promptCapabilities":{"image":true}}}`)
					method := "session/new"
					if resume {
						method = "session/resume"
					}
					p.respond(p.read(method), `{"sessionId":"s"}`)
					first := p.read("session/prompt")
					var params struct {
						Prompt []map[string]string `json:"prompt"`
					}
					if err := json.Unmarshal(first.Params, &params); err != nil {
						p.t.Fatal(err)
					}
					wantText := "be brief\n\nlook"
					if resume {
						wantText = "look"
					}
					if len(params.Prompt) != 3 || params.Prompt[0]["type"] != "text" || params.Prompt[0]["text"] != wantText ||
						params.Prompt[1]["type"] != "image" || params.Prompt[1]["mimeType"] != "image/test" || params.Prompt[1]["data"] != "AAE=" ||
						params.Prompt[2]["type"] != "image" || params.Prompt[2]["mimeType"] != "image/other" || params.Prompt[2]["data"] != "/w==" {
						p.t.Errorf("image prompt = %s", first.Params)
					}
					p.update("s", "partial")
					close(received)
					p.respond(p.read("_session/steering"), `{"outcome":"injected"}`)
					if f := p.read("session/cancel"); len(f.ID) != 0 {
						p.t.Errorf("cancel carried an id: %s", f.ID)
					}
					p.respond(first, `{"stopReason":"cancelled"}`)
					second := p.read("session/prompt")
					params.Prompt = nil
					if err := json.Unmarshal(second.Params, &params); err != nil {
						p.t.Fatal(err)
					}
					if len(params.Prompt) != 1 || params.Prompt[0]["type"] != "text" || params.Prompt[0]["text"] != "next" {
						p.t.Errorf("empty image prompt = %s", second.Params)
					}
					p.update("s", "done")
					p.respond(second, `{"stopReason":"end_turn"}`)
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			if !s.SupportsImages() {
				t.Fatal("explicit image capability not reported")
			}
			images := []harness.ACPImage{{MIMEType: "image/test", Data: []byte{0, 1}}, {MIMEType: "image/other", Data: []byte{255}}}
			first := make(chan struct {
				turn harness.ACPTurn
				err  error
			}, 1)
			go func() {
				turn, err := s.PromptWithImages(t.Context(), "look", images)
				first <- struct {
					turn harness.ACPTurn
					err  error
				}{turn, err}
			}()
			<-received
			if _, err := s.PromptWithImages(t.Context(), "overlap", images); err == nil {
				t.Fatal("accepted an overlapping image prompt")
			}
			if outcome, err := s.Steer(t.Context(), "steer"); err != nil || outcome != "injected" {
				t.Fatalf("steer = %q, %v", outcome, err)
			}
			if err := s.Cancel(); err != nil {
				t.Fatal(err)
			}
			result := <-first
			if result.err != nil || result.turn.Text != "partial" || result.turn.StopReason != acp.StopReasonCancelled {
				t.Fatalf("image turn = %+v, %v", result.turn, result.err)
			}
			turn, err := s.PromptWithImages(t.Context(), "next", []harness.ACPImage{})
			if err != nil || turn.Text != "done" || turn.StopReason != acp.StopReasonEndTurn {
				t.Fatalf("empty image turn = %+v, %v", turn, err)
			}
		})
	}
}

func TestACPSessionImageValidation(t *testing.T) {
	for _, c := range []struct {
		name, init, want string
		images           []harness.ACPImage
	}{
		{name: "unsupported", init: `{}`, want: "does not support", images: []harness.ACPImage{{MIMEType: "image/test", Data: []byte("raw-secret")}}},
		{name: "empty MIME", init: `{"agentCapabilities":{"promptCapabilities":{"image":true}}}`, want: "empty MIME type", images: []harness.ACPImage{{Data: []byte("raw-secret")}}},
		{name: "blank MIME", init: `{"agentCapabilities":{"promptCapabilities":{"image":true}}}`, want: "empty MIME type", images: []harness.ACPImage{{MIMEType: " ", Data: []byte("raw-secret")}}},
		{name: "malformed MIME", init: `{"agentCapabilities":{"promptCapabilities":{"image":true}}}`, want: "invalid MIME type", images: []harness.ACPImage{{MIMEType: "not a MIME", Data: []byte("raw-secret")}}},
		{name: "non-image MIME", init: `{"agentCapabilities":{"promptCapabilities":{"image":true}}}`, want: "non-image MIME type", images: []harness.ACPImage{{MIMEType: "text/plain", Data: []byte("raw-secret")}}},
		{name: "empty data", init: `{"agentCapabilities":{"promptCapabilities":{"image":true}}}`, want: "has no data", images: []harness.ACPImage{{MIMEType: "image/test"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{Via: scripted(t, func(p peer) {
				p.respond(p.read("initialize"), c.init)
				p.respond(p.read("session/new"), `{"sessionId":"s"}`)
				if _, err := p.in.Token(); !errors.Is(err, io.EOF) {
					p.t.Errorf("invalid image was transmitted: %v", err)
				}
			})})
			if err != nil {
				t.Fatal(err)
			}
			turn, err := s.PromptWithImages(t.Context(), "look", c.images)
			if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "raw-secret") || turn.Text != "" {
				t.Fatalf("validation = %+v, %v", turn, err)
			}
			_ = s.Close()
		})
	}
}

func TestACPSessionImageErrorIsRedacted(t *testing.T) {
	s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{Via: scripted(t, func(p peer) {
		p.respond(p.read("initialize"), `{"agentCapabilities":{"promptCapabilities":{"image":true}}}`)
		p.respond(p.read("session/new"), `{"sessionId":"s"}`)
		f := p.read("session/prompt")
		p.send(`{"id":%s,"error":{"code":-32055,"message":"raw-secret encoded-secret","data":{"raw":"raw-secret","encoded":"encoded-secret"}}}`, f.ID)
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	_, err = s.PromptWithImages(t.Context(), "look", []harness.ACPImage{{MIMEType: "image/test", Data: []byte("raw-secret")}})
	var rpc *wire.Error
	if !errors.As(err, &rpc) || rpc.Code != -32055 || rpc.Message != "image prompt failed" || len(rpc.Data) != 0 {
		t.Fatalf("image RPC error = %#v, %v", rpc, err)
	}
	if err.Error() != "session/prompt: image prompt failed" || strings.Contains(err.Error(), "raw-secret") || strings.Contains(err.Error(), "encoded-secret") {
		t.Fatalf("image error leaked input: %v", err)
	}
}

func TestACPSessionSteerAndCancel(t *testing.T) {
	active := make(chan struct{})
	s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{Via: scripted(t, func(p peer) {
		p.handshake(false)
		p.read("session/cancel") // cancelling while idle must still allow the first turn
		first := p.read("session/prompt")
		p.permission("s", "no")
		close(active)
		p.respond(p.read("_session/steering"), `{"outcome":"injected"}`)
		f := p.read("session/cancel")
		if len(f.ID) != 0 {
			t.Errorf("cancel carried an id: %s", f.ID)
		}
		p.respond(first, `{"stopReason":"cancelled"}`)
		p.respond(p.read("session/prompt"), `{"stopReason":"end_turn"}`)
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.Cancel(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		result, err := s.Prompt(t.Context(), "first")
		if err == nil && result.StopReason != acp.StopReasonCancelled {
			err = fmt.Errorf("cancelled turn = %+v", result)
		}
		done <- err
	}()
	<-active
	if s.AbortBeforeFirstPrompt() {
		t.Fatal("aborted an already submitted prompt")
	}
	if _, err := s.Prompt(t.Context(), "overlap"); err == nil {
		t.Fatal("accepted an overlapping prompt")
	}
	if out, err := s.Steer(t.Context(), "steer"); err != nil || out != "injected" {
		t.Fatalf("steer = %q, %v", out, err)
	}
	if err := s.Cancel(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if turn, err := s.Prompt(t.Context(), "next"); err != nil || turn.StopReason != acp.StopReasonEndTurn {
		t.Fatalf("prompt after cancellation = %+v, %v", turn, err)
	}
}

func TestACPObserverErrors(t *testing.T) {
	want := errors.New("observer failed")
	for _, stage := range []string{"native", "prompt", "update"} {
		t.Run(stage, func(t *testing.T) {
			var seen []string
			observe := func(s string) error {
				seen = append(seen, s)
				if s == stage {
					return want
				}
				return nil
			}
			req := harness.ACPRequest{Via: scripted(t, func(p peer) {
				p.handshake(false)
				if stage == "update" {
					p.read("session/prompt")
					p.update("wrong", "foreign")
					p.update("s", "accepted")
				}
			}), OnUpdate: func(acp.SessionUpdate) { t.Error("typed update after observer failure") }}
			_, err := harness.DriveACP(t.Context(), req, harness.ACPObserver{
				Native: func(string) error { return observe("native") },
				Prompt: func() error { return observe("prompt") },
				Update: func(json.RawMessage) error { return observe("update") },
			})
			calls := []string{"native", "prompt", "update"}
			if !errors.Is(err, want) || !slices.Equal(seen, calls[:slices.Index(calls, stage)+1]) {
				t.Fatalf("callbacks = %v, err %v", seen, err)
			}
		})
	}
}

func TestACPSessionRetryRejectedTurn(t *testing.T) {
	s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{Via: scripted(t, func(p peer) {
		p.handshake(false)
		first := p.read("session/prompt")
		p.send(`{"id":%s,"error":{"code":-32001,"message":"busy","data":{"active":true}}}`, first.ID)
		second := p.read("session/prompt")
		if !strings.Contains(string(second.Params), `"text":"next"`) {
			t.Errorf("retried without caller input: %s", second.Params)
		}
		p.respond(second, `{"stopReason":"end_turn"}`)
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	var rpc *wire.Error
	if _, err := s.Prompt(t.Context(), "first"); !errors.As(err, &rpc) || rpc.Code != -32001 || string(rpc.Data) != `{"active":true}` || err.Error() != "session/prompt: busy" {
		t.Fatalf("prompt error = %v", err)
	}
	if _, err := s.Prompt(t.Context(), "next"); err != nil {
		t.Fatal(err)
	}
}

func TestACPSessionPromptContext(t *testing.T) {
	received := make(chan struct{})
	s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{
		Via: scripted(t, func(p peer) {
			p.handshake(false)
			f := p.read("session/prompt")
			if !strings.Contains(string(f.Params), `"text":"started"`) {
				t.Errorf("unexpected prompt %s", f.Params)
			}
			p.update("s", "partial")
			if _, err := p.in.Token(); !errors.Is(err, io.EOF) {
				t.Errorf("abandoned turn kept its transport: %v", err)
			}
		}),
		OnUpdate: func(acp.SessionUpdate) { close(received) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Prompt(ctx, "already cancelled"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		turn, err := s.Prompt(ctx, "started")
		if turn.Text != "partial" {
			t.Errorf("abandoned turn text = %q", turn.Text)
		}
		done <- err
	}()
	<-received
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := s.Prompt(t.Context(), "retry"); !errors.Is(err, context.Canceled) {
		t.Fatalf("retried on a session with an unconfirmed turn: %v", err)
	}
}

func TestACPPublicPackageDependencies(t *testing.T) {
	const base = "github.com/Stonelinks/harness"
	const deps = `{{if or (not .Standard) (eq .ImportPath "database/sql")}}{{.ImportPath}}{{end}}`
	for _, pkg := range []string{base + "/acp", base} {
		out, err := exec.Command("go", "list", "-deps", "-f", deps, pkg).CombinedOutput() //nolint:gosec // pkg is one of the two package paths listed here
		if err != nil {
			t.Fatalf("go list %s: %s, %v", pkg, out, err)
		}
		for _, dep := range strings.Fields(string(out)) {
			if dep == pkg || dep == base+"/acp" {
				continue
			}
			if pkg != base || dep == "database/sql" || dep == base+"/internal/cli" || dep == base+"/internal/store" || dep == base+"/harness/v1" || strings.Contains(dep, "sqlite") || strings.HasPrefix(dep, "google.golang.org/grpc") {
				t.Errorf("%s pulls in %s", pkg, dep)
			}
		}
	}
}

func TestACPSessionMetaWire(t *testing.T) {
	original := func() map[string]any {
		return map[string]any{"claudeCode": map[string]any{
			"options":            map[string]any{"allowedTools": []any{"Read"}, "extraArgs": map[string]any{"x": "1"}},
			"emitRawSDKMessages": true,
		}, "other": 1}
	}
	for _, resume := range []bool{false, true} {
		t.Run(fmt.Sprintf("resume=%v", resume), func(t *testing.T) {
			meta := original()
			opts := harness.ACPSessionOptions{Harness: harness.Claude, Chrome: true, Meta: meta, Via: scripted(t, func(p peer) {
				p.respond(p.read("initialize"), `{}`)
				method := "session/new"
				if resume {
					method = "session/resume"
				}
				f := p.read(method)
				var params struct {
					Meta map[string]any `json:"_meta"`
				}
				if err := json.Unmarshal(f.Params, &params); err != nil {
					t.Fatal(err)
				}
				want := map[string]any{"claudeCode": map[string]any{
					"options":            map[string]any{"allowedTools": []any{"Read"}, "extraArgs": map[string]any{"x": "1", "chrome": nil}},
					"emitRawSDKMessages": true,
				}, "other": float64(1)}
				if !reflect.DeepEqual(params.Meta, want) {
					t.Errorf("_meta = %#v", params.Meta)
				}
				p.respond(f, `{"sessionId":"s","configOptions":[`+modeOption+`]}`)
				p.respond(p.read("session/set_config_option"), `{}`)
			})}
			if resume {
				opts.ResumeID = "s"
			}
			s, err := harness.OpenACPSession(t.Context(), opts)
			if err != nil {
				t.Fatal(err)
			}
			_ = s.Close()
			if !reflect.DeepEqual(meta, original()) {
				t.Errorf("caller's Meta changed: %#v", meta)
			}
		})
	}
	_, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{Harness: harness.Claude, Chrome: true,
		Meta: map[string]any{"claudeCode": "oops"}, Via: refuseConnect{t}})
	if err == nil || !strings.Contains(err.Error(), `Meta["claudeCode"]`) {
		t.Errorf("bad Meta = %v", err)
	}
}

type refuseConnect struct{ t *testing.T }

func (r refuseConnect) Connect(context.Context, string) (io.ReadWriteCloser, error) {
	r.t.Error("connected")
	return nil, errors.New("connected")
}

func TestACPSessionClientCapabilities(t *testing.T) {
	for _, c := range []struct {
		caps map[string]any
		want string
	}{
		{nil, `{}`},
		{map[string]any{"session": map[string]any{"notices": map[string]any{}}}, `{"session":{"notices":{}}}`},
	} {
		s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{ClientCapabilities: c.caps, Via: scripted(t, func(p peer) {
			f := p.read("initialize")
			var params struct {
				Caps json.RawMessage `json:"clientCapabilities"`
			}
			if err := json.Unmarshal(f.Params, &params); err != nil || string(params.Caps) != c.want {
				t.Errorf("clientCapabilities = %s, %v; want %s", params.Caps, err, c.want)
			}
			p.respond(f, `{}`)
			p.respond(p.read("session/new"), `{"sessionId":"s"}`)
		})})
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
	}
}

// configured opens a session whose open result is configOptions and returns
// each set_config_option the peer receives as "configId=value".
func configured(t *testing.T, opts harness.ACPSessionOptions, configOptions string) (*harness.ACPSession, <-chan string, error) {
	t.Helper()
	sets := make(chan string, 8)
	opts.Via = scripted(t, func(p peer) {
		p.respond(p.read("initialize"), `{}`)
		p.respond(p.read("session/new"), `{"sessionId":"s","configOptions":`+configOptions+`}`)
		for {
			var f packet
			if p.in.Decode(&f) != nil {
				return
			}
			var params struct{ ConfigID, Value string }
			_ = json.Unmarshal(f.Params, &params)
			sets <- params.ConfigID + "=" + params.Value
			p.respond(f, `{}`)
		}
	})
	s, err := harness.OpenACPSession(t.Context(), opts)
	return s, sets, err
}

const modeOption = `{"type":"select","id":"p","name":"Mode","category":"mode","currentValue":"x","options":[]}`

func TestACPSessionPermissionMode(t *testing.T) {
	for _, c := range []struct {
		harness, mode, want string
	}{
		{harness.Claude, "", "p=default"},
		{harness.Claude, "bypassPermissions", "p=bypassPermissions"},
		{harness.Codex, "agent-full-access", "p=agent-full-access"},
	} {
		s, sets, err := configured(t, harness.ACPSessionOptions{Harness: c.harness, PermissionMode: c.mode}, `[`+modeOption+`]`)
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
		if got := <-sets; got != c.want {
			t.Errorf("%s %q: set %s, want %s", c.harness, c.mode, got, c.want)
		}
	}
	if _, _, err := configured(t, harness.ACPSessionOptions{Harness: "fixture", PermissionMode: "x"}, `[]`); err == nil || !strings.Contains(err.Error(), "offers no mode option") {
		t.Errorf("mode without an option = %v", err)
	}
}

func TestACPSessionSetOptions(t *testing.T) {
	s, sets, err := configured(t, harness.ACPSessionOptions{Harness: "fixture"},
		`[`+modeOption+`,{"type":"select","id":"m","name":"Model","category":"model","currentValue":"m1","options":[]}]`)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		set  func() error
		want string
	}{
		{func() error { return s.SetModel(t.Context(), "m2") }, "m=m2"},
		{func() error { return s.SetMode(t.Context(), "plan") }, "p=plan"},
		{func() error { return s.SetConfigOption(t.Context(), "fast", "on") }, "fast=on"},
	} {
		if err := c.set(); err != nil {
			t.Fatal(err)
		}
		if got := <-sets; got != c.want {
			t.Errorf("set %s, want %s", got, c.want)
		}
	}
	_ = s.Close()
	for _, err := range []error{s.SetModel(t.Context(), "m3"), s.SetMode(t.Context(), "x"), s.SetConfigOption(t.Context(), "a", "b")} {
		if !errors.Is(err, wire.ErrClosed) {
			t.Errorf("set after Close = %v", err)
		}
	}
	s, _, err = configured(t, harness.ACPSessionOptions{Harness: "fixture"}, `[]`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.SetModel(t.Context(), "m2"); err == nil || !strings.Contains(err.Error(), "offers no model option") {
		t.Errorf("SetModel without an option = %v", err)
	}
}

const legacySettings = `"modes":{"currentModeId":"ask","availableModes":[{"id":"ask","name":"Ask"},{"id":"yolo","name":"Yolo"},{"id":"auto","name":"Auto"}]},` +
	`"models":{"currentModelId":"m1","availableModels":[{"modelId":"m1","name":"One"},{"modelId":"m2","name":"Two"}]}`

func TestACPSessionLegacyModeAndModel(t *testing.T) {
	expect := func(p peer, method, want string) packet {
		f := p.read(method)
		if string(f.Params) != want {
			p.t.Errorf("%s params = %s, want %s", method, f.Params, want)
		}
		return f
	}
	for _, resume := range []bool{false, true} {
		t.Run(fmt.Sprintf("resume=%v", resume), func(t *testing.T) {
			opts := harness.ACPSessionOptions{Harness: "fixture", PermissionMode: "yolo", Model: "m2", Via: scripted(t, func(p peer) {
				p.respond(p.read("initialize"), `{}`)
				method := "session/new"
				if resume {
					method = "session/resume"
				}
				p.respond(p.read(method), `{"sessionId":"s",`+legacySettings+`}`)
				p.respond(expect(p, "session/set_mode", `{"modeId":"yolo","sessionId":"s"}`), `{}`)
				p.respond(expect(p, "session/set_model", `{"modelId":"m2","sessionId":"s"}`), `{}`)
				// The agent keeps its mode instead of the one asked for.
				f := p.read("session/set_mode")
				p.send(`{"method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"current_mode_update","currentModeId":"yolo"}}}`)
				p.respond(f, `{}`)
				f = p.read("session/set_model")
				p.send(`{"id":%s,"error":{"code":-32602,"message":"quota"}}`, f.ID)
			})}
			if resume {
				opts.ResumeID = "s"
			}
			s, err := harness.OpenACPSession(t.Context(), opts)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			check := func(mode, model string) {
				t.Helper()
				if s.Mode() != mode || s.Model() != model {
					t.Errorf("current = %q, %q; want %q, %q", s.Mode(), s.Model(), mode, model)
				}
			}
			check("yolo", "m2")
			if err := s.SetMode(t.Context(), "auto"); err != nil {
				t.Fatal(err)
			}
			check("yolo", "m2")
			// Neither unknown ID reaches the agent.
			if err := s.SetMode(t.Context(), "nope"); err == nil || !strings.Contains(err.Error(), `no mode "nope" over ACP, only ask, yolo, auto`) {
				t.Errorf("unknown mode = %v", err)
			}
			if err := s.SetModel(t.Context(), "nope"); err == nil || !strings.Contains(err.Error(), `no model "nope" over ACP, only m1, m2`) {
				t.Errorf("unknown model = %v", err)
			}
			if err := s.SetModel(t.Context(), "m1"); err == nil || err.Error() != "session/set_model: quota" {
				t.Errorf("refused model = %v", err)
			}
			check("yolo", "m2")
		})
	}
}

// An open result whose settings do not decode opens a session without settings.
func TestACPSessionMalformedSettings(t *testing.T) {
	s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{Harness: "fixture", Via: scripted(t, func(p peer) {
		p.respond(p.read("initialize"), `{}`)
		p.respond(p.read("session/new"), `{"sessionId":"s","configOptions":3,"modes":"ask","models":{"availableModels":"m1"}}`)
		p.respond(p.read("session/prompt"), `{"stopReason":"end_turn"}`)
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if err := s.SetMode(t.Context(), "ask"); err == nil || !strings.Contains(err.Error(), "offers no mode option") {
		t.Errorf("SetMode = %v", err)
	}
	if err := s.SetModel(t.Context(), "m1"); err == nil || !strings.Contains(err.Error(), "offers no model option") {
		t.Errorf("SetModel = %v", err)
	}
	if _, err := s.Prompt(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
}

// A config option wins over the older fields, and Mode and Model follow what
// the agent reports for it.
func TestACPSessionCurrentOptions(t *testing.T) {
	option := func(category, value string) string {
		return fmt.Sprintf(`{"type":"select","id":"o-%s","name":"X","category":%q,"currentValue":%q,"options":[]}`, category, category, value)
	}
	s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{Harness: "fixture", Model: "alias", Via: scripted(t, func(p peer) {
		p.respond(p.read("initialize"), `{}`)
		p.respond(p.read("session/new"), `{"sessionId":"s",`+legacySettings+`,"configOptions":[`+option("mode", "a")+`,`+option("model", "b")+`]}`)
		p.respond(p.read("session/set_config_option"), `{"configOptions":[`+option("mode", "a")+`,`+option("model", "full-name")+`]}`)
		f := p.read("session/prompt")
		p.send(`{"method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"config_option_update","configOptions":[%s]}}}`, option("mode", "plan"))
		p.respond(f, `{"stopReason":"end_turn"}`)
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if s.Mode() != "a" || s.Model() != "full-name" {
		t.Errorf("after open = %q, %q", s.Mode(), s.Model())
	}
	if _, err := s.Prompt(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
	if s.Mode() != "plan" || s.Model() != "full-name" {
		t.Errorf("after an update = %q, %q", s.Mode(), s.Model())
	}
}

// Updates right behind the open reply reach the callbacks in order. History
// replayed before the reply does not, nor do another session's updates.
func TestACPSessionEarlyUpdates(t *testing.T) {
	text := func(id, text string) string {
		return fmt.Sprintf(`{"method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%q}}}}`, id, text)
	}
	for range 50 { // the reply and the updates race
		var got []string
		var s *harness.ACPSession
		s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{ResumeID: "s",
			Via: scripted(t, func(p peer) {
				p.respond(p.read("initialize"), `{}`)
				f := p.read("session/resume")
				p.send("%s", strings.Join([]string{
					text("s", "history"),
					fmt.Sprintf(`{"id":%s,"result":{"modes":{"currentModeId":"ask","availableModes":[]}}}`, f.ID),
					text("s", "1"),
					text("other", "foreign"),
					`{"method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"current_mode_update","currentModeId":"plan"}}}`,
					text("s", "2"),
				}, "\n"))
				f = p.read("session/prompt")
				p.update("s", "3")
				p.read("session/cancel")
				p.respond(f, `{"stopReason":"cancelled"}`)
			}),
			OnUpdate: func(u acp.SessionUpdate) {
				if u.AgentMessageChunk == nil {
					return
				}
				got = append(got, u.AgentMessageChunk.Content.Text.Text)
				if len(got) == 3 { // in the prompt, so s is set
					if mode := s.Mode(); mode != "plan" {
						t.Errorf("mode = %q", mode)
					}
					if err := s.Cancel(); err != nil {
						t.Error(err)
					}
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Prompt(t.Context(), "go"); err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
		if want := []string{"1", "2", "3"}; !slices.Equal(got, want) {
			t.Fatalf("updates = %q, want %q", got, want)
		}
	}
}

func TestACPSessionDone(t *testing.T) {
	// Each end first sends an update whose callback is slow.
	for _, end := range []string{"agent exits idle", "agent exits in a prompt", "close", "cancel"} {
		t.Run(end, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			started := make(chan struct{})
			var returned atomic.Bool
			s, err := harness.OpenACPSession(ctx, harness.ACPSessionOptions{
				Via: scripted(t, func(p peer) {
					p.handshake(false)
					f := p.read("session/prompt")
					if end == "agent exits idle" {
						p.respond(f, `{"stopReason":"end_turn"}`)
					}
					p.update("s", "last")
					if end == "close" || end == "cancel" {
						_, _ = p.in.Token() // until the client hangs up
					}
				}),
				OnUpdate: func(acp.SessionUpdate) {
					close(started)
					time.Sleep(50 * time.Millisecond)
					returned.Store(true)
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			select {
			case <-s.Done():
				t.Fatal("done while the agent runs")
			default:
			}
			prompted := make(chan error, 1)
			go func() {
				_, err := s.Prompt(t.Context(), "go")
				prompted <- err
			}()
			<-started
			want := wire.ErrClosed
			switch end {
			case "agent exits idle":
				want = nil // the prompt was answered before
			case "close":
				_ = s.Close()
			case "cancel":
				cancel()
				want = context.Canceled
			}
			select {
			case <-s.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("not done")
			}
			if !returned.Load() {
				t.Error("done before the last callback returned")
			}
			if err := <-prompted; !errors.Is(err, want) {
				t.Errorf("prompt = %v, want %v", err, want)
			}
		})
	}
}

func TestACPSessionRequestPermissionRaw(t *testing.T) {
	const options = `"options":[{"optionId":"yes","name":"Yes","kind":"allow_once"},{"optionId":"no","name":"No","kind":"reject_once"}]`
	const params = `{"sessionId":"s","toolCall":{"toolCallId":"t","locations":[{"path":"/ok"},{"path":7}]},` + options + `}`
	var seen []string
	s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{
		Via: scripted(t, func(p peer) {
			p.handshake(false)
			prompt := p.read("session/prompt")
			for _, c := range []struct{ params, want string }{
				{params, `"optionId":"yes"`},
				{strings.Replace(params, `"s"`, `"other"`, 1), `"optionId":"no"`},
				{strings.Replace(params, `"t"`, `""`, 1), "-32602"},
				{strings.Replace(params, options, `"title":"x"`, 1), "-32602"},
			} {
				p.send(`{"id":"perm","method":"session/request_permission","params":%s}`, c.params)
				var reply json.RawMessage
				if err := p.in.Decode(&reply); err != nil || !strings.Contains(string(reply), c.want) {
					t.Errorf("reply to %s = %s, %v; want %s", c.params, reply, err, c.want)
				}
			}
			p.respond(prompt, `{"stopReason":"end_turn"}`)
		}),
		RequestPermission: func(context.Context, acp.RequestPermissionRequest) acp.RequestPermissionOutcome {
			t.Error("asked the decoded callback")
			return acp.NewRequestPermissionOutcomeCancelled()
		},
		RequestPermissionRaw: func(_ context.Context, raw json.RawMessage) acp.RequestPermissionOutcome {
			seen = append(seen, string(raw))
			return acp.NewRequestPermissionOutcomeSelected("yes")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.Prompt(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(seen, []string{params}) {
		t.Errorf("callback saw %q", seen)
	}
}

func TestACPMethodError(t *testing.T) {
	refuse := func(p peer, method string) {
		p.send(`{"id":%s,"error":{"code":-32001,"message":"no","data":{"why":1}}}`, p.read(method).ID)
	}
	check := func(method string, err error) {
		t.Helper()
		var refused *harness.ACPMethodError
		var rpc *wire.Error
		if !errors.As(err, &refused) || refused.Method != method || !errors.As(err, &rpc) || string(rpc.Data) != `{"why":1}` || err.Error() != method+": no" {
			t.Errorf("%s refused = %#v", method, err)
		}
	}
	opening := []string{"initialize", "session/resume", "session/set_mode", "session/set_config_option"}
	for i, refused := range opening {
		_, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{ResumeID: "s", PermissionMode: "ask", Model: "m2", Via: scripted(t, func(p peer) {
			for _, method := range opening[:i] {
				result := `{}`
				if method == "session/resume" {
					result = `{"modes":{"currentModeId":"x","availableModes":[]},"configOptions":[{"type":"select","id":"m","name":"M","category":"model","currentValue":"m1","options":[]}]}`
				}
				p.respond(p.read(method), result)
			}
			refuse(p, refused)
		})})
		check(refused, err)
	}
	s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{Via: scripted(t, func(p peer) {
		p.handshake(false)
		refuse(p, "session/prompt")
		refuse(p, "_session/steering")
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	_, err = s.Prompt(t.Context(), "go")
	check("session/prompt", err)
	_, err = s.Steer(t.Context(), "go")
	check("_session/steering", err)
}

// brokenConn fails writes once broken, as when an agent has died and its output
// has not ended yet.
type brokenConn struct {
	net.Conn
	broken *atomic.Bool
}

func (c brokenConn) Connect(context.Context, string) (io.ReadWriteCloser, error) { return c, nil }

func (c brokenConn) Write(p []byte) (int, error) {
	if c.broken.Load() {
		return 0, syscall.EPIPE
	}
	return c.Conn.Write(p)
}

func TestACPSessionCancelAfterAgentDied(t *testing.T) {
	var broken atomic.Bool
	via := scripted(t, func(p peer) {
		p.handshake(false)
		_, _ = p.in.Token() // keep the output open until the client hangs up
	}).(hookedConn)
	s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{Harness: "fixture", Via: brokenConn{via.Conn, &broken}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	broken.Store(true)
	if err := s.Cancel(); !errors.Is(err, wire.ErrClosed) || !errors.Is(err, syscall.EPIPE) || !strings.Contains(err.Error(), "fixture exited during session/cancel") {
		t.Errorf("cancel = %v", err)
	}
}

func TestACPSessionNotifications(t *testing.T) {
	const sdk = `{"sessionId":"s","message":{"type":"x"}}`
	var seen []string
	s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{
		Via: scripted(t, func(p peer) {
			p.handshake(false)
			f := p.read("session/prompt")
			p.send(`{"method":"_claude/sdkMessage","params":%s}`, sdk)
			p.update("s", "hi")
			p.respond(f, `{"stopReason":"end_turn"}`)
			p.read("session/prompt")
			p.send(`{"method":"_x/fail","params":{}}`)
			if _, err := p.in.Token(); !errors.Is(err, io.EOF) {
				t.Errorf("session survived a failed notification: %v", err)
			}
		}),
		OnNotification: func(method string, params json.RawMessage) error {
			seen = append(seen, method+" "+string(params))
			if method == "_x/fail" {
				return errFailed
			}
			return nil
		},
		OnRawUpdate: func(json.RawMessage) error {
			seen = append(seen, "update")
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.Prompt(t.Context(), "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Prompt(t.Context(), "second"); !errors.Is(err, errFailed) {
		t.Errorf("prompt after a failed notification = %v", err)
	}
	if want := []string{"_claude/sdkMessage " + sdk, "update", "_x/fail {}"}; !slices.Equal(seen, want) {
		t.Errorf("notifications = %q", seen)
	}
}

var errFailed = errors.New("failed")

func TestACPSystemPrompt(t *testing.T) {
	const appendPrompt = `{"content":[{"text":"be brief","type":"text"}],"mode":"append"}`
	for _, c := range []struct {
		name, init string
		replace    bool
		meta       map[string]any
		param      string // the systemPrompt param; empty means absent
		wantMeta   string // the _meta param; empty means absent
		rejectOnce bool   // answer the first prompt with an RPC error
		empty      bool   // send no system prompt
		prompts    []string
	}{
		{name: "append only", init: `{"sessionCapabilities":{"systemPrompt":{}}}`, replace: true, param: appendPrompt},
		{name: "override", init: `{"sessionCapabilities":{"systemPrompt":{"mode":{"override":{}}}}}`, replace: true,
			param: `{"content":[{"text":"be brief","type":"text"}],"mode":"override"}`},
		{name: "override not asked", init: `{"sessionCapabilities":{"systemPrompt":{"mode":{"override":{}}}}}`, param: appendPrompt},
		{name: "antigravity", init: `{"_meta":{"antigravity":{"systemPrompt":{"append":true}}}}`, meta: map[string]any{"antigravity": map[string]any{"tier": "x"}},
			wantMeta: `{"antigravity":{"systemPrompt":{"append":"be brief"},"tier":"x"}}`},
		{name: "none", init: `{}`, prompts: []string{"be brief\n\nfirst", "second"}},
		{name: "none rejected", init: `{}`, rejectOnce: true, prompts: []string{"be brief\n\nfirst", "be brief\n\nsecond"}},
		{name: "empty", init: `{"sessionCapabilities":{"systemPrompt":{"mode":{"override":{}}}}}`, replace: true, empty: true},
	} {
		for _, resume := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/resume=%v", c.name, resume), func(t *testing.T) {
				want := c.prompts
				if want == nil || resume {
					want = []string{"first", "second"}
				}
				var got []string
				opts := harness.ACPSessionOptions{SystemPrompt: "be brief", SystemPromptReplace: c.replace, Meta: c.meta, Via: scripted(t, func(p peer) {
					p.respond(p.read("initialize"), `{"agentCapabilities":`+c.init+`}`)
					method := "session/new"
					if resume {
						method = "session/resume"
					}
					f := p.read(method)
					var params struct {
						SystemPrompt json.RawMessage `json:"systemPrompt"`
						Meta         json.RawMessage `json:"_meta"`
					}
					if err := json.Unmarshal(f.Params, &params); err != nil || string(params.SystemPrompt) != c.param || string(params.Meta) != c.wantMeta {
						t.Errorf("%s params = %s, %v", method, f.Params, err)
					}
					p.respond(f, `{"sessionId":"s"}`)
					for i := range 2 {
						f := p.read("session/prompt")
						var prompt struct {
							Prompt []struct{ Text string } `json:"prompt"`
						}
						_ = json.Unmarshal(f.Params, &prompt)
						got = append(got, prompt.Prompt[0].Text)
						if i == 0 && c.rejectOnce {
							p.send(`{"id":%s,"error":{"code":-32001,"message":"busy"}}`, f.ID)
							continue
						}
						p.respond(f, `{"stopReason":"end_turn"}`)
					}
				})}
				if resume {
					opts.ResumeID = "s"
				}
				if c.empty {
					opts.SystemPrompt = ""
				}
				s, err := harness.OpenACPSession(t.Context(), opts)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = s.Close() }()
				if _, err := s.Prompt(t.Context(), "first"); (err != nil) != c.rejectOnce {
					t.Fatal(err)
				}
				if _, err := s.Prompt(t.Context(), "second"); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(got, want) {
					t.Errorf("prompts = %q, want %q", got, want)
				}
			})
		}
	}
}

func TestACPPromptSystemPrompt(t *testing.T) {
	_, err := harness.ACPPrompt(t.Context(), harness.ACPRequest{Prompt: "hi", SystemPrompt: "be brief", Via: scripted(t, func(p peer) {
		p.respond(p.read("initialize"), `{"agentCapabilities":{"sessionCapabilities":{"systemPrompt":{}}}}`)
		f := p.read("session/new")
		if !strings.Contains(string(f.Params), `"systemPrompt":{"content":[{"text":"be brief","type":"text"}],"mode":"append"}`) {
			t.Errorf("session/new params = %s", f.Params)
		}
		p.respond(f, `{"sessionId":"s"}`)
		p.respond(p.read("session/prompt"), `{"stopReason":"end_turn"}`)
	})})
	if err != nil {
		t.Fatal(err)
	}
}
