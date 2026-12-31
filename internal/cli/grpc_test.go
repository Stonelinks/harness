package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	"github.com/Stonelinks/harness/internal/sshremote"
	acp "github.com/coder/acp-go-sdk"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

type daemonFixture struct {
	addr    string
	drain   chan struct{}
	stopped chan struct{}
	local   harness.Local
	pidFile string
}

func testDaemon(t *testing.T) daemonFixture { return testDaemonOn(t, "127.0.0.1:0") }

func testDaemonOn(t *testing.T, listen string) daemonFixture {
	return testDaemonHelper(t, listen, "TestHelperProcess")
}

func testDaemonHelper(t *testing.T, listen, helper string) daemonFixture {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	d := daemonFixture{drain: make(chan struct{}), stopped: make(chan struct{}), pidFile: filepath.Join(t.TempDir(), "pid")}
	d.local = harness.Local{Argv: []string{"/bin/sh", "-c", `echo $$ > "$HARNESS_TEST_PID"; exec "$0" -test.run="$1"`, os.Args[0], "^" + helper + "$"}, Env: append(os.Environ(), "HARNESS_TEST_HELPER=acp", "HARNESS_TEST_PID="+d.pidFile)}
	ready := make(chan string)
	var serveErr error
	go func() {
		offered := []string{"fake", harness.Claude, harness.Codex, harness.Kimi, harness.Antigravity}
		serveErr = serve(ctx, d.drain, listen, d.local, []string{"fake", "absent"}, offered, func(addr string) { ready <- addr })
		close(d.stopped)
	}()
	select {
	case d.addr = <-ready:
	case <-d.stopped:
		cancel()
		t.Fatalf("serve: %v", serveErr)
	}
	t.Cleanup(func() {
		cancel()
		<-d.stopped
		if serveErr != nil {
			t.Errorf("serve: %v", serveErr)
		}
	})
	return d
}

