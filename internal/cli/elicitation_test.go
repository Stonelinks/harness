package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	acp "github.com/coder/acp-go-sdk"
)

// TestFormPeer is a fake ACP agent. It sends two forms and a permission
// request, then reports the second answer while the first is still pending.
func TestFormPeer(t *testing.T) {
	if os.Getenv("HARNESS_TEST_HELPER") != "acp" {
		t.Skip("subprocess only")
	}
	dec, enc := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	send := func(v object) { _ = enc.Encode(v) }
	update := func(text string) {
		send(object{"method": "session/update", "params": object{"sessionId": "s1", "update": object{
			"sessionUpdate": "agent_message_chunk", "content": object{"type": "text", "text": text},
		}}})
	}
	for {
		var req struct {
			ID     int
			Method string
			Params json.RawMessage
		}
		if dec.Decode(&req) != nil {
			return
		}
		switch req.Method {
		case "initialize":
			if !bytes.Contains(req.Params, []byte(`"elicitation":{"form":{}`)) {
				return
			}
			send(object{"id": req.ID, "result": object{"agentCapabilities": object{}}})
		case "session/new", "session/resume":
			send(object{"id": req.ID, "result": object{"sessionId": "s1"}})
		case "session/prompt":
			for i, label := range []string{"first", "second"} {
				send(object{"id": i + 1, "method": "elicitation/create", "params": object{
					"sessionId": "s1", "toolCallId": label, "mode": "form", "message": label,
					"requestedSchema": object{"type": "object", "properties": object{"choice": object{"type": "string"}}},
					"_meta":           object{"test": "extension"},
				}})
			}
			send(object{"id": 3, "method": "session/request_permission", "params": object{
				"sessionId": "s1", "toolCall": object{"toolCallId": "p"},
				"options": []object{{"optionId": "no", "name": "No", "kind": "reject_once"}},
			}})
			var got [4]string
			for range 3 {
				var reply struct {
					ID     int
					Result struct {
						Action  string
						Content map[string]string
						Meta    struct{ Harness struct{ Reason string } } `json:"_meta"`
						Outcome struct{ OptionID string }
					}
				}
				if dec.Decode(&reply) != nil {
					return
				}
				r := reply.Result
				got[reply.ID] = r.Action + r.Content["choice"] + r.Meta.Harness.Reason + r.Outcome.OptionID
				if got[2] == "acceptselected" && got[3] == "no" && got[1] == "" {
					update("ready ")
				}
			}
			update(strings.Join(got[1:], "/"))
			send(object{"id": req.ID, "result": object{"stopReason": "end_turn"}})
		}
	}
}

func formResponder(ctx context.Context) (context.Context, func(*pb.Update)) {
	ready := make(chan struct{})
	ctx = WithElicitation(ctx, func(ctx context.Context, raw json.RawMessage) acp.CreateElicitationResponse {
		if bytes.Contains(raw, []byte(`"toolCallId":"second"`)) && bytes.Contains(raw, []byte(`"_meta":{"test":"extension"}`)) {
			return acp.CreateElicitationResponse{Accept: &acp.CreateElicitationAccept{Action: "accept", Content: map[string]acp.ElicitationContentValue{"choice": acp.NewElicitationContentValueString("selected")}}}
		}
		select {
		case <-ready:
		case <-ctx.Done():
		}
		return acp.CreateElicitationResponse{Decline: &acp.CreateElicitationDecline{Action: "decline"}}
	})
	return ctx, func(u *pb.Update) {
		if u.Append != nil && u.Append.Body == "ready " {
			close(ready)
		}
	}
}

const (
	formsAnswered   = "ready decline/acceptselected/no"
	formsUnattended = "declineno_responder/declineno_responder/no"
)

func TestDelegatedForms(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(HistoryEnv, "")
	t.Setenv(MemoryBankEnv, "off")
	d := testDaemonHelper(t, "127.0.0.1:0", "TestFormPeer")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	for _, host := range []string{"", "example.remote"} {
		ask, observe := formResponder(ctx)
		id, first, err := Delegate(ask, d.addr, host, harness.Resolution{Harness: "fake"}, t.TempDir(), "one", false, false, "", observe)
		if err != nil || first.Text != formsAnswered {
			t.Fatalf("delegated to %q: %+v, %v", host, first, err)
		}
		session, err := SavedSession(id, false)
		if err != nil {
			t.Fatal(err)
		}
		second, err := Continue(ctx, d.addr, session, "two", "", nil)
		if err != nil || second.Text != formsUnattended {
			t.Fatalf("unattended continuation: %+v, %v", second, err)
		}
		ask, observe = formResponder(ctx)
		third, err := Continue(ask, d.addr, session, "three", "", observe)
		if err != nil || third.Text != formsAnswered {
			t.Fatalf("continuation: %+v, %v", third, err)
		}
	}
}

