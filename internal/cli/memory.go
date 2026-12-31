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
		return errors.New("invalid memory bank URL")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return bankFailure(ctx, err, "memory bank request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("memory bank returned HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	if result == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(result); err != nil {
		return bankFailure(ctx, err, "could not decode memory bank response")
	}
	return nil
}

// Transport and decoder errors may contain the bank URL or response data.
func bankFailure(ctx context.Context, err error, message string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	return errors.New(message)
}

// RequireMemory fails when the CLI's bank cannot be reached from here.
func RequireMemory(ctx context.Context) error { return FromEnv().RequireMemory(ctx) }

// memoryWait is how long RequireMemory keeps trying before it refuses, so a
// bank behind a reconnecting tunnel does not block a run.
const memoryWait = 15 * time.Second

// probeWait bounds one readiness probe, so a connection a dead tunnel still
// accepts is retried inside memoryWait instead of holding all of it.
const probeWait = 5 * time.Second

// RequireMemory fails when a required bank cannot be reached from here, so no
// turn starts without the memory it saves to and recalls from. A delegated
// turn relies on its caller's check.
func (c Config) RequireMemory(ctx context.Context) error {
	if !c.Required || c.RecallTurn != "" {
		return nil
	}
	start := time.Now()
	ctx, cancel := context.WithDeadline(ctx, start.Add(memoryWait))
	defer cancel()
	deadline, _ := ctx.Deadline()
	// The retry timer can fire before Done closes at the same deadline.
	active := func() bool { return ctx.Err() == nil && time.Now().Before(deadline) }
	attempts := 0
	var last error
	for active() {
		attempts++
		last = c.probeBank(ctx)
		if !active() {
			break
		}
		elapsed := time.Since(start).Round(time.Millisecond)
		if last == nil {
			if attempts > 1 || elapsed >= time.Second {
				fmt.Fprintf(os.Stderr, "harness: Hindsight ready after %s (attempts=%d)\n", elapsed, attempts)
			}
			return nil
		}
		if attempts == 1 {
			fmt.Fprintf(os.Stderr, "harness: waiting for Hindsight after %s (attempts=1, %v)\n", elapsed, last)
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
	if ctx.Err() == context.Canceled {
		return context.Canceled
	}
	reason := "the Hindsight memory is unreachable"
	detail := ""
	if errors.Is(last, context.DeadlineExceeded) {
		reason = "the Hindsight bank readiness check timed out"
	} else if last != nil {
		detail = ", last=" + last.Error()
	}
	return fmt.Errorf("%s after %s (attempts=%d%s, %w). Check Hindsight or set %s=1 to run without it",
		reason, time.Since(start).Round(time.Millisecond), attempts, detail, context.DeadlineExceeded, MemoryOptionalEnv)
}

// probeBank asks for the bank's configuration, which answers in milliseconds
// where /stats can take seconds on a large bank. It returns only safe
// diagnostics: HTTP errors can contain the bank URL.
func (c Config) probeBank(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, probeWait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Bank+"/config", nil)
	if err != nil {
		return errors.New("invalid bank URL")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return bankFailure(ctx, err, "config request failed")
	}
	_ = resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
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
		if errors.Is(err, context.DeadlineExceeded) {
			return "", fmt.Errorf("memory recall timed out (%w). Check the memory bank and retry", context.DeadlineExceeded)
		}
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
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		if err := c.uploadPending(ctx, db); err != nil {
			fmt.Fprintln(os.Stderr, "harness: history upload pending:", err)
		}
	}
}

func uploadPending(ctx context.Context, db *sql.DB) error { return FromEnv().uploadPending(ctx, db) }

func (c Config) uploadPending(ctx context.Context, db *sql.DB) error {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	// Serialize delivery through acknowledgement without blocking transcript writes.
	unlock, err := store.Lock(ctx, c.History+".upload.lock")
	if err != nil {
		return err
	}
	defer unlock()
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
	payload, err := json.Marshal(items)
	if err != nil {
		return err
	}
	operation := uuid.NewHash(sha256.New(), uuid.NameSpaceURL, payload, 8)
	if err = c.bankPost(ctx, "/memories", map[string]any{"items": items, "async": true, "operation_id": operation.String()}, nil); err != nil {
		return err
	}
	// An interrupted acknowledgement must leave the whole batch retryable.
	tx, err := beginHistoryTx(ctx, db)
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
