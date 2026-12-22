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
	"slices"
	"strings"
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
		_ = client.Close()
		_ = agent.Close()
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

func TestACPSessionSteerAndCancel(t *testing.T) {
	active := make(chan struct{})
	s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{Via: scripted(t, func(p peer) {
		p.handshake(false)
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
	done := make(chan error, 1)
	go func() {
		result, err := s.Prompt(t.Context(), "first")
		if err == nil && result.StopReason != acp.StopReasonCancelled {
			err = fmt.Errorf("cancelled turn = %+v", result)
		}
		done <- err
	}()
	<-active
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
