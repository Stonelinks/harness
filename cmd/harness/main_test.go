package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Stonelinks/harness"
	"github.com/Stonelinks/harness/internal/cli"
)

func TestParseRun(t *testing.T) {
	reg := harness.Embedded()
	for _, tc := range []struct {
		args []string
		want runTarget
	}{
		{nil, runTarget{pin: "hard"}},
		{[]string{"codex"}, runTarget{"codex", "hard", ""}},
		{[]string{"claude", "max"}, runTarget{"claude", "max", ""}},
		{[]string{"agy", "fable"}, runTarget{"antigravity", "fable", ""}},
		{[]string{"easy", "fix the lint"}, runTarget{"", "easy", "fix the lint"}},
		{[]string{"gpt-6-luna", "hi"}, runTarget{"codex", "gpt-6-luna", "hi"}},
		{[]string{"claude", "gpt-6-luna"}, runTarget{"claude", "hard", "gpt-6-luna"}},
	} {
		if got, err := parsePositionals(reg, tc.args); err != nil || got != tc.want {
			t.Errorf("parsePositionals(%q) = %+v, %v, want %+v", tc.args, got, err, tc.want)
		}
	}
	var e *exit
	if _, err := parsePositionals(reg, []string{"two", "prompts"}); !errors.As(err, &e) || e.code != 2 {
		t.Errorf("two prompts: %v", err)
	}
}

func TestExecutionFlags(t *testing.T) {
	for _, args := range [][]string{
		{"--on", "box", "--dir", "proj", "--safe", "codex", "hard", "--verbose is broken", "--", "--on", "-v"},
		{"codex", "--safe", "hard", "--dir", "proj", "--verbose is broken", "--on", "box", "--", "--on", "-v"},
	} {
		f, err := parseExecFlags(args)
		want := execFlags{on: "box", dir: "proj", rest: []string{"codex", "hard", "--verbose is broken"}, hasExtra: true, extra: []string{"--on", "-v"}}
		if err != nil || !reflect.DeepEqual(f, want) {
			t.Errorf("flags %q = %+v, %v", args, f, err)
		}
	}
	if f, err := parseExecFlags([]string{"--yolo", "--tui", "--chrome", "claude", "hi"}); err != nil || !f.yolo || !f.tui || !f.chrome {
		t.Errorf("flags = %+v, %v", f, err)
	}
	if id, safe, chrome, err := parseResume([]string{"id", "--safe", "--chrome"}); err != nil || !safe || !chrome || id != "id" {
		t.Errorf("resume = %q, %t, %t, %v", id, safe, chrome, err)
	}
	for _, args := range [][]string{{"--safe", "--yolo"}, {"--bogus"}, {"--on", "-bad"}, {"--dir", ""}, {"--continue", "id", "--on", "box"}, {"resume", "--dir", "x", "id"}, {"delegate", "--continue", "id", ""}} {
		var e *exit
		var out bytes.Buffer
		if err := run(args, &out, &out); !errors.As(err, &e) || e.code != 2 {
			t.Errorf("%q: %v", args, err)
		}
	}
	if _, err := resolveLocalDir(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("accepted missing directory")
	}
}

func TestChromeRejections(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(cli.MemoryOptionalEnv, "1")
	for _, args := range [][]string{
		{"--chrome", "codex", "hi"},
		{"delegate", "--chrome", "codex", "hi"},
		{"--chrome", "--on", "box", "claude", "hi"},
		{"delegate", "--chrome", "--on", "box", "claude", "hi"},
	} {
		var e *exit
		var out bytes.Buffer
		if err := run(args, &out, &out); !errors.As(err, &e) || e.code != 2 || !strings.Contains(e.msg, "local Claude") {
			t.Errorf("%q: %v", args, err)
		}
	}
}

func TestProjectManifestRejections(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "tools.json")
	t.Setenv(cli.ProjectManifestEnv, path)
	if err := os.WriteFile(path, []byte(`{"servers":{"docs":{"command":"docs"}},"allow_read":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--tui", "claude"},
		{"antigravity"},
		{"codex", "hi", "--", "--verbose"},
		{"--on", "box", "claude", "hi"},
		{"delegate", "--on", "box", "kimi", "hi"},
	} {
		var out bytes.Buffer
		if err := run(args, &out, &out); err == nil || !strings.Contains(err.Error(), "manifest") {
			t.Errorf("%q: %v", args, err)
		}
	}
}

func TestTiersAndResolve(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(harness.RegistryEnv, "")
	var out, errOut bytes.Buffer
	if err := run([]string{"tiers"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"(embedded)", "harness", "gpt-6.3-astra high", "Kimi K3.1 Pro low (=easy)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("tiers lacks %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	if err := run([]string{"resolve", "agy", "opus"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"harness": "antigravity"`, `"tier": "hard"`, `"effort": null`, `"command": "agy --model gemini-4-neon-high -p <prompt>"`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("resolve lacks %s:\n%s", want, out.String())
		}
	}
	var e *exit
	if err := run([]string{"resolve", "codex"}, &out, &errOut); !errors.As(err, &e) || e.code != 2 {
		t.Errorf("resolve with one argument: %v", err)
	}
	if err := run([]string{"check", "--tier", "huge"}, &out, &errOut); !errors.As(err, &e) || e.code != 2 {
		t.Errorf("check with a bad tier: %v", err)
	}
	if err := run([]string{"check", "--harness", "nope"}, &out, &errOut); err == nil {
		t.Error("check with an unknown harness: want an error")
	}
	// The tool check has no built-in manifest: it stops before any provider runs.
	t.Setenv("PATH", t.TempDir())
	if err := run([]string{"check", "--tools"}, &out, &errOut); !errors.As(err, &e) || e.code != 2 || !strings.Contains(e.msg, "--manifest") {
		t.Errorf("check --tools without a manifest: %v", err)
	}
	if err := run([]string{"check", "--tools", "--manifest", filepath.Join(t.TempDir(), "none.json")}, &out, &errOut); err == nil {
		t.Error("check --tools with a missing manifest: want an error")
	}
	out.Reset()
	if err := run([]string{"--help"}, &out, &errOut); err != nil || !strings.Contains(out.String(), "harness check --tools") {
		t.Errorf("help: %v\n%s", err, out.String())
	}
}
