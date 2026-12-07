// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package client

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Spec names one server: an address for Streamable HTTP, or a program for
// stdio.
type Spec struct {
	// URL is an http or https address. Empty means stdio.
	URL string
	// Command is the program and its arguments, for stdio.
	Command []string
	// BearerEnv names the environment variable that holds a bearer token for
	// the HTTP server. Empty means no token.
	BearerEnv string
}

// Options tune a client. The zero value works.
type Options struct {
	// Name and Version identify this client to the server.
	Name, Version string
	// Stderr receives the standard error of a stdio server. Nil drops it.
	Stderr io.Writer
	// HTTPClient replaces the default HTTP client.
	HTTPClient *http.Client
	// ProbeWait is how long a stdio server may stay silent on the first
	// request before it counts as an older server. Zero means 3 s. An older
	// server is allowed not to answer a request it does not know, so only a
	// wait can tell.
	ProbeWait time.Duration
	// ExitGrace is how long a stdio server may take to leave after its input
	// closes. Zero means 2 s.
	ExitGrace time.Duration
}

func (o Options) probeWait() time.Duration {
	if o.ProbeWait > 0 {
		return o.ProbeWait
	}
	return 3 * time.Second
}

func (o Options) exitGrace() time.Duration {
	if o.ExitGrace > 0 {
		return o.ExitGrace
	}
	return 2 * time.Second
}

func (o Options) self() Implementation {
	im := Implementation{Name: o.Name, Version: o.Version}
	if im.Name == "" {
		im.Name = "keibidrop-mcpfs"
	}
	if im.Version == "" {
		im.Version = "dev"
	}
	return im
}

type transport interface {
	// roundTrip sends one message. For a request it returns the answer; for a
	// notification (no ID) it returns nil. name is the tool name or resource
	// address the HTTP transport copies into a header.
	roundTrip(ctx context.Context, req *rpcRequest, name string) (*rpcMessage, error)
	// setEra tells the transport which headers the revision in use needs.
	setEra(modern bool, version string)
	close() error
}

// Client speaks to one server.
type Client struct {
	t      transport
	opt    Options
	stdio  bool
	nextID atomic.Int64

	mu   sync.Mutex
	info ServerInfo
}

// Dial connects to the server of spec and finds out which revision it speaks.
func Dial(ctx context.Context, spec Spec, opt Options) (*Client, error) {
	var (
		t     transport
		err   error
		stdio bool
	)
	switch {
	case spec.URL != "":
		t, err = newHTTP(spec, opt)
	case len(spec.Command) > 0:
		stdio = true
		t, err = startStdio(spec, opt)
	default:
		err = errors.New("a server needs an address or a program")
	}
	if err != nil {
		return nil, err
	}
	return open(ctx, t, stdio, opt)
}

// DialStream speaks to a server over a byte stream with one message per line,
// the stdio framing. Closing the client closes w.
func DialStream(ctx context.Context, r io.Reader, w io.WriteCloser, opt Options) (*Client, error) {
	return open(ctx, newLineTransport(r, w, nil), true, opt)
}

func open(ctx context.Context, t transport, stdio bool, opt Options) (*Client, error) {
	c := &Client{t: t, opt: opt, stdio: stdio}
	if err := c.handshake(ctx); err != nil {
		_ = t.close()
		return nil, err
	}
	return c, nil
}

// Info is what the server said about itself.
func (c *Client) Info() ServerInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.info
}

// Close ends the session and, for stdio, the server program.
func (c *Client) Close() error {
	if h, ok := c.t.(*httpTransport); ok {
		ctx, cancel := context.WithTimeout(context.Background(), c.opt.exitGrace())
		h.endSession(ctx)
		cancel()
	}
	return c.t.close()
}

func (c *Client) setEra(modern bool, version string) {
	c.mu.Lock()
	c.info.Modern, c.info.Protocol = modern, version
	c.mu.Unlock()
	c.t.setEra(modern, version)
}

// do sends one request and returns its result.
func (c *Client) do(ctx context.Context, method, name string, params map[string]any) (json.RawMessage, error) {
	c.mu.Lock()
	modern, version := c.info.Modern, c.info.Protocol
	c.mu.Unlock()

	p := make(map[string]any, len(params)+1)
	maps.Copy(p, params)
	if modern {
		p["_meta"] = map[string]any{
			metaVersion:      version,
			metaClientInfo:   c.opt.self(),
			metaCapabilities: map[string]any{},
		}
	}
	id := c.nextID.Add(1)
	req := &rpcRequest{JSONRPC: "2.0", ID: &id, Method: method}
	if len(p) > 0 {
		req.Params = p
	}
	m, err := c.t.roundTrip(ctx, req, name)
	if err != nil {
		return nil, err
	}
	if m.Error != nil {
		return nil, m.Error
	}
	var head struct {
		ResultType string `json:"resultType"`
	}
	_ = json.Unmarshal(m.Result, &head)
	if head.ResultType == "input_required" {
		return nil, ErrInputRequired
	}
	return m.Result, nil
}

