// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package export_test

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/fp"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/catalog"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/client"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/export"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/mcptest"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
)

func fixture() *mcptest.Server {
	return &mcptest.Server{
		NoLegacy: true,
		Tools: []mcptest.Tool{
			mcptest.Echo("search", `{"type":"object","properties":{"query":{"type":"string"}}}`),
			{Name: "it's odd", Description: "A name with a quote.\nTwo lines.", Run: func(json.RawMessage) map[string]any { return map[string]any{} }},
		},
		Resources: []mcptest.Resource{
			{URI: "foo://a/b/c", Name: "c", MimeType: "text/plain", Text: "abc"},
			{URI: "foo://a/bin", Blob: []byte{0, 255}},
			{URI: "foo://a/multi", Parts: []mcptest.Resource{{URI: "foo://a/multi#1", Text: "one"}, {URI: "foo://a/multi#2", Text: "two"}}},
			{URI: "foo://a/big", Text: strings.Repeat("x", 4096)},
		},
		Skills: []mcptest.Skill{
			{Name: "demo", Description: "A demo.", Files: []mcptest.SkillFile{
				{URI: "skill://demo/SKILL.md", Text: "---\nname: demo\ndescription: A demo.\n---\nDo it.\n"},
				{URI: "skill://demo/references/guide.txt", Text: "the guide"},
			}},
			{Name: "tampered", Description: "Its bytes changed.", Files: []mcptest.SkillFile{
				{URI: "skill://tampered/SKILL.md", Text: "---\nname: tampered\n---\n"},
				{URI: "skill://tampered/x.txt", Text: "x", Wrong: true},
			}},
		},
	}
}

func connect(t *testing.T, fx *mcptest.Server) (*client.Client, *catalog.Server) {
	t.Helper()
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
	return c, cat
}

func read(t *testing.T, root string, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(b)
}

func TestWrite_AServerBecomesAFolder(t *testing.T) {
	c, cat := connect(t, fixture())
	root := filepath.Join(t.TempDir(), "docs")
	testkit.Run(t, func() error {
		f, err := export.Write(context.Background(), root, cat, c, export.Options{Label: "docs"})
		if err != nil {
			return err
		}
		var tool catalog.Tool
		_ = json.Unmarshal([]byte(read(t, root, "tools/search.json")), &tool)
		loaded, err := export.Load(root)
		if err != nil {
			return err
		}
		return fp.All(
			fp.Equal("a tool's description file", tool.Name, "search"),
			fp.True("its schema", strings.Contains(string(tool.InputSchema), `"query"`)),
			fp.Equal("a resource", read(t, root, "resources/foo/a/b/c"), "abc"),
			fp.Equal("a blob", read(t, root, "resources/foo/a/bin"), "\x00\xff"),
			fp.True("several parts are a JSON list", strings.HasPrefix(read(t, root, "resources/foo/a/multi"), `[{"uri":"foo://a/multi#1"`)),
			fp.Equal("a skill file", read(t, root, "skills/demo/references/guide.txt"), "the guide"),
			fp.True("a SKILL.md", strings.HasPrefix(read(t, root, "skills/demo/SKILL.md"), "---\nname: demo")),
			// A skill with one file that does not match its digest is left out whole.
			fp.True("no file of the tampered skill", strings.HasPrefix(read(t, root, "skills/tampered/SKILL.md"), "<")),
			fp.True("the catalog says why", strings.Contains(read(t, root, "catalog.json"), "do not match the published digest")),
			fp.Len("tools in the catalog", loaded.Tools, 2),
			fp.True("a written resource is marked", loaded.Resources[0].Written),
			fp.True("the readme names the folder", strings.HasPrefix(read(t, root, "README.md"), "# docs\n")),
			// A folder for other machines holds no script.
			fp.False("no script", slices.Contains(f.Files, "tools/search")),
			fp.False("no cmd script", slices.Contains(f.Files, "tools/search.cmd")),
		)
	})
}

func TestWrite_ScriptsOnlyWithADriver(t *testing.T) {
	c, cat := connect(t, fixture())
	root := filepath.Join(t.TempDir(), "local")
	testkit.Run(t, func() error {
		f, err := export.Write(context.Background(), root, cat, c, export.Options{Driver: "/opt/it's here/kd"})
		if err != nil {
			return err
		}
		sh := read(t, root, "tools/search")
		odd := read(t, root, "tools/it%27s%20odd")
		st, err := os.Stat(filepath.Join(root, "tools", "search"))
		if err != nil {
			return err
		}
		// Windows keeps no run bit on a file: there the .cmd script is the one that runs.
		canRun := runtime.GOOS == "windows" || st.Mode()&0o100 != 0
		return fp.All(
			fp.True("a script per tool", slices.Contains(f.Files, "tools/search") && slices.Contains(f.Files, "tools/search.cmd")),
			fp.True("it starts as a shell script", strings.HasPrefix(sh, "#!/bin/sh\n# search\n")),
			// The driver path is one shell word, whatever it holds.
			fp.True("it runs the driver", strings.HasSuffix(sh, `exec '/opt/it'\''s here/kd' mcpfs invoke "$0" "$@"`+"\n")),
			fp.True("a description of two lines is two comment lines", strings.Contains(odd, "# A name with a quote.\n# Two lines.\n")),
			fp.Equal("the Windows script", read(t, root, "tools/search.cmd"), "@echo off\r\n\"/opt/it's here/kd\" mcpfs invoke \"%~f0\" %*\r\n"),
			fp.True("the script can be run", canRun),
		)
	})
}

