package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	wire "github.com/Stonelinks/harness/acp"
)

// scripts/check-remote provides the disposable host, credentials and binary.
func TestMCPElicitationSSH(t *testing.T) {
	dest := os.Getenv("HARNESS_CHECK_SSH")
	if dest == "" {
		t.Skip("run scripts/check-remote")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Getenv("HARNESS_CHECK_BINARY"), "mcp") //nolint:gosec // test fixture binary
	cmd.Env = append(os.Environ(), "HOME="+os.Getenv("HARNESS_CHECK_HOME"), "HARNESS_MEMORY_BANK=off")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = in.Close()
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	}()
	c := wire.NewConn(in)
	release := make(chan struct{})
	defer close(release)
	go func() {
		forms := 0
		_ = c.Serve(out, 0, nil, func(method string, params json.RawMessage) (any, *wire.Error) {
			if method != "elicitation/create" || !strings.Contains(string(params), "Which color?") || !strings.Contains(string(params), "test-form") || !strings.Contains(string(params), "choice") {
				return nil, wire.MethodNotFound(method)
			}
			forms++
			if forms == 3 {
				// initialize and two successful delegates used IDs 1–3.
				if err := c.Notify("notifications/cancelled", map[string]int{"requestId": 4}); err != nil {
					t.Error(err)
				}
				return wire.DeferredResponse(func() (any, *wire.Error) {
					<-release
					return map[string]string{"action": "cancel"}, nil
				}), nil
			}
			return map[string]any{"action": "accept", "content": map[string]string{"choice": "indigo"}}, nil
		})
	}()
	if err := c.Call(ctx, "initialize", json.RawMessage(`{"capabilities":{"elicitation":{"form":{}}}}`), nil); err != nil {
		t.Fatal(err)
	}
	args := map[string]string{"host": dest, "harness": "antigravity", "tier": "easy", "prompt": "form"}
	for _, want := range []string{"indigo", "resumed indigo"} {
		var reply struct {
			Content []struct{ Text string }
			IsError bool
		}
		if err := c.Call(ctx, "tools/call", map[string]any{"name": "delegate", "arguments": args}, &reply); err != nil {
			t.Fatal(err)
		}
		if reply.IsError || len(reply.Content) != 2 || reply.Content[0].Text != want {
			t.Fatalf("want %q, got %+v", want, reply)
		}
		args = map[string]string{"session": strings.TrimPrefix(reply.Content[1].Text, "session: "), "prompt": "form"}
	}
	var cancelled struct{ IsError bool }
	if err := c.Call(ctx, "tools/call", map[string]any{"name": "delegate", "arguments": args}, &cancelled); err != nil || !cancelled.IsError {
		t.Fatalf("pending form cancellation: %+v, %v", cancelled, err)
	}
	if err := c.Call(ctx, "ping", nil, nil); err != nil {
		t.Fatal(err)
	}
}
