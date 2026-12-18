package harness

import (
	"strings"
	"testing"
)

func TestSSHSessionNeedsAbsoluteDir(t *testing.T) {
	for _, via := range []Transport{SSH{Host: "box"}, &SSH{Host: "box"}} {
		_, err := OpenACPSession(t.Context(), ACPSessionOptions{Via: via, Harness: "codex", Dir: "project"})
		if err == nil || !strings.Contains(err.Error(), "absolute") {
			t.Errorf("%T: %v", via, err)
		}
	}
}
