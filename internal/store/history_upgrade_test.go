package store

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"testing"

	pb "github.com/Stonelinks/harness/harness/v1"

	"github.com/pressly/goose/v3"
)

// Seed the previous release's on-disk schema using SQL, then reopen it through
// the current store. This catches incompatible changes on either side of codegen.
func TestVersionFiveHistory(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "history.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	schema, err := fs.Sub(migrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	migrator, err := goose.NewProvider(goose.DialectSQLite3, old, schema)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrator.UpTo(ctx, 5); err != nil {
		t.Fatal(err)
	}
	_, err = old.Exec(`INSERT INTO sessions VALUES ('s','codex','/work','seed','m','high',0,'native','/log',123,NULL);
INSERT INTO invocations(session,kind,started_at) VALUES ('s','run',42);
INSERT INTO events VALUES ('s',0,'user','find me',0);
INSERT INTO acp_resume VALUES ('s','/native',3,7);
INSERT INTO trace_events VALUES ('s','acp',0,X'00FF');
INSERT INTO remotes VALUES ('host','["-o","ProxyCommand=ssh other wsl"]',42);`)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	q := New(db)
	found, err := q.SearchSessions(ctx, "find me")
	if err != nil || len(found) != 1 || found[0].ID != "s" {
		t.Fatalf("search: %v, %v", found, err)
	}
	session := &pb.Session{Id: "s"}
	if err := q.GetSession(ctx, session); err != nil || session.Provider != "codex" || session.Dir != "/work" || session.Path != "/log" || session.Updated != 123 || session.ParentSessionId != nil || session.Host != "" || session.Title != "seed" || session.TitleSource != "" {
		t.Fatalf("session: %+v, %v", session, err)
	}
	resume, err := q.GetACPResume(ctx, session.Id)
	if err != nil || resume.Path != "/native" || resume.NativeCount != 3 || resume.NextSeq != 7 {
		t.Fatalf("resume: %+v, %v", resume, err)
	}
	var finished, exit sql.NullInt64
	var payload []byte
	if err := db.QueryRow("SELECT i.finished_at, i.exit_code, t.payload FROM invocations i JOIN trace_events t ON t.session=i.session").Scan(&finished, &exit, &payload); err != nil || finished.Valid || exit.Valid || string(payload) != "\x00\xff" {
		t.Fatalf("invocation/trace: %v %v %x %v", finished, exit, payload, err)
	}
	events, err := q.PendingEvents(ctx)
	if err != nil || len(events) != 1 || events[0].Body != "find me" {
		t.Fatalf("pending events: %v %v", events, err)
	}
	if err := q.AcknowledgeEvent(ctx, events[0]); err != nil {
		t.Fatal(err)
	}
	zero, at := int64(0), int64(43)
	if err := q.FinishInvocation(ctx, &pb.Invocation{Id: 1, FinishedAt: &at, ExitCode: &zero}); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT exit_code FROM invocations WHERE id=1").Scan(&exit); err != nil || !exit.Valid || exit.Int64 != 0 {
		t.Fatalf("zero exit: %v %v", exit, err)
	}
	hosts, err := q.ListRemotes(ctx)
	if err != nil || len(hosts) != 1 || hosts[0].SshArgs != `["-o","ProxyCommand=ssh other wsl"]` {
		t.Fatalf("remote args: %v %v", hosts, err)
	}
}
