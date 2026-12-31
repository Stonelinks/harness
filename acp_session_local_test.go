package harness_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Stonelinks/harness"
	"github.com/Stonelinks/harness/acp"
)

// TestLocalSessionAgent runs as the child of TestLocalSessionTeardown.
func TestLocalSessionAgent(t *testing.T) {
	mode := os.Getenv("HARNESS_TEST_SESSION_AGENT")
	if mode == "" {
		t.Skip("subprocess fixture")
	}
	p := peer{t, json.NewDecoder(os.Stdin), os.Stdout}
	p.respond(p.read("initialize"), "{}")
	id := strconv.Itoa(os.Getpid())
	var detached int
	if mode == "detached" {
		cmd := exec.Command("sleep", "30")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		detached = cmd.Process.Pid
	}
	p.respond(p.read("session/new"), fmt.Sprintf(`{"sessionId":%q,"detached":%d}`, id, detached))
	prompt := p.read("session/prompt")
	// More than a pipe buffer on each stream, with a final update just before exit.
	if _, err := io.WriteString(os.Stderr, strings.Repeat("diagnostic", 32<<10)); err != nil {
		t.Fatal(err)
	}
	p.update(id, strings.Repeat("x", 128<<10))
	p.update(id, "last")
	switch mode {
	case "detached", "exit":
		os.Exit(7)
	case "hang":
		time.Sleep(30 * time.Second)
	default:
		p.respond(prompt, `{"stopReason":"end_turn"}`)
		if _, err := p.in.Token(); !errors.Is(err, io.EOF) {
			t.Fatalf("want EOF on shutdown, got %v", err)
		}
		if seconds, ok := strings.CutPrefix(mode, "linger"); ok {
			cmd := exec.Command("sh", "-c", `sleep "$1"; echo done >flushed`, "sh", seconds) //nolint:gosec // the test's own duration
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
		} else if mode == "group" {
			// The CLI persists its transcript after its adapter has exited.
			cmd := exec.Command("sh", "-c", `while kill -0 "$1" 2>/dev/null; do sleep 0.01; done; echo done >flushed`, "sh", id) //nolint:gosec // the only argument is our own PID
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile("flushed", []byte("done"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	os.Exit(0)
}

func TestLocalSessionTeardown(t *testing.T) {
	for _, mode := range []string{"orderly", "group", "exit", "hang", "detached"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			received := make(chan struct{})
			s, err := harness.OpenACPSession(ctx, harness.ACPSessionOptions{
				Harness: "fixture", Dir: dir,
				Via: harness.Local{Dir: dir, Argv: []string{os.Args[0], "-test.run=^TestLocalSessionAgent$"},
					Env: append(os.Environ(), "GORACE=atexit_sleep_ms=0", "HARNESS_TEST_SESSION_AGENT="+mode)},
				OnRawUpdate: func(raw json.RawMessage) error {
					if strings.Contains(string(raw), `"text":"last"`) {
						close(received)
					}
					return nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			pid, err := strconv.Atoi(s.ID)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "detached" {
				var result struct{ Detached int }
				if err := json.Unmarshal(s.OpenResult, &result); err != nil || result.Detached <= 0 {
					t.Fatalf("detached pid = %s, %v", s.OpenResult, err)
				}
				defer func() { _ = syscall.Kill(result.Detached, syscall.SIGKILL) }()
			}
			// A turn can have its own context. Terminating the owner's lifetime
			// must still unblock it and reap the local process.
			if mode == "hang" {
				go func() {
					select {
					case <-received:
						cancel()
					case <-ctx.Done():
					}
				}()
			}
			turn, err := s.Prompt(t.Context(), "go")
			switch mode {
			case "orderly", "group":
				if err != nil || turn.StopReason != "end_turn" {
					t.Fatalf("orderly stop = %q, %v", turn.StopReason, err)
				}
			case "hang":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("owner cancellation = %v", err)
				}
			default:
				if !errors.Is(err, acp.ErrClosed) || !strings.Contains(err.Error(), "fixture exited during session/prompt") {
					t.Fatalf("exit during prompt = %v", err)
				}
			}
			if want := strings.Repeat("x", 128<<10) + "last"; turn.Text != want {
				t.Fatalf("final output: got %d bytes, want %d", len(turn.Text), len(want))
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := syscall.Wait4(pid, nil, syscall.WNOHANG, nil); !errors.Is(err, syscall.ECHILD) {
				t.Fatalf("child %d was not reaped: %v", pid, err)
			}
			if mode == "orderly" || mode == "group" {
				if _, err := os.Stat(filepath.Join(dir, "flushed")); err != nil {
					t.Fatalf("agent failed to flush on EOF: %v", err)
				}
			}
		})
	}
}

// openLingering finishes a turn with an agent whose group lives on for seconds
// after its stdin closes and then writes flushed.
func openLingering(ctx context.Context, t *testing.T, dir, seconds string) *harness.ACPSession {
	t.Helper()
	s, err := harness.OpenACPSession(ctx, harness.ACPSessionOptions{Harness: "fixture", Dir: dir, Via: harness.Local{
		Dir: dir, Argv: []string{os.Args[0], "-test.run=^TestLocalSessionAgent$"}, CloseGrace: time.Minute,
		Env: append(os.Environ(), "GORACE=atexit_sleep_ms=0", "HARNESS_TEST_SESSION_AGENT=linger"+seconds),
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if _, err := s.Prompt(ctx, "go"); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestLocalCloseGrace(t *testing.T) {
	t.Run("waits for the group", func(t *testing.T) {
		dir := t.TempDir()
		s := openLingering(t.Context(), t, dir, "2") // longer than the default grace
		pid, err := strconv.Atoi(s.ID)
		if err != nil || pid <= 1 {
			t.Fatalf("bad group ID %q", s.ID)
		}
		start := time.Now()
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Kill(-pid, 0); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("group still present after orderly close: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "flushed")); err != nil {
			t.Errorf("group killed before it finished: %v", err)
		}
		if d := time.Since(start); d > 30*time.Second {
			t.Errorf("Close took %v after the group emptied", d)
		}
	})
	t.Run("cancel during close", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s := openLingering(ctx, t, t.TempDir(), "120")
		pid, err := strconv.Atoi(s.ID)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		time.AfterFunc(200*time.Millisecond, cancel)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d > 30*time.Second {
			t.Errorf("Close took %v after the context was canceled", d)
		}
		// The killed orphans stay in the group until init reaps them.
		for syscall.Kill(-pid, 0) == nil {
			if time.Since(start) > 30*time.Second {
				t.Fatal("group survived cancellation")
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}

// startHook runs started between the agent's start and the ACP handshake.
type startHook struct {
	harness.Local
	started func()
}

func (h startHook) Connect(ctx context.Context, id string) (io.ReadWriteCloser, error) {
	conn, err := h.Local.Connect(ctx, id)
	if err == nil {
		h.started()
	}
	return conn, err
}

// The command given to Wrap tells a caller the group ID from the start and,
// after Close, how the agent exited.
func TestLocalWrapProcess(t *testing.T) {
	var cmd *exec.Cmd
	var stderr bytes.Buffer
	pgid, dir := 0, t.TempDir()
	s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{Harness: "fixture", Dir: dir, Via: startHook{
		Local: harness.Local{Dir: dir, Argv: []string{os.Args[0], "-test.run=^TestLocalSessionAgent$"}, Stderr: &stderr,
			Env:  append(os.Environ(), "GORACE=atexit_sleep_ms=0", "HARNESS_TEST_SESSION_AGENT=exit"),
			Wrap: func(c *exec.Cmd) error { cmd = c; return nil }},
		started: func() {
			var err error
			if pgid, err = syscall.Getpgid(cmd.Process.Pid); err != nil {
				t.Error(err)
			}
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if pid := cmd.Process.Pid; pid != pgid || strconv.Itoa(pid) != s.ID {
		t.Errorf("pid = %d, group %d, agent says %s", pid, pgid, s.ID)
	}
	if _, err := s.Prompt(t.Context(), "go"); !errors.Is(err, acp.ErrClosed) {
		t.Fatalf("exit during prompt = %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if code := cmd.ProcessState.ExitCode(); code != 7 || !strings.Contains(stderr.String(), "diagnostic") {
		t.Errorf("exit code = %d, %d bytes of stderr", code, stderr.Len())
	}
}

func TestLocalWrapAndStderr(t *testing.T) {
	t.Setenv("HARNESS_TEST_SESSION_AGENT", "") // only Wrap may select the fixture
	dir := t.TempDir()
	var stderr bytes.Buffer // read only after Close, which waits for the copy
	local := harness.Local{Dir: dir, Argv: []string{os.Args[0], "-test.run=^TestLocalSessionAgent$"},
		Env: append(os.Environ(), "GORACE=atexit_sleep_ms=0"), Stderr: &stderr,
		Wrap: func(cmd *exec.Cmd) error {
			sh, err := exec.LookPath("sh")
			cmd.Path, cmd.Args = sh, append([]string{"sh", "-c", `echo wrapped >&2; exec "$@"`, "sh"}, cmd.Args...)
			cmd.Env = append(cmd.Env, "HARNESS_TEST_SESSION_AGENT=orderly")
			return err
		}}
	s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{Harness: "fixture", Dir: dir, Via: local})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := s.Prompt(t.Context(), "go")
	if err != nil || turn.StopReason != "end_turn" {
		t.Fatalf("turn = %q, %v", turn.StopReason, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if out := stderr.String(); !strings.HasPrefix(out, "wrapped\n") || !strings.Contains(out, "diagnostic") {
		t.Errorf("stderr = %.40q (%d bytes)", out, len(out))
	}

	stop := errors.New("refused")
	local.Wrap = func(*exec.Cmd) error { return stop }
	if _, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{Harness: "fixture", Dir: dir, Via: local}); !errors.Is(err, stop) {
		t.Errorf("open with a failing Wrap = %v", err)
	}
}
