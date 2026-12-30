package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	pb "github.com/Stonelinks/harness/harness/v1"
	"github.com/Stonelinks/harness/internal/store"
)

const (
	titleExplicit = "explicit" // Session.TitleSource of a caller's label
	titleLimit    = 100        // runes kept of a title nobody chose

	taskName = `(?:(?:(?:the|your|user|current|actual|assigned)[ _-])?task|user[ _-]request)`
)

var (
	// An instruction block ahead of the prompt, optionally under its own heading.
	preambleTag = regexp.MustCompile(`^\s*(?:#[^\n]*\n\s*)?<((?i:system[-_]reminder|system|user_instructions|instructions|environment_context|context|skill|rules|role))(?:\s[^>]*)?>`)
	// "## Task", "--- User task ---", "<task>…" or "Task: …" at the start of a line.
	taskLine = regexp.MustCompile(`(?i)^(?:(?:#{1,6}\s+` + taskName + `\s*#*|[-=]{3,}\s*` + taskName + `\s*[-=]{3,})|<(` + taskName + `)>(.*)|(?:#{1,6}\s+)?(?:\*\*)?` + taskName + `(?:\*\*:|:\*\*|:)(.*))$`)
)

// cleanTitle puts s on one line without terminal control characters.
func cleanTitle(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
}

func clipTitle(s string) string {
	r := []rune(cleanTitle(s))
	return string(r[:min(len(r), titleLimit)])
}

// CleanTitle checks a caller's label and normalizes its whitespace.
func CleanTitle(title string) (string, error) {
	if !utf8.ValidString(title) {
		return "", errors.New("title is not UTF-8 text")
	}
	if title = cleanTitle(title); title == "" {
		return "", errors.New("title is blank")
	}
	return title, nil
}

// setTitle labels a session that is not recorded yet. An empty title keeps the
// one drawn from its prompt.
func setTitle(s *pb.Session, title string) error {
	if title == "" {
		return nil
	}
	title, err := CleanTitle(title)
	if err != nil {
		return err
	}
	s.Title, s.TitleSource = title, titleExplicit
	return nil
}

func shortTitle(prompt string) string {
	return cmp.Or(clipTitle(taskText(prompt)), "Untitled session")
}

// taskText skips instruction blocks, then anything long enough to push a
// marked task out of the title. It returns the prompt when nothing is marked.
func taskText(s string) string {
	for {
		m := preambleTag.FindStringSubmatch(s)
		if m == nil {
			break
		}
		_, after, closed := strings.Cut(s[len(m[0]):], "</"+m[1]+">")
		if !closed || cleanTitle(after) == "" {
			break
		}
		s = after
	}
	end, fenced := 0, false
	for line := range strings.Lines(s) {
		start := end
		end += len(line)
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		m := taskLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		// After a short opening the task already shows in the title.
		if n := utf8.RuneCountInString(cleanTitle(s[:start])); n > 0 && n <= titleLimit/2 {
			return s
		}
		task := m[2] + m[3] + "\n" + s[end:]
		if m[1] != "" {
			task, _, _ = strings.Cut(task, "</"+m[1]+">")
		}
		if cleanTitle(task) != "" {
			return task
		}
	}
	return s
}

// saveProviderTitle keeps a title the provider generated. Adapters publish the
// opening prompt when they have nothing better, which is no title.
func saveProviderTitle(ctx context.Context, q *store.Queries, id, title string) error {
	title = clipTitle(title)
	if title == "" {
		return nil
	}
	first, err := q.FirstUserMessage(ctx, id)
	if err != nil {
		return err
	}
	if strings.HasPrefix(cleanTitle(first), strings.TrimSuffix(title, "…")) {
		return nil
	}
	return q.SetProviderTitle(ctx, &pb.Session{Id: id, Title: title})
}

// Kimi keeps the session title beside the agents directory, outside wire.jsonl.
// Only use the metadata belonging to this transcript. An absent or partial
// file is normal while the session is being created.
func kimiTitle(path, id string) string {
	dir := filepath.Dir(filepath.Dir(filepath.Dir(path)))
	if filepath.Base(dir) != id {
		return ""
	}
	for _, name := range []string{"state.json", "session-meta/state.json"} {
		state := filepath.Join(dir, name)
		info, err := os.Lstat(state)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
			continue
		}
		var meta struct{ ID, Title, TitleKind string }
		data, err := os.ReadFile(state) //nolint:gosec // the bound session's own state
		if err == nil && json.Unmarshal(data, &meta) == nil && meta.ID == id && (meta.TitleKind == "generated" || meta.TitleKind == "custom") {
			return clipTitle(meta.Title)
		}
	}
	return ""
}

// saveClaudeTitles reads the title records of a native Claude transcript, or of
// one batch of it. A copied record can name another session.
func saveClaudeTitles(ctx context.Context, q *store.Queries, s *pb.Session, raw []*pb.TraceEvent) error {
	var generated, custom string
	for _, e := range raw {
		if !bytes.Contains(e.Payload, []byte(`-title"`)) { // most records are long and hold none
			continue
		}
		var x struct {
			Type        string `json:"type"`
			SessionID   string `json:"sessionId"`
			AITitle     string `json:"aiTitle"`
			CustomTitle string `json:"customTitle"`
		}
		if json.Unmarshal(e.Payload, &x) != nil || x.SessionID == "" || x.SessionID != s.Native {
			continue
		}
		switch x.Type {
		case "ai-title":
			generated = cmp.Or(clipTitle(x.AITitle), generated)
		case "custom-title":
			custom = cmp.Or(clipTitle(x.CustomTitle), custom)
		}
	}
	if err := saveProviderTitle(ctx, q, s.Id, generated); err != nil {
		return err
	}
	if custom == "" {
		return nil
	}
	return q.SetCustomTitle(ctx, &pb.Session{Id: s.Id, Title: custom})
}
