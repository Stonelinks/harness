package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	"github.com/Stonelinks/harness/internal/sshremote"
	"github.com/Stonelinks/harness/internal/store"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// IsNative checks the original launch, independent of subsequent resume attempts.
func IsNative(id string) (bool, error) {
	db, err := historyDB()
	if err != nil {
		return false, err
	}
	defer func() { _ = db.Close() }()
	native, err := store.New(db).IsNative(context.Background(), id)
	return native != 0, err
}

const nativeTimeoutHeader = "harness-timeout-ns"

type nativeReceiver struct {
	pb.UnimplementedNativeServer
	mu sync.Mutex
	db *sql.DB
	sessionLaunch
}

// NativeCallback owns one invocation's history and memory on the SSH caller.
// Call finish even when provisioning or starting ssh fails. It returns the ID only if the callback recorded the invocation.
func NativeCallback(ctx context.Context, host string, saved *pb.Session, yolo bool) (id string, path string, flags []string, finish func(int, error) (string, error), err error) {
	if err := sshremote.Validate(host); err != nil {
		return "", "", nil, nil, err
	}
	if FromEnv().History == "" {
		return "", "", nil, nil, fmt.Errorf("%s=off: a native run on %s needs a recorded session. Use harness delegate --on %s for an unrecorded turn", HistoryEnv, host, host)
	}
	db, err := historyDB()
	if err != nil {
		return "", "", nil, nil, err
	}
	defer func() {
		if err != nil {
			_ = db.Close()
		}
	}()
	r := &nativeReceiver{db: db}
	r.deadline, _ = ctx.Deadline()
	r.Session = &pb.Session{Id: uuid.NewString(), Host: host, Yolo: yolo}
	if saved != nil {
		q := store.New(db)
		r.Session, err = savedSession(ctx, q, saved.Id, !saved.Yolo)
		if err != nil {
			return "", "", nil, nil, err
		}
		native, err := q.IsNative(ctx, saved.Id)
		if err != nil {
			return "", "", nil, nil, err
		}
		if native == 0 || r.Host != host || saved.Host != host || saved.Yolo != r.Yolo || yolo != r.Yolo {
			return "", "", nil, nil, errors.New("invalid remote native continuation")
		}
		r.resumed = true
	}
	config := FromEnv()
	id = r.Id // Open can replace r.Session once the server starts.
	path, flags, stop, err := openCallback(id, config.Search, func(server *grpc.Server) { pb.RegisterNativeServer(server, r) })
	if err != nil {
		return "", "", nil, nil, err
	}
	uploads := config.backgroundUploads(db)
	return id, path, flags, func(code int, runErr error) (string, error) {
		stop()
		r.mu.Lock()
		defer r.mu.Unlock()
		defer func() { _ = db.Close() }()
		defer uploads()
		if r.invocation != 0 {
			r.finishNative(db, code, runErr)
			return r.Id, runErr
		}
		if runErr == nil && code == 0 {
			return "", errors.New("remote helper did not open its session")
		}
		return "", runErr
	}, nil
}

// Open binds the destination's resolved command to our ID before it can start.
func (r *nativeReceiver) Open(ctx context.Context, req *pb.NativeStart) (*pb.NativeAck, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := req.GetSession()
	if r.invocation != 0 || s == nil || s.Id != r.Id || s.Yolo != r.Yolo || s.Host != "" || s.ParentSessionId != nil ||
		!filepath.IsAbs(s.Dir) || s.Path != "" || (s.Native != "" && !validNativeID(s.Provider, s.Native)) {
		return nil, errors.New("invalid native session")
	}
	switch s.Provider {
	case harness.Claude, harness.Codex, harness.Kimi, harness.Antigravity:
	default:
		return nil, errors.New("unknown native provider")
	}
	if r.resumed {
		if s.Provider != r.Provider || s.Dir != r.Dir || s.Model != r.Model || s.Effort != r.Effort ||
			s.Native == "" || (r.Native != "" && r.Native != s.Native) {
			return nil, errors.New("native session changed on resume")
		}
	} else {
		if s.Native != "" && (s.Provider != harness.Claude || s.Native != r.Id) {
			return nil, errors.New("unexpected initial provider ID")
		}
		title, source := s.Title, s.TitleSource
		s.Host, s.Title, s.TitleSource = r.Host, shortTitle(title), ""
		if source == titleExplicit {
			if err := setTitle(s, title); err != nil {
				return nil, err
			}
		}
		r.Session = s
	}
	if !r.deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, r.deadline)
		defer cancel()
	}
	// Retry only BEGIN IMMEDIATE. Two five-second busy waits fit the 15s Open RPC.
	tx, err := r.db.BeginTx(ctx, nil)
	if busy, ok := errors.AsType[*sqlite.Error](err); ok && busy.Code()&0xff == sqlite3.SQLITE_BUSY {
		tx, err = r.db.BeginTx(ctx, nil)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if r.resumed && r.Native == "" {
		if err := store.New(tx).SetSessionNativeID(ctx, s); err != nil {
			return nil, err
		}
	}
	r.Updated = time.Now().UnixMilli()
	invocation, err := insertInvocation(ctx, tx, r.Session, r.nativeKind(req.Tui), r.resumed)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	r.Native = s.Native
	r.invocation = invocation
	if !req.Tui && !r.deadline.IsZero() {
		ns := max(0, time.Until(r.deadline).Nanoseconds())
		if err := grpc.SetHeader(ctx, metadata.Pairs(nativeTimeoutHeader, strconv.FormatInt(ns, 10))); err != nil {
			return nil, err
		}
	}
	return &pb.NativeAck{}, nil
}

