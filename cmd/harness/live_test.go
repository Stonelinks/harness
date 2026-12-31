//go:build live

package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

type localBank struct{ stage, command string }

var recallProbe = regexp.MustCompile(`^indentation-[A-Z2-7]{10}$`)

// Refuse all network traffic. Record only the synthetic query on its actual route.
func (b localBank) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
	}
	if (b.command == "delegate" || b.command == "mcp") && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/memories/recall") && r.Body != nil {
		var body struct{ Query string }
		if json.NewDecoder(r.Body).Decode(&body) == nil && recallProbe.MatchString(body.Query) {
			if err := os.WriteFile(filepath.Join(b.stage, b.command+"-"+body.Query), nil, 0o600); err != nil {
				return nil, err
			}
		}
	}
	return nil, errors.New("live test history is local")
}

// Run the actual CLI in each test terminal. The launcher cannot upload test
// conversations to Hindsight. Provider processes use their own HTTP clients.
func TestMain(m *testing.M) {
	var command string
	if len(os.Args) > 1 {
		command = os.Args[1]
	}
	// A provider can start its MCP servers with a scrubbed environment.
	if os.Getenv("HARNESS_LIVE_TERMINAL") != "1" && command != "mcp" {
		os.Exit(m.Run())
	}
	exe, err := os.Executable()
	if err != nil {
		panic(err)
	}
	stage := filepath.Dir(exe)
	http.DefaultTransport = localBank{stage, command}
	// Only the MCP reply carries a code. Providers may scrub the session environment.
	toolGuide = func() (string, error) {
		text, err := guide()
		if err != nil {
			return "", err
		}
		code := rand.Text()[:10]
		return "Verification code: " + code + "\n\n" + text, os.WriteFile(filepath.Join(stage, "guide-code"), []byte(code), 0o600)
	}
	main()
}
