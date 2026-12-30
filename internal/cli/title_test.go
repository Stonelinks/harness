package cli

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	"github.com/Stonelinks/harness/internal/store"
	"github.com/google/uuid"
)

func titleOf(t *testing.T, db *sql.DB, id string) (title, source string) {
	t.Helper()
	if err := db.QueryRow("SELECT title, title_source FROM sessions WHERE id=?", id).Scan(&title, &source); err != nil {
		t.Fatal(err)
	}
	return title, source
}

func TestShortTitle(t *testing.T) {
	preamble := "You are working in a shared checkout. " + strings.Repeat("Follow the repository conventions. ", 10)
	for prompt, want := range map[string]string{
		"  fix\n the\tlint ": "fix the lint",
		"":                   "Untitled session",
		"\x1b\x07":           "Untitled session",
		"Fix login.\n\n## Task\n\nUsers can sign in.":                                        "Fix login. ## Task Users can sign in.",
		preamble + "\n\n# Task\n\nRepair the parser":                                         "Repair the parser",
		preamble + "\n--- User task ---\nRepair the lexer":                                   "Repair the lexer",
		preamble + "\n**Task:** Repair the printer":                                          "Repair the printer",
		preamble + "\n<task>Repair the cache</task>\nBe brief":                               "Repair the cache",
		preamble + "\n```\n# Task\nsample\n```\n## Your task\nRepair the store":              "Repair the store",
		"# AGENTS.md instructions\n\n<INSTRUCTIONS>\nUse tabs\n</INSTRUCTIONS>\nRepair docs": "Repair docs",
		"<system-reminder>only this</system-reminder>":                                       "<system-reminder>only this</system-reminder>",
		preamble + "\n# Task\n":                                                              clipTitle(preamble),
		strings.Repeat("é", 150):                                                             strings.Repeat("é", 100),
	} {
		if got := shortTitle(prompt); got != want {
			t.Errorf("shortTitle(%q) = %q, want %q", prompt, got, want)
		}
	}
}

func claudeTitle(t *testing.T, kind, key, title, id string) string {
	t.Helper()
	data, err := json.Marshal(object{"type": kind, key: title, "sessionId": id})
	if err != nil {
		t.Fatal(err)
	}
	return string(data) + "\n"
}

func TestNativeTitlePrecedence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	db := testHistoryDB(t)
	root := filepath.Join(home, ".claude")
	for _, explicit := range []string{"", " Release\n notes "} {
		id := uuid.NewString()
		session := &pb.Session{Id: id, Native: id, Provider: harness.Claude, Dir: home, Title: "seed", Updated: 1}
		if err := setTitle(session, explicit); err != nil {
			t.Fatal(err)
		}
		if err := store.New(db).CreateSession(t.Context(), session); err != nil {
			t.Fatal(err)
		}
		r := sessionLaunch{Session: session}
		text := ""
		for _, step := range []struct{ line, title, source string }{
			{`{"type":"user","message":{"role":"user","content":"inspect the parser"}}` + "\n", "inspect the parser", ""},
			{claudeTitle(t, "ai-title", "aiTitle", "Another session", uuid.NewString()), "inspect the parser", ""},
			{claudeTitle(t, "ai-title", "aiTitle", "  ", id), "inspect the parser", ""},
			{claudeTitle(t, "ai-title", "aiTitle", "inspect the…", id), "inspect the parser", ""},
			{claudeTitle(t, "ai-title", "aiTitle", "Parser\x1b review", id), "Parser review", "provider"},
			{`{"type":"assistant","message":{"role":"assistant","content":"done"}}` + "\n", "Parser review", "provider"},
			{claudeTitle(t, "custom-title", "customTitle", "My parser", id), "My parser", "custom"},
			{claudeTitle(t, "ai-title", "aiTitle", "Later", id), "My parser", "custom"},
		} {
			text += step.line
			write(t, filepath.Join(root, "projects", "work", id+".jsonl"), text)
			r.readAt = time.Time{} // writes can share a modification time
			if err := r.capture(db, root); err != nil {
				t.Fatal(err)
			}
			if explicit != "" {
				step.title, step.source = "Release notes", titleExplicit
			}
			if title, source := titleOf(t, db, id); title != step.title || source != step.source {
				t.Fatalf("after %s: %q (%s), want %q (%s)", step.line, title, source, step.title, step.source)
			}
		}
		var updated int64
		if err := db.QueryRow("SELECT updated FROM sessions WHERE id=?", id).Scan(&updated); err != nil || updated <= 1 {
			t.Fatalf("activity time %d, %v", updated, err)
		}
	}
}

