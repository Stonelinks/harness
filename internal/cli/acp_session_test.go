package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	"github.com/Stonelinks/harness/internal/store"
	acp "github.com/coder/acp-go-sdk"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func TestRecordTurnCancelWhileLocked(t *testing.T) {
	cfg := Config{History: filepath.Join(t.TempDir(), "history.db")}
	writer, err := cfg.historyDB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	start := newTurn(harness.Resolution{Harness: "fake"}, t.TempDir(), "hello", false)
	var locked time.Time
	_, err = cfg.recordTurn(ctx, start, false, nil, func(emit emitUpdate) (acp.StopReason, error) {
		tx, err := writer.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		locked = time.Now()
		time.AfterFunc(100*time.Millisecond, cancel)
		return "", emit(&pb.Update{Native: "s1"})
	})
	if !errors.Is(err, context.Canceled) || time.Since(locked) >= 2*time.Second {
		t.Fatalf("cancelled update and cleanup took %s: %v", time.Since(locked), err)
	}
}

func TestRecordedSessionAbortBeforeFirstPrompt(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cfg := Config{History: filepath.Join(t.TempDir(), "history.db")}
	s, err := cfg.OpenACPSession(ctx, "chat", harness.ACPSessionOptions{
		Harness:  "fake",
		Via:      harness.Local{Argv: []string{os.Args[0], "-test.run=^TestHelperProcess$"}, Env: []string{"HARNESS_TEST_HELPER=acp"}},
		OnUpdate: func(acp.SessionUpdate) { t.Error("agent received aborted prompt") },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	writer, err := cfg.historyDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	lock, err := writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback() }()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if turn, err := s.Prompt(ctx, "never sent"); err != nil || turn.StopReason != acp.StopReasonCancelled {
			t.Errorf("aborted turn: %+v, %v", turn, err)
		}
	}()
	for s.db.Stats().InUse == 0 && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	if ctx.Err() != nil || !s.AbortBeforeFirstPrompt() {
		t.Error("could not abort while waiting for history")
	}
	if err := lock.Rollback(); err != nil {
		t.Error(err)
	}
	<-done
	var outcome string
	if err := writer.QueryRow("SELECT outcome FROM invocations").Scan(&outcome); err != nil || outcome != "cancelled" {
		t.Fatalf("outcome = %q, %v", outcome, err)
	}
}

