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

const bankURL = "http://127.0.0.1:18888/v1/default/banks/harness"

// bankPost sends body to the shared bank and decodes the reply into result, when given.
func bankPost(ctx context.Context, path string, body, result any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, bankURL+path, bytes.NewReader(data))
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

// MemoryOptionalEnv lets runs start on a machine with no Hindsight service.
const MemoryOptionalEnv = "HARNESS_MEMORY_OPTIONAL"

// RequireMemory fails when the shared bank cannot be reached from here, so no
// run starts without the memory it saves to and recalls from. A delegated
// turn relies on its caller's check.
func RequireMemory(ctx context.Context) error {
	if os.Getenv(MemoryOptionalEnv) != "" || os.Getenv(recallTurnEnv) != "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, bankURL+"/stats", nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		_ = resp.Body.Close()
		if resp.StatusCode/100 == 2 {
			return nil
		}
		err = errors.New(resp.Status)
	}
	return fmt.Errorf("the Hindsight memory at %s is unreachable (%w): start it, or set %s=1 to run without it", bankURL, err, MemoryOptionalEnv)
}

// Recall returns what the bank shared by every harness remembers about query,
// most relevant first. An unreachable bank is an error, never an empty answer.
// Inside a delegated turn the bank is the caller's, asked through the daemon.
func Recall(ctx context.Context, query string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if turn := os.Getenv(recallTurnEnv); turn != "" {
		conn, err := dialDaemon(grpcAddr())
		if err != nil {
			return "", err
		}
		defer func() { _ = conn.Close() }()
		reply, err := pb.NewDelegationClient(conn).Recall(ctx, &pb.RecallRequest{Session: turn, Query: query})
		return reply.GetText(), err
	}
	var found struct {
		Results []struct {
			Text, Context string
			MentionedAt   string `json:"mentioned_at"`
		}
	}
	if err := bankPost(ctx, "/memories/recall", map[string]any{"query": query, "max_tokens": 2048}, &found); err != nil {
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
func backgroundUploads(db *sql.DB) func() {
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
				_ = uploadPending(ctx, db)
			}
		}
	}()
	return func() {
		cancel()
		<-done
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := uploadPending(ctx, db); err != nil {
			fmt.Fprintln(os.Stderr, "harness: history upload pending:", err)
		}
	}
}

func uploadPending(ctx context.Context, db *sql.DB) error {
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
	if err = bankPost(ctx, "/memories", map[string]any{"items": items, "async": true, "operation_id": operation.String()}, nil); err != nil {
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
