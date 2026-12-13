// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package call_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/fp"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/call"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/catalog"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/client"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/export"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/mcptest"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
)

// rig is one exported folder with its owner, on a fixture server.
type rig struct {
	fx    *mcptest.Server
	c     *client.Client
	root  string
	owner *call.Owner
}

func newRig(t *testing.T) *rig {
	t.Helper()
	fx := &mcptest.Server{
		Tools: []mcptest.Tool{
			mcptest.Echo("echo", `{"type":"object","properties":{"n":{"type":"integer"},"s":{"type":"string"}},"required":["s"],"additionalProperties":false}`),
			mcptest.Text("hello", "hello"),
			mcptest.Failing("fail"),
		},
		Resources: []mcptest.Resource{
			{URI: "foo://a/listed", Text: "listed"},
			{URI: "foo://a/hidden", Text: "hidden", Hidden: true},
		},
	}
	fromServer, serverOut := io.Pipe()
	serverIn, toServer := io.Pipe()
	done := testkit.Go(func() error {
		fx.ServeLines(serverIn, serverOut)
		return serverOut.Close()
	})
	c, err := client.DialStream(context.Background(), fromServer, toServer, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(); _ = done() })
	cat, err := catalog.Discover(context.Background(), c, catalog.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "srv")
	if _, err := export.Write(context.Background(), root, cat, c, export.Options{}); err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{"foo://a/listed": true}
	return &rig{fx: fx, c: c, root: root, owner: &call.Owner{
		Root: root, State: t.TempDir(), Catalog: cat, Backend: c,
		Allow:     func(tool string) bool { return tool != "hello" },
		AllowRead: func(uri string) bool { return listed[uri] },
	}}
}

// pace makes every wait of the caller one look by the owner: the call and
// its answer take turns, with no clock in the test.
func (r *rig) pace(owner *call.Owner) call.Pace {
	return call.Pace{Wait: func(ctx context.Context, _ time.Duration) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := owner.Once(ctx)
		return err
	}}
}

func (r *rig) send(req call.Request) (*call.Result, error) {
	return call.Send(context.Background(), r.root, req, r.pace(r.owner))
}

