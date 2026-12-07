// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: Scene: an MCP server written out as files in one friend's Teleport folder is read and
// ABOUTME: called from the other friend's mount. The call and its answer cross KeibiDrop as files.

package tests

import (
	"context"
	"encoding/json"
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

// TestScene_AnMCPServerSharedThroughTeleport runs the whole path with two real mounts: Alice
// writes the server into her Teleport folder and answers calls there; Bob, who has only his own
// mount, reads the files and calls a tool. Nothing but files moves between them.
func TestScene_AnMCPServerSharedThroughTeleport(t *testing.T) {
	if testing.Short() {
		t.Skip("two FUSE mounts and a call through them")
	}
	p := connectFUSEPeers(t, false)

	fx := &mcptest.Server{
		Tools: []mcptest.Tool{
			mcptest.Echo("search_docs", `{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`),
			mcptest.Text("private_notes", "for the owner only"),
		},
		Resources: []mcptest.Resource{{URI: "docs://guide/intro", Name: "intro", Text: "Read this first."}},
	}
	fromServer, serverOut := io.Pipe()
	serverIn, toServer := io.Pipe()
	served := testkit.Go(func() error {
		fx.ServeLines(serverIn, serverOut)
		return serverOut.Close()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	c, err := client.DialStream(ctx, fromServer, toServer, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(); _ = served() })
	cat, err := catalog.Discover(ctx, c, catalog.Limits{})
	if err != nil {
		t.Fatal(err)
	}

	// Alice's side: the folder in her Teleport folder, with no script in it.
	rel := filepath.Join("mcp", "alice", "docs")
	aliceRoot := filepath.Join(p.aliceMount, rel)
	bobRoot := filepath.Join(p.bobMount, rel)
	if _, err := export.Write(ctx, aliceRoot, cat, c, export.Options{Label: "docs"}); err != nil {
		t.Fatal(err)
	}
	owner := &call.Owner{
		Root: aliceRoot, State: t.TempDir(), Catalog: cat, Backend: c,
		Allow: func(tool string) bool { return tool == "search_docs" },
		Pace:  call.Pace{Busy: 10 * time.Millisecond, Idle: 10 * time.Millisecond},
	}
	serveCtx, stopServing := context.WithCancel(ctx)
	serving := testkit.Go(func() error { return owner.Serve(serveCtx) })
	t.Cleanup(func() { stopServing(); _ = serving() })

	// Bob sees the files in his own mount.
	WaitForFileOnMount(t, filepath.Join(bobRoot, export.Catalog), 30*time.Second)
	WaitForFileOnMount(t, filepath.Join(bobRoot, "tools", "search_docs.json"), 30*time.Second)
	WaitForFileOnMount(t, filepath.Join(bobRoot, "resources", "docs", "guide", "intro"), 30*time.Second)

	testkit.Run(t, func() error {
		seen, err := export.Load(bobRoot)
		if err != nil {
			return err
		}
		intro, err := os.ReadFile(filepath.Join(bobRoot, "resources", "docs", "guide", "intro"))
		if err != nil {
			return err
		}
		_, shErr := os.Stat(filepath.Join(bobRoot, "tools", "search_docs"))

		pace := call.Pace{Caller: 10 * time.Millisecond}
		args := json.RawMessage(`{"query":"a call that crossed two mounts"}`)
		start := time.Now()
		res, err := call.Send(ctx, bobRoot, call.Request{Tool: "search_docs", Arguments: args, From: "bob"}, pace)
		if err != nil {
			return err
		}
		t.Logf("one call through two mounts on loopback: %s", time.Since(start))
		refused, err := call.Send(ctx, bobRoot, call.Request{Tool: "private_notes", From: "bob"}, pace)
		if err != nil {
			return err
		}
		return fp.All(
			fp.Len("tools Bob sees", seen.Tools, 2),
			fp.Equal("a resource read as a file", string(intro), "Read this first."),
			fp.True("no script in a shared folder", os.IsNotExist(shErr)),
			fp.Equal("status", res.Status, call.StatusOK),
			fp.Equal("the answer", string(res.Tool.Structured), string(args)),
			fp.Equal("the tool ran once, on Alice's side", fx.Calls("search_docs"), 1),
			fp.Equal("a tool Alice did not list", refused.Status, call.StatusRefused),
			fp.True("says why", strings.Contains(refused.Message, "does not share the tool")),
			fp.Equal("and it did not run", fx.Calls("private_notes"), 0),
		)
	})
}
