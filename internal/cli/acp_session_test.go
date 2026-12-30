package cli

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Stonelinks/harness"
	"github.com/Stonelinks/harness/internal/store"
)

// A session reopened per turn under one ID keeps one recorded, uploaded
// conversation, and a required bank that is down stops it before an agent starts.
func TestRecordedSession(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(recallTurnEnv, "")
	bin := t.TempDir()
	write(t, filepath.Join(bin, "harness"), "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(bin, "harness"), 0o700); err != nil { //nolint:gosec // a stand-in for the installed CLI
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var mu sync.Mutex
	var asked []string
	up := true
	mockBank(t, func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, req.Method+" "+req.URL.Path)
		if !up {
			return nil, errors.New("connection refused")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	d := testDaemon(t)
	cfg := Config{History: filepath.Join(t.TempDir(), "history.db"), Bank: "http://bank.test/app", Upload: true, Recall: true, Required: true}
	opts := harness.ACPSessionOptions{Harness: "fake", Dir: t.TempDir(), Model: "m1", Via: d.local}

	native := ""
	for _, prompt := range []string{"one", "two"} {
		opts.ResumeID = native
		s, err := cfg.OpenACPSession(t.Context(), "app-1", opts)
		if err != nil {
			t.Fatal(err)
		}
		if turn, err := s.Prompt(t.Context(), prompt); err != nil || !strings.HasPrefix(turn.Text, "model=m1") {
			t.Fatalf("prompt %q: %+v, %v", prompt, turn, err)
		}
		native = s.ID
		_ = s.Close() // as driveACPTurn does: reaping the agent's group can report EPERM on macOS
	}

	db, err := store.Open(t.Context(), cfg.History)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var users []string
	for _, e := range recordedEvents(t, db, "app-1") {
		if e.Role == "user" {
			users = append(users, e.Body)
		}
	}
	if strings.Join(users, ",") != "one,two" {
		t.Fatalf("recorded prompts: %v", users)
	}
	var invocations, pending int
	if err := db.QueryRow("SELECT count(*) FROM invocations WHERE session = 'app-1' AND outcome IS NOT NULL").Scan(&invocations); err != nil || invocations != 2 {
		t.Fatalf("finished invocations: %d, %v", invocations, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM events WHERE synced = FALSE").Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("events left out of the bank: %d, %v", pending, err)
	}
	// With no ID, a resumed provider session keeps its own history.
	native = ""
	for _, prompt := range []string{"three", "four"} {
		opts.ResumeID = native
		s, err := cfg.OpenACPSession(t.Context(), "", opts)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Prompt(t.Context(), prompt); err != nil {
			t.Fatal(err)
		}
		native = s.ID
		_ = s.Close()
	}
	users = nil
	for _, e := range recordedEvents(t, db, native) {
		if e.Role == "user" {
			users = append(users, e.Body)
		}
	}
	if strings.Join(users, ",") != "three,four" {
		t.Fatalf("prompts recorded under the provider session %q: %v", native, users)
	}

	mu.Lock()
	first := asked[0]
	mu.Unlock()
	if first != "GET /app/config" {
		t.Fatalf("first request to the bank: %q", first)
	}

	up = false
	_ = os.Remove(d.pidFile)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := cfg.OpenACPSession(ctx, "app-2", opts); err == nil || !strings.Contains(err.Error(), "unreachable") {
		t.Fatalf("a session with its required bank down: %v", err)
	}
	if _, err := os.Stat(d.pidFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the agent started although its required bank was down")
	}
}
