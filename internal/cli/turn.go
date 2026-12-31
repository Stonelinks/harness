package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	"github.com/Stonelinks/harness/internal/store"
	acp "github.com/coder/acp-go-sdk"
	"github.com/google/uuid"
)

func newSession(res harness.Resolution, dir, prompt string, yolo bool) *pb.Session {
	return &pb.Session{Provider: harness.CanonicalID(res.Harness), Dir: dir, Model: res.Model, Effort: res.Effort, Title: shortTitle(prompt), Yolo: yolo}
}

func newTurn(res harness.Resolution, dir, prompt string, yolo bool) *pb.Start {
	s := newSession(res, dir, prompt, yolo)
	s.Id, s.Updated = uuid.NewString(), time.Now().UnixMilli()
	return &pb.Start{Session: s, Prompt: prompt}
}

type emitUpdate func(*pb.Update) error

// The caller owns history for both a local turn and a delegation. The daemon
// can run a provider without opening a database.
// A resumed turn extends the session's saved transcript.
func recordTurn(ctx context.Context, start *pb.Start, resumed bool, observe func(*pb.Update), run func(emitUpdate) (acp.StopReason, error)) (harness.ACPReply, error) {
	return FromEnv().recordTurn(ctx, start, resumed, observe, run)
}

func (c Config) recordTurn(ctx context.Context, start *pb.Start, resumed bool, observe func(*pb.Update), run func(emitUpdate) (acp.StopReason, error)) (reply harness.ACPReply, err error) {
	var db *sql.DB
	var stop acp.StopReason
	var base store.NextSeqsRow
	archive, recordErr := c.historyDB()
	if recordErr == nil {
		defer func() { _ = archive.Close() }()
		if resumed {
			base, recordErr = store.New(archive).NextSeqs(ctx, start.Session.Id)
		}
		var id int64
		if recordErr == nil {
			id, recordErr = startInvocation(ctx, archive, start.Session, "acp", resumed)
		}
		if recordErr == nil {
			db = archive
			defer func() { finishInvocation(db, id, acpOutcome(stop, err, ctx.Err()), nil) }()
			defer c.backgroundUploads(db)()
		}
	}
	if recordErr != nil && !errors.Is(recordErr, errNoHistory) {
		if ctx.Err() != nil {
			return reply, ctx.Err()
		}
		fmt.Fprintln(os.Stderr, "harness: history:", recordErr)
	}

	var text strings.Builder
	stop, err = run(func(u *pb.Update) error {
		// The agent numbers each turn from zero. Saved events keep their place.
		if u.Append != nil {
			u.Append.Seq += base.Event
		}
		for _, e := range u.Replace {
			if e != nil {
				e.Seq += base.Event
			}
		}
		if u.Trace != nil {
			u.Trace.Seq += base.Trace
		}
		if db != nil {
			if err := saveUpdate(ctx, db, start.Session.Id, u); err != nil {
				return err
			}
		}
		if u.Native != "" {
			reply.Session = u.Native
		}
		if e := u.Append; e != nil {
			text.WriteString(e.Body)
		}
		if observe != nil {
			observe(u)
		}
		return nil
	})
	reply.Text = text.String()
	return reply, err
}

// Save a complete provider notification atomically, including its original
// bytes. Record identities are checked against the turn opened by this caller.
func saveUpdate(ctx context.Context, db *sql.DB, id string, u *pb.Update) error {
	tx, err := beginHistoryTx(ctx, db)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := writeUpdate(ctx, store.New(tx), id, u); err != nil {
		return err
	}
	return tx.Commit()
}

func writeUpdate(ctx context.Context, q *store.Queries, id string, u *pb.Update) error {
	if u.Native != "" {
		if err := q.SetSessionNativeID(ctx, &pb.Session{Id: id, Native: u.Native}); err != nil {
			return err
		}
	}
	if e := u.Trace; e != nil {
		if e.Session != id || e.Source != "acp" || e.Seq < 0 {
			return errors.New("invalid trace identity")
		}
		if err := q.SaveTraceEvent(ctx, e); err != nil {
			return err
		}
	}
	if e := u.Append; e != nil {
		if e.Session != id || e.Role != "assistant" || e.Seq < 0 {
			return errors.New("invalid assistant event")
		}
		if err := q.AppendEvent(ctx, e); err != nil {
			return err
		}
	}
	for _, e := range u.Replace {
		if e == nil || e.Session != id || e.Seq < 0 {
			return errors.New("invalid transcript event")
		}
		var err error
		if e.Body == "" {
			err = q.DeleteEvent(ctx, e)
		} else {
			_, err = q.SaveEvent(ctx, e)
		}
		if err != nil {
			return err
		}
	}
	if u.Append != nil || len(u.Replace) > 0 {
		if err := q.TouchSession(ctx, &pb.Session{Id: id, Updated: time.Now().UnixMilli()}); err != nil {
			return err
		}
	}
	if u.Title != "" {
		if err := saveProviderTitle(ctx, q, id, u.Title); err != nil {
			return err
		}
	}
	return nil
}
