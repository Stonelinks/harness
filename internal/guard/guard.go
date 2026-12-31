// Package guard restricts filesystem writes by a provider and its child processes.
// Callers must separately control network, IPC, credentials and external tools.
package guard

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// Wrap must run after command setup and before Start. The caller chooses a
// trusted, stable checkout and owns scratch. Linux keeps caches and the
// requested workspace-relative directories read-only during workspace writes.
func Wrap(cmd *exec.Cmd, scratch string, workspaceWrite bool, readOnlyDirs ...string) error {
	if len(readOnlyDirs) != 0 && (!workspaceWrite || runtime.GOOS != "linux") {
		return errors.New("read-only directories require Linux workspace-write mode")
	}
	if !filepath.IsAbs(cmd.Path) || len(cmd.Args) == 0 || len(cmd.ExtraFiles) != 0 {
		return errors.New("safe launch requires an absolute executable and no extra descriptors")
	}
	if f, ok := cmd.Stdin.(*os.File); ok {
		flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETFL, 0)
		if errno != 0 || flags&syscall.O_ACCMODE != syscall.O_RDONLY || !pipe(f) {
			return errors.New("safe launch requires unset stdin or a read-only pipe")
		}
	}
	work, err := directory(cmd.Dir)
	if err != nil {
		return fmt.Errorf("safe workspace: %w", err)
	}
	tmp, err := directory(scratch)
	if err != nil {
		return fmt.Errorf("safe temp: %w", err)
	}
	info, err := os.Stat(tmp)
	if err != nil || info.Mode().Perm() != 0700 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return errors.New("safe temp must be owned by the caller with mode 0700")
	}
	if entries, err := os.ReadDir(tmp); err != nil || len(entries) != 0 {
		return errors.New("safe temp must be empty")
	}
	if inside(work, tmp) || inside(tmp, work) {
		return errors.New("safe workspace and temp must be disjoint")
	}
	roots := []string{tmp}
	if workspaceWrite {
		roots = append(roots, work)
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return errors.New("safe launch requires a known user home")
	}
	for _, root := range roots {
		if inside(home, root) {
			return errors.New("unsafe write root includes home")
		}
		for _, broad := range []string{"/", "/tmp", "/var/tmp"} {
			if inside(broad, root) {
				return errors.New("unsafe write root")
			}
		}
		for _, reserved := range []string{"/dev", "/sys", "/proc"} {
			if inside(root, reserved) {
				return errors.New("unsafe write root")
			}
		}
	}
	var caches []string
	if workspaceWrite {
		caches, err = checkLinks(work, runtime.GOOS == "linux", readOnlyDirs...)
		if err != nil {
			return err
		}
	}
	args, err := prefix(work, roots, caches)
	if err != nil {
		return err
	}
	bin, err := os.Stat(args[0])
	if err != nil || !bin.Mode().IsRegular() || bin.Mode().Perm()&022 != 0 || bin.Mode().Perm()&0111 == 0 || bin.Sys().(*syscall.Stat_t).Uid != 0 {
		return fmt.Errorf("safe launch requires trusted system %s", args[0])
	}
	// Do not give the process a writable file descriptor for redirected logs.
	type output struct{ io.Writer }
	if f, ok := cmd.Stdout.(*os.File); ok && !pipe(f) {
		cmd.Stdout = output{f}
	}
	if f, ok := cmd.Stderr.(*os.File); ok && !pipe(f) {
		cmd.Stderr = output{f}
	}
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = time.Second
	}
	cmd.Dir = work
	env := cmd.Environ()
	cmd.Env = nil
	for _, item := range env {
		if !strings.HasPrefix(item, "LD_") && !strings.HasPrefix(item, "DYLD_") {
			cmd.Env = append(cmd.Env, item)
		}
	}
	cmd.Env = append(cmd.Env, "PWD="+work, "TMPDIR="+tmp, "TMP="+tmp, "TEMP="+tmp)
	cmd.Args = append(append(args, cmd.Path), cmd.Args[1:]...)
	cmd.Path = args[0]
	return nil
}

