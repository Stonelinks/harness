package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/Stonelinks/harness/internal/store"
	"github.com/google/uuid"
)

const bankURL = "http://127.0.0.1:18888/v1/default/banks/harness"

func upload(ctx context.Context, body any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, bankURL+"/memories", bytes.NewReader(data))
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
		return fmt.Errorf("hindsight upload: %s", resp.Status)
	}
	return nil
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
	if err = upload(ctx, map[string]any{"items": items, "async": true, "operation_id": operation.String()}); err != nil {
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
