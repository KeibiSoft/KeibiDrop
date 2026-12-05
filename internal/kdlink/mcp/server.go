// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// Package mcp is a minimal Model Context Protocol server on stdio:
// newline-delimited JSON-RPC 2.0, standard library only, as kdmcp. Stdout
// carries the protocol and nothing else.
package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"sync"
)

// ProtocolVersion is what the server answers when a client asks for one it
// does not know.
const ProtocolVersion = "2025-06-18"

// Tool is one MCP tool.
type Tool struct {
	Name        string
	Description string
	Schema      map[string]any
	Call        func(args json.RawMessage) (string, error)
}

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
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

const (
	errParse          = -32700
	errMethodNotFound = -32601
	errInvalidParams  = -32602
)

// Serve answers requests from in on out until in closes.
func Serve(in io.Reader, out io.Writer, name, version string, tools []Tool) error {
	var mu sync.Mutex
	send := func(v any) {
		b, err := json.Marshal(v)
		if err != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(out, "%s\n", b)
	}
	byName := map[string]Tool{}
	for _, t := range tools {
		byName[t.Name] = t
	}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var req request
		if err := json.Unmarshal(line, &req); err != nil {
			send(response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{errParse, "parse error"}})
			continue
		}
		if len(req.ID) == 0 {
			continue // a notification (notifications/initialized and the like): no reply
		}
		reply := func(result any) { send(response{JSONRPC: "2.0", ID: req.ID, Result: result}) }
		fail := func(code int, msg string) {
			send(response{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{code, msg}})
		}
		switch req.Method {
		case "initialize":
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			_ = json.Unmarshal(req.Params, &p)
			v := p.ProtocolVersion
			if v == "" {
				v = ProtocolVersion
			}
			reply(map[string]any{
				"protocolVersion": v,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": name, "version": version},
			})
		case "ping":
			reply(map[string]any{})
		case "tools/list":
			list := make([]map[string]any, 0, len(tools))
			for _, t := range tools {
				list = append(list, map[string]any{"name": t.Name, "description": t.Description, "inputSchema": t.Schema})
			}
			reply(map[string]any{"tools": list})
		case "tools/call":
			var p struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if err := json.Unmarshal(req.Params, &p); err != nil {
				fail(errInvalidParams, "bad params")
				continue
			}
			t, ok := byName[p.Name]
			if !ok {
				fail(errInvalidParams, "unknown tool "+p.Name)
				continue
			}
			if len(p.Arguments) == 0 {
				p.Arguments = json.RawMessage("{}")
			}
			text, err := t.Call(p.Arguments)
			isErr := err != nil
			if isErr {
				text = err.Error()
			}
			reply(map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": isErr})
		default:
			fail(errMethodNotFound, "method not found: "+req.Method)
		}
	}
	return sc.Err()
}

// Object is a JSON schema object with the given properties and required names.
func Object(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if props == nil {
		s["properties"] = map[string]any{}
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

// String is a string property.
func String(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

// Integer is an integer property.
func Integer(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}
