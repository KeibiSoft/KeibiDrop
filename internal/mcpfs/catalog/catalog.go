// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/client"
)

// Limits bound what one server may put in a folder. Zero fields take the
// defaults.
type Limits struct {
	// Entries is the most tools, resources and skill files together.
	Entries int
	// Bytes is the most text the lists may hold (names, descriptions, schemas).
	Bytes int64
}

// Default limits: the same sizes OpenAI's mcpfs fixes for a mount.
const (
	DefaultEntries = 262144
	DefaultBytes   = 64 << 20
)

// Limits of the Skills extension for one skill.
const (
	skillMaxFiles = 512
	skillMaxBytes = 16 << 20
)

// maxPath is the longest path under resources/ or skills/. A longer one goes
// under ~long/<hash>, so the whole path stays under what Windows takes.
const maxPath = 200

const nameLong = "~long"

func (l Limits) withDefaults() Limits {
	if l.Entries <= 0 {
		l.Entries = DefaultEntries
	}
	if l.Bytes <= 0 {
		l.Bytes = DefaultBytes
	}
	return l
}

// ErrOverLimit is returned when a server lists more than the limits allow.
var ErrOverLimit = errors.New("the server lists more than this folder may hold")

// Tool is one tool with its file name under tools/.
type Tool struct {
	File         string          `json:"file"`
	Name         string          `json:"name"`
	Title        string          `json:"title,omitempty"`
	Description  string          `json:"description,omitempty"`
	InputSchema  json.RawMessage `json:"inputSchema,omitempty"`
	OutputSchema json.RawMessage `json:"outputSchema,omitempty"`
}

