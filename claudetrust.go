package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Claude has no per-run way to skip its "trust this folder?" dialog, so a yolo
// TUI run records the trust where Claude itself keeps it: the
// projects["<root>"].hasTrustDialogAccepted flag in ~/.claude.json. Unlike the
// other harnesses' trust this is remembered, exactly as if the dialog had been
// answered.
//
// Every running Claude session rewrites that file, so the edit is as careful
// as it can be: it takes the file's lock directory, re-reads the file, changes
// only the one entry (every other byte is kept as it was) and replaces the
// file with a rename.

const trustKey = "hasTrustDialogAccepted"

// member is one key of a JSON object, with its value kept verbatim.
type member struct {
	key   string
	value json.RawMessage
}

// parseObject splits a JSON object into its members, in order.
func parseObject(data []byte) ([]member, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	var out []member
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := tok.(string)
		if !ok {
			return nil, errors.New("not a JSON object")
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		out = append(out, member{key, value})
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return out, nil
}

// formatObject writes members back the way Claude does: two-space indent,
// one member per line. indent is the indentation of the object's own line.
func formatObject(members []member, indent string) []byte {
	if len(members) == 0 {
		return []byte("{}")
	}
	var b bytes.Buffer
	b.WriteString("{\n")
	for i, m := range members {
		var key bytes.Buffer
		enc := json.NewEncoder(&key)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(m.key) // a string always encodes
		b.WriteString(indent + "  ")
		b.Write(bytes.TrimSuffix(key.Bytes(), []byte("\n")))
		b.WriteString(": ")
		b.Write(m.value)
		if i < len(members)-1 {
			b.WriteByte(',')
		}
		b.WriteByte('\n')
	}
	b.WriteString(indent + "}")
	return b.Bytes()
}

// setMember replaces key's value, or appends key. It returns the index.
func setMember(members []member, key string, value []byte) []member {
	for i := range members {
		if members[i].key == key {
			members[i].value = value
			return members
		}
	}
	return append(members, member{key, value})
}

func findMember(members []member, key string) (json.RawMessage, bool) {
	for _, m := range members {
		if m.key == key {
			return m.value, true
		}
	}
	return nil, false
}

// withClaudeTrust returns config with projects[root].hasTrustDialogAccepted
// set to true. changed is false when it already was.
func withClaudeTrust(config []byte, root string) (out []byte, changed bool, err error) {
	top, err := parseObject(config)
	if err != nil {
		return nil, false, err
	}
	var projects, project []member
	if raw, ok := findMember(top, "projects"); ok {
		if projects, err = parseObject(raw); err != nil {
			return nil, false, fmt.Errorf("projects: %w", err)
		}
	}
	if raw, ok := findMember(projects, root); ok {
		if project, err = parseObject(raw); err != nil {
			return nil, false, fmt.Errorf("projects[%q]: %w", root, err)
		}
	}
	if raw, ok := findMember(project, trustKey); ok && string(raw) == "true" {
		return config, false, nil
	}
	project = setMember(project, trustKey, []byte("true"))
	projects = setMember(projects, root, formatObject(project, "    "))
	top = setMember(top, "projects", formatObject(projects, "  "))
	out = formatObject(top, "")
	if !json.Valid(out) {
		return nil, false, errors.New("internal error: edited config is not valid JSON")
	}
	return out, true, nil
}

// claudeTrustRoot is the path Claude keys a folder's trust on: the git
// repository root, or the folder itself outside a repository. It is empty
// for the home directory, whose trust Claude never saves.
func claudeTrustRoot(dir string) string {
	dirs := trustDirs(dir) // as given, real path, then the repository root if any
	if len(dirs) == 0 {
		return ""
	}
	root := dirs[len(dirs)-1]
	if home, err := filepath.EvalSymlinks(homeDir()); err == nil && root == home {
		return ""
	}
	return root
}

func claudeConfigPath() string {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return filepath.Join(dir, ".claude.json")
	}
	return filepath.Join(homeDir(), ".claude.json")
}

// TrustClaude records that the folder dir is in (or its repository) is
// trusted by Claude Code, so its TUI opens without the trust dialog. It
// returns the path it trusted and whether the config had to change. A missing
// config file is an error: Claude has not been set up, and it is not ours to
// create.
func TrustClaude(dir string) (root string, changed bool, err error) {
	root = claudeTrustRoot(dir)
	if root == "" {
		return "", false, nil
	}
	path := claudeConfigPath()

	// Cheap first look without the lock: most runs are in a trusted folder.
	config, err := os.ReadFile(path) //nolint:gosec // the user's own Claude config
	if err != nil {
		return root, false, err
	}
	if _, changed, err = withClaudeTrust(config, root); err != nil || !changed {
		return root, false, err
	}

	lock := path + ".lock" // the lock directory Claude's own writers take
	deadline := time.Now().Add(3 * time.Second)
	for os.Mkdir(lock, 0o700) != nil {
		if time.Now().After(deadline) {
			return root, false, fmt.Errorf("%s is locked by another process", path)
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer func() { _ = os.Remove(lock) }()

	info, err := os.Stat(path)
	if err != nil {
		return root, false, err
	}
	if config, err = os.ReadFile(path); err != nil { //nolint:gosec // as above
		return root, false, err
	}
	edited, changed, err := withClaudeTrust(config, root)
	if err != nil || !changed {
		return root, false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".claude.json.tmp.harness-")
	if err != nil {
		return root, false, err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // a no-op once renamed
	if _, err = tmp.Write(edited); err == nil {
		err = tmp.Chmod(info.Mode().Perm())
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return root, false, err
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return root, false, err
	}
	return root, true, nil
}
func homeDir() string {
	home, _ := os.UserHomeDir()
	return home
}
