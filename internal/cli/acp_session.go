package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Stonelinks/harness"
	wire "github.com/Stonelinks/harness/acp"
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
	title      string // labels the history row the first prompt creates
	opts       harness.ACPSessionOptions
	db         *sql.DB
	stopUpload func()

	mu         sync.Mutex
	turn       *acpEvents // the prompt in flight, or nil
	base       store.NextSeqsRow
	redactions []string
	sentImages bool // the current session has had image input
}

// OpenACPSession opens an ACP session as the configuration says: the bank is
// checked first when required, a local agent gets the recall tool, and every
// prompt is recorded under id, or under the provider's session ID when id is
// empty. Opening again with the same id, as a caller that reopens a session per
// turn does, extends that session's history.
func (c Config) OpenACPSession(ctx context.Context, id string, opts harness.ACPSessionOptions) (*RecordedSession, error) {
	return c.OpenACPSessionWithTitle(ctx, id, opts, "")
}

// OpenACPSessionWithTitle is OpenACPSession with a label for the session its
// first prompt records. A session already in history keeps its title, and an
// empty title derives one.
func (c Config) OpenACPSessionWithTitle(ctx context.Context, id string, opts harness.ACPSessionOptions, title string) (*RecordedSession, error) {
	if title != "" {
		var err error
		if title, err = CleanTitle(title); err != nil {
			return nil, err
		}
	}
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
	s := &RecordedSession{c: c, id: id, title: title, opts: opts, stopUpload: func() {}}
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
	s.mu.Lock() // a title update can already be reading the ID
	if s.id == "" {
		s.id = s.ID
	}
	s.mu.Unlock()
	return s, nil
}

// Prompt sends text and records the turn, its outcome and what the agent said.
func (s *RecordedSession) Prompt(ctx context.Context, text string) (harness.ACPTurn, error) {
	return s.PromptWithImages(ctx, text, nil)
}

// PromptWithImages validates and rejects image prompts before recording, then
// uses the same turn path as Prompt.
func (s *RecordedSession) PromptWithImages(ctx context.Context, text string, images []harness.ACPImage) (turn harness.ACPTurn, err error) {
	if len(images) > 0 {
		if err := ctx.Err(); err != nil {
			return harness.ACPTurn{}, err
		}
		if !s.SupportsImages() {
			return harness.ACPTurn{}, errors.New("ACP provider does not support image prompts")
		}
		if err := wire.ValidateImages(images); err != nil {
			return harness.ACPTurn{}, err
		}
	}
	if s.db == nil {
		return s.ACPSession.PromptWithImages(ctx, text, images)
	}
	invocation, err := s.begin(ctx, text, images)
	if err != nil {
		return harness.ACPTurn{}, err
	}
	defer func() {
		s.mu.Lock()
		s.turn, s.redactions = nil, nil
		s.mu.Unlock()
		finishInvocation(s.db, invocation, acpOutcome(turn.StopReason, err, ctx.Err()), nil)
	}()
	return s.ACPSession.PromptWithImages(ctx, text, images)
}

// begin creates the session on its first prompt and records the prompt.
func (s *RecordedSession) begin(ctx context.Context, text string, images []harness.ACPImage) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turn != nil {
		return 0, errors.New("ACP session already has a prompt in progress")
	}
	q := store.New(s.db)
	err := q.GetSession(ctx, &pb.Session{Id: s.id})
	resumed := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	session := newSession(harness.Resolution{Harness: s.opts.Harness, Model: s.opts.Model, Effort: s.opts.Effort}, s.opts.Dir, text, false)
	if s.title != "" {
		session.Title, session.TitleSource = s.title, titleExplicit
	}
	session.Id, session.Updated = s.id, time.Now().UnixMilli()
	invocation, err := startInvocation(s.db, session, "acp", resumed)
	if err != nil {
		return 0, err
	}
	base, err := q.NextSeqs(ctx, s.id)
	if err != nil {
		return 0, err
	}
	h := &acpEvents{session: s.id, systemPrompt: s.opts.SystemPrompt}
	u := &pb.Update{Native: s.ID, Replace: []*pb.Event{h.event(h.sequence(), "user", text)}}
	s.turn, s.base = h, base
	s.sentImages = s.sentImages || len(images) > 0
	for _, image := range images {
		s.redactions = append(s.redactions, string(image.Data), base64.StdEncoding.EncodeToString(image.Data))
	}
	if err := s.save(u); err != nil {
		s.turn, s.redactions = nil, nil
		return 0, err
	}
	return invocation, nil
}

// record saves an update that arrives while a prompt is in flight.
// Between prompts it saves only a title, which can follow the turn it names.
// After image input it skips that too: the bytes to redact are no longer held.
func (s *RecordedSession) record(raw json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turn == nil {
		// A resumed session may have had image input in another process.
		if s.db == nil || s.sentImages || s.opts.ResumeID != "" {
			return nil
		}
		if u := (&acpEvents{systemPrompt: s.opts.SystemPrompt}).update(raw); u != nil && u.Title != "" {
			// Optional metadata should never cancel an idle agent.
			_ = saveUpdate(s.db, s.id, &pb.Update{Title: u.Title})
		}
		return nil
	}
	if u := s.turn.update(redactImageData(raw, s.redactions)); u != nil {
		if s.sentImages {
			u.Title = ""
		}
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

// Scrub decoded values so escaped JSON is covered without changing field names.
func redactImageData(raw json.RawMessage, secrets []string) json.RawMessage {
	if len(secrets) == 0 && !bytes.Contains(raw, []byte(`"image"`)) {
		return raw
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return nil
	}
	redacted, changed := withoutImageData(value, secrets)
	if !changed {
		return raw
	}
	data, err := json.Marshal(redacted)
	if err != nil {
		return nil
	}
	return data
}

func withoutImageData(value any, secrets []string) (any, bool) {
	switch value := value.(type) {
	case string:
		text := value
		for _, secret := range secrets {
			text = strings.ReplaceAll(text, secret, "[image omitted]")
		}
		return text, text != value
	case map[string]any:
		changed := false
		if value["type"] == "image" {
			if _, present := value["data"]; present {
				delete(value, "data")
				changed = true
			}
		}
		for key, child := range value {
			redacted, childChanged := withoutImageData(child, secrets)
			if childChanged {
				value[key] = redacted
				changed = true
			}
		}
		return value, changed
	case []any:
		changed := false
		for i, child := range value {
			redacted, childChanged := withoutImageData(child, secrets)
			if childChanged {
				value[i] = redacted
				changed = true
			}
		}
		return value, changed
	default:
		return value, false
	}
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
