// harness runs any agent CLI (claude, codex, kimi, antigravity) at a shared
// tier ladder. It is a thin front end to the harness library.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/Stonelinks/harness"
	"github.com/Stonelinks/harness/acp"
	pb "github.com/Stonelinks/harness/harness/v1"
	"github.com/Stonelinks/harness/internal/cli"
	"github.com/Stonelinks/harness/internal/sshremote"
	"golang.org/x/term"
)

const usage = `harness - one command for every agent CLI, at one tier ladder (easy/medium/hard/max).

  harness --version                                print the installed version
  harness update [--check]                      fast-forward a clean main checkout and rebuild, or only check for an update
  harness history [query]                        search sessions by host, directory or text and select one to resume
  harness history --session <id>                 show delegation links, invocations, and the transcript as JSON
  harness resume [--safe] [--chrome] [--system-prompt-file <path>] <id>
                                                 reopen a native conversation on its original machine
  harness tiers [--refresh]                      registry revision, harness tiers and configured ACP agents
                                                 --refresh fetches the published registry through gh api
  harness resolve <harness> <tier|model>         model + effort + the local command line it maps to
  harness resolve <agent> <tier>                 show its ACP executable without launching it (tier ignored)
  harness [run] [--on <ssh-destination>] [--dir <path>] [--safe [--workspace-write [--read-only-dir <relative-path>]...]] [--tui] [--chrome] [--system-prompt-file <path>] [--title <text>] [harness] [tier|model] ["prompt"] [-- provider args]
                                                 run the native CLI locally or over SSH with the flags saved by remote setup.
                                                 Relative directories start at the current directory locally or the remote home.
                                                 harness: default a random installed one; tier: default hard;
                                                 a prompt needs run or a harness, tier or model before it;
                                                 no prompt (or --tui) opens the CLI's own TUI, a prompt runs it one-shot;
                                                 default runs bypass provider permission checks.
                                                 One-shot --safe keeps provider checks and a read-only checkout.
                                                 Only a private temporary directory is writable.
                                                 For authorized native edits, harness run --safe --workspace-write
                                                 adds the current directory or --dir for this turn. Verify the diff.
                                                 On Linux, repeat --read-only-dir for each existing subtree to protect
                                                 inside that checkout, including on a follow-up that requests writes.
                                                 Name codex explicitly for safe text-only prompts. Its local tools cannot
                                                 run in the file sandbox. Safe random picks exclude codex.
                                                 Unsupported modes fail before the provider runs. Interactive --safe
                                                 uses the provider's own checks and needs a terminal.
                                                 --chrome opts one local Claude invocation into Chrome; other providers and
                                                 remote runs or continuations reject it
                                                 --system-prompt-file appends a file's text to the agent's system prompt for
                                                 this invocation; codex and antigravity take it over ACP (a prompt, no TUI);
                                                 native runs on another machine reject it
                                                 Each run names its session on stderr
                                                 --title labels the new session in harness history; without it the title is
                                                 the provider's own, or drawn from the prompt. Continuations keep theirs
  harness [run] --continue <session> [--safe [--workspace-write [--read-only-dir <relative-path>]...]] [--chrome] [--system-prompt-file <path>] ["prompt"]
                                                 continue with the saved machine, provider, model, directory and permissions.
                                                 Repeat --safe --workspace-write when an isolated native follow-up needs edits.
                                                 Use a prompt for isolated sessions. Other native sessions can reopen a TUI.
                                                 Remote delegations continue over ACP and require a prompt.
  harness serve status                           the daemon delegations run through on this machine. Runs, resumes and
                                                 delegations start it, and replace one from another build once the turns
                                                 it is running finish
  harness serve stop [--force]                   stop it once its running delegations finish, or at once with --force
  harness serve [--listen host:port|unix:path]
                                                 serve in the foreground instead, on 127.0.0.1:4222 by default; commands
                                                 use it only when $HARNESS_GRPC_ADDR names it
  harness delegate [--on <ssh-destination>] [--dir <path>] [--safe] [--chrome] [--system-prompt-file <path>] [--title <text>] <harness> [tier|model] "prompt" [-- ssh flags]
                                                 --safe accepts new local read-only tasks. For remote safe work use run --safe --on.
                                                 A default delegation uses this machine's daemon to run a task and print
                                                 its reply. Default runs support nested delegation and, where configured,
                                                 recall from the memory of the calling machine. --on runs the agent on a
                                                 machine set up with "harness remote setup", in --dir there (default its
                                                 home), starting that machine's daemon if it is not running
  harness delegate --continue <session> [--chrome] [--system-prompt-file <path>] "prompt"
                                                 send another prompt to a delegated conversation, on the machine it ran on.
                                                 The delegate tool takes the same session. Safe delegations cannot continue.
  harness skill                                  print the guide to using harness well: when to delegate, verify and
                                                 continue, with these commands, the tier table and the tools. Each run
                                                 keeps it installed as the "harness" skill of every agent CLI
  harness mcp install                            save those tools in Antigravity's own configuration: its CLI takes
                                                 MCP servers for a single run only over ACP
  harness setup [--harness h,..] [--no-login]    make this machine ready to run the harnesses, as remote setup does there:
                                                 use the CLIs built with harness, install any the build lacks with its
                                                 vendor's installer, open the sign-in of each CLI that needs one, then run
                                                 harness check. Repeats only what is missing. --no-login stops after installing
  harness remote list                            every machine set up from here: its daemon, and each CLI's version and sign-in
  harness remote setup <ssh-destination> [--harness h,..] [--no-login] [--use-home] [-- ssh flags]
                                                 make another machine ready to run the harnesses: upload harness, install each
                                                 selected CLI once at the version pinned by this checkout, open the sign-in
                                                 of each CLI that needs one, then run harness check there. Downloads stop once
                                                 a version validates; --no-login stops after installing. --use-home prefers the
                                                 account's existing CLIs and logins, using its pins only for ones that are missing
  harness remote prune <ssh-destination> [-- ssh flags]
                                                 delete only provider CLI versions no remote build or client links to
  harness remote status <ssh-destination> [--harness h,..] [-- ssh flags]
                                                 the daemon, and each CLI's version and whether it is signed in there;
                                                 exit 1 on any gap
  harness remote forget <ssh-destination>        drop a machine from that list; the machine itself is not touched
  harness remote stop <ssh-destination> [--force] [-- ssh flags]
                                                 stop that machine's daemon once its running delegations finish, or at
                                                 once with --force
  harness check <agent>                          start its ACP command and initialize without sending a prompt
  harness check [--harness h,..] [--tier t,..]   one shell probe per unique (harness, model, effort); exit 0 all pass,
                                                 1 any fail, 3 only unverified (reply ok, model/effort not observed)
  harness check --forms [--harness h,..] [--tier t]
                                                 verify two native form choices per provider (tier default easy)
  harness check --tools --manifest <file> [--harness h,..] [--tier t]
                                                 each harness makes one read per MCP server in the manifest and lists the
                                                 skills it cannot load (tier default medium). The servers are offered to
                                                 that run only. Exit 1 on any gap.

Tiers: easy, medium, hard, max (old names haiku, sonnet, opus, fable work too). Harnesses: claude, codex, kimi, antigravity (alias: agy).
The registry is compiled in; $HARNESS_REGISTRY names a file to use instead, and tiers --refresh caches the published one.
$HARNESS_TIER_<HARNESS>_<TIER>="model [effort]" overrides one tier, e.g. HARNESS_TIER_CODEX_HARD="<model> high"; Kimi takes an effort alone.

Agents: $HARNESS_AGENTS names a JSON file, {"agents": [{"id": "name", "acp": ["command", "arg"]}]}, of other programs
that serve ACP on their standard streams, such as a bot. An agent takes a prompt wherever a harness does (run,
--continue, delegate) and ignores the tier. It has no TUI, and delegating to one needs the daemon started with
the same $HARNESS_AGENTS.

$HARNESS_MCP_MANIFEST names a trusted local JSON file of extra MCP servers. Use allow_read for listed
read tools and allow_action for a single grant on a trusted, target-checking server. Restricted turns
and Antigravity manifests need a prompt. See README.md.
$HARNESS_RUN_TIMEOUT=10m limits a native one-shot run or prompted continuation locally or over SSH.
Expiry returns status 124. Interactive sessions and ACP turns have no such limit.

Memory: turns are saved to, and recalled from, a Hindsight bank on this machine. $HARNESS_MEMORY_BANK names
another bank by URL, or is "off" for none. Runs, resumes and delegations wait up to 15s for
an unreachable bank, then refuse to start; $HARNESS_MEMORY_OPTIONAL=1 lets them start anyway.
$HARNESS_HISTORY=off skips history and memory and prints no session ID. History, resume,
--continue and native runs with --on refuse. Delegations pass it on to their agents.`

