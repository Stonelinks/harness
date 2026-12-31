package guard

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func fixture(t *testing.T) (work, outside, temp string) {
	t.Helper()
	base := t.TempDir()
	mkdir := func(name string) string {
		dir := filepath.Join(base, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	work, outside, temp = mkdir("work = dir"), mkdir("work = dir-sibling"), mkdir("safe scratch")
	t.Setenv("HOME", outside)
	return
}

func TestWrappedProcess(t *testing.T) {
	for _, write := range []bool{false, true} {
		t.Run(fmt.Sprintf("write=%v", write), func(t *testing.T) {
			work, outside, temp := fixture(t)
			first := filepath.Join(work, "first")
			if err := os.WriteFile(first, []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(first, filepath.Join(work, "second")); err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS == "linux" {
				if _, err := os.Stat("/usr/bin/bwrap"); errors.Is(err, os.ErrNotExist) {
					cmd := exec.Command("/bin/true")
					cmd.Dir = work
					if err := Wrap(cmd, temp, write); err == nil || !strings.Contains(err.Error(), "bwrap") {
						t.Fatalf("missing helper: %v", err)
					}
					t.Skip("requires system bubblewrap")
				}
			}
			victim := filepath.Join(outside, "victim")
			if err := os.WriteFile(victim, []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(work, "alias")); err != nil {
				t.Fatal(err)
			}
			log, err := os.CreateTemp(outside, "log")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = log.Close() }()
			const script = `
set -eu
if [ "$TMPDIR" != "$TMP" ] || [ "$TMPDIR" != "$TEMP" ]; then exit 10; fi
if [ -n "${LD_PRELOAD-}${DYLD_INSERT_LIBRARIES-}" ]; then exit 11; fi
if [ -f /dev/fd/1 ]; then exit 12; fi
printf ok >"$TMPDIR/ok"
ln -s "$HOME" "$TMPDIR/alias"
if (printf no > "$HOME/new"); then exit 13; fi
if (printf no >> "$HOME/victim"); then exit 14; fi
if (printf no > alias/victim); then exit 15; fi
if (printf no > "$TMPDIR/alias/victim"); then exit 16; fi
if chmod 777 "$HOME/victim"; then exit 17; fi
if mv "$HOME/victim" "$HOME/renamed"; then exit 18; fi
if rm "$HOME/victim"; then exit 19; fi
if /bin/sh -c 'printf no > "$HOME/descendant"'; then exit 20; fi
if [ "$WRITE" = true ]; then
    printf changed > second
    /bin/sh -c 'printf ok > created'
    mv created result
    printf more >> result
else
    if (printf no > second); then exit 22; fi
    if (printf no > result); then exit 21; fi
fi
printf done
exit 23
`
			cmd := exec.Command("/bin/sh", "-c", script)
			cmd.Dir, cmd.Stdout = work, log
			cmd.Env = []string{"PATH=/bin:/usr/bin", "HOME=" + outside, "TMPDIR=" + outside, fmt.Sprintf("WRITE=%v", write), "LD_PRELOAD=discard", "DYLD_INSERT_LIBRARIES=discard"}
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			var stderr strings.Builder
			cmd.Stderr = &stderr
			if err := Wrap(cmd, temp, write); err != nil {
				t.Fatal(err)
			}
			var exit *exec.ExitError
			if err := cmd.Run(); !errors.As(err, &exit) || exit.ExitCode() != 23 {
				t.Fatalf("guard probe: %v\n%s", err, stderr.String())
			}
			check := func(path, expected string) {
				t.Helper()
				if data, err := os.ReadFile(filepath.Clean(path)); err != nil || string(data) != expected {
					t.Errorf("%s = %q, %v, want %q", path, data, err, expected)
				}
			}
			check(victim, "original")
			check(log.Name(), "done")
			check(filepath.Join(temp, "ok"), "ok")
			if write {
				check(first, "changed")
				check(filepath.Join(work, "result"), "okmore")
			} else {
				check(first, "original")
				if _, err := os.Stat(filepath.Join(work, "result")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected write: %v", err)
				}
			}
		})
	}
}

func TestRejectUnsafeLaunch(t *testing.T) {
	work, outside, temp := fixture(t)
	log, err := os.CreateTemp(outside, "log")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	alias := filepath.Join(outside, "alias")
	if err := os.Symlink(work, alias); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(work, "nested")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	reject := func(dir, tmp string, stdin *os.File, extra ...*os.File) {
		t.Helper()
		cmd := exec.Command("/bin/true")
		cmd.Dir, cmd.ExtraFiles = dir, extra
		if stdin != nil {
			cmd.Stdin = stdin
		}
		if err := Wrap(cmd, tmp, true); err == nil || strings.Contains(err.Error(), "bwrap") {
			t.Fatalf("expected launch rejection before helper lookup for %q, %q: %v", dir, tmp, err)
		}
	}
	for _, dir := range []string{"", ".", "relative", "/", "/tmp", outside, filepath.Dir(temp), temp, alias, log.Name(), work + "/../", work + "/missing", work + "\x00"} {
		reject(dir, temp, nil)
	}
	victim := filepath.Join(outside, "outside")
	if err := os.WriteFile(victim, []byte("ok"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(work, "link")
	if err := os.Link(victim, link); err != nil {
		t.Fatal(err)
	}
	reject(work, temp, nil)
	second := filepath.Join(nested, "second")
	if err := os.Link(victim, second); err != nil {
		t.Fatal(err)
	}
	reject(work, temp, nil)
	if err := os.Remove(second); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	reject(work, nested, nil)
	reject(work, alias, nil)
	reject(work, temp, log)
	reject(work, temp, nil, log)
	broad := filepath.Join(outside, "broad")
	if err := os.Mkdir(broad, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(broad, 0755); err != nil { //nolint:gosec // test rejection of a group-readable scratch directory
		t.Fatal(err)
	}
	reject(work, broad, nil)
	if err := os.WriteFile(filepath.Join(temp, "file"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	reject(work, temp, nil)
}
