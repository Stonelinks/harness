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

// continueSession routes a saved session by host first, without loading the
// local registry. viaDelegate keeps ACP turns on the daemon; otherwise local
// built-in harnesses reopen natively and local custom agents run over ACP.
func continueSession(id, prompt string, f execFlags, viaDelegate bool, stdout, stderr io.Writer) error {
	safe, chrome, systemPrompt := !f.yolo, f.chrome, f.systemPrompt
	session, err := cli.SavedSession(id, safe)
	if err != nil {
		if viaDelegate {
			return &exit{code: 1, msg: err.Error()}
		}
		return err
	}
	if chrome && (session.Host != "" || session.Provider != harness.Claude) {
		return usageErr("chrome is only supported for local Claude sessions")
	}
	session.Chrome = chrome
	// A manifest can disable approvals without requesting file isolation.
	native, err := cli.IsNative(id)
	if err != nil {
		return err
	}
	tui := prompt == ""
	if safe && !native && !tui {
		return usageErr("safe ACP continuation is unavailable. Start a new --safe task")
	}
	f.yolo = session.Yolo || (!native && !tui)
	_, customErr := harness.Embedded().Harness(session.Provider)
	if err := f.scope(tui).CheckProvider(session.Provider); err != nil {
		return usageErr("%v", err)
	}
	if err := f.validateScope(tui, customErr != nil, os.Getenv(cli.ProjectManifestEnv) != "", viaDelegate || (systemPrompt != "" && acpOnlyPrompt(session.Provider)), prompt); err != nil {
		return err
	}
	f.reportScope(stderr, session.Provider, false, tui)
	if session.Host != "" && os.Getenv(cli.ProjectManifestEnv) != "" {
		return usageErr("project manifests are local only")
	}
	if viaDelegate {
		return delegateOut(target{session: session}, "", "", prompt, f.yolo, chrome, systemPrompt, stdout, stderr)
	}
	if session.Host != "" {
		if native {
			if systemPrompt != "" {
				return usageErr("session %s is a native session on %s: --system-prompt-file does not reach it", id, session.Host)
			}
			f := execFlags{on: session.Host, yolo: session.Yolo, workspaceWrite: f.workspaceWrite, readOnlyDirs: f.readOnlyDirs}
			if prompt != "" {
				f.rest = []string{prompt}
			}
			return nativeSSH(f, session, prompt == "", stdout, stderr)
		}
		if prompt == "" {
			return fmt.Errorf("session %s ran on %s: continue it there with a prompt: harness --continue %s \"prompt\"", id, session.Host, id)
		}
		return delegateOut(target{session: session}, "", "", prompt, f.yolo, chrome, systemPrompt, stdout, stderr)
	}
	m, err := cli.ProjectManifest()
	if err != nil {
		return err
	}
	useACP := customErr != nil || m.NeedsACP(session.Provider) || (systemPrompt != "" && acpOnlyPrompt(session.Provider))
	if useACP && !f.yolo {
		return usageErr("safe native sessions cannot continue over ACP. Omit --system-prompt-file or start a new --safe task")
	}
	if err := prepare(context.Background()); err != nil {
		return err
	}
	if useACP {
		if prompt == "" {
			return usageErr("%s is an agent with no TUI: give it a prompt", session.Provider)
		}
		return agentTurn(m, session, harness.Resolution{}, "", prompt, session.Yolo, chrome, systemPrompt, "", stdout, stderr)
	}
	if session.Yolo || tui {
		ensureDaemon(stderr)
	}
	code, err := m.Resume(id, prompt, safe, chrome, systemPrompt, f.scope(tui), f.readOnlyDirs...)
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
func historyLocation(s cli.Session) string {
	if s.Host != "" {
		return s.Host + " " + s.Directory
	}
	return s.Directory
}

func historyRow(s cli.Session) string {
	line := fmt.Sprintf("%s  %s  %-11s  %s  %s", s.ID, time.UnixMilli(s.Updated).Local().Format("Jan 02 15:04"), s.Provider, s.Title, historyLocation(s))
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
	if _, _, err := parseArgs(args, nil, nil); err != nil {
		return usageErr("%v\n%s", err, historyUsage)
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
	return continueSession(id, "", execFlags{yolo: true}, false, out, os.Stderr)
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
			sayf(out, "\r\n%s\r\n%s", printable(historyLocation(rows[pos])), printable(rows[pos].Match))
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
