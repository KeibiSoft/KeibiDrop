// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// Package argv turns the command line of a tool into the JSON object the
// tool takes, and a tool's answer into what the command prints. The rules are
// the ones OpenAI's mcpfs documents for its tool scripts, so a command line
// written for one works with the other.
package argv

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/call"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/catalog"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/client"
)

// MaxInput is the most JSON read from standard input.
const MaxInput = 8 << 20

// Parsed is one command line, read.
type Parsed struct {
	// Help is true for --help: print the tool's description, call nothing.
	Help bool
	// Pretty is true for --pretty: indent JSON output.
	Pretty bool
	// Arguments is the JSON object to send.
	Arguments json.RawMessage
}

// UsageError is a command line that cannot be read.
type UsageError struct{ Msg string }

func (e *UsageError) Error() string { return e.Msg }

func usage(format string, a ...any) error {
	return &UsageError{Msg: fmt.Sprintf(format, a...)}
}

// schemaView is the part of an input schema the command line needs.
type schemaView struct {
	props      map[string]json.RawMessage
	additional bool // names outside props are allowed
}

func view(schema json.RawMessage) schemaView {
	var s struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Additional json.RawMessage            `json:"additionalProperties"`
	}
	_ = json.Unmarshal(schema, &s)
	return schemaView{props: s.Properties, additional: string(bytes.TrimSpace(s.Additional)) != "false"}
}

// combined reports whether a property's type comes from a reference, a
// pattern or a combination, which a single command-line word cannot follow.
func combined(prop json.RawMessage) bool {
	var keys map[string]json.RawMessage
	if json.Unmarshal(prop, &keys) != nil {
		return false
	}
	for _, k := range []string{"$ref", "anyOf", "oneOf", "allOf", "not", "if", "patternProperties"} {
		if _, ok := keys[k]; ok {
			return true
		}
	}
	return false
}

// value turns the word given for one option into JSON. A string option keeps
// its text, with leading zeroes. Any other declared type takes a JSON value.
// With no declared type, valid JSON is a JSON value and other text a string.
func (s schemaView) value(name, word string) (json.RawMessage, error) {
	prop, known := s.props[name]
	if !known && !s.additional {
		return nil, usage("The tool has no option --%s.", name)
	}
	types := call.Types(prop)
	if len(types) == 0 {
		if known && combined(prop) {
			return nil, usage("Cannot tell the type of --%s. Pass one JSON object, as an argument or on standard input.", name)
		}
		if json.Valid([]byte(word)) {
			return json.RawMessage(word), nil
		}
		return json.Marshal(word)
	}
	if slices.Contains(types, "string") && (word != "null" || !slices.Contains(types, "null")) {
		return json.Marshal(word)
	}
	if !json.Valid([]byte(word)) {
		return nil, usage("--%s takes %s as JSON, and %q is not JSON.", name, strings.Join(types, " or "), word)
	}
	return json.RawMessage(word), nil
}

// boolean reports whether the option may stand alone, meaning true.
func (s schemaView) boolean(name string) bool {
	return slices.Contains(call.Types(s.props[name]), "boolean")
}

