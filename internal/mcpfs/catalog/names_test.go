// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package catalog

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/fp"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/client"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
)

func TestComponent(t *testing.T) {
	type tc struct{ in, want string }
	cases := []tc{
		{"search_openai_docs", "search_openai_docs"},
		{"", "~empty"},
		{"a b", "a%20b"},
		{"a/b", "a%2Fb"},
		{`a\b:c*d?e"f<g>h|i`, "a%5Cb%3Ac%2Ad%3Fe%22f%3Cg%3Eh%7Ci"},
		{"100%", "100%25"},
		{"~value", "%7Evalue"}, // a server cannot name one of the reserved files
		{".", "%2E"},
		{"..", "%2E%2E"},
		{"name.", "name%2E"}, // Windows drops a dot at the end
		{".hidden", ".hidden"},
		{"größe", "gr%C3%B6%C3%9Fe"},
		{"NUL", "%4EUL"},
		{"nul.txt", "%6Eul.txt"},
		{"com1", "%63om1"},
		{"LPT9.log", "%4CPT9.log"},
		{"console", "console"},
		{"COM10", "COM10"},
		{"tab\there", "tab%09here"},
	}
	testkit.RunTable(t, cases, func(c tc) string { return fmt.Sprintf("%q", c.in) }, func(t *testing.T, c tc) error {
		return fp.Equal("file name", Component(c.in), c.want)
	})
}

// legal reports whether name is a file name Linux, macOS and Windows all take.
func legal(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("%q is not a file name", name)
	}
	if len(name) > maxComponent {
		return fmt.Errorf("%q is %d bytes", name, len(name))
	}
	if strings.ContainsAny(name, `<>:"/\|?*`) || strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return fmt.Errorf("%q holds a byte Windows refuses", name)
	}
	for i := 0; i < len(name); i++ {
		if name[i] < 0x20 || name[i] > 0x7e {
			return fmt.Errorf("%q holds byte %#x", name, name[i])
		}
	}
	if deviceName(name) {
		return fmt.Errorf("%q is a Windows device", name)
	}
	return nil
}

// Component must give a legal name for any bytes, and different names for
// different inputs. The seed is printed on failure; -args -kd.seed is not
// needed, the generator is fixed.
func TestComponent_LegalAndOneToOne(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261207, 1))
	alphabet := []byte("aA.~%/\\: *?\x00\x1f\xc3\xb6NULcom1-_")
	seen := map[string]string{}
	testkit.Run(t, func() error {
		for range 20000 {
			n := rng.IntN(12)
			if rng.IntN(50) == 0 {
				n = 150 + rng.IntN(200) // long enough to be cut
			}
			in := make([]byte, n)
			for i := range in {
				in[i] = alphabet[rng.IntN(len(alphabet))]
			}
			out := Component(string(in))
			if err := legal(out); err != nil {
				return fmt.Errorf("Component(%q): %w", in, err)
			}
			if before, dup := seen[out]; dup && before != string(in) {
				return fmt.Errorf("%q and %q both give %q", before, in, out)
			}
			seen[out] = string(in)
		}
		return nil
	})
}

func TestAddressPath(t *testing.T) {
	type tc struct {
		in   string
		want string
	}
	cases := []tc{
		{"foo://a/b/c", "foo/a/b/c"},
		{"FOO://a/b", "foo/a/b"},
		{"file:///etc/hosts", "file/~empty/etc/hosts"},
		{"file:/etc/hosts", "file/~empty/etc/hosts"},
		{"foo://a/b/", "foo/a/b/~empty"},
		{"foo://a//c", "foo/a/~empty/c"},
		{"foo://a/b?x=1#top", "foo/a/b~suffix%3Fx=1%23top"},
		{"foo://a?x=1", "foo/a~suffix%3Fx=1"},
		{"mailto:me@host", "mailto/~opaque/me@host"},
		{"urn:isbn:0451450523", "urn/~opaque/isbn%3A0451450523"},
		{"foo://a/../b", "foo/a/%2E%2E/b"}, // a dot segment never walks up
		{"no scheme here", "~opaque/no%20scheme%20here"},
		{"1bad://x", "~opaque/1bad%3A%2F%2Fx"},
		{"skill://git-workflow/SKILL.md", "skill/git-workflow/SKILL.md"},
	}
	testkit.RunTable(t, cases, func(c tc) string { return c.in }, func(t *testing.T, c tc) error {
		got := AddressPath(c.in)
		for _, part := range got {
			if err := legal(part); err != nil {
				return err
			}
		}
		return fp.Equal("path", strings.Join(got, "/"), c.want)
	})
}

func TestSkillPath(t *testing.T) {
	testkit.Run(t, func() error {
		return fp.All(
			fp.Equal("skill scheme", strings.Join(SkillPath("skill://acme/billing/refunds/SKILL.md"), "/"), "acme/billing/refunds/SKILL.md"),
			fp.Equal("another scheme", strings.Join(SkillPath("github://o/r/skills/x/SKILL.md"), "/"), "~scheme/github/o/r/skills/x/SKILL.md"),
		)
	})
}