func (r *nativeReceiver) Sync(_ context.Context, req *pb.NativeSnapshot) (*pb.NativeAck, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.invocation == 0 || req.Session != r.Id || !validNativeID(r.Provider, req.Native) ||
		(r.Native != "" && req.Native != r.Native) || !filepath.IsAbs(req.Path) || (r.Path != "" && req.Path != r.Path) {
		return nil, errors.New("invalid native transcript identity")
	}
	// Each reread starts at zero. Later batches must follow the last commit.
	first := r.firstSeq
	if len(req.Events) > 0 && req.Events[0].GetSeq() == 0 {
		first = 0
	}
	for i, e := range req.Events {
		if e == nil || e.Session != r.Id || e.Seq != first+int64(i) || e.Body == "" {
			return nil, errors.New("invalid native event")
		}
		switch e.Role {
		case "user", "assistant", "tool call", "tool result":
		default:
			return nil, errors.New("invalid native role")
		}
	}
	for i, e := range req.Traces {
		if e == nil || e.Session != r.Id || e.Source != req.Path || e.Seq < 0 || (i > 0 && e.Seq <= req.Traces[i-1].Seq) {
			return nil, errors.New("invalid native trace")
		}
	}
	r.Native, r.firstSeq = req.Native, first
	r.sidecarTitle = clipTitle(req.ProviderTitle)
	if err := r.save(r.db, req.Path, req.Events, req.Traces); err != nil {
		return nil, err
	}
	r.Path = req.Path
	r.firstSeq += int64(len(req.Events))
	return &pb.NativeAck{}, nil
}

// A provider may revise an earlier entry. Skip an acknowledged prefix only
// when its source records still match. Resume and failed transfers replay it.
type nativePrefix struct {
	events, traces int
	digest         []byte
	title          string
}

func (r *sessionLaunch) sendChanges(path string, events transcript, raw []*pb.TraceEvent) error {
	previous := r.sent
	r.sent = nativePrefix{}
	h := sha256.New()
	start, offset := 0, 0
	for i, e := range raw {
		if i == previous.traces && previous.events <= len(events) && bytes.Equal(h.Sum(nil), previous.digest) {
			start, offset = previous.events, i
		}
		h.Write(binary.AppendVarint(nil, e.Seq))
		h.Write(binary.AppendUvarint(nil, uint64(len(e.Payload))))
		h.Write(e.Payload)
	}
	digest := h.Sum(nil)
	if len(raw) == previous.traces && bytes.Equal(digest, previous.digest) {
		if r.sidecarTitle == previous.title {
			r.sent = previous
			return nil
		}
		// Only the separate session metadata changed.
		start, offset = len(events), len(raw)
	}
	if err := r.syncNative(path, events[start:], raw[offset:], maxRecordSize); err != nil {
		return err
	}
	r.sent = nativePrefix{len(events), len(raw), digest, r.sidecarTitle}
	return nil
}

