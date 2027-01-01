//go:build live

package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Stonelinks/harness"
)

func TestLivePlanMode(t *testing.T) {
	if os.Getenv("HARNESS_LIVE_DIR") == "" {
		t.Skip("set HARNESS_LIVE_DIR to the staged binaries to test signed-in providers")
	}
	providers := strings.Fields(os.Getenv("HARNESS_LIVE_PROVIDERS"))
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	liveHome(t, providers, work)
	for _, id := range providers {
		t.Run(id, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			var latest atomic.Pointer[harness.ACPSettings]
			s, err := harness.OpenACPSession(ctx, harness.ACPSessionOptions{
				Harness: id, Dir: work,
				OnSettings: func(a harness.ACPSettings) { latest.Store(&a) },
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			start := s.Mode()
			if start == "" || s.InPlan() || latest.Load() == nil || len(s.Settings().Mode().Values) == 0 {
				t.Fatal("expected an initial non-plan mode and offered choices")
			}
			for _, enabled := range []bool{true, false} {
				if err := s.SetPlan(ctx, enabled); err != nil {
					t.Fatal(err)
				}
				a := latest.Load()
				want := start
				if enabled && id != harness.Codex {
					want = "plan"
				}
				if s.InPlan() != enabled || s.Mode() != want || a.Mode().Current != want {
					t.Fatalf("SetPlan(%t) mode = %q, callback = %q, want %q", enabled, s.Mode(), a.Mode().Current, want)
				}
				if id == harness.Codex {
					var value string
					for _, o := range a.Options {
						if o.ID == "collaboration_mode" {
							value = o.Current
						}
					}
					if (enabled && value != "plan") || (!enabled && value != "default") {
						t.Fatalf("SetPlan(%t) collaboration_mode callback = %q", enabled, value)
					}
				}
			}
		})
	}
}
