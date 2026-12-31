package main

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"strings"

	"github.com/Stonelinks/harness"
	"github.com/Stonelinks/harness/internal/cli"
)

// guidePatterns is the only hand-written part of the guide: when and why.
// Syntax comes from the usage text, the registry and the tool list.
//
//go:embed guide.md
var guidePatterns string

// Antigravity rejects a skill whose description passes 200 characters.
const guideDescription = "Delegate work to other coding agents (claude, codex, kimi, antigravity), get a second opinion from a different model, pick a cheaper or stronger tier, continue a session, or run on a remote machine."

// mcpInstructions reaches every agent given the harness MCP server.
const mcpInstructions = "harness runs other coding agents for you: claude, codex, kimi and antigravity, each at an easy, medium, hard or max tier, on this machine or a remote one. " +
	"Delegate self-contained work and have another agent verify the result. The default bypasses permission prompts. For unattended read-only work use harness run --safe. For authorized edits use harness run --safe --workspace-write with the intended --dir. Check the diff and respect provider denials. Safe local delegations are fresh read-only tasks. " +
	"recall searches the memory every agent on this machine shares; use it before work that may have history. " +
	"Call the guide tool once, before your first delegation, for the patterns, the tier table and every command."

// guide is the harness skill: SKILL.md for the agent CLIs, the reply of the
// guide tool, and what `harness skill` prints.
func guide() (string, error) {
	reg, _, err := harness.Load(harness.LoadOptions{})
	if err != nil {
		return "", err
	}
	tiers, err := tierTable(reg)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "---\nname: harness\ndescription: %s\n---\n%s\n\n# harness\n\n", guideDescription, cli.SkillMarker)
	b.WriteString(strings.TrimSpace(guidePatterns))
	fmt.Fprintf(&b, "\n\n## Commands\n\n```text\n%s\n```\n\n## Tiers\n\n```text\n%s```\n\n## Tools\n\n", usage, tiers)
	b.WriteString("The available tools depend on the launch policy and the configured memory bank. From a shell, use the commands above.\n\n")
	for _, tool := range mcpTools(true) {
		fmt.Fprintf(&b, "- `%s`: %s\n", tool["name"], tool["description"])
	}
	return b.String(), nil
}

// prepare runs before anything that starts an agent: the skill each CLI loads
// is brought up to date, and the memory the run saves to must answer.
func prepare(ctx context.Context) error {
	syncSkill()
	return cli.RequireMemory(ctx)
}

func syncSkill() {
	if text, err := guide(); err == nil {
		cli.SyncSkill(text)
	}
}

func cmdSkill(stdout io.Writer) error {
	text, err := guide()
	if err != nil {
		return err
	}
	sayf(stdout, "%s", text)
	return nil
}
