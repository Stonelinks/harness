package cli

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	"github.com/Stonelinks/harness/internal/store"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

func physicalTemp(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestIsolatedConversation(t *testing.T) {
	for _, provider := range []string{harness.Claude, harness.Codex, harness.Kimi, harness.Antigravity} {
		t.Run(provider, func(t *testing.T) {
			home := physicalTemp(t)
			alias := filepath.Join(t.TempDir(), "home")
			if err := os.Symlink(home, alias); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", alias)
			t.Setenv(HistoryEnv, "")
			t.Setenv(MemoryBankEnv, "off")
			native := uuid.NewString()
			rel := "projects/work/" + native + ".jsonl"
			line := "{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"hello\"}}\n"
			switch provider {
			case harness.Codex:
				rel = "sessions/2025/01/02/rollout-2025-01-02-" + native + ".jsonl"
				line = "{\"type\":\"response_item\",\"payload\":{\"type\":\"message\",\"role\":\"user\",\"content\":\"hello\"}}\n"
			case harness.Kimi:
				native = "session_" + native
				rel = "sessions/work/" + native + "/agents/main/wire.jsonl"
				line = "{\"type\":\"context.append_message\",\"message\":{\"role\":\"user\",\"origin\":{\"kind\":\"user\"},\"content\":\"hello\"}}\n"
			case harness.Antigravity:
				rel = "conversations/" + native + ".db"
			}
			db := testHistoryDB(t)
			r := sessionLaunch{Session: &pb.Session{Id: uuid.NewString(), Provider: provider, Dir: home}}
			if provider == harness.Claude {
				r.Id, r.Native = native, native
			}
			if err := store.New(db).CreateSession(t.Context(), r.Session); err != nil {
				t.Fatal(err)
			}
			for i := 1; i <= 2; i++ {
				profile := physicalTemp(t)
				path := filepath.Join(profile, rel)
				if err := r.seedSafe(profile); err != nil {
					t.Fatal(err)
				}
				if i == 2 {
					if a, b := read(t, path), read(t, r.Path); string(a) != string(b) {
						t.Fatal("resume seed mismatch")
					}
					if _, err := os.Stat(filepath.Join(profile, "ignore")); !os.IsNotExist(err) {
						t.Fatal("unexpected file")
					}
				}
				write(t, filepath.Join(profile, "ignore"), "unrelated")
				if provider == harness.Kimi {
					write(t, filepath.Join(profile, "sessions/work", native, "state.json"), "{\"id\":\""+native+"\"}")
				}
				if provider == harness.Antigravity {
					if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
						t.Fatal(err)
					}
					agy, err := sql.Open("sqlite", path)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = agy.Close() }()
					_, err = agy.Exec("PRAGMA journal_mode=WAL; CREATE TABLE IF NOT EXISTS steps(idx INTEGER PRIMARY KEY,step_payload BLOB); INSERT INTO steps(step_payload) VALUES(x'9A0107120568656C6C6F')")
					if err != nil {
						t.Fatal(err)
					}
				} else {
					write(t, path, strings.Repeat(line, i))
				}
				if err := r.finishSafe(db, profile); err != nil {
					t.Fatal(err)
				}
				if !r.isolated() || r.Native != native || r.Path != filepath.Join(r.safeArchive(), rel) {
					t.Fatal("wrong transcript")
				}
				if _, err := os.Stat(filepath.Join(r.safeArchive(), "ignore")); !os.IsNotExist(err) {
					t.Fatal("unrelated file archived")
				}
				if got := recordedEvents(t, db, r.Id); len(got) != i || got[0].Body != "hello" {
					t.Fatalf("events: %v", got)
				}
				r.resumed = true
			}
		})
	}
}

