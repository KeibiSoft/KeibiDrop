// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// Package mcptest is an MCP server for tests. It checks what a real server
// checks (the per-request metadata, the HTTP headers, the handshake order),
// so a client that passes against it sends well-formed requests.
package mcptest

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// The revisions the fixture can speak.
const (
	Modern = "2026-07-28"
	Legacy = "2025-06-18"
)

// Resource is one resource of the fixture: Text, or Blob when Blob is set.
// Parts, when set, answers a read with several parts.
type Resource struct {
	URI      string
	Name     string
	MimeType string
	Text     string
	Blob     []byte
	Parts    []Resource
	Hidden   bool // readable, not listed
}

// SkillFile is one file of a fixture skill. Wrong makes the published digest
// differ from the bytes.
type SkillFile struct {
	URI   string
	Text  string
	Wrong bool
}

// Skill is one fixture skill; its first file is its SKILL.md.
type Skill struct {
	Name, Description string
	Files             []SkillFile
	Dynamic           bool
}

// Tool is one fixture tool. Run gets the arguments and returns the result
// object of tools/call.
type Tool struct {
	Name, Description string
	Schema            string // JSON; empty means an object with no properties
	Run               func(args json.RawMessage) map[string]any
}

// Server is the fixture. The zero value speaks both eras and has no entries.
type Server struct {
	// NoModern makes the server an older one: it knows no server/discover and
	// wants initialize first. NoLegacy makes it refuse initialize.
	NoModern, NoLegacy bool
	// Silent makes an older server say nothing to a method it does not know,
	// as the older revisions allow.
	Silent bool
	// Events makes the HTTP answers server-sent events.
	Events bool
	// PageSize is how many entries a list page holds. Zero means all.
	PageSize int
	// Version replaces the revision the server speaks without a handshake.
	// Empty means Modern.
	Version string

	Tools     []Tool
	Resources []Resource
	Skills    []Skill

	mu          sync.Mutex
	initialized bool
	calls       map[string]int
	seen        []string // the methods received, in order
}

// Calls is how often the named tool ran.
func (s *Server) Calls(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[name]
}