func left(dir string) []string {
	ents, _ := os.ReadDir(dir)
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

func TestCall_ACallAndItsAnswerAreTwoFiles(t *testing.T) {
	r := newRig(t)
	testkit.Run(t, func() error {
		res, err := r.send(call.Request{Tool: "echo", Arguments: json.RawMessage(`{"s":"007","n":3}`), From: "bob's laptop"})
		if err != nil {
			return err
		}
		return fp.All(
			fp.Equal("status", res.Status, call.StatusOK),
			fp.Equal("the tool's answer", string(res.Tool.Structured), `{"s":"007","n":3}`),
			fp.Equal("ran once", r.fx.Calls("echo"), 1),
			// The caller takes both files with it.
			fp.Len("requests left", left(filepath.Join(r.root, export.Calls)), 0),
			fp.Len("answers left", left(filepath.Join(r.root, export.Results)), 0),
		)
	})
}

func TestCall_WhatTheOwnerRefuses(t *testing.T) {
	type tc struct {
		name string
		req  call.Request
		want string // part of the message
	}
	cases := []tc{
		{"a tool the owner does not share", call.Request{Tool: "hello"}, "does not share the tool hello"},
		{"a tool that does not exist", call.Request{Tool: "nope"}, "no tool named nope"},
		{"a required argument is missing", call.Request{Tool: "echo", Arguments: json.RawMessage(`{"n":1}`)}, `"s" is required`},
		{"an argument of the wrong type", call.Request{Tool: "echo", Arguments: json.RawMessage(`{"s":"x","n":"three"}`)}, `"n" must be integer`},
		{"a number with a fraction for an integer", call.Request{Tool: "echo", Arguments: json.RawMessage(`{"s":"x","n":1.5}`)}, `"n" must be integer`},
		{"an argument the tool does not have", call.Request{Tool: "echo", Arguments: json.RawMessage(`{"s":"x","extra":1}`)}, `no argument named "extra"`},
		{"arguments that are not an object", call.Request{Tool: "echo", Arguments: json.RawMessage(`[1]`)}, "not a JSON object"},
		{"a read of an address the server does not list", call.Request{Read: "foo://a/hidden"}, "does not share a read"},
		{"a tool and a read in one request", call.Request{Tool: "echo", Read: "foo://a/listed"}, "one tool, or one resource"},
		{"neither", call.Request{}, "one tool, or one resource"},
	}
	r := newRig(t)
	testkit.RunTable(t, cases, func(c tc) string { return c.name }, func(t *testing.T, c tc) error {
		before := r.fx.Calls("echo") + r.fx.Calls("hello")
		res, err := r.send(c.req)
		if err != nil {
			return err
		}
		return fp.All(
			fp.Equal("status", res.Status, call.StatusRefused),
			fp.True(fmt.Sprintf("message %q names %q", res.Message, c.want), strings.Contains(res.Message, c.want)),
			fp.Equal("the server was not asked", r.fx.Calls("echo")+r.fx.Calls("hello"), before),
		)
	})
}

func TestCall_ReadOfAListedResource(t *testing.T) {
	r := newRig(t)
	testkit.Run(t, func() error {
		res, err := r.send(call.Request{Read: "foo://a/listed"})
		if err != nil {
			return err
		}
		return fp.All(
			fp.Equal("status", res.Status, call.StatusOK),
			fp.Len("parts", res.Parts, 1),
			fp.Equal("text", res.Parts[0].Text, "listed"),
		)
	})
}

func TestCall_AToolErrorIsAnAnswerNotAFailure(t *testing.T) {
	r := newRig(t)
	testkit.Run(t, func() error {
		res, err := r.send(call.Request{Tool: "fail"})
		if err != nil {
			return err
		}
		return fp.All(fp.Equal("status", res.Status, call.StatusOK), fp.True("the tool says it failed", res.Tool.IsError))
	})
}

// An owner that stopped between taking a request and answering it must not
// run that request again when it comes back: the tool may have run already.
func TestCall_ARequestNeverRunsTwice(t *testing.T) {
	r := newRig(t)
	testkit.Run(t, func() error {
		// The first owner takes the request and "stops" before the answer:
		// its backend never returns an answer file because the call is cut.
		cut := &call.Owner{Root: r.root, State: r.owner.State, Catalog: r.owner.Catalog,
			Backend: cutBackend{r.c}, Allow: r.owner.Allow}
		req := call.Request{Tool: "echo", Arguments: json.RawMessage(`{"s":"once"}`)}

		looks := 0
		pace := call.Pace{Wait: func(ctx context.Context, _ time.Duration) error {
			looks++
			if looks == 1 {
				// The request is on disk. The first owner takes it and dies.
				func() {
					defer func() { _ = recover() }()
					_, _ = cut.Once(ctx)
				}()
				return nil
			}
			if looks > 50 {
				return errors.New("no answer after 50 looks")
			}
			_, err := r.owner.Once(ctx) // the owner that came back
			return err
		}}
		res, err := call.Send(context.Background(), r.root, req, pace)
		if err != nil {
			return err
		}
		return fp.All(
			fp.Equal("status", res.Status, call.StatusMaybeRan),
			fp.Equal("the tool ran once, in the first owner's hands", r.fx.Calls("echo"), 1),
		)
	})
}

// cutBackend runs the call and then panics, as a process that dies after the
// server did the work and before the answer file is written.
type cutBackend struct{ *client.Client }

func (b cutBackend) CallTool(ctx context.Context, name string, args json.RawMessage) (*client.ToolResult, error) {
	_, _ = b.Client.CallTool(ctx, name, args)
	panic("the owner stops here")
}

func TestCall_NoOwnerIsATimeoutAndTakesTheRequestBack(t *testing.T) {
	r := newRig(t)
	testkit.Run(t, func() error {
		ctx, cancel := context.WithCancel(context.Background())
		pace := call.Pace{Wait: func(context.Context, time.Duration) error {
			cancel() // nobody answers: the caller's time is up
			return context.DeadlineExceeded
		}}
		_, err := call.Send(ctx, r.root, call.Request{Tool: "echo", Arguments: json.RawMessage(`{"s":"x"}`)}, pace)
		return fp.All(
			fp.ErrIs("no answer", err, call.ErrNoAnswer),
			fp.Len("the request is taken back", left(filepath.Join(r.root, export.Calls)), 0),
		)
	})
}

func TestCall_RequestsThatAreNotRequests(t *testing.T) {
	r := newRig(t)
	calls := filepath.Join(r.root, export.Calls)
	testkit.Run(t, func() error {
		must := func(err error) {
			if err != nil {
				t.Fatal(err)
			}
		}
		// A file whose ID is not its name, a file that is not JSON, a name
		// that is a path, a folder: none of them reaches the server.
		must(os.WriteFile(filepath.Join(calls, "20261207T000000Z-x-00001.json"), []byte(`{"id":"another","tool":"echo","arguments":{"s":"x"}}`), 0o600))
		must(os.WriteFile(filepath.Join(calls, "20261207T000000Z-x-00002.json"), []byte(`not json`), 0o600))
		must(os.WriteFile(filepath.Join(calls, ".hidden.json"), []byte(`{}`), 0o600))
		must(os.Mkdir(filepath.Join(calls, "20261207T000000Z-x-00003.json"), 0o700))
		n, err := r.owner.Once(context.Background())
		if err != nil {
			return err
		}
		var res call.Result
		raw, rerr := os.ReadFile(filepath.Join(r.root, export.Results, "20261207T000000Z-x-00001.json"))
		_ = json.Unmarshal(raw, &res)
		return fp.All(
			fp.Equal("two files are looked at", n, 2),
			fp.NoErr("each gets an answer", rerr),
			fp.Equal("refused", res.Status, call.StatusRefused),
			fp.Equal("the server was not asked", r.fx.Calls("echo"), 0),
		)
	})
}

func TestCheck(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{
		"s":{"type":"string"},"n":{"type":"number"},"i":{"type":"integer"},"b":{"type":"boolean"},
		"a":{"type":"array"},"o":{"type":"object"},"sn":{"type":["string","null"]},"any":{}},
		"required":["s"]}`)
	type tc struct {
		args string
		ok   bool
	}
	cases := []tc{
		{`{"s":"x"}`, true},
		{`{"s":"x","n":1.5,"i":2,"b":true,"a":[1],"o":{},"sn":null,"any":[1,{}]}`, true},
		{`{"s":"x","i":2.0}`, true},
		{`{"s":"x","unknown":1}`, true}, // extra names are the server's to judge here
		{`{}`, false},
		{`{"s":1}`, false},
		{`{"s":"x","b":"true"}`, false},
		{`{"s":"x","a":{}}`, false},
		{`{"s":"x","sn":1}`, false},
		{`null`, false},
		{`"s"`, false},
	}
	testkit.RunTable(t, cases, func(c tc) string { return c.args }, func(t *testing.T, c tc) error {
		err := call.Check(schema, json.RawMessage(c.args))
		if (err == nil) != c.ok {
			return fmt.Errorf("ok=%v, got %v", c.ok, err)
		}
		return nil
	})
	testkit.Run(t, func() error {
		return fp.All(
			fp.NoErr("no schema", call.Check(nil, json.RawMessage(`{"x":1}`))),
			fp.NoErr("a schema this check cannot read", call.Check(json.RawMessage(`true`), json.RawMessage(`{}`))),
		)
	})
}

func TestOwner_ServeEndsWithItsContext(t *testing.T) {
	r := newRig(t)
	testkit.Run(t, func() error {
		ctx, cancel := context.WithCancel(context.Background())
		looks := 0
		r.owner.Pace = call.Pace{Wait: func(ctx context.Context, _ time.Duration) error {
			if looks++; looks == 3 {
				cancel()
			}
			return ctx.Err()
		}}
		err := r.owner.Serve(ctx)
		return fp.All(fp.NoErr("serve", err), fp.True("it looked before it left", looks >= 3),
			fp.True("ctx", errors.Is(ctx.Err(), context.Canceled)))
	})
}

// What a friend's machine puts into calls/ is not trusted: a request over the limit is
// refused unread, and a thing that is not a regular file is not looked at.
func TestCall_OnlyARegularFileUnderTheLimitIsRead(t *testing.T) {
	r := newRig(t)
	calls := filepath.Join(r.root, export.Calls)
	testkit.Run(t, func() error {
		const big, linked = "20261207T000000Z-x-00011", "20261207T000000Z-x-00012"
		huge := append([]byte(`{"id":"`+big+`","tool":"echo","arguments":{"s":"`), bytes.Repeat([]byte("a"), call.MaxArguments)...)
		huge = append(huge, []byte(`"}}`)...)
		if err := os.WriteFile(filepath.Join(calls, big+".json"), huge, 0o600); err != nil {
			return err
		}
		// A link to a request that would run, outside the folder.
		outside := filepath.Join(t.TempDir(), "request.json")
		if err := os.WriteFile(outside, []byte(`{"id":"`+linked+`","tool":"echo","arguments":{"s":"x"}}`), 0o600); err != nil {
			return err
		}
		linkErr := os.Symlink(outside, filepath.Join(calls, linked+".json"))
		n, err := r.owner.Once(context.Background())
		if err != nil {
			return err
		}
		var res call.Result
		raw, rerr := os.ReadFile(filepath.Join(r.root, export.Results, big+".json"))
		_ = json.Unmarshal(raw, &res)
		_, linkAnswer := os.Stat(filepath.Join(r.root, export.Results, linked+".json"))
		checks := []error{
			fp.NoErr("the large request gets an answer", rerr),
			fp.Equal("refused", res.Status, call.StatusRefused),
			fp.True("for its size", strings.Contains(res.Message, "over the limit")),
			fp.Equal("the server was not asked", r.fx.Calls("echo"), 0),
		}
		if linkErr == nil { // a system that lets this user make a link
			checks = append(checks,
				fp.Equal("the link is not looked at", n, 1),
				fp.True("and gets no answer", os.IsNotExist(linkAnswer)))
		}
		return fp.All(checks...)
	})
}

