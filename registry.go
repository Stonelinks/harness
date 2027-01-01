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
	// AgentsEnv names a JSON file, {"agents": [...]}, whose agents are added
	// to whichever registry Load or Refresh returns.
	AgentsEnv = "HARNESS_AGENTS"
	// TierEnvPrefix starts the variables that override one tier of one harness,
	// HARNESS_TIER_<HARNESS>_<TIER>="model [effort]" (a fixed-model harness takes
	// the effort alone), applied by Load, Refresh and Registry.OverrideTiers.
	TierEnvPrefix = "HARNESS_TIER_"
)

// Tiers is the ladder, lowest first.
var Tiers = []string{"easy", "medium", "hard", "max"}

// Registry is the set of harnesses and their tier ladders.
type Registry struct {
	Revision  string    `json:"_revision,omitempty"`
	Harnesses []Harness `json:"harnesses"`
	Agents    []Agent   `json:"agents,omitempty"`
}

// Agent is anything that serves the Agent Client Protocol on its standard
// streams and is not one of the harness CLIs: a bot, a service, another
// program's agent. It is driven over ACP like a harness. It has no tiers, no
// models and no TUI, and runs wherever its command is installed.
type Agent struct {
	ID    string   `json:"id"`
	Label string   `json:"label,omitempty"`
	ACP   []string `json:"acp"` // the command line of its ACP server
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
	// Override is the environment variable that set this tier, if any.
	Override string `json:"-"`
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
	return &r, r.checkAgents()
}

func (r *Registry) checkAgents() error {
	seen := map[string]bool{}
	for _, h := range r.Harnesses {
		seen[h.ID] = true
	}
	for _, a := range r.Agents {
		if a.ID == "" || len(a.ACP) == 0 || a.ACP[0] == "" {
			return fmt.Errorf("registry: agent %q needs an id and an acp command", a.ID)
		}
		if seen[a.ID] || harnessAliases[a.ID] != "" {
			return fmt.Errorf("registry: agent %s has the name of a harness or of another agent", a.ID)
		}
		seen[a.ID] = true
	}
	return nil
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
// the cache a Refresh wrote, or the embedded copy, with the agents of
// $HARNESS_AGENTS added and the tiers of $HARNESS_TIER_* overridden. It never
// uses the network.
func Load(opts LoadOptions) (*Registry, Source, error) {
	r, src, err := load(opts)
	if err != nil {
		return nil, Source{}, err
	}
	return r.withEnvironment(src)
}

func (r *Registry) withEnvironment(src Source) (*Registry, Source, error) {
	if err := r.OverrideTiers(); err != nil {
		return nil, Source{}, err
	}
	file := os.Getenv(AgentsEnv)
	if file == "" {
		return r, src, nil
	}
	data, err := os.ReadFile(file) //nolint:gosec // the agents file the caller named
	if err != nil {
		return nil, Source{}, err
	}
	var extra struct {
		Agents []Agent `json:"agents"`
	}
	if err := json.Unmarshal(data, &extra); err != nil {
		return nil, Source{}, fmt.Errorf("%s: %w", file, err)
	}
	r.Agents = append(r.Agents, extra.Agents...)
	if err := r.checkAgents(); err != nil {
		return nil, Source{}, fmt.Errorf("%s: %w", file, err)
	}
	return r, src, nil
}

func load(opts LoadOptions) (*Registry, Source, error) {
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
// cache and applies the same local overrides as Load only to the result.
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
	return r.withEnvironment(Source{Origin: "cache", Path: cache, Revision: rev, FetchedAt: now})
}

// OverrideTiers applies HARNESS_TIER_<HARNESS>_<TIER> values to r. Use it on
// Embedded() to bypass registry files and the cache. Set "model [effort]",
// effort alone for fixed models or model alone for Antigravity.
// An invalid name or value can leave partial changes. Discard r on error.
func (r *Registry) OverrideTiers() error {
	known := map[string]bool{}
	for i := range r.Harnesses {
		h := &r.Harnesses[i]
		for _, tier := range Tiers {
			name := TierEnvPrefix + strings.ToUpper(h.ID+"_"+tier)
			known[name] = true
			value := os.Getenv(name)
			f := strings.Fields(value)
			var t Tier
			switch {
			case len(f) == 0:
				continue
			case h.FixedModel != "" && len(f) == 1:
				t.Effort = f[0]
			case h.FixedModel != "":
				return fmt.Errorf("%s: %s has a fixed model; give an effort alone", name, h.ID)
			case len(f) > 2:
				return fmt.Errorf("%s: want \"model [effort]\", got %q", name, value)
			case h.ID == Antigravity && len(f) == 2:
				return fmt.Errorf("%s: antigravity takes no effort; pick a model id that carries it", name)
			default:
				t.Model = f[0]
				if len(f) == 2 {
					t.Effort = f[1]
				}
			}
			t.Override = name
			h.Tiers[tier] = t
		}
	}
	for _, kv := range os.Environ() {
		if name, value, _ := strings.Cut(kv, "="); strings.HasPrefix(name, TierEnvPrefix) && strings.TrimSpace(value) != "" && !known[name] {
			return fmt.Errorf("%s: no such harness tier; set %s<HARNESS>_<TIER> for a harness (%s) and a tier (%s)", name, TierEnvPrefix, strings.Join(r.IDs(), ", "), strings.Join(Tiers, ", "))
		}
	}
	return nil
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
