package cli

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/Stonelinks/harness"
	"github.com/Stonelinks/harness/internal/sshremote"
	"github.com/Stonelinks/harness/internal/store"
)

// Provisioning another machine over ssh (`harness remote`):
//
//	~/.harness/builds/<sha256>/         immutable content-addressed harness, bun, Kimi and ACP adapters
//	~/.harness/clients/<client-id>/     per-caller daemon socket (serve.sock), PID, log, active build checksum,
//	                                    isolated home (home/) or use-home marker
//
// Multiple callers can share the same remote OS user (for example root) and
// multiple OS users can share the same remote host without conflicting on
// ports, daemons, builds or logins. Existing remotes with ~/.harness/use-home
// or ~/.harness/home keep working seamlessly and drain any legacy daemon on
// first upgrade.

// ErrRemoteIncomplete reports a remote with a CLI missing or signed out.
var ErrRemoteIncomplete = errors.New("remote is not fully set up")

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
		path = filepath.Join("/tmp", fmt.Sprintf("harness-%x", sum[:8]), "s.sock")
	}
	return "unix:" + path
}

// clientID returns a stable per-installation identifier for remote namespaces
// under ~/.harness/clients/<id>, creating it atomically on first use.
func clientID() (string, error) {
	if existing := sshremote.ReadClientID(homeDir()); existing != "" {
		return existing, nil
	}
	dir := stateDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	prefix := "user"
	if u, err := user.Current(); err == nil && u.Username != "" {
		var clean strings.Builder
		for _, r := range strings.ToLower(u.Username) {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
				clean.WriteRune(r)
				if clean.Len() == 12 {
					break
				}
			}
		}
		if clean.Len() > 0 {
			prefix = clean.String()
		}
	}
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	id := prefix + "-" + hex.EncodeToString(raw[:])
	path := filepath.Join(dir, "client-id")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // fixed per-user path
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			if existing := sshremote.ReadClientID(homeDir()); existing != "" {
				return existing, nil
			}
		}
		return "", err
	}
	_, writeErr := f.WriteString(id + "\n")
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return id, nil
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

// localPrelude prepares the shell for this machine. A daemon started from inside
// an agent must not keep that agent's turn as its own.
func localPrelude() (string, error) {
	path, err := self()
	if err != nil {
		return "", err
	}
	sock := strings.TrimPrefix(localAddr(), "unix:")
	return `R=` + sshremote.Quote(stateDir()) + `; S=` + sshremote.Quote(sock) + `; (umask 077; mkdir -p "$R" "$(dirname "$S")"); A=` + sshremote.Quote("unix:"+sock) + `; B=` + sshremote.Quote(path) + `; ` +
		`export PATH=` + sshremote.Quote(filepath.Dir(path)) + `:"$PATH"; unset ` + strings.Join([]string{GRPCAddrEnv, sessionEnv, delegateDepthEnv, recallTurnEnv}, " ") + `; `, nil
}

// name is the machine in messages.
func (r Remote) name() string { return cmp.Or(r.Dest, "this machine") }

func (r Remote) target() (sshremote.Target, error) {
	cid, err := clientID()
	if err != nil {
		return sshremote.Target{}, err
	}
	return sshremote.Target{Host: r.Dest, Args: r.SSHArgs, Out: r.Out, ClientID: cid}, nil
}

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
	target, err := r.target()
	if err != nil {
		return nil, err
	}
	return target.Shell(ctx, script, flags...)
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

