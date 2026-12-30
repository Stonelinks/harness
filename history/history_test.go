package history

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Stonelinks/harness"
)

var harnessRequest = harness.ACPRequest{Harness: "claude", Prompt: "never sent"}

// The switches are checked before anything runs: each names what it needs.
func TestCheckConfiguration(t *testing.T) {
	if err := (Config{}).Check(t.Context()); err != nil {
		t.Fatalf("the zero configuration asks for nothing: %v", err)
	}
	for name, c := range map[string]Config{
		"history file": {Memory: Memory{Bank: "http://bank", Upload: true}},
		"bank URL":     {Path: "h.db", Memory: Memory{Recall: true}},
	} {
		if err := c.Check(t.Context()); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("configuration without a %s: %v", name, err)
		}
		if _, _, err := c.Prompt(t.Context(), harnessRequest); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("turn without a %s: %v", name, err)
		}
		if _, err := c.Recall(t.Context(), "q"); err == nil {
			t.Errorf("recall without a %s succeeded", name)
		}
	}
	if _, err := (Config{}).Recall(t.Context(), "q"); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Errorf("recall with no memory: %v", err)
	}
	for _, title := range []string{" ", "\xff"} {
		if _, _, err := (Config{}).PromptWithTitle(t.Context(), harnessRequest, title); err == nil || !strings.Contains(err.Error(), "title is") {
			t.Errorf("turn titled %q: %v", title, err)
		}
		if _, err := (Config{}).OpenACPSessionWithTitle(t.Context(), "s", harness.ACPSessionOptions{Harness: "claude"}, title); err == nil || !strings.Contains(err.Error(), "title is") {
			t.Errorf("session titled %q: %v", title, err)
		}
	}
}

// An explicit library Config must ignore an enclosing CLI delegation's
// HARNESS_RECALL_TURN and resolve its recall helper from Config.Runtime.
func TestRecallIsolatedFromCLIEnvAndUsesRuntime(t *testing.T) {
	t.Setenv("HARNESS_RECALL_TURN", "enclosing-cli-turn")
	t.Setenv("HARNESS_GRPC_ADDR", "127.0.0.1:1")

	hits := 0
	bank := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		switch r.URL.Path {
		case "/app/config":
			w.WriteHeader(http.StatusOK)
		case "/app/memories/recall":
			_, _ = io.WriteString(w, `{"results":[{"text":"app-memory"}]}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer bank.Close()

	runtimeDir := t.TempDir()
	binDir := filepath.Join(runtimeDir, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(binDir, "harness")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\n"), 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	// Empty PATH proves Runtime is used rather than PATH's CLI.
	t.Setenv("PATH", "")

	cfg := Config{
		Runtime: runtimeDir,
		Memory:  Memory{Bank: bank.URL + "/app", Recall: true, Required: true},
	}
	if err := cfg.Check(t.Context()); err != nil {
		t.Fatalf("Check with HARNESS_RECALL_TURN set: %v", err)
	}
	got, err := cfg.Recall(t.Context(), "anything")
	if err != nil || !strings.Contains(got, "app-memory") {
		t.Fatalf("Recall with HARNESS_RECALL_TURN set: %q, %v", got, err)
	}
	if hits != 2 {
		t.Fatalf("expected 2 direct hits to app bank, got %d", hits)
	}
	server, err := cfg.internal().RecallServer()
	if err != nil {
		t.Fatalf("RecallServer: %v", err)
	}
	wantHelper, err := filepath.EvalSymlinks(helper)
	if err != nil {
		t.Fatal(err)
	}
	if server.Command != wantHelper {
		t.Fatalf("RecallServer command = %q, want %q", server.Command, wantHelper)
	}
	if server.Env["HARNESS_MEMORY_BANK"] != bank.URL+"/app" || server.Env["HARNESS_RECALL_TURN"] != "off" {
		t.Fatalf("RecallServer env = %v", server.Env)
	}
	// Missing helper in an explicit Runtime errors rather than falling back.
	bad := Config{Runtime: t.TempDir(), Memory: Memory{Bank: bank.URL + "/app", Recall: true}}
	if _, err := bad.internal().RecallServer(); err == nil {
		t.Fatal("RecallServer with empty Runtime succeeded")
	}
}

// FromEnv is the CLI's configuration: memory required by default, optional or
// off as its variables say.
func TestFromEnv(t *testing.T) {
	t.Setenv("HARNESS_HISTORY", "")
	t.Setenv("HARNESS_RECALL_TURN", "")
	t.Setenv("HARNESS_MEMORY_OPTIONAL", "")
	t.Setenv("HARNESS_MEMORY_BANK", "http://bank.test/b")
	if c := FromEnv(); c.Path == "" || c.Memory != (Memory{Bank: "http://bank.test/b", Upload: true, Recall: true, Required: true}) {
		t.Errorf("default: %+v", c)
	}
	t.Setenv("HARNESS_MEMORY_OPTIONAL", "1")
	if c := FromEnv(); c.Memory.Required || !c.Memory.Upload {
		t.Errorf("optional: %+v", c)
	}
	t.Setenv("HARNESS_MEMORY_BANK", "off")
	if c := FromEnv(); c.Path == "" || c.Memory != (Memory{}) {
		t.Errorf("off: %+v", c)
	}
}
