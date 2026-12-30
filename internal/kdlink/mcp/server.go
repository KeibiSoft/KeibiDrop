// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// Package mcp is a minimal Model Context Protocol server on stdio:
// newline-delimited JSON-RPC 2.0, standard library only, as kdmcp. Stdout
// carries the protocol and nothing else.
//
// It serves two kinds of client. A client of revision 2026-07-28 sends no
// handshake: each request names its revision in _meta and gets its answer. An
// older client starts with initialize, and is served as before.
package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"sync"
)

// ProtocolVersion is what the server answers when an older client asks for a
// revision it does not know.
const ProtocolVersion = "2025-06-18"

// ModernVersion is the revision served without a handshake.
const ModernVersion = "2026-07-28"

// ListTTL is how long a client may keep the tool list and the discover
// answer, in milliseconds. The list of a running server does not change.
const ListTTL = 3600000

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

// Error is a JSON-RPC error.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

const (
	errParse          = -32700
	errMethodNotFound = -32601
	errInvalidParams  = -32602
	// errUnsupportedVersion is the code the 2026-07-28 revision gives a
	// request for a revision the server does not serve.
	errUnsupportedVersion = -32022
)

// _meta keys of the 2026-07-28 revision.
const (
	metaVersion      = "io.modelcontextprotocol/protocolVersion"
	metaCapabilities = "io.modelcontextprotocol/clientCapabilities"
	metaServerInfo   = "io.modelcontextprotocol/serverInfo"
)

// Era reads which kind of client sent a request. modern is true when the
// request names its revision in _meta. A modern request with a revision the
// server does not serve, or with no client capabilities, gets err.
func Era(params json.RawMessage) (modern bool, err *Error) {
	var p struct {
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	_ = json.Unmarshal(params, &p)
	raw, named := p.Meta[metaVersion]
	if !named {
		return false, nil
	}
	var version string
	_ = json.Unmarshal(raw, &version)
	if version != ModernVersion {
		return true, &Error{Code: errUnsupportedVersion, Message: "Unsupported protocol version",
			Data: map[string]any{"supported": []string{ModernVersion, ProtocolVersion}, "requested": version}}
	}
	if _, has := p.Meta[metaCapabilities]; !has {
		return true, &Error{Code: errInvalidParams, Message: "the request has no " + metaCapabilities + " in _meta"}
	}
	return true, nil
}

// Complete adds to a result what the 2026-07-28 revision asks of every
// answer: that it is complete, and who answers. list is true for an answer a
// client may keep (the tool list, the discover answer).
func Complete(result map[string]any, name, version string, list bool) map[string]any {
	result["resultType"] = "complete"
	result["_meta"] = map[string]any{metaServerInfo: map[string]any{"name": name, "version": version}}
	if list {
		result["ttlMs"] = ListTTL
		result["cacheScope"] = "public"
	}
	return result
}

// Discover is the answer to server/discover, before Complete.
func Discover(instructions string) map[string]any {
	out := map[string]any{
		"supportedVersions": []string{ModernVersion, ProtocolVersion},
		"capabilities":      map[string]any{"tools": map[string]any{}},
	}
	if instructions != "" {
		out["instructions"] = instructions
	}
	return out
}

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
			send(response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &Error{Code: errParse, Message: "parse error"}})
			continue
		}
		if len(req.ID) == 0 {
			continue // a notification (notifications/initialized and the like): no reply
		}
		fail := func(code int, msg string) {
			send(response{JSONRPC: "2.0", ID: req.ID, Error: &Error{Code: code, Message: msg}})
		}
		modern, eraErr := Era(req.Params)
		if eraErr != nil {
			send(response{JSONRPC: "2.0", ID: req.ID, Error: eraErr})
			continue
		}
		// reply sends a result; list marks one a client may keep.
		reply := func(result map[string]any, list bool) {
			if modern {
				result = Complete(result, name, version, list)
			}
			send(response{JSONRPC: "2.0", ID: req.ID, Result: result})
		}
		switch {
		case req.Method == "server/discover" && modern:
			reply(Discover(""), true)
		case req.Method == "initialize" && !modern:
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
			}, false)
		case req.Method == "ping" && !modern: // the 2026-07-28 revision has no ping
			reply(map[string]any{}, false)
		case req.Method == "tools/list":
			list := make([]map[string]any, 0, len(tools))
			for _, t := range tools {
				list = append(list, map[string]any{"name": t.Name, "description": t.Description, "inputSchema": t.Schema})
			}
			reply(map[string]any{"tools": list}, true)
		case req.Method == "tools/call":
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
			reply(map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": isErr}, false)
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
