package history

import (
	"strings"
	"testing"

	"github.com/Stonelinks/harness"
)

var harnessRequest = harness.ACPRequest{Harness: "claude", Prompt: "never sent"}

// The switches are checked before anything runs: each names what it needs.
func TestCheckConfiguration(t *testing.T) {
	if err := (Config{}).Check(t.Context()); err != nil {
		t.Fatalf("the zero configuration asks for nothing: %v", err)
	}
	for name, c := range map[string]Config{
		"history file": {Memory: Memory{Bank: "http://bank", Upload: true}},
		"bank URL":     {Path: "h.db", Memory: Memory{Recall: true}},
	} {
		if err := c.Check(t.Context()); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("configuration without a %s: %v", name, err)
		}
		if _, _, err := c.Prompt(t.Context(), harnessRequest); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("turn without a %s: %v", name, err)
		}
		if _, err := c.Recall(t.Context(), "q"); err == nil {
			t.Errorf("recall without a %s succeeded", name)
		}
	}
	if _, err := (Config{}).Recall(t.Context(), "q"); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Errorf("recall with no memory: %v", err)
	}
}
