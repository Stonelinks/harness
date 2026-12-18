package sshremote

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// platform names the harness build for a remote's `uname -sm`.
func platform(uname string) (string, error) {
	switch strings.Join(strings.Fields(uname), " ") {
	case "Linux aarch64", "Linux arm64":
		return "linux-arm64", nil
	case "Linux x86_64":
		return "linux-amd64", nil
	case "Darwin arm64":
		return "darwin-arm64", nil
	}
	return "", fmt.Errorf("no harness build for a %q remote (Linux arm64 and x86_64, and macOS arm64, only)", strings.TrimSpace(uname))
}

// Build locates the payload and checksum for a remote's uname -sm.
func Build(uname string) (dir, sum string, err error) {
	name, err := platform(uname)
	if err != nil {
		return "", "", err
	}
	if root := os.Getenv("HARNESS_REMOTE_PAYLOADS"); root != "" {
		return payload(filepath.Join(root, name))
	}
	self, err := os.Executable()
	if err != nil {
		return "", "", err
	}
	dir, sum, err = bundled(self, name)
	// Go applications may use the installed CLI's payloads.
	if filepath.Base(self) != "harness" && errors.Is(err, os.ErrNotExist) {
		if bin, lookupErr := exec.LookPath("harness"); lookupErr == nil {
			return bundled(bin, name)
		}
	}
	return dir, sum, err
}

func bundled(bin, name string) (string, string, error) {
	path, err := filepath.EvalSymlinks(bin)
	if err != nil {
		return "", "", err
	}
	return payload(filepath.Join(filepath.Dir(path), "..", "remote", name))
}

func payload(dir string) (string, string, error) {
	data, err := os.ReadFile(filepath.Join(dir, "sha256")) //nolint:gosec // the selected harness release
	if err != nil {
		return "", "", fmt.Errorf("%w (install the matching remote payload or set HARNESS_REMOTE_PAYLOADS)", err)
	}
	sum := strings.TrimSpace(string(data))
	if sum == "" {
		return "", "", fmt.Errorf("empty harness checksum in %s", dir)
	}
	return dir, sum, nil
}

// DaemonPID sets $pid to the running daemon's, or to nothing. A bare Linux
// may lack ps, and macOS has no /proc.
const DaemonPID = `pid=$(cat "$R/serve.pid" 2>/dev/null); ` +
	`if [ -z "$pid" ] || ! { ps -p "$pid" -o command= || tr '\0' ' ' <"/proc/$pid/cmdline"; } 2>/dev/null | grep -q 'harness serve'; then pid=; fi; `

// StopDaemon drains the daemon before replacement unless forced.
func StopDaemon(force bool) string {
	signal := "TERM"
	if force {
		signal = "INT"
	}
	return DaemonPID + `if [ -n "$pid" ]; then kill -` + signal + ` "$pid"; echo "daemon: stopping" >&2; ` +
		`while [ -n "$pid" ]; do sleep 0.2; ` + DaemonPID + `done; fi; rm -f "$R/serve.pid"; `
}

// Locked serializes deployment, PID changes and readiness across SSH callers. The
// subshell owns fd 9. Neither the daemon nor the forward inherits the lock.
func Locked(script string) string {
	return `(exec 9<>"$R/serve.lock" || exit 1; if command -v flock >/dev/null; then flock -x 9; ` +
		`else /usr/bin/perl -e 'flock(STDIN, 2) or die $!' <&9; fi || exit 1; ` + script + ` ) || exit $?; `
}

// Upload installs the matching payload if needed and returns its checksum.
func (t Target) Upload(ctx context.Context, force bool) (checksum string, err error) {
	if t.Out == nil {
		t.Out = io.Discard
	}
	script := `uname -sm; if [ -x "$B" ]; then cat "$R/harness.sha256" 2>/dev/null || true; fi`
	// sshd binds the reverse forward before the helper starts. Reserve a
	// private directory for it even on systems that ignore socket modes.
	path := CallbackFrom(ctx).Path
	if path != "" {
		if !callbackPath.MatchString(path) {
			return "", errors.New("invalid callback path")
		}
		script += "; mkdir -m 700 " + Quote(filepath.Dir(path))
	}
	probe, err := t.Shell(ctx, script, "-T")
	if err != nil {
		return "", err
	}
	probe.Stderr = t.Out
	out, err := probe.Output()
	if err != nil {
		return "", fmt.Errorf("ssh %s: %w", t.Host, err)
	}
	if path != "" {
		// The helper only takes ownership after a successful upload.
		defer func() {
			if err != nil {
				cleanup, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				if cmd, e := t.Shell(cleanup, "rmdir "+Quote(filepath.Dir(path)), "-T"); e == nil {
					_ = cmd.Run()
				}
			}
		}()
	}
	uname, have, _ := strings.Cut(string(out), "\n")
	dir, want, err := Build(uname)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(have) == want {
		_, _ = fmt.Fprintf(t.Out, "harness\tup to date (%s)\n", filepath.Base(dir))
		return want, nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", fmt.Errorf("%w (install the matching remote payload or set HARNESS_REMOTE_PAYLOADS)", err)
	}
	defer func() { _ = root.Close() }()
	_, _ = fmt.Fprintf(t.Out, "harness\tuploading (%s)\n", filepath.Base(dir))
	// Stage the archive first. Recheck under the lock: another caller may
	// already have installed it. Drain before replacing active agents' scripts.
	script = `d=$(mktemp -d "$R/new.XXXXXX") || exit 1; trap 'rm -rf "$d"' EXIT; trap 'exit 1' HUP INT TERM; ` +
		`tar -xzf - -C "$d" || exit 1; ` + Locked(
		`if [ -x "$B" ] && cmp -s "$d/sha256" "$R/harness.sha256"; then exit 0; fi; `+StopDaemon(force)+
			`echo updating >"$R/harness.sha256" && rm -rf "$R/lib" && mv "$d/lib" "$R/lib" && mv -f "$d"/bin/* "$R/bin/" && mv "$d/sha256" "$R/harness.sha256";`)
	cmd, err := t.Shell(ctx, script, "-T")
	if err != nil {
		return "", err
	}
	archive, w := io.Pipe()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		zw := gzip.NewWriter(w)
		tw := tar.NewWriter(zw)
		err := tw.AddFS(root.FS())
		_ = w.CloseWithError(errors.Join(err, tw.Close(), zw.Close()))
	}()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = archive, t.Out, t.Out
	err = cmd.Run()
	_ = archive.Close() // unblocks the writer when ssh stopped reading early
	<-finished
	if err != nil {
		return "", fmt.Errorf("upload to %s: %w", t.Host, err)
	}
	return want, nil
}