func (c *Client) call(ctx context.Context, method, name string, params map[string]any, out any) error {
	raw, err := c.do(ctx, method, name, params)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s: the server's answer does not parse: %w", method, err)
	}
	return nil
}

type capabilities map[string]json.RawMessage

func (caps capabilities) has(name string) bool { return len(caps[name]) > 0 }

func (caps capabilities) skills() bool {
	var ext map[string]json.RawMessage
	_ = json.Unmarshal(caps["extensions"], &ext)
	return len(ext[skillsExtension]) > 0
}

// handshake finds the server's revision: it asks server/discover first, as
// the 2026-07-28 revision tells a client of both kinds to do, and uses the
// initialize handshake when the server shows that it is older.
func (c *Client) handshake(ctx context.Context) error {
	c.setEra(true, Modern)
	pctx, cancel := ctx, context.CancelFunc(func() {})
	if c.stdio {
		pctx, cancel = context.WithTimeout(ctx, c.opt.probeWait())
	}
	var d struct {
		SupportedVersions []string                   `json:"supportedVersions"`
		Capabilities      capabilities               `json:"capabilities"`
		Instructions      string                     `json:"instructions"`
		Meta              map[string]json.RawMessage `json:"_meta"`
	}
	err := c.call(pctx, "server/discover", "", nil, &d)
	cancel()

	var rerr *RPCError
	switch {
	case err == nil && slices.Contains(d.SupportedVersions, Modern):
		var self Implementation
		_ = json.Unmarshal(d.Meta[metaServerInfo], &self)
		c.mu.Lock()
		c.info = ServerInfo{
			Name: self.Name, Version: self.Version,
			Instructions: d.Instructions, Protocol: Modern, Modern: true,
			Tools: d.Capabilities.has("tools"), Resources: d.Capabilities.has("resources"),
			Skills: d.Capabilities.skills(),
		}
		c.mu.Unlock()
		return nil
	case err == nil:
		// It answers discover without our revision: the handshake is left.
		return c.initialize(ctx, d.SupportedVersions)
	case errors.As(err, &rerr) && rerr.Code == codeUnsupportedVersion:
		return c.initialize(ctx, rerr.supported())
	case errors.As(err, &rerr) && rerr.modern():
		return fmt.Errorf("server/discover: %w", err)
	case ctx.Err() != nil:
		return ctx.Err()
	default:
		return c.initialize(ctx, nil) // an older server
	}
}

// initialize runs the handshake of the older revisions. offered, when the
// server named its revisions, must hold one this client speaks.
func (c *Client) initialize(ctx context.Context, offered []string) error {
	if offered != nil && !slices.ContainsFunc(offered, func(v string) bool { return slices.Contains(legacyKnown, v) }) {
		return fmt.Errorf("the server speaks %s; this client speaks %s and %s",
			strings.Join(offered, ", "), Modern, strings.Join(legacyKnown, ", "))
	}
	c.setEra(false, "")
	var r struct {
		ProtocolVersion string         `json:"protocolVersion"`
		Capabilities    capabilities   `json:"capabilities"`
		ServerInfo      Implementation `json:"serverInfo"`
		Instructions    string         `json:"instructions"`
	}
	err := c.call(ctx, "initialize", "", map[string]any{
		"protocolVersion": legacyAsk,
		"capabilities":    map[string]any{},
		"clientInfo":      c.opt.self(),
	}, &r)
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	if !slices.Contains(legacyKnown, r.ProtocolVersion) {
		return fmt.Errorf("the server answered protocol %q, which this client does not speak", r.ProtocolVersion)
	}
	c.setEra(false, r.ProtocolVersion)
	c.mu.Lock()
	c.info = ServerInfo{
		Name: r.ServerInfo.Name, Version: r.ServerInfo.Version, Instructions: r.Instructions,
		Protocol: r.ProtocolVersion,
		Tools:    r.Capabilities.has("tools"), Resources: r.Capabilities.has("resources"),
		Skills: r.Capabilities.skills(),
	}
	c.mu.Unlock()
	_, err = c.t.roundTrip(ctx, &rpcRequest{JSONRPC: "2.0", Method: "notifications/initialized"}, "")
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	return nil
}

// ErrTooMany is returned by a list call when the server offers more entries
// than the caller allows.
var ErrTooMany = errors.New("the server lists more entries than the limit")

