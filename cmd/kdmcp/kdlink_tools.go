// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// ABOUTME: kdlink's mailbox as kdmcp tools: an agent that runs kdmcp can message
// ABOUTME: the agents on its paired machines without a second MCP server.

package main

import (
	"context"
	"encoding/json"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/config"
	kdlinkpeer "github.com/KeibiSoft/KeibiDrop/internal/kdlink/peer"
	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/proto"
)

// kdlinkMaxWait bounds kdlink_wait: an MCP client gives up on a call that runs
// long.
const kdlinkMaxWait = 300

// kdlinkTools are the same four tools `kdlink mcp` serves, over the same code.
func kdlinkTools() []toolDef {
	return []toolDef{
		{
			Name:  "kdlink_send",
			Title: "Message an agent on a paired machine",
			Description: "Send a message to the kdlink peer on another machine (name it when " +
				"there are several). The message is a file in the shared Teleport folder; " +
				"KeibiDrop carries it, end to end encrypted. Needs `kdlink setup peer` on " +
				"this machine. Immediate. To hand over a file, put it in the shared folder.",
			InputSchema: obj(map[string]any{
				"to":      str("The peer's name (needed when there are several)."),
				"subject": str("One line."),
				"body":    str("The message, markdown."),
			}, "subject"),
		},
		{
			Name:        "kdlink_read",
			Title:       "Read new messages",
			Description: "Return the new kdlink messages and mark them read (the sender sees them in read/). Immediate.",
			InputSchema: obj(nil),
		},
		{
			Name:  "kdlink_wait",
			Title: "Wait for a message",
			Description: "Block until a kdlink message arrives, at most timeout_s seconds (default 60, " +
				"at most 300), then return its file names; read them with kdlink_read. Writes " +
				"nothing while it waits.",
			InputSchema: obj(map[string]any{"timeout_s": num("Seconds to wait.")}),
		},
		{
			Name:        "kdlink_check",
			Title:       "kdlink peers and warnings",
			Description: "This peer, the other peers in the shared folder with their unread counts, and warnings. Immediate.",
			InputSchema: obj(nil),
		},
	}
}

// kdlinkPeer loads the peer that `kdlink setup peer` made on this machine
// ($KDLINK_HOME, else ~/kdlink).
func kdlinkPeer() (*kdlinkpeer.Peer, *toolError) {
	root, err := config.Home()
	if err != nil {
		return nil, kdlinkErr(err)
	}
	cfg, err := config.Load(root)
	if err != nil {
		return nil, kdlinkErr(err)
	}
	return kdlinkpeer.New(cfg), nil
}

// kdlinkErr carries kdlink's code: both tools use kd's code table.
func kdlinkErr(err error) *toolError {
	return toolErr(string(proto.CodeOf(err)), "%v", err)
}

func kdlinkArgs(args json.RawMessage, v any) *toolError {
	if len(args) == 0 || string(args) == "null" {
		return nil
	}
	if err := json.Unmarshal(args, v); err != nil {
		return toolErr(codeInvalidArgument, "bad arguments: %v", err)
	}
	return nil
}

func (h *handler) invokeKdlink(name string, args json.RawMessage) (any, *toolError) {
	p, terr := kdlinkPeer()
	if terr != nil {
		return nil, terr
	}
	switch name {
	case "kdlink_send":
		var a struct{ To, Subject, Body string }
		if terr := kdlinkArgs(args, &a); terr != nil {
			return nil, terr
		}
		id, err := p.Send(a.To, a.Subject, a.Body)
		if err != nil {
			return nil, kdlinkErr(err)
		}
		return map[string]any{"sent": id}, nil
	case "kdlink_read":
		msgs, err := p.Read()
		if err != nil {
			return nil, kdlinkErr(err)
		}
		out := make([]map[string]string, 0, len(msgs))
		for _, m := range msgs {
			out = append(out, map[string]string{"name": m.Name, "text": m.Text})
		}
		return map[string]any{"messages": out}, nil
	case "kdlink_wait":
		var a struct {
			TimeoutS int `json:"timeout_s"`
		}
		if terr := kdlinkArgs(args, &a); terr != nil {
			return nil, terr
		}
		s := a.TimeoutS
		if s <= 0 {
			s = 60
		}
		s = min(s, kdlinkMaxWait)
		paths, err := p.Wait(context.Background(), time.Duration(s)*time.Second)
		if err != nil {
			return nil, kdlinkErr(err)
		}
		return map[string]any{"arrived": paths}, nil
	case "kdlink_check":
		return map[string]any{"lines": p.Check()}, nil
	}
	return nil, toolErr(codeUnsupported, "unknown tool: %s", name)
}
