package harness

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	wire "github.com/Stonelinks/harness/acp"
	acp "github.com/coder/acp-go-sdk"
)

// ACPSessionOptions configures one reusable agent session. Via defaults to a
// local provider in Dir. ResumeID is the provider's ID from an earlier open.
type ACPSessionOptions struct {
	Harness  string
	Dir      string
	Via      Transport
	Model    string
	Effort   string
	MCP      map[string]Server
	Chrome   bool // enables Claude in Chrome for this invocation only
	ResumeID string
	// Meta is merged into the _meta of session/new and session/resume. Nested
	// objects harness also writes to (Chrome) must be map[string]any; harness's
	// own leaves win. Not modified. Paths in it are read where the agent runs.
	Meta map[string]any
	// ClientCapabilities is sent in initialize; nil sends {}.
	ClientCapabilities map[string]any
	// PermissionMode is the value for the provider's mode config option, or
	// the mode ID for a provider that only takes session/set_mode. Empty keeps
	// harness's default: "default" for Claude, the provider's own mode elsewhere.
	PermissionMode string
	// SystemPrompt is given to the agent with its own instructions, appended
	// unless SystemPromptReplace. Replace takes effect where the provider can
	// replace its system prompt (Claude); elsewhere the text is appended, or,
	// for a provider with no system prompt over ACP, placed before the first
	// prompt of a new session. Resuming sends it again where the provider takes it.
	SystemPrompt        string
	SystemPromptReplace bool

	// Update, permission and notification callbacks run in wire order. Elicitation
	// callbacks may overlap them so later requests and updates can still be served.
	// They may send Cancel, but must not wait for another reply or close the
	// session from inside a callback. Update callbacks can run before
	// OpenACPSession returns: a session's updates are delivered from the agent's
	// reply to session/new or session/resume on. Earlier ones, such as history an
	// agent replays while it resumes, are dropped.
	OnUpdate func(acp.SessionUpdate)
	// OnRawUpdate sees the original session/update params, including unknown
	// update types and provider fields. An error ends the session.
	OnRawUpdate func(json.RawMessage) error
	// RequestPermission chooses an outcome for a tool call. Nil denies it.
	// The context ends with the session.
	RequestPermission func(context.Context, acp.RequestPermissionRequest) acp.RequestPermissionOutcome
	// RequestPermissionRaw, when set, is used instead of RequestPermission. It
	// gets the original params: decoding them drops optional fields and list
	// entries that are malformed, such as one of toolCall.locations. harness
	// still rejects a request that does not decode or lacks its session ID, tool
	// call ID or options, and denies one for another session, without asking.
	// Everything else in the params is unchecked.
	RequestPermissionRaw func(context.Context, json.RawMessage) acp.RequestPermissionOutcome
	// RequestElicitation answers an active prompt's session-scoped form request.
	// Its context ends when the prompt ends or is canceled, or the session ends.
	RequestElicitation func(context.Context, acp.CreateElicitationRequest) acp.CreateElicitationResponse
	// RequestElicitationRaw takes precedence over RequestElicitation and receives
	// the original request params, including _meta and unknown fields. Requests
	// are still decoded and checked for form mode and the active session.
	RequestElicitationRaw func(context.Context, json.RawMessage) acp.CreateElicitationResponse
	// OnNotification sees each notification other than session/update, such
	// as provider extensions, unfiltered by session. An error ends the session.
	OnNotification func(method string, params json.RawMessage) error
}

// ACPTurn includes the assistant text received before a reply or failure.
type ACPTurn struct {
	Text       string
	StopReason acp.StopReason
	Raw        json.RawMessage // complete session/prompt result, including provider fields
}

// ACPImage is an image's media type and unencoded bytes.
type ACPImage = wire.Image

