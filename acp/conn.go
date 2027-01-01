// Package acp speaks newline-delimited JSON-RPC over an agent's stdio.
package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
)

// MaxLine is the default maximum size of one inbound ACP message.
const MaxLine = 16 << 20

// ErrClosed means the connection ended before the operation completed.
var ErrClosed = errors.New("acp: connection closed")

// ErrPromptAborted means AbortBeforeFirstPrompt prevented a prompt write.
var ErrPromptAborted = errors.New("acp: prompt aborted before write")

const (
	promptUnsent uint32 = iota
	promptAborted
	promptStarted
)

// Error is a JSON-RPC error returned by an agent or a request handler.
type Error struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *Error) Error() string {
	if len(e.Data) > 0 {
		return fmt.Sprintf("acp error %d: %s: %s", e.Code, e.Message, e.Data)
	}
	return fmt.Sprintf("acp error %d: %s", e.Code, e.Message)
}

// MethodNotFound is the reply to an agent request the client does not serve.
func MethodNotFound(method string) *Error {
	return &Error{Code: -32601, Message: "method not found: " + method}
}

// DeferredResponse is returned by a request handler to keep serving messages
// while its response is pending. Only its result is written asynchronously.
type DeferredResponse func() (any, *Error)

type frame struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

type reply struct {
	result json.RawMessage
	err    error
}

type pendingCall struct {
	reply     chan reply
	onSuccess func(json.RawMessage) // optional; runs before the next message is read
}

// Conn multiplexes calls on one stream. Its owner closes the underlying I/O.
type Conn struct {
	w           io.Writer
	writing     chan struct{}
	done        chan struct{}
	firstPrompt atomic.Uint32

	mu      sync.Mutex
	next    int64
	pending map[int64]pendingCall
	err     error
}

// NewConn returns a connection that writes messages to w.
func NewConn(w io.Writer) *Conn {
	return &Conn{w: w, writing: make(chan struct{}, 1), done: make(chan struct{}), pending: make(map[int64]pendingCall)}
}

// Serve reads r to EOF. Run it once per connection. Both handlers run in wire
// order, before subsequent replies, so they must not wait for a Call on c. A
// DeferredResponse is the exception: its function runs while Serve continues.
// A nil notify ignores notifications. A nil request rejects incoming requests.
// maxLine counts bytes excluding the line ending and defaults to MaxLine if <= 0.
func (c *Conn) Serve(r io.Reader, maxLine int, notify func(string, json.RawMessage), request func(string, json.RawMessage) (any, *Error)) (err error) {
	if request == nil {
		return c.ServeWithIDs(r, maxLine, notify, nil)
	}
	return c.ServeWithIDs(r, maxLine, notify, func(_ json.RawMessage, method string, params json.RawMessage) (any, *Error) {
		return request(method, params)
	})
}

// ServeWithIDs is Serve with the request ID available for cancellation.
func (c *Conn) ServeWithIDs(r io.Reader, maxLine int, notify func(string, json.RawMessage), request func(json.RawMessage, string, json.RawMessage) (any, *Error)) (err error) {
	defer func() { c.end(err) }()
	if maxLine <= 0 {
		maxLine = MaxLine
	}
	size := min(maxLine, math.MaxInt-2) + 2 // room for CRLF at the limit
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, min(size, 64<<10)), size)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) > maxLine {
			return bufio.ErrTooLong
		}
		var f struct{ ID, Method, Params, Result, Error json.RawMessage }
		if len(line) == 0 || json.Unmarshal(line, &f) != nil {
			continue // some adapters interleave log lines with the protocol
		}
		switch {
		case f.Method != nil:
			var method string
			_ = json.Unmarshal(f.Method, &method)
			if f.ID != nil {
				if err := c.answer(frame{ID: f.ID, Method: method, Params: f.Params}, request); err != nil {
					return err
				}
			} else if method != "" && notify != nil {
				notify(method, f.Params)
			}
		default:
			id, err := strconv.ParseInt(string(f.ID), 10, 64)
			if err != nil {
				continue
			}
			rep := reply{result: f.Result}
			if f.Error != nil && string(f.Error) != "null" {
				var rpcErr Error
				rep.err = json.Unmarshal(f.Error, &rpcErr)
				if rep.err == nil {
					rep.err = &rpcErr
				}
			} else if f.Result == nil {
				rep.err = errors.New("acp: response missing result or error")
			}
			c.deliver(id, rep)
		}
	}
	return sc.Err()
}

