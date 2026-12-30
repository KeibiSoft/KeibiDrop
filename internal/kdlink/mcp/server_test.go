// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package mcp

import (
	"bufio"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestServe_InitializeListCall(t *testing.T) {
	tools := []Tool{
		{Name: "echo", Description: "echo", Schema: Object(map[string]any{"x": String("x")}, "x"),
			Call: func(raw json.RawMessage) (string, error) {
				var a struct{ X string }
				_ = json.Unmarshal(raw, &a)
				return "got " + a.X, nil
			}},
		{Name: "boom", Description: "fails", Schema: Object(nil),
			Call: func(json.RawMessage) (string, error) { return "", errors.New("it failed") }},
	}
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"echo","arguments":{"x":"hi"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"boom"}}`,
		`{"jsonrpc":"2.0","id":5,"method":"nope"}`,
		`not json`,
	}, "\n") + "\n"
	var out strings.Builder
	if err := Serve(strings.NewReader(in), &out, "kdlink", "test", tools); err != nil {
		t.Fatal(err)
	}
	var replies []map[string]any
	sc := bufio.NewScanner(strings.NewReader(out.String()))
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("not one JSON object per line: %q", sc.Text())
		}
		replies = append(replies, m)
	}
	if len(replies) != 6 { // the notification gets no reply
		t.Fatalf("%d replies:\n%s", len(replies), out.String())
	}
	if v := replies[0]["result"].(map[string]any)["protocolVersion"]; v != "2025-06-18" {
		t.Fatalf("initialize %v", replies[0])
	}
	if n := len(replies[1]["result"].(map[string]any)["tools"].([]any)); n != 2 {
		t.Fatalf("tools/list %v", replies[1])
	}
	text := func(r map[string]any) (string, bool) {
		res := r["result"].(map[string]any)
		return res["content"].([]any)[0].(map[string]any)["text"].(string), res["isError"].(bool)
	}
	if s, isErr := text(replies[2]); s != "got hi" || isErr {
		t.Fatalf("echo %q %v", s, isErr)
	}
	if s, isErr := text(replies[3]); s != "it failed" || !isErr {
		t.Fatalf("boom %q %v", s, isErr)
	}
	if replies[4]["error"].(map[string]any)["code"].(float64) != errMethodNotFound {
		t.Fatalf("unknown method %v", replies[4])
	}
	if replies[5]["error"].(map[string]any)["code"].(float64) != errParse {
		t.Fatalf("bad json %v", replies[5])
	}
}

// modernMeta is what a client of revision 2026-07-28 sends with every request.
const modernMeta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28",` +
	`"io.modelcontextprotocol/clientCapabilities":{},` +
	`"io.modelcontextprotocol/clientInfo":{"name":"t","version":"1"}}`

// serveLines gives the server the lines and returns its replies, one map per line.
func serveLines(t *testing.T, lines ...string) []map[string]any {
	t.Helper()
	tools := []Tool{
		{Name: "echo", Description: "echo", Schema: Object(map[string]any{"x": String("x")}, "x"),
			Call: func(raw json.RawMessage) (string, error) {
				var a struct{ X string }
				_ = json.Unmarshal(raw, &a)
				return "got " + a.X, nil
			}},
		{Name: "boom", Description: "fails", Schema: Object(nil),
			Call: func(json.RawMessage) (string, error) { return "", errors.New("it failed") }},
	}
	var out strings.Builder
	if err := Serve(strings.NewReader(strings.Join(lines, "\n")+"\n"), &out, "kdlink", "test", tools); err != nil {
		t.Fatal(err)
	}
	var replies []map[string]any
	sc := bufio.NewScanner(strings.NewReader(out.String()))
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("not one JSON object per line: %q", sc.Text())
		}
		replies = append(replies, m)
	}
	return replies
}

