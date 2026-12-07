// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package argv_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/fp"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/argv"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/catalog"
	"github.com/KeibiSoft/KeibiDrop/internal/mcpfs/client"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
)

// searchSchema is the shape of the docs search tool in OpenAI's README.
const searchSchema = `{"type":"object","properties":{
	"query":{"type":"string","description":"What to look for."},
	"limit":{"type":"integer"},
	"items":{"type":"array"},
	"exact":{"type":"boolean"},
	"code":{"type":"string"},
	"maybe":{"type":["string","null"]},
	"free":{},
	"shape":{"$ref":"#/$defs/shape"},
	"help":{"type":"string"},
	"pretty":{"type":"boolean"}},
	"required":["query"]}`

const noParams = `{"type":"object","properties":{}}`
const closed = `{"type":"object","properties":{"a":{"type":"string"}},"additionalProperties":false}`

func TestParse(t *testing.T) {
	type tc struct {
		name     string
		schema   string
		words    []string
		stdin    string
		terminal bool
		want     string // the arguments; empty when wantErr is set
		wantErr  string
		pretty   bool
	}
	cases := []tc{
		// The three forms OpenAI's README gives for one call.
		{name: "named options", schema: searchSchema, words: []string{"--query", "Responses API streaming", "--limit=1"},
			want: `{"query":"Responses API streaming","limit":1}`},
		{name: "one JSON object on standard input", schema: searchSchema, stdin: `{"query":"Responses API streaming","limit":1}` + "\n",
			want: `{"query":"Responses API streaming","limit":1}`},
		{name: "one JSON object as a word", schema: searchSchema, words: []string{`{"query":"Responses API streaming","limit":1}`},
			want: `{"query":"Responses API streaming","limit":1}`},

		{name: "a string keeps its leading zeroes", schema: searchSchema, words: []string{"--query", "q", "--code", "007"},
			want: `{"query":"q","code":"007"}`},
		{name: "an array as JSON", schema: searchSchema, words: []string{"--query", "q", "--items", "[1,2]"},
			want: `{"query":"q","items":[1,2]}`},
		{name: "a value that starts with two dashes", schema: searchSchema, words: []string{"--query=--literal"},
			want: `{"query":"--literal"}`},
		{name: "a boolean alone is true", schema: searchSchema, words: []string{"--exact", "--query", "q"},
			want: `{"exact":true,"query":"q"}`},
		{name: "a boolean at the end is true", schema: searchSchema, words: []string{"--query", "q", "--exact"},
			want: `{"query":"q","exact":true}`},
		{name: "a boolean with its value", schema: searchSchema, words: []string{"--query", "q", "--exact", "false"},
			want: `{"query":"q","exact":false}`},
		{name: "null where null is allowed", schema: searchSchema, words: []string{"--query", "q", "--maybe", "null"},
			want: `{"query":"q","maybe":null}`},
		{name: "no declared type: JSON when it is JSON", schema: searchSchema, words: []string{"--query", "q", "--free", "7"},
			want: `{"query":"q","free":7}`},
		{name: "no declared type: text when it is not JSON", schema: searchSchema, words: []string{"--query", "q", "--free", "seven"},
			want: `{"query":"q","free":"seven"}`},
		{name: "a negative number", schema: searchSchema, words: []string{"--query", "q", "--limit", "-5"},
			want: `{"query":"q","limit":-5}`},
		{name: "a name the schema does not list, where extra names are allowed", schema: searchSchema, words: []string{"--query", "q", "--other", "x"},
			want: `{"query":"q","other":"x"}`},

		// The options of the command itself, and -- to pass them to the tool.
		{name: "--pretty", schema: searchSchema, words: []string{"--pretty", "--query", "q"}, want: `{"query":"q"}`, pretty: true},
		{name: "--pretty=false", schema: searchSchema, words: []string{"--pretty=false", "--query", "q"}, want: `{"query":"q"}`},
		{name: "--pretty for the command and for the tool", schema: searchSchema, words: []string{"--pretty", "--", "--pretty=false", "--query", "q"},
			want: `{"pretty":false,"query":"q"}`, pretty: true},
		{name: "--help for the tool", schema: searchSchema, words: []string{"--", "--help=topic", "--query", "q"},
			want: `{"help":"topic","query":"q"}`},

		// With nothing on the command line.
		{name: "no parameters, at a terminal", schema: noParams, terminal: true, want: `{}`},
		{name: "no parameters, nothing piped", schema: noParams, stdin: "", want: `{}`},
		{name: "no parameters: what is piped is read only with a dash", schema: noParams, stdin: `{"x":1}`, want: `{}`},
		{name: "a dash reads standard input", schema: noParams, words: []string{"-"}, stdin: `{"x":2}`, want: `{"x":2}`},
		{name: "a dash needs JSON", schema: noParams, words: []string{"-"}, stdin: "", wantErr: "one JSON object"},
		{name: "parameters, nothing piped", schema: searchSchema, stdin: "", wantErr: "one JSON object"},

		// What cannot be read.
		{name: "not JSON where JSON is needed", schema: searchSchema, words: []string{"--query", "q", "--limit", "many"}, wantErr: "is not JSON"},
		{name: "an option with no value", schema: searchSchema, words: []string{"--query"}, wantErr: "--query needs a value"},
		{name: "an option given twice", schema: searchSchema, words: []string{"--query", "a", "--query", "b"}, wantErr: "Duplicate option --query"},
		{name: "an object and an option", schema: searchSchema, words: []string{`{"query":"q"}`, "--limit", "1"}, wantErr: "one JSON object, or"},
		{name: "two objects", schema: searchSchema, words: []string{`{}`, `{}`}, wantErr: "one JSON object, or"},
		{name: "a bare word after an option", schema: searchSchema, words: []string{"--query", "q", "stray"}, wantErr: "--name VALUE"},
		{name: "a word that is not an object", schema: searchSchema, words: []string{"[1,2]"}, wantErr: "one JSON object"},
		{name: "a type a single word cannot follow", schema: searchSchema, words: []string{"--query", "q", "--shape", "x"}, wantErr: "Cannot tell the type of --shape"},
		{name: "a name the tool does not have", schema: closed, words: []string{"--b", "x"}, wantErr: "no option --b"},
		{name: "--help with a value", schema: searchSchema, words: []string{"--help=x"}, wantErr: "--help takes no value"},
		{name: "--pretty twice", schema: searchSchema, words: []string{"--pretty", "--pretty"}, wantErr: "Duplicate option --pretty"},
		{name: "--pretty with another word", schema: searchSchema, words: []string{"--pretty=yes"}, wantErr: "true or false"},
	}
	testkit.RunTable(t, cases, func(c tc) string { return c.name }, func(t *testing.T, c tc) error {
		var prompt strings.Builder
		got, err := argv.Parse(json.RawMessage(c.schema), c.words, strings.NewReader(c.stdin), c.terminal, &prompt)
		if c.wantErr != "" {
			var bad *argv.UsageError
			if !errors.As(err, &bad) || !strings.Contains(bad.Msg, c.wantErr) {
				return fmt.Errorf("want a usage error with %q, got %v", c.wantErr, err)
			}
			return nil
		}
		if err != nil {
			return err
		}
		return fp.All(
			fp.Equal("arguments", string(got.Arguments), c.want),
			fp.Equal("pretty", got.Pretty, c.pretty),
			fp.False("help", got.Help),
		)
	})
}

