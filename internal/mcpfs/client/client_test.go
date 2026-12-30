// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/fp"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/client"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/mcptest"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
)

// probe is the wait a test gives a silent older server before the handshake.
const probe = 50 * time.Millisecond

func fixture() *mcptest.Server {
	return &mcptest.Server{
		PageSize: 2,
		Tools: []mcptest.Tool{
			mcptest.Echo("echo", `{"type":"object","properties":{"x":{"type":"string"}}}`),
			mcptest.Text("hello", "hello\nworld\n"),
			mcptest.Failing("fail"),
			mcptest.Echo("größe", ""), // a name no HTTP header carries as it is
			mcptest.Echo("zz-last", ""),
		},
		Resources: []mcptest.Resource{
			{URI: "foo://a/b/c", Name: "c", MimeType: "text/plain", Text: "abc"},
			{URI: "foo://a/bin", Name: "bin", MimeType: "application/octet-stream", Blob: []byte{0, 1, 2, 255}},
			{URI: "foo://a/multi", Name: "multi", Parts: []mcptest.Resource{
				{URI: "foo://a/multi#1", Text: "one"}, {URI: "foo://a/multi#2", Blob: []byte("two")},
			}},
		},
	}
}

// overLines connects a client to fx over two pipes, the stdio framing.
func overLines(t *testing.T, fx *mcptest.Server) (*client.Client, error) {
	t.Helper()
	fromServer, serverOut := io.Pipe()
	serverIn, toServer := io.Pipe()
	done := testkit.Go(func() error {
		fx.ServeLines(serverIn, serverOut)
		return serverOut.Close()
	})
	c, err := client.DialStream(context.Background(), fromServer, toServer, client.Options{ProbeWait: probe})
	t.Cleanup(func() {
		if c != nil {
			_ = c.Close()
		} else {
			_ = toServer.Close()
		}
		_ = done()
	})
	return c, err
}

// overHTTP connects a client to fx over Streamable HTTP.
func overHTTP(t *testing.T, fx *mcptest.Server) (*client.Client, error) {
	t.Helper()
	srv := httptest.NewServer(fx)
	t.Cleanup(srv.Close)
	c, err := client.Dial(context.Background(), client.Spec{URL: srv.URL}, client.Options{})
	if c != nil {
		t.Cleanup(func() { _ = c.Close() })
	}
	return c, err
}

type era struct {
	name   string
	shape  func(*mcptest.Server)
	http   bool
	modern bool
	// first is the first method an older server must see after the probe.
	protocol string
}

func eras() []era {
	return []era{
		{"lines, both eras offered", func(*mcptest.Server) {}, false, true, mcptest.Modern},
		{"lines, 2026-07-28 only", func(s *mcptest.Server) { s.NoLegacy = true }, false, true, mcptest.Modern},
		{"lines, older server that answers an error", func(s *mcptest.Server) { s.NoModern = true }, false, false, mcptest.Legacy},
		{"lines, older server that stays silent", func(s *mcptest.Server) { s.NoModern, s.Silent = true, true }, false, false, mcptest.Legacy},
		{"http, both eras offered", func(*mcptest.Server) {}, true, true, mcptest.Modern},
		{"http, 2026-07-28 only, events", func(s *mcptest.Server) { s.NoLegacy, s.Events = true, true }, true, true, mcptest.Modern},
		{"http, older server", func(s *mcptest.Server) { s.NoModern = true }, true, false, mcptest.Legacy},
		{"http, older server, events", func(s *mcptest.Server) { s.NoModern, s.Events = true, true }, true, false, mcptest.Legacy},
	}
}

func connect(t *testing.T, e era) (*client.Client, *mcptest.Server, error) {
	fx := fixture()
	e.shape(fx)
	if e.http {
		c, err := overHTTP(t, fx)
		return c, fx, err
	}
	c, err := overLines(t, fx)
	return c, fx, err
}

