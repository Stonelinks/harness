package cli

import "github.com/Stonelinks/harness"

type Cmd struct {
	*harness.Cmd
	record *sessionLaunch
}

func Command(res harness.Resolution, opts harness.Options) (*Cmd, error) {
	return command(res, opts, harness.Command)
}
func TUICommand(res harness.Resolution, opts harness.Options) (*Cmd, error) {
	return command(res, opts, harness.TUICommand)
}
func command(res harness.Resolution, opts harness.Options, build func(harness.Resolution, harness.Options) (*harness.Cmd, error)) (*Cmd, error) {
	c, err := build(res, opts)
	if err != nil {
		return nil, err
	}
	cmd := &Cmd{Cmd: c}
	if !opts.Probe {
		cmd.record = &sessionLaunch{Session: newSession(res, opts.Dir, opts.Prompt, opts.Yolo), extra: opts.Extra}
	}
	return cmd, nil
}
