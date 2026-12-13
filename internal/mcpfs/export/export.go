// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// Package export writes one MCP server out as a folder of plain files: the
// tools as descriptions (and, in a folder for this machine only, as scripts),
// the resources and the skills as files, and the list of all of it.
package export

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/mailbox"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/catalog"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/client"
)

// Folder and file names inside an exported folder.
const (
	Tools     = "tools"
	Resources = "resources"
	Skills    = "skills"
	Calls     = "calls"
	Results   = "results"
	Catalog   = "catalog.json"
	Readme    = "README.md"
)

// Default budget for resource bytes written into a folder: the sizes OpenAI's
// mcpfs keeps in memory for one server.
const (
	DefaultResourceCount = 256
	DefaultResourceBytes = 16 << 20
)

// Reader reads one resource. *client.Client is one.
type Reader interface {
	ReadResource(ctx context.Context, uri string) ([]client.Content, error)
}

// Options say how a folder is written.
type Options struct {
	// Label is the name the owner gave this server.
	Label string
	// Driver is the kd program the tool scripts run. Empty means no scripts:
	// a folder that other machines see holds no script, since a script made
	// on one machine must never run on another.
	Driver string
	// ResourceCount and ResourceBytes bound the resources written as files.
	// Zero takes the defaults; a negative count writes none.
	ResourceCount int
	ResourceBytes int64
}

// Folder is one exported server: where it is and what was written.
type Folder struct {
	Root    string
	Catalog *catalog.Server
	// Files are the paths written, relative to Root, with slashes.
	Files []string
}

// Write writes s at root and returns what it wrote. It fetches resource and
// skill bytes through r while the budget lasts. A resource it cannot read is
// noted in the catalog and does not stop the rest.
func Write(ctx context.Context, root string, s *catalog.Server, r Reader, opt Options) (*Folder, error) {
	f := &Folder{Root: root, Catalog: s}
	for _, d := range []string{"", Tools, Calls, Results} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			return nil, err
		}
	}
	for _, t := range s.Tools {
		def, err := json.MarshalIndent(t, "", "  ")
		if err != nil {
			return nil, err
		}
		if err := f.put(Tools+"/"+t.File+".json", append(def, '\n'), 0o600); err != nil {
			return nil, err
		}
		if opt.Driver == "" {
			continue
		}
		if err := f.put(Tools+"/"+t.File, []byte(shScript(t, opt.Driver)), 0o700); err != nil {
			return nil, err
		}
		if err := f.put(Tools+"/"+t.File+".cmd", []byte(cmdScript(opt.Driver)), 0o700); err != nil {
			return nil, err
		}
	}
	if err := f.writeResources(ctx, r, opt); err != nil {
		return nil, err
	}
	if err := f.writeSkills(ctx, r); err != nil {
		return nil, err
	}
	list, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := f.put(Catalog, append(list, '\n'), 0o600); err != nil {
		return nil, err
	}
	if err := f.put(Readme, []byte(readme(s, opt)), 0o600); err != nil {
		return nil, err
	}
	sort.Strings(f.Files)
	return f, nil
}

// put writes one file under the root, through a temporary name and a rename.
// The names come from a server. The catalog makes them safe; this is the one
// place every write passes, so it checks again that the path stays inside.
func (f *Folder) put(rel string, data []byte, mode os.FileMode) error {
	if !filepath.IsLocal(filepath.FromSlash(rel)) {
		return fmt.Errorf("refusing to write %q: it is not a path inside the folder", rel)
	}
	full := filepath.Join(f.Root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		return err
	}
	if err := mailbox.WriteAtomic(full, data, mode); err != nil {
		return fmt.Errorf("write %s: %w", rel, err)
	}
	f.Files = append(f.Files, rel)
	return nil
}

// body is the bytes of a read resource: the one part as it is, or several
// parts as a JSON array that keeps each of them.
func body(parts []client.Content) ([]byte, error) {
	if len(parts) == 1 {
		return parts[0].Bytes(), nil
	}
	type part struct {
		URI      string `json:"uri,omitempty"`
		MimeType string `json:"mimeType,omitempty"`
		Text     string `json:"text,omitempty"`
		Blob     []byte `json:"blob,omitempty"`
	}
	out := make([]part, 0, len(parts))
	for _, p := range parts {
		out = append(out, part{URI: p.URI, MimeType: p.MimeType, Text: p.Text, Blob: p.Blob})
	}
	return json.Marshal(out)
}