// Parse reads the words after the tool's name.
//
//	--name VALUE, --name=VALUE    one option; --name=--x for a value that starts with --
//	--flag                        true, for a boolean option
//	'{"name": "value"}'           the whole object as one word
//	-                             the whole object from standard input
//	(nothing)                     the object from standard input; {} when the
//	                              tool takes no parameters and nothing is piped
//	--help, --pretty[=true|false] for this command, not for the tool
//	--                            every later word is for the tool
//
// stdin is read only when the words ask for it. terminal says whether stdin
// is a terminal; a person at a terminal is told on prompt what to type.
func Parse(schema json.RawMessage, words []string, stdin io.Reader, terminal bool, prompt io.Writer) (Parsed, error) {
	var out Parsed
	s := view(schema)
	type field struct {
		name string
		val  json.RawMessage
	}
	var fields []field
	raw, haveRaw, fromStdin := "", false, false
	prettySet := false
	local := true

	for i := 0; i < len(words); i++ {
		w := words[i]
		if local {
			switch {
			case w == "--help":
				out.Help = true
				return out, nil
			case strings.HasPrefix(w, "--help="):
				return out, usage("--help takes no value.")
			case w == "--":
				local = false
				continue
			}
		}
		if w == "-" && len(fields) == 0 && !haveRaw {
			fromStdin, haveRaw = true, true
			continue
		}
		if !strings.HasPrefix(w, "--") {
			if len(fields) > 0 {
				return out, usage("Expected an option of the form --name VALUE or --name=VALUE.")
			}
			if haveRaw {
				return out, usage("Pass one JSON object, or use --name VALUE options.")
			}
			raw, haveRaw = w, true
			continue
		}
		name, val, hasVal := strings.Cut(w[2:], "=")
		if name == "" {
			return out, usage("Expected a name after --.")
		}
		if local && name == "pretty" {
			if prettySet {
				return out, usage("Duplicate option --pretty.")
			}
			prettySet = true
			switch {
			case hasVal:
			case i+1 < len(words) && (words[i+1] == "true" || words[i+1] == "false"):
				i++
				val = words[i]
			default:
				val = "true"
			}
			if val != "true" && val != "false" {
				return out, usage("--pretty expects true or false.")
			}
			out.Pretty = val == "true"
			continue
		}
		if haveRaw {
			return out, usage("Pass one JSON object, or use --name VALUE options.")
		}
		if !hasVal {
			switch {
			case s.boolean(name) && (i+1 == len(words) || strings.HasPrefix(words[i+1], "--")):
				val = "true"
			case i+1 < len(words) && !strings.HasPrefix(words[i+1], "--"):
				i++
				val = words[i]
			default:
				return out, usage("--%s needs a value. Use --%s=VALUE for a value that starts with --.", name, name)
			}
		}
		if slices.ContainsFunc(fields, func(f field) bool { return f.name == name }) {
			return out, usage("Duplicate option --%s.", name)
		}
		v, err := s.value(name, val)
		if err != nil {
			return out, err
		}
		fields = append(fields, field{name, v})
	}

	switch {
	case len(fields) > 0:
		var b bytes.Buffer
		b.WriteByte('{')
		for i, f := range fields {
			if i > 0 {
				b.WriteByte(',')
			}
			k, _ := json.Marshal(f.name)
			b.Write(k)
			b.WriteByte(':')
			b.Write(f.val)
		}
		b.WriteByte('}')
		out.Arguments = b.Bytes()
		return out, nil
	case haveRaw && !fromStdin:
		return out, object(&out, []byte(raw))
	}

	// No option and no object. A tool with no parameters has nothing to be
	// told: it runs with {}, and standard input is not read. An agent's shell
	// often leaves standard input open and silent, and a call that reads it
	// then waits for good. OpenAI's demo reads it here; "-" asks for that.
	if !fromStdin && len(s.props) == 0 {
		out.Arguments = json.RawMessage("{}")
		return out, nil
	}
	// The object comes from standard input.
	if terminal && prompt != nil {
		fmt.Fprintln(prompt, "Expected a JSON object on standard input. Type it and press Ctrl-D, or use {} for a call with no arguments.")
	}
	data, err := io.ReadAll(io.LimitReader(stdin, MaxInput+1))
	if err != nil {
		return out, err
	}
	if len(data) > MaxInput {
		return out, usage("The input is over %d MiB.", MaxInput>>20)
	}
	return out, object(&out, data)
}

// object sets the arguments from text that must be one JSON object.
func object(out *Parsed, text []byte) error {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(text, &obj); err != nil || obj == nil {
		return usage("Expected one JSON object, like {\"name\": \"value\"}.")
	}
	out.Arguments = bytes.TrimSpace(text)
	return nil
}

