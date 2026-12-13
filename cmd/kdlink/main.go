// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// kdlink: a mailbox between AI coding sessions on several machines, carried by
// KeibiDrop. Each machine is a peer whose mailbox folder KeibiDrop keeps the
// same on every peer, paired and encrypted end to end.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/config"
	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/mailbox"
	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/mcp"
	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/peer"
	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/proto"
)

// Version is kdlink's version: KeibiDrop's, set by the Makefile (build-kdlink).
var Version = "dev"

// result is what a command hands back: text for people, data for --json.
type result struct {
	text string
	data any
}

func main() { os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	asJSON := false
	var rest []string
	for _, a := range args {
		if a == "--json" {
			asJSON = true
		} else {
			rest = append(rest, a)
		}
	}
	if len(rest) == 0 {
		rest = []string{"help"}
	}
	cmd, cargs := rest[0], rest[1:]
	if cmd == "mcp" { // the MCP server speaks the protocol on stdout: nothing else may write there
		return runMCP(cargs, stdin, stdout, stderr)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	res, err := dispatch(ctx, cmd, cargs, stdin, stdout)
	switch {
	case asJSON && err != nil:
		_ = proto.WriteLine(stdout, map[string]any{"ok": false, "error": err.Error(), "code": proto.CodeOf(err)})
	case asJSON:
		_ = proto.WriteLine(stdout, map[string]any{"ok": true, "data": res.data})
	case err != nil:
		fmt.Fprintf(stderr, "kdlink: %v\n", err)
	case res.text != "":
		_, _ = fmt.Fprint(stdout, strings.TrimRight(res.text, "\n")+"\n")
	}
	if err != nil {
		return proto.ExitCode(proto.CodeOf(err))
	}
	return 0
}

func load() (*peer.Peer, error) {
	root, err := config.Home()
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(root)
	if err != nil {
		return nil, err
	}
	return peer.New(cfg), nil
}

// flags parses fs from args and returns the positional arguments, so flags
// may come before or after them.
func flags(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	var pos []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return nil, proto.Errorf(proto.Invalid, "%v", err)
		}
		args = fs.Args()
		if len(args) == 0 {
			break
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
	return pos, nil
}

func need(pos []string, n int, usage string) error {
	if len(pos) < n {
		return proto.Errorf(proto.Invalid, "usage: kdlink %s", usage)
	}
	return nil
}

// known lists the commands that work on a set-up home.
var known = map[string]bool{"send": true, "read": true, "ls": true, "wait": true, "watch": true, "check": true}

func dispatch(ctx context.Context, cmd string, args []string, stdin io.Reader, stdout io.Writer) (result, error) {
	switch cmd {
	case "help", "-h", "--help":
		return result{text: usage}, nil
	case "version", "--version":
		return result{text: "kdlink " + Version, data: map[string]string{"version": Version}}, nil
	case "setup":
		return cmdSetup(args)
	}
	if !known[cmd] { // before load: an unknown command is unsupported, set up or not
		return result{}, proto.Errorf(proto.Unsupported, "unknown command %q (kdlink help)", cmd)
	}
	p, err := load()
	if err != nil {
		return result{}, err
	}
	switch cmd {
	case "send":
		return cmdSend(p, args, stdin)
	case "read":
		return cmdRead(p)
	case "ls":
		return cmdLs(p)
	case "wait":
		return cmdWait(ctx, p, args)
	case "watch":
		return result{}, p.Watch(ctx, stdout)
	}
	lines := p.Check() // "check"
	return result{text: strings.Join(lines, "\n"), data: lines}, nil
}

func cmdSetup(args []string) (result, error) {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	name := fs.String("name", "", "this peer's name in messages")
	shared := fs.String("shared", "", "a folder in the KeibiDrop mount, the same folder on every peer")
	pos, err := flags(fs, args)
	if err != nil {
		return result{}, err
	}
	if len(pos) < 1 || pos[0] != config.RolePeer || *shared == "" {
		return result{}, proto.Errorf(proto.Invalid, "usage: kdlink setup peer --shared <a folder in the KeibiDrop mount> [--name N]")
	}
	root, err := config.Home()
	if err != nil {
		return result{}, err
	}
	abs, err := filepath.Abs(*shared)
	if err != nil {
		return result{}, err
	}
	cfg := &config.Config{Role: config.RolePeer, Name: *name, Shared: abs}
	if err := mailbox.CheckName("name", cfg.Me()); err != nil {
		return result{}, err
	}
	if err := (mailbox.Box{Root: cfg.PeerBox(cfg.Me())}).SetupPeer(); err != nil {
		return result{}, err
	}
	if err := cfg.Save(root); err != nil {
		return result{}, err
	}
	return result{text: fmt.Sprintf("kdlink: peer %s ready; its mailbox is %s", cfg.Me(), cfg.PeerBox(cfg.Me())), data: cfg}, nil
}

func cmdSend(p *peer.Peer, args []string, stdin io.Reader) (result, error) {
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	to := fs.String("to", "", "the peer (needed with more than one)")
	pos, err := flags(fs, args)
	if err != nil {
		return result{}, err
	}
	if err := need(pos, 1, `send [--to P] "subject" [file|-]`); err != nil {
		return result{}, err
	}
	var body []byte
	switch {
	case len(pos) < 2:
	case pos[1] == "-":
		body, err = io.ReadAll(stdin)
	default:
		body, err = os.ReadFile(pos[1])
	}
	if err != nil {
		return result{}, proto.Errorf(proto.NotFound, "%v", err)
	}
	id, err := p.Send(*to, pos[0], string(body))
	if err != nil {
		return result{}, err
	}
	return result{text: "sent " + id, data: map[string]string{"id": id}}, nil
}

func cmdRead(p *peer.Peer) (result, error) {
	msgs, err := p.Read()
	if err != nil {
		return result{}, err
	}
	var b strings.Builder
	for _, m := range msgs {
		fmt.Fprintf(&b, "=== %s\n%s\n", m.Name, m.Text)
	}
	if len(msgs) == 0 {
		b.WriteString("no new messages\n")
	}
	data := make([]map[string]string, 0, len(msgs))
	for _, m := range msgs {
		data = append(data, map[string]string{"name": m.Name, "text": m.Text})
	}
	return result{text: b.String(), data: data}, nil
}

func cmdLs(p *peer.Peer) (result, error) {
	unread, _ := p.Box.Messages(mailbox.Inbox)
	var b strings.Builder
	fmt.Fprintf(&b, "peer %s, unread %d\n", p.Cfg.Me(), len(unread))
	for _, f := range []string{mailbox.Read, mailbox.Sent} {
		fmt.Fprintf(&b, "-- last %s:\n", f)
		for _, n := range p.Box.Recent(f, 5) {
			data, _ := os.ReadFile(p.Box.Path(f, n))
			fmt.Fprintf(&b, "  %s  %s\n", n, mailbox.ParseHeader(string(data)).Subject)
		}
	}
	return result{text: b.String(), data: map[string]any{"peer": p.Cfg.Me(), "unread": len(unread)}}, nil
}

func cmdWait(ctx context.Context, p *peer.Peer, args []string) (result, error) {
	var limit time.Duration
	if len(args) > 0 {
		s, err := strconv.Atoi(args[0])
		if err != nil || s < 0 {
			return result{}, proto.Errorf(proto.Invalid, "usage: kdlink wait [seconds]")
		}
		limit = time.Duration(s) * time.Second
	}
	paths, err := p.Wait(ctx, limit)
	if err != nil {
		return result{}, err
	}
	return result{text: strings.Join(paths, "\n"), data: paths}, nil
}

func runMCP(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "--install" {
		exe, err := os.Executable()
		if err != nil {
			exe = "kdlink"
		}
		fmt.Fprintf(stdout, "Claude Code:\n  claude mcp add kdlink -- %s mcp\n\nOther MCP clients (mcpServers):\n", exe)
		b, _ := json.MarshalIndent(map[string]any{"kdlink": map[string]any{"command": exe, "args": []string{"mcp"}}}, "", "  ")
		fmt.Fprintf(stdout, "%s\n", b)
		return 0
	}
	p, err := load()
	if err != nil {
		fmt.Fprintf(stderr, "kdlink: %v\n", err)
		return proto.ExitCode(proto.CodeOf(err))
	}
	if err := mcp.Serve(stdin, stdout, "kdlink", Version, tools(p)); err != nil {
		fmt.Fprintf(stderr, "kdlink: %v\n", err)
		return 1
	}
	return 0
}

const usage = `kdlink: a mailbox between AI coding sessions on several machines, carried by KeibiDrop

Each machine is a peer. Its mailbox is a folder inside a KeibiDrop Teleport mount that the
machines share; KeibiDrop pairs them and encrypts end to end. No SSH.

  kdlink setup peer --shared F [--name N]   F: a folder in the mount, the same folder on every peer
  kdlink send [--to P] "subject" [file|-]   send a message (body from a file, or stdin with -)
  kdlink read                    print new messages and move them to read/ (the sender sees it)
  kdlink wait [seconds]          block until a message arrives and print its path (exit 3: timeout)
  kdlink watch                   one line per new message and per link problem, forever
  kdlink check                   this peer, the other peers, and warnings
  kdlink ls                      unread count, last read and sent
  kdlink mcp [--install]         an MCP server on stdio; --install prints the client setup

Files: put them in the shared folder. --json on any command prints {"ok":true,"data":...} or
{"ok":false,"error":...,"code":...}; the exit codes are those of KeibiDrop's kd: 0 ok, 1 internal,
2 not_connected, 3 timeout, 4 not_found, 5 invalid_argument, 6 busy, 7 refused, 8 unsupported.
With one other peer, --to may be left out.`
