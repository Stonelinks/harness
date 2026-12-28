package acp

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
)

// Initialize offers protocol version 1 and the caller's client capabilities.
func (c *Conn) Initialize(ctx context.Context, name string, capabilities map[string]any) (json.RawMessage, error) {
	if capabilities == nil {
		capabilities = map[string]any{}
	}
	var raw json.RawMessage
	err := c.Call(ctx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": capabilities,
		"clientInfo":         map[string]string{"name": name, "version": "1"},
	}, &raw)
	return raw, err
}

// Open creates a session or resumes resumeID. The caller owns any retry or
// fallback decision. resumeID supplies sessionId without modifying params.
// The raw result includes the adapter's config and metadata.
func (c *Conn) Open(ctx context.Context, params map[string]any, resumeID string) (*Session, json.RawMessage, error) {
	return c.OpenFunc(ctx, params, resumeID, nil)
}

// OpenFunc is Open for a caller whose handlers need the session from its first
// update on. opened, if set, receives the session on Serve's goroutine, before
// the next message is handled, so it must not wait for a Call. It can still run
// while or after OpenFunc returns because ctx ended.
func (c *Conn) OpenFunc(ctx context.Context, params map[string]any, resumeID string, opened func(*Session, json.RawMessage)) (*Session, json.RawMessage, error) {
	method := "session/new"
	p := make(map[string]any, len(params)+1)
	maps.Copy(p, params)
	delete(p, "sessionId")
	if resumeID != "" {
		method = "session/resume"
		p["sessionId"] = resumeID
	}
	var raw json.RawMessage
	var session *Session
	var openErr error
	if err := c.call(ctx, method, p, &raw, func(reply json.RawMessage) {
		if session, openErr = c.opened(reply, resumeID); openErr == nil && opened != nil {
			opened(session, reply)
		}
	}); err != nil {
		return nil, nil, err
	}
	return session, raw, openErr
}

func (c *Conn) opened(reply json.RawMessage, resumeID string) (*Session, error) {
	var result struct {
		ID string `json:"sessionId"`
	}
	if err := json.Unmarshal(reply, &result); err != nil {
		return nil, err
	}
	if result.ID == "" {
		result.ID = resumeID
	}
	if result.ID == "" {
		return nil, errors.New("no sessionId")
	}
	return c.Session(result.ID), nil
}

// Session binds an already opened session ID on this connection.
func (c *Conn) Session(id string) *Session { return &Session{ID: id, conn: c} }

// Session addresses one agent session. Treat ID as read-only.
type Session struct {
	ID   string
	conn *Conn
}

func (s *Session) prompt(text string) map[string]any {
	return map[string]any{"sessionId": s.ID, "prompt": []map[string]string{{"type": "text", "text": text}}}
}

// Prompt sends one text turn and returns the full provider reply.
func (s *Session) Prompt(ctx context.Context, text string) (json.RawMessage, error) {
	var raw json.RawMessage
	err := s.conn.Call(ctx, "session/prompt", s.prompt(text), &raw)
	return raw, err
}

// Steer asks to inject text into a running turn and returns the agent's outcome.
// An idle agent is asked to require a separate prompt.
func (s *Session) Steer(ctx context.Context, text string) (string, error) {
	params := s.prompt(text)
	params["_meta"] = map[string]any{"steering": map[string]string{"idleBehavior": "promptRequired"}}
	var result struct {
		Outcome string `json:"outcome"`
	}
	err := s.conn.Call(ctx, "_session/steering", params, &result)
	return result.Outcome, err
}

// Cancel notifies the agent to cancel its current turn.
func (s *Session) Cancel() error {
	return s.conn.Notify("session/cancel", map[string]string{"sessionId": s.ID})
}

// Close asks the agent to release this session. The connection stays open.
func (s *Session) Close(ctx context.Context) error {
	return s.conn.Call(ctx, "session/close", map[string]string{"sessionId": s.ID}, nil)
}

// SetMode selects the session's mode.
func (s *Session) SetMode(ctx context.Context, value string) error {
	return s.conn.Call(ctx, "session/set_mode", map[string]string{"sessionId": s.ID, "modeId": value}, nil)
}

// SetModel selects the session's model.
func (s *Session) SetModel(ctx context.Context, value string) error {
	return s.conn.Call(ctx, "session/set_model", map[string]string{"sessionId": s.ID, "modelId": value}, nil)
}

// SetConfigOption sets one session config option by ID.
func (s *Session) SetConfigOption(ctx context.Context, key, value string) error {
	return s.conn.Call(ctx, "session/set_config_option", map[string]string{"sessionId": s.ID, "configId": key, "value": value}, nil)
}