// The daemon is one `harness serve` per caller (local home or remote client):
// on a private Unix socket. Nothing registers it with the system: it is
// started on demand and a reboot ends it. The prelude sets $R to its state
// directory, $A to its address and $B to the harness it runs.
// A previous launcher can leave a live PID before the socket is bound.
// Keep its startup log separate until serving, even across interrupted launches.
const daemonEnsure = sshremote.DaemonPID + `
phase=reuse
pending="$R/serve.starting"
if [ -L "$pending" ] || { [ -e "$pending" ] && [ ! -f "$pending" ]; }; then
    echo "the daemon did not start: invalid startup log" >&2
    exit 1
fi
if [ -L "$S" ] || { [ -e "$S" ] && [ ! -S "$S" ]; }; then
    echo "the daemon did not start: expected a Unix socket" >&2
    exit 1
fi
if [ -z "$pid" ]; then
    phase=launch
    H=$(cat "$R/harness.sha256" 2>/dev/null || true)
    if [ -n "$H" ] && [ -n "${BASE:-}" ] && [ -x "$BASE/builds/$H/bin/harness" ]; then
        B="$BASE/builds/$H/bin/harness"
        export PATH="$BASE/builds/$H/bin:$PATH"
    fi
    cp "$R/harness.sha256" "$R/serve.sha256" && : >"$pending" || exit 1
    nohup "$B" serve --detach --listen "$A" >>"$pending" 2>&1 </dev/null 9>&- &
    pid=$!
    echo "$pid" >"$R/serve.pid" || exit 1
fi
i=0
status=
while :; do
    socket=absent
    if [ -S "$S" ] && [ ! -L "$S" ]; then socket=present; fi
    if ! kill -0 "$pid" 2>/dev/null; then
        reason=exited
        if [ "$phase" = launch ]; then wait "$pid"; status="status $?, "; fi
    elif [ "$socket" = present ] && [ ! -e "$pending" ] && [ "$phase" = reuse ]; then
        break
    elif [ "$socket" = present ] && grep -q '^harness: serving ' "$pending" 2>/dev/null; then
        mv "$pending" "$R/serve.log" || exit 1
        break
    elif [ "$i" -ge 100 ]; then
        reason="timed out"
    else
        i=$((i+1))
        sleep 0.1
        continue
    fi
    log=empty
    if [ -e "$pending" ]; then logfile=$pending; else logfile="$R/serve.log"; fi
    [ ! -s "$logfile" ] || log=nonempty
    echo "the daemon did not start: $phase $reason (${status}socket=$socket, log=$log)" >&2
    exit 1
done
`

// Stop ends the caller's daemon: after its running delegations finish, or at
// once with Force. On a pre-migration remote that has not activated this
// client yet, it also stops a legacy ~/.harness/serve.pid daemon.
func (r Remote) Stop(ctx context.Context) error {
	script := sshremote.Locked(sshremote.StopDaemon(r.Force))
	if r.Dest != "" {
		script += `if [ ! -e "$R/harness.sha256" ]; then ` + sshremote.StopLegacyDaemon(r.Force) + `fi; `
	}
	return r.ssh(ctx, script, nil, r.Out)
}

