package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(p []byte) (int, error) { return w(p) }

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
		_ = toAgent.Close()
		<-served
		_ = clientReads.Close()
		_ = clientWrites.Close()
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

func TestDeferredResponseKeepsServing(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	_, a, _ := connect(t, nil, func(method string, _ json.RawMessage) (any, *Error) {
		if method == "wait" {
			return DeferredResponse(func() (any, *Error) {
				close(started)
				<-release
				return map[string]string{"answer": "ready"}, nil
			}), nil
		}
		return map[string]string{"method": method}, nil
	})
	go func() {
		a.write(`{"jsonrpc":"2.0","id":1,"method":"wait","params":{}}`)
		a.write(`{"jsonrpc":"2.0","id":2,"method":"next","params":{}}`)
	}()
	<-started
	if r := a.read(t); r["id"] != float64(2) || r["result"].(map[string]any)["method"] != "next" {
		t.Fatalf("synchronous reply = %v", r)
	}
	close(release)
	if r := a.read(t); r["id"] != float64(1) || r["result"].(map[string]any)["answer"] != "ready" {
		t.Fatalf("deferred reply = %v", r)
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
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Call(ctx, "initialize", nil, nil) }()
	a.read(t)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pending) != 0 {
		t.Fatal("canceled call is still pending")
	}
}

func TestAbortBeforeFirstPromptWaitingForWriter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewConn(writerFunc(func(p []byte) (int, error) {
			t.Errorf("aborted frame written: %s", p)
			return 0, io.ErrClosedPipe
		}))
		c.writing <- struct{}{}
		done := make(chan error, 1)
		go func() {
			_, err := c.Session("s").Prompt(t.Context(), "never sent")
			done <- err
		}()
		synctest.Wait()
		if !c.AbortBeforeFirstPrompt() {
			t.Error("queued prompt counted as sent")
		}
		<-c.writing
		if err := <-done; !errors.Is(err, ErrPromptAborted) {
			t.Fatal(err)
		}
		if !c.AbortBeforeFirstPrompt() {
			t.Error("aborted prompt counted as sent")
		}
	})
}

func TestCancelDuringWrite(t *testing.T) {
	writing, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	c := NewConn(writerFunc(func(p []byte) (int, error) {
		close(writing)
		<-release
		return len(p), nil
	}))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- c.Call(ctx, "session/prompt", nil, nil) }()
	<-writing
	if c.AbortBeforeFirstPrompt() {
		t.Error("aborted after the writer started")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancel waited for the writer")
	}
	if err := c.Call(ctx, "already cancelled", nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := c.Serve(strings.NewReader(""), MaxLine, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Notify("closed", nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("notify after EOF = %v", err)
	}
}

func TestFrameLimit(t *testing.T) {
	const line = `{"method":"hi"}`
	for _, ending := range []string{"", "\n", "\r\n"} {
		c := NewConn(io.Discard)
		var method string
		err := c.Serve(strings.NewReader(line+ending), len(line), func(m string, _ json.RawMessage) { method = m }, nil)
		if err != nil || method != "hi" {
			t.Fatalf("exact limit (%q): method %q, err %v", ending, method, err)
		}
	}
	c := NewConn(io.Discard)
	if err := c.Serve(strings.NewReader(line+"\n"), len(line)-1, nil, nil); !errors.Is(err, bufio.ErrTooLong) {
		t.Fatalf("oversize line = %v", err)
	}
	if err := c.Call(t.Context(), "closed", nil, nil); !errors.Is(err, ErrClosed) || !errors.Is(err, bufio.ErrTooLong) {
		t.Fatalf("call after oversized frame = %v", err)
	}
}

func TestMalformedRequestsAndWriteFailures(t *testing.T) {
	for _, test := range []struct {
		fields string
		code   int
	}{
		{`"method":"unsupported"`, -32601},
		{`"method":123`, -32600},
		{`"method":"bad-params","params":true`, -32602},
		{`"method":"unencodable"`, -32603},
	} {
		var out bytes.Buffer
		c := NewConn(&out)
		var handle func(string, json.RawMessage) (any, *Error)
		if test.code != -32601 {
			handle = func(string, json.RawMessage) (any, *Error) { return make(chan int), nil }
		}
		err := c.Serve(strings.NewReader(fmt.Sprintf(`{"id":"req",%s}`, test.fields)), MaxLine, nil, handle)
		var response frame
		if err != nil || json.Unmarshal(out.Bytes(), &response) != nil || string(response.ID) != `"req"` || response.Error == nil || response.Error.Code != test.code {
			t.Errorf("%s: reply %s, err %v", test.fields, &out, err)
		}
	}
	c := NewConn(writerFunc(func([]byte) (int, error) { return 0, nil }))
	err := c.Serve(strings.NewReader(`{"id":1,"method":"unsupported"}`), MaxLine, nil, nil)
	if !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("response write = %v", err)
	}
	if err := c.Call(t.Context(), "later", nil, nil); !errors.Is(err, ErrClosed) || !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("call after response write failed = %v", err)
	}
}
