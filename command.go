package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
)

// Options shape one run of a harness CLI.
type Options struct {
	Prompt string
	// Extra arguments passed straight to the CLI.
	Extra []string
	// Dir is the directory the CLI runs in; empty means the current one.
	Dir string
	// Yolo adds the CLI's own skip-every-permission-check flag, and where the
	// CLI can take it for one run, trusts Dir so no "trust this folder?" dialog
	// is shown. Nothing is saved: the CLI still asks on a run without Yolo.
	// Claude's TUI is the exception. It has no per-run switch, so building a
	// yolo TUI command saves the trust in ~/.claude.json (see TrustClaude).
	Yolo bool
	// Chrome enables Claude in Chrome for this invocation only.
	Chrome bool
	// Probe restricts a one-shot run to what `check` needs: machine-readable
	// output and only the probe's shell commands allowed.
	Probe bool
	// Runtime is an optional harness build dir (dist, dist/<id>, or dist/bin)
	// used to resolve bundled tools such as Kimi without placing them on PATH.
	Runtime string
	// MCP servers offered to this run only; no user config is changed.
	MCP map[string]Server
	// SystemPrompt is appended to the CLI's system prompt for this run only
	// and never passed on argv. Claude reads it from a temporary file, Kimi
	// from its throwaway home's AGENTS.md. Codex and Antigravity take it only
	// over ACP (ACPRequest.SystemPrompt).
	SystemPrompt string
}

