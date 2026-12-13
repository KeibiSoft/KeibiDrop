// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/fp"
	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/mailbox"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/call"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/client"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/mcptest"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/stretchr/testify/require"
	"runtime"
)

func mcpfsFixture() *mcptest.Server {
	return &mcptest.Server{
		Tools: []mcptest.Tool{
			mcptest.Echo("search_docs", `{"type":"object","properties":{"query":{"type":"string","description":"What to look for."},"limit":{"type":"integer"}},"required":["query"]}`),
			mcptest.Text("list_endpoints", "one\ntwo\n"),
			mcptest.Failing("broken"),
		},
		Resources: []mcptest.Resource{
			{URI: "docs://guide/intro", Name: "intro", Text: "Read this first."},
			{URI: "docs://guide/secret", Text: "not listed", Hidden: true},
		},
	}
}

// served runs the serving half of mount or share on a fixture over HTTP, with
// a config folder of its own, and returns when the folder is ready. The
// cleanup ends it and checks how it ended.
func served(t *testing.T, root, driver string, s mcpfsServing, allow, allowRead func(string) bool) {
	t.Helper()
	t.Setenv("KEIBIDROP_CONFIG_DIR", t.TempDir())
	// Both sides look at the folder every millisecond: the test waits on the
	// files themselves, not on a fixed time.
	quick := call.Pace{Caller: time.Millisecond, Busy: time.Millisecond, Idle: time.Millisecond}
	testkit.Swap(t, mcpfsPace, quick)
	testkit.Swap(t, mcpfsOwnerPace, quick)
	srv := httptest.NewServer(mcpfsFixture())
	t.Cleanup(srv.Close)
	s.spec = client.Spec{URL: srv.URL}

	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	done := testkit.Go(func() error {
		defer pw.Close()
		return mcpfsServe(ctx, root, "docs", driver, s, allow, allowRead, pw)
	})
	// The serving half says when the folder is there: one line, then nothing.
	line, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil || !strings.Contains(line, "is at "+root) {
		cancel()
		t.Fatalf("not ready: %q %v %v", line, err, done())
	}
	go func() { _, _ = io.Copy(io.Discard, pr) }()
	t.Cleanup(func() {
		cancel()
		if err := done(); err != nil {
			t.Errorf("serve ended with %v", err)
		}
	})
}

// kdMcpfs runs one `kd mcpfs` command line.
func kdMcpfs(stdin string, args ...string) (exit int, stdout, stderr string) {
	var out, errOut strings.Builder
	exit = runMcpfs(args, strings.NewReader(stdin), &out, &errOut)
	return exit, out.String(), errOut.String()
}