// sayf and sayln print progress and results; a failed write to the terminal
// is not worth acting on.
func sayf(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }
func sayln(w io.Writer, args ...any)               { _, _ = fmt.Fprintln(w, args...) }

// exit carries an exit code up to main.
type exit struct {
	code int
	msg  string
}

func (e *exit) Error() string { return e.msg }

func usageErr(format string, args ...any) error {
	return &exit{code: 2, msg: fmt.Sprintf(format, args...)}
}

func main() {
	err := run(os.Args[1:], os.Stdout, os.Stderr)
	var e *exit
	switch {
	case errors.As(err, &e):
		if e.msg != "" {
			fmt.Fprintln(os.Stderr, "harness:", e.msg)
		}
		os.Exit(e.code)
	case err != nil:
		fmt.Fprintln(os.Stderr, "harness:", err)
		os.Exit(2)
	}
}

// commands are the verbs run dispatches, for the unknown-command message.
var commands = []string{"run", "update", "history", "resume", "tiers", "resolve", "check", "serve", "delegate", "remote", "setup", "skill", "mcp", "help"}

const (
	updateUsage  = "usage: harness update [--check]"
	historyUsage = "usage: harness history [query]\n       harness history --session <id>"
	resumeUsage  = "usage: harness resume [--safe] [--chrome] [--system-prompt-file <path>] <id>"
	tiersUsage   = "usage: harness tiers [--refresh]"
	resolveUsage = "usage: harness resolve <harness> <tier|model>\n       harness resolve <agent> <tier>"
	skillUsage   = "usage: harness skill"
	mcpUsage     = "usage: harness mcp install\n       harness mcp [--safe] [--no-delegate]   (the stdio MCP server agent CLIs start)"
)