func TestRecordedSessionWriterLock(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{History: filepath.Join(dir, "history.db")}
	writer, err := cfg.historyDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	// Hold the lock past one shortened busy timeout, then release during backoff.
	contend := func() error {
		tx, err := writer.BeginTx(t.Context(), nil)
		if err == nil {
			time.AfterFunc(50*time.Millisecond, func() { _ = tx.Rollback() })
		}
		return err
	}
	var updates []json.RawMessage
	permissions := 0
	var hold func()
	s, err := cfg.OpenACPSession(t.Context(), "chat", harness.ACPSessionOptions{
		Harness: "fake", Dir: dir, Model: "m1",
		Via: harness.Local{Argv: []string{os.Args[0], "-test.run=^TestHelperProcess$"}, Env: []string{"HARNESS_TEST_HELPER=acp"}},
		RequestPermission: func(_ context.Context, p acp.RequestPermissionRequest) acp.RequestPermissionOutcome {
			permissions++
			return harness.PermissionOutcome(false, p)
		},
		OnRawUpdate: func(raw json.RawMessage) error {
			updates = append(updates, raw)
			if len(updates) == 3 { // after the first assistant chunk
				return contend()
			}
			if len(updates) == 10 { // same point on the next turn, but keep the lock
				tx, err := writer.BeginTx(t.Context(), nil)
				if err != nil {
					return err
				}
				hold = func() { _ = tx.Rollback() }
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	s.db.SetMaxOpenConns(1)
	if _, err := s.db.Exec("PRAGMA busy_timeout=5"); err != nil {
		t.Fatal(err)
	}
	lock, err := writer.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback() }()
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	if _, err := s.Prompt(ctx, "cancelled"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("prompt during backoff: %v", err)
	}
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	_, err = s.Prompt(ctx, "locked")
	if busy, ok := errors.AsType[*sqlite.Error](err); !ok || busy.Code()&0xff != sqlite3.SQLITE_BUSY {
		t.Fatalf("sustained lock: %v", err)
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec("CREATE TRIGGER reject_prompt BEFORE INSERT ON events WHEN NEW.body = 'rejected' BEGIN SELECT RAISE(ABORT, 'rejected prompt'); END"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Prompt(t.Context(), "rejected"); err == nil || !strings.Contains(err.Error(), "rejected prompt") {
		t.Fatalf("prompt write failure: %v", err)
	}
	if err := contend(); err != nil {
		t.Fatal(err)
	}
	turn, err := s.Prompt(t.Context(), "once")
	if err != nil || turn.Text != "model=m1 good=no evil=no unsupported=refused" || permissions != 2 || len(updates) != 7 {
		t.Fatalf("turn: %+v, %v, %d permission requests, %d updates", turn, err, permissions, len(updates))
	}
	var count int
	var outcome string
	if err := writer.QueryRow("SELECT count(*), max(outcome) FROM invocations").Scan(&count, &outcome); err != nil || count != 1 || outcome != "succeeded" {
		t.Fatalf("invocations: %d, %q, %v", count, outcome, err)
	}
	events := recordedEvents(t, writer, "chat")
	if len(events) != 4 || events[0].Body != "once" || events[1].Body != turn.Text || events[2].Role != "tool call" || events[3].Body != "result" {
		t.Fatalf("events: %v", events)
	}
	traces := recordedTraces(t, writer, "chat", "acp")
	if len(traces) != len(updates) {
		t.Fatalf("recorded %d traces for %d updates", len(traces), len(updates))
	}
	for i, trace := range traces {
		if trace.Seq != int64(i) || !bytes.Equal(trace.Payload, updates[i]) {
			t.Fatalf("trace %d out of order: %v", i, trace)
		}
	}
	_, err = s.Prompt(t.Context(), "stop here")
	if hold != nil {
		hold()
	}
	if busy, ok := errors.AsType[*sqlite.Error](err); !ok || busy.Code()&0xff != sqlite3.SQLITE_BUSY || len(updates) != 10 {
		t.Fatalf("persistent mid-turn lock: %v, %d updates", err, len(updates))
	}
	if err := writer.QueryRow("SELECT count(*) FROM events WHERE role='user' AND body='stop here'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("prompt saved %d times: %v", count, err)
	}
}

// A session reopened per turn under one ID keeps one recorded, uploaded
// conversation, and a required bank that is down stops it before an agent starts.
func TestRecordedSession(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(recallTurnEnv, "")
	bin := t.TempDir()
	write(t, filepath.Join(bin, "harness"), "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(bin, "harness"), 0o700); err != nil { //nolint:gosec // a stand-in for the installed CLI
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var mu sync.Mutex
	var asked []string
	up := true
	mockBank(t, func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, req.Method+" "+req.URL.Path)
		if !up {
			return nil, errors.New("connection refused")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	d := testDaemon(t)
	cfg := Config{History: filepath.Join(t.TempDir(), "history.db"), Bank: "http://bank.test/app", Upload: true, Recall: true, Required: true}
	opts := harness.ACPSessionOptions{Harness: "fake", Dir: t.TempDir(), Model: "m1", Via: d.local}

	native := ""
	for _, prompt := range []string{"one", "two"} {
		opts.ResumeID = native
		s, err := cfg.OpenACPSession(t.Context(), "app-1", opts)
		if err != nil {
			t.Fatal(err)
		}
		if turn, err := s.Prompt(t.Context(), prompt); err != nil || !strings.HasPrefix(turn.Text, "model=m1") {
			t.Fatalf("prompt %q: %+v, %v", prompt, turn, err)
		}
		native = s.ID
		_ = s.Close() // as driveACPTurn does: reaping the agent's group can report EPERM on macOS
	}

	db, err := store.Open(t.Context(), cfg.History)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var users []string
	for _, e := range recordedEvents(t, db, "app-1") {
		if e.Role == "user" {
			users = append(users, e.Body)
		}
	}
	if strings.Join(users, ",") != "one,two" {
		t.Fatalf("recorded prompts: %v", users)
	}
	var invocations, pending int
	if err := db.QueryRow("SELECT count(*) FROM invocations WHERE session = 'app-1' AND outcome IS NOT NULL").Scan(&invocations); err != nil || invocations != 2 {
		t.Fatalf("finished invocations: %d, %v", invocations, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM events WHERE synced = FALSE").Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("events left out of the bank: %d, %v", pending, err)
	}
	// With no ID, a resumed provider session keeps its own history.
	native = ""
	for _, prompt := range []string{"three", "four"} {
		opts.ResumeID = native
		s, err := cfg.OpenACPSession(t.Context(), "", opts)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Prompt(t.Context(), prompt); err != nil {
			t.Fatal(err)
		}
		native = s.ID
		_ = s.Close()
	}
	users = nil
	for _, e := range recordedEvents(t, db, native) {
		if e.Role == "user" {
			users = append(users, e.Body)
		}
	}
	if strings.Join(users, ",") != "three,four" {
		t.Fatalf("prompts recorded under the provider session %q: %v", native, users)
	}

	mu.Lock()
	first := asked[0]
	mu.Unlock()
	if first != "GET /app/config" {
		t.Fatalf("first request to the bank: %q", first)
	}

	up = false
	_ = os.Remove(d.pidFile)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := cfg.OpenACPSession(ctx, "app-2", opts); err == nil || !strings.Contains(err.Error(), "unreachable") {
		t.Fatalf("a session with its required bank down: %v", err)
	}
	if _, err := os.Stat(d.pidFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the agent started although its required bank was down")
	}
}

func TestRecordedSessionImages(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(recallTurnEnv, "")
	t.Setenv("HARNESS_TEST_IMAGE_SUPPORT", "true")
	const firstSecret = "raw-image-secret\nwith\"quotes"
	t.Setenv("HARNESS_TEST_RAW_ECHO", firstSecret)
	const secondSecret = "other-image-secret"
	var mu sync.Mutex
	var uploads []string
	mockBank(t, func(req *http.Request) (*http.Response, error) {
		var body []byte
		if req.Body != nil {
			var err error
			body, err = io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
		}
		mu.Lock()
		uploads = append(uploads, string(body))
		mu.Unlock()
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	d := testDaemon(t)
	// The race detector sleeps for one second before the fixture exits.
	d.local.CloseGrace = 3 * time.Second
	path := filepath.Join(t.TempDir(), "history.db")
	cfg := Config{History: path, Bank: "http://bank.test/app", Upload: true, Required: true}
	var rawUpdates []json.RawMessage
	s, err := cfg.OpenACPSession(t.Context(), "image-session", harness.ACPSessionOptions{
		Harness: "fake", Dir: t.TempDir(), Model: "image", Via: d.local,
		OnRawUpdate: func(raw json.RawMessage) error {
			rawUpdates = append(rawUpdates, append(json.RawMessage(nil), raw...))
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := s.PromptWithImages(t.Context(), "inspect", []harness.ACPImage{
		{MIMEType: "image/test", Data: []byte(firstSecret)},
		{MIMEType: "image/other", Data: []byte(secondSecret)},
	})
	if err != nil || turn.Text != "answered" {
		t.Fatalf("image turn = %+v, %v", turn, err)
	}
	if turn, err = s.Prompt(t.Context(), "follow up without images"); err != nil || turn.Text != "answered" {
		t.Fatalf("later text turn = %+v, %v", turn, err)
	}
	entries := 0
	for _, candidates := range s.fingerprints {
		entries += len(candidates)
	}
	if entries != 4 {
		t.Fatalf("fingerprints for two images = %d, want 4", entries)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s.fingerprints != nil {
		t.Fatal("image fingerprints outlived the recorded session")
	}

	db, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	events := recordedEvents(t, db, "image-session")
	if len(events) != 6 || events[0].Role != "user" || events[0].Body != "inspect" ||
		events[1].Role != "tool call" || !strings.Contains(events[1].Body, "Echo") ||
		!strings.Contains(events[1].Body, "ordinary raw echo") || !strings.Contains(events[1].Body, "ordinary encoded echo") ||
		events[2].Role != "assistant" || events[2].Body != "answered" ||
		events[3].Role != "user" || events[3].Body != "follow up without images" ||
		events[4].Role != "tool call" || !strings.Contains(events[4].Body, "Later echo") ||
		events[5].Role != "assistant" || events[5].Body != "answered" {
		t.Fatalf("recorded image turns = %v", events)
	}
	traces := recordedTraces(t, db, "image-session", "acp")
	if len(traces) != 7 {
		t.Fatalf("recorded traces = %d, want 7", len(traces))
	}
	encodedFirst := base64.StdEncoding.EncodeToString([]byte(firstSecret))
	encodedSecond := base64.StdEncoding.EncodeToString([]byte(secondSecret))
	near := encodedFirst[:16] + "not-the-rest"
	rawEcho := "later raw: " + firstSecret + " and " + secondSecret + " and again " + firstSecret +
		" | later encoded: " + encodedFirst + " and " + encodedSecond + " and again " + encodedFirst + " | near match " + near
	redactedEcho := "later raw: [image omitted] and [image omitted] and again [image omitted]" +
		" | later encoded: [image omitted] and [image omitted] and again [image omitted] | near match " + near
	var recorded struct {
		Update struct {
			RawInput string `json:"rawInput"`
		} `json:"update"`
	}
	if err := json.Unmarshal(traces[5].Payload, &recorded); err != nil || recorded.Update.RawInput != redactedEcho {
		t.Fatalf("later rawInput = %q, %v; want %q", recorded.Update.RawInput, err, redactedEcho)
	}
	if !strings.Contains(events[4].Body, redactedEcho) {
		t.Fatalf("later event lost surrounding prose: %q", events[4].Body)
	}
	var callbackEcho string
	for _, raw := range rawUpdates {
		var update struct {
			Update struct {
				ToolCallID string `json:"toolCallId"`
				RawInput   string `json:"rawInput"`
			} `json:"update"`
		}
		if json.Unmarshal(raw, &update) == nil && update.Update.ToolCallID == "later-image-tool" {
			callbackEcho = update.Update.RawInput
		}
	}
	if callbackEcho != rawEcho {
		t.Fatalf("raw callback = %q, want original %q", callbackEcho, rawEcho)
	}
	var pending int
	if err := db.QueryRow("SELECT count(*) FROM events WHERE synced = FALSE").Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("events left out of the bank: %d, %v", pending, err)
	}
	var title string
	if err := db.QueryRow("SELECT title FROM sessions WHERE id='image-session'").Scan(&title); err != nil || title != "inspect" {
		t.Fatalf("recorded title = %q, %v", title, err)
	}
	var stored strings.Builder
	for _, event := range events {
		stored.WriteString(event.Body)
	}
	for _, trace := range traces {
		stored.Write(trace.Payload)
	}
	stored.WriteString(title)
	mu.Lock()
	stored.WriteString(strings.Join(uploads, "\n"))
	mu.Unlock()
	for _, secret := range []string{"raw-image-secret", secondSecret, encodedFirst, encodedSecond} {
		if strings.Contains(stored.String(), secret) {
			t.Fatalf("history or bank retained image bytes %q", secret)
		}
	}
	if !strings.Contains(stored.String(), near) {
		t.Fatalf("a same-prefix non-match was redacted: %q", stored.String())
	}
	mu.Lock()
	bankText := strings.Join(uploads, "\n")
	mu.Unlock()
	if !strings.Contains(bankText, "inspect") || !strings.Contains(bankText, "answered") ||
		!strings.Contains(bankText, "later raw: [image omitted]") || !strings.Contains(bankText, near) {
		t.Fatalf("bank did not receive the redacted text turns: %q", bankText)
	}
}

func TestOverlapFingerprint(t *testing.T) {
	var session RecordedSession
	payload := []byte(strings.Repeat("a", 16) + "b")
	session.rememberImage(payload)
	got, changed := redactImageText("a"+string(payload), session.fingerprints)
	if !changed || got != "a[image omitted]" {
		t.Fatalf("overlapping full match = %q, %v; want preserved prefix and one redacted span", got, changed)
	}
}

func TestNestedAndSmallFingerprints(t *testing.T) {
	var session RecordedSession
	for _, payload := range []string{"a", "abc", "abcdef"} {
		session.rememberImage([]byte(payload))
	}
	got, changed := redactImageText("a abcdef abc", session.fingerprints)
	if !changed || got != "[image omitted] [image omitted] [image omitted]" {
		t.Fatalf("nested matches = %q, %v", got, changed)
	}
}

// A title can follow an image turn, when only fingerprints remain.
func TestRecordedSessionImageTitles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(recallTurnEnv, "")
	t.Setenv("HARNESS_TEST_IMAGE_SUPPORT", "true")
	d := testDaemon(t)
	path := filepath.Join(t.TempDir(), "history.db")
	cfg := Config{History: path}
	opts := harness.ACPSessionOptions{Harness: "fake", Dir: t.TempDir(), Model: "image", Via: d.local}
	s, err := cfg.OpenACPSession(t.Context(), "image-title", opts)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	check := func(when string) {
		t.Helper()
		if err := s.record([]byte(`{"sessionId":"s1","update":{"sessionUpdate":"session_info_update","title":"c2VjcmV0"}}`)); err != nil {
			t.Fatal(err)
		}
		if title, source := titleOf(t, db, "image-title"); title != "inspect" || source != "" {
			t.Fatalf("title %s = %q (%s)", when, title, source)
		}
	}
	if _, err := s.PromptWithImages(t.Context(), "inspect", []harness.ACPImage{{MIMEType: "image/test", Data: []byte("secret")}}); err != nil {
		t.Fatal(err)
	}
	check("after the image turn")
	if _, err := s.Prompt(t.Context(), "again"); err != nil {
		t.Fatal(err)
	}
	check("after a later text turn")
	opts.ResumeID = s.ID
	_ = s.Close()
	if s, err = cfg.OpenACPSession(t.Context(), "image-title", opts); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	check("after resuming")
	const resumedImage = "resumed-image-fixture"
	if _, err := s.PromptWithImages(t.Context(), "again with image", []harness.ACPImage{{MIMEType: "image/test", Data: []byte(resumedImage)}}); err != nil {
		t.Fatal(err)
	}
	check("after another image on the resumed session")
	stored := recordedEvents(t, db, "image-title")
	for _, event := range stored {
		if strings.Contains(event.Body, resumedImage) || strings.Contains(event.Body, base64.StdEncoding.EncodeToString([]byte(resumedImage))) {
			t.Fatalf("resumed structured image data survived in %q", event.Body)
		}
	}
	for _, trace := range recordedTraces(t, db, "image-title", "acp") {
		if strings.Contains(string(trace.Payload), resumedImage) || strings.Contains(string(trace.Payload), base64.StdEncoding.EncodeToString([]byte(resumedImage))) {
			t.Fatalf("resumed structured image data survived in trace %s", trace.Payload)
		}
	}
}

func TestRecordedSessionImageValidation(t *testing.T) {
	for _, c := range []struct {
		name, support string
		images        []harness.ACPImage
	}{
		{name: "unsupported", support: "false", images: []harness.ACPImage{{MIMEType: "image/test", Data: []byte("secret")}}},
		{name: "missing MIME", support: "true", images: []harness.ACPImage{{Data: []byte("secret")}}},
		{name: "malformed MIME", support: "true", images: []harness.ACPImage{{MIMEType: "not a MIME", Data: []byte("secret")}}},
		{name: "non-image MIME", support: "true", images: []harness.ACPImage{{MIMEType: "text/plain", Data: []byte("secret")}}},
		{name: "missing data", support: "true", images: []harness.ACPImage{{MIMEType: "image/test"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv(recallTurnEnv, "")
			t.Setenv("HARNESS_TEST_IMAGE_SUPPORT", c.support)
			d := testDaemon(t)
			path := filepath.Join(t.TempDir(), "history.db")
			s, err := (Config{History: path}).OpenACPSession(t.Context(), "rejected", harness.ACPSessionOptions{Harness: "fake", Dir: t.TempDir(), Model: "image", Via: d.local})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.PromptWithImages(t.Context(), "never recorded", c.images); err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatalf("validation error = %v", err)
			}
			_ = s.Close()
			db, err := store.Open(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			for _, table := range []string{"events", "trace_events", "invocations"} {
				var count int
				if err := db.QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil || count != 0 {
					t.Fatalf("%s after rejected prompt = %d, %v", table, count, err)
				}
			}
		})
	}
}

func BenchmarkRedactImageDataMultiTurn(b *testing.B) {
	var session RecordedSession
	session.rememberImage([]byte("synthetic-image-payload"))
	near := base64.StdEncoding.EncodeToString([]byte("synthetic-image-payload"))[:16] + "not-the-rest"
	raw, err := json.Marshal(map[string]string{"text": strings.Repeat("ordinary prose "+near+" ; ", 128)})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if redactImageData(raw, session.fingerprints) == nil {
			b.Fatal("redaction dropped ordinary text")
		}
	}
}

func TestRecordedSessionPromptOverlap(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(recallTurnEnv, "")
	t.Setenv("HARNESS_TEST_IMAGE_SUPPORT", "true")
	d := testDaemon(t)
	path := filepath.Join(t.TempDir(), "history.db")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	s, err := (Config{History: path}).OpenACPSession(ctx, "overlap", harness.ACPSessionOptions{
		Harness: "fake", Dir: t.TempDir(), Model: "pause", Via: d.local,
		OnUpdate: func(update acp.SessionUpdate) {
			if chunk := update.AgentMessageChunk; chunk != nil && chunk.Content.Text != nil && chunk.Content.Text.Text == "model=" {
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	first := make(chan error, 1)
	go func() {
		_, err := s.Prompt(ctx, "first")
		first <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := s.Prompt(ctx, "second"); err == nil {
		t.Fatal("accepted an overlapping recorded prompt")
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	db, err := store.Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	events := recordedEvents(t, db, "overlap")
	finalReply := false
	for _, event := range events {
		if event.Body == "second" {
			t.Fatalf("overlapping prompt replaced the active turn: %v", event)
		}
		if event.Role == "assistant" && strings.Contains(event.Body, "model=pause") {
			finalReply = true
		}
	}
	if !finalReply {
		t.Fatalf("first turn's final reply was not preserved: %v", events)
	}
	var invocations int
	if err := db.QueryRow("SELECT count(*) FROM invocations").Scan(&invocations); err != nil || invocations != 1 {
		t.Fatalf("recorded invocations = %d, %v", invocations, err)
	}
}
