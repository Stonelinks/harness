package cli

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Stonelinks/harness"
	"github.com/Stonelinks/harness/internal/sshremote"
)

// Provisioning another machine over ssh (`harness remote`):
//
//	~/.harness/bin/            this checkout's harness, a bun runtime, and Kimi and the
//	                           ACP adapters as wrappers around it, built for the remote
//	~/.harness/lib/            the scripts those wrappers run
//	~/.harness/harness.sha256  their checksum, so unchanged builds are not re-sent
//	~/.harness/serve.pid       the one `harness serve` running there, started on demand
//	~/.harness/serve.sha256    the build that daemon was started from
//	~/.harness/serve.log       its output
//	~/.harness/home/           HOME for everything run there: the agent CLIs,
//	                           their logins and their run records
//	~/.harness/use-home        present when the remote runs in the account's
//	                           own home instead, with the CLIs and logins it has
//
// Each vendor's own installer puts its CLI under that HOME, and without
// use-home removing ~/.harness removes all of it.

// ErrRemoteIncomplete reports a remote with a CLI missing or signed out.
var ErrRemoteIncomplete = errors.New("remote is not fully set up")

// remotePrelude starts every remote command in the isolated home, or in the
// account's own home once a setup with UseHome has marked the remote.
//
// On macOS a CLI keeps its login in the keychain, which is found through HOME,
// and the account's own keychain is closed to an ssh session. The isolated
// home therefore gets a keychain of its own with an empty password: a login
// there is as protected as the credential files the CLIs write on Linux.
const remotePrelude = `R="$HOME/.harness"; mkdir -p "$R/bin"; A=` + remoteAddr + `; B="$R/bin/harness"; ` +
	`if [ ! -e "$R/use-home" ]; then export HOME="$R/home"; mkdir -p "$HOME"; ` +
	`if [ "$(uname)" = Darwin ]; then K="$HOME/Library/Keychains/login.keychain-db"; ` +
	`if [ ! -e "$K" ]; then mkdir -p "$HOME/Library/Keychains" && security create-keychain -p "" "$K" && security set-keychain-settings "$K" && ` +
	`security list-keychains -s "$K" && security default-keychain -s "$K"; fi; security unlock-keychain -p "" "$K"; fi; fi; ` +
	`export PATH="$R/bin:$HOME/.local/bin:$HOME/.kimi-code/bin:$PATH"; cd "$HOME"; `

// remoteCLI is how one harness's CLI is installed, signed in and checked on a remote.
type remoteCLI struct {
	bin      string
	install  string   // the vendor's installer; empty when the CLI is uploaded with harness
	login    string   // interactive sign-in; empty when copy is the sign-in
	loginSSH []string // extra ssh flags the sign-in needs
	copy     string   // a file under the home directory that carries the sign-in from this machine
	signedIn string   // exits 0 when signed in
}

var remoteCLIs = map[string]remoteCLI{
	harness.Claude: {
		bin: "claude", install: "curl -fsSL https://claude.ai/install.sh | bash",
		login: "claude auth login", signedIn: "claude auth status",
	},
	harness.Codex: {
		bin: "codex", install: "curl -fsSL https://chatgpt.com/codex/install.sh | sh",
		// The browser on this machine finishes the sign-in on the CLI's local callback port.
		login: "codex login", loginSSH: []string{"-L", "1455:127.0.0.1:1455"}, signedIn: "codex login status",
	},
	harness.Kimi: {
		// No installer: Kimi's npm build is uploaded with harness.
		bin: "kimi",
		// Kimi runs on the providers in its config file (see kimiHome), not on an account sign-in.
		copy: ".kimi-code/config.toml", signedIn: `grep -q '^default_effort' "$HOME/.kimi-code/config.toml"`,
	},
	harness.Antigravity: {
		bin: "agy", install: "curl -fsSL https://antigravity.google/cli/install.sh | bash",
		login: "agy login --no-browser", signedIn: "agy login --status",
	},
}

// Remote is a machine reached with the system ssh.
type Remote struct {
	Dest    string    // an ssh destination: host, user@host or ssh://user@host:port
	SSHArgs []string  // extra ssh flags
	UseHome bool      // setup marks the remote to run in the account's own home from now on
	Force   bool      // stop the daemon at once instead of letting its delegations finish
	Out     io.Writer // progress and the remote's output
}

