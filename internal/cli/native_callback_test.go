package cli

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	"github.com/Stonelinks/harness/internal/store"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// Dial the local end of the forward to exercise both halves without ssh.
func nativeForward(t *testing.T, saved *pb.Session, yolo bool) (string, string, func(int, error) error) {
	t.Helper()
	return nativeForwardContext(t.Context(), t, saved, yolo)
}

func nativeForwardContext(ctx context.Context, t *testing.T, saved *pb.Session, yolo bool) (string, string, func(int, error) error) {
	t.Helper()
	id, path, flags, finish, err := NativeCallback(ctx, "user@box", saved, yolo)
	if err != nil {
		t.Fatal(err)
	}
	return id, strings.TrimPrefix(flags[len(flags)-1], path+":"), func(code int, runErr error) error {
		recorded, err := finish(code, runErr)
		if recorded != id {
			t.Errorf("recorded ID %q, want %q", recorded, id)
		}
		return err
	}
}

// Use a separate client process so the race detector sees no in-process synchronization with Open.
func TestNativeCallbackProcess(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if socket := os.Getenv("HARNESS_TEST_CALLBACK"); socket != "" {
		conn, err := dialDaemon("unix:" + socket)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		session := &pb.Session{Id: os.Getenv("HARNESS_TEST_ID"), Provider: harness.Codex, Dir: os.Getenv("HOME")}
		if _, err := pb.NewNativeClient(conn).Open(ctx, &pb.NativeStart{Session: session}); err != nil {
			t.Fatal(err)
		}
		return
	}

	t.Setenv("HOME", t.TempDir())
	t.Setenv(MemoryBankEnv, "off")
	t.Setenv(HistoryEnv, "")
	id, socket, finish := nativeForward(t, nil, false)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestNativeCallbackProcess$") //nolint:gosec // Run this test binary as the client.
	cmd.Env = append(os.Environ(), "HARNESS_TEST_CALLBACK="+socket, "HARNESS_TEST_ID="+id)
	out, err := cmd.CombinedOutput()
	if err := finish(0, err); err != nil {
		t.Fatalf("callback: %v\n%s", err, out)
	}
	runs := sessionDetail(t, id).Invocations
	if len(runs) != 1 || runs[0].Outcome == nil || *runs[0].Outcome != "succeeded" {
		t.Fatalf("invocations: %+v", runs)
	}
}

func TestNativeCallbackWriterLock(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
	}{
		{"transient", 15 * time.Second},
		{"deadline", time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("PATH", home)
			t.Setenv("HARNESS_PATH_CLIS", "1")
			t.Setenv(MemoryBankEnv, "off")
			t.Setenv(HistoryEnv, "")
			write(t, filepath.Join(home, "codex"), "#!/bin/sh\necho \"$HARNESS_SESSION_ID\" >> \"$HOME/runs\"\nexit 23\n")
			cmd, err := Command(harness.Resolution{Harness: harness.Codex, Model: "m"}, harness.Options{Dir: home, Prompt: "hello"})
			if err != nil {
				t.Fatal(err)
			}
			db := testHistoryDB(t)
			ctx, cancel := context.WithTimeout(t.Context(), tc.timeout)
			defer cancel()
			id, path, flags, finish, err := NativeCallback(ctx, "box", nil, false)
			if err != nil {
				t.Fatal(err)
			}
			lock, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				_, _ = finish(1, err)
				t.Fatal(err)
			}
			defer func() { _ = lock.Rollback() }()
			runs := filepath.Join(home, "runs")
			socket := strings.TrimPrefix(flags[len(flags)-1], path+":")
			if tc.name == "deadline" {
				start := time.Now()
				code, err := RunNativeCallback(cmd, false, id, socket)
				recorded, err := finish(code, err)
				if err == nil || !strings.Contains(err.Error(), "open native callback") || code == 0 || recorded != "" || time.Since(start) >= 4*time.Second {
					t.Fatalf("locked callback: %d, ID %q, %v", code, recorded, err)
				}
				if _, err := os.Stat(runs); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected launch: %v", err)
				}
				var count int
				if err := db.QueryRow("SELECT count(*) FROM sessions").Scan(&count); err != nil || count != 0 {
					t.Fatalf("sessions: %d, %v", count, err)
				}
				return
			}
			// Outlast the first five-second SQLite busy timeout.
			release := time.AfterFunc(6*time.Second, func() { _ = lock.Rollback() })
			defer release.Stop()
			code, err := RunNativeCallback(cmd, false, id, socket)
			recorded, err := finish(code, err)
			if err != nil || code != 23 || recorded != id || string(read(t, runs)) != id+"\n" {
				t.Fatalf("provider exit: %d, ID %q, %v", code, recorded, err)
			}
			rows, err := History("box")
			if err != nil || len(rows) != 1 || rows[0].ID != id || len(sessionDetail(t, id).Invocations) != 1 {
				t.Fatalf("history: %+v, %v", rows, err)
			}
		})
	}
}