func TestGRPCTurnMatchesLocal(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mockBank(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	d := testDaemon(t)
	req := harness.ACPRequest{Via: d.local, Harness: "fake", Dir: t.TempDir(), Model: "m1", Prompt: "go", Approve: func(cmd string) bool { return cmd == "echo ok" }}
	local, err := ACPPrompt(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	start := newTurn(harness.Resolution{Harness: "fake", Model: req.Model}, req.Dir, req.Prompt, false)
	remote, err := recordTurn(t.Context(), start, false, nil, func(emit emitUpdate) (acp.StopReason, error) {
		return remoteTurn(t.Context(), d.addr, start, req.Approve, nil, emit)
	})
	if err != nil || remote != local || remote.Text != "model=m1 good=yes evil=no unsupported=refused" {
		t.Fatalf("remote %+v local %+v: %v", remote, local, err)
	}
	db := testHistoryDB(t)
	var other string
	if err := db.QueryRow("SELECT id FROM sessions WHERE id<>?", start.Session.Id).Scan(&other); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(recordedEvents(t, db, other), recordedEvents(t, db, start.Session.Id)) || !reflect.DeepEqual(recordedTraces(t, db, other, "acp"), recordedTraces(t, db, start.Session.Id, "acp")) {
		t.Fatal("local and delegated transcripts or original trace bytes differ")
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM sessions").Scan(&count); err != nil || count != 2 {
		t.Fatalf("daemon opened an extra session: %d %v", count, err)
	}

	_, partial, err := Delegate(t.Context(), d.addr, "", harness.Resolution{Harness: "fake", Model: "interrupt"}, req.Dir, "stop", false, false, "", nil)
	if err == nil || !strings.HasPrefix(partial.Text, "model=interrupt") {
		t.Fatalf("lost partial reply: %q, %v", partial.Text, err)
	}
	var body, outcome string
	if err := db.QueryRow("SELECT e.body,i.outcome FROM events e JOIN invocations i USING(session) JOIN sessions s ON s.id=e.session WHERE s.model='interrupt' AND e.role='assistant'").Scan(&body, &outcome); err != nil || body != partial.Text || outcome != "failed" {
		t.Fatalf("partial history: %q %q %v", body, outcome, err)
	}
}

func TestDelegateDeniedWithoutAnswer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(HistoryEnv, "")
	t.Setenv(MemoryBankEnv, "off")
	d := testDaemon(t)
	id, reply, err := Delegate(t.Context(), d.addr, "", harness.Resolution{Harness: harness.Antigravity, Model: "denied"}, t.TempDir(), "go", false, false, "", nil)
	if id == "" || reply.Text != "" || err == nil || !strings.Contains(err.Error(), "permission denied") || !strings.Contains(err.Error(), "no answer") {
		t.Fatalf("denied Antigravity turn: id %q reply %+v error %v", id, reply, err)
	}
	var outcome string
	if err := testHistoryDB(t).QueryRow("SELECT outcome FROM invocations WHERE session=?", id).Scan(&outcome); err != nil || outcome != "failed" {
		t.Fatalf("recorded outcome %q, %v", outcome, err)
	}
	for _, test := range []struct{ provider, model, text string }{
		{"fake", "denied", ""},
		{harness.Antigravity, "quiet", ""},
		{harness.Antigravity, "denied_reply", "model=denied_reply good=no evil=no unsupported=refused"},
	} {
		id, reply, err := Delegate(t.Context(), d.addr, "", harness.Resolution{Harness: test.provider, Model: test.model}, t.TempDir(), "go", false, false, "", nil)
		if id == "" || reply.Text != test.text || err != nil {
			t.Errorf("%s/%s: id %q reply %+v error %v; want text %q", test.provider, test.model, id, reply, err, test.text)
		}
	}
}

func TestNestedDelegateHistory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(sessionEnv, "")
	t.Setenv(delegateDepthEnv, "")
	mockBank(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	})
	d := testDaemon(t)
	t.Setenv(GRPCAddrEnv, d.addr)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	if _, _, err := Delegate(ctx, "", "", harness.Resolution{Harness: "fake", Model: "branch"}, home, "branch", false, false, "", nil); err != nil {
		t.Fatal(err)
	}
	sessions, err := History("")
	if err != nil || len(sessions) != 3 {
		t.Fatalf("delegated sessions: %+v, %v", sessions, err)
	}
	ids := map[string]string{}
	for _, s := range sessions {
		ids[s.Title] = s.ID
	}
	parent := ""
	chain := []string{"branch", "twig", "leaf"}
	for i, title := range chain {
		id := ids[title]
		detail := sessionDetail(t, id)
		if (parent == "" && detail.Parent != nil) || (parent != "" && (detail.Parent == nil || *detail.Parent != parent)) {
			t.Fatalf("%s: parent %+v, want %q", title, detail.Parent, parent)
		}
		children := []string{}
		if i+1 < len(chain) {
			children = []string{ids[chain[i+1]]}
		}
		if !reflect.DeepEqual(detail.Children, children) || len(detail.Transcript) == 0 || detail.Transcript[0].Body != title {
			t.Fatalf("%s links or transcript: %+v", title, detail)
		}
		if len(detail.Invocations) != 1 {
			t.Fatalf("invocations: %+v", detail.Invocations)
		}
		inv := detail.Invocations[0]
		if inv.Kind != "acp" || inv.Outcome == nil || *inv.Outcome != "succeeded" || inv.FinishedAt == nil || *inv.FinishedAt < inv.StartedAt || inv.ExitCode != nil {
			t.Fatalf("%s invocation: %+v", title, inv)
		}
		parent = id
	}
}

