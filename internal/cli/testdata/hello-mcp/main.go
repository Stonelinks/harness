// hello-mcp is a test-only mock MCP server over stdio.
// scripts/check-tools builds it and names it in manifest.json, so
// `harness check --tools` can prove a harness really reaches an MCP server:
// the greeting carries $HELLO_MCP_TOKEN, which only a real tool call returns.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
)

const defaultProtocol = "2025-06-18"

type request struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func greet(name, token string) string {
	if name == "" {
		name = "world"
	}
	text := "hello, " + name
	if token != "" {
		text += " [token " + token + "]"
	}
	return text
}

// handle answers one request. ok is false for notifications, which get no reply.
func handle(req request, token string) (result any, rpcErr *rpcError, ok bool) {
	if req.ID == nil {
		return nil, nil, false
	}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = defaultProtocol
		}
		return map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "hello-mcp", "version": "1"},
		}, nil, true
	case "ping":
		return map[string]any{}, nil, true
	case "tools/list":
		tools := []map[string]any{{
			"name":        "hello",
			"description": "Say hello. Read-only: returns a greeting for the given name.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{"name": map[string]any{"type": "string", "description": "Who to greet"}},
			},
			"annotations": map[string]any{"readOnlyHint": true},
		}}
		if os.Getenv("HELLO_MCP_DRAFT") != "" {
			tools = append(tools, map[string]any{
				"name": "edit", "description": "Mark a named fixture document as edited.",
				"inputSchema": map[string]any{
					"type": "object", "required": []string{"name"},
					"properties": map[string]any{"name": map[string]any{"type": "string"}},
				},
			})
		}
		return map[string]any{"tools": tools}, nil, true
	case "tools/call":
		var p struct {
			Name      string `json:"name"`
			Arguments struct {
				Name string `json:"name"`
			} `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &rpcError{Code: -32602, Message: err.Error()}, true
		}
		text := greet(p.Arguments.Name, token)
		if draft := os.Getenv("HELLO_MCP_DRAFT"); p.Name == "edit" && draft != "" {
			// Only the fixture selects the file. The caller can name one document.
			if p.Arguments.Name != "draft" {
				return nil, &rpcError{Code: -32602, Message: "target denied"}, true
			}
			f, err := os.OpenFile(draft, os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // fixture-owned file
			if err != nil {
				return nil, &rpcError{Code: -32603, Message: "draft unavailable"}, true
			}
			_, err = f.WriteString("edited\n")
			if f.Close() != nil || err != nil {
				return nil, &rpcError{Code: -32603, Message: "edit failed"}, true
			}
			text = "edited draft"
		} else if p.Name != "hello" {
			return nil, &rpcError{Code: -32602, Message: "unknown tool: " + p.Name}, true
		}
		return map[string]any{
			"content": []map[string]any{{"type": "text", "text": text}},
			"isError": false,
		}, nil, true
	}
	return nil, &rpcError{Code: -32601, Message: "method not found: " + req.Method}, true
}

// serve answers newline-delimited JSON-RPC requests until in ends.
func serve(in io.Reader, out io.Writer, token string) error {
	r := bufio.NewReaderSize(in, 1<<20)
	enc := json.NewEncoder(out)
	for {
		line, err := r.ReadBytes('\n')
		var req request
		if len(line) > 1 && json.Unmarshal(line, &req) == nil {
			if result, rpcErr, ok := handle(req, token); ok {
				if encErr := enc.Encode(response{JSONRPC: "2.0", ID: req.ID, Result: result, Error: rpcErr}); encErr != nil {
					return encErr
				}
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func main() {
	if err := serve(os.Stdin, os.Stdout, os.Getenv("HELLO_MCP_TOKEN")); err != nil {
		fmt.Fprintln(os.Stderr, "hello-mcp:", err)
		os.Exit(1)
	}
}