func TestNativeAgyDenial(t *testing.T) {
	const jetskiMsg = `jetski: no output produced — a tool required the "command" permission that headless mode cannot prompt for, so it was auto-denied. Add an allow-rule under permissions.allow in settings.json (e.g. command(<target>)).`
	const warn = "echo \"$msg\" >&2\n"
	for _, tc := range []struct {
		name, script string
		want, copies int
	}{
		{"denied", warn, 1, 1},
		{"denied-agy", warn, 1, 1},
		{"denied-read_file", warn, 1, 1},
		{"yolo", warn, 0, 1},
		{"quiet", ":", 0, 0},
		{"stdout", `echo "$msg"`, 0, 0},
		{"result", warn + "echo answer", 0, 1},
		{"child", warn + "exit 27", 27, 1},
		{"signal", warn + "kill -TERM $$", 143, 1},
	} {
		for _, where := range []string{"local", "callback"} {
			t.Run(where+"/"+tc.name, func(t *testing.T) {
				msg := jetskiMsg
				if tc.name == "denied-agy" {
					msg = "agy:" + strings.TrimPrefix(jetskiMsg, "jetski:")
				}
				if tc.name == "denied-read_file" {
					msg = strings.ReplaceAll(jetskiMsg, "command", "read_file")
				}
				home := t.TempDir()
				t.Setenv("HOME", home)
				t.Setenv("PATH", home)
				t.Setenv(MemoryBankEnv, "off")
				write(t, filepath.Join(home, "agy"), `#!/bin/sh
printf %s "$HARNESS_SESSION_ID" > "$HOME/id"
msg='`+msg+`'
`+tc.script+"\n")
				c, err := Command(harness.Resolution{Harness: harness.Antigravity, Model: "m"}, harness.Options{Dir: home, Prompt: "Inspect git status", Yolo: tc.name == "yolo"})
				if err != nil {
					t.Fatal(err)
				}
				log, err := os.CreateTemp(home, "stderr")
				if err != nil {
					t.Fatal(err)
				}
				old := os.Stderr
				os.Stderr = log
				defer func() { os.Stderr = old; _ = log.Close() }()
				var code int
				configs := []Config{FromEnv()}
				if where == "local" {
					code, err = Run(c, false)
				} else {
					ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
					defer cancel()
					id, socket, finish := nativeForwardContext(ctx, t, nil, tc.name == "yolo")
					code, err = RunNativeCallback(c, false, id, socket)
					err = finish(code, err)
					if c.SessionID() != id {
						t.Fatal("callback ID changed")
					}
					configs = append(configs, Config{History: filepath.Join(stateDir(), "native.db")})
				}
				id := c.SessionID()
				if err != nil || code != tc.want || id == "" || string(read(t, filepath.Join(home, "id"))) != id {
					t.Fatalf("session %q, exit %d, err %v", id, code, err)
				}
				if strings.Count(string(read(t, log.Name())), msg+"\n") != tc.copies {
					t.Fatal("lost or repeated diagnostic")
				}
				want := "failed"
				if tc.want == 0 {
					want = "succeeded"
				}
				for _, cfg := range configs {
					db, err := cfg.historyDB()
					if err != nil {
						t.Fatal(err)
					}
					var outcome string
					var exit int
					err = db.QueryRow("SELECT outcome, exit_code FROM invocations WHERE session=? AND finished_at IS NOT NULL", id).Scan(&outcome, &exit)
					_ = db.Close()
					if err != nil || outcome != want || exit != tc.want {
						t.Fatalf("history: %s %d %v", outcome, exit, err)
					}
				}
			})
		}
	}
}