func TestLargeDelegation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mockBank(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	d := testDaemon(t)
	prompt := strings.Repeat("12345678", 700<<10)
	_, r, err := Delegate(t.Context(), d.addr, "", harness.Resolution{Harness: "fake", Model: "large"}, t.TempDir(), prompt, false, false, "", nil)
	if err != nil || r.Text != prompt {
		t.Fatalf("large round trip: %d bytes, %v", len(r.Text), err)
	}
	db := testHistoryDB(t)
	var body string
	var raw []byte
	err = db.QueryRow("SELECT body,payload FROM events e JOIN trace_events t USING(session) WHERE role='assistant'").Scan(&body, &raw)
	if err != nil || body != prompt || !bytes.Contains(raw, []byte(prompt)) || !bytes.Contains(raw, []byte("future_field")) {
		t.Fatalf("large history: %d text bytes, %d raw bytes, %v", len(body), len(raw), err)
	}
}

func TestHealthAndDrain(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	d := testDaemon(t)
	conn, err := dialDaemon(d.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	h := healthpb.NewHealthClient(conn)
	for id, want := range map[string]healthpb.HealthCheckResponse_ServingStatus{"": healthpb.HealthCheckResponse_SERVING, "harness/fake": healthpb.HealthCheckResponse_SERVING, "harness/absent": healthpb.HealthCheckResponse_NOT_SERVING} {
		for range 2 {
			got, err := h.Check(ctx, &healthpb.HealthCheckRequest{Service: id})
			if err != nil || got.Status != want {
				t.Fatalf("%s: %v, %v", id, got, err)
			}
		}
	}
	if _, err := h.Check(ctx, &healthpb.HealthCheckRequest{Service: "other"}); status.Code(err) != codes.NotFound {
		t.Fatalf("unknown health %v", err)
	}
	t.Setenv(GRPCAddrEnv, d.addr)
	t.Setenv(delegateDepthEnv, "2")
	server := ToolsMCP(false)["harness"]
	if !reflect.DeepEqual(server.Args, []string{"mcp", "--safe"}) || server.Env[delegateDepthEnv] != "2" || server.Env[GRPCAddrEnv] != d.addr {
		t.Fatalf("delegate tool: %+v", server)
	}
	if _, err := os.Stat(d.pidFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("health launched an agent: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".local", "share", "harness", "history.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("health created history: %v", err)
	}
	watch, err := h.Watch(ctx, &healthpb.HealthCheckRequest{Service: "harness/fake"})
	if err != nil {
		t.Fatal(err)
	}
	if res, err := watch.Recv(); err != nil || res.Status != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("initial health: %v, %v", res, err)
	}

	start := newTurn(harness.Resolution{Harness: "fake", Model: "m1"}, t.TempDir(), "go", false)
	rejected := func(code codes.Code) {
		t.Helper()
		_, err := remoteTurn(ctx, d.addr, start, func(string) bool { return false }, nil, func(*pb.Update) error { return nil })
		if status.Code(err) != code {
			t.Fatalf("admission: %v", err)
		}
	}
	start.Depth = maxDelegateDepth
	rejected(codes.FailedPrecondition)
	start.Depth = 0
	start.Session.Provider = "absent"
	rejected(codes.Unavailable)
	start.Session.Provider = "fake"
	stream, err := pb.NewDelegationClient(conn).Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = stream.Send(&pb.RunRequest{Value: &pb.RunRequest_Start{Start: start}}); err != nil {
		t.Fatal(err)
	}
	// Hold the turn on its first permission request while the daemon drains.
	for {
		msg, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		p := msg.GetPermission()
		if p == nil {
			continue
		}
		if p.Id == 1 {
			close(d.drain)
			if res, err := watch.Recv(); err != nil || res.Status != healthpb.HealthCheckResponse_NOT_SERVING {
				t.Fatalf("drain health: %v, %v", res, err)
			}
			rejected(codes.Unavailable)
			if server := ToolsMCP(true)["harness"]; server.Delegates || !reflect.DeepEqual(server.Args, []string{"mcp", "--no-delegate"}) {
				t.Fatalf("offered a draining daemon: %+v", server)
			}
		}
		err = stream.Send(&pb.RunRequest{Value: &pb.RunRequest_Decision{Decision: &pb.PermissionDecision{Id: p.Id}}})
		if err != nil {
			t.Fatal(err)
		}
		if p.Id == 2 {
			break
		}
	}
	var reason string
	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if msg.GetStopReason() != "" {
			reason = msg.GetStopReason()
		}
	}
	if reason != "end_turn" {
		t.Fatalf("lost running turn during drain: %q", reason)
	}
	select {
	case <-d.stopped:
	case <-ctx.Done():
		t.Fatal("health watch held daemon open")
	}
}

