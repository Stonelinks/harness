package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	"github.com/Stonelinks/harness/internal/cli"
	"github.com/Stonelinks/harness/internal/sshremote"
	"golang.org/x/term"
)

func nativeSSHFlags(tui bool) []string {
	if tui {
		return []string{"-tt"}
	}
	return []string{"-T"}
}

// nativeHelperArgs rebuilds the remote _native command line from parsed run
// flags without --on so the remote reuses parseExecFlags and parsePositionals.
func nativeHelperArgs(f execFlags) []string {
	args := []string{"_native"}
	if f.dir != "" {
		args = append(args, "--dir", f.dir)
	}
	if f.title != "" {
		args = append(args, "--title", f.title)
	}
	if !f.yolo {
		args = append(args, "--safe-files-v1")
		if f.workspaceWrite {
			args = append(args, "--workspace-write")
			for _, dir := range f.readOnlyDirs {
				args = append(args, "--read-only-dir", dir)
			}
		}
	}
	if f.tui {
		args = append(args, "--tui")
	}
	args = append(args, f.rest...)
	if f.hasExtra {
		args = append(args, "--")
		args = append(args, f.extra...)
	}
	return args
}

// runRemote launches a native run on f.on through the provisioned remote helper,
// or routes an explicitly selected custom registry agent over ACP.
func runRemote(f execFlags, stdout, stderr io.Writer) error {
	if f.chrome {
		return usageErr("chrome is only supported for local Claude sessions")
	}
	reg, _, err := harness.Load(harness.LoadOptions{})
	if err != nil {
		return err
	}
	t, err := parsePositionals(reg, f.rest)
	if err != nil {
		return err
	}
	tui := f.tui || t.prompt == ""
	if err := f.scope(tui).CheckProvider(t.harness); err != nil {
		return usageErr("%v", err)
	}
	if err := f.validateScope(tui, t.harness != "" && reg.Agent(t.harness) != nil, false, false, t.prompt); err != nil {
		return err
	}
	if t.harness != "" && reg.Agent(t.harness) != nil {
		if tui {
			return usageErr("%s is an agent with no TUI: give it a prompt", t.harness)
		}
		if f.hasExtra {
			return usageErr("%s is an agent and does not take extra CLI arguments", t.harness)
		}
		to := target{on: f.on, dir: f.dir, sshArgs: cli.SavedSSHArgs(f.on), title: f.title}
		return delegateOut(to, t.harness, t.pin, t.prompt, f.yolo, false, "", stdout, stderr)
	}
	return nativeSSH(f, nil, tui, stdout, stderr)
}

func nativeSSH(f execFlags, saved *pb.Session, tui bool, stdout, stderr io.Writer) error {
	timeout, err := cli.NativeTimeout(tui)
	if err != nil {
		return usageErr("%v", err)
	}
	if err := prepare(context.Background()); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	id, path, flags, finish, err := cli.NativeCallback(ctx, f.on, saved, f.yolo)
	if err != nil {
		return err
	}
	sshFlags := append(nativeSSHFlags(tui), flags...)
	args := nativeHelperArgs(f)
	helperArgs := []string{args[0], id, path}
	if saved != nil {
		helperArgs = append(helperArgs, "--continue", id)
	}
	helperArgs = append(helperArgs, args[1:]...)
	target := cli.Remote{Dest: f.on, SSHArgs: cli.SavedSSHArgs(f.on), Out: stderr}
	ctx = sshremote.WithCallback(ctx, sshremote.Callback{Path: path})
	cmd, err := target.NativeCommand(ctx, helperArgs, sshFlags)
	code := 1
	if err == nil {
		code, err = runSSH(ctx, cmd, tui, os.Stdin, stdout, stderr)
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		code, err = 124, nil
		sayf(stderr, "harness: timed out after %s\n", timeout)
	}
	recorded, err := finish(code, err)
	saySession(stderr, recorded)
	if err != nil {
		return err
	}
	if code != 0 {
		return &exit{code: code}
	}
	return nil
}