var commandUsage = map[string]string{
	"run": runUsage, "update": updateUsage, "history": historyUsage, "resume": resumeUsage,
	"tiers": tiersUsage, "resolve": resolveUsage, "check": checkUsage, "serve": serveUsage,
	"delegate": delegateUsage, "remote": remoteUsage, "setup": setupUsage, "skill": skillUsage, "mcp": mcpUsage,
}

func helpUsage(args []string) string {
	if len(args) == 0 {
		return ""
	}
	switch args[0] {
	case "-h", "--help", "help":
		return usage
	}
	command, rest := args[0], args[1:]
	if i := slices.Index(rest, "--"); i >= 0 {
		rest = rest[:i] // Remaining arguments belong to the provider or SSH.
	}
	if !slices.Contains(rest, "-h") && !slices.Contains(rest, "--help") {
		return ""
	}
	text := commandUsage[command]
	if strings.HasPrefix(rest[0], "-") || (command != "remote" && command != "serve" && command != "mcp") {
		return text
	}
	// Nested commands each have one synopsis in their parent's usage.
	prefix := "harness " + command + " " + rest[0]
	for line := range strings.Lines(text) {
		line = strings.TrimPrefix(strings.TrimSpace(line), "usage: ")
		if line == prefix || strings.HasPrefix(line, prefix+" ") {
			return "usage: " + line
		}
	}
	return "" // Let the command reject an unknown verb.
}

func run(args []string, stdout, stderr io.Writer) error {
	if help := helpUsage(args); help != "" {
		_, err := fmt.Fprintln(stdout, help)
		return err
	}
	if stderr == os.Stderr && term.IsTerminal(int(os.Stderr.Fd())) {
		notifyUpdate(args, stderr)
	}
	if len(args) > 0 {
		switch args[0] {
		case "_native":
			return cmdNative(args[1:], stdout, stderr)
		case "_acp":
			return cmdACP(args[1:], os.Stdin, stdout)
		case "update":
			return cmdUpdate(args[1:], stdout, stderr)
		case "--version":
			version := "(devel)"
			if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
				version = info.Main.Version
			}
			_, err := fmt.Fprintln(stdout, version)
			return err
		case "history":
			return cmdHistory(args[1:], stdout)
		case "resume":
			f, err := parseResume(args[1:])
			if err != nil {
				return err
			}
			return continueSession(f.rest[0], "", f, false, stdout, stderr)
		case "tiers":
			return cmdTiers(args[1:], stdout)
		case "resolve":
			return cmdResolve(args[1:], stdout)
		case "check":
			return cmdCheck(args[1:], stdout, stderr)
		case "serve":
			return cmdServe(args[1:], stdout, stderr)
		case "delegate":
			return cmdDelegate(args[1:], stdout, stderr)
		case "remote":
			return cmdRemote(args[1:], stderr)
		case "setup":
			return cmdSetup(args[1:], stderr)
		case "skill":
			if len(args) != 1 {
				return usageErr(skillUsage)
			}
			return cmdSkill(stdout)
		case "mcp":
			if len(args) == 2 && args[1] == "install" {
				return installMCP(stderr)
			}
			if _, pos, err := parseArgs(args[1:], []string{"--safe", "--no-delegate"}, nil); err != nil || len(pos) != 0 {
				return usageErr(mcpUsage)
			}
			return cmdMCP(args[1:], os.Stdin, stdout)
		case "run":
			return cmdRun(args[1:], true, stdout, stderr)
		}
	}
	// Anything else is a run: `harness` alone opens a random harness's TUI at hard.
	return cmdRun(args, false, stdout, stderr)
}

func cmdTiers(args []string, stdout io.Writer) error {
	var reg *harness.Registry
	var src harness.Source
	flags, pos, err := parseArgs(args, []string{"--refresh"}, nil)
	if err != nil || len(pos) != 0 {
		return usageErr(tiersUsage)
	}
	if _, ok := flags["--refresh"]; ok {
		reg, src, err = harness.Refresh(context.Background(), harness.LoadOptions{})
	} else {
		reg, src, err = harness.Load(harness.LoadOptions{})
	}
	if err != nil {
		return err
	}
	table, err := tierTable(reg)
	if err != nil {
		return err
	}
	sayln(stdout, src)
	sayf(stdout, "%s", table)
	if len(reg.Agents) > 0 {
		sayln(stdout, "\nConfigured agents")
		for _, agent := range reg.Agents {
			sayf(stdout, "%q  %s\n", agent.ID, agentCommand(agent.ACP))
		}
	}
	return nil
}

