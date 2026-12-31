package main

import (
	"io"
	"os"
	"slices"
	"strings"

	"github.com/Stonelinks/harness"
	"github.com/Stonelinks/harness/internal/cli"
	"golang.org/x/term"
)

// Older helpers reject the versioned flag rather than accepting --safe with only provider defaults.
func parseHelperFlags(args []string) (execFlags, error) {
	for i, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "--safe-files-v1" {
			args[i] = "--safe"
		}
	}
	return parseExecFlags(args)
}

func (f execFlags) scope(tui bool) cli.Scope {
	switch {
	case f.workspaceWrite:
		return cli.Workspace
	case !f.yolo && !tui:
		return cli.ReadOnly
	default:
		return cli.Unscoped
	}
}

func (f execFlags) validateScope(tui, custom, manifest, acp bool, prompt string) error {
	switch {
	case f.yolo:
		return nil
	case strings.HasPrefix(prompt, "-") && prompt != "-":
		return usageErr("a --safe prompt cannot start with a provider flag")
	case tui && f.hasExtra:
		return usageErr("--safe does not accept extra provider arguments")
	case tui && f.workspaceWrite:
		return usageErr("--workspace-write needs a one-shot prompt")
	case tui && !term.IsTerminal(int(os.Stdin.Fd())):
		return usageErr("--safe interactive mode needs a terminal, or supply a one-shot prompt")
	case tui:
		return nil
	case f.chrome || f.hasExtra || custom || manifest:
		return usageErr("unattended --safe requires a built-in provider, no --chrome or extra arguments, and only verified read-only stdio tools")
	case acp && f.workspaceWrite:
		return usageErr("--workspace-write needs a native one-shot prompt")
	}
	return nil
}

// Exclude Codex when local tools may be needed. A named text task still works.
func (f execFlags) eligible(ids []string, tui bool) []string {
	if f.yolo || tui {
		return ids
	}
	return slices.DeleteFunc(ids, func(id string) bool {
		return id == harness.Codex || (f.workspaceWrite && f.systemPrompt != "" && acpOnlyPrompt(id))
	})
}

func (f execFlags) reportScope(stderr io.Writer, provider string, random, tui bool) {
	if f.yolo {
		return
	}
	if tui {
		sayln(stderr, "harness: interactive --safe uses the provider's permission checks. The unattended file sandbox does not apply.")
		return
	}
	pick := provider
	if random {
		pick += " at random"
	}
	switch {
	case f.workspaceWrite:
		reason := "Provider checks may deny actions."
		if provider == harness.Claude || provider == harness.Antigravity {
			reason = "Edits and commands that need approval will be refused unattended."
		}
		sayf(stderr, "harness: warning: --safe picked %s. Writes limited to the workspace and private temporary directory. %s Check the diff even on exit 0.\n", pick, reason)
	case provider == harness.Codex:
		sayln(stderr, "harness: warning: --safe picked codex. Text-only tasks are supported. Codex file tools cannot run in the unattended sandbox.")
	default:
		sayf(stderr, "harness: warning: --safe picked %s. Checkout is read-only. Only private temporary files are writable. For edits use run --safe --workspace-write.\n", pick)
	}
}