// ACPSession owns one transport and one provider session. ID, InitializeResult
// and OpenResult are read-only after OpenACPSession returns. OpenResult is the
// reply as it came: Mode and Model give the values since.
type ACPSession struct {
	ID               string
	InitializeResult json.RawMessage
	OpenResult       json.RawMessage

	ctx      context.Context
	cancel   context.CancelCauseFunc
	close    func() error
	opts     ACPSessionOptions
	observer *ACPObserver
	mu       sync.Mutex // serializes callbacks, binding the ID and turn boundaries
	session  *wire.Session
	text     *strings.Builder // nil between prompts
	preamble string           // the system prompt, until a first prompt carries it
	conn     *wire.Conn
	done     chan struct{}

	elicitationWG     sync.WaitGroup
	elicitationMu     sync.Mutex
	elicitationCtx    context.Context
	cancelElicitation context.CancelCauseFunc

	settings  map[acp.SessionConfigOptionCategory]*setting // the map is fixed at open
	currentMu sync.Mutex                                   // guards each setting's current; callbacks may take it
}

// setting is a mode, model or effort the agent lets the client choose.
type setting struct {
	option  acp.SessionConfigId // empty when only session/set_mode or session/set_model sets it
	offered []string            // the IDs that method takes
	current string
}

// parseSettings reads what an open result offers. A config option takes
// precedence over the older modes and models fields. What does not decode is not
// offered: the session still opens, and only setting it fails.
func parseSettings(raw json.RawMessage) map[acp.SessionConfigOptionCategory]*setting {
	var opened acp.NewSessionResponse
	_ = json.Unmarshal(raw, &opened)
	settings := make(map[acp.SessionConfigOptionCategory]*setting)
	for _, o := range opened.ConfigOptions {
		if o.Select != nil && o.Select.Category != nil && settings[*o.Select.Category] == nil {
			settings[*o.Select.Category] = &setting{option: o.Select.Id, current: string(o.Select.CurrentValue)}
		}
	}
	if m := opened.Modes; m != nil && settings[acp.SessionConfigOptionCategoryMode] == nil {
		set := &setting{current: string(m.CurrentModeId)}
		for _, mode := range m.AvailableModes {
			set.offered = append(set.offered, string(mode.Id))
		}
		settings[acp.SessionConfigOptionCategoryMode] = set
	}
	// The SDK has no type for models.
	var legacy struct {
		Models *struct {
			CurrentModelID  string `json:"currentModelId"`
			AvailableModels []struct {
				ModelID string `json:"modelId"`
			} `json:"availableModels"`
		} `json:"models"`
	}
	if json.Unmarshal(raw, &legacy) == nil && legacy.Models != nil && settings[acp.SessionConfigOptionCategoryModel] == nil {
		set := &setting{current: legacy.Models.CurrentModelID}
		for _, model := range legacy.Models.AvailableModels {
			set.offered = append(set.offered, model.ModelID)
		}
		settings[acp.SessionConfigOptionCategoryModel] = set
	}
	return settings
}

// OpenACPSession starts or resumes a session. ctx owns its lifetime. Call
// Close when finished, including after an error from a turn.
func OpenACPSession(ctx context.Context, opts ACPSessionOptions) (*ACPSession, error) {
	return openACPSession(ctx, opts, nil)
}

