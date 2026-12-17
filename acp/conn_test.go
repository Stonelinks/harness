package acp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// agent is the far end of a Conn: it reads what the client writes and writes
// what the client reads.
type agent struct {
	in  *json.Decoder
	out io.Writer
}

func (a agent) read(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := a.in.Decode(&m); err != nil {
		t.Error(err) // not Fatal: read also runs on the fake agent's goroutine
	}
	return m
}

func (a agent) write(line string) { _, _ = io.WriteString(a.out, line+"\n") }

func connect(t *testing.T, notify func(string, json.RawMessage), request func(string, json.RawMessage) (any, *Error)) (*Conn, agent, func()) {
	t.Helper()
	toAgent, clientWrites := io.Pipe()
	clientReads, fromAgent := io.Pipe()
	c := NewConn(clientWrites)
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = c.Serve(clientReads, 1<<20, notify, request)
	}()
	closeAgent := func() {
		_ = fromAgent.Close()
		<-served
	}
	t.Cleanup(closeAgent)
	return c, agent{in: json.NewDecoder(toAgent), out: fromAgent}, closeAgent
}

func TestCallRoundTrip(t *testing.T) {
	c, a, _ := connect(t, nil, nil)
	go func() {
		req := a.read(t)
		if req["method"] != "session/new" || req["params"].(map[string]any)["cwd"] != "/w" {
			t.Errorf("request = %v", req)
		}
		a.write(`not json: a stray log line must not end the connection`)
		a.write(`{"jsonrpc":"2.0","id":1,"result":{"sessionId":"s1"}}`)
		a.read(t)
		a.write(`{"jsonrpc":"2.0","id":2,"error":{"code":-32602,"message":"bad model","data":{"model":"x"}}}`)
	}()
	var out struct {
		SessionID string `json:"sessionId"`
	}
	if err := c.Call(context.Background(), "session/new", map[string]string{"cwd": "/w"}, &out); err != nil || out.SessionID != "s1" {
		t.Fatalf("out = %+v, err = %v", out, err)
	}
	var rpcErr *Error
	err := c.Call(context.Background(), "session/set_config_option", nil, nil)
	if !errors.As(err, &rpcErr) || rpcErr.Code != -32602 || !strings.Contains(err.Error(), "bad model") {
		t.Fatalf("err = %v", err)
	}
}

func TestNotificationsAndAgentRequests(t *testing.T) {
	got := make(chan string, 4)
	c, a, _ := connect(t,
		func(method string, params json.RawMessage) { got <- method + " " + string(params) },
		func(method string, _ json.RawMessage) (any, *Error) {
			if method == "session/request_permission" {
				return map[string]string{"outcome": "selected"}, nil
			}
			return nil, MethodNotFound(method)
		})
	_ = c
	// The test pipes are unbuffered, so the agent writes while the test reads.
	go func() {
		a.write(`{"jsonrpc":"2.0","method":"session/update","params":{"n":1}}`)
		a.write(`{"jsonrpc":"2.0","method":"session/update","params":{"n":2}}`)
		a.write(`{"jsonrpc":"2.0","id":"req-7","method":"session/request_permission","params":{}}`)
		a.write(`{"jsonrpc":"2.0","id":8,"method":"fs/read_text_file","params":{}}`)
	}()
	for _, want := range []string{`session/update {"n":1}`, `session/update {"n":2}`} {
		if n := <-got; n != want {
			t.Errorf("notification = %s, want %s", n, want)
		}
	}
	// The reply echoes the agent's id as it came, string or number.
	if r := a.read(t); r["id"] != "req-7" || r["result"].(map[string]any)["outcome"] != "selected" {
		t.Errorf("reply = %v", r)
	}
	if r := a.read(t); r["id"] != float64(8) || r["error"].(map[string]any)["code"] != float64(-32601) {
		t.Errorf("reply = %v", r)
	}
}

func TestCallFailsWhenTheAgentGoesAway(t *testing.T) {
	c, a, closeAgent := connect(t, nil, nil)
	done := make(chan error, 1)
	go func() { done <- c.Call(context.Background(), "session/prompt", nil, nil) }()
	a.read(t)
	closeAgent()
	select {
	case err := <-done:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("pending call: err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("pending call did not fail when the agent's output ended")
	}
	if err := c.Call(context.Background(), "session/prompt", nil, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("call after close: err = %v", err)
	}
}

func TestCallHonorsItsContext(t *testing.T) {
	c, a, _ := connect(t, nil, nil)
	go a.read(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := c.Call(ctx, "initialize", nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
}