// A write through any hard link changes every name for the same inode.
func checkLinks(work string, protectCaches bool, readOnlyDirs ...string) ([]string, error) {
	requested := make(map[string]bool)
	for _, rel := range readOnlyDirs {
		if rel == "." || !fs.ValidPath(rel) || strings.ContainsAny(rel, "\\\x00\r\n") {
			return nil, errors.New("read-only directories must be clean relative paths inside the workspace")
		}
		path := filepath.Join(work, rel)
		if resolved, err := directory(path); err != nil || resolved != path {
			return nil, errors.New("read-only directories must exist without symbolic links")
		}
		requested[path] = true
	}
	type nlink uint64
	type count struct{ seen, want nlink }
	links := make(map[syscall.Stat_t]count)
	var caches []string
	err := filepath.WalkDir(work, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return errors.New("cannot inspect safe workspace")
		}
		if protectCaches {
			name := entry.Name()
			if name == ".git" && entry.Type()&os.ModeSymlink != 0 {
				return errors.New("unsafe linked Git directory")
			}
			if requested[path] || name == "node_modules" || name == ".venv" || strings.HasSuffix(path, "/.git/objects") || strings.HasSuffix(path, "/build/intermediates") {
				if resolved, err := directory(path); err != nil || resolved != path || path == work || !entry.IsDir() {
					return errors.New("unsafe read-only workspace directory")
				}
				// A single outer mount covers overlapping requests and nested caches.
				for target := range requested {
					if target == path || strings.HasPrefix(target, path+"/") {
						delete(requested, target)
					}
				}
				// A writable alias of a protected file will fail the count below.
				caches = append(caches, path)
				return fs.SkipDir
			}
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			return errors.New("cannot inspect safe workspace file")
		}
		st := info.Sys().(*syscall.Stat_t)
		id := syscall.Stat_t{Dev: st.Dev, Ino: st.Ino}
		n := nlink(st.Nlink)
		c := links[id]
		if n == 1 && c.seen == 0 {
			return nil
		}
		if n == 0 || (c.seen != 0 && c.want != n) {
			return errors.New("inconsistent workspace link count")
		}
		links[id] = count{c.seen + 1, n}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(requested) > 0 {
		return nil, errors.New("could not verify every read-only directory")
	}
	for _, c := range links {
		if c.seen != c.want {
			return nil, errors.New("workspace file has a hard link outside the writable workspace")
		}
	}
	return caches, nil
}

func pipe(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeNamedPipe != 0
}

func directory(path string) (string, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, "\x00\r\n") {
		return "", errors.New("expected a clean absolute path")
	}
	// Accept system aliases such as /tmp, but reject a redirected leaf.
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return "", errors.New("expected an existing directory")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || filepath.Dir(resolved) == "/" || strings.ContainsAny(resolved, "\r\n") {
		return "", errors.New("unsafe directory")
	}
	return resolved, nil
}

// Overlaps compares ancestors by identity to include case-insensitive volumes.
func Overlaps(path, root string) bool {
	if p, err := filepath.EvalSymlinks(path); err == nil {
		path = p
	}
	if !filepath.IsAbs(path) || !filepath.IsAbs(root) {
		return true
	}
	return inside(path, root) || inside(root, path)
}

func inside(path, root string) bool {
	info, err := os.Stat(root)
	if err != nil {
		return !os.IsNotExist(err)
	}
	for ; ; path = filepath.Dir(path) {
		parent, err := os.Stat(path)
		if err != nil && !os.IsNotExist(err) || err == nil && os.SameFile(info, parent) {
			return true
		}
		if path == "/" {
			return false
		}
	}
}

// Bubblewrap recursively applies --ro-bind to submounts. A mount elsewhere
// in a writable tree would expose data beyond the selected directory.
func protectedMount(path string, roots []string) bool {
	for _, root := range roots {
		if path == root || strings.HasPrefix(path, root+"/") {
			return true
		}
	}
	return false
}

func prefix(work string, roots, caches []string) ([]string, error) {
	switch runtime.GOOS {
	case "darwin":
		args := []string{"/usr/bin/sandbox-exec", "-D", "TMP=" + roots[0]}
		policy := `(version 1)(allow default)(deny file-write*)(allow file-write* (literal "/dev/null") (subpath (param "TMP"))`
		if len(roots) == 2 {
			args = append(args, "-D", "WORK="+work)
			policy += ` (subpath (param "WORK"))`
		}
		return append(args, "-p", policy+")"), nil
	case "linux":
		// A recursive writable bind would also expose nested filesystems.
		data, err := os.ReadFile("/proc/self/mountinfo")
		if err != nil {
			return nil, fmt.Errorf("safe launch: %w", err)
		}
		unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
		for line := range strings.Lines(string(data)) {
			fields := strings.SplitN(line, " ", 6)
			if len(fields) < 6 {
				return nil, errors.New("cannot validate safe write mounts")
			}
			mount := unescape.Replace(fields[4])
			for _, root := range roots {
				if strings.HasPrefix(mount, root+"/") && !protectedMount(mount, caches) {
					return nil, errors.New("unsafe nested mount in write root")
				}
			}
		}
		args := []string{"/usr/bin/bwrap", "--unshare-user", "--disable-userns", "--unshare-pid", "--unshare-ipc", "--die-with-parent", "--new-session", "--cap-drop", "ALL",
			"--ro-bind", "/", "/", "--proc", "/proc", "--dev", "/dev", "--remount-ro", "/proc", "--remount-ro", "/dev"}
		for _, root := range roots {
			args = append(args, "--bind", root, root)
		}
		for _, cache := range caches {
			args = append(args, "--ro-bind", cache, cache)
		}
		return append(args, "--chdir", work, "--"), nil
	}
	return nil, errors.New("safe file access is unsupported on this platform")
}
