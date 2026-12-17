package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestServe(t *testing.T) {
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`not json`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":"three","method":"tools/call","params":{"name":"hello","arguments":{"name":"harness"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"nope"}}`,
		`{"jsonrpc":"2.0","id":5,"method":"resources/list"}`,
	}, "\n") // no trailing newline: the last request must still be answered
	var out bytes.Buffer
	if err := serve(strings.NewReader(in), &out, "tok42"); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("got %d responses, want 5 (notifications and junk get none):\n%s", len(lines), out.String())
	}
	for i, want := range []string{
		`"protocolVersion":"2025-03-26"`,
		`"name":"hello"`,
		`"id":"three","result":{"content":[{"text":"hello, harness [token tok42]","type":"text"}],"isError":false}`,
		`"error":{"code":-32602,"message":"unknown tool: nope"}`,
		`"error":{"code":-32601`,
	} {
		if !json.Valid([]byte(lines[i])) || !strings.Contains(lines[i], want) {
			t.Errorf("response %d = %s\nwant it to contain %s", i+1, lines[i], want)
		}
	}
}

func TestGreet(t *testing.T) {
	if got := greet("", ""); got != "hello, world" {
		t.Errorf("greet() = %q", got)
	}
}