func TestMcpfs_MountThenCallThroughTheFolder(t *testing.T) {
	root := filepath.Join(t.TempDir(), "docs")
	all := func(string) bool { return true }
	served(t, root, "/usr/local/bin/kd", mcpfsServing{}, all, all)
	tool := filepath.Join(root, "tools", "search_docs")

	type tc struct {
		name     string
		stdin    string
		args     []string
		exit     int
		out, err string // parts of the output
	}
	cases := []tc{
		{name: "named options", args: []string{"call", tool + ".json", "--query", "Responses API streaming", "--limit=1"},
			out: `{"query":"Responses API streaming","limit":1}` + "\n"},
		{name: "the script's own way in", args: []string{"invoke", tool, `{"query":"q"}`}, out: `{"query":"q"}` + "\n"},
		{name: "the Windows script's way in", args: []string{"invoke", tool + ".cmd", "--query", "q"}, out: `{"query":"q"}` + "\n"},
		{name: "JSON on standard input", stdin: `{"query":"piped"}`, args: []string{"call", tool + ".json"}, out: `{"query":"piped"}` + "\n"},
		{name: "indented", args: []string{"call", tool + ".json", "--pretty", "--query", "q"}, out: "{\n  \"query\": \"q\"\n}\n"},
		{name: "a text answer prints as it is", args: []string{"call", filepath.Join(root, "tools", "list_endpoints.json")}, out: "one\ntwo\n"},
		{name: "help calls nothing", args: []string{"call", tool + ".json", "--help"}, out: "--query  (string, required)  What to look for."},
		{name: "a tool error is exit 1", args: []string{"call", filepath.Join(root, "tools", "broken.json")}, exit: exitInternal,
			out: `"isError":true`, err: "the tool reported an error"},
		{name: "an argument of the wrong type is not sent", args: []string{"call", tool + ".json", `{"query":1}`},
			exit: exitInvalidArgument, err: `"query" must be string`},
		{name: "nor is a call with a required argument missing", args: []string{"call", tool + ".json", "--limit", "3"},
			exit: exitInvalidArgument, err: `"query" is required`},
		{name: "help through the script names the script", args: []string{"invoke", tool, "--help"}, out: "  " + tool + " --name VALUE"},
		{name: "help through kd names the command", args: []string{"call", tool + ".json", "--help"}, out: "  kd mcpfs call " + tool + ".json --name VALUE"},
		{name: "a missing option value is a usage error", args: []string{"call", tool + ".json", "--query"},
			exit: exitInvalidArgument, err: "--query needs a value"},
		{name: "no such tool file", args: []string{"call", filepath.Join(root, "tools", "nope.json")}, exit: exitNotFound, err: "no tool file"},
		{name: "a resource by its address", args: []string{"read", root, "docs://guide/intro"}, out: "Read this first."},
		{name: "the list", args: []string{"ls", root}, out: "3 tools\t1 resources\t0 skills"},
		{name: "a search finds the tool", args: []string{"search", "SEARCH", root}, out: filepath.Join(root, "tools", "search_docs.json") + "\n"},
		{name: "a search finds the resource", args: []string{"search", "intro", root}, out: filepath.Join(root, "resources", "docs", "guide", "intro") + "\n"},
		{name: "an unknown command", args: []string{"frobnicate"}, exit: exitUnsupported, err: "unknown command"},
		{name: "help", args: []string{"help"}, out: "kd mcpfs mount SERVER DIR"},
	}
	testkit.RunTable(t, cases, func(c tc) string { return c.name }, func(t *testing.T, c tc) error {
		exit, out, errOut := kdMcpfs(c.stdin, c.args...)
		return fp.All(
			fp.Equal("exit code", exit, c.exit),
			fp.True(fmt.Sprintf("stdout %q holds %q", out, c.out), strings.Contains(out, c.out)),
			fp.True(fmt.Sprintf("stderr %q holds %q", errOut, c.err), strings.Contains(errOut, c.err)),
		)
	})

	testkit.Run(t, func() error {
		sh, err := os.ReadFile(tool)
		if err != nil {
			return err
		}
		return fp.True("on this machine a tool is also a script", strings.Contains(string(sh), `exec '/usr/local/bin/kd' mcpfs invoke "$0" "$@"`))
	})
}

func TestMcpfs_AFriendCallsOnlyWhatTheOwnerLists(t *testing.T) {
	root := filepath.Join(t.TempDir(), "mcp", "alice", "docs")
	served(t, root, "", mcpfsServing{tools: "search_docs", dir: root}, mcpfsAllow("search_docs"), nil)
	tools := filepath.Join(root, "tools")

	type tc struct {
		name     string
		args     []string
		exit     int
		out, err string
	}
	cases := []tc{
		{name: "a listed tool", args: []string{"call", filepath.Join(tools, "search_docs.json"), "--query", "q"}, out: `{"query":"q"}`},
		// The folder lists only the shared tools: a friend sees neither the
		// name nor the schema of another. The owner refuses a hand-made call too.
		{name: "a tool that is not listed", args: []string{"call", filepath.Join(tools, "list_endpoints.json")},
			exit: exitNotFound, err: "no tool file"},
		{name: "a resource the server lists", args: []string{"read", root, "docs://guide/intro"}, out: "Read this first."},
		{name: "an address the server does not list", args: []string{"read", root, "docs://guide/secret"},
			exit: exitRefused, err: "does not share a read"},
	}
	testkit.RunTable(t, cases, func(c tc) string { return c.name }, func(t *testing.T, c tc) error {
		exit, out, errOut := kdMcpfs("", c.args...)
		return fp.All(
			fp.Equal("exit code", exit, c.exit),
			fp.True(fmt.Sprintf("stdout %q holds %q", out, c.out), strings.Contains(out, c.out)),
			fp.True(fmt.Sprintf("stderr %q holds %q", errOut, c.err), strings.Contains(errOut, c.err)),
		)
	})

	testkit.Run(t, func() error {
		listed, err := filepath.Glob(filepath.Join(tools, "*.json"))
		if err != nil {
			return err
		}
		return fp.Equal("the tools a friend sees", strings.Join(listed, ","), filepath.Join(tools, "search_docs.json"))
	})

	testkit.Run(t, func() error {
		_, shErr := os.Stat(filepath.Join(tools, "search_docs"))
		_, cmdErr := os.Stat(filepath.Join(tools, "search_docs.cmd"))
		return fp.All(
			fp.True("a shared folder holds no script", os.IsNotExist(shErr)),
			fp.True("nor a Windows script", os.IsNotExist(cmdErr)),
		)
	})
}