func TestClient_SpeaksToEveryKindOfServer(t *testing.T) {
	testkit.RunTable(t, eras(), func(e era) string { return e.name }, func(t *testing.T, e era) error {
		c, fx, err := connect(t, e)
		if err != nil {
			return err
		}
		ctx := context.Background()
		info := c.Info()

		tools, err := c.ListTools(ctx, 100)
		if err != nil {
			return err
		}
		var names []string
		for _, tl := range tools {
			names = append(names, tl.Name)
		}

		args := json.RawMessage(`{"x":"007"}`)
		echo, err := c.CallTool(ctx, "echo", args)
		if err != nil {
			return err
		}
		odd, err := c.CallTool(ctx, "größe", nil)
		if err != nil {
			return fmt.Errorf("a tool name outside ASCII: %w", err)
		}
		failed, err := c.CallTool(ctx, "fail", nil)
		if err != nil {
			return err
		}

		resources, err := c.ListResources(ctx, 100)
		if err != nil {
			return err
		}
		text, err := c.ReadResource(ctx, "foo://a/b/c")
		if err != nil {
			return err
		}
		blob, err := c.ReadResource(ctx, "foo://a/bin")
		if err != nil {
			return err
		}
		multi, err := c.ReadResource(ctx, "foo://a/multi")
		if err != nil {
			return err
		}
		_, missing := c.ReadResource(ctx, "foo://nope")
		var rerr *client.RPCError

		seen := fx.Seen()
		return fp.All(
			fp.Equal("modern", info.Modern, e.modern),
			fp.Equal("protocol", info.Protocol, e.protocol),
			fp.Equal("server name", info.Name, "fixture"),
			fp.True("tools capability", info.Tools),
			fp.Equal("tools over three pages", strings.Join(names, ","), "echo,hello,fail,größe,zz-last"),
			fp.Equal("echo structured", string(echo.Structured), string(args)),
			fp.Equal("no arguments are {}", string(odd.Structured), "{}"),
			fp.True("a failing tool says so", failed.IsError),
			fp.Len("resources", resources, 3),
			fp.Equal("text", text[0].Text, "abc"),
			fp.True("blob flag", blob[0].IsBlob),
			fp.BytesEqual("blob", blob[0].Bytes(), []byte{0, 1, 2, 255}),
			fp.Len("parts", multi, 2),
			fp.BytesEqual("second part", multi[1].Bytes(), []byte("two")),
			fp.True("a missing resource is a server error", errors.As(missing, &rerr)),
			// An older server gets the handshake once; a modern one never.
			fp.Equal("initialize sent", slices.Contains(seen, "initialize"), !e.modern),
			fp.Equal("initialized sent", slices.Contains(seen, "notifications/initialized"), !e.modern),
		)
	})
}

func TestClient_VersionTheServerDoesNotOffer(t *testing.T) {
	type tc struct {
		name     string
		noLegacy bool
		wantErr  string
		modern   bool
	}
	cases := []tc{
		// It names its revisions and none is ours: say which, do not guess.
		{"newer revision only", true, "2027-01-01", false},
		// It also offers the handshake: use it.
		{"newer revision and the handshake", false, "", false},
	}
	testkit.RunTable(t, cases, func(c tc) string { return c.name }, func(t *testing.T, c tc) error {
		for _, connectOver := range []func(*testing.T, *mcptest.Server) (*client.Client, error){overLines, overHTTP} {
			fx := fixture()
			fx.Version, fx.NoLegacy = "2027-01-01", c.noLegacy
			cl, err := connectOver(t, fx)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					return fmt.Errorf("want an error that names %s, got %v", c.wantErr, err)
				}
				continue
			}
			if err != nil {
				return err
			}
			if err := fp.Equal("falls back to the handshake", cl.Info().Protocol, mcptest.Legacy); err != nil {
				return err
			}
		}
		return nil
	})
}

func TestClient_InputRequiredIsRefused(t *testing.T) {
	fx := &mcptest.Server{Tools: []mcptest.Tool{{Name: "ask", Run: func(json.RawMessage) map[string]any {
		return map[string]any{"resultType": "input_required", "inputRequests": map[string]any{}}
	}}}}
	testkit.Run(t, func() error {
		c, err := overLines(t, fx)
		if err != nil {
			return err
		}
		_, err = c.CallTool(context.Background(), "ask", nil)
		return fp.ErrIs("a call that asks for input", err, client.ErrInputRequired)
	})
}

func TestClient_ListStopsAtItsLimit(t *testing.T) {
	testkit.Run(t, func() error {
		c, err := overLines(t, fixture())
		if err != nil {
			return err
		}
		_, err = c.ListTools(context.Background(), 3)
		return fp.ErrIs("five tools, a limit of three", err, client.ErrTooMany)
	})
}