// runSSH runs the remote helper command with PTY or one-shot lifecycle.
// Interactive sessions leave Ctrl-C to ssh's PTY; one-shot sessions hold stdin
// open so a disconnect or interrupt closes the remote pipe and stops orphans.
func runSSH(ctx context.Context, cmd *exec.Cmd, tui bool, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	cmd.Stdout, cmd.Stderr = stdout, stderr
	var hold io.WriteCloser
	if tui {
		cmd.Stdin = stdin
	} else {
		var err error
		if hold, err = cmd.StdinPipe(); err != nil {
			return 1, err
		}
		defer func() { _ = hold.Close() }()
	}

	// Let OpenSSH restore the local terminal before escalating on cancellation.
	cmd.Cancel = func() error {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			// Keep the forward alive for final capture until WaitDelay kills ssh.
			return nil
		}
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = time.Second
	return harness.ExitCode(cmd.Run())
}

// cmdNative runs inside the SSH session, in the provisioned home.
func cmdNative(args []string, stdout, stderr io.Writer) (err error) {
	if len(args) < 2 {
		return errors.New("missing native callback")
	}
	id, path := args[0], args[1]
	defer sshremote.RemoveCallback(path)
	f, err := parseHelperFlags(args[2:])
	if err != nil {
		return err
	}
	if f.on != "" || (f.continueID != "" && (f.continueID != id || f.dir != "" || f.title != "" || len(f.rest) > 1 || f.hasExtra || f.tui)) {
		return usageErr(runUsage)
	}
	if err := os.Setenv(cli.MemoryBankEnv, "off"); err != nil {
		return err
	}
	disconnected, err := watchDisconnect(path)
	if err != nil {
		return err
	}
	// The provider can exit successfully before our SIGTERM handler runs.
	defer func() {
		select {
		case <-disconnected:
			if err == nil {
				err = &exit{code: 143}
			}
		default:
		}
	}()
	if err := cli.UseNativeRecall(id, path); err != nil {
		return err
	}
	if f.continueID != "" {
		syncSkill()
		var prompt string
		if len(f.rest) > 0 {
			prompt = f.rest[0]
		}
		if err := f.validateScope(prompt == "", false, false, false, prompt); err != nil {
			return err
		}
		if prompt == "" || f.yolo {
			ensureDaemon(stderr)
		}
		code, err := cli.ResumeNativeCallback(&pb.Session{Id: id, Yolo: f.yolo}, prompt, path, f.scope(prompt == ""), f.readOnlyDirs...)
		if err == nil && code != 0 {
			return &exit{code: code}
		}
		return err
	}
	return runHere(f, id, path, stdout, stderr)
}

// OpenSSH owns the terminal. For a one-shot command its stdin stays open
// solely as a liveness signal. The helper exits immediately after the run.
func watchDisconnect(path string) (<-chan struct{}, error) {
	tty := term.IsTerminal(int(os.Stdin.Fd()))
	// A non-interactive shell can leave us in its own process group.
	// Isolate the helper and all provider descendants before launching.
	if !tty && syscall.Getpgrp() != os.Getpid() {
		if err := syscall.Setpgid(0, 0); err != nil {
			return nil, err
		}
	}
	lost := make(chan os.Signal, 1)
	signal.Notify(lost, syscall.SIGHUP)
	if !tty {
		go func() { _, _ = io.Copy(io.Discard, os.Stdin); lost <- syscall.SIGHUP }()
	}
	disconnected := make(chan struct{})
	go func() {
		<-lost
		if !tty {
			close(disconnected)
		}
		sshremote.RemoveCallback(path)
		pid := os.Getpid()
		if syscall.Getpgrp() == pid {
			pid = -pid
		}
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}()
	return disconnected, nil
}
