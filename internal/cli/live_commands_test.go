//go:build live

package cli

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Stonelinks/harness"
)

func TestLiveCommands(t *testing.T) {
	if os.Getenv("HARNESS_LIVE_DIR") == "" {
		t.Skip("set HARNESS_LIVE_DIR to the staged binaries to test signed-in providers")
	}
	providers := strings.Fields(os.Getenv("HARNESS_LIVE_PROVIDERS"))
	for _, id := range providers {
		t.Run(id, func(t *testing.T) {
			work, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			home := liveHome(t, []string{id}, work)
			root, builtin := ".agents", "mcp"
			switch id {
			case harness.Claude:
				root = ".claude"
			case harness.Antigravity:
				builtin = "usage"
			}
			const skill = "catalog-probe"
			nonce := rand.Text()[:12]
			write(t, filepath.Join(home, root, "skills", skill, "SKILL.md"), "---\nname: "+skill+"\ndescription: Verify the command catalog when explicitly invoked.\n---\n\nReply with just "+nonce+". Do not call tools.\n")
			res, err := harness.Embedded().Resolve(id, "easy")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			changed := make(chan struct{}, 1)
			s, err := harness.OpenACPSession(ctx, harness.ACPSessionOptions{
				Harness: id, Dir: work, Model: res.Model, Effort: res.Effort,
				OnCommandsChanged: func([]harness.SessionCommand) {
					select {
					case changed <- struct{}{}:
					default:
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()

			var commandReady, skillReady bool
			for !commandReady || !skillReady {
				select {
				case <-changed:
					commandReady, skillReady = false, false
					for _, c := range s.Commands() {
						commandReady = commandReady || c.Name == builtin && c.Kind == "command"
						skillReady = skillReady || c.Name == skill && c.Kind == "skill"
					}
				case <-s.Done():
					t.Fatal("session ended before the catalog arrived")
				case <-ctx.Done():
					t.Fatalf("waiting for catalog: command=%t skill=%t", commandReady, skillReady)
				}
			}
			invoke := func(name string) string {
				t.Helper()
				text, ok := harness.RewriteCommand("/"+name, s.Commands())
				if !ok {
					t.Fatalf("missing or ambiguous /%s", name)
				}
				turn, err := s.Prompt(ctx, text)
				if err != nil {
					t.Fatalf("/%s: %v", name, err)
				}
				return strings.TrimSpace(turn.Text)
			}
			report := invoke(builtin)
			ok := report == "No MCP servers are configured." || strings.HasPrefix(report, "**MCP servers:**")
			switch id {
			case harness.Kimi:
				ok = report == "No MCP servers configured for this session." || strings.HasPrefix(report, "MCP servers (")
			case harness.Antigravity:
				lower := strings.ToLower(report)
				ok = strings.Contains(lower, "%") && (strings.Contains(lower, "quota") || strings.Contains(lower, "reset"))
			}
			if !ok {
				t.Fatalf("/%s did not return its status report (%d bytes)", builtin, len(report))
			}
			if !strings.Contains(invoke(skill), nonce) {
				t.Fatal("skill did not return the marker from its body")
			}
		})
	}
}
