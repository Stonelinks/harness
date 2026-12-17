package acp

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
)

// Process is a local agent in its own process group. The caller owns all three
// pipes. Drain stdout and stderr while the agent runs and close them when done.
type Process struct {
	Stdin          io.WriteCloser
	Stdout, Stderr io.ReadCloser
	kill, wait     func() error
}

// StartProcess starts the supplied command with its directory, environment and
// sandbox and context settings. Its stdio must be unset. cmd.Process.Pid is
// the group ID. Use Kill when cancellation should terminate the whole group.
func StartProcess(cmd *exec.Cmd) (_ *Process, err error) {
	if cmd == nil || cmd.Process != nil || cmd.Stdin != nil || cmd.Stdout != nil || cmd.Stderr != nil {
		return nil, errors.New("acp: expected an unstarted command with unset stdio")
	}
	original := cmd.SysProcAttr
	var attr syscall.SysProcAttr
	if original != nil {
		attr = *original
	}
	attr.Setpgid, attr.Pgid = !attr.Setsid, 0 // setsid already creates a new group

	// os/exec's StdoutPipe and StderrPipe close on Wait, even if final frames
	// and diagnostics are still buffered. Keep the read ends caller-owned.
	var child, parent [3]*os.File
	defer func() {
		for i, f := range child {
			if f != nil {
				_ = f.Close()
				if err != nil {
					_ = parent[i].Close()
				}
			}
		}
	}()
	for i := range child {
		r, w, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		child[i], parent[i] = w, r
		if i == 0 {
			child[i], parent[i] = r, w
		}
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = child[0], child[1], child[2]
	cmd.SysProcAttr = &attr
	if err := cmd.Start(); err != nil {
		cmd.Stdin, cmd.Stdout, cmd.Stderr, cmd.SysProcAttr = nil, nil, nil, original
		return nil, err
	}
	pid := cmd.Process.Pid
	var killOnce sync.Once
	var killErr error
	return &Process{
		Stdin: parent[0], Stdout: parent[1], Stderr: parent[2],
		wait: sync.OnceValue(func() error {
			err := cmd.Wait()
			if errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) {
				// Retire the empty group before a later Kill can see a reused PID.
				killOnce.Do(func() {})
			}
			return err
		}),
		kill: func() error {
			killOnce.Do(func() {
				err := syscall.Kill(-pid, syscall.SIGKILL)
				if errors.Is(err, syscall.ESRCH) {
					err = nil
				}
				// The direct child could have moved out of its original group.
				childErr := cmd.Process.Kill()
				if errors.Is(childErr, os.ErrProcessDone) {
					childErr = nil
				}
				killErr = errors.Join(err, childErr)
			})
			return killErr
		},
	}, nil
}

// Kill terminates the process group. Buffered output remains readable.
// Call it before releasing the group ID if descendants need cleanup.
func (p *Process) Kill() error { return p.kill() }

// Wait reaps the direct child and returns its exit error. Kill and Wait are
// safe to call concurrently and repeatedly. Wait does not close the pipes.
func (p *Process) Wait() error { return p.wait() }
