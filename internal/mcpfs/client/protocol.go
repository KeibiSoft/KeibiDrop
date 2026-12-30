// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// Package client is a Model Context Protocol client on the standard library:
// stdio and Streamable HTTP, for servers of revision 2026-07-28 (each request
// carries its protocol version) and for older servers that start with the
// initialize handshake.
package client

import (
	"encoding/json"
	"fmt"
)

// Modern is the protocol revision this client asks for first: no handshake,
// every request names its version in _meta.
const Modern = "2026-07-28"

// legacyAsk is the handshake revision this client asks an older server for.
const legacyAsk = "2025-06-18"

// legacyKnown are the handshake revisions this client can speak. The tool and
// resource calls it uses have the same shape in all of them.
var legacyKnown = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

// MaxMessage is the largest JSON-RPC message this client reads: one stdio
// line, one HTTP body or one server-sent event.
const MaxMessage = 16 << 20

// Error codes of the 2026-07-28 revision. A server that answers with one of
// them is a modern server, whatever else is wrong with the request.
const (
	codeHeaderMismatch     = -32020
	codeMissingCapability  = -32021
	codeUnsupportedVersion = -32022
)

// _meta keys of the 2026-07-28 revision.
const (
	metaVersion      = "io.modelcontextprotocol/protocolVersion"
	metaClientInfo   = "io.modelcontextprotocol/clientInfo"
	metaCapabilities = "io.modelcontextprotocol/clientCapabilities"
	metaServerInfo   = "io.modelcontextprotocol/serverInfo"
)

// skillsExtension is the identifier of the Skills extension.
const skillsExtension = "io.modelcontextprotocol/skills"

type rpcRequest struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      *int64         `json:"id,omitempty"`
	Method  string         `json:"method"`
	Params  map[string]any `json:"params,omitempty"`
}

// rpcMessage is anything a server sends: an answer (ID with Result or Error),
// a notification (Method, no ID) or a request of its own (Method and ID).
type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// isAnswer reports whether m answers a request.
func (m *rpcMessage) isAnswer() bool {
	return m.Method == "" && len(m.ID) > 0 && (m.Result != nil || m.Error != nil)
}

// answersID reports whether m is the answer to request id.
func (m *rpcMessage) answersID(id int64) bool {
	if !m.isAnswer() {
		return false
	}
	var got int64
	return json.Unmarshal(m.ID, &got) == nil && got == id
}

// RPCError is a JSON-RPC error from the server.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("the server answered error %d: %s", e.Code, e.Message)
}

// modern reports whether only a 2026-07-28 server sends this error.
func (e *RPCError) modern() bool {
	switch e.Code {
	case codeHeaderMismatch, codeMissingCapability, codeUnsupportedVersion:
		return true
	}
	return false
}

// supported is the version list of an unsupported-version error.
func (e *RPCError) supported() []string {
	var d struct {
		Supported []string `json:"supported"`
	}
	_ = json.Unmarshal(e.Data, &d)
	return d.Supported
}

// HTTPError is an HTTP answer that carries no JSON-RPC message.
type HTTPError struct {
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("the server answered HTTP %d", e.Status)
	}
	return fmt.Sprintf("the server answered HTTP %d: %s", e.Status, e.Body)
}

// ErrInputRequired is returned when a server asks the client for more input
// in the middle of a call. A folder of files has no place to ask a person.
var ErrInputRequired = fmt.Errorf("the server asks for more input during this call; that is not supported")

// Implementation names a client or a server.
type Implementation struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ServerInfo is what a server says about itself.
type ServerInfo struct {
	Name         string
	Version      string
	Instructions string
	// Protocol is the revision in use; Modern reports whether it is one
	// without the handshake.
	Protocol string
	Modern   bool
	// Tools, Resources and Skills say which lists the server offers.
	Tools, Resources, Skills bool
}

// Tool is one tool of a server.
type Tool struct {
	Name         string          `json:"name"`
	Title        string          `json:"title,omitempty"`
	Description  string          `json:"description,omitempty"`
	InputSchema  json.RawMessage `json:"inputSchema,omitempty"`
	OutputSchema json.RawMessage `json:"outputSchema,omitempty"`
}

// ToolResult is the answer of a tool call. Structured is nil when the server
// sent no structuredContent, and the JSON text "null" when it sent null.
type ToolResult struct {
	Content    json.RawMessage `json:"content,omitempty"`
	Structured json.RawMessage `json:"structuredContent,omitempty"`
	IsError    bool            `json:"isError,omitempty"`
}

// Resource is one listed resource.
type Resource struct {
	URI         string `json:"uri"`
	Name        string `json:"name,omitempty"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
	Size        *int64 `json:"size,omitempty"`
}

// Content is one part of a read resource: Text, or Blob (decoded bytes).
type Content struct {
	URI      string
	MimeType string
	Text     string
	Blob     []byte
	IsBlob   bool
}

// Bytes is the content as bytes, whichever form it came in.
func (c Content) Bytes() []byte {
	if c.IsBlob {
		return c.Blob
	}
	return []byte(c.Text)
}

// SkillFile is one file of a skill, with the digest and size the server
// publishes for it.
type SkillFile struct {
	URI    string `json:"uri"`
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

// Skill is one skill entry of the Skills extension. Dynamic is true when the
// server publishes no file list for it.
type Skill struct {
	URI         string
	Name        string
	Description string
	Frontmatter json.RawMessage
	Files       []SkillFile
	Dynamic     bool
}
