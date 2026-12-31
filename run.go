package harness

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/term"
)

// Run runs the command on this process's terminal, waits for it, cleans up
// and returns its exit code. tui says the CLI's own TUI owns the terminal:
// Ctrl-C is then left to it. A one-shot Codex prompt never inherits stdin.
func Run(c *Cmd, tui bool) (int, error) { return RunObserved(c, tui, LaunchObserver{}) }

// LaunchObserver binds a caller-owned session to the child and tracks its lifetime.
type LaunchObserver struct {
	SessionID string
	Deadline  time.Time // optional one-shot process group deadline
	TimedOut  func()    // deadline expired, independent of provider exit status
	Prepare   func(*exec.Cmd)
	Started   func(*exec.Cmd, time.Time) func()
	// BeforeStart can enforce a one-shot launch policy after final command setup.
	BeforeStart func(*exec.Cmd) error
}

func (o LaunchObserver) notifyTimeout() {
	if o.TimedOut != nil {
		o.TimedOut()
	}
}

// RunObserved runs the command with optional launch callbacks.
func RunObserved(c *Cmd, tui bool, observer LaunchObserver) (int, error) {
	defer c.Cleanup()
	cmd := exec.Command(c.Argv[0], c.Argv[1:]...) //nolint:gosec // running the caller's command is the point
	cmd.Env, cmd.Dir = c.Env, c.Dir
	if c.bindSession != nil {
		cleanup, err := c.bindSession(cmd, observer.SessionID)
		if err != nil {
			return 1, err
		}
		if cleanup != nil {
			defer cleanup()
		}
	}
	if observer.Prepare != nil {
		observer.Prepare(cmd)
	}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	var out agyStdout
	var diag agyStderr
	if c.safeAgy && !tui {
		cmd.Stdout = io.MultiWriter(os.Stdout, &out)
		cmd.Stderr = io.MultiWriter(os.Stderr, &diag)
		cmd.WaitDelay = time.Second // descendants may inherit the pipes
	}
	// A timed child runs in a separate process group. Reading the foreground
	// terminal from that group would suspend it with SIGTTIN.
	timed := !tui && !observer.Deadline.IsZero()
	var notice codexStderr
	if !tui && c.codexPrompt {
		// A nil Stdin gives Codex /dev/null. It still asks for EOF on stderr.
		if cmd.Stdin == nil {
			notice.dst = os.Stderr
			cmd.Stderr = &notice
			cmd.WaitDelay = time.Second
		}
	} else if tui || (observer.BeforeStart == nil && !timed && term.IsTerminal(int(os.Stdin.Fd()))) {
		cmd.Stdin = os.Stdin
	}

	sigs := make(chan os.Signal, 2)
	grouped := timed || observer.BeforeStart != nil
	if tui || grouped {
		signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	} else {
		signal.Notify(sigs, syscall.SIGTERM)
	}
	defer signal.Stop(sigs)

	var timeout <-chan time.Time
	if timed {
		remaining := time.Until(observer.Deadline)
		if remaining <= 0 {
			observer.notifyTimeout()
			return 124, nil
		}
		timeout = time.After(remaining)
	}

	if grouped {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	if observer.BeforeStart != nil {
		if tui || c.FirstPrompt != "" {
			return 1, errors.New("one-shot launch policy cannot run a TUI")
		}
		if err := observer.BeforeStart(cmd); err != nil {
			return 1, err
		}
		if timed && !time.Now().Before(observer.Deadline) {
			observer.notifyTimeout()
			return 124, nil
		}
		select {
		case sig := <-sigs:
			if sig == syscall.SIGINT {
				return 130, nil
			}
			return 143, nil
		default:
		}
	}
	started := time.Now()
	var ptmx *os.File
	var err error
	if c.FirstPrompt != "" {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
		ptmx, err = pty.Start(cmd)
	} else {
		err = cmd.Start()
	}
	if err != nil {
		return 1, err
	}

	if observer.Started != nil {
		if finish := observer.Started(cmd, started); finish != nil {
			defer finish()
		}
	}

	done := make(chan struct{})
	stopped := make(chan struct{})
	var status int
	go func() {
		defer close(stopped)
		if grouped {
			// Descendants can hold output pipes open after the leader exits.
			defer func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }()
		}
		for {
			select {
			case s := <-sigs:
				if s == syscall.SIGINT {
					if tui {
						continue
					}
					status = 130
				} else {
					status = 143
				}
				if !grouped {
					_ = cmd.Process.Signal(syscall.SIGTERM)
					// A TUI may take its time over SIGTERM; don't let it hold up cleanup.
					time.AfterFunc(500*time.Millisecond, func() { _ = cmd.Process.Kill() })
					continue
				}
			case <-timeout:
				status = 124
			case <-done:
				return
			}
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
			select {
			case <-done:
			case <-time.After(500 * time.Millisecond):
				_ = cmd.Process.Kill()
			}
			return
		}
	}()

	if ptmx != nil {
		err = relayTerminal(cmd, ptmx, c.FirstPrompt)
	} else {
		err = cmd.Wait()
	}
	close(done)
	<-stopped
	if (observer.BeforeStart != nil || notice.dst != nil || (c.safeAgy && !tui)) && errors.Is(err, exec.ErrWaitDelay) {
		err = nil // only descendants still have the pipes open
	}
	if flushErr := notice.flush(); err == nil {
		err = flushErr
	}
	if status == 124 {
		observer.notifyTimeout()
		return 124, nil
	}
	code, err := ExitCode(err)
	if status != 0 {
		code = status
	} else if err == nil && code == 0 && !out.seen && diag.denied() {
		code = 1
	}
	return code, err
}

