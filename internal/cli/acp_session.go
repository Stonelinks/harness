package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"sync"
	"time"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	"github.com/Stonelinks/harness/internal/store"
)

// RecordedSession is a long-lived ACP session whose prompts are recorded in
// history under one caller-chosen session ID and delivered to the bank, as the
// CLI's own turns are.
type RecordedSession struct {
	*harness.ACPSession
	c          Config
	id         string
	opts       harness.ACPSessionOptions
	db         *sql.DB
	stopUpload func()

	mu   sync.Mutex
	turn *acpEvents // the prompt in flight, or nil
	base store.NextSeqsRow
}

// OpenACPSession opens an ACP session as the configuration says: the bank is
// checked first when required, a local agent gets the recall tool, and every
// prompt is recorded under id, or under the provider's session ID when id is
// empty. Opening again with the same id, as a caller that reopens a session per
// turn does, extends that session's history.
func (c Config) OpenACPSession(ctx context.Context, id string, opts harness.ACPSessionOptions) (*RecordedSession, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if err := c.RequireMemory(ctx); err != nil {
		return nil, err
	}
	_, local := opts.Via.(harness.Local)
	if _, own := opts.MCP["harness"]; c.Recall && !own && (opts.Via == nil || local) {
		server, err := c.RecallServer()
		if err != nil {
			return nil, err
		}
		servers := map[string]harness.Server{"harness": server}
		maps.Copy(servers, opts.MCP)
		opts.MCP = servers
	}
	dir, err := filepath.Abs(opts.Dir)
	if err != nil {
		return nil, err
	}
	s := &RecordedSession{c: c, id: id, opts: opts, stopUpload: func() {}}
	s.opts.Dir = dir
	if c.History != "" {
		if s.db, err = c.historyDB(); err != nil {
			return nil, err
		}
		s.stopUpload = c.backgroundUploads(s.db)
	}
	onRaw := opts.OnRawUpdate
	opts.OnRawUpdate = func(raw json.RawMessage) error {
		if err := s.record(raw); err != nil {
			return err
		}
		if onRaw != nil {
			return onRaw(raw)
		}
		return nil
	}
	if s.ACPSession, err = harness.OpenACPSession(ctx, opts); err != nil {
		s.stopUpload()
		if s.db != nil {
			_ = s.db.Close()
		}
		return nil, err
	}
	if s.id == "" {
		s.id = s.ID
	}
	return s, nil
}

// Prompt sends text and records the turn, its outcome and what the agent said.
func (s *RecordedSession) Prompt(ctx context.Context, text string) (turn harness.ACPTurn, err error) {
	if s.db == nil {
		return s.ACPSession.Prompt(ctx, text)
	}
	invocation, err := s.begin(ctx, text)
	if err != nil {
		return harness.ACPTurn{}, err
	}
	defer func() {
		s.mu.Lock()
		s.turn = nil
		s.mu.Unlock()
		finishInvocation(s.db, invocation, acpOutcome(turn.StopReason, err, ctx.Err()), nil)
	}()
	return s.ACPSession.Prompt(ctx, text)
}

// begin creates the session on its first prompt and records the prompt.
func (s *RecordedSession) begin(ctx context.Context, text string) (int64, error) {
	q := store.New(s.db)
	err := q.GetSession(ctx, &pb.Session{Id: s.id})
	resumed := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	session := newSession(harness.Resolution{Harness: s.opts.Harness, Model: s.opts.Model, Effort: s.opts.Effort}, s.opts.Dir, text, false)
	session.Id, session.Updated = s.id, time.Now().UnixMilli()
	invocation, err := startInvocation(s.db, session, "acp", resumed)
	if err != nil {
		return 0, err
	}
	base, err := q.NextSeqs(ctx, s.id)
	if err != nil {
		return 0, err
	}
	h := &acpEvents{session: s.id}
	u := &pb.Update{Native: s.ID, Replace: []*pb.Event{h.event(h.sequence(), "user", text)}}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turn, s.base = h, base
	return invocation, s.save(u)
}

// record saves an update that arrives while a prompt is in flight.
func (s *RecordedSession) record(raw json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turn == nil {
		return nil
	}
	if u := s.turn.update(raw); u != nil {
		return s.save(u)
	}
	return nil
}

// save numbers u after the session's saved events, as recordTurn does.
func (s *RecordedSession) save(u *pb.Update) error {
	if u.Append != nil {
		u.Append.Seq += s.base.Event
	}
	for _, e := range u.Replace {
		if e != nil {
			e.Seq += s.base.Event
		}
	}
	if u.Trace != nil {
		u.Trace.Seq += s.base.Trace
	}
	return saveUpdate(s.db, s.id, u)
}

// Close ends the session, then gives recorded turns a bounded chance to reach
// the bank.
func (s *RecordedSession) Close() error {
	err := s.ACPSession.Close()
	s.stopUpload()
	s.stopUpload = func() {}
	if s.db != nil {
		_ = s.db.Close()
		s.db = nil
	}
	return err
}