func TestMcpfs_TheFolderGoesWhenServingEnds(t *testing.T) {
	root := filepath.Join(t.TempDir(), "gone")
	t.Setenv("KEIBIDROP_CONFIG_DIR", t.TempDir())
	srv := httptest.NewServer(mcpfsFixture())
	defer srv.Close()
	testkit.Run(t, func() error {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		pr, pw := io.Pipe()
		all := func(string) bool { return true }
		done := testkit.Go(func() error {
			defer pw.Close()
			return mcpfsServe(ctx, root, "gone", "", mcpfsServing{spec: client.Spec{URL: srv.URL}}, all, all, pw)
		})
		if _, err := bufio.NewReader(pr).ReadString('\n'); err != nil {
			return err
		}
		_, there := os.Stat(filepath.Join(root, "catalog.json"))
		cancel()
		go func() { _, _ = io.Copy(io.Discard, pr) }()
		err := done()
		_, after := os.Stat(root)
		return fp.All(fp.NoErr("serve", err), fp.NoErr("the folder while serving", there),
			fp.True("the folder after", os.IsNotExist(after)))
	})
}

func TestMcpfs_ServeArgs(t *testing.T) {
	type tc struct {
		name    string
		args    []string
		wantErr string
		check   func(mcpfsServing) error
	}
	cases := []tc{
		{name: "an address and a folder", args: []string{"https://host/mcp", "/tmp/x"}, check: func(s mcpfsServing) error {
			return fp.All(fp.Len("words", s.rest, 2), fp.Len("no program", s.spec.Command, 0))
		}},
		{name: "a program after --", args: []string{"stdio://", "/tmp/x", "--", "python3", "server.py", "--flag"}, check: func(s mcpfsServing) error {
			return fp.Equal("program", strings.Join(s.spec.Command, " "), "python3 server.py --flag")
		}},
		{name: "options in any place", args: []string{"--tools", "a,b", "docs", "--bearer-env", "TOKEN", "https://h/mcp", "--read-any", "--keep", "--dir", "/d"},
			check: func(s mcpfsServing) error {
				return fp.All(fp.Equal("tools", s.tools, "a,b"), fp.Equal("bearer", s.spec.BearerEnv, "TOKEN"),
					fp.True("read any", s.readAny), fp.True("keep", s.keep), fp.Equal("dir", s.dir, "/d"), fp.Len("words", s.rest, 2))
			}},
		{name: "an option with no value", args: []string{"x", "--tools"}, wantErr: "--tools needs a value"},
		{name: "an unknown option", args: []string{"x", "--nope"}, wantErr: "unknown option --nope"},
	}
	testkit.RunTable(t, cases, func(c tc) string { return c.name }, func(t *testing.T, c tc) error {
		s, err := mcpfsServeArgs(c.args)
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				return fmt.Errorf("want an error with %q, got %v", c.wantErr, err)
			}
			return nil
		}
		if err != nil {
			return err
		}
		return c.check(s)
	})
}

func TestMcpfs_ServerWordAndProgramMustAgree(t *testing.T) {
	testkit.Run(t, func() error {
		noProgram := mcpfsServing{}
		withProgram := mcpfsServing{spec: client.Spec{Command: []string{"srv"}}}
		address := mcpfsServing{}
		return fp.All(
			fp.WantErr("stdio with no program", noProgram.server("stdio://")),
			fp.WantErr("an address with a program", withProgram.server("https://h/mcp")),
			fp.NoErr("stdio with a program", withProgram.server("stdio://")),
			fp.NoErr("an address", address.server("https://h/mcp")),
			fp.Equal("the address is kept", address.spec.URL, "https://h/mcp"),
		)
	})
}

