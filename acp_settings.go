package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	acp "github.com/coder/acp-go-sdk"
)

// ACPSettings lists the provider's config options in order. Legacy mode and
// model lists appear with an empty option ID when no config option covers them.
type ACPSettings struct {
	Options []ACPOption
}

// ACPOption describes one setting. Current is a value ID, or "true"/"false"
// for a boolean. Grouped choices appear in group order.
type ACPOption struct {
	ID, Name, Category, Current string
	Values                      []ACPValue
}

// ACPValue pairs a provider value with its display name.
type ACPValue struct {
	ID, Name string
}

// Mode returns the option controlled by SetMode, or the zero value if absent.
func (a ACPSettings) Mode() ACPOption {
	if mode := a.category("mode"); mode != nil {
		return *mode
	}
	return ACPOption{}
}

func (a ACPSettings) category(category string) *ACPOption {
	for i, o := range a.Options {
		if o.Category == category && o.ID != "collaboration_mode" {
			return &a.Options[i]
		}
	}
	return nil
}

func (a ACPSettings) byID(id string) *ACPOption {
	for i := range a.Options {
		if a.Options[i].ID == id {
			return &a.Options[i]
		}
	}
	return nil
}

func (a ACPSettings) setCurrent(category, value string) {
	if o := a.category(category); o != nil {
		o.Current = value
	}
}

func (a *ACPSettings) merge(options []acp.SessionConfigOption) {
	for _, raw := range options {
		var o ACPOption
		var category *acp.SessionConfigOptionCategory
		switch {
		case raw.Select != nil:
			v := raw.Select
			o.ID, o.Name, o.Current, category = string(v.Id), v.Name, string(v.CurrentValue), v.Category
			add := func(values []acp.SessionConfigSelectOption) {
				for _, v := range values {
					o.Values = append(o.Values, ACPValue{string(v.Value), v.Name})
				}
			}
			if flat := v.Options.Ungrouped; flat != nil {
				add(*flat)
			}
			if groups := v.Options.Grouped; groups != nil {
				for _, g := range *groups {
					add(g.Options)
				}
			}
		case raw.Boolean != nil:
			v := raw.Boolean
			o.ID, o.Name, o.Current, category = string(v.Id), v.Name, strconv.FormatBool(v.CurrentValue), v.Category
		}
		if o.ID == "" {
			continue
		}
		if category != nil {
			o.Category = string(*category)
		}
		if prev := a.byID(o.ID); prev != nil {
			if category == nil {
				o.Category = prev.Category
			}
			*prev = o
		} else if legacy := a.category(o.Category); legacy != nil && legacy.ID == "" && o.ID != "collaboration_mode" {
			// A config option supersedes a legacy list.
			*legacy = o
		} else {
			a.Options = append(a.Options, o)
		}
	}
}

func parseSettings(raw json.RawMessage) ACPSettings {
	var opened acp.NewSessionResponse
	_ = json.Unmarshal(raw, &opened)
	var a ACPSettings
	a.merge(opened.ConfigOptions)
	if m := opened.Modes; m != nil && a.Mode().ID == "" {
		o := ACPOption{Category: "mode", Current: string(m.CurrentModeId)}
		for _, mode := range m.AvailableModes {
			o.Values = append(o.Values, ACPValue{string(mode.Id), mode.Name})
		}
		a.Options = append(a.Options, o)
	}
	// The SDK has no type for models.
	var legacy struct {
		Models *struct {
			CurrentModelID  string                           `json:"currentModelId"`
			AvailableModels []struct{ ModelID, Name string } `json:"availableModels"`
		} `json:"models"`
	}
	if json.Unmarshal(raw, &legacy) == nil && legacy.Models != nil && a.category("model") == nil {
		o := ACPOption{Category: "model", Current: legacy.Models.CurrentModelID}
		for _, model := range legacy.Models.AvailableModels {
			o.Values = append(o.Values, ACPValue{model.ModelID, model.Name})
		}
		a.Options = append(a.Options, o)
	}
	return a
}

// Settings returns a detached snapshot of the session's current settings.
func (s *ACPSession) Settings() ACPSettings {
	s.currentMu.Lock()
	defer s.currentMu.Unlock()
	a := ACPSettings{Options: slices.Clone(s.settings.Options)}
	for i := range a.Options {
		a.Options[i].Values = slices.Clone(a.Options[i].Values)
	}
	return a
}

// changeSettings runs under mu, in wire order. Callbacks can read Settings.
func (s *ACPSession) changeSettings(change func(*ACPSettings)) {
	next := s.Settings()
	change(&next)
	if reflect.DeepEqual(next, s.settings) {
		return
	}
	s.currentMu.Lock()
	if prev := s.settings.Mode().Current; prev != "plan" && next.Mode().Current == "plan" {
		s.beforePlan = prev
	}
	s.settings = next
	s.currentMu.Unlock()
	if s.opts.OnSettings != nil {
		s.opts.OnSettings(s.Settings())
	}
}