// Paths and arguments can contain private configuration.
func agentCommand(argv []string) string {
	return fmt.Sprintf("ACP %q (tier ignored, %d arguments hidden)", filepath.Base(argv[0]), len(argv)-1)
}

// tierTable is every harness's model and effort at each tier, one row each.
func tierTable(reg *harness.Registry) (string, error) {
	rows := [][]string{append([]string{"harness"}, harness.Tiers...)}
	for _, h := range reg.Harnesses {
		name := h.ID
		if !harness.Installed(h.ID) {
			name += " (not installed)"
		}
		row := []string{name}
		for _, t := range harness.Tiers {
			res, err := reg.Resolve(h.ID, t)
			if err != nil {
				return "", err
			}
			model := res.Model
			if model == "" {
				model, _, _ = strings.Cut(h.FixedModel, " (")
			}
			cell := strings.TrimSpace(model + " " + res.Effort)
			if alias := h.Tiers[t].AliasOf; alias != "" {
				cell += " (=" + alias + ")"
			}
			if res.Override != "" {
				cell += " (override)"
			}
			row = append(row, cell)
		}
		rows = append(rows, row)
	}
	widths := make([]int, len(rows[0]))
	for _, r := range rows {
		for i, c := range r {
			widths[i] = max(widths[i], len(c))
		}
	}
	var table strings.Builder
	for _, r := range rows {
		var line strings.Builder
		for i, c := range r {
			if i > 0 {
				line.WriteString("  ")
			}
			fmt.Fprintf(&line, "%-*s", widths[i], c)
		}
		table.WriteString(strings.TrimRight(line.String(), " ") + "\n")
	}
	return table.String(), nil
}

