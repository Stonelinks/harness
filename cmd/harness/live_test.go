//go:build live

package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"testing"
)

// Run the actual CLI in each test terminal. The launcher cannot upload test
// conversations to Hindsight. Provider processes use their own HTTP clients.
func TestMain(m *testing.M) {
	// A provider can start its MCP servers with a scrubbed environment.
	if os.Getenv("HARNESS_LIVE_TERMINAL") != "1" && (len(os.Args) < 2 || os.Args[1] != "mcp") {
		os.Exit(m.Run())
	}
	http.DefaultTransport = &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("live test history is local")
	}}
	main()
}
