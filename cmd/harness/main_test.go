package main

import (
	"bytes"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Stonelinks/harness"
)

func TestParseRun(t *testing.T) {
	reg := harness.Embedded()
	tuiYolo := runArgs{pin: "hard", yolo: true, tui: true}
	with := func(base runArgs, edit func(*runArgs)) runArgs { edit(&base); return base }
	cases := []struct {
		args []string
		want runArgs
	}{
		{nil, tuiYolo},
		{[]string{"codex"}, with(tuiYolo, func(a *runArgs) { a.harness = "codex" })},
		{[]string{"claude", "max"}, with(tuiYolo, func(a *runArgs) { a.harness, a.pin = "claude", "max" })},
		{[]string{"agy", "fable"}, with(tuiYolo, func(a *runArgs) { a.harness, a.pin = "antigravity", "fable" })},
		{[]string{"easy", "fix the lint"}, runArgs{pin: "easy", prompt: "fix the lint", yolo: true}},
		{[]string{"gpt-6-luna", "hi"}, runArgs{harness: "codex", pin: "gpt-6-luna", prompt: "hi", yolo: true}},
		{[]string{"--safe", "kimi"}, with(tuiYolo, func(a *runArgs) { a.harness, a.yolo = "kimi", false })},
		{[]string{"--yolo", "--tui", "claude", "hi"}, runArgs{harness: "claude", pin: "hard", prompt: "hi", yolo: true, tui: true}},
		{[]string{"codex", "hard", "go", "--", "--sandbox", "read-only"},
			runArgs{harness: "codex", pin: "hard", prompt: "go", yolo: true, extra: []string{"--sandbox", "read-only"}}},
		// A model of another harness is not a pin for this one: it is the prompt.
		{[]string{"claude", "gpt-6-luna"}, runArgs{harness: "claude", pin: "hard", prompt: "gpt-6-luna", yolo: true}},
	}
	for _, c := range cases {
		got, err := parseRun(reg, c.args)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("parseRun(%q) = %+v, %v\nwant %+v", c.args, got, err, c.want)
		}
	}
	var e *exit
	if _, err := parseRun(reg, []string{"two", "prompts"}); !errors.As(err, &e) || e.code != 2 {
		t.Errorf("two prompts: want a usage error, got %v", err)
	}
}

func TestTiersAndResolve(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(harness.RegistryEnv, "")
	var out, errOut bytes.Buffer
	if err := run([]string{"tiers"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"(embedded)", "harness", "gpt-6.2-astra high", "Kimi K3.1 Pro low (=easy)"} {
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
