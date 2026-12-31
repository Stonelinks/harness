package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	"github.com/Stonelinks/harness/internal/store"
	"github.com/google/uuid"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

type sessionLaunch struct {
	scope        Scope
	readOnlyDirs []string
	*pb.Session
	invocation   int64
	extra        []string
	readAt       time.Time
	resumed      bool
	callback     pb.NativeClient
	deadline     time.Time    // remote native provider deadline, zero for unlimited
	saved, sent  nativePrefix // local commit and remote acknowledgement can differ
	captureErr   error
	sidecarTitle string // native metadata delivered separately from raw records
	// An ACP prefix can have different message boundaries from the native file.
	skipNative, firstSeq int64
}

// Session is the history search projection. Updated is Unix milliseconds.
type Session = store.SearchSessionsRow

var errNoHistory = errors.New("history is off (" + HistoryEnv + "=off), so there are no saved sessions")

func historyDB() (*sql.DB, error) { return FromEnv().historyDB() }

func (c Config) historyDB() (*sql.DB, error) {
	if c.History == "" {
		return nil, errNoHistory
	}
	if err := os.MkdirAll(filepath.Dir(c.History), 0700); err != nil {
		return nil, err
	}
	return store.Open(context.Background(), c.History)
}

// History returns matching recorded sessions, most recently active first.
func History(query string) ([]Session, error) {
	db, err := historyDB()
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	return store.New(db).SearchSessions(context.Background(), query)
}

// SessionDetails returns a session's delegation links, invocations and unredacted transcript.
func SessionDetails(id string) (json.RawMessage, error) {
	db, err := historyDB()
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	detail, err := store.New(db).SessionDetails(context.Background(), id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("unknown session %s", id)
	}
	return json.RawMessage(detail), err
}

// savedSession loads a recorded conversation to continue. safe can only
// lower the permissions it was started with.
func savedSession(ctx context.Context, queries *store.Queries, id string, safe bool) (*pb.Session, error) {
	s := &pb.Session{Id: id}
	err := queries.GetSession(ctx, s)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("unknown session %s", id)
	}
	if err != nil {
		return nil, err
	}
	if s.Native == "" {
		// A disconnected helper may have bound the provider ID only on the destination.
		native, err := queries.IsNative(ctx, id)
		if err != nil {
			return nil, err
		}
		if s.Host == "" || native == 0 {
			return nil, fmt.Errorf("session %s has no provider conversation to continue", id)
		}
	}
	// A turn imported into the isolated archive must never resume an older profile.
	s.Yolo = s.Yolo && !safe && !(&sessionLaunch{Session: s}).isolated()
	s.Updated = time.Now().UnixMilli()
	return s, nil
}

// SavedSession is the recorded conversation a delegation can continue.
func SavedSession(id string, safe bool) (*pb.Session, error) {
	db, err := historyDB()
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	return savedSession(context.Background(), store.New(db), id, safe)
}

// Resume continues a conversation with its original provider in its working
// directory: one-shot with a prompt, otherwise in the provider's TUI.
func (m Manifest) Resume(id, prompt string, safe, chrome bool, systemPrompt string, scope Scope, readOnlyDirs ...string) (code int, err error) {
	db, err := historyDB()
	if err != nil {
		return 1, err
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	queries := store.New(db)
	session, err := savedSession(ctx, queries, id, safe)
	if err != nil {
		return 1, err
	}
	if chrome && (session.Host != "" || session.Provider != harness.Claude) {
		return 1, errors.New("chrome is only supported for local Claude sessions")
	}
	if session.Host != "" {
		return 1, fmt.Errorf("session %s ran on %s: continue it there with a prompt: harness --continue %s \"prompt\"", id, session.Host, id)
	}
	r := sessionLaunch{Session: session, resumed: true, scope: scope, readOnlyDirs: readOnlyDirs}
	if err := r.loadOffsets(ctx, queries); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 1, err
	}
	record := &r
	r.invocation, err = startInvocation(ctx, db, r.Session, "resume", true)
	if err != nil {
		fmt.Fprintln(os.Stderr, "harness: history:", err)
	} else {
		defer func() { r.finishNative(db, code, err) }()
	}
	if r.Path == "" && r.scope != Unscoped {
		return 1, errors.New("safe ACP continuation is unavailable. Start a new --safe task")
	}
	if r.Path == "" {
		// ACP gives us a session ID, but only some adapters also keep a native file.
		r.Path, err = nativePath(providerHome(r.Provider, os.Environ()), r.Provider, r.Native)
		if err != nil {
			return 1, err
		}
		if r.Path == "" {
			return 1, errors.New("native conversation record unavailable")
		}
		if err := r.attachACP(ctx, queries); err != nil {
			fmt.Fprintln(os.Stderr, "harness: history:", err)
			record = nil
		}
	}
	return r.resumeNative(prompt, record, db, chrome, systemPrompt, m)
}

