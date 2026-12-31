//go:build live

package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
)

type liveSession struct {
	provider, id, pane string
	words              []string
}

func livePrompt(word string) string { return "Reply with only this word:\n" + word }

// Chunk boundaries differ by provider, including between ACP and native. User
// input must match byte for byte, and each reply must belong to its own turn.
func liveMatches(events transcript, words []string) bool {
	var joined transcript
	for _, e := range events {
		if e.Role == "assistant" && len(joined) > 0 && joined[len(joined)-1].Role == e.Role {
			joined[len(joined)-1].Body += e.Body
		} else {
			joined.add(e.Role, e.Body)
		}
	}
	if len(joined) != 2*len(words) {
		return false
	}
	for i, word := range words {
		user, reply := joined[2*i], joined[2*i+1]
		if user.Role != "user" || user.Body != livePrompt(word) || reply.Role != "assistant" || !strings.EqualFold(strings.Trim(reply.Body, " \r\n.!*`"), word) {
			return false
		}
	}
	return true
}

type liveMux struct {
	t                 *testing.T
	socket, work, cli string
}

var liveComposer = regexp.MustCompile(`context: [0-9]+%`)

func (m liveMux) tmux(args ...string) string {
	m.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tmux", append([]string{"-f", "/dev/null", "-S", m.socket}, args...)...).CombinedOutput() //nolint:gosec // argv controls only the test's private terminal server
	if err != nil {
		m.t.Fatalf("tmux %s: %v: %s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

func (m liveMux) start(args ...string) string {
	return m.tmux(append([]string{"new-window", "-dP", "-F", "#{pane_id}", "-t", "live:", "-c", m.work, m.cli}, args...)...)
}

func (m liveMux) stop(pane string) {
	if m.tmux("display-message", "-p", "-t", pane, "#{pane_dead}") == "1" {
		return
	}
	pid, err := strconv.Atoi(m.tmux("display-message", "-p", "-t", pane, "#{pane_pid}"))
	if err != nil || pid <= 1 {
		m.t.Fatalf("bad launcher PID for pane %s", pane)
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		m.t.Fatal(err)
	}
}

func (m liveMux) checkPane(s *liveSession, what string, deadline time.Time) {
	m.t.Helper()
	dead := m.tmux("display-message", "-p", "-t", s.pane, "#{pane_dead}")
	if dead != "1" && time.Now().Before(deadline) {
		return
	}
	screen := strings.ToLower(m.tmux("capture-pane", "-p", "-t", s.pane))
	var hints []string
	for _, hint := range []string{"trust", "sign in", "log in", "authenticate", "permission", "onboarding", "update", "theme", "quota", "error", "retry", "unauthorized"} {
		if strings.Contains(screen, hint) {
			hints = append(hints, hint)
		}
	}
	m.t.Fatalf("%s %s: waiting for %s (pane %s dead=%s, screen hints %v)", s.provider, s.id, what, s.pane, dead, hints)
}

func (m liveMux) wait(s *liveSession, what string, ready func() bool) {
	m.t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for !ready() {
		m.checkPane(s, what, deadline)
		time.Sleep(200 * time.Millisecond)
	}
}

func (m liveMux) waitExit(s *liveSession) {
	m.t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for m.tmux("display-message", "-p", "-t", s.pane, "#{pane_dead}") != "1" {
		if time.Now().After(deadline) {
			m.t.Fatalf("%s: launcher did not finish its final capture", s.provider)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (m liveMux) composer(s *liveSession) {
	m.t.Helper()
	m.wait(s, "native composer", func() bool {
		screen := strings.ToLower(m.tmux("capture-pane", "-p", "-t", s.pane))
		if strings.Contains(screen, "not logged in") || strings.Contains(screen, "not signed in") {
			return false
		}
		switch s.provider {
		case harness.Claude, harness.Codex:
			return strings.Contains(screen, "for shortcuts") || strings.Contains(screen, "\n›") || strings.Contains(screen, "\n❯")
		case harness.Kimi:
			return liveComposer.MatchString(screen)
		default:
			return strings.Contains(screen, "for shortcuts") || strings.Contains(screen, "type a message") || strings.Contains(screen, "ask anything") || strings.Contains(screen, "type your message")
		}
	})
}

func (m liveMux) send(s *liveSession, word string) {
	m.t.Helper()
	m.composer(s)
	m.tmux("set-buffer", "-b", "prompt", livePrompt(word))
	m.tmux("paste-buffer", "-b", "prompt", "-d", "-p", "-t", s.pane)
	time.Sleep(120 * time.Millisecond)
	m.tmux("send-keys", "-t", s.pane, "Enter")
}

func TestLiveSessions(t *testing.T) {
	stage := os.Getenv("HARNESS_LIVE_DIR")
	if stage == "" {
		t.Skip("set HARNESS_LIVE_DIR to the staged binaries to test signed-in providers")
	}
	providers := strings.Fields(os.Getenv("HARNESS_LIVE_PROVIDERS"))
	for i, p := range providers {
		if !slices.Contains(harness.Embedded().IDs(), p) || slices.Contains(providers[:i], p) {
			t.Fatalf("unknown or duplicate live provider %q", p)
		}
	}
	if len(providers) == 0 {
		t.Fatal("select at least one live provider")
	}
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	liveHome(t, providers, work)
	mockBank(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	})
	db := testHistoryDB(t)
	m := liveMux{t, filepath.Join(stage, "tmux.sock"), work, filepath.Join(stage, "harness")}
	keeper := m.tmux("new-session", "-dP", "-F", "#{pane_id}", "-x", "120", "-y", "35", "-s", "live", "-c", work, "sleep", "720")
	m.tmux("set-option", "-gw", "remain-on-exit", "on")
	t.Cleanup(func() {
		for pane := range strings.FieldsSeq(m.tmux("list-panes", "-a", "-F", "#{pane_id}")) {
			if pane != keeper {
				m.stop(pane)
			}
		}
		m.tmux("kill-server")
	})

	started := time.Now()
	var sessions []*liveSession
	const first = "maple"
	// Bind each pane to its launcher row before starting its sibling. This
	// mapping is independent of the native ID chosen by the recorder.
	for _, prefilled := range []bool{false, true} {
		for i, p := range providers {
			args := []string{"run", "--safe", "--tui", "--title", "Native " + p, p, "easy"}
			other := ""
			if prefilled {
				args = append(args, livePrompt(first))
				other = sessions[i].id
			}
			s := &liveSession{provider: p, pane: m.start(args...), words: []string{first}}
			m.wait(s, "launcher row", func() bool {
				err := db.QueryRow("SELECT id FROM sessions WHERE dir=? AND provider=? AND id<>?", work, p, other).Scan(&s.id)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					t.Fatal(err)
				}
				return err == nil
			})
			if !prefilled && len(recordedEvents(t, db, s.id)) != 0 {
				t.Fatalf("%s: empty TUI already has events", p)
			}
			sessions = append(sessions, s)
		}
		if !prefilled {
			for _, s := range sessions {
				m.composer(s)
			}
		}
	}
	n := len(providers)
	for _, s := range sessions[:n] {
		m.send(s, first)
	}
	awaitTurns := func(batch []*liveSession) map[string]time.Duration {
		t.Helper()
		last := make(map[string]time.Duration)
		pending := slices.Clone(batch)
		deadline := time.Now().Add(90 * time.Second)
		for len(pending) > 0 {
			pending = slices.DeleteFunc(pending, func(s *liveSession) bool {
				if liveMatches(recordedEvents(t, db, s.id), s.words) {
					last[s.provider] = time.Since(started).Round(time.Millisecond)
					return true
				}
				m.checkPane(s, fmt.Sprintf("%d archived turns ending in %q", len(s.words), s.words[len(s.words)-1]), deadline)
				return false
			})
			if len(pending) > 0 {
				time.Sleep(200 * time.Millisecond)
			}
		}
		return last
	}
	pairTimes := awaitTurns(sessions)
	live := strings.Fields(m.tmux("list-panes", "-a", "-F", "#{?pane_dead,,#{pane_id}}"))
	for _, s := range sessions {
		if !slices.Contains(live, s.pane) {
			t.Fatalf("%s pane %s exited before the concurrency check", s.provider, s.pane)
		}
	}
	t.Logf("%d simultaneous native TUIs (%s, two each) recorded the identical opener in %s", len(sessions), strings.Join(providers, ", "), time.Since(started).Round(time.Millisecond))
	for _, p := range providers {
		t.Logf("%s: both opening replies visible in SQLite at %s from the first launch", p, pairTimes[p])
	}
	// Distinguish each original terminal while its sibling is still open. A
	// recorder that swaps siblings and then resumes its own wrong ID must fail.
	for i, s := range sessions[:n] {
		s.words = append(s.words, []string{"birch", "cedar", "elm", "fir"}[i])
		m.send(s, s.words[1])
	}
	awaitTurns(sessions[:n])
	for _, s := range sessions {
		m.stop(s.pane)
	}
	for _, s := range sessions {
		m.waitExit(s)
	}
	// A one-shot follow-up lands in the conversation its TUI left behind.
	for i, s := range sessions[:n] {
		word := []string{"holly", "lime", "plane", "willow"}[i]
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		cmd := exec.CommandContext(ctx, m.cli, "run", "--continue", s.id, "--safe", livePrompt(word)) //nolint:gosec // the test's own CLI build
		cmd.Dir = work
		out, err := cmd.CombinedOutput()
		cancel()
		if err != nil {
			t.Fatalf("%s: one-shot continue: %v\n%s", s.provider, err, out)
		}
		s.words = append(s.words, word)
	}
	if slices.Contains(providers, harness.Antigravity) {
		res, err := harness.Embedded().Resolve(harness.Antigravity, "easy")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		defer cancel()
		_, err = ACPPrompt(ctx, harness.ACPRequest{Via: harness.Local{Argv: []string{"agy", "acp", "--include-default-customizations=false"}, Dir: work}, Harness: harness.Antigravity, Dir: work, Model: res.Model, Prompt: livePrompt("acorn")})
		if err != nil {
			t.Fatal(err)
		}
		s := &liveSession{provider: harness.Antigravity, words: []string{"acorn"}}
		if err := db.QueryRow("SELECT s.id FROM sessions s JOIN events e ON e.session=s.id WHERE s.provider=? AND e.seq=0 AND e.role='user' AND e.body=?", harness.Antigravity, livePrompt("acorn")).Scan(&s.id); err != nil {
			t.Fatal(err)
		}
		if !liveMatches(recordedEvents(t, db, s.id), s.words) {
			t.Fatal("ACP opener was not captured exactly once")
		}
		sessions = append(sessions, s)
	}
	for _, s := range sessions[n:] {
		s.pane = m.start("resume", "--safe", s.id)
	}
	for i, s := range sessions[n:] {
		word := []string{"ash", "beech", "pine", "yew", "oak"}[i]
		s.words = append(s.words, word)
		m.send(s, word)
	}
	awaitTurns(sessions[n:])
	for _, s := range sessions[n:] {
		m.stop(s.pane)
	}
	paths := map[string]bool{}
	for _, s := range sessions {
		m.waitExit(s)
		if s.words[0] == first {
			if title, source := titleOf(t, db, s.id); title != "Native "+s.provider || source != titleExplicit {
				t.Fatalf("%s title after native continuation: %q (%s)", s.provider, title, source)
			}
		}
		var native, path string
		if err := db.QueryRow("SELECT native,COALESCE(a.path,s.path) FROM sessions s LEFT JOIN acp_resume a ON a.session=s.id WHERE s.id=?", s.id).Scan(&native, &path); err != nil {
			t.Fatal(err)
		}
		home := providerHome(s.provider, os.Environ())
		if slices.Contains(sessions[:n], s) {
			r := sessionLaunch{Session: &pb.Session{Id: s.id}}
			home = r.safeArchive()
			original, err := nativePath(providerHome(s.provider, os.Environ()), s.provider, native)
			if err != nil || original == "" {
				t.Fatalf("%s missing original record", s.provider)
			}
			before, _, readErr := readTranscript(original, s.provider)
			if readErr != nil || !liveMatches(before, s.words[:2]) {
				t.Fatalf("%s isolated turn touched original conversation: %v", s.provider, readErr)
			}
		}
		expected, err := nativePath(home, s.provider, native)
		if err != nil || path == "" || expected != path || paths[path] {
			t.Fatalf("%s: missing, shared or incorrect native path for %s", s.provider, s.id)
		}
		paths[path] = true
		events, raw, err := readTranscript(path, s.provider)
		if err != nil || !liveMatches(events, s.words) || !liveMatches(recordedEvents(t, db, s.id), s.words) {
			t.Fatalf("%s %s: native and SQLite must each contain its exact exchanges: %v", s.provider, s.id, err)
		}
		if stored := recordedTraces(t, db, s.id, path); len(raw) == 0 || !reflect.DeepEqual(stored, raw) {
			t.Fatalf("%s %s: native raw records and SQLite differ: %v", s.provider, s.id, stored)
		}
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM sessions").Scan(&count); err != nil || count != len(sessions) {
		t.Fatalf("resume created extra session rows: got %d, want %d (%v)", count, len(sessions), err)
	}
	t.Logf("%d conversations, %d short model turns, each verified against its native record and SQLite", count, 2*count+n)
}