func TestParse_HelpCallsNothing(t *testing.T) {
	testkit.Run(t, func() error {
		got, err := argv.Parse(json.RawMessage(searchSchema), []string{"--query", "q", "--help"}, strings.NewReader(""), false, nil)
		return fp.All(fp.NoErr("parse", err), fp.True("help", got.Help), fp.Equal("no arguments", len(got.Arguments), 0))
	})
}

func TestParse_APersonAtATerminalIsToldWhatToType(t *testing.T) {
	testkit.Run(t, func() error {
		var prompt strings.Builder
		got, err := argv.Parse(json.RawMessage(searchSchema), nil, strings.NewReader(`{"query":"typed"}`), true, &prompt)
		return fp.All(
			fp.NoErr("parse", err),
			fp.Equal("what was typed", string(got.Arguments), `{"query":"typed"}`),
			fp.True("the prompt", strings.Contains(prompt.String(), "Ctrl-D")),
		)
	})
}

// neverRead fails the test when anything reads it: standard input left open and silent by
// an agent's shell, which a read would wait on for good.
type neverRead struct{ t *testing.T }

func (r neverRead) Read([]byte) (int, error) {
	r.t.Error("standard input was read")
	return 0, io.EOF
}

// A tool with no parameters runs at once: it does not wait on a standard input nobody
// writes to. A tool with parameters and no argument still reads it, as OpenAI's does.
func TestParse_AToolWithNoParametersReadsNoInput(t *testing.T) {
	testkit.Run(t, func() error {
		got, err := argv.Parse(json.RawMessage(noParams), nil, neverRead{t}, false, io.Discard)
		pretty, perr := argv.Parse(json.RawMessage(noParams), []string{"--pretty"}, neverRead{t}, false, io.Discard)
		piped, rerr := argv.Parse(json.RawMessage(searchSchema), nil, strings.NewReader(`{"query":"piped"}`), false, io.Discard)
		help := argv.Help(catalog.Tool{Name: "list_api_endpoints", InputSchema: json.RawMessage(noParams)}, "tools/list_api_endpoints")
		return fp.All(
			fp.NoErr("parse", err),
			fp.Equal("the arguments", string(got.Arguments), `{}`),
			fp.NoErr("with --pretty", perr),
			fp.Equal("the arguments with --pretty", string(pretty.Arguments), `{}`),
			fp.NoErr("a tool with parameters", rerr),
			fp.Equal("reads what is piped", string(piped.Arguments), `{"query":"piped"}`),
			fp.True("the help says so", strings.Contains(help, "runs at once and reads no input")),
		)
	})
}

