// Package sshremote shares OpenSSH commands and provisioning between the CLI and Go transport.
package sshremote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	errDestination = errors.New("not an ssh destination (expected [user@]host or ssh://[user@]host[:port])")
	hostName       = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)
	userName       = regexp.MustCompile(`^[a-zA-Z0-9_.][a-zA-Z0-9_.@+\\-]*\$?$`)
	clientIDRe     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,31}$`)
)

// Validate checks a single destination before it reaches OpenSSH. Don't echo
// rejected URIs, which may include a password.
func Validate(dest string) error {
	host := dest
	if strings.HasPrefix(dest, "ssh://") {
		u, err := url.Parse(dest)
		if err != nil || u.Path != "" || strings.ContainsAny(dest, "?#") || strings.HasSuffix(u.Host, ":") {
			return errDestination
		}
		if u.User != nil {
			if _, password := u.User.Password(); password || !userName.MatchString(u.User.Username()) {
				return errDestination
			}
		}
		if port := u.Port(); port != "" {
			if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
				return errDestination
			}
		}
		host = u.Hostname()
		if strings.Contains(host, ":") != strings.HasPrefix(u.Host, "[") {
			return errDestination
		}
	} else if i := strings.LastIndexByte(dest, '@'); i >= 0 {
		if !userName.MatchString(dest[:i]) {
			return errDestination
		}
		host = dest[i+1:]
	}
	if !hostName.MatchString(host) {
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() || ip.Zone() != "" && !hostName.MatchString(ip.Zone()) {
			return errDestination
		}
	}
	return nil
}

// ValidateClientID checks a per-caller remote client identifier before it is
// placed into a remote path under ~/.harness/clients/.
func ValidateClientID(id string) error {
	if !clientIDRe.MatchString(id) || id == "." || id == ".." {
		return fmt.Errorf("invalid remote client id %q", id)
	}
	return nil
}

// ReadClientID returns the local CLI's persisted client ID if present, without
// creating any files or directories.
func ReadClientID(home string) string {
	if home == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(home, ".local", "share", "harness", "client-id")) //nolint:gosec // fixed per-user path
	if err != nil {
		return ""
	}
	id := strings.TrimSpace(string(data))
	if ValidateClientID(id) != nil {
		return ""
	}
	return id
}

// Target is a machine reached through OpenSSH.
type Target struct {
	Host         string
	Args         []string
	Out          io.Writer // provisioning progress and diagnostics, silent when nil
	BeforeHelper string    // trusted setup script run in the remote environment
	Runtime      string    // optional local harness build dir for remote payloads
	ClientID     string    // optional per-caller ID under ~/.harness/clients/
	Isolated     bool      // deploy under ~/.harness/builds/<sha256> without touching any CLI client state or daemon
}

// remotePrelude prepares every remote command:
//   - BASE="$HOME/.harness" holds immutable content-addressed builds under builds/<sha256>.
//   - R="$BASE/clients/<clientID>" (or $BASE when ClientID is empty) holds this caller's
//     daemon socket ($S, A="unix:$S"), PID, active checksum and isolated home.
//   - Existing remotes with $BASE/use-home or legacy $BASE/home keep working seamlessly;
//     fresh shared-user callers each get their own isolated $R/home.
//   - On macOS, an isolated home gets a keychain of its own with an empty password
//     because the account's own keychain is locked to an ssh session.
func remotePrelude(clientID string) string {
	var b strings.Builder
	b.WriteString(`BASE="$HOME/.harness"; (umask 077; mkdir -p "$BASE/builds"); chmod 700 "$BASE" 2>/dev/null || true; `)
	if clientID != "" {
		b.WriteString(`R="$BASE/clients/` + clientID + `"; (umask 077; mkdir -p "$R"); chmod 700 "$R" 2>/dev/null || true; `)
	} else {
		b.WriteString(`R="$BASE"; `)
	}
	b.WriteString(`S="$R/serve.sock"; if [ "${#S}" -gt 100 ]; then ` +
		`SD="/tmp/harness-$(id -u)-$(printf '%s' "$R" | { sha256sum 2>/dev/null || shasum -a 256; } | cut -c1-16)"; ` +
		`(umask 077; mkdir -p "$SD"); S="$SD/serve.sock"; fi; A="unix:$S"; ` +
		`H=$(cat "$R/harness.sha256" 2>/dev/null || true); ` +
		`if [ -n "$H" ] && [ -x "$BASE/builds/$H/bin/harness" ]; then B="$BASE/builds/$H/bin/harness"; BP="$BASE/builds/$H/bin:$BASE/bin"; ` +
		`else B="$BASE/bin/harness"; BP="$BASE/bin"; fi; ` +
		`if [ ! -e "$R/use-home" ] && [ ! -e "$BASE/use-home" ]; then ` +
		`if [ ! -d "$R/home" ] && [ -d "$BASE/home" ]; then export HOME="$BASE/home"; else export HOME="$R/home"; mkdir -p "$HOME"; fi; ` +
		`if [ "$(uname)" = Darwin ]; then K="$HOME/Library/Keychains/login.keychain-db"; ` +
		`if [ ! -e "$K" ]; then mkdir -p "$HOME/Library/Keychains" && security create-keychain -p "" "$K" && security set-keychain-settings "$K" && ` +
		`security list-keychains -s "$K" && security default-keychain -s "$K"; fi; security unlock-keychain -p "" "$K"; fi; fi; ` +
		`export DISABLE_AUTOUPDATER=1 AGY_CLI_DISABLE_AUTO_UPDATE=1; ` +
		`if [ -e "$R/use-home" ] || [ -e "$BASE/use-home" ]; then export PATH="$BP:$HOME/.local/bin:$HOME/.kimi-code/bin:$PATH:$R/bin"; ` +
		`else export PATH="$R/bin:$BP:$HOME/.local/bin:$HOME/.kimi-code/bin:$PATH"; fi; cd "$HOME" || exit 1; `)
	return b.String()
}

// Quote encodes one shell word.
func Quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Shell prepares a trusted script in the remote environment.
func (t Target) Shell(ctx context.Context, script string, flags ...string) (*exec.Cmd, error) {
	if t.ClientID != "" {
		if err := ValidateClientID(t.ClientID); err != nil {
			return nil, err
		}
	}
	return t.command(ctx, remotePrelude(t.ClientID)+script, flags...)
}

// Prune only needs the provider cache. Skip provisioning the isolated home and keychain.
func (t Target) Prune(ctx context.Context) error {
	cmd, err := t.command(ctx, `BASE="$HOME/.harness"; `+PruneProviderCLIsScript())
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = t.Out, t.Out
	return cmd.Run()
}

func (t Target) command(ctx context.Context, script string, flags ...string) (*exec.Cmd, error) {
	if err := Validate(t.Host); err != nil {
		return nil, err
	}
	args := append(slices.Concat(t.Args, flags), t.Host, "sh -c "+Quote(script))
	return exec.CommandContext(ctx, "ssh", args...), nil //nolint:gosec // running ssh to the caller's host is the point
}

// Helper provisions the remote harness without starting a daemon unless
// BeforeHelper does. The caller owns the returned command's stdio and lifecycle.
func (t Target) Helper(ctx context.Context, args []string, flags ...string) (*exec.Cmd, error) {
	sum, err := t.Upload(ctx, false)
	if err != nil {
		return nil, err
	}
	var script strings.Builder
	script.WriteString(t.BeforeHelper)
	if t.Isolated {
		// Content-addressed builds under $BASE/builds/<sum> are immutable once moved
		// into place, so concurrent callers never invalidate each other.
		script.WriteString(`D="$BASE/builds/` + sum + `"; [ -x "$D/bin/harness" ] || { echo "remote harness build missing" >&2; exit 1; }; `)
		script.WriteString(`export PATH="$D/bin:$PATH"; exec "$D/bin/harness"`)
	} else {
		// Another CLI command for the same client can upgrade between provisioning and Start.
		script.WriteString(Locked(`[ "$(cat "$R/harness.sha256" 2>/dev/null)" = ` + Quote(sum) + ` ] || { echo "remote harness build changed" >&2; exit 1; };`))
		script.WriteString(`D="$BASE/builds/` + sum + `"; export PATH="$D/bin:$PATH"; exec "$D/bin/harness"`)
	}
	for _, arg := range args {
		script.WriteByte(' ')
		script.WriteString(Quote(arg))
	}
	return t.Shell(ctx, script.String(), flags...)
}
