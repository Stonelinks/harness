package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A config in the shape Claude writes: two-space indent, no trailing newline.
const claudeConfig = `{
  "numStartups": 2011,
  "tipsHistory": {
    "a<b>&c": 3
  },
  "projects": {
    "/Users/x/old": {
      "allowedTools": [],
      "hasTrustDialogAccepted": true,
      "lastCost": 0.1234567890123456789
    },
    "/Users/x/asked": {
      "hasTrustDialogAccepted": false,
      "exampleFiles": [
        "a.go"
      ]
    }
  },
  "userID": "abc"
}`

func TestWithClaudeTrust(t *testing.T) {
	// Already trusted: untouched, to the byte.
	out, changed, err := withClaudeTrust([]byte(claudeConfig), "/Users/x/old")
	if err != nil || changed || string(out) != claudeConfig {
		t.Errorf("already trusted: changed %v, err %v", changed, err)
	}

	// A new folder: one entry is added and nothing else moves.
	out, changed, err = withClaudeTrust([]byte(claudeConfig), "/Users/x/new")
	if err != nil || !changed {
		t.Fatalf("new folder: changed %v, err %v", changed, err)
	}
	want := strings.Replace(claudeConfig, `      ]
    }
  },`, `      ]
    },
    "/Users/x/new": {
      "hasTrustDialogAccepted": true
    }
  },`, 1)
	if string(out) != want {
		t.Errorf("new folder:\n%s\nwant:\n%s", out, want)
	}

	// A folder Claude knows but does not trust: only the flag flips.
	out, changed, err = withClaudeTrust([]byte(claudeConfig), "/Users/x/asked")
	want = strings.Replace(claudeConfig, `"hasTrustDialogAccepted": false`, `"hasTrustDialogAccepted": true`, 1)
	if err != nil || !changed || string(out) != want {
		t.Errorf("known, untrusted folder: changed %v, err %v\n%s", changed, err, out)
	}

	// No projects yet.
	out, changed, err = withClaudeTrust([]byte(`{"a": 1}`), `/odd "path"`)
	var got struct {
		Projects map[string]map[string]bool `json:"projects"`
	}
	if err != nil || !changed || json.Unmarshal(out, &got) != nil || !got.Projects[`/odd "path"`][trustKey] {
		t.Errorf("no projects: changed %v, err %v, out %s", changed, err, out)
	}

	for _, bad := range []string{``, `[]`, `{"projects": 3}`, `{"projects": {"/p": []}}`, `{"a": 1`} {
		if _, _, err := withClaudeTrust([]byte(bad), "/p"); err == nil {
			t.Errorf("withClaudeTrust accepted %q", bad)
		}
	}
}

func TestTrustClaude(t *testing.T) {
	home := fakeHome(t)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	config := filepath.Join(home, ".claude.json")
	repo, _ := filepath.EvalSymlinks(t.TempDir())
	write(t, filepath.Join(repo, ".git", "HEAD"), "")
	sub := filepath.Join(repo, "sub")
	write(t, filepath.Join(sub, "f"), "")

	// No config: Claude is not set up, and we do not create its file.
	if _, changed, err := TrustClaude(sub); err == nil || changed {
		t.Errorf("no config: changed %v, err %v", changed, err)
	}
	if _, err := os.Stat(config); err == nil {
		t.Error("TrustClaude created ~/.claude.json")
	}

	if err := os.WriteFile(config, []byte(claudeConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	// Trust is recorded against the repository root, and keeps the file's mode.
	root, changed, err := TrustClaude(sub)
	if err != nil || !changed || root != repo {
		t.Fatalf("TrustClaude = %q, %v, %v; want %q, true", root, changed, err, repo)
	}
	data := read(t, config)
	if !strings.Contains(string(data), `"`+repo+`": {`+"\n"+`      "hasTrustDialogAccepted": true`) || !strings.Contains(string(data), `"lastCost": 0.1234567890123456789`) {
		t.Errorf("config after trust:\n%s", data)
	}
	if info, _ := os.Stat(config); info.Mode().Perm() != 0o600 {
		t.Errorf("config mode = %v", info.Mode().Perm())
	}
	left, _ := filepath.Glob(filepath.Join(home, ".claude.json?*"))
	if len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	// Again: nothing to do, nothing written.
	if _, changed, err := TrustClaude(sub); err != nil || changed {
		t.Errorf("second TrustClaude: changed %v, err %v", changed, err)
	}

	// Another writer holds the lock: give up rather than write under it.
	other := t.TempDir()
	if err := os.Mkdir(config+".lock", 0o700); err != nil {
		t.Fatal(err)
	}
	before := read(t, config)
	if _, changed, err := TrustClaude(other); err == nil || changed || !strings.Contains(err.Error(), "locked") {
		t.Errorf("locked config: changed %v, err %v", changed, err)
	}
	if string(read(t, config)) != string(before) {
		t.Error("config changed while locked")
	}
	_ = os.Remove(config + ".lock")

	// Home is never saved by Claude, so it is left alone.
	if root, changed, err := TrustClaude(home); root != "" || changed || err != nil {
		t.Errorf("home: %q, %v, %v", root, changed, err)
	}

	// Only a yolo TUI run saves trust; one-shot and --safe runs do not.
	res := Resolution{Harness: Claude, Model: "m"}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range []Options{{Prompt: "hi", Yolo: true, Dir: dir}} {
		if c, err := Command(res, o); err != nil || len(c.Notes) != 0 {
			t.Errorf("one-shot: notes %v, err %v", c.Notes, err)
		}
	}
	if c, err := TUICommand(res, Options{Dir: dir}); err != nil || len(c.Notes) != 0 {
		t.Errorf("safe TUI: notes %v, err %v", c.Notes, err)
	}
	if string(read(t, config)) != string(before) {
		t.Error("a one-shot or --safe run changed the config")
	}
	c, err := TUICommand(res, Options{Yolo: true, Dir: dir})
	if err != nil || len(c.Notes) != 1 || !strings.Contains(c.Notes[0], "marked") {
		t.Errorf("yolo TUI: notes %v, err %v", c.Notes, err)
	}
	var got struct {
		Projects map[string]map[string]json.RawMessage `json:"projects"`
	}
	if err := json.Unmarshal(read(t, config), &got); err != nil || string(got.Projects[dir][trustKey]) != "true" {
		t.Errorf("yolo TUI trust for %q: %s, err %v", dir, got.Projects[dir][trustKey], err)
	}
}