func (f *Folder) writeResources(ctx context.Context, r Reader, opt Options) error {
	count, room := opt.ResourceCount, opt.ResourceBytes
	if count == 0 {
		count = DefaultResourceCount
	}
	if room <= 0 {
		room = DefaultResourceBytes
	}
	for i := range f.Catalog.Resources {
		res := &f.Catalog.Resources[i]
		if err := ctx.Err(); err != nil {
			return err
		}
		if count <= 0 {
			res.Note = "not written: the folder holds its share of resources; read it with a read call"
			continue
		}
		if res.Size != nil && *res.Size > room {
			res.Note = "not written: larger than the room left; read it with a read call"
			continue
		}
		parts, err := r.ReadResource(ctx, res.URI)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			res.Note = "not written: " + err.Error()
			continue
		}
		data, err := body(parts)
		if err != nil {
			return err
		}
		if int64(len(data)) > room {
			res.Note = "not written: larger than the room left; read it with a read call"
			continue
		}
		if err := f.put(Resources+"/"+res.Path, data, 0o600); err != nil {
			return err
		}
		res.Written = true
		count--
		room -= int64(len(data))
	}
	return nil
}

// errDigest marks a skill file whose bytes are not the ones the server
// published.
var errDigest = errors.New("the bytes do not match the published digest")

// writeSkills writes each skill whose every file matches its published size
// and SHA-256 digest. One file that does not match leaves the whole skill
// out: a skill is acted on as a unit.
func (f *Folder) writeSkills(ctx context.Context, r Reader) error {
	for i := range f.Catalog.Skills {
		sk := &f.Catalog.Skills[i]
		if sk.Skipped != "" {
			continue
		}
		files := make(map[string][]byte, len(sk.Files))
		for _, sf := range sk.Files {
			if err := ctx.Err(); err != nil {
				return err
			}
			data, err := readSkillFile(ctx, r, sf)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				sk.Skipped = fmt.Sprintf("%s: %v", sf.URI, err)
				break
			}
			files[sf.Path] = data
		}
		if sk.Skipped != "" {
			sk.Files = nil
			continue
		}
		for _, sf := range sk.Files {
			if err := f.put(Skills+"/"+sf.Path, files[sf.Path], 0o600); err != nil {
				return err
			}
		}
	}
	return nil
}

func readSkillFile(ctx context.Context, r Reader, sf catalog.SkillFile) ([]byte, error) {
	parts, err := r.ReadResource(ctx, sf.URI)
	if err != nil {
		return nil, err
	}
	if len(parts) != 1 {
		return nil, fmt.Errorf("the server answered %d parts for one file", len(parts))
	}
	data := parts[0].Bytes()
	if int64(len(data)) != sf.Size {
		return nil, fmt.Errorf("%w: %d bytes, published %d", errDigest, len(data), sf.Size)
	}
	sum := sha256.Sum256(data)
	if want := "sha256:" + hex.EncodeToString(sum[:]); want != sf.Digest {
		return nil, errDigest
	}
	return data, nil
}

