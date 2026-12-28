package harness

import (
	"context"
	"io"
	"os"

	"github.com/Stonelinks/harness/internal/sshremote"
)

// SSH runs the harness's ACP server on another machine through OpenSSH,
// provisioning the remote harness first under ~/.harness/builds/<sha256>
// without affecting any CLI installation or daemon on that host. Adapters are
// found on that machine, and a session's Dir must be an absolute path there.
type SSH struct {
	Host    string    // [user@]host or ssh://[user@]host[:port]
	Args    []string  // extra ssh flags
	Out     io.Writer // provisioning progress and remote diagnostics; nil is silent
	Runtime string    // optional harness build dir (dist, dist/<id>, dist/bin, or remote/) for remote payloads
	Client  string    // optional remote client ID under ~/.harness/clients/ to reuse logins from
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
	clientID := s.Client
	if clientID == "" {
		if home, err := os.UserHomeDir(); err == nil {
			clientID = sshremote.ReadClientID(home)
		}
	}
	target := sshremote.Target{
		Host:     s.Host,
		Args:     s.Args,
		Out:      s.Out,
		Runtime:  s.Runtime,
		ClientID: clientID,
		Isolated: true,
	}
	cmd, err := target.Helper(ctx, append(args, "--", harnessID), append([]string{"-T"}, cb.Flags...)...)
	if err != nil {
		return nil, err
	}
	// startConn owns cancellation and gives orderly closes time to deliver EOF.
	cmd.Cancel = nil
	stderr := s.Out
	if stderr == nil {
		stderr = io.Discard
	}
	return startConn(ctx, cmd, stderr, localCloseGrace)
}

// SSHHost identifies the destination even when another transport embeds SSH.
func (s SSH) SSHHost() string { return s.Host }
