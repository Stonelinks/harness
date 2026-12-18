package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/Stonelinks/harness"
	"github.com/Stonelinks/harness/internal/cli"
	"golang.org/x/term"
)

func resume(id, prompt string, safe bool) error {
	// The machine comes first: a session saved on another one continues there,
	// through its daemon, whatever the provider. cli.Resume refuses one with no prompt.
	session, err := cli.SavedSession(id, safe)
	if err == nil && session.Host != "" && prompt != "" {
		return delegateOut(target{continueID: id}, "", "", prompt, !safe, os.Stdout, os.Stderr)
	}
	if err := prepare(context.Background()); err != nil {
		return err
	}
	// A registry agent has no CLI of its own to reopen: its turns go over ACP.
	if reg, _, regErr := harness.Load(harness.LoadOptions{}); err == nil && regErr == nil && session.Host == "" {
		if reg.Agent(session.Provider) != nil {
			if prompt == "" {
				return usageErr("%s is an agent with no TUI: give it a prompt", session.Provider)
			}
			return agentTurn(session, harness.Resolution{}, prompt, false, os.Stderr)
		}
	}
	ensureDaemon(os.Stderr)
	code, err := cli.Resume(id, prompt, safe)
	if err == nil && code != 0 {
		return &exit{code: code}
	}
	return err
}

func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}
func historyRow(s cli.Session) string {
	line := fmt.Sprintf("%s  %s  %-11s  %s  %s", s.ID, time.UnixMilli(s.Updated).Local().Format("Jan 02 15:04"), s.Provider, s.Title, s.Directory)
	if s.Match != "" {
		line += "  · " + s.Match
	}
	return printable(line)
}
func cmdHistory(args []string, out io.Writer) error {
	if len(args) > 0 && args[0] == "--session" {
		if len(args) != 2 {
			return usageErr("usage: harness history --session <id>")
		}
		details, err := cli.SessionDetails(args[1])
		if err != nil {
			return err
		}
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		return encoder.Encode(details)
	}
	q := strings.Join(args, " ")
	rows, err := cli.History(q)
	if err != nil {
		return err
	}
	fd := int(os.Stdin.Fd())
	if out != os.Stdout || !term.IsTerminal(fd) || !term.IsTerminal(int(os.Stdout.Fd())) {
		for _, s := range rows {
			sayln(out, historyRow(s))
		}
		return nil
	}
	id, err := pickHistory(fd, out, q, rows)
	if err != nil || id == "" {
		return err
	}
	return resume(id, "", false)
}
func pickHistory(fd int, out io.Writer, q string, rows []cli.Session) (string, error) {
	state, err := term.MakeRaw(fd)
	if err != nil {
		return "", err
	}
	defer func() { _ = term.Restore(fd, state) }()
	sayf(out, "\x1b[?1049h")
	defer sayf(out, "\x1b[?1049l")
	reader := bufio.NewReader(os.Stdin)
	pos := 0
	for {
		width, height, err := term.GetSize(fd)
		if err != nil {
			return "", err
		}
		count := max(1, height-5)
		first := max(0, pos-count+1)
		sayf(out, "\x1b[H\x1b[2JHistory  ↑↓ select   Enter resume   Ctrl-C cancel\r\nSearch: %s\r\n", printable(q))
		for i := first; i < min(first+count, len(rows)); i++ {
			line := []rune(strings.TrimPrefix(historyRow(rows[i]), rows[i].ID+"  "))
			arrow := "  "
			if i == pos {
				arrow = "> "
			}
			sayf(out, "%s%s\r\n", arrow, string(line[:min(len(line), max(0, width-3))]))
		}
		if len(rows) == 0 {
			sayf(out, "No matching sessions.")
		} else {
			sayf(out, "\r\n%s\r\n%s", printable(rows[pos].Directory), printable(rows[pos].Match))
		}
		key, _, err := reader.ReadRune()
		if errors.Is(err, io.EOF) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		switch key {
		case 3, 4:
			return "", nil
		case '\r', '\n':
			if len(rows) > 0 {
				return rows[pos].ID, nil
			}
		case 27:
			prefix, err := reader.ReadByte()
			if err != nil {
				return "", err
			}
			if prefix == '[' {
				dir, err := reader.ReadByte()
				if err != nil {
					return "", err
				}
				if dir == 'A' {
					pos = max(0, pos-1)
				}
				if dir == 'B' {
					pos = max(0, min(len(rows)-1, pos+1))
				}
			}
		default:
			switch {
			case key == 127 || key == 8:
				r := []rune(q)
				q = string(r[:max(0, len(r)-1)])
			case unicode.IsPrint(key):
				q += string(key)
			default:
				continue
			}
			rows, err = cli.History(q)
			if err != nil {
				return "", err
			}
			pos = 0
		}
	}
}
