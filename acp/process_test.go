package acp_test

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Stonelinks/harness/acp"
)

func start(t *testing.T, cmd *exec.Cmd) *acp.Process {
	t.Helper()
	p, err := acp.StartProcess(cmd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = p.Kill()
		_ = p.Stdin.Close()
		_ = p.Stdout.Close()
		_ = p.Stderr.Close()
		_ = p.Wait()
	})
	return p
}

func TestProcessWaitPreservesOutput(t *testing.T) {
	cmd := exec.Command("sh", "-c", `read -r line && printf '%s' "$line:$VALUE" && pwd >&2`)
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"VALUE=configured"}
	attr := &syscall.SysProcAttr{Setsid: true}
	cmd.SysProcAttr = attr
	p := start(t, cmd)
	if _, err := io.WriteString(p.Stdin, "hello\n"); err != nil {
		t.Fatal(err)
	}
	if err := p.Stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(p.Stdout)
	if err != nil || string(out) != "hello:configured" {
		t.Fatalf("stdout after Wait = %q, %v", out, err)
	}
	data, err := io.ReadAll(p.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(cmd.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := filepath.EvalSymlinks(strings.TrimSpace(string(data))); err != nil || got != dir {
		t.Fatalf("stderr after Wait = %q, %v", data, err)
	}
	if !cmd.SysProcAttr.Setsid || attr.Setpgid || p.Wait() != nil {
		t.Fatal("changed supplied attributes or repeated Wait result")
	}
}

func TestProcessKillGroupAndDrain(t *testing.T) {
	cmd := exec.Command("sh", "-c", `sleep 60 & printf '%d\n' "$!"; printf diagnostic >&2; printf ready; read -r line`)
	p := start(t, cmd)
	out := bufio.NewReader(p.Stdout)
	var child int
	if _, err := fmt.Fscanln(out, &child); err != nil {
		t.Fatal(err)
	}
	pgid, err := syscall.Getpgid(child)
	if err != nil || pgid != cmd.Process.Pid {
		t.Fatalf("descendant group = %d, want %d, err %v", pgid, cmd.Process.Pid, err)
	}
	prefix := make([]byte, len("ready"))
	if _, err := io.ReadFull(out, prefix); err != nil || string(prefix) != "ready" {
		t.Fatalf("ready = %q, %v", prefix, err)
	}
	waited := make(chan error, 1)
	go func() { waited <- p.Wait() }()
	if err := p.Kill(); err != nil {
		t.Fatal(err)
	}
	waitErr := <-waited
	var exit *exec.ExitError
	if !errors.As(waitErr, &exit) || !errors.Is(p.Wait(), waitErr) || p.Kill() != nil {
		t.Fatalf("kill/wait = %v", waitErr)
	}
	// A surviving sleep would keep stderr open after the leader was reaped.
	drained := make(chan string, 1)
	go func() {
		data, err := io.ReadAll(p.Stderr)
		drained <- fmt.Sprintf("%s/%v", data, err)
	}()
	select {
	case got := <-drained:
		if got != "diagnostic/<nil>" {
			t.Errorf("stderr after Kill and Wait = %q", got)
		}
	case <-time.After(3 * time.Second):
		_ = syscall.Kill(child, syscall.SIGKILL)
		t.Fatal("group member still holds stderr")
	}
}

func TestProcessStartFailure(t *testing.T) {
	cmd := exec.Command("./missing")
	cmd.Dir = t.TempDir()
	if p, err := acp.StartProcess(cmd); p != nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing command = %v, %v", p, err)
	}
	if cmd.Stdin != nil || cmd.Stdout != nil || cmd.Stderr != nil || cmd.SysProcAttr != nil {
		t.Fatal("failed start left closed pipes or group settings on the command")
	}
	cmd = exec.Command("sh", "-c", "exit 0")
	cmd.Stderr = io.Discard
	if p, err := acp.StartProcess(cmd); p != nil || err == nil || cmd.Process != nil || cmd.Stdin != nil {
		t.Fatalf("preconfigured stdio = %v, %v", p, err)
	}
}