func TestPlaceTools_NamesThatWouldBeOneFile(t *testing.T) {
	// On Windows and on a default macOS disk "Search" and "search" are one
	// file, and the tool "a.json" would overwrite the description of "a".
	tools := []client.Tool{{Name: "search"}, {Name: "Search"}, {Name: "a"}, {Name: "a.json"}, {Name: "a.cmd"}, {Name: "a"}}
	placed := placeTools(tools)
	testkit.Run(t, func() error {
		files := map[string]string{}
		fileOf := map[string]string{}
		for _, p := range placed {
			fileOf[p.Name] = p.File
			for _, f := range []string{p.File, p.File + ".json", p.File + ".cmd"} {
				key := strings.ToLower(f)
				if other, taken := files[key]; taken {
					return fmt.Errorf("the tools %q and %q both write %q", other, p.Name, f)
				}
				files[key] = p.Name
			}
			if err := legal(p.File); err != nil {
				return err
			}
		}
		return fp.All(
			fp.Len("a name listed twice is one tool", placed, 5),
			// Sorted by name, the first one keeps the plain file name.
			fp.Equal("first of a case pair", fileOf["Search"], "Search"),
			fp.True("second of a case pair gets a hash", strings.HasPrefix(fileOf["search"], "search~")),
			fp.Equal("a plain name", fileOf["a"], "a"),
			fp.True("a name that is another tool's description file", strings.HasPrefix(fileOf["a.json"], "a.json~")),
			fp.True("a name that is another tool's script", strings.HasPrefix(fileOf["a.cmd"], "a.cmd~")),
		)
	})
}

func TestPlaceResources_FileAndFolderAndCase(t *testing.T) {
	res := []client.Resource{
		{URI: "foo://a/b"}, {URI: "foo://a/b/c"}, // b is a file and a folder
		{URI: "foo://a/Doc"}, {URI: "foo://a/doc"}, // one name on Windows
		{URI: "foo://a/b"}, // listed twice
		{URI: "foo://a/" + strings.Repeat("d/", 150) + "x"}, // too deep for a path
	}
	placed := placeResources(res)
	byURI := map[string]string{}
	for _, p := range placed {
		byURI[p.URI] = p.Path
	}
	testkit.Run(t, func() error {
		lower := map[string]string{}
		for uri, path := range byURI {
			if other, dup := lower[strings.ToLower(path)]; dup {
				return fmt.Errorf("%s and %s share the path %s", other, uri, path)
			}
			lower[strings.ToLower(path)] = uri
			if len(path) > maxPath {
				return fmt.Errorf("%s: a path of %d bytes", uri, len(path))
			}
		}
		return fp.All(
			fp.Len("placed", placed, 5),
			fp.Equal("the folder's own bytes", byURI["foo://a/b"], "foo/a/b/~value"),
			fp.Equal("its child", byURI["foo://a/b/c"], "foo/a/b/c"),
			fp.Equal("first of a case pair", byURI["foo://a/Doc"], "foo/a/Doc"),
			fp.True("second of a case pair", strings.HasPrefix(byURI["foo://a/doc"], "foo/a/doc~")),
			fp.True("a deep path goes under ~long", strings.HasPrefix(byURI["foo://a/"+strings.Repeat("d/", 150)+"x"], "~long/")),
		)
	})
}

func TestPlaceSkills_RefusesWhatTheExtensionForbids(t *testing.T) {
	file := func(uri string, size int64) client.SkillFile {
		return client.SkillFile{URI: uri, Digest: "sha256:00", Size: size}
	}
	many := make([]client.SkillFile, 0, skillMaxFiles+1)
	for i := range skillMaxFiles + 1 {
		many = append(many, file(fmt.Sprintf("skill://many/f%d", i), 1))
	}
	skills := []client.Skill{
		{URI: "skill://ok/SKILL.md", Name: "ok", Files: []client.SkillFile{file("skill://ok/SKILL.md", 10), file("skill://ok/ref/a.md", 5)}},
		{URI: "skill://escape/SKILL.md", Name: "escape", Files: []client.SkillFile{file("skill://escape/SKILL.md", 1), file("skill://other/secret", 1)}},
		{URI: "skill://big/SKILL.md", Name: "big", Files: []client.SkillFile{file("skill://big/SKILL.md", skillMaxBytes+1)}},
		{URI: "skill://many/SKILL.md", Name: "many", Files: many},
		{URI: "skill://dyn/SKILL.md", Name: "dyn", Dynamic: true},
		{URI: "skill://odd/README.md", Name: "odd", Files: []client.SkillFile{file("skill://odd/README.md", 1)}},
	}
	placed := placeSkills(skills)
	by := map[string]Skill{}
	for _, p := range placed {
		by[p.Name] = p
	}
	testkit.Run(t, func() error {
		return fp.All(
			fp.Equal("a good skill is kept", by["ok"].Skipped, ""),
			fp.Equal("its SKILL.md", by["ok"].Files[0].Path, "ok/SKILL.md"),
			fp.Equal("its second file", by["ok"].Files[1].Path, "ok/ref/a.md"),
			fp.True("a file outside the skill's folder", strings.Contains(by["escape"].Skipped, "outside")),
			fp.True("over 16 MiB", strings.Contains(by["big"].Skipped, "limit")),
			fp.True("over 512 files", strings.Contains(by["many"].Skipped, "limit")),
			fp.True("no file list", by["dyn"].Skipped != "" && by["dyn"].Dynamic),
			fp.True("an address that is not a SKILL.md", by["odd"].Skipped != ""),
			fp.Len("a refused skill writes no file", by["escape"].Files, 0),
		)
	})
}