// The call log is the owner's record. The sender and the tool are the caller's words, so a
// line break in them must not start a line of its own.
func TestCall_TheLogKeepsOneLinePerCall(t *testing.T) {
	r := newRig(t)
	var log strings.Builder
	r.owner.Log = &log
	const id = "20261207T000000Z-x-00021"
	// What the file holds is JSON: \n is a line break and \" a quote once it is read.
	forged := `\n2026-12-07T00:00:00Z ` + id + ` from=\"owner\" tool=\"echo\" ok`
	req := `{"id":"` + id + `","tool":"nope` + forged + `","from":"bob` + forged + `"}`
	testkit.Run(t, func() error {
		if err := os.WriteFile(filepath.Join(r.root, export.Calls, id+".json"), []byte(req), 0o600); err != nil {
			return err
		}
		if _, err := r.owner.Once(context.Background()); err != nil {
			return err
		}
		return fp.All(
			fp.Equal("lines in the log", strings.Count(log.String(), "\n"), 1),
			fp.True("the line is the refusal", strings.HasSuffix(log.String(), "refused: no such tool\n")),
		)
	})
}

// The owner's machine is not the caller's: an answer over the limit is not read.
func TestCall_AnAnswerOverTheLimitIsNotRead(t *testing.T) {
	root := t.TempDir()
	results := filepath.Join(root, export.Results)
	if err := os.MkdirAll(results, 0o700); err != nil {
		t.Fatal(err)
	}
	testkit.Run(t, func() error {
		// An owner that answers every request with a file over the limit. The file is
		// sparse: its size is what the caller looks at.
		looks := 0
		answering := func(ctx context.Context, d time.Duration) error {
			if looks++; looks > 20 {
				return context.DeadlineExceeded // a caller that kept waiting gives up here
			}
			ents, _ := os.ReadDir(filepath.Join(root, export.Calls))
			for _, e := range ents {
				f, err := os.Create(filepath.Join(results, e.Name()))
				if err != nil {
					return err
				}
				if err := f.Truncate(call.MaxAnswer + 1); err != nil {
					return err
				}
				_ = f.Close()
			}
			return ctx.Err()
		}
		_, err := call.Send(context.Background(), root, call.Request{Tool: "echo", From: "bob"}, call.Pace{Wait: answering})
		left, _ := os.ReadDir(filepath.Join(root, export.Calls))
		return fp.All(
			fp.True("an error that names the size", err != nil && strings.Contains(err.Error(), "was not read")),
			fp.Len("the request is taken back", left, 0),
		)
	})
}

