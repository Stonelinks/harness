package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
)

func TestSessionWireContract(t *testing.T) {
	c, a, _ := connect(t, nil, nil)
	ctx := t.Context()
	// The agent checks every request before replying. In particular a failed
	// resume must return to the caller before any session/new appears.
	expect := func(method, params, result string) {
		t.Helper()
		m := a.read(t)
		var want any
		if err := json.Unmarshal([]byte(params), &want); err != nil {
			t.Fatal(err)
		}
		if m["jsonrpc"] != "2.0" || m["method"] != method || !reflect.DeepEqual(m["params"], want) {
			t.Errorf("%s: got %v, want params %s", method, m, params)
		}
		if result != "" {
			a.write(fmt.Sprintf(`{"jsonrpc":"2.0","id":%v,%s}`, m["id"], result))
		} else if m["id"] != nil {
			t.Errorf("%s should be a notification: %v", method, m)
		}
	}
	const (
		opened = `{"sessionId":"new","nativeModel":"m1"}`
		resume = `{"cwd":"/work","sessionId":"old"}`
		empty  = `"result":{}`
	)
	served := make(chan struct{})
	go func() {
		defer close(served)
		expect("initialize", `{"clientInfo":{"name":"app","version":"1"},"clientCapabilities":{"_meta":{"events":true}},"protocolVersion":1}`, `"result":{"agentVersion":"42"}`)
		expect("session/resume", resume, `"error":{"code":-32002,"message":"missing","data":{"reason":"gone"}}`)
		expect("session/new", `{"cwd":"/work"}`, `"result":`+opened)
		expect("session/resume", resume, `"result":{"nativeModel":"m2"}`)
		expect("session/resume", resume, `"result":{"sessionId":"replacement"}`)
		expect("session/new", "{}", empty)
		expect("session/set_mode", `{"sessionId":"bound","modeId":"ask"}`, empty)
		expect("session/set_model", `{"sessionId":"bound","modelId":"model"}`, empty)
		expect("session/set_config_option", `{"sessionId":"bound","configId":"effort","value":"high"}`, empty)
		expect("session/prompt", `{"sessionId":"bound","prompt":[{"type":"text","text":"hello"}]}`, `"result":{"stopReason":"end_turn","usage":{"output":3}}`)
		expect("session/prompt", `{"sessionId":"bound","prompt":[{"type":"text","text":"look"},{"type":"image","mimeType":"image/test","data":"AAE="},{"type":"image","mimeType":"image/other","data":"/w=="}]}`, `"result":{"stopReason":"end_turn"}`)
		expect("session/prompt", `{"sessionId":"bound","prompt":[{"type":"text","text":"text only"}]}`, `"result":{"stopReason":"end_turn"}`)
		expect("_session/steering", `{"sessionId":"bound","prompt":[{"type":"text","text":"wait"}],"_meta":{"steering":{"idleBehavior":"promptRequired"}}}`, `"result":{"outcome":"promptRequired"}`)
		expect("session/cancel", `{"sessionId":"bound"}`, "")
		expect("session/close", `{"sessionId":"bound"}`, empty)
	}()
	raw, err := c.Initialize(ctx, "app", map[string]any{"_meta": map[string]bool{"events": true}})
	if err != nil || string(raw) != `{"agentVersion":"42"}` {
		t.Fatalf("initialize = %s, %v", raw, err)
	}
	params := map[string]any{"cwd": "/work"}
	var rpc *Error
	if s, _, err := c.Open(ctx, params, "old"); s != nil || !errors.As(err, &rpc) || rpc.Code != -32002 || string(rpc.Data) != `{"reason":"gone"}` {
		t.Fatalf("refused resume = %v, %v", s, err)
	}
	if _, changed := params["sessionId"]; changed {
		t.Fatal("resume changed the caller's map")
	}
	if s, raw, err := c.Open(ctx, params, ""); err != nil || s.ID != "new" || string(raw) != opened {
		t.Fatalf("new = %v, %s, %v", s, raw, err)
	}
	if s, raw, err := c.Open(ctx, params, "old"); err != nil || s.ID != "old" || string(raw) != `{"nativeModel":"m2"}` {
		t.Fatalf("resume without id = %v, %s, %v", s, raw, err)
	}
	if s, _, err := c.Open(ctx, params, "old"); err != nil || s.ID != "replacement" {
		t.Fatalf("resume with id = %v, %v", s, err)
	}
	if s, _, err := c.Open(ctx, nil, ""); err == nil || s != nil {
		t.Fatal("accepted session/new without an ID")
	}
	s := c.Session("bound")
	if err := s.SetMode(ctx, "ask"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetModel(ctx, "model"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetConfigOption(ctx, "effort", "high"); err != nil {
		t.Fatal(err)
	}
	if raw, err := s.Prompt(ctx, "hello"); err != nil || string(raw) != `{"stopReason":"end_turn","usage":{"output":3}}` {
		t.Fatalf("prompt = %s, %v", raw, err)
	}
	if _, err := s.PromptWithImages(ctx, "look", []Image{{MIMEType: "image/test", Data: []byte{0, 1}}, {MIMEType: "image/other", Data: []byte{255}}}); err != nil {
		t.Fatalf("image prompt: %v", err)
	}
	if _, err := s.PromptWithImages(ctx, "text only", nil); err != nil {
		t.Fatalf("text-only image prompt: %v", err)
	}
	if outcome, err := s.Steer(ctx, "wait"); err != nil || outcome != "promptRequired" {
		t.Fatalf("steer = %q, %v", outcome, err)
	}
	if err := s.Cancel(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	<-served
}

func TestConcurrentRepliesAfterCancel(t *testing.T) {
	c, a, _ := connect(t, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	call := func(ctx context.Context, method string) <-chan string {
		done := make(chan string, 1)
		go func() {
			var result string
			err := c.Call(ctx, method, nil, &result)
			if err != nil {
				result = err.Error()
			}
			done <- result
		}()
		return done
	}
	first := call(ctx, "first")
	firstID := a.read(t)["id"]
	cancel()
	if got := <-first; got != context.Canceled.Error() {
		t.Fatal(got)
	}
	second := call(t.Context(), "second")
	secondID := a.read(t)["id"]
	third := call(t.Context(), "third")
	thirdID := a.read(t)["id"]
	for _, id := range []any{thirdID, firstID, secondID} {
		a.write(fmt.Sprintf(`{"id":%v,"result":"reply-%v"}`, id, id))
	}
	if got := <-second; got != fmt.Sprintf("reply-%v", secondID) {
		t.Fatal(got)
	}
	if got := <-third; got != fmt.Sprintf("reply-%v", thirdID) {
		t.Fatal(got)
	}
}