// maxPages bounds a list whose server never ends it.
const maxPages = 100000

// pages reads every page of a list. each gets the raw page.
func (c *Client) pages(ctx context.Context, method string, each func(raw json.RawMessage) error) error {
	cursor := ""
	for range maxPages {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.do(ctx, method, "", params)
		if err != nil {
			return err
		}
		if err := each(raw); err != nil {
			return err
		}
		var next struct {
			NextCursor string `json:"nextCursor"`
		}
		_ = json.Unmarshal(raw, &next)
		if next.NextCursor == "" {
			return nil
		}
		if next.NextCursor == cursor {
			return fmt.Errorf("%s: the server repeats its cursor", method)
		}
		cursor = next.NextCursor
	}
	return fmt.Errorf("%s: %w", method, ErrTooMany)
}

// ListTools returns the server's tools, at most limit of them.
func (c *Client) ListTools(ctx context.Context, limit int) ([]Tool, error) {
	var all []Tool
	err := c.pages(ctx, "tools/list", func(raw json.RawMessage) error {
		var page struct {
			Tools []Tool `json:"tools"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return fmt.Errorf("tools/list: %w", err)
		}
		all = append(all, page.Tools...)
		if len(all) > limit {
			return fmt.Errorf("tools/list: %w (%d)", ErrTooMany, limit)
		}
		return nil
	})
	return all, err
}

// CallTool runs one tool. args is a JSON object; empty means {}.
func (c *Client) CallTool(ctx context.Context, name string, args json.RawMessage) (*ToolResult, error) {
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	var r ToolResult
	if err := c.call(ctx, "tools/call", name, map[string]any{"name": name, "arguments": args}, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// ListResources returns the server's listed resources, at most limit.
func (c *Client) ListResources(ctx context.Context, limit int) ([]Resource, error) {
	var all []Resource
	err := c.pages(ctx, "resources/list", func(raw json.RawMessage) error {
		var page struct {
			Resources []Resource `json:"resources"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return fmt.Errorf("resources/list: %w", err)
		}
		all = append(all, page.Resources...)
		if len(all) > limit {
			return fmt.Errorf("resources/list: %w (%d)", ErrTooMany, limit)
		}
		return nil
	})
	return all, err
}

// ReadResource reads one resource. A server may answer with several parts.
func (c *Client) ReadResource(ctx context.Context, uri string) ([]Content, error) {
	var r struct {
		Contents []struct {
			URI      string  `json:"uri"`
			MimeType string  `json:"mimeType"`
			Text     *string `json:"text"`
			Blob     *string `json:"blob"`
		} `json:"contents"`
	}
	if err := c.call(ctx, "resources/read", uri, map[string]any{"uri": uri}, &r); err != nil {
		return nil, err
	}
	out := make([]Content, 0, len(r.Contents))
	for _, p := range r.Contents {
		part := Content{URI: p.URI, MimeType: p.MimeType}
		switch {
		case p.Blob != nil:
			b, err := base64.StdEncoding.DecodeString(*p.Blob)
			if err != nil {
				return nil, fmt.Errorf("resources/read %s: the blob is not base64: %w", uri, err)
			}
			part.Blob, part.IsBlob = b, true
		case p.Text != nil:
			part.Text = *p.Text
		}
		out = append(out, part)
	}
	return out, nil
}

// ListSkills returns the skills a server of the Skills extension publishes,
// at most limit.
func (c *Client) ListSkills(ctx context.Context, limit int) ([]Skill, error) {
	var all []Skill
	err := c.pages(ctx, "skills/list", func(raw json.RawMessage) error {
		var page struct {
			Skills []struct {
				URI         string          `json:"uri"`
				Frontmatter json.RawMessage `json:"frontmatter"`
				Resources   json.RawMessage `json:"resources"`
			} `json:"skills"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return fmt.Errorf("skills/list: %w", err)
		}
		for _, s := range page.Skills {
			var fm struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			}
			_ = json.Unmarshal(s.Frontmatter, &fm)
			sk := Skill{URI: s.URI, Name: fm.Name, Description: fm.Description, Frontmatter: s.Frontmatter}
			var word string
			switch {
			case json.Unmarshal(s.Resources, &word) == nil && word == "dynamic":
				sk.Dynamic = true
			case json.Unmarshal(s.Resources, &sk.Files) == nil && sk.Files != nil:
			default:
				// The extension says: an entry with neither form must not load.
				continue
			}
			all = append(all, sk)
		}
		if len(all) > limit {
			return fmt.Errorf("skills/list: %w (%d)", ErrTooMany, limit)
		}
		return nil
	})
	return all, err
}
