package cli

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Stonelinks/harness"
	"github.com/google/uuid"
)

var errUnsafeRecord = errors.New("safe native conversation missing, ambiguous or changed")

func (r *sessionLaunch) safeArchive() string {
	home := homeDir()
	resolved, err := filepath.EvalSymlinks(home)
	if err != nil {
		resolved = home
	}
	rel, _ := filepath.Rel(home, stateDir())
	return filepath.Join(resolved, rel, "sessions", r.Id)
}

func (r *sessionLaunch) isolated() bool {
	if r.Path == "" {
		return false
	}
	rel, err := filepath.Rel(r.safeArchive(), r.Path)
	return err == nil && filepath.IsLocal(rel)
}

// Recognize the same layouts as nativePath, even without a host-visible
// provider PID. A fresh profile must contain exactly one such conversation.
func (r *sessionLaunch) safeRecord(root *os.Root, rel string) (string, error) {
	pattern := map[string]string{
		harness.Claude:      "projects/*/*.jsonl",
		harness.Codex:       "sessions/*/*/*/rollout-*-????????-????-????-????-????????????.jsonl",
		harness.Kimi:        "sessions/*/session_*/agents/main/wire.jsonl",
		harness.Antigravity: "conversations/*.db",
	}[r.Provider]
	if pattern == "" {
		return "", errUnsafeRecord
	}
	if rel == "" {
		matches, err := fs.Glob(root.FS(), pattern)
		if err != nil || len(matches) != 1 {
			return "", errUnsafeRecord
		}
		rel = matches[0]
	}
	if ok, _ := filepath.Match(pattern, rel); !ok || !filepath.IsLocal(rel) || filepath.Clean(rel) != rel {
		return "", errUnsafeRecord
	}
	name := filepath.Base(rel)
	id := strings.TrimSuffix(name, filepath.Ext(name))
	switch r.Provider {
	case harness.Codex:
		id = id[len(id)-36:]
	case harness.Kimi:
		id = strings.Split(rel, "/")[2]
	}
	if !validNativeID(r.Provider, id) || (r.Native != "" && id != r.Native) {
		return "", errUnsafeRecord
	}
	r.Native = id
	return rel, nil
}

// A provider can plant links anywhere inside its disposable home. Open
// through the confined directory, then check the descriptor before reading.
func copyRecord(src, dst *os.Root, rel string) error {
	for path := filepath.Dir(rel); path != "."; path = filepath.Dir(path) {
		if info, err := src.Lstat(path); err != nil || !info.IsDir() {
			return errUnsafeRecord
		}
	}
	if info, err := src.Lstat(rel); err != nil || !info.Mode().IsRegular() {
		return errUnsafeRecord
	}
	f, err := src.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return errUnsafeRecord
	}
	if err := dst.MkdirAll(filepath.Dir(rel), 0700); err != nil {
		return err
	}
	out, err := dst.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, f)
	return errors.Join(err, out.Close())
}

func (r *sessionLaunch) copySafe(from, to, rel string) (string, error) {
	for _, path := range []string{from, to} {
		if abs, err := filepath.EvalSymlinks(path); err != nil || abs != path || !filepath.IsAbs(path) {
			return "", errUnsafeRecord
		}
	}
	src, err := os.OpenRoot(from)
	if err != nil {
		return "", err
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenRoot(to)
	if err != nil {
		return "", err
	}
	defer func() { _ = dst.Close() }()
	rel, err = r.safeRecord(src, rel)
	if err != nil {
		return "", err
	}
	if err := copyRecord(src, dst, rel); err != nil {
		return "", err
	}
	switch r.Provider {
	case harness.Kimi:
		base := filepath.Dir(filepath.Dir(filepath.Dir(rel)))
		meta := filepath.Join(base, "state.json")
		if _, err := src.Lstat(meta); errors.Is(err, os.ErrNotExist) {
			meta = filepath.Join(base, "session-meta", "state.json")
		}
		if info, err := src.Lstat(meta); err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
			return "", errUnsafeRecord
		}
		if err := copyRecord(src, dst, meta); err != nil {
			return "", err
		}
		var state struct{ ID string }
		data, err := dst.ReadFile(meta)
		if err != nil || json.Unmarshal(data, &state) != nil || state.ID != r.Native {
			return "", errUnsafeRecord
		}
	case harness.Antigravity:
		if _, err := src.Lstat(rel + "-journal"); !errors.Is(err, os.ErrNotExist) {
			return "", errUnsafeRecord
		}
		if _, err := src.Lstat(rel + "-wal"); !errors.Is(err, os.ErrNotExist) {
			if err := copyRecord(src, dst, rel+"-wal"); err != nil {
				return "", err
			}
			// Consolidate a final WAL on the copy only.
			u := url.URL{Scheme: "file", Path: filepath.Join(to, rel)}
			db, err := sql.Open("sqlite", u.String()+"?mode=rw")
			if err != nil {
				return "", err
			}
			defer func() { _ = db.Close() }()
			var mode string
			if err := db.QueryRow("PRAGMA journal_mode=DELETE").Scan(&mode); err != nil || mode != "delete" {
				return "", errUnsafeRecord
			}
		}
	}
	return rel, nil
}