func cmdResolve(args []string, stdout io.Writer) error {
	if len(args) != 2 {
		return usageErr(resolveUsage)
	}
	reg, src, err := harness.Load(harness.LoadOptions{})
	if err != nil {
		return err
	}
	res, err := reg.Resolve(args[0], args[1])
	if err != nil {
		return err
	}
	var command string
	if agent := reg.Agent(res.Harness); agent != nil {
		command = agentCommand(agent.ACP)
	} else {
		command, err = harness.Describe(res)
		if err != nil {
			return err
		}
	}
	orNull := func(s string) *string {
		if s == "" {
			return nil
		}
		return &s
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", " ")
	enc.SetEscapeHTML(false) // the command shows <prompt>
	return enc.Encode(struct {
		Harness  string  `json:"harness"`
		Tier     *string `json:"tier"`
		Model    *string `json:"model"`
		Effort   *string `json:"effort"`
		Command  string  `json:"command"`
		Registry *string `json:"registry"`
		Source   string  `json:"source"`
		Override *string `json:"override"`
	}{res.Harness, orNull(res.Tier), orNull(res.Model), orNull(res.Effort), command, orNull(src.Revision), src.Origin, orNull(res.Override)})
}

// execFlags are the options shared by run, delegate and resume, parsed in one
// pass with positionals and trailing "--" arguments left for each verb.
type execFlags struct {
	on             string
	dir            string
	continueID     string
	title          string
	yolo           bool
	workspaceWrite bool
	readOnlyDirs   []string
	tui            bool
	chrome         bool
	// systemPrompt is the text of --system-prompt-file, read at parse time.
	systemPrompt string
	rest         []string
	extra        []string
	hasExtra     bool
}

// runTarget is the positional [harness] [tier|model] [prompt] of a run or delegation.
type runTarget struct {
	harness string // empty: pick one
	pin     string // tier or model; default hard
	prompt  string
}

const runUsage = `usage: harness [run] [--on <ssh-destination>] [--dir <path>] [--safe [--workspace-write [--read-only-dir <relative-path>]...]] [--tui] [--chrome] [--system-prompt-file <path>] [--title <text>] [harness] [tier|model] ["prompt"] [-- extra CLI args]
       harness [run] --continue <session> [--safe [--workspace-write [--read-only-dir <relative-path>]...]] [--chrome] [--system-prompt-file <path>] ["prompt"]`

func parseExecFlags(args []string) (execFlags, error) {
	out := execFlags{yolo: true}
	var promptFile string
	values := map[string]*string{"--on": &out.on, "--dir": &out.dir, "--continue": &out.continueID, "--title": &out.title, "--system-prompt-file": &promptFile}
	seenYolo := false
	for len(args) > 0 {
		a := args[0]
		args = args[1:]
		if a == "--" {
			out.hasExtra = true
			out.extra = args
			break
		}
		if dst := values[a]; dst != nil {
			if *dst != "" || len(args) == 0 || args[0] == "" || strings.HasPrefix(args[0], "-") {
				return out, usageErr("%s needs one value", a)
			}
			*dst = args[0]
			args = args[1:]
			continue
		}
		switch a {
		case "--safe":
			out.yolo = false
		case "--workspace-write":
			out.workspaceWrite = true
		case "--read-only-dir":
			if len(args) == 0 || !filepath.IsLocal(args[0]) || args[0] == "." || filepath.Clean(args[0]) != args[0] || strings.HasPrefix(args[0], "-") || strings.ContainsAny(args[0], "\r\n\x00") {
				return out, usageErr("--read-only-dir needs a clean relative directory under the workspace")
			}
			out.readOnlyDirs = append(out.readOnlyDirs, args[0])
			args = args[1:]
		case "--yolo":
			seenYolo = true
		case "--tui":
			out.tui = true
		case "--chrome":
			out.chrome = true
		default:
			if strings.HasPrefix(a, "--") && !strings.ContainsAny(a, " \t\n") {
				return out, usageErr("unknown flag %s", a)
			}
			out.rest = append(out.rest, a)
		}
	}
	if out.on != "" {
		if err := sshremote.Validate(out.on); err != nil {
			return out, usageErr("%v", err)
		}
	}
	if len(out.readOnlyDirs) > 0 && !out.workspaceWrite {
		return out, usageErr("--read-only-dir requires --safe --workspace-write")
	}
	if out.workspaceWrite && out.yolo {
		return out, usageErr("--workspace-write requires --safe")
	}
	if !out.yolo && seenYolo {
		return out, usageErr("--safe and --yolo cannot be used together")
	}
	if out.title != "" {
		title, err := cli.CleanTitle(out.title)
		if err != nil {
			return out, usageErr("--title: %v", err)
		}
		if strings.HasPrefix(title, "-") { // a remote helper parses it again
			return out, usageErr("--title needs one value")
		}
		out.title = title
	}
	if promptFile != "" {
		data, err := os.ReadFile(promptFile) //nolint:gosec // the caller names the file
		switch {
		case err != nil:
			return out, fmt.Errorf("--system-prompt-file: %w", err)
		case strings.TrimSpace(string(data)) == "":
			return out, usageErr("--system-prompt-file %s is empty", promptFile)
		case !utf8.Valid(data): // a proto string field refuses invalid UTF-8
			return out, usageErr("--system-prompt-file %s is not UTF-8 text", promptFile)
		}
		out.systemPrompt = string(data)
	}
	return out, nil
}

// parsePositionals reads [harness] [tier|model] [prompt], each optional. A
// model id with no harness names its harness.
func parsePositionals(reg *harness.Registry, rest []string) (runTarget, error) {
	var out runTarget
	if len(rest) > 0 && (slices.Contains(reg.IDs(), harness.CanonicalID(rest[0])) || reg.Agent(rest[0]) != nil) {
		out.harness, rest = harness.CanonicalID(rest[0]), rest[1:]
	}
	if len(rest) > 0 {
		if _, ok := harness.CanonicalTier(rest[0]); ok {
			out.pin, rest = rest[0], rest[1:]
		} else {
			for _, h := range reg.Harnesses {
				if (out.harness == "" || h.ID == out.harness) && h.HasModel(rest[0]) {
					out.harness, out.pin, rest = h.ID, rest[0], rest[1:]
					break
				}
			}
		}
	}
	if len(rest) > 1 {
		return out, usageErr(runUsage)
	}
	if len(rest) == 1 {
		out.prompt = rest[0]
	}
	if out.pin == "" {
		out.pin = "hard"
	}
	return out, nil
}

func parseResume(args []string) (execFlags, error) {
	f, err := parseExecFlags(args)
	if err != nil {
		return f, err
	}
	if f.on != "" || f.dir != "" || f.continueID != "" || f.title != "" || f.tui || f.workspaceWrite || f.hasExtra || len(f.rest) != 1 || f.rest[0] == "" {
		return f, usageErr(resumeUsage)
	}
	return f, nil
}

func resolveLocalDir(dir string) (string, error) {
	if dir == "" {
		return "", nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", dir)
	}
	return abs, nil
}

// cmdRun runs a harness. Without the run keyword (explicit false), a lone
// positional that is no harness, tier or model is a mistyped command, not a prompt.
func cmdRun(args []string, explicit bool, stdout, stderr io.Writer) error {
	f, err := parseExecFlags(args)
	if err != nil {
		return err
	}
	if !explicit && f.continueID == "" && len(f.rest) == 1 {
		reg, _, err := harness.Load(harness.LoadOptions{})
		if err != nil {
			return err
		}
		if t, err := parsePositionals(reg, f.rest); err == nil && t.prompt != "" {
			return usageErr("unknown command %q: a prompt needs run or a harness first, e.g. harness run %q\n"+
				"commands: %s\nharnesses: %s\ntiers: %s\nharness --help for more",
				t.prompt, t.prompt, strings.Join(commands, ", "), strings.Join(reg.IDs(), ", "), strings.Join(harness.Tiers, ", "))
		}
	}
	if f.chrome && f.on != "" {
		return usageErr("chrome is only supported for local Claude sessions")
	}
	if f.systemPrompt != "" && f.on != "" {
		return usageErr("--system-prompt-file does not reach a native run on another machine: use harness delegate --on %s", f.on)
	}
	if f.continueID != "" {
		if f.on != "" || f.dir != "" || f.title != "" || f.hasExtra || len(f.rest) > 1 {
			return usageErr(runUsage)
		}
		prompt := ""
		if len(f.rest) == 1 {
			prompt = f.rest[0]
		}
		if f.tui && prompt != "" {
			return usageErr(runUsage)
		}
		if f.workspaceWrite && prompt == "" {
			return usageErr("--workspace-write needs a one-shot prompt")
		}
		return continueSession(f.continueID, prompt, f, false, stdout, stderr)
	}
	if f.on != "" {
		if os.Getenv(cli.ProjectManifestEnv) != "" {
			return usageErr("project manifests are local only")
		}
		return runRemote(f, stdout, stderr)
	}
	return runHere(f, "", "", stdout, stderr)
}

func runHere(f execFlags, id, path string, stdout, stderr io.Writer) error {
	dir, err := resolveLocalDir(f.dir)
	if err != nil {
		return err
	}
	reg, _, err := harness.Load(harness.LoadOptions{})
	if err != nil {
		return err
	}
	t, err := parsePositionals(reg, f.rest)
	if err != nil {
		return err
	}
	tui := f.tui || t.prompt == ""
	if dir == "" && f.scope(tui) == cli.ReadOnly {
		// os.Getwd can return a symlink from PWD, such as /tmp on macOS.
		dir, err = syscall.Getwd()
		if err != nil {
			return os.NewSyscallError("getwd", err)
		}
	}
	if id != "" && tui != term.IsTerminal(int(os.Stdin.Fd())) {
		return usageErr("remote provider selection disagrees with SSH terminal mode")
	}
	random := t.harness == ""
	if random {
		installed := reg.InstalledIDs()
		ready := f.eligible(installed, tui)
		if len(ready) == 0 && len(installed) > 0 {
			return usageErr("no installed provider supports this safe file task. Name codex explicitly for a text-only --safe prompt")
		}
		if t.harness, err = (harness.RandomPicker{}).Pick(ready); err != nil {
			return err
		}
	}
	res, err := reg.Resolve(t.harness, t.pin)
	if err != nil {
		return err
	}
	if f.chrome && res.Harness != harness.Claude {
		return usageErr("chrome is only supported for local Claude sessions")
	}
	m, err := cli.ProjectManifest()
	if err != nil {
		return err
	}
	if len(m.Servers) > 0 && id != "" {
		return usageErr("project manifests are local only")
	}
	if m.NeedsACP(res.Harness) && (tui || f.hasExtra) {
		return usageErr("this manifest requires an ACP prompt without native CLI arguments")
	}
	promptACP := f.systemPrompt != "" && acpOnlyPrompt(res.Harness)
	if promptACP && (tui || f.hasExtra) {
		return usageErr("%s takes --system-prompt-file only over ACP: give it a prompt and no provider arguments", res.Harness)
	}
	if err := f.scope(tui).CheckProvider(res.Harness); err != nil {
		return usageErr("%v", err)
	}
	if err := f.validateScope(tui, reg.Agent(res.Harness) != nil, !m.SafeTools(), promptACP || m.NeedsACP(res.Harness), t.prompt); err != nil {
		return err
	}
	if err := prepare(context.Background()); err != nil {
		return err
	}
	if f.yolo || tui {
		ensureDaemon(stderr)
	}
	f.reportScope(stderr, res.Harness, random, tui)
	if reg.Agent(res.Harness) != nil || m.NeedsACP(res.Harness) || promptACP {
		if tui {
			return usageErr("%s is an agent with no TUI: give it a prompt", res.Harness)
		}
		return agentTurn(m, nil, res, dir, t.prompt, f.yolo, f.chrome, f.systemPrompt, f.title, stdout, stderr)
	}
	note := fmt.Sprintf("harness: %s %s -> ", res.Harness, t.pin)
	if res.Model == "" {
		note += "(fixed model)"
	} else {
		note += res.Model
	}
	if res.Effort != "" {
		note += " effort " + res.Effort
	}
	if tui {
		note += " (tui)"
	}
	if f.yolo {
		note += " (yolo)"
	}
	sayln(stderr, note)

	opts := harness.Options{Dir: dir, Prompt: t.prompt, Extra: f.extra, Yolo: f.yolo, Chrome: f.chrome, SystemPrompt: f.systemPrompt}
	if res.Harness != harness.Antigravity { // agy takes per-run MCP servers only over ACP
		if !f.yolo && !tui {
			opts.MCP = cli.ReadTools()
		} else {
			opts.MCP = m.Tools(f.yolo)
		}
	} else if !recallInstalled() {
		sayln(stderr, "harness: antigravity has no harness tools here; run: harness mcp install")
	}
	build := cli.Command
	if tui {
		build = cli.TUICommand
	}
	c, err := build(res, opts)
	if err == nil {
		if err = c.SetScope(f.scope(tui), f.readOnlyDirs...); err == nil {
			err = c.SetTitle(f.title)
		}
		if err != nil {
			c.Cleanup()
		}
	}
	if err != nil {
		return err
	}
	for _, note := range c.Notes {
		sayln(stderr, "harness:", note)
	}
	var code int
	if id != "" {
		code, err = cli.RunNativeCallback(c, tui, id, path)
	} else {
		code, err = cli.Run(c, tui)
		saySession(stderr, c.SessionID())
	}
	if err != nil {
		return err
	}
	if code != 0 {
		return &exit{code: code}
	}
	return nil
}

// acpOnlyPrompt reports a provider whose CLI takes a system prompt only over ACP.
func acpOnlyPrompt(provider string) bool {
	return provider == harness.Codex || provider == harness.Antigravity
}

// agentTurn prints one ACP turn, new or continued.
func agentTurn(m cli.Manifest, session *pb.Session, res harness.Resolution, dir, prompt string, yolo, chrome bool, systemPrompt, title string, stdout, stderr io.Writer) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	id, _, err := m.AgentTurn(ctx, session, res, cmp.Or(dir, "."), prompt, yolo, chrome, systemPrompt, title, func(u *pb.Update) {
		if u.Append != nil {
			sayf(stdout, "%s", u.Append.Body)
		}
	})
	sayln(stdout)
	saySession(stderr, id)
	if err != nil {
		return &exit{code: 1, msg: err.Error()}
	}
	return nil
}

