package cli

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"

	"github.com/Stonelinks/harness"
	"golang.org/x/term"
	"google.golang.org/protobuf/proto"
)

// SafeMCPEnv applies to providers that only support a persistently installed MCP server.
const SafeMCPEnv = "HARNESS_SAFE_MCP"

// NativeTimeout returns the optional one-shot provider timeout.
func NativeTimeout(tui bool) (time.Duration, error) {
	raw, set := os.LookupEnv("HARNESS_RUN_TIMEOUT")
	if tui || !set {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, errors.New("HARNESS_RUN_TIMEOUT must be a positive duration (for example 10m)")
	}
	return d, nil
}

// Run runs the command on this process's terminal, waits for it, cleans up
// and returns its exit code. tui says the CLI's own TUI owns the terminal:
// Ctrl-C is then left to it. Local Codex runs can request piped input with "-".
func Run(c *Cmd, tui bool) (code int, err error) {
	if c.record == nil {
		return runLocal(c, tui, nil, nil)
	}
	record := *c.record
	record.Session = proto.CloneOf(c.record.Session)
	db, err := record.open(c.Dir, record.nativeKind(tui))
	if err != nil {
		if !errors.Is(err, errNoHistory) { // history is off
			fmt.Fprintln(os.Stderr, "harness: history:", err)
		}
		return runLocal(c, tui, nil, nil)
	}
	c.session = record.Id
	defer func() { _ = db.Close() }()
	defer func() { record.finishNative(db, code, err) }()
	return runLocal(c, tui, &record, db)
}

func (r *sessionLaunch) nativeKind(tui bool) string {
	if r.resumed {
		return "resume"
	}
	if tui {
		return "tui"
	}
	return "run"
}

func (r *sessionLaunch) finishNative(db *sql.DB, code int, err error) {
	outcome := "succeeded"
	if err != nil || code != 0 {
		outcome = "failed"
	}
	var exitCode *int64
	if err == nil {
		value := int64(code)
		exitCode = &value
	}
	finishInvocation(db, r.invocation, outcome, exitCode)
}

func runLocal(c *Cmd, tui bool, record *sessionLaunch, db *sql.DB) (int, error) {
	obs := harness.LaunchObserver{}
	if record != nil {
		obs.SessionID = record.Id
		obs.Deadline = record.deadline
		obs.Started = func(cmd *exec.Cmd, started time.Time) func() {
			return record.follow(db, providerHome(record.Provider, cmd.Environ()), cmd.Process, started)
		}
	}
	if record == nil || record.callback == nil {
		timeout, err := NativeTimeout(tui)
		if err != nil {
			c.Cleanup()
			return 2, err
		}
		if timeout > 0 {
			obs.Deadline = time.Now().Add(timeout)
			obs.TimedOut = func() {
				if record != nil && record.resumed {
					fmt.Fprintf(os.Stderr, "harness: session %s timed out after %s\n", record.Id, timeout)
				} else {
					fmt.Fprintf(os.Stderr, "harness: timed out after %s\n", timeout)
				}
			}
		}
	}
	if c.record != nil {
		obs.Prepare = func(cmd *exec.Cmd) {
			cmd.Env = append(cmd.Environ(), sessionEnv+"="+obs.SessionID)
			// Remote stdin is an SSH keepalive, never prompt data.
			if !tui && c.record.Provider == harness.Codex && cmd.Args[len(cmd.Args)-1] == "-" &&
				(record == nil || record.callback == nil) && !term.IsTerminal(int(os.Stdin.Fd())) {
				cmd.Stdin = os.Stdin
			}
			if !c.record.Yolo && c.record.Provider == harness.Antigravity {
				cmd.Env = append(cmd.Env, SafeMCPEnv+"=1")
			}
			if record != nil && record.presetClaudeID() {
				record.Native = record.Id
				cmd.Args = append([]string{cmd.Args[0], "--session-id", record.Native}, cmd.Args[1:]...)
			}
		}
	}
	if c.Scope == Unscoped {
		return harness.RunObserved(c.Cmd, tui, obs)
	}
	if c.record == nil || c.record.Yolo || tui {
		c.Cleanup()
		return 1, errors.New("invalid --safe command")
	}
	scratch, err := os.MkdirTemp("", "harness-safe-")
	if err != nil {
		c.Cleanup()
		return 1, err
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	var root string
	obs.BeforeStart = func(cmd *exec.Cmd) error {
		root, err = c.Scope.wrap(cmd, c.record.Provider, scratch, false, c.readOnlyDirs...)
		if err == nil && record != nil && record.resumed {
			err = record.seedSafe(root)
		}
		return err
	}
	// The sandbox owns a fresh profile. A helper's PID may differ from the provider's PID.
	obs.Started = nil
	code, err := harness.RunObserved(c.Cmd, false, obs)
	if root != "" && record != nil && err == nil {
		config := FromEnv()
		config.Upload = config.Upload && record.callback == nil
		done := config.backgroundUploads(db)
		defer done()
		if saveErr := record.finishSafe(db, root); saveErr != nil {
			record.captureErr = saveErr
			if code == 0 {
				return 1, fmt.Errorf("isolated history: %w", saveErr)
			}
			fmt.Fprintln(os.Stderr, "harness: isolated history:", saveErr)
		}
	}
	return code, err
}