func (r *sessionLaunch) seedSafe(root string) error {
	if r == nil || r.Session == nil || FromEnv().History == "" {
		return errUnsafeRecord
	}
	if !r.resumed {
		return nil
	}
	if len(r.Id) != 36 || uuid.Validate(r.Id) != nil || !validNativeID(r.Provider, r.Native) || filepath.Clean(r.Path) != r.Path || r.firstSeq != 0 || r.skipNative != 0 {
		return errUnsafeRecord
	}
	from := r.safeArchive()
	rel, err := filepath.Rel(from, r.Path)
	if err != nil || !filepath.IsLocal(rel) {
		if r.callback != nil {
			return errors.New("a remote safe resume requires an isolated session")
		}
		from = providerHome(r.Provider, os.Environ())
		rel, err = filepath.Rel(from, r.Path)
		if err != nil || !filepath.IsLocal(rel) {
			return errUnsafeRecord
		}
	}
	_, err = r.copySafe(from, root, rel)
	return err
}

// The archive stays private to Harness. Its path identifies the same
// conversation across callback snapshots and fresh sandbox directories.
func (r *sessionLaunch) finishSafe(db *sql.DB, root string) error {
	if r == nil || r.Session == nil || db == nil || FromEnv().History == "" || len(r.Id) != 36 || uuid.Validate(r.Id) != nil {
		return errUnsafeRecord
	}
	parent := filepath.Dir(r.safeArchive())
	if !filepath.IsAbs(parent) {
		return errUnsafeRecord
	}
	resolved, err := filepath.EvalSymlinks(stateDir())
	if err != nil || resolved != filepath.Dir(parent) {
		return errUnsafeRecord
	}
	if err := os.Mkdir(parent, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if info, err := os.Lstat(parent); err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return errUnsafeRecord
	}
	stage, err := os.MkdirTemp(parent, ".snapshot-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	rel, err := r.copySafe(root, stage, "")
	if err != nil {
		return err
	}
	if r.resumed && r.Path != filepath.Join(r.safeArchive(), rel) && r.Path != filepath.Join(providerHome(r.Provider, os.Environ()), rel) {
		return errUnsafeRecord
	}
	_, raw, err := readTranscript(filepath.Join(stage, rel), r.Provider)
	if err != nil || len(raw) == 0 {
		return errUnsafeRecord
	}
	archive := r.safeArchive()
	// Serialize publication, including the history update. Concurrent
	// resumes cannot replace one another's divergent turns.
	lock, err := os.OpenFile(archive+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600) //nolint:gosec // validated UUID in the private archive directory
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if info, err := lock.Stat(); err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return errUnsafeRecord
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return err
	}
	if r.resumed {
		// Read a stable copy, so even the SQLite sidecars stay out of the original profile.
		before, err := os.MkdirTemp(parent, ".prior-")
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(before) }()
		if err := r.seedSafe(before); err != nil {
			return err
		}
		_, old, err := readTranscript(filepath.Join(before, rel), r.Provider)
		if err != nil || len(old) > len(raw) {
			return errUnsafeRecord
		}
		for i, e := range old {
			if e.Seq != raw[i].Seq || !bytes.Equal(e.Payload, raw[i].Payload) {
				return errUnsafeRecord
			}
		}
	}
	if r.resumed && r.Path == filepath.Join(archive, rel) {
		if r.Provider == harness.Kimi {
			base := filepath.Dir(filepath.Dir(filepath.Dir(rel)))
			for _, name := range []string{"state.json", "session-meta/state.json"} {
				file := filepath.Join(base, name)
				if _, err := os.Stat(filepath.Join(stage, file)); err == nil {
					dst := filepath.Join(archive, file)
					if path, err := filepath.EvalSymlinks(dst); err != nil || path != dst {
						return errUnsafeRecord
					}
					if err := os.Rename(filepath.Join(stage, file), dst); err != nil {
						return err
					}
				}
			}
		}
		if err := os.Rename(filepath.Join(stage, rel), r.Path); err != nil {
			return err
		}
	} else {
		if _, err := os.Lstat(archive); !errors.Is(err, os.ErrNotExist) {
			return errUnsafeRecord
		}
		if err := os.Rename(stage, archive); err != nil {
			return err
		}
	}
	r.Path, r.readAt = "", time.Time{}
	return r.capture(db, archive)
}