func (r *sessionLaunch) resumeNative(prompt string, record *sessionLaunch, db *sql.DB, chrome bool, systemPrompt string, m Manifest) (int, error) {
	if r.scope == Unscoped && r.isolated() {
		return 1, errors.New("an isolated conversation requires a one-shot --safe prompt")
	}
	if r.scope != Unscoped && (record == nil || r.firstSeq != 0 || r.skipNative != 0) {
		return 1, errors.New("safe continuation requires native history")
	}
	if m.NeedsACP(r.Provider) {
		return 1, errors.New("this manifest requires an ACP prompt")
	}
	if _, err := os.Stat(r.Path); err != nil {
		return 1, fmt.Errorf("native conversation: %w", err)
	}
	if _, err := os.Stat(r.Dir); err != nil {
		return 1, fmt.Errorf("session directory: %w", err)
	}
	flag := map[string]string{harness.Claude: "--resume", harness.Codex: "resume", harness.Kimi: "--session", harness.Antigravity: "--conversation"}[r.Provider]
	opts := harness.Options{Dir: r.Dir, Yolo: r.Yolo, Chrome: chrome, Extra: []string{flag, r.Native}, Prompt: prompt, SystemPrompt: systemPrompt}
	if r.Provider != harness.Antigravity {
		if r.scope != Unscoped {
			opts.MCP = ReadTools()
		} else {
			opts.MCP = m.Tools(r.Yolo)
		}
	}
	build, tui := TUICommand, prompt == ""
	if !tui {
		build = Command
	}
	c, err := build(harness.Resolution{Harness: r.Provider, Model: r.Model, Effort: r.Effort}, opts)
	if err != nil {
		return 1, err
	}
	c.Scope, c.readOnlyDirs = r.scope, r.readOnlyDirs
	return runLocal(c, tui, record, db)
}

// Freeze both offsets at the first ACP-to-native handoff. A later resume can
// then recover native writes missed by an interrupted launcher at the same seq.
func (r *sessionLaunch) attachACP(ctx context.Context, queries *store.Queries) error {
	prefix, _, err := readTranscript(r.Path, r.Provider)
	if err != nil {
		return err
	}
	err = queries.AttachACPResume(ctx, store.AttachACPResumeParams{Session: r.Id, Path: r.Path, NativeCount: int64(len(prefix))})
	if err != nil {
		return err
	}
	return r.loadOffsets(ctx, queries)
}

func (r *sessionLaunch) loadOffsets(ctx context.Context, queries *store.Queries) error {
	offsets, err := queries.GetACPResume(ctx, r.Id)
	if err != nil {
		return err
	}
	r.Path, r.skipNative, r.firstSeq = offsets.Path, offsets.NativeCount, offsets.NextSeq
	return nil
}

// open commits the invocation and its session together before starting the provider.
func (r *sessionLaunch) open(dir, kind string) (*sql.DB, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	db, err := historyDB()
	if err != nil {
		return nil, err
	}
	r.Dir, r.Updated = dir, time.Now().UnixMilli()
	if r.Id == "" {
		r.Id = uuid.NewString()
	}
	r.invocation, err = startInvocation(context.Background(), db, r.Session, kind, r.resumed)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// Retry only BEGIN IMMEDIATE. With the store's five-second busy timeout,
// two attempts plus backoff take about ten seconds within the caller's deadline.
func beginHistoryTx(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	tx, err := db.BeginTx(ctx, nil)
	if busy, ok := errors.AsType[*sqlite.Error](err); !ok || busy.Code()&0xff != sqlite3.SQLITE_BUSY {
		return tx, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(100 * time.Millisecond):
		return db.BeginTx(ctx, nil)
	}
}

func startInvocation(ctx context.Context, db *sql.DB, session *pb.Session, kind string, resumed bool) (int64, error) {
	tx, err := beginHistoryTx(ctx, db)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	id, err := insertInvocation(ctx, tx, session, kind, resumed)
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

func insertInvocation(ctx context.Context, tx *sql.Tx, session *pb.Session, kind string, resumed bool) (int64, error) {
	q := store.New(tx)
	if !resumed {
		if err := q.CreateSession(ctx, session); err != nil {
			return 0, err
		}
	}
	return q.StartInvocation(ctx, &pb.Invocation{Session: session.Id, Kind: kind, StartedAt: session.Updated})
}

func finishInvocation(db *sql.DB, id int64, outcome string, code *int64) {
	ctx := context.Background()
	if outcome == "cancelled" || outcome == "timed_out" {
		// Give cancellation a chance to reach history without another full busy wait.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Second)
		defer cancel()
	}
	now := time.Now().UnixMilli()
	tx, err := beginHistoryTx(ctx, db)
	if err == nil {
		defer func() { _ = tx.Rollback() }()
		err = store.New(tx).FinishInvocation(ctx, &pb.Invocation{Id: id, FinishedAt: &now, Outcome: &outcome, ExitCode: code})
		if err == nil {
			err = tx.Commit()
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "harness: history:", err)
	}
}

// follow polls for process ownership until bound, then reads only that transcript.
func (r *sessionLaunch) follow(db *sql.DB, root string, process *os.Process, started time.Time) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	config := FromEnv()
	config.Upload = config.Upload && r.callback == nil
	finishUpload := config.backgroundUploads(db)
	go func() {
		defer close(done)
		delay := 200 * time.Millisecond
		for {
			if r.Native == "" {
				id := ownedSession(root, r.Provider, process.Pid, started)
				// Wait may have reaped the child while we were reading its descriptors.
				if id != "" && process.Signal(syscall.Signal(0)) == nil {
					r.Native = id
					if r.callback != nil {
						// Preserve ownership even if the connection drops before the first write.
						if err := saveUpdate(context.Background(), db, r.Id, &pb.Update{Native: id}); err != nil {
							fmt.Fprintln(os.Stderr, "harness: history:", err)
						}
					}
				}
			}
			_ = r.capture(db, root) // transient reads retry while the provider is writing
			if r.Path != "" {
				delay = 4 * time.Second
			} else if time.Since(started) > 10*time.Second {
				delay = time.Second
			}
			select {
			case <-time.After(delay):
			case <-stop:
				// The process has exited. Only use an identity established while it ran.
				r.readAt = time.Time{}
				if err := r.capture(db, root); err != nil {
					r.captureErr = err
					fmt.Fprintln(os.Stderr, "harness: history:", err)
				} else if r.Path == "" {
					fmt.Fprintln(os.Stderr, "harness: native conversation record unavailable for", r.Id)
				}
				return
			}
		}
	}()
	return func() { close(stop); <-done; finishUpload() }
}
