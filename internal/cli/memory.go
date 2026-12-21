package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	pb "github.com/Stonelinks/harness/harness/v1"
	"github.com/Stonelinks/harness/internal/store"
	"github.com/google/uuid"
)

// bankPost sends body to the bank and decodes the reply into result, when given.
func (c Config) bankPost(ctx context.Context, path string, body, result any) error {
	if c.Bank == "" {
		return errors.New("no memory bank is configured")
	}
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Bank+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("hindsight %s: %s", path, resp.Status)
	}
	if result == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(result)
}

// RequireMemory fails when the CLI's bank cannot be reached from here.
func RequireMemory(ctx context.Context) error { return FromEnv().RequireMemory(ctx) }

// memoryWait is how long RequireMemory keeps trying before it refuses, so a
// bank behind a reconnecting tunnel does not block a run.
var memoryWait = 15 * time.Second

// RequireMemory fails when a required bank cannot be reached from here, so no
// turn starts without the memory it saves to and recalls from. A delegated
// turn relies on its caller's check.
func (c Config) RequireMemory(ctx context.Context) error {
	if !c.Required || c.RecallTurn != "" {
		return nil
	}
	deadline := time.Now().Add(memoryWait)
	err := c.probeBank(ctx)
	if err != nil && memoryWait > 0 {
		fmt.Fprintf(os.Stderr, "harness: waiting up to %s for the Hindsight memory at %s\n", memoryWait, c.Bank)
	}
	for err != nil && ctx.Err() == nil && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
		case <-time.After(min(time.Second, time.Until(deadline))):
		}
		err = c.probeBank(ctx)
	}
	if err != nil {
		return fmt.Errorf("the Hindsight memory at %s is unreachable (%w): start it, or set %s=1 to run without it", c.Bank, err, MemoryOptionalEnv)
	}
	return nil
}

// probeBank asks the bank for its stats once.
func (c Config) probeBank(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Bank+"/stats", nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return errors.New(resp.Status)
	}
	return nil
}

// Recall searches the CLI's bank.
func Recall(ctx context.Context, query string) (string, error) { return FromEnv().Search(ctx, query) }

// Search returns what the bank remembers about query,
// most relevant first. An unreachable bank is an error, never an empty answer.
// Inside a delegated turn the bank is the caller's, asked through the daemon.
func (c Config) Search(ctx context.Context, query string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if turn := c.RecallTurn; turn != "" {
		id, path, native := strings.Cut(turn, "@")
		addr := grpcAddr()
		if native {
			addr = "unix:" + path
		}
		conn, err := dialDaemon(addr)
		if err != nil {
			return "", err
		}
		defer func() { _ = conn.Close() }()
		reply, err := pb.NewDelegationClient(conn).Recall(ctx, &pb.RecallRequest{Session: id, Query: query})
		return reply.GetText(), err
	}
	if !c.Recall {
		return "", errors.New("recall is not configured")
	}
	var found struct {
		Results []struct {
			Text, Context string
			MentionedAt   string `json:"mentioned_at"`
		}
	}
	if err := c.bankPost(ctx, "/memories/recall", map[string]any{"query": query, "max_tokens": 2048}, &found); err != nil {
		return "", err
	}
	if len(found.Results) == 0 {
		return "No memories match.", nil
	}
	var out strings.Builder
	for _, r := range found.Results {
		day, _, _ := strings.Cut(r.MentionedAt, "T")
		fmt.Fprintf(&out, "- %s (%s)\n", r.Text, strings.TrimSpace(r.Context+" "+day))
	}
	return out.String(), nil
}

// Run delivery independently of transcript capture. Give the last committed
// batch a bounded chance to leave before this launcher process exits.
func (c Config) backgroundUploads(db *sql.DB) func() {
	if !c.Upload {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(4 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = c.uploadPending(ctx, db)
			}
		}
	}()
	return func() {
		cancel()
		<-done
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := c.uploadPending(ctx, db); err != nil {
			fmt.Fprintln(os.Stderr, "harness: history upload pending:", err)
		}
	}
}

func uploadPending(ctx context.Context, db *sql.DB) error { return FromEnv().uploadPending(ctx, db) }

func (c Config) uploadPending(ctx context.Context, db *sql.DB) error {
	queries := store.New(db)
	events, err := queries.PendingEvents(ctx)
	if err != nil || len(events) == 0 {
		return err
	}
	items := make([]map[string]string, 0, len(events))
	for _, e := range events {
		items = append(items, map[string]string{
			"document_id": fmt.Sprintf("%s-%d", e.Session, e.Seq),
			"content":     e.Role + ": " + e.Body,
			"context":     "Harness session " + e.Session,
		})
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	payload, err := json.Marshal(items)
	if err != nil {
		return err
	}
	operation := uuid.NewHash(sha256.New(), uuid.NameSpaceURL, payload, 8)
	if err = c.bankPost(ctx, "/memories", map[string]any{"items": items, "async": true, "operation_id": operation.String()}, nil); err != nil {
		return err
	}
	// An interrupted acknowledgement must leave the whole batch retryable.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ack := queries.WithTx(tx)
	for _, e := range events {
		if err := ack.AcknowledgeEvent(ctx, e); err != nil {
			return err
		}
	}
	return tx.Commit()
}
