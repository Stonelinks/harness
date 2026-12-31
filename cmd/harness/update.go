package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"time"
)

type installation struct {
	root, revision string
	modified       bool
}

// Find the source checkout from dist/<release>/bin/harness, never from cwd.
func installedCLI() (installation, error) {
	exe, err := os.Executable()
	if err != nil {
		return installation{}, err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return installation{}, err
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(exe), "../../.."))
	active, err := filepath.EvalSymlinks(filepath.Join(root, "dist/bin/harness"))
	if err != nil || active != exe {
		return installation{}, errors.New("update the source installation that supplied this harness binary")
	}
	i := installation{root: root}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				i.revision = s.Value
			case "vcs.modified":
				i.modified = s.Value == "true"
			}
		}
	}
	return i, nil
}

// A calling Git hook may have exported its own repository and index.
func (i installation) command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // only git and the checkout's bootstrap
	cmd.Dir = i.root
	cmd.Env = slices.DeleteFunc(cmd.Environ(), func(s string) bool { return strings.HasPrefix(s, "GIT_") })
	cmd.WaitDelay = 100 * time.Millisecond
	return cmd
}

func (i installation) git(ctx context.Context, args ...string) (string, error) {
	cmd := i.command(ctx, "git", args...)
	cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			return "", errors.New(strings.TrimSpace(string(exit.Stderr)))
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

func (i installation) head() string {
	head, err := os.ReadFile(filepath.Join(i.root, ".git/HEAD"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(head))
}

const mainHead = "ref: refs/heads/main"

var commitID = regexp.MustCompile("^[0-9a-f]{40}$")

func (i installation) cleanPinned(ctx context.Context, head string) bool {
	return !i.modified && commitID.MatchString(head) && head == i.revision && i.checkTree(ctx) == nil
}

func (i installation) latest(ctx context.Context) (string, error) {
	line, err := i.git(ctx, "ls-remote", "--exit-code", "origin", "refs/heads/main")
	if err != nil {
		return "", err
	}
	sha, ref, _ := strings.Cut(line, "\t")
	if !commitID.MatchString(sha) || ref != "refs/heads/main" {
		return "", errors.New("unexpected response checking origin/main")
	}
	return sha, nil
}

func (i installation) ahead(ctx context.Context, latest string) bool {
	if latest == i.revision || !commitID.MatchString(i.revision) {
		return false
	}
	_, err := i.git(ctx, "merge-base", "--is-ancestor", latest, i.revision)
	return err == nil
}

func notifyUpdate(args []string, stderr io.Writer) {
	if os.Getenv("HARNESS_NO_UPDATE_CHECK") != "" || os.Getenv("CI") != "" {
		return
	}
	if len(args) > 0 {
		switch args[0] {
		case "update", "_acp", "_native", "mcp", "serve":
			return
		}
	}
	i, err := installedCLI()
	if err == nil && !i.modified && commitID.MatchString(i.revision) {
		i.notice(stderr)
	}
}

// Store the update cache under the current user's cache directory so multiple
// users running a shared checkout never collide on dist/.
func (i installation) updateCachePath() string {
	if base, err := os.UserCacheDir(); err == nil {
		dir := filepath.Join(base, "harness")
		if os.MkdirAll(dir, 0o700) == nil {
			return filepath.Join(dir, "update-"+i.revision)
		}
	}
	return filepath.Join(i.root, "dist", ".update-"+i.revision)
}

// Cache misses and offline failures alike so a slow connection affects at
// most one terminal invocation per interval. Never fetch during normal use.
func (i installation) notice(stderr io.Writer) {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	head := i.head()
	if head != mainHead && !i.cleanPinned(ctx, head) {
		return
	}
	cache := i.updateCachePath()
	var latest string
	if info, err := os.Stat(cache); err == nil && time.Since(info.ModTime()) < 5*time.Minute {
		data, _ := os.ReadFile(cache) //nolint:gosec // per-build cache, validated below
		latest = string(data)
	} else {
		latest, _ = i.latest(ctx)
		if latest != "" && i.ahead(ctx, latest) {
			latest = ""
		}
		if f, err := os.CreateTemp(filepath.Dir(cache), ".update-*"); err == nil {
			defer func() { _ = os.Remove(f.Name()) }()
			_, writeErr := f.WriteString(latest)
			if err := f.Close(); err == nil && writeErr == nil {
				_ = os.Rename(f.Name(), cache)
			}
		}
	}
	if commitID.MatchString(latest) && latest != i.revision {
		if head == mainHead {
			sayf(stderr, "harness: update available on main (%s). Run `harness update`.\n", latest[:12])
		} else {
			sayf(stderr, "harness: update available on main (%s). Update the pinned checkout through its owning project.\n", latest[:12])
		}
	}
}

func cmdUpdate(args []string, stdout, stderr io.Writer) error {
	if len(args) != 0 && !slices.Equal(args, []string{"--check"}) {
		return usageErr(updateUsage)
	}
	i, err := installedCLI()
	if err != nil {
		return err
	}
	return i.update(len(args) != 0, stdout, stderr)
}

func (i installation) checkTree(ctx context.Context) error {
	for _, marker := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-apply", "rebase-merge", "sequencer", "BISECT_START", "index.lock"} {
		if _, err := os.Lstat(filepath.Join(i.root, ".git", marker)); !os.IsNotExist(err) {
			return fmt.Errorf("git operation in progress (%s) in %s", marker, i.root)
		}
	}
	state, err := i.git(ctx, "status", "--porcelain", "--untracked-files=normal", "--ignore-submodules=none")
	if err != nil {
		return err
	}
	if state != "" {
		return fmt.Errorf("local changes in %s; update requires a clean checkout", i.root)
	}
	return nil
}

func (i installation) checkClean(ctx context.Context, expected string) error {
	if i.head() != mainHead {
		return errors.New("update requires a main checkout; update pinned installations through their owning project")
	}
	if err := i.checkTree(ctx); err != nil {
		return err
	}
	if current, err := i.git(ctx, "rev-parse", "HEAD"); err != nil || current != expected {
		return errors.New("checkout changed during update")
	}
	return nil
}

func (i installation) update(check bool, stdout, stderr io.Writer) error {
	ctx := context.Background()
	ref := i.head()
	if ref != mainHead {
		if !check || !commitID.MatchString(ref) {
			return errors.New("update requires a main checkout; update pinned installations through their owning project")
		}
		if !i.cleanPinned(ctx, ref) {
			return errors.New("update check requires a clean pinned checkout with an unmodified build matching HEAD")
		}
	}
	head, err := i.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if !check {
		if err := i.checkClean(ctx, head); err != nil {
			return err
		}
	}
	latest, err := i.latest(ctx)
	if err != nil {
		return err
	}
	if latest == i.revision && !i.modified {
		sayf(stdout, "harness is up to date (%s).\n", latest[:12])
		return nil
	}
	if check {
		if i.ahead(ctx, latest) {
			sayf(stdout, "Local build is ahead of origin/main (%s).\n", latest[:12])
			return nil
		}
		if ref != mainHead {
			sayf(stdout, "Update available on main (%s). Update the pinned checkout through its owning project.\n", latest[:12])
		} else {
			sayf(stdout, "Update available on main (%s). Run `harness update`.\n", latest[:12])
		}
		return nil
	}

	if head != latest {
		if err := i.fastForward(ctx, head, latest); err != nil {
			return err
		}
	}
	if err := i.checkClean(ctx, latest); err != nil {
		return err
	}
	// A docs-only commit or a retry after a failed build can otherwise
	// leave the old Go revision embedded in the active binary.
	build := i.command(ctx, "./bin/bootstrap")
	build.Env = append(build.Env, "HARNESS_FORCE_BUILD=1")
	build.Stdin, build.Stdout, build.Stderr = os.Stdin, stderr, stderr
	if err := build.Run(); err != nil {
		return fmt.Errorf("build failed in %s; retry with harness update: %w", i.root, err)
	}
	sayf(stdout, "Updated harness to %s.\n", latest[:12])
	return nil
}

func (i installation) fastForward(ctx context.Context, head, latest string) error {
	// Fetch only the checked commit, without touching refs or FETCH_HEAD on refusal.
	if _, err := i.git(ctx, "fetch", "--refmap=", "--no-tags", "--no-write-fetch-head", "--no-prune", "--no-recurse-submodules", "origin", latest); err != nil {
		return err
	}
	if _, err := i.git(ctx, "merge-base", "--is-ancestor", head, latest); err != nil {
		return errors.New("cannot fast-forward main to the checked commit; leaving local commits intact")
	}
	// Even a failed merge can replace ORIG_HEAD. Catch ignored collisions first.
	added, err := i.git(ctx, "diff", "--no-renames", "--name-only", "-z", "--diff-filter=A", head, latest)
	if err != nil {
		return err
	}
	for path := range strings.SplitSeq(added, "\x00") {
		if path == "" {
			continue
		}
		if _, err := os.Lstat(filepath.Join(i.root, path)); !os.IsNotExist(err) {
			return fmt.Errorf("local file %q would be overwritten", path)
		}
	}
	if err := i.checkClean(ctx, head); err != nil {
		return err
	}
	if _, err = i.git(ctx, "merge", "--ff-only", "--no-autostash", "--no-overwrite-ignore", latest); err != nil {
		return err
	}
	// Advance the tracking ref only if it still points to the old tip.
	_, _ = i.git(ctx, "update-ref", "refs/remotes/origin/main", latest, head)
	return nil
}