const checkUsage = `usage: harness check [--harness h,..] [--tier t,..]
       harness check <agent>
       harness check --forms [--harness h,..] [--tier t]
       harness check --tools --manifest <file> [--harness h,..] [--tier t]`

func cmdCheck(args []string, stdout, stderr io.Writer) error {
	flags, pos, err := parseArgs(args, []string{"--tools", "--forms"}, []string{"--harness", "--tier", "--manifest"})
	if err != nil {
		return err
	}
	_, tools := flags["--tools"]
	_, forms := flags["--forms"]
	if tools && forms {
		return usageErr(checkUsage)
	}
	_, manifest := flags["--manifest"]
	if tools && !manifest {
		return usageErr("check --tools needs --manifest <file>: a JSON file naming the MCP servers (and skills) every harness should reach")
	}
	if len(pos) > 1 || (len(pos) == 1 && len(flags) != 0) || manifest != tools {
		return usageErr(checkUsage)
	}
	onlyH, err := listValue(flags, "--harness")
	if err != nil {
		return err
	}
	for i, h := range onlyH {
		onlyH[i] = harness.CanonicalID(h)
	}
	onlyT, err := listValue(flags, "--tier")
	if err != nil {
		return err
	}
	if forms {
		if len(onlyT) > 1 {
			return usageErr("check --forms takes one tier")
		}
		if len(onlyT) == 0 {
			onlyT = []string{"easy"}
		}
	}
	if tools && len(onlyT) > 1 {
		return usageErr("check --tools takes one tier")
	}
	for i, t := range onlyT {
		tier, ok := harness.CanonicalTier(t)
		if !ok {
			return usageErr("%q is not a tier (%s)", t, strings.Join(harness.Tiers, ", "))
		}
		onlyT[i] = tier
	}
	reg, src, err := harness.Load(harness.LoadOptions{})
	if err != nil {
		return err
	}
	if len(pos) == 1 {
		agent := reg.Agent(pos[0])
		if agent == nil {
			return usageErr("unknown agent %q, see harness tiers", pos[0])
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := checkAgent(ctx, agent); err != nil {
			return &exit{code: 1, msg: fmt.Sprintf("%q: %v", agent.ID, err)}
		}
		sayf(stdout, "PASS\t%q\tACP initialize\n", agent.ID)
		return nil
	}
	for _, h := range onlyH {
		if _, err := reg.Harness(h); err != nil {
			return err
		}
	}
	if tools {
		return cmdCheckTools(flags["--manifest"], reg, src, onlyH, onlyT, stdout, stderr)
	}

	sayln(stdout, src)
	// One probe per distinct (harness, model, effort); tiers that share one are listed together.
	type cell struct {
		res   harness.Resolution
		tiers []string
	}
	var cells []*cell
	for _, h := range reg.Harnesses {
		if onlyH != nil && !slices.Contains(onlyH, h.ID) {
			continue
		}
		for _, t := range harness.Tiers {
			if onlyT != nil && !slices.Contains(onlyT, t) {
				continue
			}
			res, err := reg.Resolve(h.ID, t)
			if err != nil {
				return err
			}
			i := slices.IndexFunc(cells, func(c *cell) bool {
				return c.res.Harness == res.Harness && c.res.Model == res.Model && c.res.Effort == res.Effort
			})
			if i < 0 {
				cells = append(cells, &cell{res: res})
				i = len(cells) - 1
			}
			cells[i].tiers = append(cells[i].tiers, t)
		}
	}
	dash := func(s string) string {
		if s == "" {
			return "-"
		}
		return s
	}
	worst := 0
	for _, c := range cells {
		label := fmt.Sprintf("%s\t%s\t%s\t[%s]", c.res.Harness, dash(c.res.Model), dash(c.res.Effort), strings.Join(c.tiers, ","))
		if !harness.Installed(c.res.Harness) {
			sayf(stdout, "SKIP\t%s\t%s not installed\n", label, harness.Binary(c.res.Harness))
			continue
		}
		if forms {
			r := cli.ProbeForms(context.Background(), c.res)
			sayf(stdout, "%s\t%s\t%.0fs\t%s\n", r.Status, label, r.Duration.Seconds(), r.Detail)
			if r.Status != cli.Pass {
				worst = 4
			}
			continue
		}
		r := cli.Probe(context.Background(), c.res)
		models := strings.Join(slices.DeleteFunc(slices.Clone(r.Observed.Models), func(m string) bool { return m == "" }), ",")
		if models == "" {
			models = "?"
		}
		line := fmt.Sprintf("%s\t%s\t%.0fs\tmodel=%s effort=%s\t%s", r.Status, label, r.Duration.Seconds(), models, dash(r.Observed.Effort), r.Detail)
		sayln(stdout, strings.TrimRight(line, "\t "))
		switch r.Status {
		case cli.Fail:
			worst = max(worst, 4)
		case cli.Unverified:
			worst = max(worst, 3)
		}
	}
	switch worst {
	case 4:
		return &exit{code: 1}
	case 3:
		return &exit{code: 3}
	}
	return nil
}

func checkAgent(ctx context.Context, agent *harness.Agent) error {
	rw, err := (harness.Local{Argv: agent.ACP}).Connect(ctx, agent.ID)
	if err != nil {
		return errors.New("could not start ACP command")
	}
	conn := acp.NewConn(rw)
	var reader sync.WaitGroup
	reader.Go(func() { _ = conn.Serve(rw, 0, nil, nil) })
	raw, err := conn.Initialize(ctx, "harness", nil)
	closeErr := rw.Close()
	reader.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return errors.New("ACP initialize failed")
	}
	var result struct {
		ProtocolVersion int `json:"protocolVersion"`
	}
	if json.Unmarshal(raw, &result) != nil || result.ProtocolVersion != 1 {
		return errors.New("expected ACP protocol version 1")
	}
	if closeErr != nil {
		return errors.New("could not stop ACP command")
	}
	return nil
}

