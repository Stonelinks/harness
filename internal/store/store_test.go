package store

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestOpenDoesNotTruncatePathAtQuestionMark(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(t.Context(), filepath.Join(dir, "a?b.db"))
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if _, err := os.Stat(filepath.Join(dir, "a?b.db")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a")); !os.IsNotExist(err) {
		t.Fatal("truncated path")
	}
}

func TestConcurrentOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")

	start := make(chan struct{})
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			<-start
			db, err := Open(t.Context(), path)
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = db.Close() }()
			if _, err := New(db).SearchSessions(t.Context(), ""); err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	group.Wait()
}
