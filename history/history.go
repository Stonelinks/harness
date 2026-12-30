// Package history records agent turns and shares them with a Hindsight memory
// bank, each only when configured. It is what the harness CLI does for its
// own runs, offered to applications that drive agents through the module.
//
// Importing it brings in SQLite; the root package and acp stay free of it.
package history

import (
	"context"

	"github.com/Stonelinks/harness"
	"github.com/Stonelinks/harness/internal/cli"
)

// Config says what a turn keeps and shares. The zero value records nothing
// and never contacts a memory service.
type Config struct {
	Path    string // SQLite history file, created when missing; empty records nothing
	Runtime string // optional harness build dir for the recall helper, adapters and remote payloads
	Memory  Memory
}

// Memory is a Hindsight bank and what to do with it. Each use is its own
// switch, and every one of them needs Bank.
type Memory struct {
	Bank     string // the bank's URL, such as http://127.0.0.1:18888/v1/default/banks/app
	Upload   bool   // deliver recorded turns to the bank; needs Config.Path
	Recall   bool   // give agents a recall tool over the bank; needs the harness CLI installed or Config.Runtime
	Required bool   // an unreachable bank fails a turn before it starts
}

func (c Config) internal() cli.Config {
	return cli.Config{History: c.Path, Runtime: c.Runtime, Bank: c.Memory.Bank, Upload: c.Memory.Upload, Recall: c.Memory.Recall, Required: c.Memory.Required}
}

// Prompt runs one ACP turn as harness.ACPPrompt does, with what the
// configuration adds: the bank is checked first when required, the turn is
// recorded and uploaded, and the agent gets the recall tool. session names the
// turn in the history file. The reply gathered so far comes back with any error.
func (c Config) Prompt(ctx context.Context, req harness.ACPRequest) (session string, reply harness.ACPReply, err error) {
	return c.internal().Prompt(ctx, req)
}

// PromptWithTitle is Prompt with a label for the new history entry. An empty
// title uses the provider or prompt title. Other labels must contain nonblank
// UTF-8 text. Their whitespace is normalized.
func (c Config) PromptWithTitle(ctx context.Context, req harness.ACPRequest, title string) (session string, reply harness.ACPReply, err error) {
	return c.internal().PromptWithTitle(ctx, req, title)
}

// Recall searches the bank and returns what it remembers about query, most
// relevant first. An unreachable bank is an error, never an empty answer.
func (c Config) Recall(ctx context.Context, query string) (string, error) {
	cfg := c.internal()
	if err := cfg.Validate(); err != nil {
		return "", err
	}
	return cfg.Search(ctx, query)
}

// Check reports a configuration that cannot work as written, and a required
// bank that does not answer.
func (c Config) Check(ctx context.Context) error {
	cfg := c.internal()
	if err := cfg.Validate(); err != nil {
		return err
	}
	return cfg.RequireMemory(ctx)
}

// FromEnv is the harness CLI's own configuration: its history file and the
// bank it saves to and recalls from, required unless $HARNESS_MEMORY_OPTIONAL
// is set, with $HARNESS_HISTORY and $HARNESS_MEMORY_BANK honored as the CLI
// honors them. An application that uses it shares the CLI's history and memory.
func FromEnv() Config {
	c := cli.FromEnv()
	return Config{Path: c.History, Runtime: c.Runtime, Memory: Memory{Bank: c.Bank, Upload: c.Upload, Recall: c.Recall && c.Bank != "", Required: c.Required}}
}

// Session is an ACP session opened through a Config. Prompt and Close add
// recording and delivery to harness.ACPSession's; the rest is its own.
type Session struct {
	*harness.ACPSession
	s *cli.RecordedSession
}

// OpenACPSession opens a session as harness.OpenACPSession does, with what the
// configuration adds: the bank is checked first when required, a local agent
// gets the recall tool unless opts.MCP already has a "harness" server, and each
// prompt is recorded and uploaded under id, or under the provider's session ID
// when id is empty. Opening again with the same id, or resuming the same
// provider session with an empty one, extends that history, so a caller that
// opens a session per turn keeps one conversation.
func (c Config) OpenACPSession(ctx context.Context, id string, opts harness.ACPSessionOptions) (*Session, error) {
	return c.OpenACPSessionWithTitle(ctx, id, opts, "")
}

// OpenACPSessionWithTitle is OpenACPSession with a label for the history its
// first prompt creates, as PromptWithTitle takes. History that already exists
// under the session's ID keeps its title.
func (c Config) OpenACPSessionWithTitle(ctx context.Context, id string, opts harness.ACPSessionOptions, title string) (*Session, error) {
	s, err := c.internal().OpenACPSessionWithTitle(ctx, id, opts, title)
	if err != nil {
		return nil, err
	}
	return &Session{ACPSession: s.ACPSession, s: s}, nil
}

// Prompt sends text and records the turn.
func (s *Session) Prompt(ctx context.Context, text string) (harness.ACPTurn, error) {
	return s.s.Prompt(ctx, text)
}

// PromptWithImages sends text and raw images. Recorded updates omit image
// blocks' data and exact payload echoes within individual strings for the
// lifetime of the open session. Close discards the fingerprints used for
// matching. Split, transformed or earlier-session echoes can remain in text.
// Raw callbacks and provider transcripts can include the original images.
func (s *Session) PromptWithImages(ctx context.Context, text string, images []harness.ACPImage) (harness.ACPTurn, error) {
	return s.s.PromptWithImages(ctx, text, images)
}

// Close ends the session, then gives recorded turns a bounded chance to reach
// the bank.
func (s *Session) Close() error { return s.s.Close() }