func TestSafeConversationLinks(t *testing.T) {
	home := physicalTemp(t)
	t.Setenv("HOME", home)
	t.Setenv(HistoryEnv, "")
	t.Setenv(MemoryBankEnv, "off")
	db := testHistoryDB(t)
	id := uuid.NewString()
	rel := filepath.Join("projects", "work", id+".jsonl")
	original := filepath.Join(home, ".claude", rel)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	write(t, original, "{}\n")
	r := sessionLaunch{Session: &pb.Session{Id: id, Native: id, Provider: harness.Claude, Path: original}, resumed: true}
	if err := store.New(db).CreateSession(t.Context(), r.Session); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"symlink", "directory", "hardlink", "ambiguous", "wrong", "redirected-root"} {
		profile := physicalTemp(t)
		path := filepath.Join(profile, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		var err error
		switch kind {
		case "symlink":
			err = os.Symlink(original, path)
		case "directory":
			profile = physicalTemp(t)
			err = os.Symlink(filepath.Join(home, ".claude/projects"), filepath.Join(profile, "projects"))
		case "hardlink":
			link := filepath.Join(profile, "unrelated")
			write(t, link, "{}\n")
			err = os.Link(link, path)
		case "ambiguous":
			write(t, path, "{}\n")
			write(t, filepath.Join(profile, "projects", "other", id+".jsonl"), "{}\n")
		case "wrong":
			write(t, filepath.Join(filepath.Dir(path), uuid.NewString()+".jsonl"), "{}\n")
		case "redirected-root":
			profile = filepath.Join(profile, "alias")
			err = os.Symlink(filepath.Join(home, ".claude"), profile)
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := r.finishSafe(db, profile); err == nil {
			t.Fatal("accepted " + kind)
		}
	}
	profile := physicalTemp(t)
	if err := r.seedSafe(profile); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(profile, rel), "{\"different\":true}\n")
	if err := r.finishSafe(db, profile); err == nil {
		t.Fatal("accepted changed prefix")
	}
	write(t, filepath.Join(profile, rel), "{}\n{}\n")
	if err := r.finishSafe(db, profile); err != nil {
		t.Fatal(err)
	}
	if string(read(t, original)) != "{}\n" {
		t.Fatal("real transcript changed")
	}
	write(t, filepath.Join(profile, rel), "{}\n")
	if err := r.finishSafe(db, profile); err == nil {
		t.Fatal("overwrote newer transcript")
	}
	if string(read(t, r.Path)) != "{}\n{}\n" {
		t.Fatal("archive changed")
	}
	t.Setenv(HistoryEnv, "off")
	if err := r.seedSafe(physicalTemp(t)); err == nil {
		t.Fatal("seeded with history off")
	}
	if err := r.finishSafe(db, profile); err == nil {
		t.Fatal("stored with history off")
	}
	t.Setenv(HistoryEnv, "")
	r.Path = filepath.Join(home, "other", rel)
	if err := r.seedSafe(physicalTemp(t)); err == nil {
		t.Fatal("unexpected seed")
	}
	r.Id = "../other"
	if err := r.finishSafe(db, profile); err == nil {
		t.Fatal("invalid history ID")
	}
}

func TestSafeConversationCallback(t *testing.T) {
	home := physicalTemp(t)
	t.Setenv("HOME", home)
	t.Setenv(HistoryEnv, "")
	t.Setenv(MemoryBankEnv, "off")
	db, err := (Config{History: filepath.Join(stateDir(), "native.db")}).historyDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var saved *pb.Session
	for i := 1; i <= 2; i++ {
		id, path, finish := nativeForward(t, saved, false)
		conn, err := dialDaemon("unix:" + path)
		if err != nil {
			t.Fatal(err)
		}
		r := sessionLaunch{Session: &pb.Session{Id: id, Provider: harness.Claude, Native: id, Dir: home}, callback: pb.NewNativeClient(conn), resumed: i == 2}
		if i == 1 {
			if err := store.New(db).CreateSession(t.Context(), r.Session); err != nil {
				t.Fatal(err)
			}
		} else if err := store.New(db).GetSession(t.Context(), r.Session); err != nil {
			t.Fatal(err)
		}
		s := proto.CloneOf(r.Session)
		s.Path = ""
		if _, err := r.callback.Open(t.Context(), &pb.NativeStart{Session: s}); err != nil {
			t.Fatal(err)
		}
		profile := physicalTemp(t)
		if err := r.seedSafe(profile); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(profile, "projects", "work", id+".jsonl"), strings.Repeat("{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"hello\"}}\n", i))
		if err := r.finishSafe(db, profile); err != nil {
			t.Fatal(err)
		}
		_ = conn.Close()
		if err := finish(0, nil); err != nil {
			t.Fatal(err)
		}
		saved, err = SavedSession(id, true)
		if err != nil || saved.Path != r.Path || len(sessionDetail(t, id).Transcript) != i {
			t.Fatalf("callback: %v", err)
		}
	}
}
