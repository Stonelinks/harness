package cli

import (
	"cmp"
	"errors"
	"os"
	"path/filepath"
)

// Config says what a turn keeps and shares. The zero value records nothing
// and never contacts a memory service.
type Config struct {
	History  string // SQLite history file; empty records nothing
	Bank     string // Hindsight bank URL; empty means no memory
	Upload   bool   // deliver recorded turns to the bank
	Recall   bool   // give agents the recall tool, and answer Recall
	Required bool   // an unreachable bank fails a turn before it starts
}

const (
	// MemoryBankEnv names the Hindsight bank the CLI uses in place of the
	// local one, or is "off" for no upload, no recall and no check.
	MemoryBankEnv = "HARNESS_MEMORY_BANK"
	// MemoryOptionalEnv lets runs start while the bank is unreachable.
	MemoryOptionalEnv = "HARNESS_MEMORY_OPTIONAL"
	// bankURL is the CLI's bank unless MemoryBankEnv names another.
	bankURL = "http://127.0.0.1:18888/v1/default/banks/harness"
)

// FromEnv is the CLI's configuration: history beside its other state, and the
// local bank with everything on, unless the environment says otherwise.
func FromEnv() Config {
	c := Config{History: filepath.Join(stateDir(), "history.db"), Bank: cmp.Or(os.Getenv(MemoryBankEnv), bankURL)}
	if c.Bank == "off" {
		// A delegated turn still recalls: its memory is its caller's, not this machine's.
		c.Bank, c.Recall = "", os.Getenv(recallTurnEnv) != ""
		return c
	}
	c.Upload, c.Recall, c.Required = true, true, os.Getenv(MemoryOptionalEnv) == ""
	return c
}

// Validate rejects a setting that needs one the configuration leaves out.
func (c Config) Validate() error {
	switch {
	case c.Upload && c.History == "":
		return errors.New("uploading turns to memory needs a history file to record them in")
	case c.Bank == "" && (c.Upload || c.Recall || c.Required):
		return errors.New("memory upload, recall and the reachability check need a bank URL")
	}
	return nil
}