func TestWrite_ResourcesStopAtTheBudget(t *testing.T) {
	c, cat := connect(t, fixture())
	root := filepath.Join(t.TempDir(), "small")
	testkit.Run(t, func() error {
		_, err := export.Write(context.Background(), root, cat, c, export.Options{ResourceBytes: 1024, ResourceCount: 2})
		if err != nil {
			return err
		}
		by := map[string]catalog.Resource{}
		for _, r := range cat.Resources {
			by[r.URI] = r
		}
		return fp.All(
			// Sorted by address: b/c and big come first; big is over the room.
			fp.True("a small one is written", by["foo://a/b/c"].Written),
			fp.False("one over the room is not", by["foo://a/big"].Written),
			fp.True("and says so", strings.Contains(by["foo://a/big"].Note, "read call")),
			fp.True("the second small one is written", by["foo://a/bin"].Written),
			fp.False("the count is two", by["foo://a/multi"].Written),
		)
	})
}

func TestRemove_TakesOnlyWhatWriteMade(t *testing.T) {
	c, cat := connect(t, fixture())
	base := t.TempDir()
	root := filepath.Join(base, "docs")
	testkit.Run(t, func() error {
		f, err := export.Write(context.Background(), root, cat, c, export.Options{})
		if err != nil {
			return err
		}
		// A file of someone else in the folder, and one outside it that a bad
		// list tries to reach.
		mine := filepath.Join(root, "resources", "foo", "notes.txt")
		outside := filepath.Join(base, "outside.txt")
		for _, p := range []string{mine, outside} {
			if err := os.WriteFile(p, []byte("keep"), 0o600); err != nil {
				return err
			}
		}
		export.Remove(root, append(f.Files, "../outside.txt", filepath.ToSlash(outside)))
		_, errMine := os.Stat(mine)
		_, errOutside := os.Stat(outside)
		_, errCatalog := os.Stat(filepath.Join(root, export.Catalog))
		_, errSkills := os.Stat(filepath.Join(root, export.Skills))
		return fp.All(
			fp.NoErr("a file Write did not make stays", errMine),
			fp.NoErr("a file outside the folder stays", errOutside),
			fp.True("the catalog is gone", os.IsNotExist(errCatalog)),
			fp.True("an emptied folder is gone", os.IsNotExist(errSkills)),
		)
	})
}

// The names in a catalog come from a server. Whatever they hold, nothing is written outside
// the folder.
func TestWrite_NothingLeavesTheFolder(t *testing.T) {
	type tc struct {
		name string
		cat  catalog.Server
	}
	cases := []tc{
		{"a tool file that climbs out", catalog.Server{Tools: []catalog.Tool{{Name: "x", File: "../../escaped"}}}},
		{"a resource path that climbs out", catalog.Server{Resources: []catalog.Resource{{URI: "a://b", Path: "../../../escaped"}}}},
	}
	testkit.RunTable(t, cases, func(c tc) string { return c.name }, func(t *testing.T, c tc) error {
		top := t.TempDir()
		root := filepath.Join(top, "a", "b", "srv")
		_, err := export.Write(context.Background(), root, &c.cat, oneResource{}, export.Options{})
		var outside []string
		_ = filepath.WalkDir(top, func(path string, d os.DirEntry, _ error) error {
			if d != nil && !d.IsDir() && !strings.HasPrefix(path, root+string(filepath.Separator)) {
				outside = append(outside, path)
			}
			return nil
		})
		return fp.All(
			fp.True("the write is refused", err != nil && strings.Contains(err.Error(), "not a path inside the folder")),
			fp.Len("files outside the folder", outside, 0),
		)
	})
}

// oneResource answers every read with one small text.
type oneResource struct{}

func (oneResource) ReadResource(context.Context, string) ([]client.Content, error) {
	return []client.Content{{Text: "x"}}, nil
}

// The Windows script names the kd program inside quotes. A percent sign in its path is
// written twice, or the command line would read it as the start of a variable.
func TestWrite_AWindowsScriptKeepsAPercentSign(t *testing.T) {
	c, cat := connect(t, fixture())
	root := filepath.Join(t.TempDir(), "local")
	testkit.Run(t, func() error {
		if _, err := export.Write(context.Background(), root, cat, c, export.Options{Driver: `C:\Users\50%off\kd.exe`}); err != nil {
			return err
		}
		return fp.Equal("the Windows script", read(t, root, "tools/search.cmd"),
			"@echo off\r\n\"C:\\Users\\50%%off\\kd.exe\" mcpfs invoke \"%~f0\" %*\r\n")
	})
}

// A file of a folder that another machine wrote is read with a bound, and only when it is
// a regular file.
func TestReadCapped(t *testing.T) {
	dir := t.TempDir()
	small, big, link := filepath.Join(dir, "small"), filepath.Join(dir, "big"), filepath.Join(dir, "link")
	if err := os.WriteFile(small, []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(big, []byte("123456"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkErr := os.Symlink(small, link)
	testkit.Run(t, func() error {
		got, err := export.ReadCapped(small, 5)
		_, bigErr := export.ReadCapped(big, 5)
		_, dirErr := export.ReadCapped(dir, 5)
		_, goneErr := export.ReadCapped(filepath.Join(dir, "gone"), 5)
		checks := []error{
			fp.NoErr("a file at the limit", err),
			fp.Equal("its bytes", string(got), "12345"),
			fp.ErrIs("a file over the limit", bigErr, export.ErrTooLarge),
			fp.WantErr("a folder", dirErr),
			fp.True("a file that is not there says so", os.IsNotExist(goneErr)),
		}
		if linkErr == nil {
			// A limit far over the link's own size: it is refused for what it is.
			_, err := export.ReadCapped(link, 1<<20)
			checks = append(checks, fp.True("a link is refused as not a regular file",
				err != nil && strings.Contains(err.Error(), "not a regular file")))
		}
		return fp.All(checks...)
	})
}