// Resource is one listed resource with its path under resources/. Written
// says whether its bytes are in the folder; when they are not, Note says why,
// and a read call fetches them.
type Resource struct {
	Path        string `json:"path"`
	URI         string `json:"uri"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
	Size        *int64 `json:"size,omitempty"`
	Written     bool   `json:"written"`
	Note        string `json:"note,omitempty"`
}

// SkillFile is one file of a skill with its path under skills/.
type SkillFile struct {
	Path   string `json:"path"`
	URI    string `json:"uri"`
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

// Skill is one skill. Skipped says why its files are not written, when they
// are not.
type Skill struct {
	URI         string      `json:"uri"`
	Name        string      `json:"name"`
	Description string      `json:"description,omitempty"`
	Files       []SkillFile `json:"files,omitempty"`
	Dynamic     bool        `json:"dynamic,omitempty"`
	Skipped     string      `json:"skipped,omitempty"`
}

// ServerInfo is the part of a server's own description a folder keeps.
type ServerInfo struct {
	Name         string `json:"name,omitempty"`
	Version      string `json:"version,omitempty"`
	Protocol     string `json:"protocol"`
	Instructions string `json:"instructions,omitempty"`
}

// Server is everything one server lists, with its file names.
type Server struct {
	Server    ServerInfo `json:"server"`
	Tools     []Tool     `json:"tools"`
	Resources []Resource `json:"resources"`
	Skills    []Skill    `json:"skills"`
}

// missing reports whether err says the server has no such list.
func missing(err error) bool {
	var rerr *client.RPCError
	return errors.As(err, &rerr) && rerr.Code == -32601
}

// Discover reads the server's lists once and gives every entry its file name.
func Discover(ctx context.Context, c *client.Client, lim Limits) (*Server, error) {
	lim = lim.withDefaults()
	info := c.Info()
	s := &Server{Server: ServerInfo{
		Name: info.Name, Version: info.Version, Protocol: info.Protocol, Instructions: info.Instructions,
	}}

	tools, err := c.ListTools(ctx, lim.Entries)
	if err != nil && !missing(err) {
		return nil, err
	}
	resources, err := c.ListResources(ctx, lim.Entries)
	if err != nil && !missing(err) {
		return nil, err
	}
	var skills []client.Skill
	if info.Skills {
		if skills, err = c.ListSkills(ctx, lim.Entries); err != nil && !missing(err) {
			return nil, err
		}
	}

	entries := len(tools) + len(resources)
	var size int64
	for _, t := range tools {
		size += int64(len(t.Name) + len(t.Title) + len(t.Description) + len(t.InputSchema) + len(t.OutputSchema))
	}
	for _, r := range resources {
		size += int64(len(r.URI) + len(r.Name) + len(r.Title) + len(r.Description))
	}
	for _, sk := range skills {
		entries += len(sk.Files)
		size += int64(len(sk.URI) + len(sk.Frontmatter))
		for _, f := range sk.Files {
			size += int64(len(f.URI) + len(f.Digest))
		}
	}
	if entries > lim.Entries {
		return nil, fmt.Errorf("%w: %d entries, the limit is %d", ErrOverLimit, entries, lim.Entries)
	}
	if size > lim.Bytes {
		return nil, fmt.Errorf("%w: %d bytes of names and schemas, the limit is %d", ErrOverLimit, size, lim.Bytes)
	}

	s.Tools = placeTools(tools)
	s.Resources = placeResources(resources)
	s.Skills = placeSkills(skills)
	return s, nil
}

// placeTools gives each tool a file name. A tool owns three names: the script,
// the script with .cmd, and the description with .json. Names are compared
// without regard to case, as Windows and a default macOS disk do.
func placeTools(tools []client.Tool) []Tool {
	sort.SliceStable(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	taken := map[string]bool{}
	claim := func(f string) bool {
		keys := []string{strings.ToLower(f), strings.ToLower(f) + ".json", strings.ToLower(f) + ".cmd"}
		for _, k := range keys {
			if taken[k] {
				return false
			}
		}
		for _, k := range keys {
			taken[k] = true
		}
		return true
	}
	out := make([]Tool, 0, len(tools))
	seen := map[string]bool{}
	for _, t := range tools {
		if seen[t.Name] {
			continue // a server that lists one name twice: the first one stands
		}
		seen[t.Name] = true
		file := Component(t.Name)
		for n := 0; !claim(file); n++ {
			file = withHash(Component(t.Name), fmt.Sprintf("%s#%d", t.Name, n))
		}
		out = append(out, Tool{
			File: file, Name: t.Name, Title: t.Title, Description: t.Description,
			InputSchema: t.InputSchema, OutputSchema: t.OutputSchema,
		})
	}
	return out
}

// withHash ends name with a hash of key, cut so that the result fits.
func withHash(name, key string) string {
	tail := "~" + shortHash(key)
	if room := maxComponent - len(tail); len(name) > room {
		name = name[:room]
		if i := strings.LastIndexByte(name, '%'); i >= len(name)-2 {
			name = name[:i] // never end inside a %XX
		}
	}
	return name + tail
}

// tree places paths in folders. Two names that differ only by case, in one
// folder, would be one file on Windows: the second gets a hash at its end. A
// path that is both a file and a folder keeps its bytes in <path>/~value.
type tree struct {
	kids map[string]*tree // by lower-case name
	name string
	leaf bool
}

func newTree() *tree { return &tree{kids: map[string]*tree{}} }

// insert adds a path and returns the names it got, one per piece.
func (t *tree) insert(parts []string) []string {
	got := make([]string, 0, len(parts))
	at := t
	for _, p := range parts {
		name := p
		kid := at.kids[strings.ToLower(name)]
		for n := 0; kid != nil && kid.name != name; n++ {
			name = withHash(p, fmt.Sprintf("%s#%d", p, n))
			kid = at.kids[strings.ToLower(name)]
		}
		if kid == nil {
			kid = newTree()
			kid.name = name
			at.kids[strings.ToLower(name)] = kid
		}
		got = append(got, name)
		at = kid
	}
	at.leaf = true
	return got
}

// isFolder reports whether the path of names also holds other paths.
func (t *tree) isFolder(names []string) bool {
	at := t
	for _, n := range names {
		at = at.kids[strings.ToLower(n)]
		if at == nil {
			return false
		}
	}
	return len(at.kids) > 0
}

// finish joins the names of one path. key is what the path stands for (the
// address); it names the ~long folder of a path that is too long.
func (t *tree) finish(names []string, key string) string {
	if t.isFolder(names) {
		names = append(append([]string{}, names...), nameValue)
	}
	p := strings.Join(names, "/")
	if len(p) > maxPath {
		return nameLong + "/" + shortHash(key) + shortHash("more:"+key)
	}
	return p
}

func placeResources(resources []client.Resource) []Resource {
	sort.SliceStable(resources, func(i, j int) bool { return resources[i].URI < resources[j].URI })
	t := newTree()
	type placed struct {
		r     client.Resource
		names []string
	}
	var all []placed
	seen := map[string]bool{}
	for _, r := range resources {
		if r.URI == "" || seen[r.URI] {
			continue
		}
		seen[r.URI] = true
		all = append(all, placed{r, t.insert(AddressPath(r.URI))})
	}
	out := make([]Resource, 0, len(all))
	for _, p := range all {
		out = append(out, Resource{
			Path: t.finish(p.names, p.r.URI), URI: p.r.URI, Name: p.r.Name,
			Description: p.r.Description, MimeType: p.r.MimeType, Size: p.r.Size,
		})
	}
	return out
}

// skillRoot is the address of a skill's folder: its SKILL.md address without
// the file name.
func skillRoot(uri string) (string, bool) {
	return strings.CutSuffix(uri, "/SKILL.md")
}

func placeSkills(skills []client.Skill) []Skill {
	sort.SliceStable(skills, func(i, j int) bool { return skills[i].URI < skills[j].URI })
	t := newTree()
	type placedFile struct {
		f     client.SkillFile
		names []string
	}
	type placed struct {
		sk    Skill
		files []placedFile
	}
	var all []placed
	seen := map[string]bool{}
	for _, sk := range skills {
		if seen[sk.URI] {
			continue
		}
		seen[sk.URI] = true
		p := placed{sk: Skill{URI: sk.URI, Name: sk.Name, Description: sk.Description, Dynamic: sk.Dynamic}}
		root, ok := skillRoot(sk.URI)
		switch {
		case !ok:
			p.sk.Skipped = "its address does not end in /SKILL.md"
		case sk.Dynamic:
			p.sk.Skipped = "the server publishes no file list for it"
		case len(sk.Files) > skillMaxFiles:
			p.sk.Skipped = fmt.Sprintf("it has %d files, the limit is %d", len(sk.Files), skillMaxFiles)
		default:
			var total int64
			for _, f := range sk.Files {
				total += f.Size
				if f.URI != sk.URI && !strings.HasPrefix(f.URI, root+"/") {
					p.sk.Skipped = "it lists a file outside its own folder: " + f.URI
				}
				if f.Size < 0 {
					p.sk.Skipped = "it lists a file with a negative size: " + f.URI
				}
			}
			if total > skillMaxBytes {
				p.sk.Skipped = fmt.Sprintf("its files take %d bytes, the limit is %d", total, skillMaxBytes)
			}
		}
		if p.sk.Skipped == "" {
			for _, f := range sk.Files {
				p.files = append(p.files, placedFile{f, t.insert(SkillPath(f.URI))})
			}
		}
		all = append(all, p)
	}
	out := make([]Skill, 0, len(all))
	for _, p := range all {
		for _, f := range p.files {
			p.sk.Files = append(p.sk.Files, SkillFile{
				Path: t.finish(f.names, f.f.URI), URI: f.f.URI, Digest: f.f.Digest, Size: f.f.Size,
			})
		}
		out = append(out, p.sk)
	}
	return out
}

// FindTool returns the tool a person or a script names: by its real name, or
// by its file name.
func (s *Server) FindTool(name string) (Tool, bool) {
	for _, t := range s.Tools {
		if t.Name == name {
			return t, true
		}
	}
	for _, t := range s.Tools {
		if t.File == name {
			return t, true
		}
	}
	return Tool{}, false
}