// shQuote writes s as one word of a POSIX shell.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// commentLines writes text as shell comment lines.
func commentLines(text string) string {
	var b strings.Builder
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		b.WriteString("#")
		if line = strings.TrimRight(line, " \t\r"); line != "" {
			b.WriteString(" " + line)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// shScript is the script of one tool for a POSIX shell. It holds no logic:
// the kd program reads the tool's description and does the call.
func shScript(t catalog.Tool, driver string) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString(commentLines(t.Name))
	if t.Description != "" {
		b.WriteString("#\n")
		b.WriteString(commentLines(t.Description))
	}
	b.WriteString("#\n# Run it with --help to see its parameters.\n")
	b.WriteString("exec " + shQuote(driver) + ` mcpfs invoke "$0" "$@"` + "\n")
	return b.String()
}

// cmdScript is the same for the Windows command line.
func cmdScript(driver string) string {
	// A percent sign in a batch file starts a variable: a path that holds one
	// has it written twice.
	return "@echo off\r\n\"" + strings.ReplaceAll(driver, "%", "%%") + "\" mcpfs invoke \"%~f0\" %*\r\n"
}

func readme(s *catalog.Server, opt Options) string {
	name := opt.Label
	if name == "" {
		name = s.Server.Name
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", name)
	b.WriteString("This folder is an MCP (Model Context Protocol) server written out as files by KeibiDrop.\n\n")
	fmt.Fprintf(&b, "- `%s/NAME.json`: one tool, with its description and its input schema (%d)\n", Tools, len(s.Tools))
	fmt.Fprintf(&b, "- `%s/`: the server's resources as files (%d listed)\n", Resources, len(s.Resources))
	fmt.Fprintf(&b, "- `%s/`: the server's skills as files (%d listed)\n", Skills, len(s.Skills))
	fmt.Fprintf(&b, "- `%s`: the list of everything above\n\n", Catalog)
	b.WriteString("Run a tool from any machine that sees this folder:\n\n")
	b.WriteString("    kd mcpfs call PATH/tools/NAME.json --parameter value\n")
	b.WriteString("    kd mcpfs call PATH/tools/NAME.json '{\"parameter\": \"value\"}'\n")
	b.WriteString("    kd mcpfs call PATH/tools/NAME.json --help\n\n")
	b.WriteString("The answer is printed. A tool error gives a non-zero exit code.\n")
	if opt.Driver != "" {
		b.WriteString("On this machine each tool is also a script: `tools/NAME --parameter value`.\n")
	}
	b.WriteString("\nThe machine that shares this folder runs the tool; the call and the answer travel as\n")
	b.WriteString("files in `calls/` and `results/`. `kd` never runs a file from this folder.\n")
	if s.Server.Instructions != "" {
		b.WriteString("\n## From the server\n\n" + strings.TrimSpace(s.Server.Instructions) + "\n")
	}
	return b.String()
}

// ErrTooLarge is what ReadCapped returns for a file over its limit.
var ErrTooLarge = errors.New("the file is over the size limit")

// MaxCatalog bounds the catalog file a folder may hold: the catalog budget
// and room for its JSON.
const MaxCatalog = 96 << 20

// ReadCapped reads one file of an exported folder. The folder may be one that
// a friend's machine wrote, so nothing in it is trusted: a file over limit is
// ErrTooLarge and is not read, and a thing that is not a regular file (a
// link, a pipe) is an error. The read itself stops at the limit too, for a
// file that grows after the first look.
func ReadCapped(path string, limit int64) ([]byte, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if st.Size() > limit {
		return nil, fmt.Errorf("%s holds %d bytes, the limit is %d: %w", path, st.Size(), limit, ErrTooLarge)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s grew over the limit of %d bytes: %w", path, limit, ErrTooLarge)
	}
	return data, nil
}

// Load reads the catalog of an exported folder.
func Load(root string) (*catalog.Server, error) {
	data, err := ReadCapped(filepath.Join(root, Catalog), MaxCatalog)
	if err != nil {
		return nil, err
	}
	var s catalog.Server
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(root, Catalog), err)
	}
	return &s, nil
}

// Remove deletes the files a Write made, then the folders it left empty. It
// deletes nothing else: a path outside the root, or one it did not write,
// stays.
func Remove(root string, files []string) {
	dirs := map[string]bool{}
	for _, rel := range files {
		clean := filepath.Clean(filepath.FromSlash(rel))
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			continue
		}
		_ = os.Remove(filepath.Join(root, clean))
		for d := filepath.Dir(clean); d != "." && d != string(filepath.Separator); d = filepath.Dir(d) {
			dirs[d] = true
		}
	}
	// Deepest folders first; Remove fails on one that still holds a file.
	deep := make([]string, 0, len(dirs))
	for d := range dirs {
		deep = append(deep, d)
	}
	sort.Slice(deep, func(i, j int) bool { return len(deep[i]) > len(deep[j]) })
	for _, d := range append(deep, Calls, Results, Tools) {
		_ = os.Remove(filepath.Join(root, d))
	}
	_ = os.Remove(root)
}