// Bound each RPC, not the length of the conversation. A dropped batch is
// recovered by replaying the file with the same event and trace keys.
func (r *sessionLaunch) syncNative(path string, events transcript, raw []*pb.TraceEvent, limit int) error {
	batch := &pb.NativeSnapshot{Session: r.Id, Native: r.Native, Path: path, Events: events, Traces: raw, ProviderTitle: r.sidecarTitle}
	if proto.Size(batch) > limit {
		if len(events)+len(raw) < 2 {
			return errors.New("native record exceeds callback size limit")
		}
		// Split at the midpoint in the concatenated sequence of events and traces.
		n := (len(events) + len(raw)) / 2
		i, j := min(n, len(events)), max(0, n-len(events))
		if err := r.syncNative(path, events[:i], raw[:j], limit); err != nil {
			return err
		}
		return r.syncNative(path, events[i:], raw[j:], limit)
	}
	deadline := time.Now().Add(15 * time.Second)
	if !r.deadline.IsZero() && r.deadline.Before(deadline) {
		// The caller keeps the SSH forward open briefly for a final snapshot.
		deadline = r.deadline.Add(time.Second)
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	_, err := r.callback.Sync(ctx, batch)
	return err
}

// UseNativeRecall routes only recall over the reverse forward. Delegation
// continues to use the destination's daemon.
func UseNativeRecall(id, path string) error {
	if uuid.Validate(id) != nil || !filepath.IsAbs(path) {
		return errors.New("invalid native callback")
	}
	return os.Setenv(recallTurnEnv, id+"@"+path)
}

// RunNativeCallback launches the destination's resolved provider under the caller's ID.
func RunNativeCallback(c *Cmd, tui bool, id, path string) (int, error) {
	defer c.Cleanup()
	if c.record == nil {
		return 1, errors.New("native callback requires a recorded command")
	}
	r := *c.record
	r.Session = proto.CloneOf(r.Session)
	r.Id = id
	dir, err := filepath.Abs(c.Dir)
	if err != nil {
		return 1, err
	}
	r.Dir = dir
	if r.presetClaudeID() {
		r.Native = id
	}
	c.session = id
	return r.runCallback(c, tui, "", path)
}

// ResumeNativeCallback reopens the provider record on the destination, even
// when the last connection ended before the caller learned its native ID.
func ResumeNativeCallback(saved *pb.Session, prompt, path string, scope Scope, readOnlyDirs ...string) (int, error) {
	if saved == nil {
		return 1, errors.New("missing native session")
	}
	r := sessionLaunch{Session: saved, resumed: true, scope: scope, readOnlyDirs: readOnlyDirs}
	return r.runCallback(nil, prompt == "", prompt, path)
}

func (r *sessionLaunch) runCallback(c *Cmd, tui bool, prompt, path string) (code int, err error) {
	if uuid.Validate(r.Id) != nil || !filepath.IsAbs(path) {
		return 1, errors.New("invalid native callback")
	}
	// Keep imported records out of the destination's normal upload queue.
	db, err := (Config{History: filepath.Join(stateDir(), "native.db")}).historyDB()
	if err != nil {
		return 1, err
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	if r.resumed {
		saved := r.Session
		r.Session, err = savedSession(ctx, store.New(db), saved.Id, !saved.Yolo)
		if err != nil {
			return 1, err
		}
		if r.scope != Unscoped && !r.isolated() {
			return 1, errors.New("a remote safe continuation requires a session started with the same isolation")
		}
		if saved.Native != "" && saved.Native != r.Native {
			return 1, errors.New("native provider ID changed")
		}
	}
	conn, err := dialDaemon("unix:" + path)
	if err != nil {
		return 1, err
	}
	defer func() { _ = conn.Close() }()
	r.callback = pb.NewNativeClient(conn)
	r.Updated = time.Now().UnixMilli()
	r.invocation, err = startInvocation(db, r.Session, r.nativeKind(tui), r.resumed)
	if err != nil {
		return 1, err
	}
	defer func() { r.finishNative(db, code, err) }()
	session := proto.CloneOf(r.Session)
	session.Path = ""
	openCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var header metadata.MD
	if _, err := r.callback.Open(openCtx, &pb.NativeStart{Session: session, Tui: tui}, grpc.Header(&header)); err != nil {
		return 1, fmt.Errorf("open native callback: %w", err)
	}
	if values := header.Get(nativeTimeoutHeader); !tui && len(values) > 0 {
		ns, err := strconv.ParseInt(values[0], 10, 64)
		if err != nil || ns < 0 || len(values) != 1 {
			return 1, errors.New("invalid native timeout")
		}
		r.deadline = time.Now().Add(time.Duration(ns))
	}
	if r.resumed {
		if err := r.capture(db, providerHome(r.Provider, os.Environ())); err != nil {
			return 1, err
		}
		code, err = r.resumeNative(prompt, r, db, false, "", Manifest{})
	} else {
		code, err = runLocal(c, tui, r, db)
	}
	if code == 0 && err == nil && r.captureErr != nil {
		return 1, r.captureErr
	}
	return code, err
}
