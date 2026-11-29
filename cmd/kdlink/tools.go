// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/mcp"
	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/peer"
)

// maxWait bounds kdlink_wait: an MCP client gives up on a call that runs long.
const maxWait = 300

// args decodes a tool's arguments.
func args[T any](raw json.RawMessage) (T, error) {
	var v T
	err := json.Unmarshal(raw, &v)
	return v, err
}

// tools are the MCP tools: the CLI's commands, over the same peer.
func tools(p *peer.Peer) []mcp.Tool {
	return []mcp.Tool{
		{Name: "kdlink_send", Description: "Send a message to another peer (name it when there are several). Files: put them in the shared folder.",
			Schema: mcp.Object(map[string]any{"to": mcp.String("the peer (needed when there are several)"), "subject": mcp.String("one line"), "body": mcp.String("the message, markdown")}, "subject"),
			Call: func(raw json.RawMessage) (string, error) {
				a, err := args[struct{ To, Subject, Body string }](raw)
				if err != nil {
					return "", err
				}
				id, err := p.Send(a.To, a.Subject, a.Body)
				return "sent " + id, err
			}},
		{Name: "kdlink_read", Description: "Return the new messages and mark them read (the sender sees them in read/).",
			Schema: mcp.Object(nil),
			Call: func(json.RawMessage) (string, error) {
				msgs, err := p.Read()
				if err != nil {
					return "", err
				}
				var b strings.Builder
				for _, m := range msgs {
					fmt.Fprintf(&b, "=== %s\n%s\n", m.Name, m.Text)
				}
				if len(msgs) == 0 {
					b.WriteString("no new messages")
				}
				return b.String(), nil
			}},
		{Name: "kdlink_wait", Description: fmt.Sprintf("Wait until a message arrives (at most timeout_s seconds, default 60, at most %d), then return its file names. Read them with kdlink_read.", maxWait),
			Schema: mcp.Object(map[string]any{"timeout_s": mcp.Integer("seconds to wait")}),
			Call: func(raw json.RawMessage) (string, error) {
				a, _ := args[struct {
					TimeoutS int `json:"timeout_s"`
				}](raw)
				s := a.TimeoutS
				if s <= 0 {
					s = 60
				}
				if s > maxWait {
					s = maxWait
				}
				paths, err := p.Wait(context.Background(), time.Duration(s)*time.Second)
				return strings.Join(paths, "\n"), err
			}},
		{Name: "kdlink_check", Description: "Report this peer, the other peers and their unread counts, and warnings.",
			Schema: mcp.Object(nil),
			Call:   func(json.RawMessage) (string, error) { return strings.Join(p.Check(), "\n"), nil }},
	}
}
