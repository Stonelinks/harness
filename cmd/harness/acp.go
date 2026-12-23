package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/Stonelinks/harness"
	"github.com/Stonelinks/harness/internal/sshremote"
)

// cmdACP is the private entry point harness.SSH runs on a remote: a harness's
// ACP server on stdio. --session names the caller's turn to the agent's tools;
// --unlink is the callback socket to remove when the connection ends.
func cmdACP(args []string, in io.Reader, out io.Writer) error {
	const usage = "usage: harness _acp [--session id] [--unlink path] -- <harness>"
	var unlink string
	for len(args) > 2 && args[0] != "--" {
		switch args[0] {
		case "--session":
			if err := os.Setenv("HARNESS_SESSION_ID", args[1]); err != nil {
				return err
			}
		case "--unlink":
			unlink = args[1]
		default:
			return usageErr(usage)
		}
		args = args[2:]
	}
	if unlink != "" {
		defer sshremote.RemoveCallback(unlink)
	}
	if len(args) != 2 || args[0] != "--" {
		return usageErr(usage)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	conn, err := harness.Local{Stderr: os.Stderr}.Connect(ctx, args[1])
	if err != nil {
		return err
	}
	// Either side ending ends the connection: EOF from ssh gives the agent
	// its grace to finish, as a local close does.
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(conn, in); done <- struct{}{} }()
	go func() { _, _ = io.Copy(out, conn); done <- struct{}{} }()
	select {
	case <-done:
	case <-ctx.Done():
	}
	return conn.Close()
}