// Seen is the list of methods the server received.
func (s *Server) Seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.seen...)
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
	Data    any    `json:"data,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func fail(code int, format string, a ...any) *rpcError {
	return &rpcError{Code: code, Message: fmt.Sprintf(format, a...)}
}

// meta reads the per-request metadata of the 2026-07-28 revision.
func meta(params json.RawMessage) (version string, hasCaps, present bool) {
	var p struct {
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	_ = json.Unmarshal(params, &p)
	v, present := p.Meta["io.modelcontextprotocol/protocolVersion"]
	_ = json.Unmarshal(v, &version)
	_, hasCaps = p.Meta["io.modelcontextprotocol/clientCapabilities"]
	return version, hasCaps, present
}

// note records that a request with this method arrived. The transports call
// it in arrival order, before the request is answered.
func (s *Server) note(method string) {
	s.mu.Lock()
	s.seen = append(s.seen, method)
	s.mu.Unlock()
}

// handle answers one request. It returns nil for a notification and for a
// method a silent older server ignores.
func (s *Server) handle(req request) *response {
	s.mu.Lock()
	if s.calls == nil {
		s.calls = map[string]int{}
	}
	initialized := s.initialized
	s.mu.Unlock()
	if len(req.ID) == 0 {
		return nil
	}
	out := &response{JSONRPC: "2.0", ID: req.ID}
	version, hasCaps, modernShape := meta(req.Params)

	if req.Method == "initialize" {
		if s.NoLegacy {
			out.Error = fail(-32601, "method not found: initialize; this server speaks %s", s.revision())
			return out
		}
		s.mu.Lock()
		s.initialized = true
		s.mu.Unlock()
		caps := map[string]any{"tools": map[string]any{}, "resources": map[string]any{}}
		out.Result = map[string]any{
			"protocolVersion": Legacy, "capabilities": caps,
			"serverInfo":   map[string]any{"name": "fixture", "version": "1"},
			"instructions": "A server for tests.",
		}
		return out
	}

	modern := modernShape && !s.NoModern
	switch {
	case modern:
		if version != s.revision() {
			out.Error = &rpcError{Code: -32022, Message: "Unsupported protocol version",
				Data: map[string]any{"supported": s.versions(), "requested": version}}
			return out
		}
		if !hasCaps {
			out.Error = fail(-32602, "the request has no client capabilities in _meta")
			return out
		}
	case s.NoLegacy:
		out.Error = fail(-32602, "the request has no protocol version in _meta")
		return out
	case !initialized:
		if s.Silent {
			return nil
		}
		out.Error = fail(-32601, "method not found: %s", req.Method)
		return out
	}

	result, rerr := s.method(req, modern)
	if rerr != nil {
		out.Error = rerr
		return out
	}
	if modern {
		if _, set := result["resultType"]; !set {
			result["resultType"] = "complete"
		}
		result["_meta"] = map[string]any{"io.modelcontextprotocol/serverInfo": map[string]any{"name": "fixture", "version": "1"}}
	}
	out.Result = result
	return out
}

// revision is the revision the server speaks without a handshake.
func (s *Server) revision() string {
	if s.Version != "" {
		return s.Version
	}
	return Modern
}

func (s *Server) versions() []string {
	var v []string
	if !s.NoModern {
		v = append(v, s.revision())
	}
	if !s.NoLegacy {
		v = append(v, Legacy)
	}
	return v
}

// page cuts one page of n entries out of all, by the cursor in params.
func (s *Server) page(params json.RawMessage, n int) (from, to int, next string, rerr *rpcError) {
	var p struct {
		Cursor string `json:"cursor"`
	}
	_ = json.Unmarshal(params, &p)
	if p.Cursor != "" {
		var err error
		if from, err = strconv.Atoi(p.Cursor); err != nil || from < 0 || from > n {
			return 0, 0, "", fail(-32602, "bad cursor %q", p.Cursor)
		}
	}
	to = n
	if s.PageSize > 0 && from+s.PageSize < n {
		to = from + s.PageSize
		next = strconv.Itoa(to)
	}
	return from, to, next, nil
}

func digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (s *Server) method(req request, modern bool) (map[string]any, *rpcError) {
	switch req.Method {
	case "server/discover":
		if !modern {
			return nil, fail(-32601, "method not found: server/discover")
		}
		caps := map[string]any{"tools": map[string]any{}, "resources": map[string]any{}}
		if len(s.Skills) > 0 {
			caps["extensions"] = map[string]any{"io.modelcontextprotocol/skills": map[string]any{}}
		}
		return map[string]any{"supportedVersions": s.versions(), "capabilities": caps,
			"instructions": "A server for tests.", "ttlMs": 1000, "cacheScope": "private"}, nil

	case "ping":
		if modern {
			return nil, fail(-32601, "method not found: ping")
		}
		return map[string]any{}, nil

	case "tools/list":
		from, to, next, rerr := s.page(req.Params, len(s.Tools))
		if rerr != nil {
			return nil, rerr
		}
		list := []map[string]any{}
		for _, t := range s.Tools[from:to] {
			schema := json.RawMessage(`{"type":"object","properties":{}}`)
			if t.Schema != "" {
				schema = json.RawMessage(t.Schema)
			}
			list = append(list, map[string]any{"name": t.Name, "description": t.Description, "inputSchema": schema})
		}
		out := map[string]any{"tools": list}
		if next != "" {
			out["nextCursor"] = next
		}
		return out, nil

	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		_ = json.Unmarshal(req.Params, &p)
		for _, t := range s.Tools {
			if t.Name == p.Name {
				s.mu.Lock()
				s.calls[p.Name]++
				s.mu.Unlock()
				return t.Run(p.Arguments), nil
			}
		}
		return nil, fail(-32602, "unknown tool: %s", p.Name)

	case "resources/list":
		var listed []Resource
		for _, r := range s.Resources {
			if !r.Hidden {
				listed = append(listed, r)
			}
		}
		from, to, next, rerr := s.page(req.Params, len(listed))
		if rerr != nil {
			return nil, rerr
		}
		list := []map[string]any{}
		for _, r := range listed[from:to] {
			list = append(list, map[string]any{"uri": r.URI, "name": r.Name, "mimeType": r.MimeType})
		}
		out := map[string]any{"resources": list}
		if next != "" {
			out["nextCursor"] = next
		}
		return out, nil

	case "resources/read":
		var p struct {
			URI string `json:"uri"`
		}
		_ = json.Unmarshal(req.Params, &p)
		part := func(r Resource) map[string]any {
			m := map[string]any{"uri": r.URI, "mimeType": r.MimeType}
			if r.Blob != nil {
				m["blob"] = base64.StdEncoding.EncodeToString(r.Blob)
			} else {
				m["text"] = r.Text
			}
			return m
		}
		for _, r := range s.Resources {
			if r.URI != p.URI {
				continue
			}
			if len(r.Parts) > 0 {
				parts := []map[string]any{}
				for _, sub := range r.Parts {
					parts = append(parts, part(sub))
				}
				return map[string]any{"contents": parts}, nil
			}
			return map[string]any{"contents": []map[string]any{part(r)}}, nil
		}
		for _, sk := range s.Skills {
			for _, f := range sk.Files {
				if f.URI == p.URI {
					return map[string]any{"contents": []map[string]any{{"uri": f.URI, "mimeType": "text/markdown", "text": f.Text}}}, nil
				}
			}
		}
		return nil, fail(-32602, "resource not found: %s", p.URI)

	case "skills/list":
		if len(s.Skills) == 0 {
			return nil, fail(-32601, "method not found: skills/list")
		}
		list := []map[string]any{}
		for _, sk := range s.Skills {
			entry := map[string]any{
				"uri":         sk.Files[0].URI,
				"frontmatter": map[string]any{"name": sk.Name, "description": sk.Description},
			}
			if sk.Dynamic {
				entry["resources"] = "dynamic"
			} else {
				files := []map[string]any{}
				for _, f := range sk.Files {
					d := digest(f.Text)
					if f.Wrong {
						d = digest(f.Text + "tampered")
					}
					files = append(files, map[string]any{"uri": f.URI, "digest": d, "size": len(f.Text)})
				}
				entry["resources"] = files
			}
			list = append(list, entry)
		}
		return map[string]any{"skills": list}, nil
	}
	return nil, fail(-32601, "method not found: %s", req.Method)
}

// ServeLines answers the requests on r, one JSON message per line, until r
// ends: the stdio framing.
func (s *Server) ServeLines(r io.Reader, w io.Writer) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 32<<20)
	var wmu sync.Mutex
	var running sync.WaitGroup
	for sc.Scan() {
		var req request
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		s.note(req.Method)
		// Each request on its own: a tool that waits does not hold the rest.
		running.Add(1)
		go func() {
			defer running.Done()
			if resp := s.handle(req); resp != nil {
				b, _ := json.Marshal(resp)
				wmu.Lock()
				_, _ = w.Write(append(b, '\n'))
				wmu.Unlock()
			}
		}()
	}
	_ = sc.Err() // the input ended, cleanly or not: the server stops either way
	running.Wait()
}

// headerName decodes an Mcp-Name header value.
func headerName(v string) string {
	if strings.HasPrefix(v, "=?base64?") && strings.HasSuffix(v, "?=") {
		b, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(strings.TrimPrefix(v, "=?base64?"), "?="))
		if err == nil {
			return string(b)
		}
	}
	return v
}

// ServeHTTP is the Streamable HTTP endpoint. It checks the headers of the
// 2026-07-28 revision against the body, as that revision requires.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	var req request
	if json.Unmarshal(body, &req) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	reject := func(status int, e *rpcError) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		b, _ := json.Marshal(response{JSONRPC: "2.0", ID: req.ID, Error: e})
		_, _ = w.Write(b)
	}
	if !strings.Contains(r.Header.Get("Accept"), "application/json") || !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		reject(http.StatusBadRequest, fail(-32600, "the Accept header must list application/json and text/event-stream"))
		return
	}
	version, _, modernShape := meta(req.Params)
	if modernShape && !s.NoModern {
		var p struct {
			Name string `json:"name"`
			URI  string `json:"uri"`
		}
		_ = json.Unmarshal(req.Params, &p)
		want := p.Name + p.URI
		switch {
		case r.Header.Get("MCP-Protocol-Version") != version:
			reject(http.StatusBadRequest, fail(-32020, "Header mismatch: MCP-Protocol-Version"))
			return
		case r.Header.Get("Mcp-Method") != req.Method:
			reject(http.StatusBadRequest, fail(-32020, "Header mismatch: Mcp-Method"))
			return
		case (req.Method == "tools/call" || req.Method == "resources/read") && headerName(r.Header.Get("Mcp-Name")) != want:
			reject(http.StatusBadRequest, fail(-32020, "Header mismatch: Mcp-Name"))
			return
		}
	} else if s.NoModern && req.Method != "initialize" && r.Header.Get("Mcp-Session-Id") != "session-1" {
		// An older server: no session, no service.
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "Bad Request: no valid session ID provided")
		return
	}

	s.note(req.Method)
	resp := s.handle(req)
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if req.Method == "initialize" && resp.Error == nil {
		w.Header().Set("Mcp-Session-Id", "session-1")
	}
	status := http.StatusOK
	if resp.Error != nil {
		switch resp.Error.Code {
		case -32601:
			status = http.StatusNotFound
		case -32022, -32021, -32020, -32602:
			status = http.StatusBadRequest
		}
	}
	b, _ := json.Marshal(resp)
	if s.Events && resp.Error == nil {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(status)
		// A notification first, as a server may send one before the answer.
		_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\n\n")
		_, _ = io.WriteString(w, "event: message\ndata: "+string(b)+"\n\n")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// Echo is a tool that answers with its arguments as structured content.
func Echo(name string, schema string) Tool {
	return Tool{Name: name, Description: "Return the arguments.", Schema: schema,
		Run: func(args json.RawMessage) map[string]any {
			return map[string]any{
				"content":           []map[string]any{{"type": "text", "text": string(args)}},
				"structuredContent": args,
			}
		}}
}

// Text is a tool that answers with one text block.
func Text(name, text string) Tool {
	return Tool{Name: name, Description: "Say " + text + ".",
		Run: func(json.RawMessage) map[string]any {
			return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}}
		}}
}

// Failing is a tool whose answer says it failed.
func Failing(name string) Tool {
	return Tool{Name: name, Description: "Fail.",
		Run: func(json.RawMessage) map[string]any {
			return map[string]any{"content": []map[string]any{{"type": "text", "text": "it failed"}}, "isError": true}
		}}
}

// Names returns the names of tools, sorted.
func Names(tools []Tool) []string {
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		out = append(out, t.Name)
	}
	sort.Strings(out)
	return out
}
