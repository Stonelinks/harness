//go:build live

package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Stonelinks/harness"
	acp "github.com/coder/acp-go-sdk"
)

func TestLiveKimiSteering(t *testing.T) {
	if os.Getenv("HARNESS_LIVE_DIR") == "" || !slices.Contains(strings.Fields(os.Getenv("HARNESS_LIVE_PROVIDERS")), harness.Kimi) {
		t.Skip("run scripts/check-live kimi")
	}
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	liveHome(t, []string{harness.Kimi}, work)
	res, err := harness.Embedded().Resolve(harness.Kimi, "easy")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	streaming := make(chan struct{})
	start := sync.OnceFunc(func() { close(streaming) })
	s, err := harness.OpenACPSession(ctx, harness.ACPSessionOptions{
		Harness: harness.Kimi, Dir: work, Model: res.Model, Effort: res.Effort,
		OnUpdate: func(u acp.SessionUpdate) {
			if u.AgentMessageChunk != nil {
				start()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if supported, known := s.SteeringSupport(); !supported || !known {
		t.Fatalf("steering supported=%t known=%t", supported, known)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.Prompt(ctx, "Count from 1 to 200, one number per line. Do not use tools.")
		done <- err
	}()
	select {
	case <-streaming:
	case err := <-done:
		t.Fatalf("prompt ended before streaming: %v", err)
	}
	const active = "Stop counting and reply only with the word larch."
	const late = "Reply only with the word birch."
	if outcome, err := s.Steer(ctx, active); err != nil || outcome != "injected" {
		t.Fatalf("active steer: %q, %v", outcome, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if outcome, err := s.Steer(ctx, late); err != nil || outcome != "promptRequired" {
		t.Fatalf("late steer: %q, %v", outcome, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Check what reached the agent, including any turn outside session/prompt.
	path, err := nativePath(os.Getenv("KIMI_CODE_HOME"), harness.Kimi, s.ID)
	if err != nil || path == "" {
		t.Fatalf("missing native transcript: %v", err)
	}
	events, _, err := jsonTranscript(path, harness.Kimi)
	if err != nil {
		t.Fatal(err)
	}
	var prompts []string
	for _, event := range events {
		if event.Role == "user" {
			prompts = append(prompts, event.Body)
		}
	}
	if len(prompts) != 2 || prompts[1] != active {
		t.Fatalf("native inputs: count=%d, active=%t, late=%t", len(prompts), slices.Contains(prompts, active), slices.Contains(prompts, late))
	}
}
