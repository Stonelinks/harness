package harness

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	acp "github.com/coder/acp-go-sdk"
)

// SessionCommand is one advertised command or skill. Name retains any plugin
// qualifier. Insert is the exact prompt prefix for this provider.
type SessionCommand struct {
	Name, Kind, Insert string
	Description, Hint  string
}

// Commands returns a detached snapshot in provider order, nil until the first update.
func (s *ACPSession) Commands() []SessionCommand {
	s.currentMu.Lock()
	defer s.currentMu.Unlock()
	return slices.Clone(s.commands)
}

// RewriteCommand replaces a leading /name token and preserves all arguments.
// It returns the original prompt and false for missing or ambiguous names.
func RewriteCommand(prompt string, commands []SessionCommand) (string, bool) {
	name, ok := strings.CutPrefix(prompt, "/")
	if !ok {
		return prompt, false
	}
	if i := strings.IndexFunc(name, unicode.IsSpace); i >= 0 {
		name = name[:i]
	}
	var insert string
	for _, c := range commands {
		if name != "" && c.Name == name {
			if insert != "" && insert != c.Insert {
				return prompt, false
			}
			insert = c.Insert
		}
	}
	if insert == "" {
		return prompt, false
	}
	return insert + prompt[1+len(name):], true
}

func (s *ACPSession) replaceCommands(list []acp.AvailableCommand) {
	skills := s.opts.skillNames()
	commands := make([]SessionCommand, 0, len(list))
	for _, c := range list {
		item := SessionCommand{Name: c.Name, Kind: "command", Insert: "/" + c.Name, Description: c.Description}
		if c.Input != nil && c.Input.Unstructured != nil {
			item.Hint = c.Input.Unstructured.Hint
		}
		switch {
		case s.opts.Harness == Codex && strings.HasPrefix(c.Name, "$"):
			item.Name, item.Kind, item.Insert = c.Name[1:], "skill", c.Name
		case s.opts.Harness == Kimi && strings.HasPrefix(c.Name, "skill:"):
			item.Name, item.Kind = strings.TrimPrefix(c.Name, "skill:"), "skill"
		case skills[c.Name]:
			item.Kind = "skill"
		}
		commands = append(commands, item)
	}
	s.currentMu.Lock()
	s.commands = commands
	s.currentMu.Unlock()
	if s.opts.OnCommandsChanged != nil {
		s.opts.OnCommandsChanged(slices.Clone(commands))
	}
}

// Claude and Antigravity advertise bare names. Only match installed skills
// on the same machine, without using provider-supplied names as paths.
func (o ACPSessionOptions) skillNames() map[string]bool {
	if _, remote := o.Via.(interface{ SSHHost() string }); remote || (o.Harness != Claude && o.Harness != Antigravity) {
		return nil
	}
	var env []string
	switch via := o.Via.(type) {
	case Local:
		env = via.Env
	case *Local:
		env = via.Env
	}
	if env == nil {
		env = os.Environ()
	}
	var home, config string
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		switch key {
		case "HOME":
			home = value
		case "CLAUDE_CONFIG_DIR":
			config = value
		}
	}
	dir := ".agents"
	if o.Harness == Claude {
		dir = ".claude"
	}
	roots := []string{filepath.Join(o.Dir, dir)}
	if o.Harness == Claude && config != "" {
		roots = append(roots, config)
	} else if home != "" {
		roots = append(roots, filepath.Join(home, dir))
	}
	names := make(map[string]bool)
	for _, root := range roots {
		skills := filepath.Join(root, "skills")
		entries, _ := os.ReadDir(skills)
		for _, entry := range entries {
			if info, err := os.Stat(filepath.Join(skills, entry.Name(), "SKILL.md")); err == nil && info.Mode().IsRegular() {
				names[entry.Name()] = true
			}
		}
	}
	return names
}