func (s *ACPSession) setCategory(ctx context.Context, category acp.SessionConfigOptionCategory, value string) error {
	if err := context.Cause(s.ctx); err != nil {
		return err
	}
	s.mu.Lock()
	set, updates := s.settings.category(string(category)), s.modeUpdates
	s.mu.Unlock()
	if set == nil {
		return fmt.Errorf("%s offers no %s option over ACP, so %q cannot be set", s.opts.Harness, category, value)
	}
	if set.ID != "" {
		return s.SetConfigOption(ctx, set.ID, value)
	}
	var offered []string
	for _, v := range set.Values {
		offered = append(offered, v.ID)
	}
	if len(offered) > 0 && !slices.Contains(offered, value) {
		return fmt.Errorf("%s offers no %s %q over ACP, only %s", s.opts.Harness, category, value, strings.Join(offered, ", "))
	}
	method := "session/set_" + string(category)
	params := map[string]string{"sessionId": s.ID, string(category) + "Id": value}
	err := s.conn.CallFunc(ctx, method, params, func(json.RawMessage) {
		s.mu.Lock()
		defer s.mu.Unlock()
		// Legacy replies name no value. Any mode update during the call wins.
		if curr := s.settings.category(string(category)); curr != nil && curr.ID == "" && (category != acp.SessionConfigOptionCategoryMode || updates == s.modeUpdates) {
			s.changeSettings(func(a *ACPSettings) { a.setCurrent(string(category), value) })
		}
	})
	return s.callError(method, err)
}

// SetModel sets the session's model, as Model does at open.
func (s *ACPSession) SetModel(ctx context.Context, model string) error {
	return s.setCategory(ctx, acp.SessionConfigOptionCategoryModel, model)
}

// SetMode sets the session's mode, as PermissionMode does at open.
func (s *ACPSession) SetMode(ctx context.Context, mode string) error {
	return s.setCategory(ctx, acp.SessionConfigOptionCategoryMode, mode)
}

// SetConfigOption sets one config option by the ID the provider reported.
func (s *ACPSession) SetConfigOption(ctx context.Context, id, value string) error {
	if err := context.Cause(s.ctx); err != nil {
		return err
	}
	params := map[string]string{"sessionId": s.ID, "configId": id, "value": value}
	err := s.conn.CallFunc(ctx, "session/set_config_option", params, func(raw json.RawMessage) {
		var reply acp.SetSessionConfigOptionResponse
		_ = json.Unmarshal(raw, &reply)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.changeSettings(func(a *ACPSettings) {
			if o := a.byID(id); id != "" && o != nil {
				o.Current = value
			}
			// Reported values take precedence, e.g. when resolving a model alias.
			a.merge(reply.ConfigOptions)
		})
	})
	return s.callError("session/set_config_option", err)
}

// Mode returns the session's current mode, or empty if the agent offers none.
func (s *ACPSession) Mode() string {
	s.currentMu.Lock()
	defer s.currentMu.Unlock()
	return s.settings.Mode().Current
}

// Model returns the session's current model, as Mode does the mode.
func (s *ACPSession) Model() string {
	s.currentMu.Lock()
	defer s.currentMu.Unlock()
	if model := s.settings.category("model"); model != nil {
		return model.Current
	}
	return ""
}

func (s *ACPSession) planOption() ACPOption {
	if s.opts.Harness == Codex {
		if o := s.settings.byID("collaboration_mode"); o != nil {
			return *o
		}
		return ACPOption{}
	}
	return s.settings.Mode()
}

// InPlan reports whether the session is currently planning.
func (s *ACPSession) InPlan() bool {
	s.currentMu.Lock()
	defer s.currentMu.Unlock()
	return s.planOption().Current == "plan"
}

// SetPlan switches Codex's collaboration mode independently of its sandbox.
// Other providers return to the mode observed before entering plan.
func (s *ACPSession) SetPlan(ctx context.Context, enabled bool) error {
	if err := context.Cause(s.ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.currentMu.Lock()
	option, restore := s.planOption(), s.beforePlan
	s.currentMu.Unlock()
	if option.Current == "" {
		return fmt.Errorf("%s offers no current planning mode over ACP", s.opts.Harness)
	}
	if (option.Current == "plan") == enabled {
		return nil
	}
	if s.opts.Harness == Codex {
		restore = "default"
	}
	if enabled {
		restore = "plan"
	}
	if restore == "" {
		return errors.New("unknown mode before plan; use SetMode to choose one")
	}
	var err error
	if option.ID == "" {
		err = s.SetMode(ctx, restore)
	} else {
		err = s.SetConfigOption(ctx, option.ID, restore)
	}
	if err != nil {
		return err
	}
	s.currentMu.Lock()
	defer s.currentMu.Unlock()
	if s.planOption().Current != restore {
		return fmt.Errorf("%s did not switch to %q", s.opts.Harness, restore)
	}
	return nil
}
