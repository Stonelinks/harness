package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/Stonelinks/harness"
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
	if !f.yolo {
		args = append(args, "--safe")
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
	reg, _, err := harness.Load(harness.LoadOptions{})
	if err != nil {
		return err
	}
	t, err := parsePositionals(reg, f.rest)
	if err != nil {
		return err
	}
	tui := f.tui || t.prompt == ""
	if t.harness != "" && reg.Agent(t.harness) != nil {
		if tui {
			return usageErr("%s is an agent with no TUI: give it a prompt", t.harness)
		}
		if f.hasExtra {
			return usageErr("%s is an agent and does not take extra CLI arguments", t.harness)
		}
		to := target{on: f.on, dir: f.dir, sshArgs: cli.SavedSSHArgs(f.on)}
		return delegateOut(to, t.harness, t.pin, t.prompt, f.yolo, stdout, stderr)
	}
	if err := prepare(context.Background()); err != nil {
		return err
	}
	sshFlags := nativeSSHFlags(tui)
	helperArgs := nativeHelperArgs(f)
	target := sshremote.Target{Host: f.on, Args: cli.SavedSSHArgs(f.on), Out: stderr}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cmd, err := target.Helper(ctx, helperArgs, sshFlags...)
	if err != nil {
		return err
	}
	code, err := runSSH(cmd, tui, os.Stdin, stdout, stderr)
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
func runSSH(cmd *exec.Cmd, tui bool, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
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
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = time.Second
	return harness.ExitCode(cmd.Run())
}

// cmdNative runs inside the SSH session, in the provisioned home.
func cmdNative(args []string, stdout, stderr io.Writer) error {
	f, err := parseExecFlags(args)
	if err != nil {
		return err
	}
	if f.on != "" || f.continueID != "" {
		return usageErr(runUsage)
	}
	if err := os.Setenv(cli.MemoryBankEnv, "off"); err != nil {
		return err
	}
	cli.UseProvisionedDaemon()
	watchDisconnect()
	return runHere(f, true, stdout, stderr)
}

// OpenSSH owns the terminal. For a one-shot command its stdin stays open
// solely as a liveness signal. The helper exits immediately after the run.
func watchDisconnect() {
	lost := make(chan os.Signal, 1)
	signal.Notify(lost, syscall.SIGHUP)
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		go func() { _, _ = io.Copy(io.Discard, os.Stdin); lost <- syscall.SIGHUP }()
	}
	go func() {
		<-lost
		pid := os.Getpid()
		if syscall.Getpgrp() == pid {
			pid = -pid // OpenSSH gives the remote command its own process group.
		}
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}()
}
