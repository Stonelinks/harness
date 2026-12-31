package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func (i installation) mustGit(t *testing.T, args ...string) string {
	t.Helper()
	out, err := i.git(t.Context(), args...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return out
}

func (i installation) write(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(i.root, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func updateFixture(t *testing.T) (installation, installation) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	up := installation{root: filepath.Join(dir, "upstream")}
	local := installation{root: filepath.Join(dir, "client")}
	if err := os.MkdirAll(filepath.Join(up.root, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	up.mustGit(t, "init", "-q", "-b", "main")
	up.mustGit(t, "config", "--global", "user.name", "Test")
	up.mustGit(t, "config", "--global", "user.email", "test@example.org")
	up.write(t, ".gitignore", "/dist/\n/ignored\n")
	up.write(t, "file", "old\n")
	up.write(t, "bin/bootstrap", "#!/bin/sh\nset -eu\ntest \"$HARNESS_FORCE_BUILD\" = 1\ntest ! -f dist/fail\ncp file dist/active\n")
	if err := os.Chmod(filepath.Join(up.root, "bin/bootstrap"), 0o700); err != nil { //nolint:gosec // executable fixture
		t.Fatal(err)
	}
	up.mustGit(t, "add", ".")
	up.mustGit(t, "commit", "-qm", "initial")
	up.mustGit(t, "clone", "-q", up.root, local.root)
	if err := os.Mkdir(filepath.Join(local.root, "dist"), 0o700); err != nil {
		t.Fatal(err)
	}
	local.revision = local.mustGit(t, "rev-parse", "HEAD")
	local.write(t, "dist/active", "old\n")
	up.write(t, "file", "new\n")
	up.mustGit(t, "commit", "-qam", "release")
	up.revision = up.mustGit(t, "rev-parse", "HEAD")
	return local, up
}

func (i installation) state(t *testing.T) string {
	t.Helper()
	parts := []string{
		i.mustGit(t, "rev-parse", "HEAD"),
		i.mustGit(t, "status", "--porcelain", "--branch", "--ignored"),
		i.mustGit(t, "ls-files", "--stage"),
		i.mustGit(t, "stash", "list"),
	}
	for _, name := range []string{"file", "ignored", "untracked", "dist/active", ".git/HEAD", ".git/MERGE_HEAD", ".git/FETCH_HEAD", ".git/ORIG_HEAD"} {
		data, err := os.ReadFile(filepath.Join(i.root, name)) //nolint:gosec // fixed fixture paths
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		parts = append(parts, name+"="+string(data))
	}
	return strings.Join(parts, "\n")
}

func TestUpdatePreservesGitState(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"unstaged", "clean checkout"}, {"staged", "clean checkout"}, {"untracked", "clean checkout"},
		{"other branch", "main checkout"}, {"detached", "main checkout"},
		{"revert", "REVERT_HEAD"}, {"bisect", "BISECT_START"}, {"lock", "index.lock"},
		{"merge", "MERGE_HEAD"}, {"rebase", "rebase-merge"}, {"cherry-pick", "CHERRY_PICK_HEAD"},
		{"ahead", "fast-forward"}, {"diverged", "fast-forward"}, {"ignored collision", "overwritten"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, up := updateFixture(t)
			switch tc.name {
			case "staged", "unstaged":
				local.write(t, "file", "mine")
				if tc.name == "staged" {
					local.mustGit(t, "add", "file")
				}
			case "untracked":
				local.write(t, "untracked", "mine")
			case "other branch":
				local.mustGit(t, "switch", "-qc", "feature")
			case "detached":
				local.mustGit(t, "switch", "-q", "--detach")
			case "merge", "cherry-pick", "revert", "bisect", "lock":
				local.write(t, ".git/"+tc.want, local.revision+"\n")
			case "rebase":
				if err := os.Mkdir(filepath.Join(local.root, ".git/rebase-merge"), 0o700); err != nil {
					t.Fatal(err)
				}
			case "ahead", "diverged":
				if tc.name == "ahead" {
					local.mustGit(t, "pull", "--ff-only")
				}
				local.mustGit(t, "commit", "--allow-empty", "-qm", "mine")
			case "ignored collision":
				up.write(t, "ignored", "incoming")
				up.mustGit(t, "add", "-f", "ignored")
				up.mustGit(t, "commit", "-qm", "add ignored file")
				local.write(t, "ignored", "mine")
			}
			before := local.state(t)
			if err := local.update(false, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("want refusal containing %q, got %v", tc.want, err)
			}
			if after := local.state(t); after != before {
				t.Errorf("state changed:\n%s\n=>\n%s", before, after)
			}
		})
	}
}

func TestUpdateCheckAndInstall(t *testing.T) {
	local, up := updateFixture(t)
	local.write(t, "file", "stash me")
	local.mustGit(t, "stash", "push", "-q")
	before := local.state(t)
	var out bytes.Buffer
	local.notice(&out)
	if !strings.Contains(out.String(), "harness update") {
		t.Fatalf("notice: %q", out.String())
	}
	out.Reset()
	if err := local.update(true, &out, io.Discard); err != nil || !strings.Contains(out.String(), "harness update") {
		t.Fatalf("check: %q, %v", out.String(), err)
	}
	if after := local.state(t); after != before {
		t.Fatalf("check changed state:\n%s\n=>\n%s", before, after)
	}
	t.Setenv("GIT_DIR", filepath.Join(up.root, ".git"))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(up.root, ".git/index"))
	foreign := up.state(t)
	local.write(t, "dist/fail", "")
	if err := local.update(false, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "build failed") {
		t.Fatalf("expected failed build, got %v", err)
	}
	assertBuild := func(want string) {
		t.Helper()
		active, err := os.ReadFile(filepath.Join(local.root, "dist/active"))
		if err != nil || string(active) != want+"\n" || local.mustGit(t, "rev-parse", "HEAD") != up.revision {
			t.Fatalf("expected fast-forward and %s build, got %q, %v", want, active, err)
		}
	}
	assertBuild("old")
	if err := os.Remove(filepath.Join(local.root, "dist/fail")); err != nil {
		t.Fatal(err)
	}
	if err := local.update(false, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	assertBuild("new")
	if local.mustGit(t, "stash", "list") == "" || up.state(t) != foreign {
		t.Fatal("lost stash or modified calling repository")
	}
	local.revision = up.revision
	local.write(t, "dist/fail", "")
	if err := local.update(false, io.Discard, io.Discard); err != nil {
		t.Fatalf("current version should skip build: %v", err)
	}
}

func TestUpdateNotice(t *testing.T) {
	local, up := updateFixture(t)
	var out bytes.Buffer
	local.notice(&out)
	first := out.String()
	if !strings.Contains(first, up.revision[:12]) || !strings.Contains(first, "harness update") {
		t.Fatalf("notice: %q", first)
	}
	if _, err := os.Stat(filepath.Join(local.root, "dist", ".update-"+local.revision)); !os.IsNotExist(err) {
		t.Fatalf("update cache should not live in shared checkout dist/: %v", err)
	}
	local.mustGit(t, "remote", "remove", "origin")
	out.Reset()
	local.notice(&out)
	if out.String() != first {
		t.Fatalf("missing cached notice: %q", out.String())
	}
	local.revision = up.revision
	out.Reset()
	local.notice(&out)
	if out.Len() != 0 {
		t.Fatalf("offline notice: %q", out.String())
	}
	if err := local.update(true, io.Discard, io.Discard); err == nil {
		t.Fatal("explicit check should report offline error")
	}
}

func TestUpdateLocalBuildAhead(t *testing.T) {
	local, _ := updateFixture(t)
	local.mustGit(t, "pull", "--ff-only")
	local.mustGit(t, "commit", "--allow-empty", "-qm", "unpublished")
	local.revision = local.mustGit(t, "rev-parse", "HEAD")
	var out bytes.Buffer
	local.notice(&out)
	if out.Len() != 0 {
		t.Fatalf("suggested downgrade: %s", out.String())
	}
	if err := local.update(true, &out, io.Discard); err != nil || !strings.Contains(out.String(), "ahead") {
		t.Fatalf("check: %q, %v", out.String(), err)
	}
}

func TestUpdateDetached(t *testing.T) {
	t.Run("notice and check", func(t *testing.T) {
		local, up := updateFixture(t)
		local.mustGit(t, "switch", "-q", "--detach")
		before := local.state(t)
		var out bytes.Buffer
		local.notice(&out)
		if !strings.Contains(out.String(), up.revision[:12]) || !strings.Contains(out.String(), "owning project") || strings.Contains(out.String(), "harness update") {
			t.Fatalf("notice: %q", out.String())
		}
		out.Reset()
		if err := local.update(true, &out, io.Discard); err != nil || !strings.Contains(out.String(), up.revision[:12]) || !strings.Contains(out.String(), "owning project") || strings.Contains(out.String(), "harness update") {
			t.Fatalf("check: %q, %v", out.String(), err)
		}
		if err := local.update(false, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "main checkout") {
			t.Fatalf("self-update: %v", err)
		}
		local.mustGit(t, "remote", "remove", "origin")
		out.Reset()
		local.notice(&out)
		if !strings.Contains(out.String(), up.revision[:12]) {
			t.Fatalf("cached notice: %q", out.String())
		}
		if err := local.update(true, io.Discard, io.Discard); err == nil {
			t.Fatal("explicit check should report offline error")
		}
		if after := local.state(t); after != before {
			t.Fatalf("detached checks changed state:\n%s\n=>\n%s", before, after)
		}
	})

	for _, tc := range []struct {
		name   string
		reject func(*testing.T, *installation)
	}{
		{"modified build", func(_ *testing.T, i *installation) { i.modified = true }},
		{"HEAD mismatch", func(_ *testing.T, i *installation) { i.revision = strings.Repeat("0", 40) }},
		{"dirty", func(t *testing.T, i *installation) { i.write(t, "file", "mine") }},
		{"bisect", func(t *testing.T, i *installation) { i.write(t, ".git/BISECT_START", "main\n") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, _ := updateFixture(t)
			local.mustGit(t, "switch", "-q", "--detach")
			tc.reject(t, &local)
			before := local.state(t)
			var out bytes.Buffer
			local.notice(&out)
			if out.Len() != 0 {
				t.Fatalf("rejected notice: %q", out.String())
			}
			if err := local.update(true, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "clean pinned") {
				t.Fatalf("rejected checkout explicit check: %v", err)
			}
			if err := local.update(false, io.Discard, io.Discard); err == nil {
				t.Fatal("rejected checkout self-updated")
			}
			if after := local.state(t); after != before {
				t.Fatalf("rejected checks changed state:\n%s\n=>\n%s", before, after)
			}
		})
	}

	t.Run("current and ahead", func(t *testing.T) {
		local, up := updateFixture(t)
		local.mustGit(t, "pull", "--ff-only")
		local.mustGit(t, "switch", "-q", "--detach")
		local.revision = up.revision
		before := local.state(t)
		var out bytes.Buffer
		local.notice(&out)
		if out.Len() != 0 {
			t.Fatalf("current notice: %q", out.String())
		}
		if err := local.update(true, &out, io.Discard); err != nil || !strings.Contains(out.String(), "up to date") {
			t.Fatalf("current check: %q, %v", out.String(), err)
		}
		if after := local.state(t); after != before {
			t.Fatalf("current check changed state:\n%s\n=>\n%s", before, after)
		}
		local.mustGit(t, "commit", "--allow-empty", "-qm", "unpublished")
		local.revision = local.mustGit(t, "rev-parse", "HEAD")
		before = local.state(t)
		out.Reset()
		local.notice(&out)
		if out.Len() != 0 {
			t.Fatalf("ahead notice: %q", out.String())
		}
		if err := local.update(true, &out, io.Discard); err != nil || !strings.Contains(out.String(), "ahead") {
			t.Fatalf("ahead check: %q, %v", out.String(), err)
		}
		if after := local.state(t); after != before {
			t.Fatalf("current and ahead checks changed state:\n%s\n=>\n%s", before, after)
		}
	})
}
