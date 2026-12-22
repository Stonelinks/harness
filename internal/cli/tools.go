package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Stonelinks/harness"
)

// Manifest lists what every harness is expected to reach: MCP servers and
// skills. `check --tools` offers the servers to each run and asks for one
// read-only call per server.
type Manifest struct {
	Servers  map[string]harness.Server `json:"servers"`
	Skills   []string                  `json:"skills,omitempty"`
	ReadOnly ReadPolicy                `json:"allow_read,omitempty"`
	Action   ActionPolicy              `json:"allow_action,omitzero"`
}

// ParseManifest decodes and validates a manifest.
func ParseManifest(data []byte) (*Manifest, error) {
	var m Manifest
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields() // a misspelled policy must not enable bypass
	if err := decoder.Decode(&m); err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	if len(bytes.TrimSpace(data[decoder.InputOffset():])) != 0 {
		return nil, fmt.Errorf("manifest: unexpected data after object")
	}
	if len(m.Servers) == 0 && len(m.Skills) == 0 {
		return nil, fmt.Errorf("manifest: no servers or skills")
	}
	for name, s := range m.Servers {
		if name == "harness" || name == "claude-in-chrome" || name == "computer-use" {
			return nil, fmt.Errorf("manifest: reserved server %q", name)
		}
		if !toolName.MatchString(name) {
			return nil, fmt.Errorf("manifest: server name %q must match %s", name, toolName)
		}
		if (s.Command == "") == (s.URL == "") {
			return nil, fmt.Errorf("manifest: server %s needs exactly one of command and url", name)
		}
	}
	for server, tools := range m.ReadOnly {
		if _, ok := m.Servers[server]; !ok {
			return nil, fmt.Errorf("manifest: unknown server %q", server)
		}
		for i, tool := range tools {
			if !projectTool.MatchString(tool) || strings.Contains(tool, "__") || slices.Contains(tools[:i], tool) {
				return nil, fmt.Errorf("manifest: invalid or duplicate tool %q on %s", tool, server)
			}
		}
	}
	if a := m.Action; a != (ActionPolicy{}) {
		if _, ok := m.Servers[a.Server]; !ok {
			return nil, fmt.Errorf("manifest: unknown action server %q", a.Server)
		}
		if !projectTool.MatchString(a.Tool) || strings.Contains(a.Tool, "__") || slices.Contains(m.ReadOnly[a.Server], a.Tool) {
			return nil, fmt.Errorf("manifest: invalid or read-listed action %q on %s", a.Tool, a.Server)
		}
	}
	return &m, nil
}

// LoadManifest reads a manifest file.
func LoadManifest(path string) (*Manifest, error) {
	data, err := os.ReadFile(path) //nolint:gosec // the manifest the caller named
	if err != nil {
		return nil, err
	}
	return ParseManifest(data)
}

// ServerNames lists the manifest's servers in a stable order.
func (m *Manifest) ServerNames() []string { return slices.Sorted(maps.Keys(m.Servers)) }

// ToolsOptions tunes ToolsCheck. The zero value is the default.
type ToolsOptions struct {
	Dir     string        // where the harness runs; default the current directory
	Timeout time.Duration // default 15 minutes
}

// ToolCell is one harness's result for one server.
type ToolCell struct {
	Server string
	OK     bool
	Detail string // the harness's own words, or why there is no answer
}

// ToolsResult is one harness's row of the capability matrix.
type ToolsResult struct {
	Cells         []ToolCell
	SkillsMissing string // "" when the manifest lists no skills; "none" when all load
	Duration      time.Duration
}

// OK reports whether every server answered and no skill is missing.
func (r ToolsResult) OK() bool {
	for _, c := range r.Cells {
		if !c.OK {
			return false
		}
	}
	missing := strings.ToLower(strings.TrimSpace(r.SkillsMissing))
	return missing == "" || missing == "none"
}

var (
	toolName   = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	toolAnswer = regexp.MustCompile("(?m)^[\\s*`•>-]*([a-z][a-z0-9-]*)[`*]*\\s*:[`*]*\\s*(.+?)\\s*$")
)

// prepare returns the servers to offer one run, with commands resolved and a
// fresh token set for each server that has a TokenEnv.
func (m *Manifest) prepare() (servers map[string]harness.Server, tokens map[string]string) {
	servers, tokens = map[string]harness.Server{}, map[string]string{}
	for name, s := range m.Servers {
		if s.Command != "" {
			s.Command = harness.ResolveCommand(s.Command)
		}
		if s.TokenEnv != "" {
			env := map[string]string{}
			for k, v := range s.Env {
				env[k] = v
			}
			tokens[name] = randomHex(6)
			env[s.TokenEnv] = tokens[name]
			s.Env = env
		}
		servers[name] = s
	}
	return servers, tokens
}

