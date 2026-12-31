package cli

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
)

// historyOff turns history off for one test, fails it if anything asks a
// bank, and returns where the history file would be.
func historyOff(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, name := range []string{sessionEnv, delegateDepthEnv, recallTurnEnv, GRPCAddrEnv, MemoryBankEnv, MemoryOptionalEnv} {
		t.Setenv(name, "")
	}
	t.Setenv(HistoryEnv, "off")
	mockBank(t, func(req *http.Request) (*http.Response, error) {
		t.Errorf("history is off, yet %s was requested", req.URL)
		return nil, errors.New("off")
	})
	return filepath.Join(home, ".local", "share", "harness", "history.db")
}

func noHistoryFile(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("history file with history off: %v", err)
	}
}

// History off is the zero Config: no saved session to list, show or
// continue, no bank, no remote native run, and agent tools inherit it.
func TestHistoryOff(t *testing.T) {
	db := historyOff(t)
	t.Setenv(recallTurnEnv, "00000000-0000-4000-8000-000000000000")
	if c := FromEnv(); c != (Config{}) || RequireMemory(t.Context()) != nil {
		t.Fatalf("history off: %+v", c)
	}
	if _, err := Recall(t.Context(), "q"); err == nil {
		t.Fatal("recalled with history off")
	}
	id := "00000000-0000-4000-8000-000000000001"
	_, listErr := History("")
	_, showErr := SessionDetails(id)
	_, savedErr := SavedSession(id, false)
	_, resumeErr := (Manifest{}).Resume(id, "again", false, false, "", Unscoped)
	_, nativeErr := IsNative(id)
	for _, err := range []error{listErr, showErr, savedErr, resumeErr, nativeErr} {
		if !errors.Is(err, errNoHistory) {
			t.Fatalf("saved session with history off: %v", err)
		}
	}
	if _, _, _, _, err := NativeCallback(t.Context(), "user@box", nil, true); err == nil || !strings.Contains(err.Error(), HistoryEnv) {
		t.Fatalf("remote native run with history off: %v", err)
	}
	if server := ToolsMCP(true)["harness"]; server.Env[HistoryEnv] != "off" {
		t.Fatalf("agent tools lost history off: %+v", server)
	}
	c := &Cmd{Cmd: &harness.Cmd{Argv: []string{"/bin/sh", "-c", "exit 27"}}, record: &sessionLaunch{Session: &pb.Session{Provider: harness.Claude}}}
	if code, err := Run(c, false); err != nil || code != 27 || c.SessionID() != "" {
		t.Fatalf("native run with history off: %d %q, %v", code, c.SessionID(), err)
	}
	noHistoryFile(t, db)
}

// A delegation with history off records nothing at any depth, and leaves
// the daemon's other callers recording as before.
func TestHistoryOffDelegation(t *testing.T) {
	db := historyOff(t)
	// The daemon's own environment has history off, as when a caller with
	// history off started it.
	d := testDaemon(t)
	t.Setenv(GRPCAddrEnv, d.addr)
	dir := t.TempDir()
	id, reply, err := Delegate(t.Context(), "", "", harness.Resolution{Harness: "fake", Model: "branch"}, dir, "branch", false, false, "", nil)
	if err != nil || id != "" || !strings.HasPrefix(reply.Text, "model=branch") {
		t.Fatalf("delegation with history off: %q %+v, %v", id, reply, err)
	}
	_, reply, err = Delegate(t.Context(), "", "", harness.Resolution{Harness: "fake", Model: "recall"}, dir, "go", true, false, "", nil)
	if err != nil || !strings.Contains(reply.Text, "recall is not configured") {
		t.Fatalf("recall with history off: %+v, %v", reply, err)
	}
	noHistoryFile(t, db)

	t.Setenv(HistoryEnv, "")
	mockBank(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	})
	if id, _, err := Delegate(t.Context(), "", "", harness.Resolution{Harness: "fake", Model: "branch"}, dir, "branch", false, false, "", nil); err != nil || id == "" {
		t.Fatalf("delegation with history on: %q, %v", id, err)
	}
	if sessions, err := History(""); err != nil || len(sessions) != 3 {
		t.Fatalf("another caller's delegated sessions: %+v, %v", sessions, err)
	}
}
