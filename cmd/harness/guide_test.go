package main

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Stonelinks/harness"
	"github.com/Stonelinks/harness/internal/cli"
)

func TestGuide(t *testing.T) {
	text, err := guide()
	if err != nil {
		t.Fatal(err)
	}
	// Syntax is quoted from its one source, never retyped.
	if !strings.HasPrefix(text, "---\nname: harness\ndescription: "+guideDescription+"\n---\n"+cli.SkillMarker+"\n") || !strings.Contains(text, usage) {
		t.Fatalf("guide header or commands:\n%.400s", text)
	}
	if len(guideDescription) > 200 || len(mcpInstructions) > 1000 {
		t.Errorf("description is %d characters (Antigravity allows 200), instructions %d (clients cut long ones)", len(guideDescription), len(mcpInstructions))
	}
	var tools []string
	for _, tool := range mcpTools(true) {
		name := tool["name"].(string)
		tools = append(tools, name)
		if !strings.Contains(text, "- `"+name+"`: "+tool["description"].(string)) {
			t.Errorf("guide lacks the %s tool", name)
		}
	}
	for _, id := range harness.Embedded().IDs() {
		if !regexp.MustCompile(`(?m)^` + id + `\s`).MatchString(text) {
			t.Errorf("guide lacks a tier row for %s", id)
		}
	}

	// The hand-written part may name only commands and tools that exist.
	commands := append([]string{"history", "resume", "tiers", "resolve", "run", "serve", "delegate", "remote", "check", "mcp", "skill", "update"}, harness.Embedded().IDs()...)
	for _, m := range regexp.MustCompile("`harness ([a-z-]+)").FindAllStringSubmatch(guidePatterns, -1) {
		if !slices.Contains(commands, m[1]) {
			t.Errorf("guide.md names `harness %s`, which is not a command", m[1])
		}
	}
	for _, m := range regexp.MustCompile("`([a-z]+)` tool").FindAllStringSubmatch(guidePatterns, -1) {
		if !slices.Contains(tools, m[1]) {
			t.Errorf("guide.md names the %s tool, which the server does not offer", m[1])
		}
	}
	if strings.Contains(guidePatterns, "--") {
		t.Error("guide.md restates a flag; flags belong to the usage text alone")
	}
	for _, phrase := range []string{"--safe --workspace-write", "private temporary directory", "read-only", "Interactive safe mode", "SSH alias", "`example-build`", "`worker-01.example.org`", "Stop and report any failed check"} {
		if !strings.Contains(text, phrase) {
			t.Errorf("remote target guidance lacks %q", phrase)
		}
	}
}