func TestHelp(t *testing.T) {
	tool := catalog.Tool{Name: "search_openai_docs", Description: "Search the docs.\nSecond line.", InputSchema: json.RawMessage(searchSchema)}
	text := argv.Help(tool, "tools/search_openai_docs")
	testkit.Run(t, func() error {
		return fp.All(
			fp.True("the name comes first", strings.HasPrefix(text, "search_openai_docs\n")),
			fp.True("the description", strings.Contains(text, "Search the docs.\nSecond line.")),
			fp.True("a required string", strings.Contains(text, "--query  (string, required)  What to look for.")),
			fp.True("an optional integer", strings.Contains(text, "--limit  (integer)")),
			fp.True("a type one word cannot follow", strings.Contains(text, "--shape  (JSON, in one object only)")),
			fp.True("how it was run", strings.Contains(text, "tools/search_openai_docs --name VALUE")),
		)
	})
}

func TestRender(t *testing.T) {
	type tc struct {
		name   string
		res    string // the result object of tools/call
		pretty bool
		want   string
		failed bool
	}
	cases := []tc{
		{name: "structured content, one line", res: `{"content":[{"type":"text","text":"x"}],"structuredContent":{"a": 1,"b":[1, 2]}}`, want: "{\"a\":1,\"b\":[1,2]}\n"},
		{name: "structured content, indented", res: `{"structuredContent":{"a":1}}`, pretty: true, want: "{\n  \"a\": 1\n}\n"},
		{name: "structured content that is null", res: `{"content":[],"structuredContent":null}`, want: "null\n"},
		{name: "one text block prints as it is", res: `{"content":[{"type":"text","text":"line one\nline two\n"}]}`, want: "line one\nline two\n"},
		{name: "one text block with no line end keeps none", res: `{"content":[{"type":"text","text":"bare"}]}`, want: "bare"},
		{name: "an annotated text block is JSON", res: `{"content":[{"type":"text","text":"x","annotations":{"audience":["user"]}}]}`,
			want: `[{"type":"text","text":"x","annotations":{"audience":["user"]}}]` + "\n"},
		{name: "two blocks are JSON", res: `{"content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}`,
			want: `[{"type":"text","text":"a"},{"type":"text","text":"b"}]` + "\n"},
		{name: "no content at all", res: `{}`, want: "[]\n"},
		{name: "a tool error prints its whole answer", res: `{"content":[{"type":"text","text":"boom"}],"isError":true}`,
			want: `{"content":[{"type":"text","text":"boom"}],"isError":true}` + "\n", failed: true},
	}
	testkit.RunTable(t, cases, func(c tc) string { return c.name }, func(t *testing.T, c tc) error {
		var res client.ToolResult
		if err := json.Unmarshal([]byte(c.res), &res); err != nil {
			return err
		}
		out, failed, err := argv.Render(&res, c.pretty)
		return fp.All(fp.NoErr("render", err), fp.Equal("output", string(out), c.want), fp.Equal("failed", failed, c.failed))
	})
}
