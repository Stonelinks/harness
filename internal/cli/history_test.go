package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	"github.com/Stonelinks/harness/internal/store"
	"github.com/google/uuid"
)

type recordedInvocation struct {
	Kind       string
	StartedAt  int64  `json:"started_at"`
	FinishedAt *int64 `json:"finished_at"`
	Outcome    *string
	ExitCode   *int64 `json:"exit_code"`
}

func sessionDetail(t *testing.T, id string) (detail struct {
	Parent      *string `json:"parent_session_id"`
	Children    []string
	Invocations []recordedInvocation
	Transcript  []struct{ Role, Body string }
}) {
	t.Helper()
	data, err := SessionDetails(id)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &detail); err != nil {
		t.Fatal(err)
	}
	return detail
}

func testHistoryDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := historyDB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// Exercise the real transcript reader, concurrent session attribution, and
// durable upload cursor together, using only sessions created by the test.
func TestHistoryCutoverAndRetry(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	legacy := filepath.Join(home, ".local", "share", "harness", "history.sqlite")
	write(t, legacy, "legacy history")
	db := testHistoryDB(t)
	prompt := "same task\nwith two lines"
	makeRecord := func(id, user string) string {
		path := filepath.Join(home, ".claude", "projects", "workspace", id+".jsonl")
		body, _ := json.Marshal(user)
		write(t, path, `{"type":"user","message":{"role":"user","content":`+string(body)+`}}`+"\n"+`{"type":"assistant","message":{"role":"assistant","content":[{"type":"thinking","thinking":"private"},{"type":"text","text":"search needle password=hidden"}]}}`+"\n")
		return path
	}
	makeRecord(uuid.NewString(), prompt)
	found, err := History("")
	if err != nil || len(found) != 0 {
		t.Fatalf("initial history: %v %v", found, err)
	}
	for _, legacy := range []bool{false, true} {
		id := uuid.NewString()
		user := prompt
		if legacy {
			user = "[Harness session " + id + "]\nHarness saves this conversation to its dedicated Hindsight bank automatically.\n\n--- User task ---\n" + prompt
		}
		path := makeRecord(id, user)
		err = store.New(db).CreateSession(t.Context(), &pb.Session{Id: id, Provider: harness.Claude, Dir: home})
		if err != nil {
			t.Fatal(err)
		}
		r := sessionLaunch{Session: &pb.Session{Id: id, Native: id, Provider: harness.Claude}, resumed: legacy}
		for range 2 {
			if err = r.capture(db, filepath.Join(home, ".claude")); err != nil {
				t.Fatal(err)
			}
			if resolved, e := filepath.EvalSymlinks(path); e != nil || resolved != r.Path {
				t.Fatalf("capture %s: %s, %v", id, r.Path, e)
			}
		}
		want := transcript{{Role: "user", Body: prompt}, {Role: "assistant", Body: "search needle password=hidden"}}
		if got := recordedEvents(t, db, id); !reflect.DeepEqual(got, want) {
			t.Fatalf("recorded events: %v", got)
		}
		raw := recordedTraces(t, db, id, r.Path)
		if len(raw) != 2 || raw[1].Seq != 1 || !strings.Contains(string(raw[1].Payload), `"thinking":"private"`) || !strings.Contains(string(raw[1].Payload), "password=hidden") {
			t.Fatalf("raw traces after two captures: %v", raw)
		}
	}
	found, err = History("needle")
	if err != nil || len(found) != 2 || !strings.Contains(found[0].Match, "hidden") {
		t.Fatalf("search: %v %v", found, err)
	}
	ctx := context.Background()
	var uploads [][]byte
	online := false
	mockBank(t, func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != bankURL+"/memories" {
			t.Errorf("unexpected request %s", req.URL)
		}
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		if !strings.Contains(string(body), "search needle password=hidden") {
			t.Error("upload missing original event text")
		}
		uploads = append(uploads, body)
		if !online {
			return nil, errors.New("offline")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	if err := uploadPending(ctx, db); err == nil {
		t.Fatal("expected offline error")
	}
	online = true
	// Interrupt the local acknowledgement after the bank has accepted the batch.
	_, err = db.Exec(`CREATE TRIGGER interrupt_ack BEFORE UPDATE OF synced ON events
 WHEN NEW.synced=1 AND OLD.Seq=1 BEGIN SELECT RAISE(ABORT,'interrupted acknowledgement'); END`)
	if err != nil {
		t.Fatal(err)
	}
	if err := uploadPending(ctx, db); err == nil {
		t.Fatal("expected interrupted acknowledgement")
	}
	if _, err := db.Exec("DROP TRIGGER interrupt_ack"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := uploadPending(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	if len(uploads) != 3 || string(uploads[0]) != string(uploads[1]) || string(uploads[1]) != string(uploads[2]) {
		t.Fatal("retry changed the accepted batch or its operation ID")
	}
	if string(read(t, legacy)) != "legacy history" {
		t.Fatal("cutover modified the legacy file")
	}
}

func recordedEvents(t *testing.T, db *sql.DB, id string) transcript {
	t.Helper()
	rows, err := db.Query("SELECT role,body FROM events WHERE session=? ORDER BY seq", id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out transcript
	for rows.Next() {
		e := new(pb.Event)
		if err := rows.Scan(&e.Role, &e.Body); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func recordedTraces(t *testing.T, db *sql.DB, id, source string) []*pb.TraceEvent {
	t.Helper()
	rows, err := db.Query("SELECT seq,payload FROM trace_events WHERE session=? AND source=? ORDER BY seq", id, source)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []*pb.TraceEvent
	for rows.Next() {
		e := new(pb.TraceEvent)
		if err := rows.Scan(&e.Seq, &e.Payload); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestNativeHistoryWriterLock(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	db, writer := testHistoryDB(t), testHistoryDB(t)
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA busy_timeout=5"); err != nil {
		t.Fatal(err)
	}
	contend := func() {
		tx, err := writer.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(50*time.Millisecond, func() { _ = tx.Rollback() })
	}
	for _, outcome := range []string{"succeeded", "cancelled"} {
		r := sessionLaunch{Session: &pb.Session{Id: outcome, Provider: harness.Claude, Path: filepath.Join(t.TempDir(), "log")}}
		id, err := startInvocation(t.Context(), db, r.Session, "tui", false)
		if err != nil {
			t.Fatal(err)
		}
		write(t, r.Path, "{}\n")
		contend()
		if err := r.capture(db, ""); err != nil {
			t.Fatal(err)
		}
		contend()
		finishInvocation(db, id, outcome, nil)
		var got string
		if err := db.QueryRow("SELECT outcome FROM invocations WHERE id=? AND finished_at IS NOT NULL", id).Scan(&got); err != nil || got != outcome {
			t.Fatalf("finish %s: %s, %v", outcome, got, err)
		}
	}
}

func TestCaptureSkipsCommittedPrefix(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	db := testHistoryDB(t)
	r := sessionLaunch{Session: &pb.Session{Id: "s", Provider: harness.Claude, Path: filepath.Join(t.TempDir(), "log")}, skipNative: 1, firstSeq: 3}
	if err := store.New(db).CreateSession(t.Context(), r.Session); err != nil {
		t.Fatal(err)
	}
	line := func(body string) string {
		return `{"type":"assistant","message":{"role":"assistant","content":"` + body + `"}}` + "\n"
	}
	capture := func(data string) error {
		write(t, r.Path, data)
		r.readAt = time.Time{}
		return r.capture(db, "")
	}
	prefix := line("skip") + line("draft")
	if err := capture(prefix); err != nil {
		t.Fatal(err)
	}
	// Fail even on attempted inserts, before the upsert's equality guard.
	if _, err := db.Exec(`
CREATE TRIGGER old_trace BEFORE INSERT ON trace_events WHEN NEW.seq < 2 BEGIN SELECT RAISE(ABORT, 'old trace'); END;
CREATE TRIGGER old_event BEFORE INSERT ON events WHEN NEW.seq < 4 BEGIN SELECT RAISE(ABORT, 'old event'); END;
CREATE TRIGGER reject_tail BEFORE INSERT ON events WHEN NEW.seq = 4 BEGIN SELECT RAISE(ABORT, 'reject tail'); END;`); err != nil {
		t.Fatal(err)
	}
	full := prefix + line("tail")
	if err := capture(full); err == nil || !strings.Contains(err.Error(), "reject tail") {
		t.Fatalf("failed save: %v", err)
	}
	if _, err := db.Exec("DROP TRIGGER reject_tail"); err != nil {
		t.Fatal(err)
	}
	if err := capture(full); err != nil {
		t.Fatal(err)
	}
	if got := recordedTraces(t, db, r.Id, r.Path); len(got) != 3 {
		t.Fatalf("traces after retry: %v", got)
	}
	if _, err := db.Exec("DROP TRIGGER old_trace; DROP TRIGGER old_event"); err != nil {
		t.Fatal(err)
	}
	if err := capture(line("skip") + line("final") + line("tail")); err != nil {
		t.Fatal(err)
	}
	if got := recordedEvents(t, db, r.Id); len(got) != 2 || got[0].Body != "final" || got[1].Body != "tail" {
		t.Fatalf("revised events: %v", got)
	}
}

func TestUploadLeavesEditedEventPending(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	r := sessionLaunch{Session: &pb.Session{Provider: harness.Claude}}
	db, err := r.open(home, "acp")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := r.save(db, "", transcript{{Role: "assistant", Body: "draft"}}, nil, 0, 0); err != nil {
		t.Fatal(err)
	}
	mockBank(t, func(*http.Request) (*http.Response, error) {
		if err := r.save(db, "", transcript{{Role: "assistant", Body: "final"}}, nil, 0, 0); err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	if err := uploadPending(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	events, err := store.New(db).PendingEvents(t.Context())
	if err != nil || len(events) != 1 || events[0].Session != r.Id || events[0].Body != "final" {
		t.Fatalf("pending after edit during upload: %v, %v", events, err)
	}
}

func TestConcurrentHistoryUploads(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(HistoryEnv, "")
	t.Setenv(MemoryBankEnv, "http://bank.test")
	c := FromEnv()
	var dbs [6]*sql.DB
	for i := range dbs {
		dbs[i] = testHistoryDB(t)
	}
	q := store.New(dbs[1])
	if err := q.CreateSession(t.Context(), &pb.Session{Id: "s", Provider: "fake"}); err != nil {
		t.Fatal(err)
	}
	event := &pb.Event{Session: "s", Role: "assistant", Body: "draft"}
	if _, err := q.SaveEvent(t.Context(), event); err != nil {
		t.Fatal(err)
	}
	posts := make(chan string, len(dbs)+1)
	release := make(chan struct{})
	mockBank(t, func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		posts <- string(body)
		select {
		case <-release:
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	})

	// Hold the final flush beyond its old one-second deadline.
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.backgroundUploads(dbs[0])()
	}()
	select {
	case body := <-posts:
		if !strings.Contains(body, "assistant: draft") {
			t.Errorf("first upload: %s", body)
		}
	case <-done:
		t.Fatal("flush returned without uploading")
	}
	results := make(chan error, len(dbs)-1)
	for _, db := range dbs[1:] {
		go func() { results <- c.uploadPending(t.Context(), db) }()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 1100*time.Millisecond)
	defer cancel()
	if err := c.uploadPending(ctx, dbs[1]); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("cancelled waiter: %v", err)
	}
	event.Body = "final"
	if _, err := q.SaveEvent(t.Context(), event); err != nil {
		t.Error(err)
	}
	close(release)
	<-done
	for range cap(results) {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if len(posts) != 1 || !strings.Contains(<-posts, "assistant: final") {
		t.Error("expected exactly one follow-up upload with the edited event")
	}
	if pending, err := q.PendingEvents(t.Context()); err != nil || len(pending) != 0 {
		t.Fatalf("pending after delivery: %v, %v", pending, err)
	}
}

func mockBank(t *testing.T, transport historyTransport) {
	t.Helper()
	original := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = original })
	http.DefaultClient = &http.Client{Transport: transport}
}

type historyTransport func(*http.Request) (*http.Response, error)

func (f historyTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProcessOwnsSession(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, provider := range []string{harness.Codex, harness.Antigravity} {
		dir := "thread-writer-locks"
		if provider == harness.Antigravity {
			dir = "presence"
		}
		for range 2 {
			id := uuid.NewString()
			path := filepath.Join(root, dir, id+".lock")
			write(t, path, "")
			lock, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sleep", "60")
			cmd.ExtraFiles = []*os.File{lock}
			err = cmd.Start()
			_ = lock.Close()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
			if got := ownedSession(root, provider, cmd.Process.Pid, time.Now()); got != id {
				t.Fatalf("%s attributed %q, want %q", provider, got, id)
			}
		}
	}
	now := time.Now()
	kimiID := "session_" + uuid.NewString()
	for id, started := range map[string]int64{kimiID: now.UnixMilli(), "session_" + uuid.NewString(): now.UnixMilli() - 1000} {
		data, _ := json.Marshal(object{"pid": os.Getpid(), "startedAt": started})
		write(t, filepath.Join(root, "locks", "sessions", id+".lock"), string(data))
	}
	if got := ownedSession(root, harness.Kimi, os.Getpid(), now); got != kimiID {
		t.Fatalf("Kimi returned %q", got)
	}
}

func TestHistoryFailurePreservesExit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	write(t, filepath.Join(home, ".local"), "blocks database directory")
	c := &Cmd{Cmd: &harness.Cmd{Argv: []string{"/bin/sh", "-c", "exit 27"}}, record: &sessionLaunch{Session: &pb.Session{Provider: harness.Claude}}}
	if code, err := Run(c, false); err != nil || code != 27 {
		t.Fatalf("exit %d, %v", code, err)
	}
}

func TestNativeFailureOutcome(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, test := range []struct {
		prompt  string
		argv    []string
		code    int
		started bool
	}{
		{"child exited", []string{"/bin/sh", "-c", "exit 27"}, 27, true},
		{"could not start", []string{filepath.Join(t.TempDir(), "missing")}, 1, false},
	} {
		cmd := &Cmd{Cmd: &harness.Cmd{Argv: test.argv}, record: &sessionLaunch{Session: &pb.Session{Provider: "fixture", Title: test.prompt}}}
		code, err := Run(cmd, false)
		if code != test.code || (err == nil) != test.started {
			t.Fatalf("%s: code %d, error %v", test.prompt, code, err)
		}
		rows, err := History(test.prompt)
		if err != nil || len(rows) != 1 {
			t.Fatalf("history: %+v, %v", rows, err)
		}
		runs := sessionDetail(t, rows[0].ID).Invocations
		if len(runs) != 1 || runs[0].Kind != "run" || runs[0].Outcome == nil || *runs[0].Outcome != "failed" || runs[0].FinishedAt == nil || (runs[0].ExitCode != nil) != test.started {
			t.Fatalf("%s: %+v", test.prompt, runs)
		}
		if test.started && *runs[0].ExitCode != 27 {
			t.Fatalf("recorded exit %d", *runs[0].ExitCode)
		}
	}
}

// Exercise the public launch and resume entry points. The fake provider records
// its argv and appends the next fixture turn to the selected native session.
func TestNativeLaunchAndResumeOffline(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(GRPCAddrEnv, "127.0.0.1:0")
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	bin := filepath.Join(home, "bin")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	write(t, filepath.Join(bin, "claude"), `#!/bin/sh
set -eu
printf '%s\0' "$@" > "$HOME/args"
while [ "$#" -gt 0 ]; do
    case "$1" in --session-id|--resume) shift; id="$1";; esac
    shift
done
cat "$HOME/turn" >> "$CLAUDE_CONFIG_DIR/projects/work/$id.jsonl"
`)
	project := filepath.Join(home, ".claude", "projects", "work")
	if err := os.MkdirAll(project, 0700); err != nil {
		t.Fatal(err)
	}
	credential := randomHex(12)
	expectCredential := false
	mockBank(t, func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != bankURL+"/memories" {
			t.Errorf("unexpected request %s", req.URL)
		}
		payload, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		if expectCredential && !strings.Contains(string(payload), credential) {
			t.Error("upload missing original credential")
		}
		return nil, errors.New("offline")
	})
	db := testHistoryDB(t)
	line := func(role, text string) string {
		data, err := json.Marshal(object{"type": role, "message": object{"role": role, "content": text}})
		if err != nil {
			t.Fatal(err)
		}
		return string(data) + "\n"
	}
	// launched is the provider's argv. A resumed run also gets the recall
	// server, without delegate while no daemon serves; it is checked and removed.
	launched := func(resumed bool) []string {
		t.Helper()
		args := strings.Split(strings.TrimSuffix(string(read(t, filepath.Join(home, "args"))), "\x00"), "\x00")
		if !resumed {
			return args
		}
		i := slices.Index(args, "--mcp-config")
		if i < 0 || i+1 >= len(args) || !strings.Contains(args[i+1], `"--no-delegate"`) || !strings.Contains(args[i+1], `"docs"`) {
			t.Fatalf("resumed without the recall and project servers: %q", args)
		}
		return slices.Delete(args, i, i+2)
	}
	res := harness.Resolution{Harness: harness.Claude, Model: "m"}
	m := Manifest{Servers: map[string]harness.Server{"docs": {Command: "docs"}}}
	resume := func(id, text string) {
		t.Helper()
		write(t, filepath.Join(home, "turn"), line("user", text))
		if code, err := m.Resume(id, "", true, false, "", Unscoped); err != nil || code != 0 {
			t.Fatalf("resume %d: %v", code, err)
		}
	}
	for _, prompt := range []string{"", "first\nsecond " + credential} {
		expectCredential = prompt != ""
		first := prompt
		if first == "" {
			first = "typed after launch"
		}
		write(t, filepath.Join(home, "turn"), line("user", first))
		c, err := TUICommand(res, harness.Options{Dir: home, Prompt: prompt})
		if err != nil {
			t.Fatal(err)
		}
		if prompt != "" {
			if err := c.SetTitle("Named  run"); err != nil {
				t.Fatal(err)
			}
		}
		if code, err := Run(c, true); err != nil || code != 0 {
			t.Fatalf("launch %d: %v", code, err)
		}
		args := launched(false)
		if len(args) < 2 || args[0] != "--session-id" {
			t.Fatalf("missing Claude session ID: %q", args)
		}
		wantArgs := []string{"--session-id", args[1], "--model", "m"}
		if prompt != "" {
			wantArgs = append(wantArgs, prompt)
		}
		if !reflect.DeepEqual(args, wantArgs) {
			t.Fatalf("launch args: %q", args)
		}
		resume(args[1], "follow-up")
		if found, err := History(credential); err != nil || (prompt == "" && len(found) != 0) || (prompt != "" && (len(found) != 1 || !strings.Contains(found[0].Match, credential))) {
			t.Fatalf("native resume search: %v, %v", found, err)
		}
		want := transcript{{Role: "user", Body: first}, {Role: "user", Body: "follow-up"}}
		if prompt != "" {
			resume(args[1], "second follow-up")
			want = append(want, &pb.Event{Role: "user", Body: "second follow-up"})
			if found, err := History(credential[12:]); err != nil || len(found) != 1 || !strings.Contains(found[0].Match, credential[12:]) {
				t.Fatalf("native resume suffix search: %v, %v", found, err)
			}
		}
		if got := recordedEvents(t, db, args[1]); !reflect.DeepEqual(got, want) {
			t.Fatalf("native resume: %v", got)
		}
		runs := sessionDetail(t, args[1]).Invocations
		if len(runs) != len(want) {
			t.Fatalf("invocations for %d launches: %+v", len(want), runs)
		}
		for i, inv := range runs {
			kind := "resume"
			if i == 0 {
				kind = "tui"
			}
			if inv.Kind != kind || inv.Outcome == nil || *inv.Outcome != "succeeded" || inv.ExitCode == nil || *inv.ExitCode != 0 || inv.FinishedAt == nil || *inv.FinishedAt < inv.StartedAt {
				t.Fatalf("invocation %d: %+v", i, inv)
			}
		}
		if prompt != "" {
			// A prompt continues the same conversation in one-shot mode.
			write(t, filepath.Join(home, "turn"), line("user", "one-shot"))
			if code, err := m.Resume(args[1], "one-shot", true, true, "", Unscoped); err != nil || code != 0 {
				t.Fatalf("one-shot continue %d: %v", code, err)
			}
			if oneShot := launched(true); !reflect.DeepEqual(oneShot, []string{"-p", "--model", "m", "--chrome", "--resume", args[1], "one-shot"}) {
				t.Fatalf("one-shot continue args: %q", oneShot)
			}
			want = append(want, &pb.Event{Role: "user", Body: "one-shot"})
			if got := recordedEvents(t, db, args[1]); !reflect.DeepEqual(got, want) || len(sessionDetail(t, args[1]).Invocations) != len(want) {
				t.Fatalf("one-shot continue: %v", got)
			}
			if title, source := titleOf(t, db, args[1]); title != "Named run" || source != titleExplicit {
				t.Fatalf("title after resumes: %q (%s)", title, source)
			}
		}
	}

	// Different message boundaries on the two transports must survive repeated
	// resumes, even if a native write was never indexed by the previous run.
	acp := sessionLaunch{Session: newSession(res, home, "", false)}
	if err := setTitle(acp.Session, "Handed over"); err != nil {
		t.Fatal(err)
	}
	acp.Native = uuid.NewString()
	other, err := acp.open(home, "acp")
	if err != nil {
		t.Fatal(err)
	}
	_ = other.Close()
	want := transcript{{Role: "user", Body: "seed"}, {Role: "assistant", Body: "one message"}}
	if err := acp.save(db, "", transcript{{Role: "user", Body: "seed"}, {Role: "assistant", Body: "one message"}}, []*pb.TraceEvent{{Payload: []byte("acp raw")}}, 0, 0); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(project, acp.Native+".jsonl")
	write(t, path, line("user", "seed")+line("assistant", "one ")+line("assistant", "message"))
	resume(acp.Id, "native turn")
	write(t, path, string(read(t, path))+line("assistant", "missed before exit"))
	resume(acp.Id, "next turn")
	want = append(want, &pb.Event{Role: "user", Body: "native turn"}, &pb.Event{Role: "assistant", Body: "missed before exit"}, &pb.Event{Role: "user", Body: "next turn"})
	if got := recordedEvents(t, db, acp.Id); !reflect.DeepEqual(got, want) {
		t.Fatalf("ACP resume: %v", got)
	}
	if title, source := titleOf(t, db, acp.Id); title != "Handed over" || source != titleExplicit {
		t.Fatalf("title after ACP handoff: %q (%s)", title, source)
	}
	var rawCount int
	if err := db.QueryRow("SELECT count(*) FROM trace_events WHERE session=?", acp.Id).Scan(&rawCount); err != nil {
		t.Fatal(err)
	}
	acpRaw := recordedTraces(t, db, acp.Id, "acp")
	if rawCount != 7 || len(acpRaw) != 1 || string(acpRaw[0].Payload) != "acp raw" {
		t.Fatalf("ACP and native raw traces: %d, %v", rawCount, acpRaw)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := (Manifest{}).Resume(acp.Id, "", true, false, "", Unscoped); err == nil {
		t.Fatal("resumed a missing transcript")
	}
	runs := sessionDetail(t, acp.Id).Invocations
	if len(runs) != 4 || runs[0].FinishedAt != nil || runs[0].Outcome != nil || runs[3].Outcome == nil || *runs[3].Outcome != "failed" || runs[3].ExitCode != nil {
		t.Fatalf("unfinished ACP and failed resume: %+v", runs)
	}
	// A conversation on another machine is continued there.
	if _, err := db.Exec("UPDATE sessions SET host='box' WHERE id=?", acp.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := (Manifest{}).Resume(acp.Id, "hi", true, false, "", Unscoped); err == nil || !strings.Contains(err.Error(), "harness --continue") {
		t.Fatalf("local continue of a remote session: %v", err)
	}
}

func TestCodexFirstUserMessage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	// The last complete item needn't end in a newline. Metadata distinguishes
	// provider context from literal user text that looks like instructions.
	msg := func(kinds []string, texts ...string) string {
		var content []object
		for _, text := range texts {
			content = append(content, object{"type": "input_text", "text": text})
		}
		b, err := json.Marshal(object{"type": "response_item", "payload": object{"role": "user", "type": "message", "content": content, "internal_chat_message_metadata_passthrough": object{"content_item_kinds": kinds}}})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	write(t, path, msg([]string{"agents_md.instructions", "environments.environment_context"}, "configuration", "environment")+"\n"+msg([]string{"environments.environment_context", "user.text"}, "environment", "# AGENTS.md is the user's own text"))
	got, raw, err := jsonTranscript(path, harness.Codex)
	if err != nil || !reflect.DeepEqual(got, transcript{{Role: "user", Body: "# AGENTS.md is the user's own text"}}) {
		t.Fatalf("Codex messages: %v, %v", got, err)
	}
	if len(raw) != 2 || raw[0].Seq != 0 || raw[1].Seq != 1 || !strings.Contains(string(raw[0].Payload), `"configuration"`) || !strings.Contains(string(raw[1].Payload), "# AGENTS.md is the user's own text") {
		t.Fatalf("Codex raw messages: %v", raw)
	}
}

func TestAntigravityRawTrace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "conversation.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec("CREATE TABLE steps(idx INTEGER PRIMARY KEY, step_payload BLOB)"); err != nil {
		t.Fatal(err)
	}
	payload := []byte{0xff, 0x00, 0x01, 0x02}
	if _, err := db.Exec("INSERT INTO steps(idx,step_payload) VALUES(7,?)", payload); err != nil {
		t.Fatal(err)
	}
	turns, raw, err := agyTranscript(path)
	if err != nil || len(turns) != 0 || !reflect.DeepEqual(raw, []*pb.TraceEvent{{Seq: 7, Payload: payload}}) {
		t.Fatalf("Antigravity raw trace: %v, %v; turns %v", raw, err, turns)
	}
	t.Setenv("HOME", t.TempDir())
	history := testHistoryDB(t)
	r := sessionLaunch{Session: &pb.Session{Id: "s", Provider: harness.Antigravity, Path: path}}
	if err := store.New(history).CreateSession(t.Context(), r.Session); err != nil {
		t.Fatal(err)
	}
	if err := r.capture(history, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := history.Exec("CREATE TRIGGER no_rewrite BEFORE UPDATE ON trace_events WHEN OLD.payload = NEW.payload BEGIN SELECT RAISE(ABORT, 'unchanged trace'); END"); err != nil {
		t.Fatal(err)
	}
	r.saved, r.readAt = nativePrefix{}, time.Time{} // cold resume
	if err := r.capture(history, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE steps SET step_payload=? WHERE idx=7", []byte("revised")); err != nil {
		t.Fatal(err)
	}
	r.readAt = time.Time{}
	if err := r.capture(history, ""); err != nil {
		t.Fatal(err)
	}
	if got := recordedTraces(t, history, r.Id, path); len(got) != 1 || got[0].Seq != 7 || string(got[0].Payload) != "revised" {
		t.Fatalf("revised trace: %v", got)
	}
}

func TestACPInterleavedMessages(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	db := testHistoryDB(t)
	if err := store.New(db).CreateSession(t.Context(), &pb.Session{Id: "s"}); err != nil {
		t.Fatal(err)
	}
	s := acpEvents{session: "s"}
	for _, u := range []object{
		{"sessionUpdate": "agent_message_chunk", "messageId": "a", "content": object{"type": "text", "text": "pass"}},
		{"sessionUpdate": "agent_message_chunk", "messageId": "b", "content": object{"type": "text", "text": "another message"}},
		{"sessionUpdate": "tool_call", "toolCallId": "t", "title": "internal", "kind": "think", "rawInput": "private"},
		{"sessionUpdate": "tool_call_update", "toolCallId": "t", "rawOutput": "private"},
		{"sessionUpdate": "agent_message_chunk", "messageId": "a", "content": object{"type": "text", "text": "word=hidden"}},
	} {
		payload, err := json.Marshal(object{"sessionId": s.session, "update": u})
		if err != nil {
			t.Fatal(err)
		}
		if err := saveUpdate(t.Context(), db, "s", s.update(payload)); err != nil {
			t.Fatal(err)
		}
	}
	got := recordedEvents(t, db, "s")
	if !reflect.DeepEqual(got, transcript{{Role: "assistant", Body: "password=hidden"}, {Role: "assistant", Body: "another message"}}) {
		t.Fatalf("interleaved events: %v", got)
	}
	raw := recordedTraces(t, db, "s", "acp")
	if len(raw) != 5 || raw[2].Seq != 2 || raw[3].Seq != 3 || !strings.Contains(string(raw[2].Payload), `"rawInput":"private"`) || !strings.Contains(string(raw[3].Payload), `"rawOutput":"private"`) {
		t.Fatalf("raw ACP updates: %v", raw)
	}
}

func TestRecall(t *testing.T) {
	reply := `{"results":[{"text":"Tabs, not spaces","context":"Harness session s1","mentioned_at":"2026-12-17T06:38:52Z"},{"text":"Deploys go out on Tuesdays"}]}`
	mockBank(t, func(req *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(req.Body)
		if req.URL.String() != bankURL+"/memories/recall" || !strings.Contains(string(body), `"query":"indentation"`) {
			t.Errorf("recall request %s %s", req.URL, body)
		}
		if reply == "" {
			return &http.Response{
				StatusCode: http.StatusBadGateway,
				Status:     "502 marker",
				Body:       io.NopCloser(strings.NewReader("marker")),
			}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(reply))}, nil
	})
	got, err := Recall(t.Context(), "indentation")
	if err != nil || got != "- Tabs, not spaces (Harness session s1 2026-12-17)\n- Deploys go out on Tuesdays ()\n" {
		t.Fatalf("recall: %q, %v", got, err)
	}
	reply = `{"results":[]}`
	if got, err := Recall(t.Context(), "indentation"); err != nil || got != "No memories match." {
		t.Fatalf("empty recall: %q, %v", got, err)
	}
	// An unreachable bank must not read as "nothing remembered".
	reply = ""
	got, err = Recall(t.Context(), "indentation")
	if got != "" || err == nil || err.Error() != "memory bank returned HTTP 502 Bad Gateway" {
		t.Fatalf("failed recall: %q, %v", got, err)
	}
	reply = `{"results":[marker]}`
	got, err = Recall(t.Context(), "indentation")
	if got != "" || err == nil || err.Error() != "could not decode memory bank response" {
		t.Fatalf("malformed recall: %q, %v", got, err)
	}
}

func TestRecallDeadlineAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := Config{Bank: "https://marker:" + t.Name() + "@bank.test/marker", Recall: true}
		mockBank(t, func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		check := func(ctx context.Context, elapsed time.Duration, want error) {
			t.Helper()
			start := time.Now()
			got, err := cfg.Search(ctx, "marker")
			if got != "" || !errors.Is(err, want) || time.Since(start) != elapsed {
				t.Fatalf("recall: %q, %v after %s", got, err, time.Since(start))
			}
			if strings.Contains(err.Error(), "marker") || strings.Contains(err.Error(), "bank.test") {
				t.Fatalf("recall error exposed request data: %v", err)
			}
			if errors.Is(want, context.DeadlineExceeded) &&
				!strings.Contains(err.Error(), "Check the memory bank and retry") {
				t.Fatalf("missing timeout guidance: %v", err)
			}
		}

		check(t.Context(), 45*time.Second, context.DeadlineExceeded)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(10*time.Millisecond, cancel)
		check(ctx, 10*time.Millisecond, context.Canceled)
	})
}

func TestRequireMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv(MemoryBankEnv, "https://marker:marker@bank.test/marker")
		t.Setenv(MemoryOptionalEnv, "")
		t.Setenv(recallTurnEnv, "")
		var latency time.Duration
		calls, failures, hangs := 0, 0, 0
		mockBank(t, func(r *http.Request) (*http.Response, error) {
			calls++
			if r.Method != http.MethodGet || r.URL.Path != "/marker/config" {
				t.Fatal("unexpected readiness request")
			}
			if failures < 0 || (calls == 1 && failures == 1) {
				return nil, errors.New("marker")
			}
			if calls <= failures {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Status: "503 marker", Body: http.NoBody}, nil
			}
			wait := latency
			if calls <= hangs {
				wait = time.Hour
			}
			select {
			case <-r.Context().Done():
				return nil, r.Context().Err()
			case <-time.After(wait):
				return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
			}
		})
		check := func(ctx context.Context, wantCalls int, elapsed time.Duration, want error) string {
			t.Helper()
			calls = 0
			start := time.Now()
			err := RequireMemory(ctx)
			if !errors.Is(err, want) || calls != wantCalls || time.Since(start) != elapsed {
				t.Fatalf("calls=%d elapsed=%s err=%v", calls, time.Since(start), err)
			}
			if err == nil {
				return ""
			}
			if strings.Contains(err.Error(), "marker") {
				t.Fatal("readiness error exposed bank data")
			}
			return err.Error()
		}

		check(t.Context(), 1, 0, nil)
		latency = 4 * time.Second
		check(t.Context(), 1, latency, nil)
		latency = time.Minute
		// Each probe gives up after probeWait, so a hung bank is asked again.
		slow := check(t.Context(), 3, 15*time.Second, context.DeadlineExceeded)
		if !strings.Contains(slow, "timed out") || strings.Contains(slow, "unreachable") {
			t.Fatalf("slow bank: %s", slow)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		check(ctx, 1, 50*time.Millisecond, context.DeadlineExceeded)

		failures = 1
		check(t.Context(), 4, 15*time.Second, context.DeadlineExceeded)
		latency = 0
		check(t.Context(), 2, time.Second, nil)

		// A connection a dead tunnel accepted but never answers is retried.
		failures, hangs = 0, 1
		check(t.Context(), 2, probeWait+time.Second, nil)
		failures, hangs = 1, 0
		ctx, stop := context.WithCancel(t.Context())
		time.AfterFunc(10*time.Millisecond, stop)
		check(ctx, 1, 10*time.Millisecond, context.Canceled)
		check(ctx, 0, 0, context.Canceled)

		failures = 15
		msg := check(t.Context(), 15, 15*time.Second, context.DeadlineExceeded)
		for _, part := range []string{MemoryOptionalEnv, "attempts=15", "15s", "HTTP 503"} {
			if !strings.Contains(msg, part) {
				t.Fatalf("missing %q in %s", part, msg)
			}
		}
		failures = -1 // The service stays down for all attempts.
		down := check(t.Context(), 15, 15*time.Second, context.DeadlineExceeded)
		if !strings.Contains(down, "config request failed") || !strings.Contains(down, "unreachable") {
			t.Fatalf("service unavailable: %s", down)
		}
		for _, name := range []string{recallTurnEnv, MemoryOptionalEnv} {
			t.Setenv(name, "1")
			check(t.Context(), 0, 0, nil)
			t.Setenv(name, "")
		}
	})
}
