package history

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Stonelinks/harness"
	acp "github.com/coder/acp-go-sdk"
)

// scripts/check-remote runs this against its disposable SSH host, where the
// antigravity provider is a fake that echoes each prompt.
func TestSSHTransport(t *testing.T) {
	dest := os.Getenv("HARNESS_CHECK_SSH")
	if dest == "" {
		t.Skip("scripts/check-remote names its disposable host in HARNESS_CHECK_SSH")
	}
	args := strings.Fields(os.Getenv("HARNESS_CHECK_SSH_ARGS"))
	t.Setenv("HOME", t.TempDir())
	ctx := t.Context()
	choice, err := harness.Embedded().Resolve(harness.Antigravity, "easy")
	if err != nil {
		t.Fatal(err)
	}
	via := harness.SSH{Host: dest, Args: args}
	req := harness.ACPRequest{Via: via, Harness: choice.Harness, Model: choice.Model, Effort: choice.Effort, Dir: "proj", Prompt: "relative"}
	if _, err := harness.ACPPrompt(ctx, req); err == nil {
		t.Error("a relative remote directory was accepted")
	}
	req.Dir = "/tmp"

	// A session takes several turns, and resumes by its ID over a new connection.
	opts := harness.ACPSessionOptions{Via: via, Harness: choice.Harness, Model: choice.Model, Effort: choice.Effort, Dir: req.Dir}
	prompt := func(text, want string) {
		t.Helper()
		session, err := harness.OpenACPSession(ctx, opts)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = session.Close() }()
		for _, text := range strings.Fields(text) {
			if turn, err := session.Prompt(ctx, text); err != nil || turn.Text != want+text {
				t.Fatalf("%s: %q, %v", text, turn.Text, err)
			}
		}
		opts.ResumeID = session.ID
	}
	prompt("one two", "")
	prompt("three", "resumed ")

	// A recorded turn keeps the machine it ran on.
	path := filepath.Join(t.TempDir(), "history.db")
	req.Prompt = "four"
	id, reply, err := Config{Path: path}.Prompt(ctx, req)
	if err != nil || reply.Text != "four" || reply.Session != "fixture" {
		t.Fatalf("recorded turn: %+v, %v", reply, err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var host string
	if err := db.QueryRowContext(ctx, "SELECT host FROM sessions WHERE id = ?", id).Scan(&host); err != nil || host != dest {
		t.Errorf("recorded host %q, %v; want %q", host, err, dest)
	}

	// The agent can recall from the caller without seeing the bank's URL.
	bank := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/private-bank/memories/recall" {
			t.Errorf("unexpected bank request %s", r.URL)
		}
		_, _ = io.WriteString(w, `{"results":[{"text":"caller-only"}]}`)
	}))
	defer bank.Close()
	req.Prompt = "recall"
	cfg := Config{Memory: Memory{Bank: bank.URL + "/private-bank", Recall: true}}
	if _, answer, err := cfg.Prompt(ctx, req); err != nil || !strings.Contains(answer.Text, "caller-only") {
		t.Fatalf("remote recall: %q %v", answer.Text, err)
	}

	// Cancelling a turn ends the provider it left hanging on the other machine.
	hang, cancel := context.WithCancel(ctx)
	defer cancel()
	req.Prompt = "hang"
	req.OnUpdate = func(acp.SessionUpdate) { cancel() }
	if _, err := harness.ACPPrompt(hang, req); err == nil {
		t.Fatal("a cancelled turn succeeded")
	}
	gone := slices.Concat(args, []string{dest, `pid="$(cat "$HOME/.harness/home/hang.pid")" && ! kill -0 "$pid"`})
	for range 60 {
		if exec.CommandContext(ctx, "ssh", gone...).Run() == nil { //nolint:gosec // the test's own host and check
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Error("the provider outlived its cancelled turn")
}
