package cli

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Stonelinks/harness/internal/store"
)

// The machines set up from here are kept in the history database, so nobody
// has to remember their names or the ssh flags they need.

// remember records the remote, with its ssh flags, as set up from here.
func (r Remote) remember() error {
	db, err := historyDB()
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	args, err := json.Marshal(append([]string{}, r.SSHArgs...))
	if err != nil {
		return err
	}
	return store.New(db).SaveRemote(context.Background(), store.SaveRemoteParams{Dest: r.Dest, SshArgs: string(args), SetUpAt: time.Now().UnixMilli()})
}

// Remotes lists the machines set up from here, by name.
func Remotes() ([]Remote, error) {
	db, err := historyDB()
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	rows, err := store.New(db).ListRemotes(context.Background())
	if err != nil {
		return nil, err
	}
	out := make([]Remote, len(rows))
	for i, row := range rows {
		out[i].Dest = row.Dest
		_ = json.Unmarshal([]byte(row.SshArgs), &out[i].SSHArgs)
	}
	return out, nil
}

// SavedSSHArgs is the ssh flags the remote was last set up with; nil when it
// is not in the list.
func SavedSSHArgs(dest string) []string {
	remotes, _ := Remotes()
	for _, r := range remotes {
		if r.Dest == dest {
			return r.SSHArgs
		}
	}
	return nil
}

// ForgetRemote drops a machine from the list and reports whether it was there.
// The machine itself is not touched.
func ForgetRemote(dest string) (bool, error) {
	db, err := historyDB()
	if err != nil {
		return false, err
	}
	defer func() { _ = db.Close() }()
	n, err := store.New(db).DeleteRemote(context.Background(), dest)
	return n > 0, err
}
