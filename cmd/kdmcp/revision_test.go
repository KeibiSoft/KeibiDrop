// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: kdmcp answers a client of MCP revision 2026-07-28, which sends no
// ABOUTME: handshake, and answers an older client exactly as before.

package main

import (
	"bufio"
	"encoding/json"
	"strings"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/fp"
	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/mcp"
	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
)

// modernMeta is what a client of revision 2026-07-28 sends with every request.
const modernMeta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28",` +
	`"io.modelcontextprotocol/clientCapabilities":{},` +
	`"io.modelcontextprotocol/clientInfo":{"name":"t","version":"1"}}`

// answer gives kdmcp one request line, after a notification that gets no reply, and
// returns the result and the error of its one reply.
func answer(t *testing.T, line string) (result, rpcErr map[string]any) {
	t.Helper()
	in := `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{` + modernMeta + `}}` + "\n" + line + "\n"
	var out strings.Builder
	if err := serve(strings.NewReader(in), &out, &handler{}); err != nil {
		t.Fatal(err)
	}
	var replies []map[string]any
	sc := bufio.NewScanner(strings.NewReader(out.String()))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("not one JSON object per line: %q", sc.Text())
		}
		replies = append(replies, m)
	}
	if len(replies) != 1 {
		t.Fatalf("%d replies: %s", len(replies), out.String())
	}
	result, _ = replies[0]["result"].(map[string]any)
	rpcErr, _ = replies[0]["error"].(map[string]any)
	return result, rpcErr
}

func TestRevision20260728(t *testing.T) {
	t.Setenv("KDLINK_HOME", t.TempDir()) // kdlink is not set up: its tools answer with an error

	// complete: the answer says that it is complete and who sent it.
	complete := func(result map[string]any) error {
		meta, _ := result["_meta"].(map[string]any)
		info, _ := meta["io.modelcontextprotocol/serverInfo"].(map[string]any)
		return fp.All(
			fp.Equal("resultType", result["resultType"], any("complete")),
			fp.Equal("serverInfo name", info["name"], any("keibidrop")),
			fp.Equal("serverInfo version", info["version"], any(buildVersion())),
		)
	}
	// kept: a client may keep the answer (want), or the answer says nothing about it.
	kept := func(result map[string]any, want bool) error {
		if !want {
			return fp.All(fp.Equal("ttlMs", result["ttlMs"], nil), fp.Equal("cacheScope", result["cacheScope"], nil))
		}
		return fp.All(
			fp.Equal("ttlMs", result["ttlMs"], any(float64(mcp.ListTTL))),
			fp.Equal("cacheScope", result["cacheScope"], any("public")),
		)
	}
	code := func(want int) func(result, rpcErr map[string]any) error {
		return func(result, rpcErr map[string]any) error {
			return fp.All(fp.Equal("result", len(result), 0), fp.Equal("error code", rpcErr["code"], any(float64(want))))
		}
	}
	type revisionCase struct {
		name string
		line string
		want func(result, rpcErr map[string]any) error
	}
	cases := []revisionCase{
		{"server/discover", `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{` + modernMeta + `}}`,
			func(result, _ map[string]any) error {
				versions, _ := result["supportedVersions"].([]any)
				caps, _ := result["capabilities"].(map[string]any)
				instructions, _ := result["instructions"].(string)
				return fp.All(complete(result), kept(result, true),
					fp.True("the new revision is the first one listed", len(versions) > 0 && versions[0] == mcp.ModernVersion),
					fp.True("it serves tools", caps["tools"] != nil),
					fp.True("the instructions name the kdlink tools", strings.Contains(instructions, "kdlink_send")),
				)
			}},
		{"tools/list", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{` + modernMeta + `}}`,
			func(result, _ map[string]any) error {
				list, _ := result["tools"].([]any)
				return fp.All(complete(result), kept(result, true),
					fp.Len("tools", list, len(tools())+len(kdlinkTools())))
			}},
		{"tools/call", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"kdlink_read",` + modernMeta + `}}`,
			func(result, _ map[string]any) error {
				toolErr, _ := result["structuredContent"].(map[string]any)["error"].(map[string]any)
				return fp.All(complete(result), kept(result, false),
					fp.Equal("isError", result["isError"], any(true)),
					fp.Equal("the tool's own error", toolErr["code"], any(codeNotFound)),
				)
			}},
		{"a revision the server does not serve",
			`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"1900-01-01","io.modelcontextprotocol/clientCapabilities":{}}}}`,
			func(result, rpcErr map[string]any) error {
				data, _ := rpcErr["data"].(map[string]any)
				supported, _ := data["supported"].([]any)
				return fp.All(code(-32022)(result, rpcErr),
					fp.True("the error lists what the server serves", len(supported) > 0 && supported[0] == mcp.ModernVersion),
					fp.Equal("and what was asked", data["requested"], any("1900-01-01")),
				)
			}},
		{"no client capabilities",
			`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`,
			code(-32602)},
		{"ping is not in this revision", `{"jsonrpc":"2.0","id":1,"method":"ping","params":{` + modernMeta + `}}`, code(errMethodNotFound)},
		{"initialize is not in this revision", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{` + modernMeta + `}}`, code(errMethodNotFound)},
		{"server/discover from an older client", `{"jsonrpc":"2.0","id":1,"method":"server/discover"}`, code(errMethodNotFound)},
		{"an older client: initialize", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`,
			func(result, _ map[string]any) error {
				return fp.All(kept(result, false),
					fp.Equal("the revision it asked for", result["protocolVersion"], any("2025-11-25")),
					fp.Equal("no resultType", result["resultType"], nil),
					fp.Equal("protocolVersion, capabilities, serverInfo, instructions", len(result), 4),
				)
			}},
		{"an older client: tools/list", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
			func(result, _ map[string]any) error {
				return fp.All(fp.Equal("the tools and nothing else", len(result), 1), fp.True("tools", result["tools"] != nil))
			}},
		{"an older client: tools/call", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"kdlink_read"}}`,
			func(result, _ map[string]any) error {
				return fp.All(fp.Equal("content, isError, structuredContent", len(result), 3), fp.Equal("isError", result["isError"], any(true)))
			}},
		{"an older client: ping", `{"jsonrpc":"2.0","id":1,"method":"ping"}`,
			func(result, rpcErr map[string]any) error {
				return fp.All(fp.Equal("result", len(result), 0), fp.Equal("error", len(rpcErr), 0))
			}},
	}
	testkit.RunTable(t, cases, func(c revisionCase) string { return c.name },
		func(t *testing.T, c revisionCase) error {
			return c.want(answer(t, c.line))
		})
}
