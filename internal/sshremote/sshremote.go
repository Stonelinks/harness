// Package sshremote shares OpenSSH commands and provisioning between the CLI and Go transport.
package sshremote

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	errDestination = errors.New("not an ssh destination (expected [user@]host or ssh://[user@]host[:port])")
	hostName       = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)
	userName       = regexp.MustCompile(`^[a-zA-Z0-9_.][a-zA-Z0-9_.@+\\-]*\$?$`)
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

// Target is a machine reached through OpenSSH.
type Target struct {
	Host         string
	Args         []string
	Out          io.Writer // provisioning progress and diagnostics, silent when nil
	BeforeHelper string    // trusted setup script run in the remote environment
}

// DaemonAddr is the remote daemon's loopback address.
const DaemonAddr = "127.0.0.1:4233"

// remotePrelude starts every remote command in the isolated home, or in the
// account's own home once a setup with UseHome has marked the remote.
//
// On macOS a CLI keeps its login in the keychain, which is found through HOME,
// and the account's own keychain is closed to an ssh session. The isolated
// home therefore gets a keychain of its own with an empty password: a login
// there is as protected as the credential files the CLIs write on Linux.
const remotePrelude = `R="$HOME/.harness"; mkdir -p "$R/bin"; A=` + DaemonAddr + `; B="$R/bin/harness"; ` +
	`if [ ! -e "$R/use-home" ]; then export HOME="$R/home"; mkdir -p "$HOME"; ` +
	`if [ "$(uname)" = Darwin ]; then K="$HOME/Library/Keychains/login.keychain-db"; ` +
	`if [ ! -e "$K" ]; then mkdir -p "$HOME/Library/Keychains" && security create-keychain -p "" "$K" && security set-keychain-settings "$K" && ` +
	`security list-keychains -s "$K" && security default-keychain -s "$K"; fi; security unlock-keychain -p "" "$K"; fi; fi; ` +
	`export PATH="$R/bin:$HOME/.local/bin:$HOME/.kimi-code/bin:$PATH"; cd "$HOME" || exit 1; `

// Quote encodes one shell word.
func Quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Shell prepares a trusted script in the remote environment.
func (t Target) Shell(ctx context.Context, script string, flags ...string) (*exec.Cmd, error) {
	if err := Validate(t.Host); err != nil {
		return nil, err
	}
	args := append(slices.Concat(t.Args, flags), t.Host, "sh -c "+Quote(remotePrelude+script))
	return exec.CommandContext(ctx, "ssh", args...), nil //nolint:gosec // running ssh to the caller's host is the point
}

// Helper provisions the remote harness without starting a daemon. The caller
// owns the returned command's stdio and lifecycle.
func (t Target) Helper(ctx context.Context, args []string, flags ...string) (*exec.Cmd, error) {
	sum, err := t.Upload(ctx, false)
	if err != nil {
		return nil, err
	}
	// Another client can upgrade the host between provisioning and Start.
	var script strings.Builder
	script.WriteString(t.BeforeHelper)
	script.WriteString(Locked(`[ "$(cat "$R/harness.sha256")" = ` + Quote(sum) + ` ] || { echo "remote harness build changed" >&2; exit 1; };`))
	script.WriteString(`exec "$B"`)
	for _, arg := range args {
		script.WriteByte(' ')
		script.WriteString(Quote(arg))
	}
	return t.Shell(ctx, script.String(), flags...)
}