func TestGuardedForms(t *testing.T) {
	if runtime.GOOS == "linux" {
		if _, err := os.Stat("/usr/bin/bwrap"); os.IsNotExist(err) {
			t.Skip("missing file guard")
		}
	}
	home := physicalTemp(t)
	t.Setenv("HOME", home)
	t.Setenv("HARNESS_PATH_CLIS", "1")
	t.Setenv(HistoryEnv, "off")
	t.Setenv(MemoryBankEnv, "off")
	t.Setenv("PATH", home+":/usr/bin:/bin")
	write(t, filepath.Join(home, "agy"), "#!/bin/sh\nexport HARNESS_TEST_HELPER=acp\nexec "+strconv.Quote(os.Args[0])+" -test.run=^TestFormPeer$\n")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	for _, want := range []string{formsUnattended, formsAnswered} {
		turn := ctx
		var observe func(*pb.Update)
		if want == formsAnswered {
			turn, observe = formResponder(ctx)
		}
		_, reply, err := (Manifest{}).AgentTurn(turn, nil, harness.Resolution{Harness: harness.Antigravity}, t.TempDir(), "one", false, false, "", "", observe)
		if err != nil || reply.Text != want {
			t.Fatalf("guarded form: %+v, %v", reply, err)
		}
	}
}

func TestCancelDelegatedForm(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(HistoryEnv, "off")
	t.Setenv(MemoryBankEnv, "off")
	d := testDaemonHelper(t, "127.0.0.1:0", "TestFormPeer")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var ended atomic.Bool
	ctx = WithElicitation(ctx, func(ctx context.Context, _ json.RawMessage) acp.CreateElicitationResponse {
		cancel()
		<-ctx.Done()
		ended.Store(true)
		return acp.CreateElicitationResponse{Cancel: &acp.CreateElicitationCancel{Action: "cancel"}}
	})
	_, _, err := Delegate(ctx, d.addr, "", harness.Resolution{Harness: "fake"}, t.TempDir(), "one", false, false, "", nil)
	if err == nil || !ended.Load() {
		t.Fatalf("did not cancel pending form: %v", err)
	}
}

func TestInvalidFormAnswer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(HistoryEnv, "off")
	t.Setenv(MemoryBankEnv, "off")
	d := testDaemonHelper(t, "127.0.0.1:0", "TestFormPeer")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ctx = WithElicitation(ctx, func(context.Context, json.RawMessage) acp.CreateElicitationResponse {
		return acp.CreateElicitationResponse{
			Accept:  &acp.CreateElicitationAccept{Action: "accept"},
			Decline: &acp.CreateElicitationDecline{Action: "decline"},
		}
	})
	_, _, err := Delegate(ctx, d.addr, "", harness.Resolution{Harness: "fake"}, t.TempDir(), "one", false, false, "", nil)
	if err == nil || !strings.Contains(err.Error(), "invalid form answer") {
		t.Fatalf("ambiguous answer: %v", err)
	}
}

func TestUnexpectedFormID(t *testing.T) {
	d := testDaemonHelper(t, "127.0.0.1:0", "TestFormPeer")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn, err := dialDaemon(d.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	stream, err := pb.NewDelegationClient(conn).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	start := newTurn(harness.Resolution{Harness: "fake"}, t.TempDir(), "one", false)
	start.Elicitation = true
	if err = stream.Send(&pb.RunRequest{Value: &pb.RunRequest_Start{Start: start}}); err != nil {
		t.Fatal(err)
	}
	sent := false
	for {
		msg, err := stream.Recv()
		if err != nil {
			if !sent || ctx.Err() != nil || !strings.Contains(err.Error(), "unexpected form answer") {
				t.Fatalf("unmatched answer: %v", err)
			}
			return
		}
		if !sent && msg.GetElicitation() != nil {
			a := &pb.ElicitationAnswer{Id: 99, AcpResponse: []byte(`{"action":"cancel"}`)}
			if err := stream.Send(&pb.RunRequest{Value: &pb.RunRequest_Elicited{Elicited: a}}); err != nil {
				t.Fatal(err)
			}
			sent = true
		}
	}
}