func TestConcurrentLocalDaemonUpgrade(t *testing.T) {
	// A short home keeps the socket and all daemon state in this directory.
	home, err := os.MkdirTemp("/tmp", "harness-upgrade-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	bin := filepath.Join(home, "harness")
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/harness").CombinedOutput(); err != nil { //nolint:gosec // build the CLI in the test home
		t.Fatalf("build CLI: %v\n%s", err, out)
	}
	t.Setenv("HOME", home)
	write(t, filepath.Join(home, "codex"), "#!/bin/sh\necho fixture-reply\n")
	run := func(args ...string) string {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // private CLI and fake agent
		cmd.Dir = home
		cmd.Env = []string{"HOME=" + home, "PATH=" + home + ":/usr/bin:/bin", HistoryEnv + "=off", "HARNESS_PATH_CLIS=1"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("%v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	t.Cleanup(func() { run("serve", "stop", "--force") })
	pid := filepath.Join(stateDir(), "serve.pid")
	// Isolated turns do not need the delegation daemon. Only default launches upgrade it.
	if _, err := os.Stat("/usr/bin/bwrap"); err == nil || runtime.GOOS == "darwin" {
		got := run("run", "--safe", "codex", "easy", "go")
		if _, err := os.Stat(pid); !os.IsNotExist(err) || !strings.Contains(got, "fixture-reply") {
			t.Fatalf("isolated launch: pid error %v, output %s", err, got)
		}
	}
	launch := func() string { return run("run", "codex", "easy", "go") }
	launch()
	initial := string(read(t, pid))
	write(t, filepath.Join(stateDir(), "serve.sha256"), "old\n")
	write(t, filepath.Join(stateDir(), "harness.sha256"), "old\n")
	results := make(chan string, 6)
	for range cap(results) {
		go func() { results <- launch() }()
	}
	var output strings.Builder
	for range cap(results) {
		output.WriteString(<-results)
	}
	got := output.String()
	if string(read(t, pid)) == initial || strings.Count(got, "bringing it up to date") != 1 || strings.Count(got, "daemon: stopping") != 1 ||
		strings.Contains(got, "no daemon") || strings.Count(got, "fixture-reply") != cap(results) {
		t.Errorf("expected one upgrade and six completed turns:\n%s", got)
	}
}

func TestLocalUpgradeWaitsForParentAndChild(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(HistoryEnv, "off")
	t.Setenv(delegateDepthEnv, "1")
	addr := localAddr()
	if path := strings.TrimPrefix(addr, "unix:"); filepath.Dir(filepath.Dir(path)) == "/tmp" {
		t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(path)) })
	}
	d := testDaemonOn(t, addr)
	t.Setenv(GRPCAddrEnv, d.addr)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	// StopDaemon sees no PID in the fixture, so completion means it got the lock.
	script := "R=" + sshremote.Quote(stateDir()) + "; " + sshremote.Locked(`echo locked; `+(Remote{}).stopForUpgrade())
	upgrade := exec.CommandContext(ctx, "sh", "-c", script) //nolint:gosec // synthetic deployment in a private home
	out, err := upgrade.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	res := harness.Resolution{Harness: "fake", Model: "m1"}
	start := newTurn(res, t.TempDir(), "parent", false)
	approve := func(string) bool {
		if upgrade.Process != nil {
			return false
		}
		if err := upgrade.Start(); err != nil {
			t.Fatal(err)
		}
		if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "locked\n" {
			_ = upgrade.Wait()
			t.Fatalf("deployment lock: %q %v", line, err)
		}
		go func() { done <- upgrade.Wait() }()
		_, reply, err := Delegate(ctx, "", "", res, t.TempDir(), "child", true, false, "", nil)
		if err != nil || !strings.HasPrefix(reply.Text, "model=m1") {
			t.Fatalf("nested delegation: %+v, %v", reply, err)
		}
		select {
		case err := <-done:
			t.Fatalf("upgraded during parent: %v", err)
		default:
		}
		return false
	}
	if got, err := remoteTurn(ctx, d.addr, start, approve, nil, func(*pb.Update) error { return nil }); err != nil || got != "end_turn" {
		t.Fatalf("parent: %s %v", got, err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("upgrade blocked after parent finished")
	}

	// A late admission cannot block the upgrader's drain.
	f, err := os.Open(filepath.Join(stateDir(), "serve.idle"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if _, err := remoteTurn(ctx, d.addr, start, approve, nil, func(*pb.Update) error { return nil }); status.Code(err) != codes.Unavailable {
		t.Fatalf("late admission: %v", err)
	}
}

func TestIdleHealthWatchDrains(t *testing.T) {
	d := testDaemon(t)
	conn, err := dialDaemon(d.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	watch, err := healthpb.NewHealthClient(conn).Watch(ctx, &healthpb.HealthCheckRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := watch.Recv(); err != nil || got.Status != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("initial status: %v, %v", got, err)
	}
	close(d.drain)
	if got, err := watch.Recv(); err != nil || got.Status != healthpb.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("final status: %v, %v", got, err)
	}
	if _, err := watch.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("watch ended with %v", err)
	}
}

func TestContinueDelegation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(sessionEnv, "")
	t.Setenv(delegateDepthEnv, "")
	mockBank(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	d := testDaemon(t)
	id, first, err := Delegate(t.Context(), d.addr, "", harness.Resolution{Harness: "fake", Model: "m1"}, t.TempDir(), "one", true, false, "", nil)
	if err != nil || strings.Contains(first.Text, "resumed") {
		t.Fatalf("first turn: %+v, %v", first, err)
	}
	db := testHistoryDB(t)
	events, traces := recordedEvents(t, db, id), recordedTraces(t, db, id, "acp")

	saved, err := SavedSession(id, true)
	if err != nil || saved.Yolo || saved.Native != first.Session {
		t.Fatalf("saved session: %+v, %v", saved, err)
	}
	second, err := Continue(t.Context(), d.addr, saved, "two", "", nil)
	// --safe on the follow-up withdrew the first turn's approval.
	if err != nil || second.Text != "model=m1 good=no evil=no unsupported=refused resumed=yes" {
		t.Fatalf("continued turn: %+v, %v", second, err)
	}
	after, rawAfter := recordedEvents(t, db, id), recordedTraces(t, db, id, "acp")
	n := len(events)
	if n == 0 || len(after) != 2*n || !reflect.DeepEqual(after[:n], events) || after[n].Role != "user" || after[n].Body != "two" {
		t.Fatalf("transcript after the second turn: %v", after)
	}
	if len(traces) == 0 || len(rawAfter) != 2*len(traces) || !reflect.DeepEqual(rawAfter[:len(traces)], traces) {
		t.Fatalf("traces after the second turn: %d, was %d", len(rawAfter), len(traces))
	}
	runs := sessionDetail(t, id).Invocations
	if len(runs) != 2 || runs[1].Kind != "acp" || runs[1].Outcome == nil || *runs[1].Outcome != "succeeded" {
		t.Fatalf("invocations: %+v", runs)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM sessions").Scan(&count); err != nil || count != 1 {
		t.Fatalf("sessions after continuing: %d %v", count, err)
	}

	if _, err := SavedSession("00000000-0000-4000-8000-000000000000", false); err == nil || !strings.Contains(err.Error(), "unknown session") {
		t.Fatalf("unknown session: %v", err)
	}
	if _, err := db.Exec("UPDATE sessions SET native=''"); err != nil {
		t.Fatal(err)
	}
	if _, err := SavedSession(id, false); err == nil {
		t.Fatal("continued a session with no provider conversation")
	}
}

func TestChromeDelegation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mockBank(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	d := testDaemon(t)
	_, direct, err := (Config{}).Prompt(t.Context(), harness.ACPRequest{
		Via: d.local, Harness: harness.Claude, Chrome: true, Model: "chrome", Dir: t.TempDir(), Prompt: "go",
	})
	if err != nil || !strings.Contains(direct.Text, "chrome=true") {
		t.Fatalf("configured chrome turn: %+v, %v", direct, err)
	}
	id, first, err := Delegate(t.Context(), d.addr, "", harness.Resolution{Harness: harness.Claude, Model: "chrome"}, t.TempDir(), "one", false, true, "", nil)
	if err != nil || !strings.Contains(first.Text, "chrome=true") || strings.Contains(first.Text, "resumed") {
		t.Fatalf("first chrome turn: %+v, %v", first, err)
	}
	saved, err := SavedSession(id, false)
	if err != nil || saved.Chrome {
		t.Fatalf("chrome persisted beyond its invocation: %+v, %v", saved, err)
	}
	saved.Chrome = true // the current --chrome, not the first turn's setting
	second, err := Continue(t.Context(), d.addr, saved, "two", "", nil)
	if err != nil || !strings.Contains(second.Text, "chrome=true") || !strings.Contains(second.Text, "resumed=yes") {
		t.Fatalf("continued chrome turn: %+v, %v", second, err)
	}
	saved.Chrome = false
	third, err := Continue(t.Context(), d.addr, saved, "three", "", nil)
	if err != nil || !strings.Contains(third.Text, "chrome=false") {
		t.Fatalf("chrome was inherited by another invocation: %+v, %v", third, err)
	}
}

// A system prompt reaches the agent for its own turn only.
func TestSystemPromptDelegation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mockBank(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	d := testDaemon(t)
	id, first, err := Delegate(t.Context(), d.addr, "", harness.Resolution{Harness: harness.Claude, Model: "system"}, t.TempDir(), "one", false, false, "be brief", nil)
	if err != nil || !strings.Contains(first.Text, "system=be brief") {
		t.Fatalf("first turn: %+v, %v", first, err)
	}
	saved, err := SavedSession(id, false)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Continue(t.Context(), d.addr, saved, "two", "be brief", nil)
	if err != nil || !strings.Contains(second.Text, "system=be brief") || !strings.Contains(second.Text, "resumed=yes") {
		t.Fatalf("continued turn: %+v, %v", second, err)
	}
	third, err := Continue(t.Context(), d.addr, saved, "three", "", nil)
	if err != nil || strings.Contains(third.Text, "be brief") {
		t.Fatalf("the system prompt was stored: %+v, %v", third, err)
	}
}

// An agent's recall reaches the bank of the caller that delegated its turn,
// through the daemon it runs under, and a failure there reaches the agent.
func TestDelegatedRecall(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(sessionEnv, "")
	t.Setenv(delegateDepthEnv, "")
	t.Setenv(recallTurnEnv, "")
	status := http.StatusOK
	mockBank(t, func(req *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(req.URL.Path, "/memories/recall") {
			return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
		}
		return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(strings.NewReader(`{"results":[{"text":"Tabs, not spaces"}]}`))}, nil
	})
	d := testDaemon(t)
	_, reply, err := Delegate(t.Context(), d.addr, "", harness.Resolution{Harness: "fake", Model: "recall"}, t.TempDir(), "go", true, false, "", nil)
	if err != nil || reply.Text != `model=recalled="- Tabs, not spaces ()\n" err=<nil>` {
		t.Fatalf("delegated recall: %+v, %v", reply, err)
	}
	status = http.StatusBadGateway
	_, reply, err = Delegate(t.Context(), d.addr, "", harness.Resolution{Harness: "fake", Model: "recall"}, t.TempDir(), "go", true, false, "", nil)
	if err != nil || !strings.HasPrefix(reply.Text, `model=recalled="" err=`) || !strings.Contains(reply.Text, "Bad Gateway") {
		t.Fatalf("failed delegated recall: %+v, %v", reply, err)
	}
	_, reply, err = Delegate(t.Context(), d.addr, "box", harness.Resolution{Harness: "fake", Model: "recall"}, t.TempDir(), "go", true, false, "", nil)
	if err != nil || !strings.Contains(reply.Text, "caller recall unavailable") || strings.Contains(reply.Text, "Bad Gateway") {
		t.Fatalf("remote recall exposed bank error: %+v, %v", reply, err)
	}
	// Outside a running turn there is no caller to ask.
	t.Setenv(GRPCAddrEnv, d.addr)
	t.Setenv(recallTurnEnv, "00000000-0000-4000-8000-000000000000")
	if _, err := Recall(t.Context(), "indentation"); err == nil || !strings.Contains(err.Error(), "no running turn") {
		t.Fatalf("recall for a finished turn: %v", err)
	}
}

// This machine's daemon listens on a socket in the state directory of its home.
func TestLocalDaemonAddress(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(sessionEnv, "")
	t.Setenv(delegateDepthEnv, "")
	t.Setenv(recallTurnEnv, "")
	mockBank(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	// A home too deep for a socket path gets one under a private /tmp dir, the same each time.
	addr := localAddr()
	path := strings.TrimPrefix(addr, "unix:")
	if len(filepath.Join(home, ".local", "share", "harness", "serve.sock")) > 100 && (filepath.Dir(filepath.Dir(path)) != "/tmp" || addr != localAddr()) {
		t.Fatalf("socket for a deep home: %s", addr)
	}
	if len(path) > 100 || !strings.HasPrefix(addr, "unix:") {
		t.Fatalf("local address %s", addr)
	}
	t.Cleanup(func() {
		if filepath.Dir(filepath.Dir(path)) == "/tmp" {
			_ = os.RemoveAll(filepath.Dir(path))
		} else {
			_ = os.Remove(path)
		}
	})
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if err := removeStaleSocket(link); err == nil {
		t.Fatal("accepted a symlink to a stale socket")
	}
	if target, err := os.Readlink(link); err != nil || target != path {
		t.Fatalf("changed socket link: %q, %v", target, err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("removed socket through symlink: %v", err)
	}
	d := testDaemonOn(t, addr)
	if d.addr != addr {
		t.Fatalf("daemon address %s, want %s", d.addr, addr)
	}
	if info, err := os.Stat(filepath.Dir(path)); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("socket dir is not private to its user: %v, %v", info, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("socket is not private to its user: %v, %v", info, err)
	}
	// No PID file exists. A second launch must leave this daemon reachable.
	if err := removeStaleSocket(path); !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("live socket: %v", err)
	}
	t.Setenv(GRPCAddrEnv, "")
	_, reply, err := Delegate(t.Context(), "", "", harness.Resolution{Harness: "fake", Model: "m1"}, t.TempDir(), "go", true, false, "", nil)
	if err != nil || !strings.HasPrefix(reply.Text, "model=m1") {
		t.Fatalf("delegation over the socket: %+v, %v", reply, err)
	}
	if server := ToolsMCP(true)["harness"]; !server.Delegates || len(server.Env) != 0 {
		t.Fatalf("a run on this machine's own daemon: %+v", server)
	}

	// A daemon named by the environment is used as it is, never managed.
	t.Setenv(GRPCAddrEnv, "127.0.0.1:1")
	if got, _, done, err := (Remote{}).Daemon(t.Context()); err != nil || got != "127.0.0.1:1" {
		t.Fatalf("named daemon: %s, %v", got, err)
	} else {
		done()
	}
	// Only an executable named harness manages one: a test never starts a daemon.
	t.Setenv(GRPCAddrEnv, "")
	if _, _, _, err := (Remote{}).Daemon(t.Context()); err == nil || !strings.Contains(err.Error(), "named harness") {
		t.Fatalf("managed a daemon from the test binary: %v", err)
	}
}