func TestClient_AStoppedCallTellsTheServer(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	fx := &mcptest.Server{NoLegacy: true, Tools: []mcptest.Tool{{Name: "wait", Run: func(json.RawMessage) map[string]any {
		close(entered)
		<-release
		return map[string]any{"content": []any{}}
	}}}}
	testkit.Run(t, func() error {
		c, err := overLines(t, fx)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithCancel(context.Background())
		call := testkit.Go(func() error {
			_, err := c.CallTool(ctx, "wait", nil)
			return err
		})
		<-entered
		cancel()
		err = call()
		// One more answered request proves the cancel line went out before it.
		_, lerr := c.ListTools(context.Background(), 10)
		close(release)
		return fp.All(
			fp.ErrIs("the caller's own stop", err, context.Canceled),
			fp.NoErr("the connection still works", lerr),
			fp.True("the server was told", slices.Contains(fx.Seen(), "notifications/cancelled")),
		)
	})
}

func TestClient_AMessageOverTheLimitIsAnError(t *testing.T) {
	big := strings.Repeat("x", client.MaxMessage+1)
	fx := &mcptest.Server{NoLegacy: true, Tools: []mcptest.Tool{mcptest.Text("big", big)}}
	testkit.Run(t, func() error {
		c, err := overHTTP(t, fx)
		if err != nil {
			return err
		}
		_, err = c.CallTool(context.Background(), "big", nil)
		return fp.WantErr("an answer over 16 MiB", err)
	})
}

func TestClient_TokenGoesOnlyWhereItIsSafe(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		(&mcptest.Server{}).ServeHTTP(w, r)
	}))
	defer srv.Close()
	t.Setenv("MCPFS_TEST_TOKEN", "s3cret")
	t.Setenv("MCPFS_TEST_EMPTY", "")
	testkit.Run(t, func() error {
		// The test server is on this machine: plain http is allowed there.
		c, err := client.Dial(context.Background(), client.Spec{URL: srv.URL, BearerEnv: "MCPFS_TEST_TOKEN"}, client.Options{})
		if err != nil {
			return err
		}
		_ = c.Close()
		_, far := client.Dial(context.Background(), client.Spec{URL: "http://example.invalid/mcp", BearerEnv: "MCPFS_TEST_TOKEN"}, client.Options{})
		_, empty := client.Dial(context.Background(), client.Spec{URL: srv.URL, BearerEnv: "MCPFS_TEST_EMPTY"}, client.Options{})
		return fp.All(
			fp.Equal("the token header", got, "Bearer s3cret"),
			fp.True("no token over plain http to another machine", far != nil && strings.Contains(far.Error(), "plain http")),
			fp.True("an empty variable is an error", empty != nil && strings.Contains(empty.Error(), "MCPFS_TEST_EMPTY")),
		)
	})
}

// TestMain lets the test binary be the server program of the next test.
func TestMain(m *testing.M) {
	if os.Getenv("MCPFS_TEST_SERVER") == "1" {
		fx := fixture()
		fx.NoModern = os.Getenv("MCPFS_TEST_OLDER") == "1"
		fx.ServeLines(os.Stdin, os.Stdout)
		return
	}
	os.Exit(m.Run())
}

func TestClient_RunsAServerProgram(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Skip("no path of the test binary")
	}
	type tc struct {
		name, older string
		modern      bool
	}
	cases := []tc{{"2026-07-28 program", "0", true}, {"older program", "1", false}}
	testkit.RunTable(t, cases, func(c tc) string { return c.name }, func(t *testing.T, c tc) error {
		t.Setenv("MCPFS_TEST_SERVER", "1")
		t.Setenv("MCPFS_TEST_OLDER", c.older)
		cl, err := client.Dial(context.Background(), client.Spec{Command: []string{self}}, client.Options{ProbeWait: 5 * time.Second})
		if err != nil {
			return err
		}
		res, err := cl.CallTool(context.Background(), "hello", nil)
		if err != nil {
			return err
		}
		return fp.All(
			fp.Equal("era", cl.Info().Modern, c.modern),
			fp.True("an answer", len(res.Content) > 0),
			// Closing the input ends the program; Close returns when it is gone.
			fp.NoErr("close", cl.Close()),
		)
	})
}

// The token leaves over https or to this machine. A server that answers with a redirect to
// plain http on another machine does not get it sent there.
func TestClient_ARedirectDoesNotMoveTheTokenToPlainHTTP(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.invalid/mcp", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	t.Setenv("MCPFS_TEST_TOKEN", "s3cret")
	testkit.Run(t, func() error {
		_, err := client.Dial(context.Background(), client.Spec{URL: srv.URL, BearerEnv: "MCPFS_TEST_TOKEN"},
			client.Options{HTTPClient: srv.Client(), ProbeWait: 5 * time.Second})
		return fp.True(fmt.Sprintf("the redirect is refused: %v", err), err != nil && strings.Contains(err.Error(), "over plain http"))
	})
}
