package harness

import (
	"context"
	"io"

	"github.com/Stonelinks/harness/internal/sshremote"
)

// SSH runs the harness's ACP server on another machine through OpenSSH,
// provisioning the remote harness first. Adapters are found on that machine,
// and a session's Dir must be an absolute path there.
type SSH struct {
	Host string    // [user@]host or ssh://[user@]host[:port]
	Args []string  // extra ssh flags
	Out  io.Writer // provisioning progress and remote diagnostics; nil is silent
}

// Connect implements Transport. Closing the connection ends ssh, and the
// remote helper then ends the agent.
func (s SSH) Connect(ctx context.Context, harnessID string) (io.ReadWriteCloser, error) {
	args := []string{"_acp"}
	if id, ok := ctx.Value(sessionContextKey{}).(string); ok {
		args = append(args, "--session", id)
	}
	cb := sshremote.CallbackFrom(ctx)
	if cb.Path != "" {
		args = append(args, "--unlink", cb.Path)
	}
	cmd, err := sshremote.Target{Host: s.Host, Args: s.Args, Out: s.Out}.Helper(ctx, append(args, "--", harnessID), append([]string{"-T"}, cb.Flags...)...)
	if err != nil {
		return nil, err
	}
	// startConn owns cancellation and gives orderly closes time to deliver EOF.
	cmd.Cancel = nil
	stderr := s.Out
	if stderr == nil {
		stderr = io.Discard
	}
	return startConn(ctx, cmd, stderr)
}

// remote reports whether via runs agents on another machine.
func remote(via Transport) bool {
	switch via.(type) {
	case SSH, *SSH:
		return true
	}
	return false
}
