package harness_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Stonelinks/harness"
	acp "github.com/coder/acp-go-sdk"
)

type remoteCommands struct{ harness.Transport }

func (remoteCommands) SSHHost() string { return "example.org" }

func TestACPSessionCommands(t *testing.T) {
	const update = `{"method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"available_commands_update","availableCommands":[%s]}}}`
	for _, c := range []struct{ id, raw, name, insert, kind string }{
		{harness.Claude, "sample", "sample", "/sample", "skill"},
		{harness.Codex, "$plugin:sample", "plugin:sample", "$plugin:sample", "skill"},
		{harness.Kimi, "skill:sample", "sample", "/skill:sample", "skill"},
		{harness.Antigravity, "sample", "sample", "/sample", "skill"},
		{harness.Claude, "plugin:sample", "plugin:sample", "/plugin:sample", "command"},
		{harness.Antigravity, "remote", "remote", "/remote", "command"},
	} {
		t.Run(c.id+"/"+c.raw, func(t *testing.T) {
			work, config := t.TempDir(), t.TempDir()
			t.Setenv("HOME", t.TempDir())
			t.Setenv("CLAUDE_CONFIG_DIR", config)
			for _, root := range []string{config, filepath.Join(work, ".agents")} {
				name := "sample"
				if c.raw == "remote" {
					name = "remote"
				}
				dir := filepath.Join(root, "skills", name)
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			via := scripted(t, func(p peer) {
				p.respond(p.read("initialize"), `{}`)
				f := p.read("session/new")
				p.send(update, "s", "")
				p.respond(f, `{"sessionId":"s","configOptions":[`+modeOption+`]}`)
				if c.id == harness.Claude {
					p.respond(p.read("session/set_config_option"), `{}`)
				}
				f = p.read("session/prompt")
				p.send(update, "s", `{"name":"early","description":"first"}`)
				p.send(update, "s", `{"name":"status","description":"Status"},{"name":"`+c.raw+`","description":"Example","input":{"hint":"topic"}}`)
				p.send(update, "other", "")
				p.respond(f, `{"stopReason":"end_turn"}`)
				f = p.read("session/prompt")
				p.send(update, "s", "")
				p.respond(f, `{"stopReason":"end_turn"}`)
			})
			if c.raw == "remote" {
				via = remoteCommands{via}
			}
			var s *harness.ACPSession
			var counts []int
			var raw, typed int
			s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{
				Harness: c.id, Dir: work, Via: via,
				OnRawUpdate: func(json.RawMessage) error { raw++; return nil },
				OnUpdate: func(u acp.SessionUpdate) {
					if u.AvailableCommandsUpdate != nil {
						typed++
					}
				},
				OnCommandsChanged: func(commands []harness.SessionCommand) {
					if !slices.Equal(commands, s.Commands()) {
						t.Error("getter differs from callback")
					}
					counts = append(counts, len(commands))
					if len(commands) > 0 {
						commands[0].Name = "changed"
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			if s.Commands() != nil {
				t.Fatal("unexpected initial catalog")
			}
			if _, err := s.Prompt(t.Context(), "one"); err != nil {
				t.Fatal(err)
			}
			want := []harness.SessionCommand{
				{Name: "status", Kind: "command", Insert: "/status", Description: "Status"},
				{Name: c.name, Kind: c.kind, Insert: c.insert, Description: "Example", Hint: "topic"},
			}
			got := s.Commands()
			if !slices.Equal(got, want) {
				t.Fatalf("catalog = %+v, want %+v", got, want)
			}
			got[1].Name = "changed"
			const args = "\t some\nmore "
			if text, ok := harness.RewriteCommand("/"+c.name+args, s.Commands()); !ok || text != c.insert+args {
				t.Errorf("rewrite = %q, %t", text, ok)
			}
			if _, err := s.Prompt(t.Context(), "two"); err != nil {
				t.Fatal(err)
			}
			if got := s.Commands(); got == nil || len(got) != 0 || raw != 3 || typed != 3 || !slices.Equal(counts, []int{1, 2, 0}) {
				t.Fatalf("after clear: %+v, raw %d typed %d callbacks %v", got, raw, typed, counts)
			}
		})
	}
}

func TestRewriteCommand(t *testing.T) {
	commands := []harness.SessionCommand{{Name: "go", Insert: "$go"}, {Name: "same", Insert: "/same"}, {Name: "same", Insert: "$same"}}
	for _, prompt := range []string{"", "/", "go", " /go", "$go", "/good", "/go/path", "explain /go", "/same now"} {
		if got, ok := harness.RewriteCommand(prompt, commands); ok || got != prompt {
			t.Errorf("rewrote %q to %q", prompt, got)
		}
	}
	if got, ok := harness.RewriteCommand("/go", commands); !ok || got != "$go" {
		t.Errorf("rewrite = %q, %t", got, ok)
	}
}
