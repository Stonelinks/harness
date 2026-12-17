package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Stonelinks/harness"
	"github.com/google/uuid"
)

// Use the same home as the launched process, including Kimi's per-run config.
func providerHome(provider string, env []string) string {
	key, subdir := "", ""
	switch provider {
	case harness.Claude:
		key, subdir = "CLAUDE_CONFIG_DIR", ".claude"
	case harness.Codex:
		key, subdir = "CODEX_HOME", ".codex"
	case harness.Kimi:
		key, subdir = "KIMI_CODE_HOME", ".kimi-code"
	case harness.Antigravity:
		subdir = ".gemini/antigravity-cli"
	default:
		return ""
	}
	home, override := homeDir(), ""
	for _, entry := range env {
		k, v, _ := strings.Cut(entry, "=")
		switch k {
		case "HOME":
			home = v
		case key:
			override = v
		}
	}
	if override == "" {
		override = filepath.Join(home, subdir)
	}
	if resolved, err := filepath.EvalSymlinks(override); err == nil {
		return resolved
	}
	return override
}

func (r *sessionLaunch) claudeArgs(argv []string) []string {
	// Leave explicit session selection to Claude, including its resume picker.
	for _, arg := range r.extra {
		key, _, _ := strings.Cut(arg, "=")
		switch key {
		case "--session-id", "--resume", "-r", "--continue", "-c", "--fork-session", "--from-pr", "--teleport", "--no-session-persistence":
			return argv
		}
	}
	r.Native = r.Id
	return append([]string{argv[0], "--session-id", r.Native}, argv[1:]...)
}

func validNativeID(provider, id string) bool {
	if provider == harness.Kimi {
		var ok bool
		id, ok = strings.CutPrefix(id, "session_")
		if !ok {
			return false
		}
	}
	return len(id) == 36 && uuid.Validate(id) == nil
}

// nativePath only searches for an already identified session. Resolve symlinks
// before persisting the path: Kimi's temporary home disappears on exit.
func nativePath(root, provider, id string) (string, error) {
	if root == "" || !validNativeID(provider, id) {
		return "", nil
	}
	var pattern string
	switch provider {
	case harness.Claude:
		pattern = "projects/*/" + id + ".jsonl"
	case harness.Codex:
		pattern = "sessions/*/*/*/rollout-*-" + id + ".jsonl"
	case harness.Kimi:
		pattern = "sessions/*/" + id + "/agents/main/wire.jsonl"
	case harness.Antigravity:
		pattern = "conversations/" + id + ".db"
	default:
		return "", nil
	}
	paths, err := fs.Glob(os.DirFS(root), pattern)
	if err != nil || len(paths) == 0 {
		return "", err
	}
	if len(paths) > 1 {
		return "", errors.New("multiple native transcripts for session " + id)
	}
	return filepath.EvalSymlinks(filepath.Join(root, paths[0]))
}

func ownedSession(root, provider string, pid int, started time.Time) string {
	if provider == harness.Kimi || provider == harness.Claude {
		pattern := "locks/sessions/session_*.lock"
		if provider == harness.Claude {
			pattern = "sessions/" + strconv.Itoa(pid) + ".json"
		}
		files, _ := fs.Glob(os.DirFS(root), pattern)
		found := ""
		for _, file := range files {
			data, err := fs.ReadFile(os.DirFS(root), file)
			var lock struct {
				PID       int    `json:"pid"`
				StartedAt int64  `json:"startedAt"`
				SessionID string `json:"sessionId"`
			}
			if err != nil || json.Unmarshal(data, &lock) != nil || lock.PID != pid || lock.StartedAt < started.UnixMilli() {
				continue
			}
			id := lock.SessionID
			if provider == harness.Kimi {
				id = strings.TrimSuffix(filepath.Base(file), ".lock")
			}
			if validNativeID(provider, id) {
				if found != "" && found != id {
					return ""
				}
				found = id
			}
		}
		return found
	}

	// Codex keeps its writer lock open even before it creates a rollout.
	// Antigravity keeps the active conversation's presence lock and DB open.
	dir := filepath.Join(root, "thread-writer-locks")
	if provider == harness.Antigravity {
		dir = filepath.Join(root, "presence")
	}
	found := ""
	for _, path := range processFiles(pid) {
		if filepath.Dir(path) != dir || filepath.Ext(path) != ".lock" {
			continue
		}
		id := strings.TrimSuffix(filepath.Base(path), ".lock")
		if validNativeID(provider, id) {
			if found != "" && found != id {
				return ""
			}
			found = id
		}
	}
	return found
}

func processFiles(pid int) []string {
	var paths []string
	dir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if path, err := os.Readlink(filepath.Join(dir, e.Name())); err == nil {
				paths = append(paths, path)
			}
		}
		return paths
	}
	// macOS has no /proc. Limit lsof to the launched PID and bound its runtime.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, "lsof", "-nP", "-p", strconv.Itoa(pid), "-F0n").Output() //nolint:gosec // pid is the launched CLI
	for field := range bytes.SplitSeq(out, []byte{0}) {
		if name, ok := bytes.CutPrefix(bytes.TrimPrefix(field, []byte{'\n'}), []byte{'n'}); ok {
			paths = append(paths, string(name))
		}
	}
	return paths
}
