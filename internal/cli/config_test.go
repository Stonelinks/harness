package cli

import (
	"context"
	"errors"
	"io"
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

func TestFromEnv(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(MemoryBankEnv, "")
	t.Setenv(MemoryOptionalEnv, "")
	t.Setenv(recallTurnEnv, "")
	want := Config{History: filepath.Join(home, ".local", "share", "harness", "history.db"), Bank: bankURL, Upload: true, Recall: true, Required: true}
	if got := FromEnv(); got != want {
		t.Fatalf("the CLI with nothing set: %+v", got)
	}
	t.Setenv(MemoryOptionalEnv, "1")
	t.Setenv(MemoryBankEnv, "http://bank.test/b")
	want.Bank, want.Required = "http://bank.test/b", false
	if got := FromEnv(); got != want {
		t.Fatalf("another bank, not required: %+v", got)
	}
	// Off is no memory at all: nothing is asked of any bank.
	t.Setenv(MemoryOptionalEnv, "")
	t.Setenv(MemoryBankEnv, "off")
	mockBank(t, func(req *http.Request) (*http.Response, error) {
		t.Errorf("memory is off, yet %s was requested", req.URL)
		return nil, errors.New("off")
	})
	off := FromEnv()
	if off != (Config{History: want.History}) || off.Validate() != nil || RequireMemory(t.Context()) != nil {
		t.Fatalf("memory off: %+v", off)
	}
	db := testHistoryDB(t)
	off.backgroundUploads(db)()
	t.Setenv(recallTurnEnv, "00000000-0000-4000-8000-000000000000")
	if routed := FromEnv(); !routed.Recall || routed.Upload || routed.Required {
		t.Fatalf("a delegated turn on a machine with memory off: %+v", routed)
	}
	t.Setenv(recallTurnEnv, "")
	if _, err := Recall(t.Context(), "q"); err == nil {
		t.Fatal("recalled with memory off")
	}
}

// A turn does exactly what its configuration says, and nothing by default.
func TestConfiguredTurn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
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
		asked = append(asked, req.Method+" "+req.URL.String())
		if !up {
			return nil, errors.New("connection refused")
		}
		body := http.NoBody
		if strings.HasSuffix(req.URL.Path, "/recall") {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"results":[{"text":"Tabs, not spaces"}]}`))}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
	})
	requests := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), asked...)
	}
	d := testDaemon(t)
	req := harness.ACPRequest{Via: d.local, Harness: "fake", Dir: t.TempDir(), Model: "m1", Prompt: "go", Approve: func(string) bool { return true }}

	id, reply, err := Config{}.Prompt(t.Context(), req)
	if err != nil || id == "" || !strings.HasPrefix(reply.Text, "model=m1") {
		t.Fatalf("a turn with no configuration: %q %+v, %v", id, reply, err)
	}
	if _, err := os.Stat(filepath.Join(home, ".local")); !errors.Is(err, os.ErrNotExist) || len(requests()) != 0 {
		t.Fatalf("a turn with no configuration left history or asked a bank: %v, %v", err, requests())
	}

	const bank = "http://bank.test/v1/default/banks/app"
	cfg := Config{History: filepath.Join(t.TempDir(), "app", "history.db"), Bank: bank, Upload: true, Recall: true, Required: true}
	id, reply, err = cfg.Prompt(t.Context(), req)
	if err != nil || !strings.HasPrefix(reply.Text, "model=m1") {
		t.Fatalf("a configured turn: %+v, %v", reply, err)
	}
	db, err := store.Open(t.Context(), cfg.History)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if events := recordedEvents(t, db, id); len(events) == 0 || events[0].Body != "go" {
		t.Fatalf("the configured history file lacks the turn: %v", events)
	}
	var pending int
	if err := db.QueryRow("SELECT count(*) FROM events WHERE synced = FALSE").Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("events left out of the bank: %d, %v", pending, err)
	}
	if got := requests(); len(got) < 2 || got[0] != "GET "+bank+"/config" || got[len(got)-1] != "POST "+bank+"/memories" {
		t.Fatalf("requests to the configured bank: %v", got)
	}
	if found, err := cfg.Search(t.Context(), "indentation"); err != nil || !strings.Contains(found, "Tabs, not spaces") {
		t.Fatalf("recall from the configured bank: %q, %v", found, err)
	}
	if server, err := cfg.RecallServer(); err != nil || server.Command != filepath.Join(bin, "harness") || server.Env[MemoryBankEnv] != bank {
		t.Fatalf("recall server: %+v, %v", server, err)
	}

	// A required bank that is down stops the turn before any agent starts.
	up = false
	_ = os.Remove(d.pidFile)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, _, err := cfg.Prompt(ctx, req); err == nil || !strings.Contains(err.Error(), "unreachable") {
		t.Fatalf("a turn with its required bank down: %v", err)
	}
	if _, err := os.Stat(d.pidFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the agent started although its required bank was down")
	}
	cfg.Required = false
	if _, reply, err := cfg.Prompt(t.Context(), req); err != nil || !strings.HasPrefix(reply.Text, "model=m1") {
		t.Fatalf("a turn with an optional bank down: %+v, %v", reply, err)
	}
}
