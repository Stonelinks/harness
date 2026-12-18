// Package sshremote shares OpenSSH destination handling between the CLI and Go transport.
package sshremote

import (
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var (
	invalid  = errors.New("not an ssh destination (expected [user@]host or ssh://[user@]host[:port])")
	hostName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)
	userName = regexp.MustCompile(`^[a-zA-Z0-9_.][a-zA-Z0-9_.@+\\-]*\$?$`)
)

// Validate checks a single destination before it reaches OpenSSH. Don't echo
// rejected URIs, which may include a password.
func Validate(dest string) error {
	host := dest
	if strings.HasPrefix(dest, "ssh://") {
		u, err := url.Parse(dest)
		if err != nil || u.Path != "" || strings.ContainsAny(dest, "?#") || strings.HasSuffix(u.Host, ":") {
			return invalid
		}
		if u.User != nil {
			if _, password := u.User.Password(); password || !userName.MatchString(u.User.Username()) {
				return invalid
			}
		}
		if port := u.Port(); port != "" {
			if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
				return invalid
			}
		}
		host = u.Hostname()
		if strings.Contains(host, ":") != strings.HasPrefix(u.Host, "[") {
			return invalid
		}
	} else if i := strings.LastIndexByte(dest, '@'); i >= 0 {
		if !userName.MatchString(dest[:i]) {
			return invalid
		}
		host = dest[i+1:]
	}
	if !hostName.MatchString(host) {
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() || ip.Zone() != "" && !hostName.MatchString(ip.Zone()) {
			return invalid
		}
	}
	return nil
}