func (c *Conn) answer(f frame, request func(json.RawMessage, string, json.RawMessage) (any, *Error)) error {
	out := frame{JSONRPC: "2.0", ID: f.ID}
	switch {
	case f.ID[0] == '{' || f.ID[0] == '[' || f.ID[0] == 't' || f.ID[0] == 'f':
		out.ID = json.RawMessage("null")
		out.Error = &Error{Code: -32600, Message: "invalid request id"}
	case f.Method == "":
		out.Error = &Error{Code: -32600, Message: "invalid request method"}
	case request == nil:
		out.Error = MethodNotFound(f.Method)
	case len(f.Params) > 0 && f.Params[0] != '{' && f.Params[0] != '[' && string(f.Params) != "null":
		out.Error = &Error{Code: -32602, Message: "invalid request params"}
	default:
		result, rpcErr := request(f.ID, f.Method, f.Params)
		if deferred, ok := result.(DeferredResponse); ok && rpcErr == nil {
			go func() {
				result, rpcErr := deferred()
				_ = c.write(context.Background(), responseFrame(f.ID, result, rpcErr))
			}()
			return nil
		}
		out = responseFrame(f.ID, result, rpcErr)
	}
	return c.write(context.Background(), out)
}

func responseFrame(id json.RawMessage, result any, rpcErr *Error) frame {
	out := frame{JSONRPC: "2.0", ID: id, Error: rpcErr}
	if rpcErr == nil {
		var err error
		if out.Result, err = json.Marshal(result); err != nil {
			out.Error = &Error{Code: -32603, Message: err.Error()}
		}
	}
	return out
}

func (c *Conn) deliver(id int64, rep reply) {
	c.mu.Lock()
	call, ok := c.pending[id]
	delete(c.pending, id)
	c.mu.Unlock()
	if !ok {
		return
	}
	if rep.err == nil && call.onSuccess != nil {
		call.onSuccess(rep.result)
	}
	call.reply <- rep
}

func (c *Conn) end(cause error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return
	}
	c.err = ErrClosed
	if cause != nil {
		c.err = fmt.Errorf("%w: %w", ErrClosed, cause)
	}
	close(c.done)
	for id, call := range c.pending {
		call.reply <- reply{err: c.err}
		delete(c.pending, id)
	}
}

// Call sends a request and decodes its reply into result, if non-nil. Canceling
// ctx releases the caller even during a stalled write. Once a write has begun
// the agent may have received it. Close the transport to interrupt stalled I/O.
func (c *Conn) Call(ctx context.Context, method string, params, result any) error {
	return c.call(ctx, method, params, result, nil)
}

// CallFunc runs onSuccess on the read loop before the next message. Like a
// notification handler, it must not wait for another reply. It can outlive a
// canceled call.
func (c *Conn) CallFunc(ctx context.Context, method string, params any, onSuccess func(json.RawMessage)) error {
	return c.call(ctx, method, params, nil, onSuccess)
}

func (c *Conn) call(ctx context.Context, method string, params, result any, onSuccess func(json.RawMessage)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	ch := make(chan reply, 1)
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return c.err
	}
	c.next++
	id := c.next
	c.pending[id] = pendingCall{ch, onSuccess}
	c.mu.Unlock()

	go func() {
		f := frame{JSONRPC: "2.0", ID: json.RawMessage(strconv.FormatInt(id, 10)), Method: method, Params: raw}
		if err := c.write(ctx, f); err != nil {
			c.deliver(id, reply{err: err})
		}
	}()
	select {
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return ctx.Err()
	case rep := <-ch:
		if rep.err != nil || result == nil {
			return rep.err
		}
		return json.Unmarshal(rep.result, result)
	}
}

// Notify sends a notification. The agent does not reply.
func (c *Conn) Notify(method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.write(context.Background(), frame{JSONRPC: "2.0", Method: method, Params: raw})
}

// AbortBeforeFirstPrompt permanently blocks all session/prompt writes on this
// connection unless the first has started. It returns true while blocked.
func (c *Conn) AbortBeforeFirstPrompt() bool {
	c.firstPrompt.CompareAndSwap(promptUnsent, promptAborted)
	return c.firstPrompt.Load() == promptAborted
}

func (c *Conn) write(ctx context.Context, f frame) error {
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return c.err
	case c.writing <- struct{}{}:
	}
	defer func() { <-c.writing }()
	select {
	case <-c.done:
		return c.err
	default:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	b = append(b, '\n')
	if f.Method == "session/prompt" {
		c.firstPrompt.CompareAndSwap(promptUnsent, promptStarted)
		if c.firstPrompt.Load() == promptAborted {
			return ErrPromptAborted
		}
	}
	n, err := c.w.Write(b)
	if err == nil && n != len(b) {
		err = io.ErrShortWrite
	}
	if err != nil {
		c.end(err) // a partial frame makes further writes unsafe
		return fmt.Errorf("%w: %w", ErrClosed, err)
	}
	return nil
}
