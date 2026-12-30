// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
)

// httpTransport is the Streamable HTTP transport: one POST per message, the
// answer as one JSON body or as a stream of server-sent events.
type httpTransport struct {
	url    string
	hc     *http.Client
	bearer string

	mu      sync.Mutex
	modern  bool   // send the Mcp-Method and Mcp-Name headers
	version string // the MCP-Protocol-Version header; empty until a handshake names one
	session string // the session an older server opened at initialize
}

// newHTTP checks the address and reads the bearer token from the environment.
// A token never goes out over plain http, except to this machine.
func newHTTP(spec Spec, opt Options) (*httpTransport, error) {
	u, err := url.Parse(spec.URL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("%q is not an http or https address", spec.URL)
	}
	t := &httpTransport{url: spec.URL}
	hc := http.Client{}
	if opt.HTTPClient != nil {
		hc = *opt.HTTPClient
	}
	follow := hc.CheckRedirect
	hc.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// The token left over https, or to this machine. A redirect must not
		// move it onto plain http.
		if t.bearer != "" && req.URL.Scheme != "https" && !loopbackHost(req.URL.Hostname()) {
			return fmt.Errorf("refusing a redirect that would send the token over plain http to %s", req.URL.Host)
		}
		if follow != nil {
			return follow(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	t.hc = &hc
	if spec.BearerEnv != "" {
		t.bearer = strings.TrimSpace(os.Getenv(spec.BearerEnv))
		if t.bearer == "" {
			return nil, fmt.Errorf("the environment variable %s holds no token", spec.BearerEnv)
		}
		if u.Scheme == "http" && !loopbackHost(u.Hostname()) {
			return nil, fmt.Errorf("refusing to send a token over plain http to %s: use https", u.Host)
		}
	}
	return t, nil
}

func loopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func (t *httpTransport) setEra(modern bool, version string) {
	t.mu.Lock()
	t.modern, t.version = modern, version
	if modern {
		t.session = "" // the 2026-07-28 revision has no sessions
	}
	t.mu.Unlock()
}

// headerValue writes a tool name or a resource address as an HTTP header
// value: as it is when it is plain visible ASCII, else in the base64 form the
// 2026-07-28 revision defines.
func headerValue(s string) string {
	plain := s != "" && s == strings.TrimSpace(s) &&
		(!strings.HasPrefix(s, "=?base64?") || !strings.HasSuffix(s, "?="))
	for i := 0; plain && i < len(s); i++ {
		if c := s[i]; c != ' ' && c != '\t' && (c < 0x21 || c > 0x7e) {
			plain = false
		}
	}
	if plain {
		return s
	}
	return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(s)) + "?="
}

func (t *httpTransport) roundTrip(ctx context.Context, req *rpcRequest, name string) (*rpcMessage, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	modern, version, session := t.modern, t.version, t.session
	t.mu.Unlock()

	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", "application/json, text/event-stream")
	if version != "" {
		hreq.Header.Set("MCP-Protocol-Version", version)
	}
	if modern {
		hreq.Header.Set("Mcp-Method", req.Method)
		if name != "" {
			hreq.Header.Set("Mcp-Name", headerValue(name))
		}
	}
	if session != "" {
		hreq.Header.Set("Mcp-Session-Id", session)
	}
	if t.bearer != "" {
		hreq.Header.Set("Authorization", "Bearer "+t.bearer)
	}

	resp, err := t.hc.Do(hreq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if s := resp.Header.Get("Mcp-Session-Id"); s != "" && !modern {
		t.mu.Lock()
		t.session = s
		t.mu.Unlock()
	}

	ok := resp.StatusCode >= 200 && resp.StatusCode < 300
	if req.ID == nil { // a notification: 202 and no body
		if ok {
			return nil, nil
		}
		return nil, httpError(resp)
	}
	if kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); kind == "text/event-stream" {
		if !ok {
			return nil, httpError(resp)
		}
		return readEvents(resp.Body, *req.ID)
	}
	raw, err := readCapped(resp.Body)
	if err != nil {
		return nil, err
	}
	var m rpcMessage
	if json.Unmarshal(raw, &m) == nil && (m.Result != nil || m.Error != nil) {
		// A JSON-RPC answer, also under a 4xx status: the error code says
		// which kind of server this is.
		return &m, nil
	}
	return nil, &HTTPError{Status: resp.StatusCode, Body: short(raw)}
}

// endSession tells an older server that its session is over. Best effort.
func (t *httpTransport) endSession(ctx context.Context) {
	t.mu.Lock()
	session, version := t.session, t.version
	t.session = ""
	t.mu.Unlock()
	if session == "" {
		return
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodDelete, t.url, nil)
	if err != nil {
		return
	}
	hreq.Header.Set("Mcp-Session-Id", session)
	if version != "" {
		hreq.Header.Set("MCP-Protocol-Version", version)
	}
	if t.bearer != "" {
		hreq.Header.Set("Authorization", "Bearer "+t.bearer)
	}
	if resp, err := t.hc.Do(hreq); err == nil {
		_ = resp.Body.Close()
	}
}

func (t *httpTransport) close() error {
	t.hc.CloseIdleConnections()
	return nil
}

func httpError(resp *http.Response) error {
	raw, _ := readCapped(io.LimitReader(resp.Body, 4<<10))
	return &HTTPError{Status: resp.StatusCode, Body: short(raw)}
}

func short(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}

var errTooLarge = fmt.Errorf("the server sent a message over %d MiB", MaxMessage>>20)

func readCapped(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, MaxMessage+1))
	if err != nil {
		return nil, err
	}
	if len(b) > MaxMessage {
		return nil, errTooLarge
	}
	return b, nil
}

// readEvents reads server-sent events until the answer to request id comes.
// Other messages on the stream (progress, log lines, a server's own requests)
// are passed over: this client declares no capability a server could use.
func readEvents(r io.Reader, id int64) (*rpcMessage, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	var data []byte
	flush := func() *rpcMessage {
		defer func() { data = data[:0] }()
		if len(data) == 0 {
			return nil
		}
		var m rpcMessage
		if json.Unmarshal(data, &m) != nil || !m.isAnswer() {
			return nil
		}
		// An error with a null id answers the request of this stream too.
		if m.answersID(id) || (m.Error != nil && string(m.ID) == "null") {
			return &m
		}
		return nil
	}
	for {
		line, err := readLine(br)
		if err != nil {
			if m := flush(); m != nil {
				return m, nil
			}
			if errors.Is(err, io.EOF) {
				return nil, errors.New("the server closed the stream before it answered")
			}
			return nil, err
		}
		if len(line) == 0 { // a blank line ends one event
			if m := flush(); m != nil {
				return m, nil
			}
			continue
		}
		if v, found := bytes.CutPrefix(line, []byte("data:")); found {
			v = bytes.TrimPrefix(v, []byte(" "))
			if len(data)+len(v)+1 > MaxMessage {
				return nil, errTooLarge
			}
			if len(data) > 0 {
				data = append(data, '\n')
			}
			data = append(data, v...)
		}
		// event:, id:, retry: and comment lines carry nothing this client needs.
	}
}

// readLine returns the next line without its line end. A line over
// MaxMessage is an error.
func readLine(br *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		part, err := br.ReadSlice('\n')
		line = append(line, part...)
		if len(line) > MaxMessage+2 {
			return nil, errTooLarge
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			if len(line) > 0 && errors.Is(err, io.EOF) {
				return bytes.TrimRight(line, "\r\n"), nil
			}
			return nil, err
		}
		return bytes.TrimRight(line, "\r\n"), nil
	}
}
