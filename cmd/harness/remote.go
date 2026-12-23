package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Stonelinks/harness"
	"github.com/Stonelinks/harness/internal/cli"
	"github.com/Stonelinks/harness/internal/sshremote"
)

const remoteUsage = `usage: harness remote list
       harness remote setup|status|stop|forget <ssh-destination> [--harness h,..] [--no-login] [--use-home] [--force] [-- ssh flags]`

func cmdRemote(args []string, stderr io.Writer) error {
	var sshArgs []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, sshArgs = args[:i], args[i+1:]
	}
	ids, err := listFlag(args, "--harness")
	if err != nil {
		return err
	}
	if i := slices.Index(args, "--harness"); i >= 0 {
		args = slices.Delete(args, i, i+2)
	}
	login, useHome, force := !slices.Contains(args, "--no-login"), slices.Contains(args, "--use-home"), slices.Contains(args, "--force")
	args = slices.DeleteFunc(args, func(a string) bool { return a == "--no-login" || a == "--use-home" || a == "--force" })
	if len(args) == 1 && args[0] == "list" {
		return remoteList(ids)
	}
	if len(args) != 2 || !slices.Contains([]string{"setup", "status", "stop", "forget"}, args[0]) {
		return usageErr(remoteUsage)
	}
	if err := sshremote.Validate(args[1]); err != nil {
		return usageErr("%v", err)
	}
	if args[0] == "forget" {
		known, err := cli.ForgetRemote(args[1])
		if err == nil && !known {
			return &exit{code: 1, msg: args[1] + " is not in the list"}
		}
		return err
	}
	if sshArgs == nil {
		sshArgs = cli.SavedSSHArgs(args[1])
	}
	reg, _, err := harness.Load(harness.LoadOptions{})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	remote := cli.Remote{Dest: args[1], SSHArgs: sshArgs, Out: stderr, UseHome: useHome, Force: force}
	switch args[0] {
	case "setup":
		err = remote.Setup(ctx, reg, ids, login)
	case "stop":
		err = remote.Stop(ctx)
	default:
		if line, err := remote.DaemonStatus(ctx); err == nil {
			sayf(os.Stdout, "%s\n", line)
		}
		var statuses []cli.RemoteStatus
		statuses, err = remote.Status(ctx, reg, ids)
		for _, s := range statuses {
			sayf(os.Stdout, "%s\n", s)
			if !s.SignedIn {
				err = cli.ErrRemoteIncomplete
			}
		}
	}
	if errors.Is(err, cli.ErrRemoteIncomplete) {
		return &exit{code: 1, msg: err.Error()}
	}
	return err
}

const setupUsage = `usage: harness setup [--harness h,..] [--no-login]`

// cmdSetup is remote setup for this machine.
func cmdSetup(args []string, stderr io.Writer) error {
	ids, err := listFlag(args, "--harness")
	if err != nil {
		return err
	}
	if i := slices.Index(args, "--harness"); i >= 0 {
		args = slices.Delete(args, i, i+2)
	}
	login := !slices.Contains(args, "--no-login")
	if args = slices.DeleteFunc(args, func(a string) bool { return a == "--no-login" }); len(args) != 0 {
		return usageErr(setupUsage)
	}
	reg, _, err := harness.Load(harness.LoadOptions{})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	err = cli.Remote{Out: stderr}.Setup(ctx, reg, ids, login)
	if errors.Is(err, cli.ErrRemoteIncomplete) {
		return &exit{code: 1, msg: "this machine is not fully set up"}
	}
	return err
}

// remoteList prints every machine set up from here with its current state,
// asking them all at once.
func remoteList(ids []string) error {
	reg, _, err := harness.Load(harness.LoadOptions{})
	if err != nil {
		return err
	}
	remotes, err := cli.Remotes()
	if err != nil {
		return err
	}
	if len(remotes) == 0 {
		sayf(os.Stdout, "no remotes yet: harness remote setup <ssh-destination> adds one\n")
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	reports := make([]strings.Builder, len(remotes))
	var wg sync.WaitGroup
	for i, r := range remotes {
		wg.Go(func() {
			// Never wait on a password prompt or a machine that is off.
			r.SSHArgs, r.Out = append(slices.Clone(r.SSHArgs), "-o", "BatchMode=yes", "-o", "ConnectTimeout=10"), io.Discard
			daemon, err := r.DaemonStatus(ctx)
			if err != nil {
				fmt.Fprintf(&reports[i], "  unreachable (%v)\n", err)
				return
			}
			fmt.Fprintf(&reports[i], "  %s\n", daemon)
			statuses, err := r.Status(ctx, reg, ids)
			if err != nil {
				fmt.Fprintf(&reports[i], "  %v\n", err)
			}
			for _, s := range statuses {
				fmt.Fprintf(&reports[i], "  %s\n", s)
			}
		})
	}
	wg.Wait()
	for i, r := range remotes {
		sayf(os.Stdout, "%s\n%s", r.Dest, reports[i].String())
	}
	return nil
}