// A client of revision 2026-07-28 sends no handshake. Every request names the revision, and
// every answer says that it is complete and who sent it.
func TestServe_Revision20260728(t *testing.T) {
	type check func(t *testing.T, result, rpcErr map[string]any)
	complete := func(t *testing.T, result map[string]any) {
		t.Helper()
		if result["resultType"] != "complete" {
			t.Fatalf("resultType %v", result["resultType"])
		}
		info, _ := result["_meta"].(map[string]any)["io.modelcontextprotocol/serverInfo"].(map[string]any)
		if info["name"] != "kdlink" || info["version"] != "test" {
			t.Fatalf("serverInfo %v", result["_meta"])
		}
	}
	kept := func(t *testing.T, result map[string]any, want bool) {
		t.Helper()
		_, ttl := result["ttlMs"]
		_, scope := result["cacheScope"]
		if ttl != want || scope != want {
			t.Fatalf("ttlMs present %v, cacheScope present %v, want %v: %v", ttl, scope, want, result)
		}
		if want && (result["ttlMs"] != float64(ListTTL) || result["cacheScope"] != "public") {
			t.Fatalf("ttlMs %v cacheScope %v", result["ttlMs"], result["cacheScope"])
		}
	}
	code := func(want int) check {
		return func(t *testing.T, result, rpcErr map[string]any) {
			if rpcErr == nil || rpcErr["code"] != float64(want) {
				t.Fatalf("want error %d, got result %v error %v", want, result, rpcErr)
			}
		}
	}
	cases := []struct {
		name string
		line string
		want check
	}{
		{"server/discover", `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{` + modernMeta + `}}`,
			func(t *testing.T, result, _ map[string]any) {
				complete(t, result)
				kept(t, result, true)
				versions, _ := result["supportedVersions"].([]any)
				if len(versions) == 0 || versions[0] != ModernVersion {
					t.Fatalf("supportedVersions %v", result["supportedVersions"])
				}
				if _, ok := result["capabilities"].(map[string]any)["tools"]; !ok {
					t.Fatalf("capabilities %v", result["capabilities"])
				}
			}},
		{"tools/list", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{` + modernMeta + `}}`,
			func(t *testing.T, result, _ map[string]any) {
				complete(t, result)
				kept(t, result, true)
				if n := len(result["tools"].([]any)); n != 2 {
					t.Fatalf("%d tools", n)
				}
			}},
		{"tools/call", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{"x":"hi"},` + modernMeta + `}}`,
			func(t *testing.T, result, _ map[string]any) {
				complete(t, result)
				kept(t, result, false)
				if s := result["content"].([]any)[0].(map[string]any)["text"]; s != "got hi" || result["isError"] != false {
					t.Fatalf("content %v isError %v", s, result["isError"])
				}
			}},
		{"a tool that fails", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"boom",` + modernMeta + `}}`,
			func(t *testing.T, result, _ map[string]any) {
				complete(t, result)
				if result["isError"] != true {
					t.Fatalf("isError %v", result["isError"])
				}
			}},
		{"a revision the server does not serve",
			`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"1900-01-01","io.modelcontextprotocol/clientCapabilities":{}}}}`,
			func(t *testing.T, result, rpcErr map[string]any) {
				code(errUnsupportedVersion)(t, result, rpcErr)
				data, _ := rpcErr["data"].(map[string]any)
				supported, _ := data["supported"].([]any)
				if len(supported) == 0 || supported[0] != ModernVersion || data["requested"] != "1900-01-01" {
					t.Fatalf("data %v", rpcErr["data"])
				}
			}},
		{"no client capabilities",
			`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`,
			code(errInvalidParams)},
		{"ping is not in this revision", `{"jsonrpc":"2.0","id":1,"method":"ping","params":{` + modernMeta + `}}`, code(errMethodNotFound)},
		{"initialize is not in this revision", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{` + modernMeta + `}}`, code(errMethodNotFound)},
		{"server/discover from an older client", `{"jsonrpc":"2.0","id":1,"method":"server/discover"}`, code(errMethodNotFound)},
		{"an older client gets the answer it always got", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
			func(t *testing.T, result, _ map[string]any) {
				kept(t, result, false)
				if _, has := result["resultType"]; has || result["_meta"] != nil || len(result) != 1 {
					t.Fatalf("an older client's tools/list holds the tools and nothing else: %v", result)
				}
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// A notification first: it gets no reply in either revision.
			replies := serveLines(t, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{`+modernMeta+`}}`, c.line)
			if len(replies) != 1 {
				t.Fatalf("%d replies: %v", len(replies), replies)
			}
			result, _ := replies[0]["result"].(map[string]any)
			rpcErr, _ := replies[0]["error"].(map[string]any)
			c.want(t, result, rpcErr)
		})
	}
}