// A strictly confined snap does not see the programs of the machine, so it cannot start a
// stdio server. It says so; an http(s) server works there.
func TestMcpfs_TheSnapRunsNoServerProgram(t *testing.T) {
	t.Setenv("SNAP", "/snap/keibidrop/1")
	testkit.Run(t, func() error {
		program := mcpfsServing{spec: client.Spec{Command: []string{"srv"}}}
		err := program.server("stdio://")
		var fail *mcpfsFail
		address := mcpfsServing{}
		return fp.All(
			fp.True("a program is refused", errors.As(err, &fail)),
			fp.True("as unsupported", fail != nil && fail.exit == exitUnsupported),
			fp.True("with the reason", err != nil && strings.Contains(err.Error(), "the snap cannot run a server program")),
			fp.NoErr("an address works", address.server("https://h/mcp")),
		)
	})
}

// In a folder a friend sees, this device goes by the name its friends already see. The
// machine's own name, which often holds the owner's name, is only the fallback.
func TestMcpfs_DeviceNameInASharedFolder(t *testing.T) {
	type tc struct {
		name   string
		answer string // what the engine says its name is; "down" for no engine
		want   string
	}
	host := mailbox.HostName()
	cases := []tc{
		{"the display name", `{"name":"Alice"}`, "Alice"},
		{"a name with a space and an accent", `{"name":"Bob Șerban"}`, "Bob--erban"},
		{"a name that is a path", `{"name":"../../etc"}`, "etc"},
		{"no letter or digit left", `{"name":"☺ ☺"}`, host},
		{"no display name", `{"name":""}`, host},
		{"an answer that is not JSON", `nope`, host},
		{"no engine", "down", host},
	}
	testkit.RunTable(t, cases, func(c tc) string { return c.name }, func(t *testing.T, c tc) error {
		var asked []string
		testkit.Swap(t, mcpfsEngine, func(command string, args ...string) (json.RawMessage, error) {
			asked = append(asked, command+" "+strings.Join(args, " "))
			if c.answer == "down" {
				return nil, errors.New("not running")
			}
			return json.RawMessage(c.answer), nil
		})
		got := mcpfsDevice()
		return fp.All(
			fp.Equal("device name", got, c.want),
			fp.True("a legal folder name", mailbox.ValidName(got)),
			fp.Equal("what the engine was asked", strings.Join(asked, ";"), "show all"),
		)
	})
}

func TestMcpfs_AllowList(t *testing.T) {
	testkit.Run(t, func() error {
		some := mcpfsAllow("a,b")
		return fp.All(
			fp.True("nothing listed shares nothing", mcpfsAllow("") == nil),
			fp.True("none", mcpfsAllow("none") == nil),
			fp.True("all", mcpfsAllow("all")("anything")),
			fp.True("a listed name", some("a") && some("b")),
			fp.False("another name", some("c")),
			fp.False("a part of a name is not the name", some("a,b")),
		)
	})
}

// A folder inside the Teleport folder is one the friend sees. mount wrote every
// tool and its runnable script there, past share's list of tools and its rule
// that nothing in a shared folder is run (2026-12-13). It refuses, and writes
// nothing.
func TestMcpfsMount_RefusesAFolderInsideTeleport(t *testing.T) {
	teleport := t.TempDir()
	testkit.Swap(t, mcpfsEngine, func(command string, args ...string) (json.RawMessage, error) {
		if command != "mount-info" {
			return nil, errors.New("unexpected " + command)
		}
		return json.Marshal(map[string]any{"share_path": teleport, "ready": true})
	})
	dir := filepath.Join(teleport, "work", "mcp-mount")
	err := mcpfsMount([]string{"stdio://", dir, "--", "true"}, io.Discard)
	var fail *mcpfsFail
	require.ErrorAs(t, err, &fail)
	require.Equal(t, exitInvalidArgument, fail.exit)
	require.Contains(t, fail.msg, "inside the Teleport folder")
	_, statErr := os.Stat(dir)
	require.True(t, os.IsNotExist(statErr), "nothing is written")

	testkit.RunTable(t, []struct {
		name   string
		dir    string
		inside bool
	}{
		{"the Teleport folder itself", teleport, true},
		{"a folder under it", dir, true},
		{"the same folder in other letter case", strings.ToUpper(dir), runtime.GOOS == "darwin" || runtime.GOOS == "windows"},
		{"a folder beside it", teleport + "-other", false},
		{"a folder elsewhere", t.TempDir(), false},
	}, func(c struct {
		name   string
		dir    string
		inside bool
	}) string {
		return c.name
	}, func(t *testing.T, c struct {
		name   string
		dir    string
		inside bool
	}) error {
		got, _ := mcpfsInsideTeleport(c.dir)
		require.Equal(t, c.inside, got, c.dir)
		return nil
	})
}
