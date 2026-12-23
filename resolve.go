package harness

import (
	"fmt"
	"strings"
)

// Harness ids this package knows how to run.
const (
	Claude      = "claude"
	Codex       = "codex"
	Kimi        = "kimi"
	Antigravity = "antigravity"
)

var (
	oldNames       = map[string]string{"haiku": "easy", "sonnet": "medium", "opus": "hard", "fable": "max"}
	harnessAliases = map[string]string{"agy": Antigravity}
)

// CanonicalID maps a harness alias (agy) to its id.
func CanonicalID(name string) string {
	if id, ok := harnessAliases[name]; ok {
		return id
	}
	return name
}

// CanonicalTier maps a tier or an old tier name (haiku, sonnet, opus, fable)
// to its tier. ok is false when name is neither.
func CanonicalTier(name string) (tier string, ok bool) {
	if t, found := oldNames[name]; found {
		name = t
	}
	for _, t := range Tiers {
		if t == name {
			return t, true
		}
	}
	return "", false
}

// IDs lists the harness ids in registry order.
func (r *Registry) IDs() []string {
	ids := make([]string, len(r.Harnesses))
	for i, h := range r.Harnesses {
		ids[i] = h.ID
	}
	return ids
}

// Harness finds a harness by id or alias.
func (r *Registry) Harness(id string) (*Harness, error) {
	id = CanonicalID(id)
	for i := range r.Harnesses {
		if r.Harnesses[i].ID == id {
			return &r.Harnesses[i], nil
		}
	}
	return nil, fmt.Errorf("unknown harness %q; one of: %s", id, strings.Join(r.IDs(), ", "))
}

// Agent finds an agent by id, or returns nil.
func (r *Registry) Agent(id string) *Agent {
	for i := range r.Agents {
		if r.Agents[i].ID == id {
			return &r.Agents[i]
		}
	}
	return nil
}

// HasModel reports whether id is one of the harness's explicit models.
func (h *Harness) HasModel(id string) bool {
	for _, m := range h.Models {
		if m.ID == id {
			return true
		}
	}
	return false
}

// Resolution is what a pin means for one harness.
type Resolution struct {
	Harness  string
	Tier     string // empty when the pin was a model id
	Model    string // empty for a fixed-model harness
	Effort   string // empty when the tier sets none
	Override string // the environment variable that set this tier, if any
}

// Resolve turns a tier, an old tier name or an explicit model id into a model
// and effort for the harness.
func (r *Registry) Resolve(harnessID, pin string) (Resolution, error) {
	if a := r.Agent(harnessID); a != nil {
		// An agent picks its own model, so any tier means the agent as it is.
		tier, ok := CanonicalTier(pin)
		if !ok {
			return Resolution{}, fmt.Errorf("%s: %q is not a tier (%s); an agent has no models to pin", a.ID, pin, strings.Join(Tiers, ", "))
		}
		return Resolution{Harness: a.ID, Tier: tier}, nil
	}
	h, err := r.Harness(harnessID)
	if err != nil {
		return Resolution{}, err
	}
	if tier, ok := CanonicalTier(pin); ok {
		t, seen := h.Tiers[tier], map[string]bool{tier: true}
		for t.AliasOf != "" {
			if seen[t.AliasOf] {
				return Resolution{}, fmt.Errorf("%s: alias cycle at %s", h.ID, tier)
			}
			seen[t.AliasOf] = true
			next, ok := h.Tiers[t.AliasOf]
			if !ok {
				return Resolution{}, fmt.Errorf("%s: %s is an alias of unknown tier %q", h.ID, tier, t.AliasOf)
			}
			t = next
		}
		return Resolution{Harness: h.ID, Tier: tier, Model: t.Model, Effort: t.Effort, Override: t.Override}, nil
	}
	if h.HasModel(pin) {
		return Resolution{Harness: h.ID, Model: pin}, nil
	}
	return Resolution{}, fmt.Errorf("%s: %q is not a tier (%s) or one of its models", h.ID, pin, strings.Join(Tiers, ", "))
}
