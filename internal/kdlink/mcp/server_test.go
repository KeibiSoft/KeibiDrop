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