func cmdCheckTools(manifestPath string, reg *harness.Registry, src harness.Source, onlyH, onlyT []string, stdout, stderr io.Writer) error {
	tier := "medium"
	if len(onlyT) > 0 {
		tier = onlyT[0]
	}
	manifest, err := cli.LoadManifest(manifestPath)
	if err != nil {
		return err
	}
	type row struct {
		id     string
		result cli.ToolsResult
		err    error
	}
	var rows []row
	bad := false
	for _, h := range reg.Harnesses {
		if (onlyH != nil && !slices.Contains(onlyH, h.ID)) || !harness.Installed(h.ID) {
			continue
		}
		res, err := reg.Resolve(h.ID, tier)
		if err != nil {
			return err
		}
		model := res.Model
		if model == "" {
			model = "fixed model"
		}
		sayf(stderr, "== %s %s (%s) ...\n", h.ID, tier, model)
		result, err := cli.ToolsCheck(context.Background(), reg, h.ID, tier, manifest, cli.ToolsOptions{})
		bad = bad || err != nil || !result.OK()
		rows = append(rows, row{h.ID, result, err})
	}
	sayf(stdout, "%s tier %s\n", src, tier)
	for _, r := range rows {
		sayf(stdout, "\n%s (%.0fs)\n", r.id, r.result.Duration.Seconds())
		if r.err != nil {
			sayf(stdout, "  %-22s FAIL %v\n", "(run)", r.err)
			continue
		}
		for _, c := range r.result.Cells {
			status := "ok"
			if !c.OK {
				status = "FAIL"
			}
			sayf(stdout, "  %-22s %s %s\n", c.Server, status, c.Detail)
		}
		if r.result.SkillsMissing != "" {
			sayf(stdout, "  %-22s %s\n", "skills-missing", r.result.SkillsMissing)
		}
	}
	if len(rows) == 0 {
		return &exit{code: 1, msg: "no matching harness CLI is installed here"}
	}
	if bad {
		return &exit{code: 1}
	}
	return nil
}
