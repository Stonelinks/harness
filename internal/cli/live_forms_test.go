//go:build live

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Stonelinks/harness"
)

func TestLiveForms(t *testing.T) {
	if os.Getenv("HARNESS_LIVE_DIR") == "" {
		t.Skip("run scripts/check-live")
	}
	providers := strings.Fields(os.Getenv("HARNESS_LIVE_PROVIDERS"))
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	liveHome(t, providers, work)
	for _, id := range providers {
		t.Run(id, func(t *testing.T) {
			res, err := harness.Embedded().Resolve(id, "easy")
			if err != nil {
				t.Fatal(err)
			}
			if r := ProbeForms(t.Context(), res); r.Status != Pass {
				t.Error(r.Detail)
			}
		})
	}
}
