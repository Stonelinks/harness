//go:build live

package cli

import (
	"bytes"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Stonelinks/harness"
)

// TestLiveDelegate drives real providers through `harness serve`: from the
// shell with `harness delegate` and a follow-up in the same conversation, and
// from inside another provider through the delegate MCP tool.
func TestLiveDelegate(t *testing.T) {
	stage := os.Getenv("HARNESS_LIVE_DIR")
	if stage == "" {
		t.Skip("set HARNESS_LIVE_DIR to the staged binaries to test signed-in providers")
	}
	providers := strings.Fields(os.Getenv("HARNESS_LIVE_PROVIDERS"))
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	liveHome(t, providers, work)
	cli := filepath.Join(stage, "harness")

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	t.Setenv(GRPCAddrEnv, addr)
	t.Setenv(sessionEnv, "")
	logPath := filepath.Join(t.TempDir(), "serve.log")
	logFile, err := os.Create(logPath) //nolint:gosec // in the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logFile.Close() }()
	serveLog := func() string {
		data, _ := os.ReadFile(logPath) //nolint:gosec // as above
		return string(data)
	}
	serve := exec.Command(cli, "serve", "--listen", addr) //nolint:gosec // the test's own CLI build
	serve.Dir, serve.Stderr = work, logFile
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = serve.Process.Signal(syscall.SIGTERM)
		_ = serve.Wait()
	})
	// It prints this line once its harnesses can be reached.
	for deadline := time.Now().Add(15 * time.Second); !strings.Contains(serveLog(), "serving"); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("harness serve did not start: %s", serveLog())
		}
	}

	run := func(args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, cli, args...) //nolint:gosec // the test's own CLI build
		var stderr bytes.Buffer
		cmd.Dir, cmd.Stderr = work, &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("harness %s: %v\n%s\nserve: %s", strings.Join(args, " "), err, stderr.String(), serveLog())
		}
		return string(out)
	}
	db := testHistoryDB(t)
	// recorded reports whether SQLite holds exactly this exchange for provider.
	recorded := func(provider, prompt, word string) bool {
		rows, err := db.Query("SELECT id FROM sessions WHERE provider=? AND dir=?", provider, work)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		_ = rows.Close()
		for _, id := range ids {
			var reply strings.Builder
			events := recordedEvents(t, db, id)
			for _, e := range events[min(1, len(events)):] {
				if e.Role == "assistant" {
					reply.WriteString(e.Body)
				}
			}
			if len(events) > 0 && events[0].Role == "user" && events[0].Body == prompt && strings.EqualFold(strings.Trim(reply.String(), " \r\n.!*`"), word) {
				return true
			}
		}
		return false
	}

	var served []string
	words := map[string]string{harness.Claude: "alder", harness.Codex: "hazel", harness.Kimi: "larch", harness.Antigravity: "rowan"}
	for _, p := range providers {
		if _, _, err := harness.ACPCommand(p); err != nil {
			t.Logf("%s: not a delegation target: %v", p, err)
			continue
		}
		served = append(served, p)
		word := words[p]
		if out := run("delegate", "--title", "Delegate "+p, p, "easy", livePrompt(word)); !strings.EqualFold(strings.Trim(out, " \r\n.!*`"), word) {
			t.Fatalf("delegate %s printed %q, want %s", p, out, word)
		}
		if !recorded(p, livePrompt(word), word) {
			t.Fatalf("delegate %s: exchange not in SQLite", p)
		}
		// Only the first turn's conversation can answer the follow-up.
		var id string
		if err := db.QueryRow("SELECT s.id FROM sessions s JOIN events e ON e.session=s.id WHERE s.provider=? AND s.dir=? AND e.seq=0 AND e.role='user' AND e.body=?", p, work, livePrompt(word)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		const again = "Reply again with only the same word as before."
		if out := run("delegate", "--continue", id, again); !strings.EqualFold(strings.Trim(out, " \r\n.!*`"), word) {
			t.Fatalf("delegate --continue %s printed %q, want %s", p, out, word)
		}
		if title, source := titleOf(t, db, id); title != "Delegate "+p || source != titleExplicit {
			t.Fatalf("delegate --continue %s: title %q (%s)", p, title, source)
		}
		var users, runs int
		if err := db.QueryRow("SELECT (SELECT count(*) FROM events WHERE session=?1 AND role='user'), (SELECT count(*) FROM invocations WHERE session=?1)", id).Scan(&users, &runs); err != nil || users != 2 || runs != 2 {
			t.Fatalf("delegate --continue %s: %d prompts and %d invocations in SQLite, %v", p, users, runs, err)
		}
		// A run's system prompt file reaches the agent: natively for Claude and
		// Kimi, over ACP for Codex and Antigravity.
		prompt := filepath.Join(work, "sp-"+p+".md")
		if err := os.WriteFile(prompt, []byte("The code word is "+word+"sp. When asked for the code word, reply with only that word."), 0o600); err != nil {
			t.Fatal(err)
		}
		if out := run("run", "--system-prompt-file", prompt, p, "easy", "Reply with only the code word from your instructions."); !strings.EqualFold(strings.Trim(out, " \r\n.!*`•"), word+"sp") { // Kimi's one-shot output bullets the reply
			t.Fatalf("run --system-prompt-file %s printed %q, want %ssp", p, out, word)
		}
	}
	if len(served) == 0 {
		t.Skip("none of the selected providers has an ACP server")
	}

	// With no daemon named, harness keeps this machine's own running, as it
	// does a remote's: started on demand, kept between commands, replaced when
	// its build is not the caller's.
	local := func(args ...string) (string, string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, cli, args...) //nolint:gosec // the test's own CLI build
		var stderr bytes.Buffer
		cmd.Dir, cmd.Stderr = work, &stderr
		cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, GRPCAddrEnv+"=") })
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("harness %s on its own daemon: %v\n%s", strings.Join(args, " "), err, stderr.String())
		}
		return string(out), stderr.String()
	}
	status := func() string { out, _ := local("serve", "status"); return strings.TrimSpace(out) }
	if got := status(); got != "daemon\tstopped" {
		t.Fatalf("daemon before any command: %q", got)
	}
	if out, _ := local("delegate", served[0], "easy", livePrompt("aspen")); !strings.EqualFold(strings.Trim(out, " \r\n.!*`"), "aspen") {
		t.Fatalf("delegation that starts the daemon printed %q", out)
	}
	first := status()
	if !strings.HasPrefix(first, "daemon\trunning (pid ") {
		t.Fatalf("daemon after a delegation: %q", first)
	}
	if _, progress := local("delegate", served[0], "easy", livePrompt("aspen")); status() != first || strings.Contains(progress, "up to date") {
		t.Fatalf("a second delegation replaced the daemon: %q then %q\n%s", first, status(), progress)
	}
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), ".local", "share", "harness", "serve.sha256"), []byte("stale\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, progress := local("delegate", served[0], "easy", livePrompt("aspen")); !strings.Contains(progress, "bringing it up to date") || status() == first || !strings.HasPrefix(status(), "daemon\trunning (pid ") {
		t.Fatalf("a daemon from another build was kept: %q then %q\n%s", first, status(), progress)
	}
	if out, _ := local("serve", "stop"); strings.TrimSpace(out) != "daemon\tstopped" {
		t.Fatalf("serve stop: %q", out)
	}
	// A plain run brings the daemon up, so its agent can always delegate.
	for _, driver := range providers {
		if driver == harness.Antigravity {
			continue
		}
		out, _ := local(driver, "easy", `Call the delegate tool with harness "`+served[0]+`", tier "easy" and this exact prompt: "Reply with only this word: rowan". Then reply with only the text the tool returned.`)
		if !strings.Contains(strings.ToLower(out), "rowan") || !strings.HasPrefix(status(), "daemon\trunning (pid ") {
			t.Fatalf("%s delegating through a daemon its run started: %q, %s", driver, out, status())
		}
		break
	}

	// Every agent reaches the recall tool: delegated ones through the daemon,
	// local ones through their own CLI. The test binary refuses outside
	// connections, so the tool's own failure text proves the call was made.
	// An agent may quote the whole error or only its cause.
	recalled := func(out string) bool {
		return strings.Contains(out, "recall failed") || strings.Contains(out, "live test history is local")
	}
	const recall = `Call the recall tool with the query "indentation". Then reply with only the exact text the tool returned.`
	if slices.Contains(providers, harness.Antigravity) {
		// Its CLI takes servers for one run only over ACP, so the tool is saved
		// in its configuration, where a delegated run's own server joins it.
		run("mcp", "install")
	}
	for _, p := range served {
		if out := run("delegate", p, "easy", recall); !recalled(out) {
			t.Fatalf("%s delegated: recall tool not reached: %q", p, out)
		}
	}
	// The guide reaches each agent twice over: as the skill the runs above
	// installed where its CLI loads skills, and from the guide tool.
	manifest := filepath.Join(t.TempDir(), "skills.json")
	if err := os.WriteFile(manifest, []byte(`{"skills":["harness"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := run("check", "--tools", "--manifest", manifest, "--tier", "easy", "--harness", strings.Join(providers, ",")); strings.Count(out, "skills-missing") != len(providers) {
		t.Fatalf("skill check covered the wrong providers:\n%s", out)
	}
	const guide = `Call the guide tool. Then reply with only the heading of its section about verifying.`
	for _, p := range served {
		if out := run("delegate", p, "easy", guide); !strings.Contains(strings.ToLower(out), "different agent") {
			t.Fatalf("%s delegated: guide tool not reached: %q", p, out)
		}
	}
	for _, p := range providers {
		if out := run(p, "easy", recall); !recalled(out) {
			t.Fatalf("%s local: recall tool not reached: %q", p, out)
		}
	}

	// A provider that takes per-run MCP servers hands the same kind of task on.
	target, inner := served[len(served)-1], "Reply with only this word: maple"
	for _, driver := range providers {
		if driver == harness.Antigravity || driver == target {
			continue
		}
		out := run(driver, "easy", `Call the delegate tool with harness "`+target+`", tier "easy" and this exact prompt: "`+inner+`". Then reply with only the text the tool returned.`)
		if !strings.Contains(strings.ToLower(out), "maple") || !recorded(target, inner, "maple") {
			t.Fatalf("%s delegating to %s through the MCP tool: output %q", driver, target, out)
		}
		var linked int
		if err := db.QueryRow("SELECT count(*) FROM sessions AS child JOIN sessions AS parent ON parent.id = child.parent_session_id JOIN events AS e ON e.session = child.id WHERE e.seq=0 AND e.role='user' AND e.body=? AND parent.provider=?", inner, driver).Scan(&linked); err != nil || linked != 1 {
			t.Fatalf("MCP child linked to %s: count %d, %v", driver, linked, err)
		}
		t.Logf("%d shell delegations (%s) and one from %s to %s through the MCP tool, each verified in SQLite", len(served), strings.Join(served, ", "), driver, target)
		return
	}
	t.Logf("%d shell delegations (%s) verified in SQLite; no second provider selected to drive the MCP tool", len(served), strings.Join(served, ", "))
}
