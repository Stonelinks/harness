// Package harness runs agent CLIs (claude, codex, kimi, antigravity) at a
// shared tier ladder: easy, medium, hard, max. It resolves a tier to a model
// and effort from a registry, builds each CLI's command line, runs it, and can
// check that a run really used the model, effort and tools it was asked for.
package harness

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

//go:embed harnesses.json
var embeddedRegistry []byte

// Defaults for Refresh: where the registry is published.
const (
	DefaultRepo = "Stonelinks/harness"
	DefaultPath = "harnesses.json"
	// RegistryEnv names a registry file that takes priority over the cache
	// and the embedded copy.
	RegistryEnv = "HARNESS_REGISTRY"
)

// Tiers is the ladder, lowest first.
var Tiers = []string{"easy", "medium", "hard", "max"}

// Registry is the set of harnesses and their tier ladders.
type Registry struct {
	Revision  string    `json:"_revision,omitempty"`
	Harnesses []Harness `json:"harnesses"`
}

// Harness is one agent CLI.
type Harness struct {
	ID         string          `json:"id"`
	Label      string          `json:"label,omitempty"`
	Models     []Model         `json:"models"`
	FixedModel string          `json:"fixed_model,omitempty"`
	Efforts    []string        `json:"efforts,omitempty"`
	Tiers      map[string]Tier `json:"tiers"`
}

// Model is a model id a harness accepts as an explicit pin.
type Model struct {
	ID      string   `json:"id"`
	Efforts []string `json:"efforts,omitempty"`
}

// Tier maps a ladder step to a model and effort, or to another tier.
type Tier struct {
	Model   string `json:"model,omitempty"`
	Effort  string `json:"effort,omitempty"`
	AliasOf string `json:"alias_of,omitempty"`
}

// Source says where a loaded registry came from.
type Source struct {
	Origin    string // "embedded", "cache" or "file"
	Path      string // the file read; empty for embedded
	Revision  string
	FetchedAt time.Time // zero unless Origin is "cache"
}

// String is the one-line description `harness tiers` prints.
func (s Source) String() string {
	out := "registry"
	if s.Revision != "" {
		out += " @" + s.Revision
	}
	switch s.Origin {
	case "cache":
		out += fmt.Sprintf(" (cache, fetched %s)", s.FetchedAt.Format("2006-01-02 15:04"))
	case "file":
		out += " (file " + s.Path + ")"
	default:
		out += " (embedded)"
	}
	return out
}

// LoadOptions tunes Load and Refresh. The zero value is the default.
type LoadOptions struct {
	File     string // registry file; default $HARNESS_REGISTRY
	CacheDir string // default os.UserCacheDir()/harness
	Repo     string // for Refresh; default DefaultRepo
	Path     string // for Refresh; default DefaultPath
}

type cacheFile struct {
	FetchedAt float64  `json:"fetched_at"`
	Revision  string   `json:"revision"`
	Registry  Registry `json:"registry"`
}

func (o LoadOptions) cachePath() (string, error) {
	dir := o.CacheDir
	if dir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(base, "harness")
	}
	return filepath.Join(dir, "harnesses.json"), nil
}

// Parse decodes and validates a registry.
func Parse(data []byte) (*Registry, error) {
	var r Registry
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("registry: %w", err)
	}
	if len(r.Harnesses) == 0 {
		return nil, errors.New("registry: no harnesses")
	}
	for _, h := range r.Harnesses {
		for _, t := range Tiers {
			if _, ok := h.Tiers[t]; !ok {
				return nil, fmt.Errorf("registry: %s has no %s tier", h.ID, t)
			}
		}
	}
	return &r, nil
}

// Embedded returns the registry compiled into the binary.
func Embedded() *Registry {
	r, err := Parse(embeddedRegistry)
	if err != nil {
		panic(err) // the embedded file is checked by the tests
	}
	return r
}

// Load returns the registry from, in order: opts.File (or $HARNESS_REGISTRY),
// the cache a Refresh wrote, or the embedded copy. It never uses the network.
func Load(opts LoadOptions) (*Registry, Source, error) {
	file := opts.File
	if file == "" {
		file = os.Getenv(RegistryEnv)
	}
	if file != "" {
		data, err := os.ReadFile(file) //nolint:gosec // the registry file the caller named
		if err != nil {
			return nil, Source{}, err
		}
		r, err := Parse(data)
		if err != nil {
			return nil, Source{}, fmt.Errorf("%s: %w", file, err)
		}
		return r, Source{Origin: "file", Path: file, Revision: r.Revision}, nil
	}
	if path, err := opts.cachePath(); err == nil {
		if data, err := os.ReadFile(path); err == nil { //nolint:gosec // our own cache file
			var c cacheFile
			if err := json.Unmarshal(data, &c); err == nil && len(c.Registry.Harnesses) > 0 {
				if data, err = json.Marshal(c.Registry); err == nil {
					if r, err := Parse(data); err == nil {
						sec := int64(c.FetchedAt)
						return r, Source{Origin: "cache", Path: path, Revision: c.Revision, FetchedAt: time.Unix(sec, 0)}, nil
					}
				}
			}
		}
	}
	r := Embedded()
	return r, Source{Origin: "embedded", Revision: r.Revision}, nil
}

func ghAPI(ctx context.Context, arg string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var stderr strings.Builder
	cmd := exec.CommandContext(ctx, "gh", "api", arg) //nolint:gosec // arg is built from the caller's repo and path
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 200 {
			msg = msg[:200]
		}
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("gh api: %s", msg)
	}
	return out, nil
}

// Refresh fetches the published registry through `gh api`, writes it to the
// cache and returns it. Later Loads use that cache.
func Refresh(ctx context.Context, opts LoadOptions) (*Registry, Source, error) {
	repo, path := opts.Repo, opts.Path
	if repo == "" {
		repo = DefaultRepo
	}
	if path == "" {
		path = DefaultPath
	}
	raw, err := ghAPI(ctx, fmt.Sprintf("repos/%s/contents/%s", repo, path))
	if err != nil {
		return nil, Source{}, err
	}
	var content struct {
		Content string `json:"content"`
		SHA     string `json:"sha"`
	}
	if err := json.Unmarshal(raw, &content); err != nil {
		return nil, Source{}, fmt.Errorf("registry contents: %w", err)
	}
	data, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(content.Content, "\n", ""))
	if err != nil {
		return nil, Source{}, fmt.Errorf("registry contents: %w", err)
	}
	r, err := Parse(data)
	if err != nil {
		return nil, Source{}, err
	}
	rev := short(content.SHA)
	if raw, err := ghAPI(ctx, fmt.Sprintf("repos/%s/commits?path=%s&per_page=1", repo, path)); err == nil {
		var commits []struct {
			SHA string `json:"sha"`
		}
		if json.Unmarshal(raw, &commits) == nil && len(commits) > 0 {
			rev = short(commits[0].SHA)
		}
	}
	r.Revision = rev
	cache, err := opts.cachePath()
	if err != nil {
		return nil, Source{}, err
	}
	now := time.Now()
	out, err := json.Marshal(cacheFile{FetchedAt: float64(now.Unix()), Revision: rev, Registry: *r})
	if err != nil {
		return nil, Source{}, err
	}
	if err := os.MkdirAll(filepath.Dir(cache), 0o750); err != nil {
		return nil, Source{}, err
	}
	if err := os.WriteFile(cache, out, 0o600); err != nil {
		return nil, Source{}, err
	}
	return r, Source{Origin: "cache", Path: cache, Revision: rev, FetchedAt: now}, nil
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