const codexNotice = "Reading additional input from stdin. Close stdin to start the turn.\n"

// Skip only the exact opening notice, including when it spans writes.
type codexStderr struct {
	dst     io.Writer
	matched int
}

func (d *codexStderr) Write(p []byte) (int, error) {
	rest := codexNotice[d.matched:]
	n := min(len(p), len(rest))
	if string(p[:n]) != rest[:n] {
		if err := d.flush(); err != nil {
			return 0, err
		}
		n = 0
	}
	d.matched += n
	if n == len(p) {
		return n, nil
	}
	written, err := d.dst.Write(p[n:])
	return n + written, err
}

func (d *codexStderr) flush() error {
	n := d.matched
	d.matched = len(codexNotice)
	if n == 0 || n == len(codexNotice) {
		return nil
	}
	_, err := io.WriteString(d.dst, codexNotice[:n])
	return err
}

// Antigravity can report an auto-denial on stderr and exit zero with no answer.
type agyStdout struct{ seen bool }

func (out *agyStdout) Write(p []byte) (int, error) {
	if len(bytes.TrimSpace(p)) > 0 {
		out.seen = true
	}
	return len(p), nil
}

const (
	agyDenialStart = `no output produced — a tool required the "`
	agyDenialEnd   = `" permission that headless mode cannot prompt for, so it was auto-denied.`
	agyAdvice      = ` Add an allow-rule under permissions.allow in settings.json `
)

// The line buffer below allows for the longest identifier matched here.
var agyDenialLine = regexp.MustCompile(`^(?:jetski|agy): ` + regexp.QuoteMeta(agyDenialStart) +
	`[a-z][a-z0-9_]{0,63}` + regexp.QuoteMeta(agyDenialEnd) +
	`(?:` + regexp.QuoteMeta(agyAdvice) + `|\r?$)`)

type agyStderr struct {
	line  [len("jetski: "+agyDenialStart+agyDenialEnd+agyAdvice) + 64]byte
	n     int
	found bool
}

func (d *agyStderr) denied() bool {
	return d.found || agyDenialLine.Match(d.line[:d.n])
}

func (d *agyStderr) Write(p []byte) (int, error) {
	for _, b := range p {
		if b == '\n' {
			d.found = d.denied()
			d.n = 0
		} else if d.n < len(d.line) {
			d.line[d.n] = b
			d.n++
		}
	}
	return len(p), nil
}

// ExitCode returns the shell exit status, including signal termination.
func ExitCode(err error) (int, error) {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal()), nil
		}
		return exit.ExitCode(), nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

const composerTimeout = 120 * time.Second

// The context meter appears only after Kimi's composer and model are ready;
// startup dialogs before it would swallow typed input.
var composerReady = regexp.MustCompile(`context: [0-9]+%`)

// relayTerminal wires a TUI started on ptmx to this terminal, submits prompt
// once the TUI is ready for it, and waits for the TUI to exit.
func relayTerminal(cmd *exec.Cmd, ptmx *os.File, prompt string) error {
	stdin := int(os.Stdin.Fd())
	if term.IsTerminal(stdin) {
		winch := make(chan os.Signal, 1)
		signal.Notify(winch, syscall.SIGWINCH)
		defer signal.Stop(winch)
		go func() {
			for range winch {
				_ = pty.InheritSize(os.Stdin, ptmx)
			}
		}()
		winch <- syscall.SIGWINCH
		if state, err := term.MakeRaw(stdin); err == nil {
			defer func() { _ = term.Restore(stdin, state) }()
		}
	}
	// This goroutine outlives the child, blocked on a stdin read; the caller
	// is expected to exit soon after a TUI run.
	go func() { _, _ = io.Copy(ptmx, os.Stdin) }()

	// The TUI's own children (MCP servers) can keep the PTY open after it
	// exits, so the relay ends when the TUI does, not at EOF.
	exited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		time.Sleep(100 * time.Millisecond) // let the last output through
		_ = ptmx.Close()
		exited <- err
	}()
	relayErr := relay(ptmx, os.Stdout, prompt, composerTimeout, func() { _ = cmd.Process.Kill() })
	if relayErr != nil {
		_ = cmd.Process.Kill()
	}
	waitErr := <-exited
	if relayErr != nil {
		return relayErr
	}
	return waitErr
}

// relay copies the TUI's output to out until the PTY closes. When the
// composer shows up it pastes prompt and presses Enter; if that takes longer
// than timeout it calls kill and reports the timeout.
func relay(ptmx io.ReadWriter, out io.Writer, prompt string, timeout time.Duration, kill func()) error {
	sent := make(chan struct{})
	timedOut := make(chan struct{})
	go func() {
		select {
		case <-time.After(timeout):
			close(timedOut)
			kill()
		case <-sent:
		}
	}()
	pending := true
	var tail []byte
	buf := make([]byte, 65536)
	for {
		n, err := ptmx.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				return werr
			}
			if pending {
				screen := append(append([]byte{}, tail...), buf[:n]...)
				if composerReady.Match(screen) {
					pending = false
					close(sent)
					if _, werr := fmt.Fprintf(ptmx, "\x1b[200~%s\x1b[201~", prompt); werr != nil {
						return werr
					}
					time.Sleep(100 * time.Millisecond) // Enter must be a separate input event
					if _, werr := ptmx.Write([]byte("\r")); werr != nil {
						return werr
					}
				} else {
					tail = screen[max(0, len(screen)-32):]
				}
			}
		}
		if err != nil { // EOF, or EIO once the child has closed the PTY
			select {
			case <-timedOut:
				return errors.New("timed out waiting for the Kimi composer")
			default:
			}
			if pending {
				close(sent)
			}
			return nil
		}
	}
}
