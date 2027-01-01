package harness_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Stonelinks/harness"
)

func TestACPSessionPlan(t *testing.T) {
	const collab = `{"type":"select","id":"collaboration_mode","name":"Work","currentValue":"default","options":[]}`
	for _, c := range []struct {
		id, options, key, restore string
	}{
		{harness.Kimi, modeOption, "p", "x"},
		{harness.Codex, collab + "," + modeOption, "collaboration_mode", "default"},
		{harness.Codex, strings.Replace(collab, "{", `{"category":"mode",`, 1) + "," + modeOption, "collaboration_mode", "default"},
	} {
		t.Run(c.id, func(t *testing.T) {
			s, sets, err := configured(t, harness.ACPSessionOptions{Harness: c.id}, "["+c.options+"]")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			for _, enabled := range []bool{true, false} {
				want := c.restore
				if enabled {
					want = "plan"
				}
				for range 2 {
					if err := s.SetPlan(t.Context(), enabled); err != nil || s.InPlan() != enabled {
						t.Fatalf("SetPlan(%t): %v, settings = %+v", enabled, err, s.Settings())
					}
					if (c.id == harness.Codex || !enabled) && s.Mode() != "x" {
						t.Fatalf("mode = %q", s.Mode())
					}
				}
				if len(sets) != 1 || <-sets != c.key+"="+want {
					t.Fatalf("expected exactly one %s=%s", c.key, want)
				}
			}
		})
	}
}

func TestACPSessionSettings(t *testing.T) {
	const grouped = `{"type":"select","id":"p","category":"mode","name":"Mode","currentValue":"auto","options":[{"group":"one","name":"One","options":[{"name":"Auto","value":"auto"},{"name":"Plan","value":"plan"}]}]}`
	const modeUpdate = `{"method":"session/update","params":{"sessionId":%q,"update":{"sessionUpdate":"current_mode_update","currentModeId":%q}}}`
	var got []string
	var s *harness.ACPSession
	s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{
		Harness: harness.Kimi,
		Via: scripted(t, func(p peer) {
			p.respond(p.read("initialize"), `{}`)
			p.respond(p.read("session/new"), `{"sessionId":"s","configOptions":[`+grouped+`]}`)
			f := p.read("session/set_config_option")
			p.respond(f, `{"configOptions":[{"type":"boolean","id":"fast","name":"Fast","currentValue":true}]}`)
			p.send(modeUpdate, "other", "ignore")
			p.send(modeUpdate, "s", "x")
			p.send(modeUpdate, "s", "x")
			p.send(`{"method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"config_option_update","configOptions":[%s]}}}`, modeOption)
			p.send(modeUpdate, "s", "plan")
			p.respond(p.read("session/prompt"), `{"stopReason":"end_turn"}`)
			f = p.read("session/set_config_option")
			if !strings.Contains(string(f.Params), `"value":"x"`) {
				t.Errorf("restore = %s", f.Params)
			}
			p.respond(f, `{}`)
		}),
		OnSettings: func(a harness.ACPSettings) {
			if s != nil && !reflect.DeepEqual(a, s.Settings()) {
				t.Error("snapshot does not match getter")
			}
			got = append(got, a.Mode().Current)
			a.Options[0].Current = "mutated"
			if len(a.Mode().Values) != 0 {
				a.Mode().Values[0].Name = "mutated"
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	first := s.Settings()
	if !slices.Equal(first.Mode().Values, []harness.ACPValue{{ID: "auto", Name: "Auto"}, {ID: "plan", Name: "Plan"}}) {
		t.Fatalf("initial = %+v", first)
	}
	first.Mode().Values[0].ID = "mutated"
	if s.Settings().Mode().Values[0].ID != "auto" || s.Mode() != "auto" {
		t.Fatal("snapshot mutated the session")
	}
	if err := s.SetConfigOption(t.Context(), "p", "plan"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Prompt(t.Context(), "go"); err != nil {
		t.Fatal(err)
	}
	a := s.Settings()
	if !s.InPlan() || len(a.Options) != 2 || a.Options[1].Current != "true" || len(a.Mode().Values) != 0 {
		t.Fatalf("updated = %+v", a)
	}
	if err := s.SetPlan(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"auto", "plan", "x", "x", "plan", "x"}) {
		t.Fatalf("callbacks = %v", got)
	}
}

func TestACPSessionPlanErrors(t *testing.T) {
	for _, c := range []struct {
		id, options string
		enable      bool
	}{
		{harness.Codex, modeOption, true}, // never fall back to the sandbox
		{harness.Kimi, strings.Replace(modeOption, `"x"`, `"plan"`, 1), false},
	} {
		s, sets, err := configured(t, harness.ACPSessionOptions{Harness: c.id}, "["+c.options+"]")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetPlan(t.Context(), c.enable); err == nil || len(sets) > 0 {
			t.Errorf("%s unexpected set, err = %v", c.id, err)
		}
		_ = s.Close()
	}
	s, err := harness.OpenACPSession(t.Context(), harness.ACPSessionOptions{Harness: harness.Kimi, Via: scripted(t, func(p peer) {
		p.respond(p.read("initialize"), `{}`)
		p.respond(p.read("session/new"), `{"sessionId":"s","configOptions":[`+modeOption+`]}`)
		f := p.read("session/set_config_option")
		p.send(`{"id":%s,"error":{"code":-32602,"message":"unavailable"}}`, f.ID)
		p.respond(p.read("session/set_config_option"), `{"configOptions":[`+modeOption+`]}`)
		p.respond(p.read("session/set_config_option"), `{}`)
		other := strings.Replace(modeOption, `"x"`, `"yolo"`, 1)
		p.respond(p.read("session/set_config_option"), `{"configOptions":[`+other+`]}`)
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.SetPlan(ctx, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled = %v", err)
	}
	for range 2 {
		if err := s.SetPlan(t.Context(), true); err == nil || s.InPlan() || s.Mode() != "x" {
			t.Errorf("refused set = %v, mode = %s", err, s.Mode())
		}
	}
	if err := s.SetPlan(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPlan(t.Context(), false); err == nil || s.InPlan() || s.Mode() != "yolo" {
		t.Errorf("unexpected restore = %v, mode = %s", err, s.Mode())
	}
}
