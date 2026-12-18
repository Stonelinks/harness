package sshremote

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
)

// Callback is a reverse forward one helper connection carries: its ssh flags
// and the remote socket the helper removes when it exits.
type Callback struct {
	Path  string
	Flags []string
}

type callbackKey struct{}

// WithCallback has helper connections opened under ctx carry cb.
func WithCallback(ctx context.Context, cb Callback) context.Context {
	return context.WithValue(ctx, callbackKey{}, cb)
}

// CallbackFrom is the callback ctx carries, or the zero Callback.
func CallbackFrom(ctx context.Context) Callback {
	cb, _ := ctx.Value(callbackKey{}).(Callback)
	return cb
}

var callbackPath = regexp.MustCompile(`^/tmp/harness-[A-Za-z0-9]+/callback\.sock$`)

// RemoveCallback only unlinks a socket created for a forwarded callback.
func RemoveCallback(path string) {
	if !callbackPath.MatchString(path) {
		return
	}
	dir := filepath.Dir(path)
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
		_ = os.Remove(path)
	}
	_ = os.Remove(dir)
}
