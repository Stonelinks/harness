package cli

import "github.com/Stonelinks/harness"

// Cmd pairs a provider command with its optional CLI history record.
type Cmd struct {
	*harness.Cmd
	Scope        Scope
	readOnlyDirs []string
	record       *sessionLaunch
	session      string
}

// SessionID is the history ID of the last recorded Run; pass it to --continue.
func (c *Cmd) SessionID() string { return c.session }

// SetTitle labels the session Run records. An empty title keeps the one drawn
// from the prompt.
func (c *Cmd) SetTitle(title string) error {
	if c.record == nil {
		return nil
	}
	return setTitle(c.record.Session, title)
}

// Command prepares a provider run for the CLI.
func Command(res harness.Resolution, opts harness.Options) (*Cmd, error) {
	return command(res, opts, harness.Command)
}

// TUICommand prepares an interactive provider run for the CLI.
func TUICommand(res harness.Resolution, opts harness.Options) (*Cmd, error) {
	return command(res, opts, harness.TUICommand)
}

func command(res harness.Resolution, opts harness.Options, build func(harness.Resolution, harness.Options) (*harness.Cmd, error)) (*Cmd, error) {
	c, err := build(res, opts)
	if err != nil {
		return nil, err
	}
	c.Env = withoutManifest(c.Env)
	cmd := &Cmd{Cmd: c}
	if !opts.Probe {
		cmd.record = &sessionLaunch{Session: newSession(res, opts.Dir, opts.Prompt, opts.Yolo), extra: opts.Extra}
	}
	return cmd, nil
}