// RemoteStatus is one harness's state on a remote.
type RemoteStatus struct {
	ID       string
	Version  string // empty when the CLI is not installed
	SignedIn bool
}

func (s RemoteStatus) String() string {
	switch {
	case s.Version == "":
		return s.ID + "\tnot installed"
	case !s.SignedIn:
		return s.ID + "\t" + s.Version + "\tnot signed in"
	}
	return s.ID + "\t" + s.Version + "\tsigned in"
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// This machine is the remote with no destination: the same daemon scripts run
// under sh, in the caller's own home, with the state beside the history.
//
//	~/.local/share/harness/serve.sock   where its one `harness serve` listens
//	~/.local/share/harness/serve.pid, serve.sha256, serve.log, harness.sha256
//	                                    as on a remote; the build is this executable

// stateDir holds the CLI's history and its daemon's state.
func stateDir() string { return filepath.Join(homeDir(), ".local", "share", "harness") }

// localAddr is where this machine's daemon listens. A socket belongs to one
// home and one user, where a port would be shared by every home on the machine.
func localAddr() string {
	path := filepath.Join(stateDir(), "serve.sock")
	if len(path) > 100 { // a socket path holds about 104 bytes
		sum := sha256.Sum256([]byte(path))
		path = filepath.Join("/tmp", fmt.Sprintf("harness-%x.sock", sum[:8]))
	}
	return "unix:" + path
}

// self is the running harness, which the daemon scripts start by name.
func self() (string, error) {
	path, err := os.Executable()
	if err == nil {
		path, err = filepath.EvalSymlinks(path)
	}
	if err == nil && filepath.Base(path) != "harness" {
		err = fmt.Errorf("%s cannot manage a daemon: the executable must be named harness", path)
	}
	return path, err
}

// localBuild names this executable's build, as a payload's checksum names a remote's.
func localBuild() (string, error) {
	path, err := self()
	if err != nil {
		return "", err
	}
	f, err := os.Open(path) //nolint:gosec // this executable
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// localPrelude is remotePrelude for this machine. A daemon started from inside
// an agent must not keep that agent's turn as its own.
func localPrelude() (string, error) {
	path, err := self()
	if err != nil {
		return "", err
	}
	return `R=` + shellQuote(stateDir()) + `; (umask 077; mkdir -p "$R"); A=` + shellQuote(localAddr()) + `; B=` + shellQuote(path) + `; ` +
		`export PATH=` + shellQuote(filepath.Dir(path)) + `:"$PATH"; unset ` + strings.Join([]string{GRPCAddrEnv, sessionEnv, delegateDepthEnv, recallTurnEnv}, " ") + `; `, nil
}

// name is the machine in messages.
func (r Remote) name() string { return cmp.Or(r.Dest, "this machine") }

// shell prepares script for the machine: over ssh in the remote's isolated
// home, or under sh here.
func (r Remote) shell(ctx context.Context, script string, flags ...string) (*exec.Cmd, error) {
	if r.Dest == "" {
		prelude, err := localPrelude()
		if err != nil {
			return nil, err
		}
		return exec.CommandContext(ctx, "sh", "-c", prelude+script), nil //nolint:gosec // the daemon scripts above
	}
	if err := sshremote.Validate(r.Dest); err != nil {
		return nil, err
	}
	args := append(slices.Concat(r.SSHArgs, flags), r.Dest, "sh -c "+shellQuote(remotePrelude+script))
	return exec.CommandContext(ctx, "ssh", args...), nil //nolint:gosec // running ssh to the caller's host is the point
}

// ssh runs script on the machine.
func (r Remote) ssh(ctx context.Context, script string, stdin io.Reader, stdout io.Writer, flags ...string) error {
	cmd, err := r.shell(ctx, script, flags...)
	if err != nil {
		return err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, r.Out
	return cmd.Run()
}

func (r Remote) output(ctx context.Context, script string) (string, error) {
	var out bytes.Buffer
	err := r.ssh(ctx, script, nil, &out)
	return out.String(), err
}

func (r Remote) sayf(format string, args ...any) {
	_, _ = fmt.Fprintf(r.Out, format, args...)
}

// remotePlatform names the harness build for a remote's `uname -sm`.
func remotePlatform(uname string) (string, error) {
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

// remoteBuild is where this checkout's build for a remote platform is, and the
// checksum that names it.
func remoteBuild(platform string) (dir, sum string, err error) {
	dir = os.Getenv("HARNESS_REMOTE_PAYLOADS")
	if dir == "" {
		self, err := os.Executable()
		if err != nil {
			return "", "", err
		}
		self, err = filepath.EvalSymlinks(self)
		if err != nil {
			return "", "", err
		}
		dir = filepath.Join(filepath.Dir(self), "..", "remote")
	}
	dir = filepath.Join(dir, platform)
	data, err := os.ReadFile(filepath.Join(dir, "sha256")) //nolint:gosec // this checkout's own build
	if err != nil {
		return "", "", fmt.Errorf("%w (install the matching remote payload or set HARNESS_REMOTE_PAYLOADS)", err)
	}
	return dir, strings.TrimSpace(string(data)), nil
}

// The daemon is one `harness serve` per machine and home: on a remote's
// loopback, or on a socket here. Nothing registers it with the system: it is
// started on demand and a reboot ends it. The prelude sets $R to its state
// directory, $A to its address and $B to the harness it runs.
const (
	remoteAddr = "127.0.0.1:4233"
	// daemonPID sets $pid to the running daemon's, or to nothing. A bare Linux
	// may lack ps, and macOS has no /proc.
	daemonPID = `pid=$(cat "$R/serve.pid" 2>/dev/null); ` +
		`if [ -z "$pid" ] || ! { ps -p "$pid" -o command= || tr '\0' ' ' <"/proc/$pid/cmdline"; } 2>/dev/null | grep -q 'harness serve'; then pid=; fi; `
	// daemonStop ends the daemon with signal %s and waits for it to exit.
	daemonStop = daemonPID + `if [ -n "$pid" ]; then kill -%s "$pid"; echo "daemon: stopping" >&2; ` +
		`while [ -n "$pid" ]; do sleep 0.2; ` + daemonPID + `done; fi; rm -f "$R/serve.pid"; `
	// daemonEnsure starts the daemon unless it is running.
	daemonEnsure = daemonPID + `if [ -z "$pid" ]; then cp "$R/harness.sha256" "$R/serve.sha256" && : >"$R/serve.log" && ` +
		`{ nohup harness serve --detach --listen "$A" >>"$R/serve.log" 2>&1 </dev/null 9>&- & echo $! >"$R/serve.pid"; }; i=0; ` +
		`until grep -q serving "$R/serve.log"; do i=$((i+1)); ` +
		`if [ "$i" -gt 100 ] || ! kill -0 "$(cat "$R/serve.pid")" 2>/dev/null; then echo "the daemon did not start:" >&2; cat "$R/serve.log" >&2; exit 1; fi; ` +
		`sleep 0.1; done; fi; `
)

// Serialize deployment, PID changes and readiness across SSH callers. The
// subshell owns fd 9. Neither the daemon nor the forward inherits the lock.
func daemonLocked(script string) string {
	return `(exec 9<>"$R/serve.lock" || exit 1; if command -v flock >/dev/null; then flock -x 9; ` +
		`else /usr/bin/perl -e 'flock(STDIN, 2) or die $!' <&9; fi || exit 1; ` + script + ` ) || exit $?; `
}

func (r Remote) stopSignal() string {
	if r.Force {
		return "INT"
	}
	return "TERM"
}

// Stop ends the remote's daemon: after its running delegations finish, or at
// once with Force.
func (r Remote) Stop(ctx context.Context) error {
	return r.ssh(ctx, daemonLocked(fmt.Sprintf(daemonStop, r.stopSignal())), nil, r.Out)
}

// DaemonStatus is one line on the remote's daemon, without starting it.
func (r Remote) DaemonStatus(ctx context.Context) (string, error) {
	out, err := r.output(ctx, daemonPID+`if [ -z "$pid" ]; then echo stopped; `+
		`elif cmp -s "$R/serve.sha256" "$R/harness.sha256"; then echo "running (pid $pid)"; `+
		`else echo "running an older build (pid $pid); setup restarts it"; fi`)
	return "daemon\t" + strings.TrimSpace(out), err
}

var errStaleDaemon = errors.New("the daemon runs another build than this checkout's")

// Daemon reaches the machine's daemon, starting it if needed: a remote's
// through an ssh port-forward that lasts until done is called, this machine's
// on its socket. It returns the gRPC address to delegate through and the
// directory a turn starts in. A daemon on another build than this one is
// brought up to date first: the upload, then a restart that waits for the
// delegations it is running. HARNESS_GRPC_ADDR names a daemon someone else
// manages, on this machine: it is used as it is.
func (r Remote) Daemon(ctx context.Context) (addr, home string, done func(), err error) {
	if addr := os.Getenv(GRPCAddrEnv); r.Dest == "" && addr != "" {
		home, err := os.Getwd()
		return addr, home, func() {}, err
	}
	addr, home, done, err = r.connect(ctx)
	if !errors.Is(err, errStaleDaemon) {
		return addr, home, done, err
	}
	if r.Dest != "" || r.running(ctx) {
		r.sayf("harness: %s is on another build; bringing it up to date\n", r.name())
	}
	if err = r.upload(ctx); err == nil {
		err = r.restartDaemon(ctx)
	}
	if err != nil {
		return "", "", nil, fmt.Errorf("bring %s up to date: %w", r.name(), err)
	}
	return r.connect(ctx)
}

// running reports whether the machine has a daemon up.
func (r Remote) running(ctx context.Context) bool {
	status, err := r.DaemonStatus(ctx)
	return err == nil && strings.Contains(status, "running")
}

// restartDaemon makes way for the uploaded build when the daemon runs an older
// one, and leaves a daemon running.
func (r Remote) restartDaemon(ctx context.Context) error {
	restart := `if ! cmp -s "$R/serve.sha256" "$R/harness.sha256"; then ` + fmt.Sprintf(daemonStop, r.stopSignal()) + `fi; `
	if err := r.ssh(ctx, daemonLocked(restart+daemonEnsure), nil, io.Discard); err != nil {
		return fmt.Errorf("start the daemon on %s: %w", r.name(), err)
	}
	return nil
}

// connect is Daemon without the upgrade: errStaleDaemon for another build.
func (r Remote) connect(ctx context.Context) (addr, home string, done func(), err error) {
	local, flags := localAddr(), []string(nil)
	if r.Dest != "" {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return "", "", nil, err
		}
		local = l.Addr().String()
		_ = l.Close()
		flags = []string{"-o", "ExitOnForwardFailure=yes", "-L", local + ":" + remoteAddr}
	}
	// Exchange the build identity over SSH before starting an idle daemon.
	// Closing stdin on a mismatch also releases the deployment lock.
	handshake := daemonPID + `uname -sm; if [ -n "$pid" ]; then cat "$R/serve.sha256" 2>/dev/null || echo unknown; ` +
		`elif [ -e "$B" ]; then cat "$R/harness.sha256" 2>/dev/null || echo unknown; else exit 1; fi; pwd; ` +
		`IFS= read -r start && [ "$start" = start ] || exit 0; ` + daemonEnsure + `echo ready; `
	// The command outlives this call: it holds a remote's forward until done.
	cmd, err := r.shell(context.Background(), daemonLocked(handshake)+"exec cat >/dev/null", flags...)
	if err != nil {
		return "", "", nil, err
	}
	cmd.Stderr = r.Out
	hold, err := cmd.StdinPipe()
	if err != nil {
		return "", "", nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", "", nil, err
	}
	if err := cmd.Start(); err != nil {
		return "", "", nil, err
	}
	done = func() {
		_ = hold.Close()
		_ = cmd.Wait()
	}
	stop := context.AfterFunc(ctx, func() { _ = cmd.Process.Kill() })
	defer stop()
	var lines []string
	in := bufio.NewScanner(out)
	for len(lines) < 3 && in.Scan() {
		lines = append(lines, in.Text())
	}
	if len(lines) < 3 {
		done()
		return "", "", nil, fmt.Errorf("no daemon on %s", r.name())
	}
	want, err := r.build(lines[0])
	if err == nil && want != lines[1] {
		err = fmt.Errorf("%s: %w", r.name(), errStaleDaemon)
	}
	if err != nil {
		done()
		return "", "", nil, err
	}
	if _, err := io.WriteString(hold, "start\n"); err != nil || !in.Scan() || in.Text() != "ready" {
		done()
		return "", "", nil, fmt.Errorf("start daemon on %s: readiness handshake failed", r.name())
	}
	return local, lines[2], done, nil
}

// build is the checksum of the build the machine should run: this executable
// here, this checkout's payload for a remote's platform.
func (r Remote) build(uname string) (string, error) {
	if r.Dest == "" {
		return localBuild()
	}
	platform, err := remotePlatform(uname)
	if err != nil {
		return "", err
	}
	_, sum, err := remoteBuild(platform)
	return sum, err
}

// upload sends this checkout's builds for the remote as one compressed archive,
// unless that set of files is already there.
func (r Remote) upload(ctx context.Context) error {
	if r.Dest == "" {
		// Nothing to send: record this executable as the build to run, after a
		// daemon on another one has finished its turns.
		sum, err := localBuild()
		if err != nil {
			return err
		}
		return r.ssh(ctx, daemonLocked(`if [ "$(cat "$R/harness.sha256" 2>/dev/null)" = `+sum+` ]; then exit 0; fi; `+
			fmt.Sprintf(daemonStop, r.stopSignal())+`echo `+sum+` >"$R/harness.sha256";`), nil, r.Out)
	}
	out, err := r.output(ctx, `uname -sm; cat "$R/harness.sha256" 2>/dev/null; true`)
	if err != nil {
		return fmt.Errorf("ssh %s: %w", r.Dest, err)
	}
	uname, have, _ := strings.Cut(out, "\n")
	platform, err := remotePlatform(uname)
	if err != nil {
		return err
	}
	dir, want, err := remoteBuild(platform)
	if err != nil {
		return err
	}
	if strings.TrimSpace(have) == want {
		r.sayf("harness\tup to date (%s)\n", platform)
		return nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("%w (install the matching remote payload or set HARNESS_REMOTE_PAYLOADS)", err)
	}
	defer func() { _ = root.Close() }()
	r.sayf("harness\tuploading (%s)\n", platform)
	archive, w := io.Pipe()
	go func() {
		zw := gzip.NewWriter(w)
		tw := tar.NewWriter(zw)
		err := tw.AddFS(root.FS())
		_ = w.CloseWithError(errors.Join(err, tw.Close(), zw.Close()))
	}()
	// Stage the archive first. Recheck under the lock: another caller may
	// already have installed it. Drain before replacing active agents' scripts.
	script := `d=$(mktemp -d "$R/new.XXXXXX") || exit 1; trap 'rm -rf "$d"' EXIT; ` +
		`tar -xzf - -C "$d" || exit 1; ` + daemonLocked(
		`if cmp -s "$d/sha256" "$R/harness.sha256"; then exit 0; fi; `+fmt.Sprintf(daemonStop, r.stopSignal())+
			`rm -rf "$R/lib" && mv "$d/lib" "$R/lib" && mv -f "$d"/bin/* "$R/bin/" && mv "$d/sha256" "$R/harness.sha256";`)
	err = r.ssh(ctx, script, archive, r.Out)
	_ = archive.Close() // unblocks the writer when ssh stopped reading early
	return err
}

// statusScript prints one "id<TAB>version<TAB>yes|no" line per harness, with
// an empty version for a CLI that is not installed.
func statusScript(ids []string) string {
	var b strings.Builder
	for _, id := range ids {
		c := remoteCLIs[id]
		fmt.Fprintf(&b, `v=; s=no; if command -v %[2]s >/dev/null; then v=$(%[2]s --version 2>/dev/null | head -n 1); if %[3]s >/dev/null 2>&1; then s=yes; fi; fi; printf '%%s\t%%s\t%%s\n' %[1]s "$v" "$s"`+"\n", id, c.bin, c.signedIn)
	}
	return b.String()
}

func parseRemoteStatus(out string) ([]RemoteStatus, error) {
	var statuses []RemoteStatus
	for line := range strings.Lines(out) {
		f := strings.Split(strings.TrimRight(line, "\n"), "\t")
		if len(f) != 3 {
			return nil, fmt.Errorf("unexpected status line %q", line)
		}
		statuses = append(statuses, RemoteStatus{ID: f[0], Version: f[1], SignedIn: f[2] == "yes"})
	}
	return statuses, nil
}

// remoteIDs canonicalizes the harnesses to act on; none means all of them.
func remoteIDs(reg *harness.Registry, ids []string) ([]string, error) {
	if len(ids) == 0 {
		ids = reg.IDs()
	}
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = harness.CanonicalID(id)
		if _, ok := remoteCLIs[out[i]]; !ok {
			return nil, fmt.Errorf("no remote setup for harness %q", id)
		}
	}
	return out, nil
}

// Status reports each harness's CLI on the remote without running a turn.
func (r Remote) Status(ctx context.Context, reg *harness.Registry, ids []string) ([]RemoteStatus, error) {
	ids, err := remoteIDs(reg, ids)
	if err != nil {
		return nil, err
	}
	out, err := r.output(ctx, statusScript(ids))
	if err != nil {
		return nil, fmt.Errorf("ssh %s: %w", r.Dest, err)
	}
	return parseRemoteStatus(out)
}

// signIn opens the CLI's own sign-in on this terminal, or copies the file that carries it.
func (r Remote) signIn(ctx context.Context, id string) error {
	c := remoteCLIs[id]
	if c.copy == "" {
		r.sayf("== %s: sign in (%s)\n", id, c.login)
		return r.ssh(ctx, c.login, os.Stdin, os.Stdout, append([]string{"-t"}, c.loginSSH...)...)
	}
	file, err := os.Open(filepath.Join(homeDir(), c.copy))
	if err != nil {
		return fmt.Errorf("%s is set up by copying ~/%s, which this machine lacks: %w", id, c.copy, err)
	}
	defer func() { _ = file.Close() }()
	r.sayf("== %s: copying ~/%s (it can hold provider keys)\n", id, c.copy)
	// set -C: never overwrite a config the account already has.
	dest := shellQuote(c.copy)
	return r.ssh(ctx, `set -C; umask 077; mkdir -p "$(dirname `+dest+`)" && cat >`+dest, file, r.Out)
}

// Setup brings the remote to the point where every named harness can run:
// harness uploaded, each CLI installed and signed in, and a probe passing.
// It repeats only what is missing. Without login it stops after installing.
func (r Remote) Setup(ctx context.Context, reg *harness.Registry, ids []string, login bool) error {
	ids, err := remoteIDs(reg, ids)
	if err != nil {
		return err
	}
	if r.UseHome {
		if _, err := r.output(ctx, `touch "$R/use-home"`); err != nil {
			return fmt.Errorf("ssh %s: %w", r.Dest, err)
		}
	}
	if err := r.upload(ctx); err != nil {
		return err
	}
	if err := r.remember(); err != nil {
		r.sayf("harness: %s is set up but not added to `harness remote list`: %v\n", r.Dest, err)
	}
	statuses, err := r.Status(ctx, reg, ids)
	if err != nil {
		return err
	}
	changed := false
	for _, s := range statuses {
		if s.Version == "" {
			r.sayf("== %s: installing\n", s.ID)
			c := remoteCLIs[s.ID]
			if c.install == "" {
				return fmt.Errorf("%s was uploaded with harness but does not run on %s", s.ID, r.Dest)
			}
			// The installers pipe a download into a shell, which hides a failed download.
			script := `command -v curl >/dev/null || { echo "curl is not installed on this machine; install it and run setup again" >&2; exit 1; }; ` +
				c.install + `; command -v ` + c.bin + ` >/dev/null || { echo "` + c.bin + ` is still missing after its installer ran" >&2; exit 1; }`
			if err := r.ssh(ctx, script, nil, r.Out); err != nil {
				return fmt.Errorf("install %s: %w", s.ID, err)
			}
			changed = true
		}
		if login && !s.SignedIn {
			if err := r.signIn(ctx, s.ID); err != nil {
				return fmt.Errorf("sign in to %s: %w", s.ID, err)
			}
			changed = true
		}
	}
	if changed {
		if statuses, err = r.Status(ctx, reg, ids); err != nil {
			return err
		}
	}
	if err := r.restartDaemon(ctx); err != nil {
		return err
	}
	if line, err := r.DaemonStatus(ctx); err == nil {
		r.sayf("%s\n", line)
	}
	var ready []string
	for _, s := range statuses {
		r.sayf("%s\n", s)
		if s.SignedIn {
			ready = append(ready, s.ID)
		}
	}
	if len(ready) > 0 && login {
		r.sayf("== checking %s\n", strings.Join(ready, ", "))
		if err := r.ssh(ctx, "harness check --tier easy --harness "+strings.Join(ready, ","), nil, r.Out); err != nil {
			return fmt.Errorf("harness check on %s: %w", r.Dest, err)
		}
	}
	if len(ready) < len(ids) {
		return ErrRemoteIncomplete
	}
	return nil
}
