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
	"regexp"
	"strings"
	"time"

	"github.com/Stonelinks/harness/internal/bundle"
)

var checksumRe = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,128}$`)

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

// Build locates the payload and checksum for a remote's uname -sm using the
// default search order.
func Build(uname string) (dir, sum string, err error) {
	return BuildFrom("", uname)
}

// BuildFrom locates the payload and checksum for a remote's uname -sm. When
// runtime is non-empty, only that harness build directory is searched.
func BuildFrom(runtime, uname string) (dir, sum string, err error) {
	name, err := platform(uname)
	if err != nil {
		return "", "", err
	}
	if runtime != "" {
		root := bundle.Remote(runtime)
		if root == "" {
			return "", "", fmt.Errorf("harness runtime %q has no remote payloads directory", runtime)
		}
		return payload(filepath.Join(root, name))
	}
	if root := os.Getenv("HARNESS_REMOTE_PAYLOADS"); root != "" {
		return payload(filepath.Join(root, name))
	}
	self, err := os.Executable()
	if err != nil {
		return "", "", err
	}
	dir, sum, err = bundled(self, name)
	if errors.Is(err, os.ErrNotExist) {
		if root := bundle.Remote(bundle.BesideExecutable()); root != "" {
			if pdir, psum, perr := payload(filepath.Join(root, name)); perr == nil {
				return pdir, psum, nil
			}
		}
	}
	// Go applications with no private bundle may use the installed CLI's payloads.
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
	if sum == "" || sum == "." || sum == ".." || !checksumRe.MatchString(sum) {
		return "", "", fmt.Errorf("invalid harness checksum %q in %s", sum, dir)
	}
	return dir, sum, nil
}

// DaemonPID sets $pid to the running daemon's under $R, or to nothing. A bare
// Linux may lack ps, and macOS has no /proc.
const DaemonPID = `pid=$(cat "$R/serve.pid" 2>/dev/null); ` +
	`if [ -z "$pid" ] || ! { ps -p "$pid" -o command= || tr '\0' ' ' <"/proc/$pid/cmdline"; } 2>/dev/null | grep -q 'harness serve'; then pid=; fi; `

// LegacyDaemonPID sets $lpid to a pre-migration daemon running directly under
// $BASE (before per-client isolation), or to nothing.
const LegacyDaemonPID = `lpid=; if [ -n "${BASE:-}" ] && [ "$R" != "$BASE" ]; then ` +
	`lpid=$(cat "$BASE/serve.pid" 2>/dev/null); ` +
	`if [ -z "$lpid" ] || ! { ps -p "$lpid" -o command= || tr '\0' ' ' <"/proc/$lpid/cmdline"; } 2>/dev/null | grep -q 'harness serve'; then lpid=; fi; fi; `

// StopDaemon drains the daemon under $R before replacement unless forced.
func StopDaemon(force bool) string {
	signal := "TERM"
	if force {
		signal = "INT"
	}
	return DaemonPID + `if [ -n "$pid" ]; then kill -` + signal + ` "$pid"; echo "daemon: stopping" >&2; ` +
		`while [ -n "$pid" ]; do sleep 0.2; ` + DaemonPID + `done; fi; rm -f "$R/serve.pid"; `
}

// StopLegacyDaemon drains a pre-migration daemon under $BASE once, when
// migrating an existing single-caller remote into $BASE/clients/<client-id>.
func StopLegacyDaemon(force bool) string {
	signal := "TERM"
	if force {
		signal = "INT"
	}
	return LegacyDaemonPID + `if [ -n "$lpid" ]; then (R="$BASE"; ` + Locked(
		DaemonPID+`if [ -n "$pid" ]; then kill -`+signal+` "$pid"; echo "daemon: stopping" >&2; `+
			`while [ -n "$pid" ]; do sleep 0.2; `+DaemonPID+`done; fi; rm -f "$R/serve.pid";`) + `); fi; `
}

// Locked serializes deployment, PID changes and readiness across SSH callers. The
// subshell owns fd 9. Neither the daemon nor the forward inherits the lock.
func Locked(script string) string {
	return lockedOn(`"$R/serve.lock"`, script)
}

// StopWhenIdle waits for the managed local daemon's turns before draining it.
// The enclosing deployment shell keeps its own lock throughout.
func StopWhenIdle() string {
	return lockedOn(`"$R/serve.idle"`, StopDaemon(false))
}

func lockedOn(lockPath, script string) string {
	return `(exec 9<>` + lockPath + ` || exit 1; if command -v flock >/dev/null; then flock -x 9; ` +
		`else /usr/bin/perl -e 'flock(STDIN, 2) or die $!' <&9; fi || exit 1; ` + script + ` ) || exit $?; `
}

// Upload installs the matching payload under ~/.harness/builds/<sha256> if
// needed and, for non-isolated CLI targets, activates it for this client.
func (t Target) Upload(ctx context.Context, force bool) (checksum string, err error) {
	if t.Out == nil {
		t.Out = io.Discard
	}
	script := `uname -sm; printf 'active\t%s\n' "$(cat "$R/harness.sha256" 2>/dev/null || true)"; ` +
		LegacyDaemonPID + `if [ -n "$lpid" ]; then printf 'legacy\t%s\n' "$lpid"; fi; ` +
		`for f in "$BASE"/builds/*/sha256; do if [ -f "$f" ] && [ -x "$(dirname "$f")/bin/harness" ]; then printf 'build\t%s\n' "$(cat "$f")"; fi; done`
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
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	uname := lines[0]
	var active string
	var hasLegacy bool
	installed := map[string]bool{}
	for _, line := range lines[1:] {
		kind, val, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		switch kind {
		case "active":
			active = strings.TrimSpace(val)
		case "legacy":
			hasLegacy = val != ""
		case "build":
			installed[strings.TrimSpace(val)] = true
		}
	}
	dir, want, err := BuildFrom(t.Runtime, uname)
	if err != nil {
		return "", err
	}
	haveBuild := installed[want]
	activate := ""
	if !t.Isolated {
		activate = StopLegacyDaemon(force) + Locked(
			`if [ "$(cat "$R/harness.sha256" 2>/dev/null)" = `+Quote(want)+` ]; then exit 0; fi; `+
				StopDaemon(force)+`printf '%s\n' `+Quote(want)+` >"$R/harness.sha256";`)
	}
	if haveBuild && (t.Isolated || (active == want && !hasLegacy)) {
		_, _ = fmt.Fprintf(t.Out, "harness\tup to date (%s)\n", filepath.Base(dir))
		return want, nil
	}
	if haveBuild {
		// Another caller already uploaded this exact build; only activate it for this client.
		cmd, err := t.Shell(ctx, activate, "-T")
		if err != nil {
			return "", err
		}
		cmd.Stdout, cmd.Stderr = t.Out, t.Out
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("activate on %s: %w", t.Host, err)
		}
		_, _ = fmt.Fprintf(t.Out, "harness\tup to date (%s)\n", filepath.Base(dir))
		return want, nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", fmt.Errorf("%w (install the matching remote payload or set HARNESS_REMOTE_PAYLOADS)", err)
	}
	defer func() { _ = root.Close() }()
	_, _ = fmt.Fprintf(t.Out, "harness\tuploading (%s)\n", filepath.Base(dir))
	// Stage the archive into an immutable content-addressed build directory.
	// Concurrent callers on other builds are unaffected.
	buildDir := `"$BASE/builds/` + want + `"`
	installBuild := `d=$(mktemp -d "$BASE/builds/.new.XXXXXX") || exit 1; trap 'rm -rf "$d"' EXIT; trap 'exit 1' HUP INT TERM; ` +
		`tar -xzf - -C "$d" || exit 1; ` + lockedOn(`"$BASE/builds/.lock"`,
		`if [ -x `+buildDir+`/bin/harness ] && cmp -s "$d/sha256" `+buildDir+`/sha256; then exit 0; fi; `+
			`rm -rf `+buildDir+` && mv "$d" `+buildDir+`;`)
	cmd, err := t.Shell(ctx, installBuild+activate, "-T")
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
