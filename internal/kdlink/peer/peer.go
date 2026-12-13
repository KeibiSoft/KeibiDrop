// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.

// Package peer is what a kdlink peer does with the mailboxes in the folder
// KeibiDrop keeps the same on every peer: send, read, wait, watch and report.
// There is no SSH and no remote command.
package peer

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/config"
	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/mailbox"
	"github.com/KeibiSoft/KeibiDrop/internal/kdlink/proto"
)

// Peer works on this machine's mailbox, Shared/<name>.
type Peer struct {
	Box  mailbox.Box
	Cfg  *config.Config
	Now  func() time.Time
	Poll time.Duration // between the checks of wait and watch; 0 = 1 s
}

// New is the peer of cfg, with its mailbox in the shared folder.
func New(cfg *config.Config) *Peer {
	return &Peer{Box: mailbox.Box{Root: cfg.PeerBox(cfg.Me())}, Cfg: cfg}
}

func (p *Peer) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Peer) poll() time.Duration {
	if p.Poll > 0 {
		return p.Poll
	}
	return time.Second
}

// Send writes a message into the friend's inbox, and a copy into this peer's
// sent folder. An empty to picks the only other peer.
func (p *Peer) Send(to, subject, body string) (string, error) {
	if strings.TrimSpace(subject) == "" {
		return "", proto.Errorf(proto.Invalid, "empty subject")
	}
	friend, err := p.Cfg.Peer(to)
	if err != nil {
		return "", err
	}
	// The friend's inbox and read folders may not be here yet (isMailbox). The
	// friend moves what it read from inbox/ to read/, so both must exist here.
	for _, f := range mailbox.FriendFolders {
		if err := os.MkdirAll(filepath.Join(p.Cfg.PeerBox(friend), f), 0o700); err != nil {
			return "", err
		}
	}
	inbox := filepath.Join(p.Cfg.PeerBox(friend), mailbox.Inbox)
	now := p.now()
	id := mailbox.NewID(now, p.Cfg.Me())
	name := id + ".md"
	text := mailbox.Compose(p.Cfg.Me(), id, subject, body, now)
	if err := mailbox.WriteAtomic(p.Box.Path(mailbox.Sent, name), []byte(text), 0o600); err != nil {
		return "", err
	}
	return id, mailbox.WriteAtomic(filepath.Join(inbox, name), []byte(text), 0o600)
}

// Message is one read message.
type Message struct{ Name, Text string }

// Read returns the new messages, oldest first, and moves each to read/. It
// reads before it moves, as a rename does not fetch a friend's unread file: a
// reader that stops between the two reads it again, never loses it.
func (p *Peer) Read() ([]Message, error) {
	names, err := p.Box.Messages(mailbox.Inbox)
	if err != nil {
		return nil, err
	}
	var msgs []Message
	for _, n := range names {
		data, err := os.ReadFile(p.Box.Path(mailbox.Inbox, n))
		if err != nil {
			continue
		}
		_ = os.Rename(p.Box.Path(mailbox.Inbox, n), p.Box.Path(mailbox.Read, n))
		msgs = append(msgs, Message{Name: n, Text: string(data)})
	}
	return msgs, nil
}

// Wait blocks until the inbox holds a message and returns their paths. It
// fails with timeout after limit (0 = no limit). A missing inbox counts as an
// empty one: the mount comes back when KeibiDrop restarts.
func (p *Peer) Wait(ctx context.Context, limit time.Duration) ([]string, error) {
	start := p.now()
	for {
		names, err := p.Box.Messages(mailbox.Inbox)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		if len(names) > 0 {
			paths := make([]string, 0, len(names))
			for _, n := range names {
				paths = append(paths, p.Box.Path(mailbox.Inbox, n))
			}
			return paths, nil
		}
		if limit > 0 && p.now().Sub(start) >= limit {
			return nil, proto.Errorf(proto.Timeout, "no message in %s", limit)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(p.poll()):
		}
	}
}

// Warnings name what keeps the link from working, one line each; none means
// fine.
func (p *Peer) Warnings() []string {
	if st, err := os.Stat(p.Cfg.Shared); err != nil || !st.IsDir() {
		return []string{"the shared folder " + p.Cfg.Shared + " is not there: is KeibiDrop running, with its mount?"}
	}
	if len(p.Cfg.Peers()) == 0 {
		return []string{"no other peer in " + p.Cfg.Shared + " yet: run kdlink setup peer on the other machine, on its view of the same folder"}
	}
	return nil
}

// Watch prints one line per new message and per change of the warnings, until
// ctx ends. It writes nothing into the shared folder.
func (p *Peer) Watch(ctx context.Context, out io.Writer) error {
	seen := map[string]bool{}
	warn := ""
	for {
		names, _ := p.Box.Messages(mailbox.Inbox)
		for _, n := range names {
			if seen[n] {
				continue
			}
			seen[n] = true
			data, _ := os.ReadFile(p.Box.Path(mailbox.Inbox, n))
			fmt.Fprintf(out, "kdlink: new message %s: %s\n", n, mailbox.ParseHeader(string(data)).Subject)
		}
		if w := strings.Join(p.Warnings(), "; "); w != warn {
			if w != "" {
				fmt.Fprintf(out, "kdlink: %s\n", w)
			} else {
				fmt.Fprintln(out, "kdlink: the link is fine again")
			}
			warn = w
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(p.poll()):
		}
	}
}

// missingFolders names the friend folders (inbox/, read/) of peer name that
// are not in the shared folder here.
func (p *Peer) missingFolders(name string) []string {
	var out []string
	for _, f := range mailbox.FriendFolders {
		if st, err := os.Stat(filepath.Join(p.Cfg.PeerBox(name), f)); err != nil || !st.IsDir() {
			out = append(out, f+"/")
		}
	}
	return out
}

// Check describes this peer and the others, then the warnings, one line each.
func (p *Peer) Check() []string {
	unread, _ := p.Box.Messages(mailbox.Inbox)
	lines := []string{fmt.Sprintf("this peer (%s): mailbox %s; %d unread", p.Cfg.Me(), p.Box.Root, len(unread))}
	for _, name := range p.Cfg.Peers() {
		theirs, _ := mailbox.Box{Root: p.Cfg.PeerBox(name)}.Messages(mailbox.Inbox)
		line := fmt.Sprintf("peer %s: %d unread in its inbox", name, len(theirs))
		if miss := p.missingFolders(name); len(miss) > 0 {
			line += fmt.Sprintf("; its %s not here yet (the shared folder did not bring them): the next send makes them",
				strings.Join(miss, " and "))
		}
		lines = append(lines, line)
	}
	for _, w := range p.Warnings() {
		lines = append(lines, "WARNING: "+w)
	}
	return lines
}