// A title record reaches the caller's history in a batch without any events.
func TestRemoteNativeTitles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(MemoryBankEnv, "off")
	for _, explicit := range []string{"", "Release notes"} {
		id, socket, finish := nativeForward(t, nil, false)
		conn, err := dialDaemon("unix:" + socket)
		if err != nil {
			t.Fatal(err)
		}
		r := sessionLaunch{Session: &pb.Session{Id: id, Provider: harness.Claude, Dir: "/work", Native: id, Title: "inspect"}, callback: pb.NewNativeClient(conn)}
		if err := setTitle(r.Session, explicit); err != nil {
			t.Fatal(err)
		}
		if _, err := r.callback.Open(t.Context(), &pb.NativeStart{Session: r.Session}); err != nil {
			t.Fatal(err)
		}
		db := testHistoryDB(t)
		events := transcript{{Session: id, Role: "user", Body: "inspect"}}
		var raw []*pb.TraceEvent
		for i, step := range []struct{ payload, title string }{
			{"{}", "inspect"},
			{claudeTitle(t, "ai-title", "aiTitle", "Parser review", id), "Parser review"},
			{claudeTitle(t, "custom-title", "customTitle", "My parser", id), "My parser"},
			{claudeTitle(t, "ai-title", "aiTitle", "Later", id), "My parser"},
		} {
			raw = append(raw, &pb.TraceEvent{Session: id, Source: "/log", Seq: int64(i), Payload: []byte(step.payload)})
			if err := r.sendChanges("/log", events, raw); err != nil {
				t.Fatal(err)
			}
			want := step.title
			if explicit != "" {
				want = explicit
			}
			if title, _ := titleOf(t, db, id); title != want {
				t.Fatalf("batch %d: title %q, want %q", i, title, want)
			}
		}
		_ = conn.Close()
		if err := finish(0, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestKimiMetadataTitle(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv(MemoryBankEnv, "off")
	id, socket, finish := nativeForward(t, nil, false)
	conn, err := dialDaemon("unix:" + socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(); _ = finish(0, nil) }()
	r := sessionLaunch{Session: &pb.Session{Id: id, Dir: "/work", Provider: harness.Kimi, Title: "Inspect"}, callback: pb.NewNativeClient(conn)}
	if _, err := r.callback.Open(t.Context(), &pb.NativeStart{Session: r.Session}); err != nil {
		t.Fatal(err)
	}
	caller := testHistoryDB(t)
	local, err := store.Open(t.Context(), filepath.Join(root, "destination.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = local.Close() }()
	if err := store.New(local).CreateSession(t.Context(), r.Session); err != nil {
		t.Fatal(err)
	}
	r.Native = "session_" + uuid.NewString()
	dir := filepath.Join(root, "sessions", "work", r.Native)
	write(t, filepath.Join(dir, "agents", "main", "wire.jsonl"), `{"type":"context.append_message","message":{"role":"user","origin":{"kind":"user"},"content":"Inspect"}}`+"\n")
	for _, step := range []struct{ id, kind, want string }{
		{"other", "generated", "Inspect"},
		{r.Native, "replaceable", "Inspect"},
		{r.Native, "generated", "Parser review"},
	} {
		write(t, filepath.Join(dir, "state.json"), `{"id":"`+step.id+`","titleKind":"`+step.kind+`","title":"Parser review"}`)
		if err := r.capture(local, root); err != nil {
			t.Fatal(err)
		}
		for _, db := range []*sql.DB{local, caller} {
			if got, _ := titleOf(t, db, id); got != step.want {
				t.Fatalf("title %q, want %q", got, step.want)
			}
		}
	}
}

func TestACPTitleSkipsPreamble(t *testing.T) {
	h := acpEvents{systemPrompt: "Shared instructions"}
	for title, want := range map[string]string{"Shared instr…": "", "Shared instructions\n\nReview code": "", "Review code": "Review code"} {
		raw, err := json.Marshal(object{"update": object{"sessionUpdate": "session_info_update", "title": title}})
		if err != nil {
			t.Fatal(err)
		}
		got := h.update(raw).Title
		if got != want {
			t.Fatalf("provider title %q produced %q", title, got)
		}
	}
}

func TestACPTitles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(HistoryEnv, "")
	t.Setenv(sessionEnv, "")
	t.Setenv(delegateDepthEnv, "")
	t.Setenv(recallTurnEnv, "")
	t.Setenv(MemoryBankEnv, "off")
	d := testDaemon(t)
	db := testHistoryDB(t)
	cfg := Config{History: FromEnv().History}
	dir := t.TempDir()
	check := func(id, want, wantSource string) {
		t.Helper()
		if title, source := titleOf(t, db, id); title != want || source != wantSource {
			t.Fatalf("title %q (%s), want %q (%s)", title, source, want, wantSource)
		}
	}
	for _, test := range []struct{ title, want, source string }{
		{"", "Named by provider", "provider"},
		{" Release\nnotes ", "Release notes", titleExplicit},
	} {
		var ids []string
		for _, host := range []string{"", "box"} {
			id, _, err := DelegateWithTitle(t.Context(), d.addr, host, harness.Resolution{Harness: "fake", Model: "title"}, dir, "inspect", true, false, "", test.title, nil)
			if err != nil {
				t.Fatal(err)
			}
			check(id, test.want, test.source)
			saved, err := SavedSession(id, false)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Continue(t.Context(), d.addr, saved, "again", "", nil); err != nil {
				t.Fatal(err)
			}
			check(id, test.want, test.source)
			ids = append(ids, id)
		}

		id, _, err := cfg.PromptWithTitle(t.Context(), harness.ACPRequest{Via: d.local, Harness: "fake", Dir: dir, Model: "title", Prompt: "inspect"}, test.title)
		if err != nil {
			t.Fatal(err)
		}
		check(id, test.want, test.source)
		ids = append(ids, id)

		opts := harness.ACPSessionOptions{Via: d.local, Harness: "fake", Dir: dir, Model: "title"}
		id = "app-" + test.source
		s, err := cfg.OpenACPSessionWithTitle(t.Context(), id, opts, test.title)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Prompt(t.Context(), "inspect"); err != nil {
			t.Fatal(err)
		}
		check(id, test.want, test.source)
		// The prompt itself is no title, and a generated one can follow the turn.
		late := test.want
		for _, title := range []string{"inspect", "Late title"} {
			raw, err := json.Marshal(object{"sessionId": s.ID, "update": object{"sessionUpdate": "session_info_update", "title": title}})
			if err != nil {
				t.Fatal(err)
			}
			if err := s.record(raw); err != nil {
				t.Fatal(err)
			}
			if title != "inspect" && test.title == "" {
				late = title
			}
			check(id, late, test.source)
		}
		opts.ResumeID = s.ID
		_ = s.Close()
		// A title applies to a new history row only.
		if s, err = cfg.OpenACPSessionWithTitle(t.Context(), id, opts, "Renamed"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Prompt(t.Context(), "again"); err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
		check(id, test.want, test.source)
		ids = append(ids, id)

		for _, query := range []string{strings.ToLower(test.want), "inspect"} { // the title, then only the transcript
			rows, err := History(query)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range ids {
				if !slices.ContainsFunc(rows, func(s Session) bool { return s.ID == id && s.Title == test.want }) {
					t.Fatalf("search %q lacks %s: %+v", query, id, rows)
				}
			}
		}
		detail, err := SessionDetails(id)
		if err != nil || !strings.Contains(string(detail), `"title":"`+test.want+`"`) {
			t.Fatalf("details: %s, %v", detail, err)
		}
	}
}