// Server is one MCP server: a stdio command, or a URL.
type Server struct {
	Delegates bool              `json:"-"` // the built-in harness mcp server receives the current history ID
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	URL       string            `json:"url,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	// TokenEnv, when set, names an environment variable `check --tools` sets
	// to a fresh random token for the server process. The server is expected
	// to return it from its read call, which proves the call really happened.
	TokenEnv string `json:"token_env,omitempty"`
	// Read is a one-line hint for the read-only call `check --tools` asks for.
	Read string `json:"read,omitempty"`
}

// Cmd is a command line ready to run. Call Cleanup when it has finished.
type Cmd struct {
	Argv []string
	Env  []string // full environment
	Dir  string   // working directory; empty means the current one
	// FirstPrompt, when set, is typed into the CLI's TUI once it is ready
	// (Kimi's TUI takes no prompt argument), so the run needs a PTY relay.
	FirstPrompt string
	// Notes are things the caller should tell the user before running, such
	// as a folder that was just marked trusted.
	Notes       []string
	cleanup     func()
	bindSession func(*exec.Cmd, string) (func(), error)
	safeAgy     bool
	codexPrompt bool
}

// Cleanup removes any temporary files the command needed. Safe to call twice.
func (c *Cmd) Cleanup() {
	if c != nil && c.cleanup != nil {
		c.cleanup()
	}
}

// String is the command line for display.
func (c *Cmd) String() string { return strings.Join(c.Argv, " ") }

var (
	yoloFlags = map[string][]string{
		Claude:      {"--dangerously-skip-permissions"},
		Codex:       {"--dangerously-bypass-approvals-and-sandbox"},
		Antigravity: {"--dangerously-skip-permissions"},
		Kimi:        nil, // -p already asks nothing, and refuses --auto
	}
	// Kimi's TUI asks by default; --auto is its never-ask mode.
	yoloTUIFlags = map[string][]string{Kimi: {"--auto"}}
	// Wait for slow MCP servers before Kimi's first turn.
	kimiEnv = []string{"KIMI_MCP_STARTUP_WAIT_MS=15000"}
	// Trusts the run's working directory, which lets Kimi load the project's
	// own config and MCP servers without asking.
	kimiTrustEnv = "KIMI_CODE_TRUST_WORKSPACE=1"

	controlChars = regexp.MustCompile(`[\x00-\x08\x0b-\x1f\x7f]`)
)

// YoloFlags returns the harness CLI's flags for "run everything, ask nothing".
func YoloFlags(harnessID string, tui bool) []string {
	if f, ok := yoloTUIFlags[harnessID]; ok && tui {
		return f
	}
	return yoloFlags[harnessID]
}

func kimiBin() string {
	if bin := ResolveCommand("kimi"); bin != "kimi" {
		return bin
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".kimi-code", "bin", "kimi")
}

// cliEnv stops the bundled CLIs from replacing themselves; it is harmless for
// a user's own copies.
var cliEnv = []string{"DISABLE_AUTOUPDATER=1", "AGY_CLI_DISABLE_AUTO_UPDATE=1"}

// pathCLIs reports the HARNESS_PATH_CLIS=1 opt-out: run claude, codex and agy
// from PATH even when a bundle or Runtime has its own copies.
func pathCLIs() bool { return os.Getenv("HARNESS_PATH_CLIS") == "1" }

// Binary is the executable a harness runs: the bundled copy when there is one,
// otherwise the CLI on PATH.
func Binary(harnessID string) string {
	name := harnessID
	switch harnessID {
	case Antigravity:
		name = "agy"
	case Kimi:
		return kimiBin()
	}
	if pathCLIs() {
		return name
	}
	return ResolveCommand(name)
}

// binary is Binary, but an explicit runtime must hold the executable.
func binary(harnessID, runtime string) (string, error) {
	if runtime == "" || (pathCLIs() && harnessID != Kimi) {
		return Binary(harnessID), nil
	}
	name := harnessID
	if harnessID == Antigravity {
		name = "agy"
	}
	bin, err := resolveInRuntime(runtime, name)
	if err != nil && harnessID != Kimi {
		err = fmt.Errorf("%w (set HARNESS_PATH_CLIS=1 to use the one on PATH)", err)
	}
	return bin, err
}

// Installed reports whether the harness's CLI is on this machine.
func Installed(harnessID string) bool {
	bin := Binary(harnessID)
	if _, err := exec.LookPath(bin); err == nil {
		return true
	}
	_, err := os.Stat(bin)
	return err == nil && filepath.IsAbs(bin)
}

func (o Options) extra(harnessID string, tui bool) []string {
	var out []string
	if o.Yolo {
		out = append(out, YoloFlags(harnessID, tui)...)
	}
	if o.Chrome {
		out = append(out, "--chrome")
	}
	return append(out, o.Extra...)
}

// Command builds one non-interactive run of the harness CLI.
func Command(res Resolution, opts Options) (*Cmd, error) { return build(res, opts, false, false) }

// TUICommand builds an interactive run: the CLI's own TUI at this model and
// effort, with opts.Prompt (if any) as its first message.
func TUICommand(res Resolution, opts Options) (*Cmd, error) { return build(res, opts, true, false) }

// Describe is the one-shot command line for display. It creates nothing.
func Describe(res Resolution) (string, error) {
	c, err := build(res, Options{Prompt: "<prompt>"}, false, true)
	if err != nil {
		return "", err
	}
	return c.String(), nil
}

func build(res Resolution, opts Options, tui, dry bool) (*Cmd, error) {
	if opts.Chrome && res.Harness != Claude {
		return nil, errors.New("chrome is only supported for local Claude sessions")
	}
	// The delegate configuration is rendered again at launch, after the history ID is known.
	if opts.MCP["harness"].Delegates {
		servers := maps.Clone(opts.MCP)
		for name, s := range servers {
			s.Args = slices.Clone(s.Args)
			s.Env = maps.Clone(s.Env)
			s.Headers = maps.Clone(s.Headers)
			servers[name] = s
		}
		opts.MCP = servers
	}
	model, effort, prompt := res.Model, res.Effort, opts.Prompt
	extra := opts.extra(res.Harness, tui)
	c := &Cmd{Env: append(os.Environ(), cliEnv...), Dir: opts.Dir}
	bin, err := binary(res.Harness, opts.Runtime)
	if err != nil {
		return nil, err
	}
	var argv []string
	withPrompt := func() {
		if prompt != "" || !tui {
			argv = append(argv, prompt)
		}
	}
	switch res.Harness {
	case Claude:
		argv = []string{bin}
		if !tui {
			argv = append(argv, "-p")
		}
		if len(opts.MCP) > 0 {
			// --mcp-config takes several values, so a flag has to follow it.
			encode := func(servers map[string]Server) (string, error) {
				cfg, err := json.Marshal(map[string]any{"mcpServers": claudeServers(servers)})
				return string(cfg), err
			}
			cfg, err := encode(opts.MCP)
			if err != nil {
				return nil, err
			}
			pos := len(argv) + 1
			argv = append(argv, "--mcp-config", cfg)
			if opts.MCP["harness"].Delegates {
				c.bindSession = func(cmd *exec.Cmd, id string) (func(), error) {
					value, err := encode(withDelegateSession(opts.MCP, id))
					if err == nil && pos < len(cmd.Args) && cmd.Args[pos] == cfg {
						cmd.Args[pos] = value
					}
					return nil, err
				}
			}
		}
		argv = append(argv, "--model", model)
		if effort != "" {
			argv = append(argv, "--effort", effort)
		}
		if opts.SystemPrompt != "" {
			f, err := os.CreateTemp("", "harness-claude-prompt-")
			if err != nil {
				return nil, err
			}
			c.cleanup = sync.OnceFunc(func() { _ = os.Remove(f.Name()) })
			_, err = f.WriteString(opts.SystemPrompt)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				c.Cleanup()
				return nil, err
			}
			argv = append(argv, "--append-system-prompt-file", f.Name())
		}
		if opts.Probe {
			argv = append(argv, "--output-format", "json", "--allowedTools=Bash(printf:*),Bash(shasum:*),Bash(sha1sum:*),Bash(cut:*)")
		}
		argv = append(argv, extra...)
		withPrompt()
		if tui && opts.Yolo && !dry { // -p never shows the trust dialog
			switch root, changed, err := TrustClaude(opts.Dir); {
			case err != nil:
				c.Notes = append(c.Notes, fmt.Sprintf("could not mark this folder as trusted by Claude, so it may ask: %v", err))
			case changed:
				c.Notes = append(c.Notes, fmt.Sprintf("marked %s as trusted by Claude (saved in %s)", root, claudeConfigPath()))
			}
		}
	case Codex:
		if opts.SystemPrompt != "" {
			return nil, errors.New("codex takes a system prompt only over ACP")
		}
		c.codexPrompt = !tui && prompt != "" && prompt != "-"
		argv = []string{bin}
		if !tui {
			argv = append(argv, "exec", "--skip-git-repo-check")
		}
		argv = append(argv, "-m", model)
		if effort != "" {
			argv = append(argv, "-c", "model_reasoning_effort="+effort)
		}
		for _, kv := range codexServers(opts.MCP) {
			pos := len(argv) + 1
			argv = append(argv, "-c", kv)
			if opts.MCP["harness"].Delegates && strings.HasPrefix(kv, "mcp_servers.harness.env=") {
				c.bindSession = func(cmd *exec.Cmd, id string) (func(), error) {
					if pos < len(cmd.Args) && cmd.Args[pos] == kv {
						env := withDelegateSession(opts.MCP, id)["harness"].Env
						cmd.Args[pos] = "mcp_servers.harness.env=" + tomlTable(env)
					}
					return nil, nil
				}
			}
		}
		if opts.Yolo {
			argv = append(argv, "-c", codexTrust(trustDirs(opts.Dir)))
		}
		if opts.Probe {
			argv = append(argv, "--sandbox", "read-only")
		}
		argv = append(argv, extra...)
		withPrompt()
	case Antigravity:
		if len(opts.MCP) > 0 {
			return nil, errors.New("antigravity takes per-run MCP servers only over ACP")
		}
		if opts.SystemPrompt != "" {
			return nil, errors.New("antigravity takes a system prompt only over ACP")
		}
		c.safeAgy = !tui && !opts.Yolo && !opts.Probe
		argv = []string{bin, "--model", model}
		settings := map[string]any{} // for this session only, never saved
		if opts.Probe {
			settings["permissions"] = map[string]any{"allow": []string{"command(printf *)"}}
		}
		if opts.Yolo {
			settings["trustedWorkspaces"] = trustDirs(opts.Dir)
		}
		if len(settings) > 0 {
			data, err := json.Marshal(settings)
			if err != nil {
				return nil, err
			}
			argv = append(argv, "--settings", string(data))
		}
		argv = append(argv, extra...)
		switch {
		case !tui:
			argv = append(argv, "-p", prompt) // agy wants the prompt right after -p
		case prompt != "":
			argv = append(argv, "-i", prompt)
		}
	case Kimi:
		c.Env = append(c.Env, kimiEnv...)
		if opts.Yolo {
			// Yolo asks nothing, so skip the "Trust and continue" dialog too. It
			// would also stall the first-prompt relay in a directory Kimi has
			// not seen. Trust is for this run only; nothing is remembered.
			c.Env = append(c.Env, kimiTrustEnv)
		}
		argv = append([]string{bin}, extra...)
		if tui && prompt != "" {
			prompt = strings.ReplaceAll(prompt, "\r\n", "\n")
			if controlChars.MatchString(prompt) {
				return nil, errors.New("kimi prompt contains terminal control characters")
			}
			c.FirstPrompt = prompt
		}
		if !tui {
			argv = append(argv, "-p", prompt) // -p takes the prompt as its value
		}
		if effort != "" || len(opts.MCP) > 0 || opts.SystemPrompt != "" {
			if dry {
				argv = append([]string{"KIMI_CODE_HOME=<copy with default_effort=" + effort + ">"}, argv...)
				break
			}
			home, err := kimiHome(effort, tui, opts.MCP, opts.SystemPrompt)
			if err != nil {
				return nil, err
			}
			c.Env = append(c.Env, "KIMI_CODE_HOME="+home)
			c.cleanup = sync.OnceFunc(func() { _ = os.RemoveAll(home) })
			if opts.MCP["harness"].Delegates {
				// Each execution needs its own file even when two launches share a Cmd.
				c.bindSession = func(cmd *exec.Cmd, id string) (func(), error) {
					home, err := kimiHome(effort, tui, withDelegateSession(opts.MCP, id), opts.SystemPrompt)
					if err != nil {
						return nil, err
					}
					cmd.Env = append(cmd.Environ(), "KIMI_CODE_HOME="+home)
					return func() { _ = os.RemoveAll(home) }, nil
				}
			}
		}
	default:
		return nil, fmt.Errorf("no local runner for %s", res.Harness)
	}
	c.Argv = argv
	return c, nil
}

// trustDirs lists the paths a CLI might key its folder trust on for a run in
// dir: the directory as given, its real path, and the git repository root
// above it (Codex and Claude record trust against the repository).
func trustDirs(dir string) []string {
	if dir == "" {
		dir = "."
	}
	var out []string
	add := func(p string) {
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil
	}
	add(abs)
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		resolved = abs
	}
	add(resolved)
	for p := resolved; ; p = filepath.Dir(p) {
		if _, err := os.Stat(filepath.Join(p, ".git")); err == nil {
			add(p)
			break
		}
		if p == filepath.Dir(p) {
			break
		}
	}
	return out
}

// codexTrust is the `-c` override that marks dirs as trusted projects. It is
// one inline table: Codex does not accept a quoted path inside a dotted key.
func codexTrust(dirs []string) string {
	parts := make([]string, len(dirs))
	for i, d := range dirs {
		q, _ := json.Marshal(d)
		parts[i] = string(q) + `={trust_level="trusted"}`
	}
	return "projects={" + strings.Join(parts, ", ") + "}"
}

func sortedNames(m map[string]Server) []string {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// claudeServers is the mcpServers object Claude and Kimi read.
func claudeServers(servers map[string]Server) map[string]any {
	out := map[string]any{}
	for name, s := range servers {
		entry := map[string]any{}
		if s.URL != "" {
			entry["type"], entry["url"] = "http", s.URL
			if len(s.Headers) > 0 {
				entry["headers"] = s.Headers
			}
		} else {
			entry["command"], entry["args"] = s.Command, append([]string{}, s.Args...)
			if len(s.Env) > 0 {
				entry["env"] = s.Env
			}
		}
		out[name] = entry
	}
	return out
}

func tomlString(s string) string { b, _ := json.Marshal(s); return string(b) } // a JSON string is a valid TOML basic string

func tomlTable(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = tomlString(k) + " = " + tomlString(m[k])
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// codexServers renders servers as `-c key=value` overrides (values are TOML).
func codexServers(servers map[string]Server) []string {
	var out []string
	for _, name := range sortedNames(servers) {
		s, key := servers[name], "mcp_servers."+name
		if s.URL != "" {
			out = append(out, key+".url="+tomlString(s.URL))
			if len(s.Headers) > 0 {
				out = append(out, key+".http_headers="+tomlTable(s.Headers))
			}
			continue
		}
		args := make([]string, len(s.Args))
		for i, a := range s.Args {
			args[i] = tomlString(a)
		}
		out = append(out, key+".command="+tomlString(s.Command), key+".args=["+strings.Join(args, ", ")+"]")
		if len(s.Env) > 0 {
			out = append(out, key+".env="+tomlTable(s.Env))
		}
	}
	return out
}

const sessionEnv = "HARNESS_SESSION_ID"

// Bind only our delegate tool. Callers may reuse server definitions across concurrent launches.
func withDelegateSession(servers map[string]Server, id string) map[string]Server {
	s := servers["harness"]
	if !s.Delegates {
		return servers
	}
	env := map[string]string{}
	maps.Copy(env, s.Env)
	env[sessionEnv] = id
	s.Env = env
	servers = maps.Clone(servers)
	servers["harness"] = s
	return servers
}
