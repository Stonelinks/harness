//go:build live

package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/Stonelinks/harness"
)

// An agent must see the synthetic image to answer. Never send user files.
func TestLiveImagePrompts(t *testing.T) {
	if os.Getenv("HARNESS_LIVE_DIR") == "" {
		t.Skip("set HARNESS_LIVE_DIR to the staged binaries to test signed-in providers")
	}
	providers := strings.Fields(os.Getenv("HARNESS_LIVE_PROVIDERS"))
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	liveHome(t, providers, work)
	const size = 1024
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	draw.Draw(img, image.Rect(0, 0, size/2, size), image.NewUniform(color.RGBA{G: 255, A: 255}), image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(size/2, 0, size, size), image.NewUniform(color.RGBA{R: 255, A: 255}), image.Point{}, draw.Src)
	var data bytes.Buffer
	if err := png.Encode(&data, img); err != nil {
		t.Fatal(err)
	}
	for _, id := range providers {
		t.Run(id, func(t *testing.T) {
			res, err := harness.Embedded().Resolve(id, "easy")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			cfg := Config{History: filepath.Join(t.TempDir(), "history.db")}
			s, err := cfg.OpenACPSession(ctx, "image", harness.ACPSessionOptions{Harness: id, Dir: work, Model: res.Model, Effort: res.Effort})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			if !s.SupportsImages() {
				t.Skip("agent did not advertise image input")
			}
			turn, err := s.PromptWithImages(ctx, "What are the two solid colors, from left to right? Reply with just two English color names separated by a space. Do not use tools.", []harness.ACPImage{{MIMEType: "image/png", Data: data.Bytes()}})
			if err != nil {
				t.Fatal(err)
			}
			var leaked int
			encoded := base64.StdEncoding.EncodeToString(data.Bytes())
			if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM (SELECT body FROM events UNION ALL SELECT payload FROM trace_events) WHERE instr(body, ?) OR instr(body, ?)", encoded, data.Bytes()).Scan(&leaked); err != nil || leaked != 0 {
				t.Fatalf("history rows containing image data: %d, %v", leaked, err)
			}
			words := strings.FieldsFunc(strings.ToLower(turn.Text), func(r rune) bool { return !unicode.IsLetter(r) })
			if len(words) != 2 || words[0] != "green" || words[1] != "red" {
				t.Fatalf("expected green then red (words=%d, green=%t, red=%t, stop=%s)", len(words), slices.Contains(words, "green"), slices.Contains(words, "red"), turn.StopReason)
			}
		})
	}
}