func openACPSession(ctx context.Context, opts ACPSessionOptions, observer *ACPObserver) (_ *ACPSession, err error) {
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if s, ok := opts.Via.(*SSH); ok && s == nil {
		return nil, errors.New("nil SSH transport")
	}
	_, remote := opts.Via.(interface{ SSHHost() string })
	if remote && !filepath.IsAbs(opts.Dir) {
		return nil, fmt.Errorf("a remote session needs an absolute directory, not %q", opts.Dir)
	}
	opts.Dir, err = filepath.Abs(opts.Dir)
	if err != nil {
		return nil, err
	}
	opts.Harness = CanonicalID(opts.Harness)
	if opts.Chrome && (opts.Harness != Claude || remote) {
		return nil, errors.New("chrome is only supported for local Claude sessions")
	}
	if opts.RequestElicitation != nil || opts.RequestElicitationRaw != nil {
		caps := opts.ClientCapabilities
		elicitation, _ := caps["elicitation"].(map[string]any)
		if elicitation["form"] == nil {
			caps, err = setMeta(caps, map[string]any{}, "elicitation", "form")
		}
		if err == nil && opts.Harness == Codex {
			caps, err = setMeta(caps, true, "_meta", "harness", "formTurns")
		}
		if err != nil {
			return nil, fmt.Errorf("ClientCapabilities: %w", err)
		}
		opts.ClientCapabilities = caps
	}
	meta := maps.Clone(opts.Meta)
	if opts.Chrome {
		if meta, err = setMeta(meta, nil, "claudeCode", "options", "extraArgs", "chrome"); err != nil {
			return nil, err
		}
	}
	params := map[string]any{"cwd": opts.Dir, "mcpServers": acpServers(opts.MCP)}
	if len(meta) > 0 {
		params["_meta"] = meta
	}
	if opts.Via == nil {
		opts.Via = Local{Dir: opts.Dir}
	}
	// The transport kills the agent when its context ends, so an orderly Close
	// ends only the session's. Canceling the caller's context ends both.
	connCtx, abort := context.WithCancelCause(ctx)
	ctx, cancel := context.WithCancelCause(ctx)
	rw, err := opts.Via.Connect(connCtx, opts.Harness)
	if err != nil {
		cancel(err)
		abort(err)
		return nil, err
	}
	s := &ACPSession{ctx: ctx, cancel: cancel, opts: opts, observer: observer, done: make(chan struct{})}
	s.close = sync.OnceValue(func() error {
		cancel(wire.ErrClosed)
		if cause := context.Cause(ctx); !errors.Is(cause, wire.ErrClosed) {
			abort(cause)
		}
		defer abort(wire.ErrClosed)
		return rw.Close()
	})
	context.AfterFunc(ctx, func() { _ = s.close() })
	defer func() {
		if err != nil {
			cancel(err)
			_ = s.Close()
		}
	}()

	conn := wire.NewConn(rw)
	s.conn = conn
	go func() {
		defer close(s.done)
		_ = conn.Serve(rw, wire.MaxLine, s.update, s.request)
		s.endElicitation(wire.ErrClosed)
		s.elicitationWG.Wait()
	}()
	s.InitializeResult, err = conn.Initialize(ctx, "harness", opts.ClientCapabilities)
	if err == nil {
		var initialized acp.InitializeResponse
		err = json.Unmarshal(s.InitializeResult, &initialized)
	}
	if err != nil {
		return nil, s.callError("initialize", err)
	}
	if opts.SystemPrompt != "" {
		if err := s.systemPrompt(params); err != nil {
			return nil, err
		}
	}
	// Bind the session before the next message is handled, or updates right
	// behind the reply would be dropped.
	_, _, err = conn.OpenFunc(ctx, params, opts.ResumeID, func(session *wire.Session, raw json.RawMessage) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.ID, s.session, s.OpenResult, s.settings = session.ID, session, raw, parseSettings(raw)
	})
	if err != nil {
		method := "session/new"
		if opts.ResumeID != "" {
			method = "session/resume"
		}
		return nil, s.callError(method, err)
	}
	if observer != nil && observer.Native != nil {
		if err := observer.Native(s.ID); err != nil {
			return nil, err
		}
	}
	if err := s.configure(); err != nil {
		return nil, err
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// systemPrompt delivers opts.SystemPrompt the way the agent's initialize reply
// says it takes one: the standard session parameter, Antigravity's _meta key,
// or else in front of the first prompt of a new session.
func (s *ACPSession) systemPrompt(params map[string]any) error {
	var caps struct {
		AgentCapabilities struct {
			SessionCapabilities struct {
				SystemPrompt *struct {
					Mode struct {
						Override *struct{} `json:"override"`
					} `json:"mode"`
				} `json:"systemPrompt"`
			} `json:"sessionCapabilities"`
			Meta struct {
				Antigravity struct {
					SystemPrompt struct {
						Append bool `json:"append"`
					} `json:"systemPrompt"`
				} `json:"antigravity"`
			} `json:"_meta"`
		} `json:"agentCapabilities"`
	}
	if err := json.Unmarshal(s.InitializeResult, &caps); err != nil {
		return err
	}
	text := s.opts.SystemPrompt
	if sp := caps.AgentCapabilities.SessionCapabilities.SystemPrompt; sp != nil {
		mode := "append"
		if s.opts.SystemPromptReplace && sp.Mode.Override != nil {
			mode = "override"
		}
		params["systemPrompt"] = map[string]any{"mode": mode, "content": []map[string]string{{"type": "text", "text": text}}}
		return nil
	}
	if caps.AgentCapabilities.Meta.Antigravity.SystemPrompt.Append {
		meta, _ := params["_meta"].(map[string]any)
		meta, err := setMeta(meta, text, "antigravity", "systemPrompt", "append")
		params["_meta"] = meta
		return err
	}
	if s.opts.ResumeID == "" {
		s.preamble = text
	}
	return nil
}

func (s *ACPSession) configure() error {
	for _, c := range []struct {
		category acp.SessionConfigOptionCategory
		value    string
	}{
		{acp.SessionConfigOptionCategoryMode, cmp.Or(s.opts.PermissionMode, acpModes[s.opts.Harness])},
		{acp.SessionConfigOptionCategoryModel, s.opts.Model},
		{acp.SessionConfigOptionCategoryThoughtLevel, s.opts.Effort},
	} {
		if c.value == "" {
			continue
		}
		if err := s.setCategory(s.ctx, c.category, c.value); err != nil {
			return err
		}
	}
	return nil
}

// setCategory sets the config option of category that was reported at open, or
// calls the older method when the agent offers the category only through that.
func (s *ACPSession) setCategory(ctx context.Context, category acp.SessionConfigOptionCategory, value string) error {
	set := s.settings[category]
	if set == nil {
		return fmt.Errorf("%s offers no %s option over ACP, so %q cannot be set", s.opts.Harness, category, value)
	}
	if set.option != "" {
		return s.SetConfigOption(ctx, string(set.option), value)
	}
	if len(set.offered) > 0 && !slices.Contains(set.offered, value) {
		return fmt.Errorf("%s offers no %s %q over ACP, only %s", s.opts.Harness, category, value, strings.Join(set.offered, ", "))
	}
	method, call := "session/set_mode", s.session.SetMode
	if category == acp.SessionConfigOptionCategoryModel {
		method, call = "session/set_model", s.session.SetModel
	}
	// The reply names no value. Record ours before the call, so that an update
	// the agent sends during or after it wins.
	s.currentMu.Lock()
	before := set.current
	set.current = value
	s.currentMu.Unlock()
	err := call(ctx, value)
	if err != nil {
		s.currentMu.Lock()
		if set.current == value {
			set.current = before
		}
		s.currentMu.Unlock()
	}
	return s.callError(method, err)
}

// SetModel sets the session's model, as Model does at open.
func (s *ACPSession) SetModel(ctx context.Context, model string) error {
	if err := context.Cause(s.ctx); err != nil {
		return err
	}
	return s.setCategory(ctx, acp.SessionConfigOptionCategoryModel, model)
}

// SetMode sets the session's mode, as PermissionMode does at open.
func (s *ACPSession) SetMode(ctx context.Context, mode string) error {
	if err := context.Cause(s.ctx); err != nil {
		return err
	}
	return s.setCategory(ctx, acp.SessionConfigOptionCategoryMode, mode)
}

// SetConfigOption sets one config option by the ID the provider reported.
func (s *ACPSession) SetConfigOption(ctx context.Context, id, value string) error {
	if err := context.Cause(s.ctx); err != nil {
		return err
	}
	var raw json.RawMessage
	err := s.conn.Call(ctx, "session/set_config_option", map[string]string{"sessionId": s.ID, "configId": id, "value": value}, &raw)
	if err != nil {
		return s.callError("session/set_config_option", err)
	}
	// The reply lists the options as they are now. The value can differ from
	// the one asked for, such as a model alias.
	var reply acp.SetSessionConfigOptionResponse
	_ = json.Unmarshal(raw, &reply)
	s.currentMu.Lock()
	defer s.currentMu.Unlock()
	for _, set := range s.settings {
		if string(set.option) == id {
			set.current = value
		}
	}
	s.noteOptions(reply.ConfigOptions)
	return s.callError("session/set_config_option", nil)
}

// noteOptions records the values the agent reports. currentMu must be held.
func (s *ACPSession) noteOptions(options []acp.SessionConfigOption) {
	for _, o := range options {
		for _, set := range s.settings {
			if o.Select != nil && set.option == o.Select.Id {
				set.current = string(o.Select.CurrentValue)
			}
		}
	}
}

// Mode returns the session's current mode: the last one the agent reported or
// accepted. It is empty if the agent offers none.
func (s *ACPSession) Mode() string { return s.current(acp.SessionConfigOptionCategoryMode) }

// Model returns the session's current model, as Mode does the mode.
func (s *ACPSession) Model() string { return s.current(acp.SessionConfigOptionCategoryModel) }

func (s *ACPSession) current(category acp.SessionConfigOptionCategory) string {
	s.currentMu.Lock()
	defer s.currentMu.Unlock()
	if set := s.settings[category]; set != nil {
		return set.current
	}
	return ""
}

// setMeta returns m with value at key and then rest, cloning each map on the
// path so the caller's maps are never written.
func setMeta(m map[string]any, value any, key string, rest ...string) (map[string]any, error) {
	m = maps.Clone(m)
	if m == nil {
		m = map[string]any{}
	}
	if len(rest) == 0 {
		m[key] = value
		return m, nil
	}
	child, ok := m[key].(map[string]any)
	if !ok && m[key] != nil {
		return nil, fmt.Errorf("the value of Meta[%q] must be a map[string]any", key)
	}
	child, err := setMeta(child, value, rest[0], rest[1:]...)
	m[key] = child
	return m, err
}

func (s *ACPSession) callError(method string, err error) error {
	if cause := context.Cause(s.ctx); cause != nil {
		return cause
	}
	if errors.Is(err, wire.ErrClosed) {
		return fmt.Errorf("%s exited during %s: %w", s.opts.Harness, method, err)
	}
	var rpc *wire.Error
	if errors.As(err, &rpc) {
		return &ACPMethodError{Method: method, Err: rpc}
	}
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	return nil
}

// ACPMethodError is an error the agent answered a request with. Method, such as
// "session/resume" or "session/set_mode", tells which of the requests behind one
// call was refused. The text leaves out Err's code and data.
type ACPMethodError struct {
	Method string
	Err    *wire.Error
}

func (e *ACPMethodError) Error() string { return e.Method + ": " + e.Err.Message }

// Unwrap returns the agent's *acp.Error.
func (e *ACPMethodError) Unwrap() error { return e.Err }

// SupportsImages reports whether the initialize response explicitly advertises
// agentCapabilities.promptCapabilities.image.
func (s *ACPSession) SupportsImages() bool {
	var initialized acp.InitializeResponse
	return json.Unmarshal(s.InitializeResult, &initialized) == nil && initialized.AgentCapabilities.PromptCapabilities.Image
}

// Prompt runs one turn. Cancel can stop it cooperatively and leave the session
// usable. Canceling the prompt context abandons an in-flight turn and ends the
// session, since later updates carry only a session ID. Overlapping prompts fail.
func (s *ACPSession) Prompt(ctx context.Context, text string) (ACPTurn, error) {
	return s.PromptWithImages(ctx, text, nil)
}

// PromptWithImages runs one turn with raw image bytes sent as ACP image blocks
// after text. An empty image list is equivalent to Prompt.
func (s *ACPSession) PromptWithImages(ctx context.Context, text string, images []ACPImage) (ACPTurn, error) {
	if err := ctx.Err(); err != nil {
		return ACPTurn{}, err
	}
	if len(images) != 0 {
		if !s.SupportsImages() {
			return ACPTurn{}, errors.New("ACP provider does not support image prompts")
		}
		if err := wire.ValidateImages(images); err != nil {
			return ACPTurn{}, err
		}
	}
	var buf strings.Builder
	s.mu.Lock()
	if err := context.Cause(s.ctx); err != nil {
		s.mu.Unlock()
		return ACPTurn{}, err
	}
	if s.text != nil {
		s.mu.Unlock()
		return ACPTurn{}, errors.New("ACP session already has a prompt in progress")
	}
	if s.observer != nil && s.observer.Prompt != nil {
		if err := s.observer.Prompt(); err != nil {
			s.mu.Unlock()
			return ACPTurn{}, err
		}
	}
	s.text = &buf
	if s.opts.RequestElicitation != nil || s.opts.RequestElicitationRaw != nil {
		s.elicitationMu.Lock()
		s.elicitationCtx, s.cancelElicitation = context.WithCancelCause(s.ctx)
		s.elicitationMu.Unlock()
	}
	preamble := s.preamble
	if preamble != "" {
		text = preamble + "\n\n" + text
	}
	s.mu.Unlock()

	raw, err := s.session.PromptWithImages(ctx, text, images)
	if err != nil && ctx.Err() != nil {
		s.cancel(context.Cause(ctx))
	}
	if len(images) > 0 {
		var rpc *wire.Error
		if errors.As(err, &rpc) {
			err = &wire.Error{Code: rpc.Code, Message: "image prompt failed"}
		}
	}
	s.endElicitation(context.Canceled)
	s.mu.Lock()
	if err == nil {
		s.preamble = "" // a rejected turn keeps it for the retry
	}
	s.text = nil
	turn := ACPTurn{Text: buf.String(), Raw: raw}
	s.mu.Unlock()
	if errors.Is(err, wire.ErrPromptAborted) {
		turn.StopReason = acp.StopReasonCancelled
		return turn, nil
	}
	if err == nil {
		var result acp.PromptResponse
		err = json.Unmarshal(raw, &result)
		turn.StopReason = result.StopReason
	}
	return turn, s.callError("session/prompt", err)
}

// SteeringSupport reports the provider's advertised support for _session/steering.
// The second result is false when the provider made no valid declaration.
func (s *ACPSession) SteeringSupport() (supported, known bool) {
	var init struct {
		Meta struct {
			Steering struct {
				Supported *bool `json:"supported"`
			} `json:"steering"`
		} `json:"_meta"`
	}
	if json.Unmarshal(s.InitializeResult, &init) != nil || init.Meta.Steering.Supported == nil {
		return false, false
	}
	return *init.Meta.Steering.Supported, true
}

// Steer injects text into an active turn if the provider supports it.
func (s *ACPSession) Steer(ctx context.Context, text string) (string, error) {
	if err := context.Cause(s.ctx); err != nil {
		return "", err
	}
	outcome, err := s.session.Steer(ctx, text)
	return outcome, s.callError("_session/steering", err)
}

// AbortBeforeFirstPrompt is for callers opening a session per turn. If true,
// no prompt can reach the provider on this session. Blocked prompts that reach
// the writer return StopReasonCancelled. Cancel the prompt context to interrupt
// earlier waits, such as history recording. If false, use Cancel as usual.
func (s *ACPSession) AbortBeforeFirstPrompt() bool { return s.conn.AbortBeforeFirstPrompt() }

// Cancel asks the provider to stop the active turn. Prompt receives its reply.
func (s *ACPSession) Cancel() error {
	s.elicitationMu.Lock()
	if s.cancelElicitation != nil {
		s.cancelElicitation(context.Canceled)
	}
	s.elicitationMu.Unlock()
	if err := context.Cause(s.ctx); err != nil {
		return err
	}
	return s.callError("session/cancel", s.session.Cancel())
}

// Done is closed when the connection has ended, after the last callback has
// returned: the agent exited or closed its output, the context was canceled, or
// Close was called. Until then, an agent that dies between prompts goes
// unnoticed. A prompt in flight fails for the same reason, at about the same
// time, so expect either first. Done does not release the agent: call Close, and
// only then read the exit status (see Local.Wrap).
func (s *ACPSession) Done() <-chan struct{} { return s.done }

// Close ends the transport and reaps a local child. It is safe to repeat.
// No session callback will run after it returns.
func (s *ACPSession) Close() error {
	err := s.close()
	s.mu.Lock() // release callbacks after the last in-flight handler
	s.opts.OnUpdate, s.opts.OnRawUpdate, s.opts.OnNotification, s.observer = nil, nil, nil, nil
	s.opts.RequestPermission, s.opts.RequestPermissionRaw = nil, nil
	s.opts.RequestElicitation, s.opts.RequestElicitationRaw = nil, nil
	s.mu.Unlock()
	s.elicitationWG.Wait()
	return err
}

func (s *ACPSession) update(method string, raw json.RawMessage) {
	if method != acp.ClientMethodSessionUpdate {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.ctx.Err() == nil && s.opts.OnNotification != nil {
			if err := s.opts.OnNotification(method, raw); err != nil {
				s.cancel(err)
			}
		}
		return
	}
	var envelope struct {
		ID string `json:"sessionId"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil || s.session == nil || envelope.ID != s.ID || (s.observer != nil && s.text == nil) {
		return
	}
	if s.opts.OnRawUpdate != nil {
		if err := s.opts.OnRawUpdate(raw); err != nil {
			s.cancel(err)
			return
		}
	}
	var n acp.SessionNotification
	if json.Unmarshal(raw, &n) != nil {
		return
	}
	if chunk := n.Update.AgentMessageChunk; s.text != nil && chunk != nil && chunk.Content.Text != nil {
		s.text.WriteString(chunk.Content.Text.Text)
	}
	s.currentMu.Lock()
	if m, set := n.Update.CurrentModeUpdate, s.settings[acp.SessionConfigOptionCategoryMode]; m != nil && set != nil {
		set.current = string(m.CurrentModeId)
	}
	if c := n.Update.ConfigOptionUpdate; c != nil {
		s.noteOptions(c.ConfigOptions)
	}
	s.currentMu.Unlock()
	if s.opts.OnUpdate != nil {
		s.opts.OnUpdate(n.Update)
	}
}

func (s *ACPSession) request(method string, raw json.RawMessage) (any, *wire.Error) {
	if method == acp.ClientMethodElicitationCreate {
		return s.requestElicitation(raw)
	}
	if method != acp.ClientMethodSessionRequestPermission {
		return nil, wire.MethodNotFound(method)
	}
	var p acp.RequestPermissionRequest
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, &wire.Error{Code: -32602, Message: err.Error()}
	}
	if p.SessionId == "" || p.ToolCall.ToolCallId == "" || p.Options == nil {
		return nil, &wire.Error{Code: -32602, Message: "permission request needs sessionId, toolCallId and options"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	outcome := PermissionOutcome(false, p)
	if s.ctx.Err() == nil && s.session != nil && string(p.SessionId) == s.ID {
		if s.opts.RequestPermissionRaw != nil {
			outcome = s.opts.RequestPermissionRaw(s.ctx, raw)
		} else if s.opts.RequestPermission != nil {
			outcome = s.opts.RequestPermission(s.ctx, p)
		}
	}
	return acp.RequestPermissionResponse{Outcome: outcome}, nil
}

// PermissionCommand extracts the shell command for legacy approval callbacks.
func PermissionCommand(p acp.RequestPermissionRequest) string {
	if input, ok := p.ToolCall.RawInput.Value(); ok {
		var raw map[string]any
		_ = json.Unmarshal(input, &raw)
		for _, key := range []string{"command", "cmd", "CommandLine"} {
			if v, ok := raw[key].(string); ok && v != "" {
				return strings.TrimSpace(v)
			}
		}
	}
	return ""
}

// PermissionOutcome maps a legacy decision to a single use or rejection.
func PermissionOutcome(allow bool, p acp.RequestPermissionRequest) acp.RequestPermissionOutcome {
	// A shared ID could turn even a rejection into persistent approval.
	seen := make(map[acp.PermissionOptionId]bool)
	for _, o := range p.Options {
		if seen[o.OptionId] {
			return acp.NewRequestPermissionOutcomeCancelled()
		}
		seen[o.OptionId] = true
	}
	for _, o := range p.Options {
		if o.OptionId != "" && ((allow && o.Kind == acp.PermissionOptionKindAllowOnce) ||
			(!allow && (o.Kind == acp.PermissionOptionKindRejectOnce || o.Kind == acp.PermissionOptionKindRejectAlways))) {
			return acp.NewRequestPermissionOutcomeSelected(o.OptionId)
		}
	}
	return acp.NewRequestPermissionOutcomeCancelled()
}