func TestNativeCallbackResume(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("PATH", home+":"+os.Getenv("PATH"))
	t.Setenv(MemoryBankEnv, "http://caller.test/private")
	var uploaded string
	mockBank(t, func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != "http://caller.test/private/memories" {
			t.Errorf("unexpected upload to %s", req.URL)
		}
		body, err := io.ReadAll(req.Body)
		uploaded += string(body)
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, err
	})
	write(t, filepath.Join(home, "claude"), `#!/bin/sh
set -eu
echo "$@" >> "$HOME/args"
while [ "$#" -gt 0 ]; do
    case "$1" in --session-id|--resume) shift; id="$1";; esac
    text="$1"
    shift
done
test "$HARNESS_SESSION_ID" = "$id"
mkdir -p "$CLAUDE_CONFIG_DIR/projects/work"
echo '{"type":"user","message":{"role":"user","content":"'"$text"'"}}' >> "$CLAUDE_CONFIG_DIR/projects/work/$id.jsonl"
if [ "$text" = stall ]; then exec sleep 8; fi
`)
	id, socket, finish := nativeForward(t, nil, true)
	cmd, err := Command(harness.Resolution{Harness: harness.Claude, Model: "m"}, harness.Options{Dir: home, Prompt: "first", Yolo: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.SetTitle("Named run"); err != nil {
		t.Fatal(err)
	}
	code, err := RunNativeCallback(cmd, false, id, socket)
	if err = finish(code, err); err != nil || code != 0 {
		t.Fatalf("run: %d %v", code, err)
	}
	rows, err := History("USER@BOX")
	if err != nil || len(rows) != 1 || rows[0].ID != id || rows[0].Host != "user@box" {
		t.Fatalf("host search: %v %v", rows, err)
	}
	if native, err := IsNative(id); !native || err != nil {
		t.Fatalf("native: %t %v", native, err)
	}
	saved, err := SavedSession(id, true)
	if err != nil || saved.Native != id || saved.Yolo || saved.Dir != home {
		t.Fatalf("saved: %v %v", saved, err)
	}
	// A provider write the last invocation did not deliver.
	write(t, saved.Path, string(read(t, saved.Path))+`{"type":"assistant","message":{"role":"assistant","content":"missed"}}`+"\n")
	_, socket, finish = nativeForward(t, saved, saved.Yolo)
	code, err = ResumeNativeCallback(saved, "second", socket, Unscoped)
	if err = finish(code, err); err != nil || code != 0 {
		t.Fatalf("resume: %d %v", code, err)
	}
	args := strings.Split(strings.TrimSpace(string(read(t, filepath.Join(home, "args")))), "\n")
	if len(args) != 2 || !strings.Contains(args[0], "--session-id "+id) || !strings.Contains(args[1], "--resume "+id) || strings.Contains(args[1], "--dangerously-skip-permissions") {
		t.Fatalf("args: %q", args)
	}
	detail := sessionDetail(t, id)
	if len(detail.Invocations) != 2 || detail.Invocations[1].Kind != "resume" || len(detail.Transcript) != 3 || detail.Transcript[1].Body != "missed" {
		t.Fatalf("resume: %+v", detail)
	}
	if raw := recordedTraces(t, testHistoryDB(t), id, saved.Path); len(raw) != 3 {
		t.Fatalf("raw: %v", raw)
	}
	for _, text := range []string{"first", "missed", "second"} {
		if strings.Count(uploaded, text) != 1 {
			t.Fatalf("uploads: %s", uploaded)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, socket, finish = nativeForwardContext(ctx, t, saved, saved.Yolo)
	code, err = ResumeNativeCallback(saved, "stall", socket, Unscoped)
	if err = finish(code, err); err != nil || code != 124 {
		t.Fatalf("resume timeout: %d %v", code, err)
	}
	detail = sessionDetail(t, id)
	last := detail.Invocations[len(detail.Invocations)-1]
	if last.ExitCode == nil || *last.ExitCode != 124 || len(detail.Transcript) != 4 || detail.Transcript[3].Body != "stall" {
		t.Fatalf("timeout history: %+v", detail)
	}
	// A partial rewrite must never splice an old tail onto a new prefix.
	write(t, saved.Path, `{"type":"user","message":{"role":"user","content":"replacement"}}`)
	_, socket, finish = nativeForward(t, saved, saved.Yolo)
	code, err = ResumeNativeCallback(saved, "third", socket, Unscoped)
	if err = finish(code, err); err == nil || !strings.Contains(err.Error(), "shorter") {
		t.Fatalf("accepted truncated transcript: %v", err)
	}
	if got := sessionDetail(t, id).Transcript; len(got) != 4 || got[0].Body != "first" {
		t.Fatalf("rewrote history: %v", got)
	}
	for _, cfg := range []Config{FromEnv(), {History: filepath.Join(stateDir(), "native.db")}} {
		db, err := cfg.historyDB()
		if err != nil {
			t.Fatal(err)
		}
		if title, source := titleOf(t, db, id); title != "Named run" || source != titleExplicit {
			t.Errorf("title in %s: %q (%s)", cfg.History, title, source)
		}
		_ = db.Close()
	}
}

func TestNativeCallbackDisconnect(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", home+":"+os.Getenv("PATH"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv(MemoryBankEnv, "off")
	remote, err := (Config{History: filepath.Join(stateDir(), "native.db")}).historyDB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = remote.Close() }()
	for _, provider := range []string{harness.Claude, harness.Codex} {
		id, socket, finish := nativeForward(t, nil, false)
		conn, err := dialDaemon("unix:" + socket)
		if err != nil {
			t.Fatal(err)
		}
		client := pb.NewNativeClient(conn)
		s := &pb.Session{Id: id, Provider: provider, Dir: home, Model: "m"}
		if provider == harness.Claude {
			s.Native = id
		}
		if _, err := client.Open(t.Context(), &pb.NativeStart{Session: s, Tui: true}); err != nil {
			t.Fatal(err)
		}
		_ = conn.Close()
		lost := errors.New("connection lost")
		if err := finish(255, lost); !errors.Is(err, lost) {
			t.Fatal(err)
		}
		saved, err := SavedSession(id, false)
		if err != nil || saved.Native != s.Native || saved.Path != "" {
			t.Fatalf("lost before capture: %v %v", saved, err)
		}
		saved.Yolo = true
		if _, _, _, _, err := NativeCallback(t.Context(), saved.Host, saved, true); err == nil {
			t.Fatal("raised permissions")
		}
		saved.Yolo = false
		if _, _, _, _, err := NativeCallback(t.Context(), "different", saved, false); err == nil {
			t.Fatal("changed destination")
		}
		// Only the destination saw Codex bind its writer lock.
		if provider == harness.Codex {
			s.Native = uuid.NewString()
			write(t, filepath.Join(home, ".codex/sessions/2026/12/17/rollout-test-"+s.Native+".jsonl"),
				`{"type":"response_item","payload":{"type":"message","role":"user","content":"before drop"}}`)
		} else {
			write(t, filepath.Join(home, ".claude/projects/work/"+s.Native+".jsonl"),
				`{"type":"user","message":{"role":"user","content":"before drop"}}`)
		}
		if err := store.New(remote).CreateSession(t.Context(), s); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(home, provider), "#!/bin/sh\necho \"$@\" > \"$HOME/args\"\n")
		_, socket, finish = nativeForward(t, saved, saved.Yolo)
		code, err := ResumeNativeCallback(saved, "again", socket, Unscoped)
		if err := finish(code, err); err != nil || code != 0 {
			t.Fatalf("recover: %d %v", code, err)
		}
		if !strings.Contains(string(read(t, filepath.Join(home, "args"))), s.Native) {
			t.Fatal("wrong native ID")
		}
		if got := sessionDetail(t, id).Transcript; len(got) != 1 || got[0].Body != "before drop" {
			t.Fatalf("recovered: %v", got)
		}
	}
	db := testHistoryDB(t)
	acp := &pb.Session{Id: uuid.NewString(), Host: "box", Provider: harness.Claude}
	if _, err := startInvocation(t.Context(), db, acp, "acp", false); err != nil {
		t.Fatal(err)
	}
	// A failed attempt to reopen an ACP record in a native TUI must
	// leave the original permission policy and transport intact.
	attempt, err := startInvocation(t.Context(), db, acp, "resume", true)
	if err != nil {
		t.Fatal(err)
	}
	finishInvocation(db, attempt, "failed", nil)
	if native, err := IsNative(acp.Id); native || err != nil {
		t.Fatalf("ACP classified as native: %v", err)
	}
	if _, err := SavedSession(acp.Id, false); err == nil {
		t.Fatal("continued ACP without a provider ID")
	}
}

func TestNativeCallbackScope(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	db := testHistoryDB(t)
	id := uuid.NewString()
	r := &nativeReceiver{db: db}
	r.Session = &pb.Session{Id: id, Host: "box"}
	s := &pb.Session{Id: id, Native: id, Provider: harness.Claude, Dir: "/work"}
	ctx := t.Context()
	for _, bad := range []*pb.Session{{Id: id, Provider: harness.Claude, Dir: "/work", Yolo: true}, {Id: "other"}, {Id: id, Host: "wrong", Dir: "/work", Provider: harness.Claude}} {
		if _, err := r.Open(ctx, &pb.NativeStart{Session: bad}); err == nil {
			t.Fatal("accepted foreign handshake")
		}
	}
	start := &pb.NativeStart{Session: s}
	if _, err := r.Open(ctx, start); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Open(ctx, start); err == nil {
		t.Fatal("accepted second handshake")
	}
	req := &pb.NativeSnapshot{Session: id, Native: id, Path: "/log", Events: transcript{{Session: id, Role: "user", Body: "seed"}}, Traces: []*pb.TraceEvent{{Session: id, Source: "/log", Payload: []byte("raw")}}}
	for _, change := range []func(*pb.NativeSnapshot){
		func(b *pb.NativeSnapshot) { b.Session = "other" },
		func(b *pb.NativeSnapshot) { b.Native = uuid.NewString() },
		func(b *pb.NativeSnapshot) { b.Events[0].Session = "other" },
		func(b *pb.NativeSnapshot) { b.Events[0].Seq = -1 },
		func(b *pb.NativeSnapshot) { b.Events[0].Seq = 1 },
		func(b *pb.NativeSnapshot) { b.Traces[0].Source = "acp" },
		func(b *pb.NativeSnapshot) { b.Traces[0].Session = "other" },
	} {
		bad := proto.CloneOf(req)
		change(bad)
		if _, err := r.Sync(ctx, bad); err == nil {
			t.Fatalf("accepted %v", bad)
		}
	}
	if pending, err := store.New(db).PendingEvents(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("partial import: %v %v", pending, err)
	}
}

func TestNativeCallbackBatches(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(MemoryBankEnv, "off")
	id, socket, finish := nativeForward(t, nil, false)
	conn, err := dialDaemon("unix:" + socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	r := sessionLaunch{Session: &pb.Session{Id: id, Provider: harness.Claude, Dir: "/work", Native: id}, callback: pb.NewNativeClient(conn)}
	if _, err := r.callback.Open(t.Context(), &pb.NativeStart{Session: r.Session}); err != nil {
		t.Fatal(err)
	}
	var events transcript
	var traces []*pb.TraceEvent
	for seq := range int64(5) {
		events = append(events, &pb.Event{Session: id, Seq: seq, Role: "assistant", Body: strings.Repeat("a", 100)})
		traces = append(traces, &pb.TraceEvent{Session: id, Seq: seq, Source: "/log", Payload: make([]byte, 100)})
	}
	for range 2 {
		if err := r.syncNative("/log", events, traces, 300); err != nil {
			t.Fatal(err)
		}
	}
	if err := finish(0, nil); err != nil {
		t.Fatal(err)
	}
	db := testHistoryDB(t)
	if len(recordedEvents(t, db, id)) != len(events) || len(recordedTraces(t, db, id, "/log")) != len(traces) {
		t.Fatal("lost or duplicated records during batched replay")
	}
}

func TestNativeRecall(t *testing.T) {
	t.Setenv(GRPCAddrEnv, "")
	t.Setenv(MemoryBankEnv, "off")
	t.Setenv(recallTurnEnv, "")
	id := uuid.NewString()
	path, flags, done, err := openCallback(id, func(_ context.Context, q string) (string, error) { return "caller " + q, nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	socket := strings.TrimPrefix(flags[len(flags)-1], path+":")
	before := grpcAddr()
	if err := UseNativeRecall(id, socket); err != nil {
		t.Fatal(err)
	}
	server := ToolsMCP(false)["harness"]
	if !server.Delegates || grpcAddr() != before || server.Env[recallTurnEnv] != id+"@"+socket || server.Env[MemoryBankEnv] != "off" || FromEnv().Upload {
		t.Fatalf("native MCP: %+v", server)
	}
	if text, err := Recall(t.Context(), "query"); err != nil || text != "caller query" {
		t.Fatalf("recall: %q %v", text, err)
	}
}

type nativeBatches struct {
	pb.NativeClient
	sizes []int
	fail  bool
	last  *pb.NativeSnapshot
}

func (b *nativeBatches) Sync(_ context.Context, req *pb.NativeSnapshot, _ ...grpc.CallOption) (*pb.NativeAck, error) {
	b.sizes = append(b.sizes, len(req.Traces))
	b.last = req
	if b.fail {
		return nil, io.ErrUnexpectedEOF
	}
	return &pb.NativeAck{}, nil
}

func TestCaptureReplaysLostCallback(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	db := testHistoryDB(t)
	b := new(nativeBatches)
	r := sessionLaunch{Session: &pb.Session{Id: "s", Provider: harness.Claude, Path: filepath.Join(t.TempDir(), "log")}, callback: b}
	if err := store.New(db).CreateSession(t.Context(), r.Session); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"user","message":{"role":"user","content":"hello"}}` + "\n"
	write(t, r.Path, line)
	if err := r.capture(db, ""); err != nil {
		t.Fatal(err)
	}
	r.readAt = time.Time{}
	write(t, r.Path, line+line)
	b.fail = true
	if err := r.capture(db, ""); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("failed callback: %v", err)
	}
	b.fail = false
	if err := r.capture(db, ""); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(b.sizes, []int{1, 1, 2}) || len(b.last.Events) != 2 || b.last.Events[1].Seq != 1 || b.last.Events[0].Session != r.Id || b.last.Traces[0].Source != r.Path {
		t.Fatalf("replayed batches %v, last %v", b.sizes, b.last)
	}
}

func TestSendNativeChanges(t *testing.T) {
	b := new(nativeBatches)
	r := sessionLaunch{Session: &pb.Session{Id: "id"}, callback: b}
	for _, data := range []string{"a", "ab", "ab", "xb", "xby"} {
		var raw []*pb.TraceEvent
		for i, c := range []byte(data) {
			raw = append(raw, &pb.TraceEvent{Seq: int64(i), Payload: []byte{c}})
		}
		if err := r.sendChanges("/file", nil, raw); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(b.sizes, []int{1, 1, 2, 1}) {
		t.Fatalf("batches %v", b.sizes)
	}
}