func (m *Manifest) prompt() string {
	names := m.ServerNames()
	var b strings.Builder
	b.WriteString("Capability check. Read-only: do not write, send, create or change anything anywhere.\n")
	if len(names) > 0 {
		b.WriteString("For each tool server below, make exactly one read-only call with its tools and note what it returned:\n")
	}
	for _, n := range names {
		read := m.Servers[n].Read
		if read == "" {
			read = "any read-only call"
		}
		fmt.Fprintf(&b, "- %s: %s\n", n, read)
	}
	if len(m.Skills) > 0 {
		b.WriteString("Check which of these skills you can load (from your skills list): " + strings.Join(m.Skills, ", ") + ".\n")
	}
	b.WriteString("Reply with ONLY these lines, nothing else:\n")
	for _, n := range names {
		if m.Servers[n].TokenEnv != "" {
			fmt.Fprintf(&b, "%s: ok <the exact text the tool returned>   (or, if the call failed: %s: fail <short reason>)\n", n, n)
		} else {
			fmt.Fprintf(&b, "%s: ok|fail <short reason>\n", n)
		}
	}
	if len(m.Skills) > 0 {
		b.WriteString("skills-missing: <comma-separated names you cannot load, or none>\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// ToolsCheck has one harness, at one tier, make a read-only call to every
// server in the manifest and report which skills it cannot load. The servers
// are offered to that run only; no user configuration is changed.
func ToolsCheck(ctx context.Context, reg *harness.Registry, harnessID, tier string, m *Manifest, opts ToolsOptions) (ToolsResult, error) {
	if m.restricted() {
		return ToolsResult{}, fmt.Errorf("check --tools cannot run an allow_read or allow_action manifest")
	}
	start := time.Now()
	res, err := reg.Resolve(harnessID, tier)
	if err != nil {
		return ToolsResult{}, err
	}
	if !harness.Installed(res.Harness) {
		return ToolsResult{}, fmt.Errorf("%s: %w", res.Harness, harness.ErrNotInstalled)
	}
	dir, timeout := opts.Dir, opts.Timeout
	if dir == "" {
		if dir, err = os.Getwd(); err != nil {
			return ToolsResult{}, err
		}
	}
	if timeout == 0 {
		timeout = 15 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	servers, tokens := m.prepare()
	prompt := m.prompt()

	var reply, errText string
	var code int
	if res.Harness == harness.Antigravity {
		// agy asks before tool calls even in -p; approve over ACP (the prompt is read-only).
		got, acpErr := ACPPrompt(ctx, harness.ACPRequest{
			Harness: harness.Antigravity, Dir: dir, Model: res.Model, Prompt: prompt, MCP: servers,
			Approve: func(string) bool { return true },
		})
		reply = got.Text
		if acpErr != nil {
			code, errText = 1, acpErr.Error()
		}
	} else {
		o := harness.Options{Prompt: prompt, Dir: dir, Yolo: true, MCP: servers}
		if res.Harness == harness.Claude {
			o.Extra = []string{"--output-format=json"}
		}
		c, err := Command(res, o)
		if err != nil {
			return ToolsResult{}, err
		}
		defer c.Cleanup()
		reply, code, errText = capture(ctx, c)
		if res.Harness == harness.Claude {
			var d struct {
				Result string `json:"result"`
			}
			if json.Unmarshal([]byte(reply), &d) == nil {
				reply = d.Result
			}
		}
	}
	if errText == "" {
		errText = fmt.Sprintf("exit %d", code)
	}
	out := judgeTools(m, tokens, reply, errText)
	out.Duration = time.Since(start)
	return out, nil
}

// judgeTools reads the harness's reply lines into a result. A server with a
// token passes only when its line carries the token.
func judgeTools(m *Manifest, tokens map[string]string, reply, errText string) ToolsResult {
	found := map[string]string{}
	for _, match := range toolAnswer.FindAllStringSubmatch(reply, -1) {
		found[match[1]] = match[2]
	}
	var out ToolsResult
	for _, name := range m.ServerNames() {
		cell := ToolCell{Server: name}
		answer, answered := found[name]
		switch {
		case !answered && strings.TrimSpace(reply) == "":
			cell.Detail = "no answer (" + errText + ")"
		case !answered:
			cell.Detail = "no answer"
		case !strings.HasPrefix(strings.ToLower(answer), "ok"):
			cell.Detail = strings.TrimSpace(strings.TrimPrefix(answer, "fail"))
		case tokens[name] != "" && !strings.Contains(answer, tokens[name]):
			cell.Detail = "said ok, but the reply lacks the server's token (tool not called?): " + answer
		default:
			cell.OK = true
			cell.Detail = strings.TrimSpace(answer[2:])
		}
		if len(cell.Detail) > 120 {
			cell.Detail = cell.Detail[:120]
		}
		out.Cells = append(out.Cells, cell)
	}
	if len(m.Skills) > 0 {
		out.SkillsMissing = "?"
		if v, ok := found["skills-missing"]; ok {
			out.SkillsMissing = v
		}
	}
	return out
}