// DaemonStatus is one line on the caller's daemon, without starting it.
func (r Remote) DaemonStatus(ctx context.Context) (string, error) {
	out, err := r.output(ctx, sshremote.DaemonPID+sshremote.LegacyDaemonPID+
		`if [ -n "$pid" ]; then `+
		`if cmp -s "$R/serve.sha256" "$R/harness.sha256"; then echo "running (pid $pid)"; `+
		`else echo "running an older build (pid $pid); setup restarts it"; fi; `+
		`elif [ -n "$lpid" ]; then echo "running an older build (pid $lpid); setup restarts it"; `+
		`else echo stopped; fi`)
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
	if r.Dest == "" {
		// Another launcher may complete the upgrade between shell commands.
		unlock, err := store.Lock(ctx, filepath.Join(stateDir(), "serve.upgrade"))
		if err != nil {
			return "", "", nil, err
		}
		defer unlock()
		addr, home, done, err = r.connect(ctx)
		if !errors.Is(err, errStaleDaemon) {
			return addr, home, done, err
		}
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

func (r Remote) stopForUpgrade() string {
	if r.Dest == "" && !r.Force {
		return sshremote.StopWhenIdle()
	}
	return sshremote.StopDaemon(r.Force)
}

func (r Remote) daemonScript() string {
	restart := `if ! cmp -s "$R/serve.sha256" "$R/harness.sha256"; then ` + r.stopForUpgrade() + `fi; `
	return sshremote.Locked(restart + daemonEnsure)
}

// NativeCommand starts the provisioned daemon under its deployment lock,
// so the provider can delegate even after remote stop or an upgrade.
func (r Remote) NativeCommand(ctx context.Context, args, flags []string) (*exec.Cmd, error) {
	target, err := r.target()
	if err != nil {
		return nil, err
	}
	target.BeforeHelper = r.daemonScript() + `export HARNESS_GRPC_ADDR="$A"; `
	return target.Helper(ctx, args, flags...)
}

// restartDaemon makes way for the uploaded build when the daemon runs an older
// one, and leaves a daemon running.
func (r Remote) restartDaemon(ctx context.Context) error {
	if err := r.ssh(ctx, r.daemonScript(), nil, io.Discard); err != nil {
		return fmt.Errorf("start the daemon on %s: %w", r.name(), err)
	}
	return nil
}

// connect is Daemon without the upgrade: errStaleDaemon for another build.
func (r Remote) connect(ctx context.Context) (addr, home string, done func(), err error) {
	// Exchange the build identity before starting an idle daemon.
	// Closing stdin on a mismatch also releases the deployment lock.
	handshake := sshremote.DaemonPID + sshremote.LegacyDaemonPID +
		`uname -sm; if [ -n "$pid" ]; then cat "$R/serve.sha256" 2>/dev/null || echo unknown; ` +
		`elif [ -n "$lpid" ]; then echo legacy; ` +
		`elif [ -e "$R/harness.sha256" ] || [ -e "$B" ]; then cat "$R/harness.sha256" 2>/dev/null || echo unknown; else exit 1; fi; ` +
		`pwd; printf '%s\n' "$S"; ` +
		`IFS= read -r start && [ "$start" = start ] || exit 0; ` + daemonEnsure + `echo ready; `
	cmd, err := r.shell(context.Background(), sshremote.Locked(handshake))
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
	finishHandshake := func() {
		_ = hold.Close()
		_ = cmd.Wait()
	}
	stop := context.AfterFunc(ctx, func() { _ = cmd.Process.Kill() })
	defer stop()
	var lines []string
	in := bufio.NewScanner(out)
	for len(lines) < 4 && in.Scan() {
		lines = append(lines, in.Text())
	}
	if len(lines) < 4 {
		finishHandshake()
		return "", "", nil, fmt.Errorf("no daemon on %s", r.name())
	}
	want, err := r.build(lines[0])
	if err == nil && want != lines[1] {
		err = fmt.Errorf("%s: %w", r.name(), errStaleDaemon)
	}
	if err != nil {
		finishHandshake()
		return "", "", nil, err
	}
	if _, err := io.WriteString(hold, "start\n"); err != nil || !in.Scan() || in.Text() != "ready" {
		finishHandshake()
		return "", "", nil, fmt.Errorf("start daemon on %s: readiness handshake failed", r.name())
	}
	finishHandshake()
	if r.Dest == "" {
		return localAddr(), lines[2], func() {}, nil
	}
	remoteSock := lines[3]
	if !filepath.IsAbs(remoteSock) || strings.ContainsAny(remoteSock, ":\x00\r\n") {
		return "", "", nil, fmt.Errorf("invalid remote daemon socket %q on %s", remoteSock, r.name())
	}
	return r.forwardUnix(ctx, remoteSock, lines[2])
}

// forwardUnix forwards a remote daemon's Unix socket to a private local Unix
// socket for the lifetime of one command.
func (r Remote) forwardUnix(ctx context.Context, remoteSock, home string) (addr, dir string, done func(), err error) {
	fwdDir, err := os.MkdirTemp("/tmp", "harness-fwd-")
	if err != nil {
		return "", "", nil, err
	}
	localSock := filepath.Join(fwdDir, "s.sock")
	flags := []string{"-T", "-o", "ExitOnForwardFailure=yes", "-L", localSock + ":" + remoteSock}
	target, err := r.target()
	if err != nil {
		_ = os.RemoveAll(fwdDir)
		return "", "", nil, err
	}
	// OpenSSH binds -L listeners before starting the remote shell command, so
	// reading "ready" guarantees localSock is listening.
	cmd, err := target.Shell(context.Background(), "echo ready; exec cat >/dev/null", flags...)
	if err != nil {
		_ = os.RemoveAll(fwdDir)
		return "", "", nil, err
	}
	cmd.Stderr = r.Out
	hold, err := cmd.StdinPipe()
	if err != nil {
		_ = os.RemoveAll(fwdDir)
		return "", "", nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		_ = os.RemoveAll(fwdDir)
		return "", "", nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(fwdDir)
		return "", "", nil, err
	}
	done = func() {
		_ = hold.Close()
		_ = cmd.Wait()
		_ = os.RemoveAll(fwdDir)
	}
	stop := context.AfterFunc(ctx, func() { _ = cmd.Process.Kill() })
	defer stop()
	in := bufio.NewScanner(out)
	if !in.Scan() || in.Text() != "ready" {
		done()
		return "", "", nil, fmt.Errorf("forward daemon socket on %s failed", r.name())
	}
	return "unix:" + localSock, home, done, nil
}

// build is the checksum of the build the machine should run: this executable
// here, this checkout's payload for a remote's platform.
func (r Remote) build(uname string) (string, error) {
	if r.Dest == "" {
		return localBuild()
	}
	_, sum, err := sshremote.Build(uname)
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
		return r.ssh(ctx, sshremote.Locked(`if [ "$(cat "$R/harness.sha256" 2>/dev/null)" = `+sum+` ]; then exit 0; fi; `+
			r.stopForUpgrade()+`echo `+sum+` >"$R/harness.sha256";`), nil, r.Out)
	}
	target, err := r.target()
	if err != nil {
		return err
	}
	_, err = target.Upload(ctx, r.Force)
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
		return nil, fmt.Errorf("ssh %s: %w", r.name(), err)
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
	if r.Dest == "" {
		// The file to copy is the one that is missing or incomplete here.
		return fmt.Errorf("%s runs on the providers in ~/%s: set it up there, with default_effort, and run setup again", id, c.copy)
	}
	file, err := os.Open(filepath.Join(homeDir(), c.copy))
	if err != nil {
		return fmt.Errorf("%s is set up by copying ~/%s, which this machine lacks: %w", id, c.copy, err)
	}
	defer func() { _ = file.Close() }()
	r.sayf("== %s: copying ~/%s (it can hold provider keys)\n", id, c.copy)
	// set -C: never overwrite a config the account already has.
	dest := sshremote.Quote(c.copy)
	return r.ssh(ctx, `set -C; umask 077; mkdir -p "$(dirname `+dest+`)" && cat >`+dest, file, r.Out)
}

func (r Remote) pinnedProviders(ctx context.Context) (map[string]sshremote.ProviderCLI, bool, error) {
	if r.Dest == "" {
		return map[string]sshremote.ProviderCLI{}, false, nil
	}
	target, err := r.target()
	if err != nil {
		return nil, false, err
	}
	out, err := r.output(ctx, `uname -sm; if [ -e "$R/use-home" ] || [ -e "$BASE/use-home" ]; then printf 'use-home\n'; fi`)
	if err != nil {
		return nil, false, err
	}
	uname, _, _ := strings.Cut(out, "\n")
	all, err := sshremote.ProviderCLIs(target.Runtime, uname)
	if err != nil {
		return nil, false, err
	}
	return all, strings.HasSuffix(strings.TrimSpace(out), "use-home"), nil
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
			return fmt.Errorf("ssh %s: %w", r.name(), err)
		}
	}
	if err := r.upload(ctx); err != nil {
		return err
	}
	if r.Dest != "" { // this machine is not a remote to list
		if err := r.remember(); err != nil {
			r.sayf("harness: %s is set up but not added to `harness remote list`: %v\n", r.Dest, err)
		}
	}
	pinned, useHome, err := r.pinnedProviders(ctx)
	if err != nil {
		return err
	}
	statuses, err := r.Status(ctx, reg, ids)
	if err != nil {
		return err
	}
	changed := false
	for _, s := range statuses {
		if cli, ok := pinned[s.ID]; ok && (!useHome || s.Version == "") {
			script, err := sshremote.ProviderInstallScript(cli)
			if err != nil {
				return err
			}
			if err := r.ssh(ctx, script, nil, r.Out); err != nil {
				return fmt.Errorf("install %s at pinned version %s: %w", s.ID, cli.Version, err)
			}
			refresh, err := r.Status(ctx, reg, []string{s.ID})
			if err != nil {
				return err
			}
			if len(refresh) != 1 || refresh[0].ID != s.ID || refresh[0].Version != cli.Expect {
				return fmt.Errorf("%s: expected pinned version %q, got %v", s.ID, cli.Expect, refresh)
			}
			s = refresh[0]
			changed = true
		} else if s.Version == "" {
			r.sayf("== %s: installing\n", s.ID)
			c := remoteCLIs[s.ID]
			if c.install == "" {
				return fmt.Errorf("%s was uploaded with harness but does not run on %s", s.ID, r.name())
			}
			// Legacy payloads without a provider manifest keep their original installers.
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
			return fmt.Errorf("harness check on %s: %w", r.name(), err)
		}
	}
	if len(ready) < len(ids) {
		return ErrRemoteIncomplete
	}
	return nil
}