// A marker says that a request was taken. The owner drops the markers of finished calls when
// it goes idle, and not only when it starts: a share that runs for days does not keep one
// file for every call it ever answered.
func TestOwner_GoingIdleDropsFinishedMarkers(t *testing.T) {
	r := newRig(t)
	marker := filepath.Join(r.owner.State, "claims", "20261207T000000Z-x-00031")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	looks := 0
	var there []bool // whether the marker was there at each wait of the owner
	r.owner.Pace = call.Pace{QuietPasses: 3, Wait: func(ctx context.Context, _ time.Duration) error {
		looks++
		if looks == 1 {
			// The marker of a call that is over: its request and its answer are gone.
			if err := os.WriteFile(marker, nil, 0o600); err != nil {
				return err
			}
		}
		_, err := os.Stat(marker)
		there = append(there, err == nil)
		if looks == 5 {
			cancel()
		}
		return ctx.Err()
	}}
	testkit.Run(t, func() error {
		err := r.owner.Serve(ctx)
		return fp.All(
			fp.NoErr("serve", err),
			// Two looks that find nothing, then the third makes the owner idle.
			fp.Equal("the marker at each wait", fmt.Sprint(there), "[true true false false false]"),
		)
	})
}

// A caller takes its answer and then its request. Through Teleport both
// removes land on the owner's machine about a second later, so the owner can
// look while the answer is gone and the request is still listed. That request
// is done: the owner must not take it for one that a stopped owner left, and
// must not answer it again.
func TestCall_ARequestThatOutlivesItsAnswerIsNotAnsweredAgain(t *testing.T) {
	r := newRig(t)
	const id = "20261207T000000Z-x-00031"
	callFile := filepath.Join(r.root, export.Calls, id+".json")
	resultFile := filepath.Join(r.root, export.Results, id+".json")
	testkit.Run(t, func() error {
		if err := os.WriteFile(callFile, []byte(`{"id":"`+id+`","tool":"echo","arguments":{"s":"once"}}`), 0o600); err != nil {
			return err
		}
		first, err := r.owner.Once(context.Background())
		if err != nil {
			return err
		}
		answer, rerr := os.ReadFile(resultFile)
		// The caller takes the answer. Its request is still here.
		if err := os.Remove(resultFile); err != nil {
			return err
		}
		second, err := r.owner.Once(context.Background())
		if err != nil {
			return err
		}
		_, again := os.Stat(resultFile)
		return fp.All(
			fp.Equal("the first look takes the request", first, 1),
			fp.NoErr("and answers it", rerr),
			fp.True("with the tool's result", strings.Contains(string(answer), `"status":"ok"`)),
			fp.Equal("the second look takes nothing", second, 0),
			fp.True("and writes no second answer", os.IsNotExist(again)),
			fp.Equal("the tool ran once", r.fx.Calls("echo"), 1),
		)
	})
}