// Help is the text --help prints for one tool: its name, its description and
// its options. as is how the person ran the tool.
func Help(t catalog.Tool, as string) string {
	var b strings.Builder
	b.WriteString(t.Name + "\n")
	if t.Title != "" && t.Title != t.Name {
		b.WriteString(t.Title + "\n")
	}
	if d := strings.TrimSpace(t.Description); d != "" {
		b.WriteString("\n" + d + "\n")
	}
	var s struct {
		Required   []string                   `json:"required"`
		Properties map[string]json.RawMessage `json:"properties"`
	}
	_ = json.Unmarshal(t.InputSchema, &s)
	names := make([]string, 0, len(s.Properties))
	for n := range s.Properties {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) > 0 {
		b.WriteString("\nOptions:\n")
	}
	for _, n := range names {
		var p struct {
			Description string `json:"description"`
		}
		_ = json.Unmarshal(s.Properties[n], &p)
		kind := strings.Join(call.Types(s.Properties[n]), " or ")
		if kind == "" {
			kind = "JSON"
			if combined(s.Properties[n]) {
				kind = "JSON, in one object only"
			}
		}
		line := fmt.Sprintf("  --%s  (%s", n, kind)
		if slices.Contains(s.Required, n) {
			line += ", required"
		}
		line += ")"
		if d := strings.Join(strings.Fields(p.Description), " "); d != "" {
			line += "  " + d
		}
		b.WriteString(line + "\n")
	}
	if len(names) == 0 {
		fmt.Fprintf(&b, "\nUsage:\n  %s\n  %s '{\"name\": \"value\"}'\n  %s -      (the JSON object on standard input)\n", as, as, as)
		b.WriteString("\nThe tool lists no parameters: with no argument it runs at once and reads no input.\n")
	} else {
		fmt.Fprintf(&b, "\nUsage:\n  %s --name VALUE ...\n  %s '{\"name\": \"value\"}'\n  %s -      (the JSON object on standard input)\n", as, as, as)
	}
	b.WriteString("\n--pretty indents JSON output. -- ends the options of this command: -- --help=x sends the tool {\"help\":\"x\"}.\n")
	const limit = 64 << 10
	if b.Len() > limit {
		return fmt.Sprintf("%s\n\nUsage:\n  %s --name VALUE ...\n  %s '{\"name\": \"value\"}'\nThe full description is in the tool's .json file.\n", t.Name, as, as)
	}
	return b.String()
}

// Render turns a tool's answer into what the command prints. failed is true
// for an answer that says the tool failed.
//
// It prints structuredContent when the tool sent one, null included. Else it
// prints the content list; a list of one plain text block prints as that
// text, as it is. JSON is one line, or indented with pretty, and ends with a
// new line.
func Render(res *client.ToolResult, pretty bool) (out []byte, failed bool, err error) {
	if res == nil {
		return nil, true, errors.New("no answer to print")
	}
	if res.IsError {
		out, err = marshal(res, pretty)
		return out, true, err
	}
	if res.Structured != nil {
		out, err = reindent(res.Structured, pretty)
		return out, false, err
	}
	var blocks []map[string]json.RawMessage
	if json.Unmarshal(res.Content, &blocks) == nil && len(blocks) == 1 {
		var kind, text string
		_, annotated := blocks[0]["annotations"]
		if json.Unmarshal(blocks[0]["type"], &kind) == nil && kind == "text" && !annotated &&
			json.Unmarshal(blocks[0]["text"], &text) == nil {
			return []byte(text), false, nil
		}
	}
	if len(res.Content) == 0 {
		return []byte("[]\n"), false, nil
	}
	out, err = reindent(res.Content, pretty)
	return out, false, err
}

func marshal(v any, pretty bool) ([]byte, error) {
	var (
		b   []byte
		err error
	)
	if pretty {
		b, err = json.MarshalIndent(v, "", "  ")
	} else {
		b, err = json.Marshal(v)
	}
	return append(b, '\n'), err
}

func reindent(raw json.RawMessage, pretty bool) ([]byte, error) {
	var b bytes.Buffer
	var err error
	if pretty {
		err = json.Indent(&b, raw, "", "  ")
	} else {
		err = json.Compact(&b, raw)
	}
	b.WriteByte('\n')
	return b.Bytes(), err
}
