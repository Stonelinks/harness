package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/Stonelinks/harness"
	acp "github.com/coder/acp-go-sdk"
)

// ProjectManifestEnv opts in to a trusted manifest for this invocation.
const ProjectManifestEnv = "HARNESS_MCP_MANIFEST"

// A nested run may start in another checkout. Never resolve a relative
// manifest there by inheriting the caller's setting.
func withoutManifest(env []string) []string {
	return slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, ProjectManifestEnv+"=") })
}

// ProjectManifest loads only an explicitly selected file. A checkout's own
// files cannot opt its commands into execution.
func ProjectManifest() (Manifest, error) {
	path := os.Getenv(ProjectManifestEnv)
	if path == "" {
		return Manifest{}, nil
	}
	m, err := LoadManifest(path)
	if err != nil {
		return Manifest{}, err
	}
	if len(m.Servers) == 0 {
		return Manifest{}, errors.New("project manifest needs at least one MCP server")
	}
	return *m, nil
}

// NeedsACP identifies turns that cannot use the native CLI.
func (m Manifest) NeedsACP(provider string) bool {
	return m.restricted() || (len(m.Servers) > 0 && provider == harness.Antigravity)
}

func (m Manifest) restricted() bool {
	return m.ReadOnly != nil || m.Action != (ActionPolicy{})
}

// Tools merges the invocation's extra servers with the built-in CLI tools.
func (m Manifest) Tools(yolo bool) map[string]harness.Server {
	tools := ToolsMCP(yolo)
	if tools == nil {
		return maps.Clone(m.Servers)
	}
	maps.Copy(tools, m.Servers)
	return tools
}

// ReadPolicy names tools the caller has verified are read-only. An empty
// object denies every request. Only an absent field disables the policy.
type ReadPolicy map[string][]string

// ActionPolicy names one tool on a trusted server that checks the target itself.
type ActionPolicy struct {
	Server string `json:"server"`
	Tool   string `json:"tool"`
}

// UnmarshalJSON rejects null, missing and extra fields, including target filters
// the server would need to enforce.
func (a *ActionPolicy) UnmarshalJSON(data []byte) error {
	var fields map[string]string
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if len(fields) != 2 || fields["server"] == "" || fields["tool"] == "" {
		return errors.New("allow_action needs exactly server and tool")
	}
	*a = ActionPolicy{Server: fields["server"], Tool: fields["tool"]}
	return nil
}

// Only names bound to this turn can authorize a request. A user-configured
// server may have the same bare name and the same dynamic source.
type boundPolicy struct {
	reads  ReadPolicy
	action ActionPolicy
	used   atomic.Bool
}

func (m Manifest) bindTurn() (Manifest, *boundPolicy) {
	if !m.restricted() {
		return Manifest{Servers: m.Servers}, nil
	}
	turn := Manifest{Servers: make(map[string]harness.Server, len(m.Servers))}
	policy := &boundPolicy{reads: ReadPolicy{}}
	for name, server := range m.Servers {
		alias := name + "-" + randomHex(12)
		turn.Servers[alias] = server
		if tools, ok := m.ReadOnly[name]; ok {
			policy.reads[alias] = tools
		}
		if name == m.Action.Server {
			policy.action = ActionPolicy{Server: alias, Tool: m.Action.Tool}
		}
	}
	return turn, policy
}

func (policy *boundPolicy) remoteAllow(ctx context.Context, command string, raw []byte) bool {
	var p acp.RequestPermissionRequest
	return command == "" && json.Unmarshal(raw, &p) == nil && policy.permission(ctx, p).Selected != nil
}

var projectTool = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// UnmarshalJSON rejects null so a typo cannot restore default permissions.
func (policy *ReadPolicy) UnmarshalJSON(data []byte) error {
	var entries map[string][]string
	if err := json.Unmarshal(data, &entries); err != nil {
		return err
	}
	if entries == nil {
		return fmt.Errorf("allow_read must be an object")
	}
	*policy = entries
	return nil
}

// Only Claude's adapter currently identifies a dynamic MCP server with
// enough provenance for an automatic, single-use grant.
func (policy *boundPolicy) permission(_ context.Context, p acp.RequestPermissionRequest) acp.RequestPermissionOutcome {
	deny := acp.NewRequestPermissionOutcomeCancelled()
	c := p.ToolCall
	kind, _ := c.Kind.Value()
	meta, _ := c.Meta.Value()
	var cc object
	if p.SessionId == "" || c.ToolCallId == "" || len(p.Meta) != 0 ||
		(kind != acp.ToolKindOther && kind != acp.ToolKindRead) ||
		len(meta) != 1 || meta.Get("claudeCode", &cc) != nil {
		return deny
	}
	delete(cc, "parentToolUseId")
	srv := obj(cc["mcpServer"])
	server, full := str(srv["name"]), str(cc["toolName"])
	tool, ok := strings.CutPrefix(full, "mcp__"+server+"__")
	if len(cc) != 2 || len(srv) != 2 || srv["source"] != "dynamic" ||
		server == "harness" || server == "claude-in-chrome" || server == "computer-use" ||
		!ok || !toolName.MatchString(server) || !projectTool.MatchString(tool) ||
		strings.Contains(tool, "__") {
		return deny
	}

	// A display label can veto conflicting evidence, never establish identity.
	name, _ := c.Name.Value()
	title, _ := c.Title.Value()
	if (!c.Name.IsUnset() && name != full) ||
		(!c.Title.IsUnset() && title != server+": "+tool && title != full) {
		return deny
	}
	raw, _ := c.RawInput.Value()
	var args object
	if json.Unmarshal(raw, &args) != nil || args == nil || conflictingInput(args) {
		return deny
	}
	content, _ := c.Content.Value()
	for _, item := range content {
		if item.Diff != nil || item.Terminal != nil {
			return deny
		}
	}

	// Claude interprets option IDs, including the persistent grant.
	allowed := map[acp.PermissionOptionId]acp.PermissionOptionKind{
		"allow-once":         acp.PermissionOptionKindAllowOnce,
		"allow-with-updates": acp.PermissionOptionKindAllowAlways,
		"reject":             acp.PermissionOptionKindRejectOnce,
	}
	var once acp.PermissionOptionId
	for _, o := range p.Options {
		if want, ok := allowed[o.OptionId]; !ok || o.Kind != want {
			return deny
		}
		delete(allowed, o.OptionId) // reject repeated IDs
		if o.Kind == acp.PermissionOptionKindAllowOnce {
			once = o.OptionId
		}
	}
	if once == "" {
		return deny
	}
	// Consume the grant only after validating every part of the request.
	if policy.action == (ActionPolicy{Server: server, Tool: tool}) {
		if !policy.used.CompareAndSwap(false, true) {
			return deny
		}
	} else if !slices.Contains(policy.reads[server], tool) {
		return deny
	}
	return acp.NewRequestPermissionOutcomeSelected(once)
}

func conflictingInput(value any) bool {
	switch v := value.(type) {
	case object:
		for k, arg := range v {
			switch strings.ToLower(k) {
			case "command", "cmd", "commandline", "shell", "script", "argv",
				"server", "servername", "mcpserver", "tool", "toolname", "arguments":
				return true
			}
			if conflictingInput(arg) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(v, conflictingInput)
	}
	return false
}
